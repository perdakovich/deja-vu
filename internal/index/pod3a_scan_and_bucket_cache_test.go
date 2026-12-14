package index

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/query"
)

func TestScanRecordsSessionPrefixUsesRecordOffsets(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)

	ss := make([]model.Session, 0, 16)
	for i := range 15 {
		at := now.Add(-time.Duration(i+1) * time.Minute)
		ss = append(ss, model.Session{
			Harness: "claude",
			ID:      fmt.Sprintf("other-%04d-session", i),
			Project: "app",
			Started: at,
			Updated: at,
			Messages: []model.Message{
				{Role: "user", Text: fmt.Sprintf(`path C:\Windows\noise_%d in unrelated session`, i), Time: at},
			},
		})
	}
	ss = append(ss, model.Session{
		Harness: "claude",
		ID:      "04ac44e3-1111-2222-3333-444455556666",
		OrigID:  "orig-99887766",
		Project: "app",
		Started: now,
		Updated: now,
		Messages: []model.Message{
			{Role: "user", Text: `escaped backslash C:\Users\target\file.go`, Time: now},
		},
	})
	writeTestStore(t, dir, ss...)

	// Ensure recoffsets.bin exists (mirrors real index layout).
	m, err := readManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = writeRecordOffsets(dir, tablesFromManifest(m), m.RecordsSize); err != nil {
		t.Fatal(err)
	}

	// 1. Non-postings query (`\`) scoped by Session prefix must filter to ONLY the
	// matching session and use addressed recoffsets.bin reads (not whole-log scan).
	beforeOff := atomic.LoadInt64(&recordOffsetReads)
	res, err := SearchDetailed(dir, query.Options{Query: `\`, Session: "04ac44e3"})
	if err != nil {
		t.Fatalf("SearchDetailed(session prefix): %v", err)
	}
	if len(res.Sessions) != 1 || res.Sessions[0].ID != "04ac44e3-1111-2222-3333-444455556666" {
		t.Fatalf("got %d sessions (%v), want only 04ac44e3", len(res.Sessions), res.Sessions)
	}
	if delta := atomic.LoadInt64(&recordOffsetReads) - beforeOff; delta == 0 {
		t.Fatalf("expected addressed recoffsets.bin read for session-filtered no-postings query, got recordOffsetReads delta=%d", delta)
	}

	// 2. OrigID prefix must also match.
	resOrig, err := SearchDetailed(dir, query.Options{Query: `\`, Session: "orig-9988"})
	if err != nil {
		t.Fatalf("SearchDetailed(origID prefix): %v", err)
	}
	if len(resOrig.Sessions) != 1 || resOrig.Sessions[0].ID != "04ac44e3-1111-2222-3333-444455556666" {
		t.Fatalf("OrigID session prefix returned %d sessions, want 1", len(resOrig.Sessions))
	}

	// 3. Non-matching session prefix must return empty without scanning records.bin.
	beforeScans := atomic.LoadInt64(&recordLogScans)
	beforeOff = atomic.LoadInt64(&recordOffsetReads)
	resMiss, err := SearchDetailed(dir, query.Options{Query: `\`, Session: "deadbeef-absent"})
	if err != nil {
		t.Fatalf("SearchDetailed(missing session): %v", err)
	}
	if len(resMiss.Sessions) != 0 {
		t.Fatalf("missing session prefix returned %d sessions, want 0", len(resMiss.Sessions))
	}
	if atomic.LoadInt64(&recordLogScans)-beforeScans != 0 || atomic.LoadInt64(&recordOffsetReads)-beforeOff != 0 {
		t.Fatalf("missing session prefix scanned records.bin (scans=%d offsets=%d)",
			atomic.LoadInt64(&recordLogScans)-beforeScans,
			atomic.LoadInt64(&recordOffsetReads)-beforeOff)
	}

	// 4. sessionMetaMatches respects o.Session (both ID and OrigID).
	meta := SessionMeta{ID: "04ac44e3-abc", OrigID: "orig-9988"}
	if !sessionMetaMatches(meta, query.Options{Session: "04ac44e3"}) {
		t.Fatal("sessionMetaMatches rejected matching ID prefix")
	}
	if !sessionMetaMatches(meta, query.Options{Session: "orig-99"}) {
		t.Fatal("sessionMetaMatches rejected matching OrigID prefix")
	}
	if sessionMetaMatches(meta, query.Options{Session: "other-"}) {
		t.Fatal("sessionMetaMatches accepted non-matching Session prefix")
	}
}

func TestCompactBucketDirPointerFreeAndSubstringParity(t *testing.T) {
	if got := unsafe.Sizeof(compactBucketEntry{}); got != 16 {
		t.Fatalf("sizeof(compactBucketEntry) = %d, want 16 (half of bucketEntry)", got)
	}

	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	ss := []model.Session{
		{
			Harness: "claude",
			ID:      "s1",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				// Includes tokens that could form cross-token boundary substrings
				// ("alpha" + "beta" -> "ab", "talt" starting with "t") to prove
				// slab SIMD scan + binary search produces 0 false positives/negatives.
				{Role: "user", Text: "alpha beta talt cobalt zorblewidget frobnicator", Time: now},
			},
		},
		{
			Harness: "claude",
			ID:      "s2",
			Project: "app",
			Started: now.Add(-time.Hour),
			Updated: now.Add(-time.Hour),
			Messages: []model.Message{
				{Role: "user", Text: "transmute header bytes cobalt", Time: now.Add(-time.Hour)},
			},
		},
	}
	writeTestStore(t, dir, ss...)

	// Compare compact substring search against legacy bucketEntry substring search
	// across edge cases including single-letter "t", cross-token pairs, and multi-term AND.
	for _, bare := range [][]string{
		{"zorble", "frobnic"},
		{"alt"},
		{"t"},
		{"ab"}, // boundary between "alpha" and "beta" must NOT false-match!
		{"cob"},
		{"nonexistent_xyz"},
	} {
		dropSubBucketDirCache(dir)
		gotPosts, gotVars, err := intersectSubstringPostingsDetailed(dir, bare)
		if err != nil {
			t.Fatalf("intersectSubstringPostingsDetailed(%v): %v", bare, err)
		}
		legacyDirs, err := substringBucketDirsCached(dir)
		if err != nil {
			t.Fatalf("substringBucketDirsCached(%v): %v", bare, err)
		}
		wantPosts, wantVars, ok, err := substringPostingsFrom(legacyDirs, bare, nil)
		if err != nil || !ok {
			t.Fatalf("substringPostingsFrom(%v): ok=%v err=%v", bare, ok, err)
		}
		if !slices.Equal(gotPosts, wantPosts) || fmt.Sprint(gotVars) != fmt.Sprint(wantVars) {
			t.Errorf("bare=%v mismatch:\n got posts=%v vars=%v\nwant posts=%v vars=%v",
				bare, gotPosts, gotVars, wantPosts, wantVars)
		}
	}

	// Verify blanked words are cleanly stripped and remaining token boundaries stay intact.
	blankPath := filepath.Join(dir, "blanked.bin")
	if err := writeBucket(blankPath, map[string][]posting{
		"talpha":  {{Off: 10, Sid: 1}},
		"tsecret": {{Off: 20, Sid: 2}},
		"tzebra":  {{Off: 30, Sid: 3}},
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(blankPath)
	if err != nil {
		t.Fatal(err)
	}
	idx := strings.Index(string(raw), "tsecret")
	if idx < 0 {
		t.Fatal("tsecret not found in bucket")
	}
	for i := range len("tsecret") {
		raw[idx+i] = 0
	}
	if err = os.WriteFile(blankPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	slab, entries, f, err := openCompactBucketDir(blankPath)
	if err != nil {
		t.Fatalf("openCompactBucketDir(blanked): %v", err)
	}
	_ = f.Close()
	cbd := compactBucketDir{path: blankPath, slab: slab, entries: entries}
	if len(cbd.entries) != 2 {
		t.Fatalf("blanked bucket compact entries = %d, want 2", len(cbd.entries))
	}
	if cbd.token(0) != "talpha" || cbd.token(1) != "tzebra" {
		t.Fatalf("blanked bucket tokens = [%q, %q], want [talpha, tzebra]", cbd.token(0), cbd.token(1))
	}
}

func TestStoreCatalogAtEpochDeduplicatesSubBucketCacheAndTrim(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	writeTestStore(t, dir, model.Session{
		Harness: "claude",
		ID:      "dedup-1",
		Project: "app",
		Started: now,
		Updated: now,
		Messages: []model.Message{
			{Role: "user", Text: "hyperbolic paraboloid deduplication check", Time: now},
		},
	})
	resetAllSnapshotsForTest()

	// Warm manifest so RCU snapshot is active.
	if _, err := readManifestCached(dir); err != nil {
		t.Fatal(err)
	}

	// Build catalog via tokenIndexCached -> storeCatalogAtEpoch should seed
	// compact subBucketDirCache and strip duplicate []bucketEntry from catalogIdx.dirs.
	idx, err := tokenIndexCached(dir)
	if err != nil {
		t.Fatalf("tokenIndexCached: %v", err)
	}
	if len(idx.dirs) == 0 {
		t.Fatal("expected non-empty idx.dirs paths")
	}
	for _, d := range idx.dirs {
		if d.path == "" {
			t.Fatal("expected path preserved on catalogIdx.dirs")
		}
		if d.entries != nil {
			t.Fatalf("catalogIdx.dirs[%q] still retains duplicate []bucketEntry (len=%d)", d.path, len(d.entries))
		}
	}

	key := subBucketCacheKey(dir)
	subBucketDirCache.mu.Lock()
	seeded := subBucketDirCache.byDir[key]
	subBucketDirCache.mu.Unlock()
	if seeded == nil || len(seeded.dirs) == 0 {
		t.Fatal("expected storeCatalogAtEpoch to seed compact subBucketDirCache")
	}

	// Substring query must hit the seeded compact cache with 0 disk bucket reads.
	before := bucketDirReads.Load()
	posts, _, err := intersectSubstringPostingsDetailed(dir, []string{"parabol"})
	if err != nil || len(posts) == 0 {
		t.Fatalf("intersectSubstringPostingsDetailed = len %d err %v", len(posts), err)
	}
	if delta := bucketDirReads.Load() - before; delta != 0 {
		t.Fatalf("substring search after tokenIndexCached read %d bucket dirs from disk, want 0", delta)
	}

	// TrimDerivedCaches must clear catalogIdx, subBucketDirCache, and termDFCache
	// while keeping the lock-free RCU manifest warm.
	_, _ = TermDocumentFreqs(dir, []string{"paraboloid"})
	TrimDerivedCaches(dir)

	subBucketDirCache.mu.Lock()
	afterTrimSub := subBucketDirCache.byDir[key]
	subBucketDirCache.mu.Unlock()
	if afterTrimSub != nil {
		t.Fatal("TrimDerivedCaches did not clear subBucketDirCache")
	}

	termDFCacheMu.Lock()
	afterTrimDF := termDFCacheByDir[normSnapshotDir(dir)]
	termDFCacheMu.Unlock()
	if afterTrimDF != nil {
		t.Fatal("TrimDerivedCaches did not clear termDFCache")
	}

	if publishedManifest.Load() == nil {
		t.Fatal("TrimDerivedCaches unexpectedly dropped warm RCU manifest")
	}

	// Re-warm subBucketDirCache and verify invalidateDerivedSnapshot also drops it.
	if _, _, err := intersectSubstringPostingsDetailed(dir, []string{"parabol"}); err != nil {
		t.Fatal(err)
	}
	invalidateDerivedSnapshot(dir)
	subBucketDirCache.mu.Lock()
	afterInvSub := subBucketDirCache.byDir[key]
	subBucketDirCache.mu.Unlock()
	if afterInvSub != nil {
		t.Fatal("invalidateDerivedSnapshot did not clear subBucketDirCache")
	}
}
