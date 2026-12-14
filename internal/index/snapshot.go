package index

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// maxCachedSnapshots bounds how many distinct index directories stay warm in memory.
const (
	maxCachedSnapshots  = 4
	maxCachedBucketDirs = 48
)

var lastScavengeNs atomic.Int64

type rcuManifestSnapshot struct {
	norm     string
	fi       os.FileInfo
	sessions os.FileInfo
	m        Manifest
	views    *metaViews
}

var publishedManifest atomic.Pointer[rcuManifestSnapshot]

func publishRCUManifest(norm string, fi, si os.FileInfo, m Manifest, views *metaViews) {
	if norm == "" || fi == nil || si == nil {
		return
	}
	publishedManifest.Store(&rcuManifestSnapshot{
		norm:     norm,
		fi:       fi,
		sessions: si,
		m:        m,
		views:    views,
	})
}

func clearRCUManifest(norm string) {
	cur := publishedManifest.Load()
	if cur != nil && (norm == "" || cur.norm == norm) {
		publishedManifest.CompareAndSwap(cur, nil)
	}
}

func scavengeIdleHeap() {
	now := time.Now().UnixNano()
	prev := lastScavengeNs.Load()
	if now-prev < int64(3*time.Second) || !lastScavengeNs.CompareAndSwap(prev, now) {
		return
	}
	runtime.GC()
	debug.FreeOSMemory()
}

// ScavengeIdleHeap triggers a debounced GC and OS page release so multiple idle
// cache timers firing close together do not run back-to-back stop-the-world sweeps.
func ScavengeIdleHeap() {
	scavengeIdleHeap()
}

// indexSnapshot holds all cached manifest and derived state for one index
// directory at a single monotonic epoch.
type indexSnapshot struct {
	epoch uint64

	fi           os.FileInfo
	sessions     os.FileInfo
	m            Manifest
	manifestOK   bool
	views        *metaViews
	tombGlobalFI os.FileInfo
	tombMirrorFI os.FileInfo
	visibleOK    bool
	visibleM     Manifest
	visibleViews *metaViews

	catalogSig string
	catalogIdx *tokenIndex
	catalogOK  bool

	byPath      map[string]*cachedBucketDir
	byPathOrder []string

	cooccurStat os.FileInfo
	cooccurMap  map[string][]string

	fixesFI    os.FileInfo
	fixesPairs []FixPair
	fixesOK    bool

	fileCountTarget string
	fileCountMtime  int64
	fileCount       int
	fileCountOK     bool
}

func (s *indexSnapshot) clearHeavyDerived() {
	s.catalogSig, s.catalogIdx, s.catalogOK = "", nil, false
	s.byPath = nil
	s.byPathOrder = nil
}

func (s *indexSnapshot) clearDerived() {
	s.clearHeavyDerived()
	s.cooccurStat, s.cooccurMap = nil, nil
	s.fixesFI, s.fixesPairs, s.fixesOK = nil, nil, false
	s.fileCountTarget, s.fileCountMtime, s.fileCount, s.fileCountOK = "", 0, 0, false
	s.tombGlobalFI, s.tombMirrorFI = nil, nil
	s.visibleM, s.visibleOK, s.visibleViews = Manifest{}, false, nil
}

func (s *indexSnapshot) clearAll() {
	s.fi, s.sessions, s.m, s.manifestOK, s.views = nil, nil, Manifest{}, false, nil
	s.clearDerived()
}

func (s *indexSnapshot) hasDerived() bool {
	return s.catalogOK ||
		len(s.byPath) > 0 ||
		s.cooccurStat != nil ||
		s.cooccurMap != nil ||
		s.fixesOK ||
		s.fileCountOK ||
		s.visibleOK
}

// snapshotStore manages per-directory indexSnapshot entries and monotonic epochs.
type snapshotStore struct {
	mu    sync.Mutex
	seq   uint64
	order []string
	byDir map[string]*indexSnapshot
}

// snapshots is the unified per-directory cache store for internal/index.
var snapshots = snapshotStore{byDir: map[string]*indexSnapshot{}}

func normSnapshotDir(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Clean(dir)
}

func indexDirForBucketsPath(p string) (indexDir, target string) {
	clean := normSnapshotDir(p)
	if clean == "" {
		return "", ""
	}
	if filepath.Base(clean) == "buckets" {
		return filepath.Dir(clean), clean
	}
	return clean, clean
}

func (s *snapshotStore) nextEpochLocked() uint64 {
	s.seq++
	return s.seq
}

func (s *snapshotStore) touchLocked(norm string) {
	if norm == "" {
		return
	}
	for i, d := range s.order {
		if d == norm {
			if i == len(s.order)-1 {
				return
			}
			copy(s.order[i:], s.order[i+1:])
			s.order[len(s.order)-1] = norm
			return
		}
	}
	s.order = append(s.order, norm)
	for len(s.order) > maxCachedSnapshots {
		oldest := s.order[0]
		s.order = s.order[1:]
		clearRCUManifest(oldest)
		rotatePinnedDirRoot(oldest)
		delete(s.byDir, oldest)
	}
}

func (s *snapshotStore) touchLockedEvicted(norm string) []string {
	if norm == "" {
		return nil
	}
	for i, d := range s.order {
		if d == norm {
			if i == len(s.order)-1 {
				return nil
			}
			copy(s.order[i:], s.order[i+1:])
			s.order[len(s.order)-1] = norm
			return nil
		}
	}
	s.order = append(s.order, norm)
	var evicted []string
	for len(s.order) > maxCachedSnapshots {
		oldest := s.order[0]
		s.order = s.order[1:]
		clearRCUManifest(oldest)
		rotatePinnedDirRoot(oldest)
		delete(s.byDir, oldest)
		evicted = append(evicted, oldest)
	}
	return evicted
}

func dropEvictedDerivedCaches(dirs []string) {
	for _, d := range dirs {
		dropSubBucketDirCache(d)
		dropRecordOffsetsCache(d)
		dropTermDFCache(d)
	}
}

func (s *snapshotStore) getOrCreateLocked(norm string) *indexSnapshot {
	if norm == "" {
		return &indexSnapshot{epoch: s.nextEpochLocked()}
	}
	if snap := s.byDir[norm]; snap != nil {
		return snap
	}
	snap := &indexSnapshot{epoch: s.nextEpochLocked()}
	s.byDir[norm] = snap
	s.touchLocked(norm)
	return snap
}

func snapshotEpoch(dir string) uint64 {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return 0
	}
	snapshots.mu.Lock()
	defer snapshots.mu.Unlock()
	snap := snapshots.byDir[norm]
	if snap == nil {
		return 0
	}
	return snap.epoch
}

func invalidateSnapshot(dir string) {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return
	}
	clearRCUManifest(norm)
	rotatePinnedDirRoot(norm)
	dropSubBucketDirCache(norm)
	dropRecordOffsetsCache(norm)
	dropTermDFCache(norm)
	snapshots.mu.Lock()
	snap := snapshots.getOrCreateLocked(norm)
	snap.clearAll()
	snap.epoch = snapshots.nextEpochLocked()
	evicted := snapshots.touchLockedEvicted(norm)
	snapshots.mu.Unlock()
	dropEvictedDerivedCaches(evicted)
}

func invalidateDerivedSnapshot(dir string) {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return
	}
	dropSubBucketDirCache(norm)
	dropRecordOffsetsCache(norm)
	dropTermDFCache(norm)
	snapshots.mu.Lock()
	snap := snapshots.getOrCreateLocked(norm)
	snap.clearDerived()
	snap.epoch = snapshots.nextEpochLocked()
	evicted := snapshots.touchLockedEvicted(norm)
	snapshots.mu.Unlock()
	dropEvictedDerivedCaches(evicted)
}

func moveSnapshot(tmp, dir string) {
	src := normSnapshotDir(tmp)
	dst := normSnapshotDir(dir)
	clearRCUManifest(src)
	clearRCUManifest(dst)
	rotatePinnedDirRoot(src)
	rotatePinnedDirRoot(dst)
	dropSubBucketDirCache(src)
	dropSubBucketDirCache(dst)
	dropRecordOffsetsCache(src)
	dropRecordOffsetsCache(dst)
	dropTermDFCache(src)
	dropTermDFCache(dst)
	snapshots.mu.Lock()
	var evicted []string
	var srcSnap *indexSnapshot
	if src != "" {
		srcSnap = snapshots.byDir[src]
		delete(snapshots.byDir, src)
		if i := slices.Index(snapshots.order, src); i >= 0 {
			snapshots.order = slices.Delete(snapshots.order, i, i+1)
		}
	}
	if dst != "" {
		dstSnap := snapshots.getOrCreateLocked(dst)
		dstSnap.clearAll()
		if srcSnap != nil && srcSnap.manifestOK {
			dstSnap.fi = srcSnap.fi
			dstSnap.sessions = srcSnap.sessions
			dstSnap.m = srcSnap.m
			dstSnap.manifestOK = true
			dstSnap.views = srcSnap.views
			publishRCUManifest(dst, dstSnap.fi, dstSnap.sessions, dstSnap.m, dstSnap.views)
		}
		dstSnap.epoch = snapshots.nextEpochLocked()
		evicted = snapshots.touchLockedEvicted(dst)
	}
	snapshots.mu.Unlock()
	dropEvictedDerivedCaches(evicted)
}

func invalidateFixesFor(dir string) {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return
	}
	snapshots.mu.Lock()
	snap := snapshots.getOrCreateLocked(norm)
	snap.fixesFI, snap.fixesPairs, snap.fixesOK = nil, nil, false
	snap.epoch = snapshots.nextEpochLocked()
	snapshots.touchLocked(norm)
	snapshots.mu.Unlock()
}

func invalidateAllFixes() {
	snapshots.mu.Lock()
	for _, snap := range snapshots.byDir {
		snap.fixesFI, snap.fixesPairs, snap.fixesOK = nil, nil, false
		snap.epoch = snapshots.nextEpochLocked()
	}
	snapshots.mu.Unlock()
}

func resetAllSnapshots() {
	clearRCUManifest("")
	resetPinnedDirRoots()
	resetSubBucketDirCache()
	resetRecordOffsetsCache()
	resetTermDFCache()
	snapshots.mu.Lock()
	snapshots.order = nil
	snapshots.byDir = map[string]*indexSnapshot{}
	snapshots.mu.Unlock()
}

func resetAllSnapshotsForTest() {
	resetAllSnapshots()
}

func cachedViewsFor(m Manifest) *metaViews {
	if pub := publishedManifest.Load(); pub != nil && pub.views != nil && sameTable(pub.views.sessions, m.Sessions) {
		return pub.views
	}
	snapshots.mu.Lock()
	for _, d := range slices.Backward(snapshots.order) {
		snap := snapshots.byDir[d]
		if snap == nil || !snap.manifestOK {
			continue
		}
		if snap.views != nil && sameTable(snap.views.sessions, m.Sessions) {
			v := snap.views
			snapshots.mu.Unlock()
			return v
		}
		if snap.visibleOK && snap.visibleViews != nil && sameTable(snap.visibleViews.sessions, m.Sessions) {
			v := snap.visibleViews
			snapshots.mu.Unlock()
			return v
		}
	}
	snapshots.mu.Unlock()
	return &metaViews{sessions: m.Sessions}
}

func invalidateTombstoneSnapshots() {
	snapshots.mu.Lock()
	for _, snap := range snapshots.byDir {
		if snap == nil {
			continue
		}
		snap.tombGlobalFI, snap.tombMirrorFI = nil, nil
		snap.visibleM, snap.visibleOK, snap.visibleViews = Manifest{}, false, nil
		snap.fixesFI, snap.fixesPairs, snap.fixesOK = nil, nil, false
	}
	snapshots.mu.Unlock()
}

func cachedBucketDirs(dir string) map[string]*cachedBucketDir {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return nil
	}
	snapshots.mu.Lock()
	defer snapshots.mu.Unlock()
	snap := snapshots.byDir[norm]
	if snap == nil || len(snap.byPath) == 0 {
		return nil
	}
	return maps.Clone(snap.byPath)
}

// warmFileIdentity resolves lazy OS file identity outside snapshots.mu so
// os.SameFile comparisons under the lock never issue syscalls (on Windows,
// os.Stat defers CreateFileW until the first os.SameFile call).
func warmFileIdentity(fi os.FileInfo) {
	if fi != nil {
		_ = os.SameFile(fi, fi)
	}
}

func storeManifestAtEpoch(dir string, wantEpoch uint64, fi, si os.FileInfo, m Manifest) bool {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return false
	}
	warmFileIdentity(fi)
	warmFileIdentity(si)
	snapshots.mu.Lock()
	snap := snapshots.byDir[norm]
	if snap == nil || snap.epoch != wantEpoch {
		snapshots.mu.Unlock()
		return false
	}
	genChanged := false
	if snap.manifestOK && (!sameGeneration(snap.fi, fi) || !sameGeneration(snap.sessions, si)) {
		snap.clearDerived()
		snap.epoch = snapshots.nextEpochLocked()
		rotatePinnedDirRoot(norm)
		genChanged = true
	}
	snap.fi, snap.sessions = fi, si
	snap.m, snap.manifestOK = m, true
	snap.views = &metaViews{sessions: m.Sessions}
	snap.tombGlobalFI, snap.tombMirrorFI = nil, nil
	snap.visibleM, snap.visibleOK, snap.visibleViews = Manifest{}, false, nil
	publishRCUManifest(norm, fi, si, m, snap.views)
	evicted := snapshots.touchLockedEvicted(norm)
	snapshots.mu.Unlock()
	if genChanged {
		dropSubBucketDirCache(norm)
		dropTermDFCache(norm)
	}
	dropEvictedDerivedCaches(evicted)
	return true
}

func snapshotIsWarm(dir string) bool {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return false
	}
	if pub := publishedManifest.Load(); pub != nil && pub.norm == norm {
		return true
	}
	snapshots.mu.Lock()
	snap := snapshots.byDir[norm]
	warm := snap != nil && (snap.manifestOK || snap.hasDerived())
	snapshots.mu.Unlock()
	return warm
}

// TrimDerivedCaches drops heavy transient posting, bucket, offset, and
// experience caches for dir while keeping the lock-free RCU Manifest warm so
// unified `deja daemon` and standalone `deja mcp` never re-decode sessions.bin
// between idle turns (#5386).
func TrimDerivedCaches(dir string) {
	norm := normSnapshotDir(dir)
	if norm != "" {
		snapshots.mu.Lock()
		if snap := snapshots.byDir[norm]; snap != nil {
			snap.clearDerived()
		}
		snapshots.mu.Unlock()
		dropSubBucketDirCache(norm)
		dropRecordOffsetsCache(norm)
		dropTermDFCache(norm)
	}
	invalidateExperienceMemo(dir)
}

// TrimCaches drops all in-memory manifest, pinned-root, bucket, and experience
// caches for dir (used on vault lock, engine shutdown, and cold keeper checks).
func TrimCaches(dir string) {
	norm := normSnapshotDir(dir)
	if norm != "" {
		clearRCUManifest(norm)
		rotatePinnedDirRoot(norm)
		snapshots.mu.Lock()
		if snap := snapshots.byDir[norm]; snap != nil {
			snap.clearAll()
		}
		snapshots.mu.Unlock()
		dropSubBucketDirCache(norm)
		dropRecordOffsetsCache(norm)
		dropTermDFCache(norm)
	}
	invalidateExperienceMemo(dir)
}

func storeCatalogAtEpoch(dir string, wantEpoch uint64, sig string, idx *tokenIndex) bool {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return false
	}
	// Deduplicate bucket directories between catalogIdx and subBucketDirCache:
	// move bucket entries into the pointer-free compact subBucketDirCache and
	// retain only paths on idx.dirs so catalogIdx does not pin hundreds of MiB
	// of duplicate []bucketEntry slices and millions of GC pointers.
	var pathOnly []bucketDir
	seededSubCache := false
	if idx != nil && len(idx.dirs) > 0 {
		snapshots.mu.Lock()
		snap := snapshots.byDir[norm]
		okEpoch := snap != nil && snap.epoch == wantEpoch
		snapshots.mu.Unlock()
		if !okEpoch {
			return false
		}
		seedSubBucketDirCache(norm, idx.dirs)
		seededSubCache = true
		pathOnly = make([]bucketDir, len(idx.dirs))
		for i, d := range idx.dirs {
			pathOnly[i] = bucketDir{path: d.path}
		}
	}
	snapshots.mu.Lock()
	snap := snapshots.byDir[norm]
	if snap == nil || snap.epoch != wantEpoch {
		snapshots.mu.Unlock()
		if seededSubCache {
			dropSubBucketDirCache(norm)
		}
		return false
	}
	if pathOnly != nil {
		idx.dirs = pathOnly
	}
	snap.catalogSig, snap.catalogIdx, snap.catalogOK = sig, idx, true
	evicted := snapshots.touchLockedEvicted(norm)
	snapshots.mu.Unlock()
	dropEvictedDerivedCaches(evicted)
	return true
}

func storeBucketDirAtEpoch(dir string, wantEpoch uint64, p string, d *cachedBucketDir) bool {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return false
	}
	if d != nil {
		warmFileIdentity(d.stat)
	}
	snapshots.mu.Lock()
	defer snapshots.mu.Unlock()
	snap := snapshots.byDir[norm]
	if snap == nil || snap.epoch != wantEpoch {
		return false
	}
	if snap.byPath == nil {
		snap.byPath = map[string]*cachedBucketDir{}
	}
	if _, exists := snap.byPath[p]; !exists {
		for len(snap.byPathOrder) >= maxCachedBucketDirs {
			evict := snap.byPathOrder[0]
			snap.byPathOrder = snap.byPathOrder[1:]
			delete(snap.byPath, evict)
		}
		snap.byPathOrder = append(snap.byPathOrder, p)
	}
	snap.byPath[p] = d
	snapshots.touchLocked(norm)
	return true
}

func storeCooccurAtEpoch(dir string, wantEpoch uint64, fi os.FileInfo, m map[string][]string) bool {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return false
	}
	warmFileIdentity(fi)
	snapshots.mu.Lock()
	defer snapshots.mu.Unlock()
	snap := snapshots.byDir[norm]
	if snap == nil || snap.epoch != wantEpoch {
		return false
	}
	snap.cooccurStat, snap.cooccurMap = fi, m
	snapshots.touchLocked(norm)
	return true
}

func storeFixesAtEpoch(dir string, wantEpoch uint64, fi os.FileInfo, pairs []FixPair) bool {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return false
	}
	warmFileIdentity(fi)
	snapshots.mu.Lock()
	defer snapshots.mu.Unlock()
	snap := snapshots.byDir[norm]
	if snap == nil || snap.epoch != wantEpoch {
		return false
	}
	snap.fixesFI, snap.fixesPairs, snap.fixesOK = fi, pairs, true
	snapshots.touchLocked(norm)
	return true
}

func storeBucketFileCountAtEpoch(dir string, wantEpoch uint64, target string, mtime int64, n int) bool {
	norm := normSnapshotDir(dir)
	if norm == "" {
		return false
	}
	snapshots.mu.Lock()
	defer snapshots.mu.Unlock()
	snap := snapshots.byDir[norm]
	if snap == nil || snap.epoch != wantEpoch {
		return false
	}
	snap.fileCountTarget, snap.fileCountMtime, snap.fileCount, snap.fileCountOK = target, mtime, n, true
	snapshots.touchLocked(norm)
	return true
}
