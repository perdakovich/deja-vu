package index

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/atomicfile"
	"github.com/vshulcz/deja-vu/internal/query"
)

func TestOpenRecordSnapshotDefersInPlaceScrubUntilClosed(t *testing.T) {
	proj, inc := replaceStore(t, 12)
	snap, err := OpenRecordSnapshot(inc)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = snap.Close() }()

	var pinned []OffsetRecord
	if walkErr := snap.WalkRecords(func(r OffsetRecord) error {
		pinned = append(pinned, r)
		return nil
	}); walkErr != nil {
		t.Fatal(walkErr)
	}
	if len(pinned) == 0 {
		t.Fatal("control: snapshot walked zero records")
	}

	// Capture one record from s007 that the replacing pass is about to mark dead.
	var s007Rec OffsetRecord
	for _, r := range pinned {
		if r.Record.Key == "claude:s007" {
			s007Rec = r
			break
		}
	}
	if s007Rec.Record.Key == "" {
		t.Fatal("control: no claude:s007 record in pinned snapshot")
	}

	// Replace s007 via appending replacePass while snap holds the shared inode.
	inodeBefore := indexFiles(t, inc)["records.bin"]
	rewriteSession(t, proj, "s007")
	parityPass(t, inc, false)
	if !os.SameFile(inodeBefore, indexFiles(t, inc)["records.bin"]) {
		t.Fatal("control: replacePass rewrote records.bin instead of appending")
	}

	// Scrub must have been deferred: scrub.pending stays on disk, leftBehind
	// reports false while busy, and the pinned snapshot still reads the exact
	// original record unchanged.
	if _, statErr := os.Stat(filepath.Join(inc, scrubPendingFile)); statErr != nil {
		t.Fatalf("expected %s to remain while RecordSnapshot is open: %v", scrubPendingFile, statErr)
	}
	if leftBehind(inc) {
		t.Fatal("leftBehind returned true for scrub.pending while RecordSnapshot is active")
	}

	if runtime.GOOS != "windows" {
		loaded, readErr := snap.ReadRecordsAt([]int64{s007Rec.Offset})
		if readErr != nil {
			t.Fatalf("ReadRecordsAt on pinned snapshot during active scrub deferral: %v", readErr)
		}
		if len(loaded) != 1 || loaded[0].Record.Key != s007Rec.Record.Key || loaded[0].Record.Role != s007Rec.Record.Role || loaded[0].Record.Text != s007Rec.Record.Text {
			t.Fatalf("pinned record mutated under active RecordSnapshot: got %+v, want %+v", loaded, s007Rec)
		}
	}

	// Taking the index lock while snap is still open must also leave scrub.pending intact.
	unlockBusy, lockErr := lockDir(inc)
	if lockErr != nil {
		t.Fatal(lockErr)
	}
	unlockBusy()
	if _, statErr := os.Stat(filepath.Join(inc, scrubPendingFile)); statErr != nil {
		t.Fatalf("recoverScrub scrubbed while RecordSnapshot was still open: %v", statErr)
	}

	// Closing snap twice must be idempotent and unblock deferred scrub recovery.
	if closeErr := snap.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if closeErr := snap.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if activeRecordSnapshots.Load() != 0 {
		t.Fatalf("activeRecordSnapshots = %d after idempotent Close, want 0", activeRecordSnapshots.Load())
	}
	if !leftBehind(inc) {
		t.Fatal("leftBehind returned false for scrub.pending after RecordSnapshot closed")
	}

	SweepStaleTmp(inc)
	if _, statErr := os.Stat(filepath.Join(inc, scrubPendingFile)); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s to be removed after snapshot closed and SweepStaleTmp ran, stat err=%v", scrubPendingFile, statErr)
	}
	sameAsRebuild(t, inc)
}

func TestEmbedLockDefersInPlaceScrubAcrossProcesses(t *testing.T) {
	proj, inc := replaceStore(t, 12)
	secret := "xprocembedlocksecret"
	p := filepath.Join(proj, "s007.jsonl")
	later := time.Now().Add(time.Minute)
	parityWrite(t, p, replaceBody("s007", secret), false)
	_ = os.Chtimes(p, later, later)
	parityPass(t, inc, false)

	// Hold the exact cross-process embed lock path used by internal/embed/sidecar.go.
	embedLockPath := strings.TrimSuffix(inc, string(os.PathSeparator)) + ".vectors.bin.lock"
	release, ok, busy := atomicfile.TakeAdvisoryLock(embedLockPath, false)
	if !ok || busy {
		t.Fatalf("TakeAdvisoryLock(%s): ok=%v busy=%v", embedLockPath, ok, busy)
	}
	defer release()

	if !embedLockHeld(inc) {
		t.Fatal("embedLockHeld returned false while embed lock is held")
	}

	// Rewrite s007 removing secret; appending pass must defer scrubbing.
	later = later.Add(2 * time.Second)
	parityWrite(t, p, replaceBody("s007", ""), false)
	_ = os.Chtimes(p, later, later)
	parityPass(t, inc, false)

	if _, statErr := os.Stat(filepath.Join(inc, scrubPendingFile)); statErr != nil {
		t.Fatalf("expected %s to remain while embed lock is held: %v", scrubPendingFile, statErr)
	}
	if leftBehind(inc) {
		t.Fatal("leftBehind returned true for scrub.pending while embed lock is held")
	}
	logPath := filepath.Join(inc, "records.bin")
	if b, readErr := os.ReadFile(logPath); readErr != nil || !bytes.Contains(b, []byte(secret)) {
		t.Fatalf("expected dead record payload to remain unzeroed while embed lock is held (readErr=%v)", readErr)
	}

	// Releasing the embed lock allows recovery to finish scrubbing cleanly.
	release()
	if embedLockHeld(inc) {
		t.Fatal("embedLockHeld returned true after releasing embed lock")
	}
	SweepStaleTmp(inc)
	if _, statErr := os.Stat(filepath.Join(inc, scrubPendingFile)); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s to be removed after embed lock released, stat err=%v", scrubPendingFile, statErr)
	}
	if b, readErr := os.ReadFile(logPath); readErr != nil || bytes.Contains(b, []byte(secret)) {
		t.Fatalf("expected secret to be scrubbed after embed lock released (readErr=%v)", readErr)
	}
	sameAsRebuild(t, inc)
}

func TestKeepFreshCooldownHoldsAcrossStampChanges(t *testing.T) {
	prevCooldown := keepOnStaleCooldown
	keepOnStaleCooldown = 250 * time.Millisecond
	defer func() { keepOnStaleCooldown = prevCooldown }()

	dir, path := keepFreshStore(t)
	var handed atomic.Int32
	stop := KeepFresh(dir, time.Hour, func() { handed.Add(1) }, io.Discard)
	defer stop()
	k := keptFresh(dir)
	waitUntil(t, "initial check", k.checkedOnce)

	// Trigger first stale verdict via file removal -> onStale fires once.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	kickKeeper(k)
	if n := handed.Load(); n != 1 {
		t.Fatalf("first stale check called onStale %d times, want 1", n)
	}

	// Publish a new index (bumping Stamp) and immediately create another rewrite-grade
	// change within keepOnStaleCooldown: cooldown must hold across the stamp change.
	writeLines(t, path, claudeLine("s2", "2026-01-02T00:00:00Z", "fresh session after warmup"))
	if err := EnsureForSearch(dir, query.Options{All: true}, true, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	kickKeeper(k)
	if n := handed.Load(); n != 1 {
		t.Fatalf("onStale fired %d times during cooldown after stamp bump, want 1", n)
	}

	// Once cooldown expires, the next check calls onStale again.
	time.Sleep(300 * time.Millisecond)
	kickKeeper(k)
	if n := handed.Load(); n != 2 {
		t.Fatalf("onStale fired %d times after cooldown expired, want 2", n)
	}
}

func TestCompactionHysteresisLargeVsSmallStores(t *testing.T) {
	prevMin := compactionCooldownMinBytes
	prevCooldown := compactionCooldown
	defer func() {
		compactionCooldownMinBytes = prevMin
		compactionCooldown = prevCooldown
	}()
	compactionCooldownMinBytes = 64 << 20
	compactionCooldown = 30 * time.Minute

	recentGen := time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339Nano)
	oldGen := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)

	cases := []struct {
		name string
		m    Manifest
		want bool // true = exceeds compact limit (force full rewrite)
	}{
		{
			name: "small store below 25pct stays appending",
			m:    Manifest{RecordsSize: 10 << 20, DeadBytes: 2 << 20, Generation: recentGen},
			want: false,
		},
		{
			name: "small store over 25pct compacts even with recent generation",
			m:    Manifest{RecordsSize: 10 << 20, DeadBytes: 3 << 20, Generation: recentGen},
			want: true,
		},
		{
			name: "large store at 35pct dead within cooldown stays appending",
			m:    Manifest{RecordsSize: 100 << 20, DeadBytes: 35 << 20, Generation: recentGen},
			want: false,
		},
		{
			name: "large store at 50pct dead within cooldown stays appending",
			m:    Manifest{RecordsSize: 100 << 20, DeadBytes: 50 << 20, Generation: recentGen},
			want: false,
		},
		{
			name: "large store over 50pct dead within cooldown forces rewrite",
			m:    Manifest{RecordsSize: 100 << 20, DeadBytes: 51 << 20, Generation: recentGen},
			want: true,
		},
		{
			name: "large store at 35pct dead after cooldown forces rewrite",
			m:    Manifest{RecordsSize: 100 << 20, DeadBytes: 35 << 20, Generation: oldGen},
			want: true,
		},
		{
			name: "large store with unparseable generation uses 25pct limit",
			m:    Manifest{RecordsSize: 100 << 20, DeadBytes: 35 << 20, Generation: "not-a-timestamp"},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deadBytesExceedCompactLimit(tc.m); got != tc.want {
				t.Fatalf("deadBytesExceedCompactLimit(%+v) = %v, want %v", tc.m, got, tc.want)
			}
		})
	}
}
