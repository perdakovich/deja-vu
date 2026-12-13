package index

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/query"
)

func createSymlinkOrNoteWindows(t *testing.T, target, link string) bool {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Logf("symlink privileges unavailable on Windows, skipping symlink assertion: %v", err)
			return false
		}
		t.Fatalf("os.Symlink(%q -> %q): %v", link, target, err)
	}
	return true
}

func TestOpenIndexFileRejectsSymlinkEscapeViaOpenRoot(t *testing.T) {
	outer := t.TempDir()
	outsideFile := filepath.Join(outer, "outside-secret.bin")
	if err := os.WriteFile(outsideFile, []byte("secret-outside-root"), 0o600); err != nil {
		t.Fatal(err)
	}

	idxDir := filepath.Join(outer, "index.db")
	bucketsDir := filepath.Join(idxDir, "buckets")
	subBucketDir := filepath.Join(bucketsDir, "0a")
	if err := os.MkdirAll(subBucketDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legitFile := filepath.Join(idxDir, "legit.bin")
	if err := os.WriteFile(legitFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openIndexFile(legitFile)
	if err != nil {
		t.Fatalf("openIndexFile(legit): %v", err)
	}
	_ = f.Close()
	if _, err := statIndexFile(legitFile); err != nil {
		t.Fatalf("statIndexFile(legit): %v", err)
	}
	if entries, err := readIndexDir(bucketsDir); err != nil || len(entries) != 1 {
		t.Fatalf("readIndexDir(buckets) = %d entries, err=%v", len(entries), err)
	}

	// 1. Direct symlink inside indexDir -> outsideFile must be rejected by openIndexFile & statIndexFile.
	symTop := filepath.Join(idxDir, "escaped.bin")
	if !createSymlinkOrNoteWindows(t, outsideFile, symTop) {
		return
	}
	if f2, err := openIndexFile(symTop); err == nil {
		_ = f2.Close()
		t.Fatalf("openIndexFile(%q) followed symlink outside index root", symTop)
	}
	if _, err := statIndexFile(symTop); err == nil {
		t.Fatalf("statIndexFile(%q) followed symlink outside index root", symTop)
	}

	// 2. Symlinks inside indexDir/buckets and indexDir/buckets/0a -> outsideFile must also be rejected.
	symBucket := filepath.Join(bucketsDir, "ab.bin")
	if !createSymlinkOrNoteWindows(t, outsideFile, symBucket) {
		return
	}
	if f3, err := openIndexFile(symBucket); err == nil {
		_ = f3.Close()
		t.Fatalf("openIndexFile(%q) followed bucket symlink outside index root", symBucket)
	}
	symSub := filepath.Join(subBucketDir, "cd.bin")
	if !createSymlinkOrNoteWindows(t, outsideFile, symSub) {
		return
	}
	if f4, err := openIndexFile(symSub); err == nil {
		_ = f4.Close()
		t.Fatalf("openIndexFile(%q) followed sub-bucket symlink outside index root", symSub)
	}
}

func TestSearchDetailedExactOnlySkipsFuzzyTokenCatalog(t *testing.T) {
	dir := t.TempDir()
	idxDir := filepath.Join(dir, "index.db")
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	seed := []model.Session{
		{
			ID:      "s1",
			Harness: "claude",
			Project: "Projects/deja-vu",
			Started: now.Add(-time.Hour),
			Updated: now.Add(-30 * time.Minute),
			Messages: []model.Message{
				{Role: model.RoleUser, Text: "investigate connection pool retry timeout", Time: now.Add(-time.Hour)},
				{Role: model.RoleAssistant, Text: "raised pool idle timeout to 30s", Time: now.Add(-30 * time.Minute)},
			},
		},
	}
	writeTestStore(t, idxDir, seed...)

	beforeReads := catalogReads.Load()
	resMiss, err := SearchDetailed(idxDir, query.Options{
		Query:     `"deja-transmute"`,
		Role:      model.RoleUser,
		ExactOnly: true,
	})
	if err != nil {
		t.Fatalf("SearchDetailed ExactOnly miss: %v", err)
	}
	if len(resMiss.Sessions) != 0 {
		t.Fatalf("expected 0 sessions on ExactOnly miss, got %d", len(resMiss.Sessions))
	}
	if gotReads := catalogReads.Load(); gotReads != beforeReads {
		t.Fatalf("ExactOnly miss unpacked fuzzy token catalog: catalogReads %d -> %d", beforeReads, gotReads)
	}

	seed = append(seed, model.Session{
		ID:      "s2",
		Harness: "antigravity",
		Project: "Projects/deja-vu",
		Started: now.Add(-10 * time.Minute),
		Updated: now.Add(-5 * time.Minute),
		Messages: []model.Message{
			{Role: model.RoleUser, Text: "[deja-transmute: v2 op=fork src=claude:s1@T1 to=antigravity]\nContinue task", Time: now.Add(-10 * time.Minute)},
			{Role: model.RoleAssistant, Text: "Continuing from s1.", Time: now.Add(-5 * time.Minute)},
		},
	})
	writeTestStore(t, idxDir, seed...)

	beforeHitReads := catalogReads.Load()
	resHit, err := SearchDetailed(idxDir, query.Options{
		Query:     `"deja-transmute"`,
		Role:      model.RoleUser,
		ExactOnly: true,
	})
	if err != nil {
		t.Fatalf("SearchDetailed ExactOnly hit: %v", err)
	}
	if len(resHit.Sessions) != 1 || resHit.Sessions[0].ID != "s2" {
		t.Fatalf("expected ExactOnly hit s2, got %+v", resHit.Sessions)
	}
	if gotReads := catalogReads.Load(); gotReads != beforeHitReads {
		t.Fatalf("ExactOnly hit unpacked fuzzy token catalog: catalogReads %d -> %d", beforeHitReads, gotReads)
	}
}

func TestSnapshotDerivedBucketCapAndIdleEviction(t *testing.T) {
	resetAllSnapshots()
	t.Cleanup(resetAllSnapshots)

	dir := filepath.Join(t.TempDir(), "index.db")
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	writeTestStore(t, dir, model.Session{
		Harness: "claude",
		ID:      "s-warm",
		Project: "proj",
		Started: now,
		Updated: now,
		Messages: []model.Message{
			{Role: model.RoleUser, Text: "keep warm manifest across TrimDerivedCaches", Time: now},
		},
	})

	sharedA, err := AllMetaShared(dir)
	if err != nil || len(sharedA) != 1 {
		t.Fatalf("AllMetaShared initial: len=%d err=%v", len(sharedA), err)
	}
	manCached, err := readManifestCached(dir)
	if err != nil || len(manCached.Sessions) != 1 {
		t.Fatalf("readManifestCached: len=%d err=%v", len(manCached.Sessions), err)
	}
	pub := publishedManifest.Load()
	if pub == nil || !sameTable(pub.m.Sessions, manCached.Sessions) {
		t.Fatal("expected publishedManifest and readManifestCached to share identical RCU backing map")
	}

	snapshots.mu.Lock()
	snap := snapshots.getOrCreateLocked(normSnapshotDir(dir))
	epoch := snap.epoch
	snapshots.mu.Unlock()

	if !storeCatalogAtEpoch(dir, epoch, "sig-1", newTokenIndex(map[string]bool{"alpha": true})) {
		t.Fatal("storeCatalogAtEpoch failed")
	}
	for i := range maxCachedBucketDirs + 16 {
		p := filepath.Join(dir, "buckets", fmt.Sprintf("b%03d.bin", i))
		if !storeBucketDirAtEpoch(dir, epoch, p, &cachedBucketDir{}) {
			t.Fatalf("storeBucketDirAtEpoch(%d) failed", i)
		}
	}
	if got := len(cachedBucketDirs(dir)); got > maxCachedBucketDirs {
		t.Fatalf("cachedBucketDirs len = %d, want <= %d", got, maxCachedBucketDirs)
	}

	// Verify dropBucketDirs clears byPathOrder alongside byPath so subsequent
	// insertions are not prematurely evicted by stale FIFO entries.
	dropBucketDirs(dir)
	snapshots.mu.Lock()
	epochAfterDrop := snapshots.getOrCreateLocked(normSnapshotDir(dir)).epoch
	snapshots.mu.Unlock()
	pA := filepath.Join(dir, "buckets", "b020.bin")
	pB := filepath.Join(dir, "buckets", "b021.bin")
	if !storeBucketDirAtEpoch(dir, epochAfterDrop, pA, &cachedBucketDir{}) ||
		!storeBucketDirAtEpoch(dir, epochAfterDrop, pB, &cachedBucketDir{}) {
		t.Fatal("storeBucketDirAtEpoch after dropBucketDirs failed")
	}
	if got := len(cachedBucketDirs(dir)); got != 2 {
		t.Fatalf("cachedBucketDirs len after dropBucketDirs + 2 inserts = %d, want 2", got)
	}

	// TrimDerivedCaches must evict derived catalogIdx/byPath while preserving the
	// shared RCU manifest warm across idle turns (#5386).
	if !storeCatalogAtEpoch(dir, epochAfterDrop, "sig-2", newTokenIndex(map[string]bool{"beta": true})) {
		t.Fatal("storeCatalogAtEpoch after drop failed")
	}
	TrimDerivedCaches(dir)

	snapshots.mu.Lock()
	cur := snapshots.byDir[normSnapshotDir(dir)]
	derivedCleared := cur != nil && !cur.catalogOK && cur.catalogIdx == nil && len(cur.byPath) == 0 && len(cur.byPathOrder) == 0
	manifestKept := cur != nil && cur.manifestOK && publishedManifest.Load() != nil
	snapshots.mu.Unlock()
	if !derivedCleared {
		t.Fatal("expected TrimDerivedCaches to clear catalogIdx, byPath, and byPathOrder")
	}
	if !manifestKept {
		t.Fatal("expected TrimDerivedCaches to preserve warm RCU manifest (#5386)")
	}
	sharedB, err := AllMetaShared(dir)
	if err != nil || len(sharedB) != 1 || &sharedB[0] != &sharedA[0] {
		t.Fatal("expected AllMetaShared after TrimDerivedCaches to reuse the same RCU manifest slice")
	}
}
