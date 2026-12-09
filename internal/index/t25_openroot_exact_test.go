package index

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/query"
)

func TestOpenIndexFileRejectsSymlinkEscapeViaOpenRoot(t *testing.T) {
	outer := t.TempDir()
	outsideFile := filepath.Join(outer, "outside-secret.bin")
	if err := os.WriteFile(outsideFile, []byte("secret-outside-root"), 0o600); err != nil {
		t.Fatal(err)
	}

	idxDir := filepath.Join(outer, "index.db")
	bucketsDir := filepath.Join(idxDir, "buckets")
	if err := os.MkdirAll(bucketsDir, 0o700); err != nil {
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

	// 1. Direct symlink inside indexDir -> outsideFile must be rejected by os.OpenRoot.
	symTop := filepath.Join(idxDir, "escaped.bin")
	if err := os.Symlink(outsideFile, symTop); err != nil {
		t.Fatalf("os.Symlink top: %v", err)
	}
	if f2, err := openIndexFile(symTop); err == nil {
		_ = f2.Close()
		t.Fatalf("openIndexFile(%q) followed symlink outside index root", symTop)
	}

	// 2. Symlink inside indexDir/buckets -> outsideFile must also be rejected by os.OpenRoot.
	symBucket := filepath.Join(bucketsDir, "ab.bin")
	if err := os.Symlink(outsideFile, symBucket); err != nil {
		t.Fatalf("os.Symlink bucket: %v", err)
	}
	if f3, err := openIndexFile(symBucket); err == nil {
		_ = f3.Close()
		t.Fatalf("openIndexFile(%q) followed bucket symlink outside index root", symBucket)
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

	prevIdle := derivedCacheIdle
	derivedCacheIdle = 25 * time.Millisecond
	t.Cleanup(func() { derivedCacheIdle = prevIdle })

	dir := filepath.Join(t.TempDir(), "index.db")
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

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snapshots.mu.Lock()
		cur := snapshots.byDir[normSnapshotDir(dir)]
		cleared := cur != nil && !cur.catalogOK && cur.catalogIdx == nil && len(cur.byPath) == 0
		snapshots.mu.Unlock()
		if cleared {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected idle derived catalogIdx and byPath to be evicted")
}
