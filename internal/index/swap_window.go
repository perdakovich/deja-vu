package index

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// A rebuild is two renames, and between them the index directory does not
// exist. A reader that lands in that window — an agent recalling while
// `deja index --rebuild` runs in another terminal, which is the ordinary case —
// got a raw ENOENT naming a file it never chose: `open …/index.db/manifest.gob:
// no such file or directory` (#1317). Nothing is corrupted and no answer is
// wrong; what is wrong is the message.
//
// So a reader waits the window out instead of reporting it, and only while a
// swap is actually in flight. Everything else — a missing index, a deleted
// file, a typo in DEJA_INDEX_DIR — keeps failing at once with the message it
// already has.
const (
	swapWindowTries = 10
	swapWindowWait  = 20 * time.Millisecond
)

// waitOutSwapWindow is the pause a reader takes before looking again. It is a
// variable so a test can stand where the pause is instead of racing a
// goroutine against it: the point of those tests is what the second read sees,
// not which goroutine the scheduler picks (#1782).
var waitOutSwapWindow = func() { time.Sleep(swapWindowWait) }

var (
	openRawIndexFile = openPinnedIndexFile
	statRawIndexFile = statPinnedIndexFile
	readRawIndexDir  = readPinnedIndexDir
)

type pinnedDirRoot struct {
	dirFI os.FileInfo
	root  *os.Root
	refs  atomic.Int32
}

func (p *pinnedDirRoot) retain() bool {
	for {
		cur := p.refs.Load()
		if cur <= 0 {
			return false
		}
		if p.refs.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (p *pinnedDirRoot) release() {
	if p == nil {
		return
	}
	if p.refs.Add(-1) == 0 && p.root != nil {
		_ = p.root.Close()
	}
}

var (
	pinnedRootsMu sync.Mutex
	pinnedRoots   = map[string]*pinnedDirRoot{}
)

func rotatePinnedDirRoot(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	norm := normSnapshotDir(dir)
	if norm == "" {
		return
	}
	pinnedRootsMu.Lock()
	old := pinnedRoots[norm]
	delete(pinnedRoots, norm)
	pinnedRootsMu.Unlock()
	old.release()
}

func resetPinnedDirRoots() {
	if runtime.GOOS == "windows" {
		return
	}
	pinnedRootsMu.Lock()
	old := make([]*pinnedDirRoot, 0, len(pinnedRoots))
	for k, p := range pinnedRoots {
		old = append(old, p)
		delete(pinnedRoots, k)
	}
	pinnedRootsMu.Unlock()
	for _, p := range old {
		p.release()
	}
}

func acquirePinnedDirRoot(rootDir string, replace *pinnedDirRoot) (*pinnedDirRoot, error) {
	norm := normSnapshotDir(rootDir)
	pinnedRootsMu.Lock()
	cur := pinnedRoots[norm]
	if cur != nil && cur != replace && cur.retain() {
		pinnedRootsMu.Unlock()
		return cur, nil
	}
	pinnedRootsMu.Unlock()

	fi, err := os.Stat(rootDir)
	if err != nil {
		return nil, err
	}
	warmFileIdentity(fi)
	r, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	fresh := &pinnedDirRoot{dirFI: fi, root: r}
	fresh.refs.Store(2) // 1 for pinnedRoots[norm] + 1 for caller

	var retired *pinnedDirRoot
	pinnedRootsMu.Lock()
	existing := pinnedRoots[norm]
	if existing != nil && existing != replace && os.SameFile(existing.dirFI, fi) && existing.retain() {
		pinnedRootsMu.Unlock()
		_ = r.Close()
		return existing, nil
	}
	retired = existing
	if len(pinnedRoots) >= maxCachedSnapshots*2 && retired == nil {
		for k, old := range pinnedRoots {
			retired = old
			delete(pinnedRoots, k)
			break
		}
	}
	pinnedRoots[norm] = fresh
	pinnedRootsMu.Unlock()
	retired.release()
	return fresh, nil
}

func splitIndexRootRel(path string) (rootDir, rel string, ok bool) {
	clean := filepath.Clean(path)
	dir := filepath.Dir(clean)
	base := filepath.Base(clean)
	if base == "" || base == "." || base == ".." || dir == clean {
		return "", "", false
	}
	if base == "buckets" {
		return dir, "buckets", true
	}
	if filepath.Base(dir) == "buckets" {
		parent := filepath.Dir(dir)
		if parent != "" && parent != dir {
			return parent, filepath.Join("buckets", base), true
		}
	}
	parent := filepath.Dir(dir)
	if parent != "" && parent != dir && filepath.Base(parent) == "buckets" {
		grand := filepath.Dir(parent)
		if grand != "" && grand != parent {
			return grand, filepath.Join("buckets", filepath.Base(dir), base), true
		}
	}
	return dir, base, true
}

func withPinnedRoot[T any](rootDir string, fn func(*os.Root) (T, error)) (T, error) {
	var zero T
	if runtime.GOOS == "windows" {
		r, err := os.OpenRoot(rootDir)
		if err != nil {
			return zero, err
		}
		v, ferr := fn(r)
		_ = r.Close()
		return v, ferr
	}
	pin, err := acquirePinnedDirRoot(rootDir, nil)
	if err != nil {
		return zero, err
	}
	v, ferr := fn(pin.root)
	if ferr == nil {
		pin.release()
		return v, nil
	}
	// If the directory inode on disk rotated since pin was opened (for example,
	// swapIndexDir + clearParked unlinked files inside the retired dir.old),
	// refresh the pinned dirfd once against the live directory.
	fi, serr := os.Stat(rootDir)
	if serr != nil || os.SameFile(fi, pin.dirFI) {
		pin.release()
		return zero, ferr
	}
	fresh, rerr := acquirePinnedDirRoot(rootDir, pin)
	pin.release()
	if rerr != nil {
		return zero, ferr
	}
	defer fresh.release()
	return fn(fresh.root)
}

// resolveInRootAbsSymlink maps an absolute symlink whose target stays strictly
// beneath rootDir back to an in-root relative path so r.Open/r.Stat can follow
// it while still enforcing os.Root kernel confinement.
func resolveInRootAbsSymlink(r *os.Root, rootDir, rel string) (string, bool) {
	target, err := r.Readlink(rel)
	if err != nil || !filepath.IsAbs(target) {
		return "", false
	}
	inRoot, err := filepath.Rel(filepath.Clean(rootDir), filepath.Clean(target))
	if err != nil || inRoot == "." || !filepath.IsLocal(inRoot) {
		return "", false
	}
	return inRoot, true
}

// openPinnedIndexFile opens path through a generation-pinned os.OpenRoot dirfd
// (confining <dir>/<file> and <dir>/buckets/** against symlink escapes and
// mid-query directory renames during swapIndexDir).
func openPinnedIndexFile(path string) (*os.File, error) {
	rootDir, rel, ok := splitIndexRootRel(path)
	if !ok {
		return os.Open(path)
	}
	return withPinnedRoot(rootDir, func(r *os.Root) (*os.File, error) {
		cur := rel
		for range 4 {
			f, err := r.Open(cur)
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				return f, err
			}
			next, resolved := resolveInRootAbsSymlink(r, rootDir, cur)
			if !resolved {
				return nil, err
			}
			cur = next
		}
		return r.Open(cur)
	})
}

func statPinnedIndexFile(path string) (os.FileInfo, error) {
	rootDir, rel, ok := splitIndexRootRel(path)
	if !ok {
		return os.Stat(path)
	}
	return withPinnedRoot(rootDir, func(r *os.Root) (os.FileInfo, error) {
		cur := rel
		for range 4 {
			fi, err := r.Stat(cur)
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				return fi, err
			}
			next, resolved := resolveInRootAbsSymlink(r, rootDir, cur)
			if !resolved {
				return nil, err
			}
			cur = next
		}
		return r.Stat(cur)
	})
}

func readPinnedIndexDir(path string) ([]os.DirEntry, error) {
	rootDir, rel, ok := splitIndexRootRel(path)
	if !ok {
		return os.ReadDir(path)
	}
	slashRel := filepath.ToSlash(rel)
	return withPinnedRoot(rootDir, func(r *os.Root) ([]os.DirEntry, error) {
		return fs.ReadDir(r.FS(), slashRel)
	})
}

func isSwapTransient(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || renameHeldOpen(err)
}

func waitSwapWindow[T any](path string, op func(string) (T, error)) (T, error) {
	var zero T
	v, err := op(path)
	if err == nil || !isSwapTransient(err) {
		return v, err
	}
	// Observe the state first, then try the path. Both orders were wrong the
	// other way round: checking after a failed open gave up on a swap that had
	// just finished, so the reader was handed the very ENOENT this exists to
	// absorb. Reading the state first makes the miss decidable — if no swap was
	// in flight when we looked and the file is still not there (nor held open
	// by Windows), it is not coming.
	for range swapWindowTries {
		inFlight := swapInFlight(path)
		v2, err2 := op(path)
		if err2 == nil {
			return v2, nil
		}
		err = err2
		if !isSwapTransient(err) {
			return zero, err
		}
		if !renameHeldOpen(err) && !inFlight {
			return zero, err
		}
		waitOutSwapWindow()
	}
	return zero, err
}

// openIndexFile is os.Open for a file inside the index directory.
func openIndexFile(path string) (*os.File, error) {
	if err := ensureVaultUnlocked(vaultDirForFile(path)); err != nil {
		return nil, err
	}
	return openIndexFileRaw(path)
}

func openIndexFileRaw(path string) (*os.File, error) {
	return waitSwapWindow(path, openRawIndexFile)
}

// statIndexFile is os.Stat for a file inside the index directory, waiting out a
// swap the same way openIndexFile does.
//
// "Is there an index" is asked by every hook before it serves anything, and
// during the swap the answer was no — measured at 894 of 18912 asks while
// rebuilds ran. The hook then asked for another rebuild and returned without
// recall, so a prompt submitted in that window lost its memory because a
// directory was missing for a millisecond (#1319).
func statIndexFile(path string) (os.FileInfo, error) {
	return waitSwapWindow(path, statRawIndexFile)
}

func readIndexDir(path string) ([]os.DirEntry, error) {
	return waitSwapWindow(path, readRawIndexDir)
}

// swapInFlight reports whether a directory on the way to path has been renamed
// aside and not yet replaced: gone from where it belongs, and sitting at its
// ".old" parking spot, or one past it (see swapIndexDir).
//
// Both halves are needed. The parking spot alone survives a crashed swap until
// the next build clears it, and waiting on that would tax every read on a
// machine whose index is otherwise fine. Two levels cover records.bin and
// manifest.gob directly in the index directory, and the bucket files one level
// below it.
func swapInFlight(path string) bool {
	d := filepath.Dir(path)
	for range 2 {
		if len(parkedDirs(d)) > 0 {
			if _, err := os.Stat(d); errors.Is(err, fs.ErrNotExist) {
				return true
			}
		}
		d = filepath.Dir(d)
	}
	return false
}
