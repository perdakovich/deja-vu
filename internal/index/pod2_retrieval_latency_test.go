package index

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/query"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestPod2TermDocumentFreqsAndGlobalBM25IDF(t *testing.T) {
	tmp := hermeticIndexEnv(t)
	dir := filepath.Join(tmp, "index.db")
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	ss := make([]model.Session, 0, 40)
	for i := range 30 {
		at := now.Add(-time.Duration(i+1) * time.Minute)
		txt := fmt.Sprintf("commonword baseline note %d in pkg/module", i)
		if i < 8 {
			txt += " rareterm"
		}
		ss = append(ss, model.Session{
			Harness: "claude",
			ID:      fmt.Sprintf("bg-%02d", i),
			Project: "app",
			Started: at,
			Updated: at,
			Messages: []model.Message{
				{Role: "user", Text: txt, Time: at},
			},
		})
	}
	for i := range 8 {
		at := now.Add(-time.Duration(i+40) * time.Minute)
		ss = append(ss, model.Session{
			Harness: "claude",
			ID:      fmt.Sprintf("neutral-%02d", i),
			Project: "app",
			Started: at,
			Updated: at,
			Messages: []model.Message{
				{Role: "user", Text: fmt.Sprintf("unrelated neutral session %d", i), Time: at},
			},
		})
	}
	// Both matched sessions have identical length (21 words) and identical Updated
	// so ONLY global IDF separation decides who wins Exact-Tier AND ranking.
	// With 10 matching sessions (>= thinAND), SearchDetailed stays on TierExact.
	ss = append(ss,
		model.Session{
			Harness: "claude",
			ID:      "common-heavy",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "user", Text: strings.Repeat("commonword ", 20) + "rareterm", Time: now},
			},
		},
		model.Session{
			Harness: "claude",
			ID:      "rare-heavy",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "user", Text: strings.Repeat("rareterm ", 10) + "commonword " + strings.Repeat("neutralpad ", 10), Time: now},
			},
		},
	)
	writeTestStore(t, dir, ss...)

	corpusN, df := TermDocumentFreqs(dir, []string{"commonword", "rareterm", "missingterm", "pkg/module"})
	if corpusN != 40 {
		t.Fatalf("TermDocumentFreqs corpusSessions = %d, want 40", corpusN)
	}
	if df["commonword"] != 32 {
		t.Fatalf("df[commonword] = %d, want 32", df["commonword"])
	}
	if df["rareterm"] != 10 {
		t.Fatalf("df[rareterm] = %d, want 10", df["rareterm"])
	}
	if df["missingterm"] != 0 {
		t.Fatalf("df[missingterm] = %d, want 0", df["missingterm"])
	}
	if df["pkg/module"] != 30 {
		t.Fatalf("df[pkg/module] = %d, want 30", df["pkg/module"])
	}

	res, err := SearchDetailed(dir, query.Options{Query: "commonword rareterm", All: true, Now: now})
	if err != nil {
		t.Fatalf("SearchDetailed: %v", err)
	}
	if res.Tier != query.TierExact {
		t.Fatalf("Tier = %q, want %q", res.Tier, query.TierExact)
	}
	if len(res.TermIDF) != 0 {
		t.Fatalf("non-relevance TierExact must keep TermIDF empty, got %v", res.TermIDF)
	}
	if res.SessionIDF["rareterm"] <= res.SessionIDF["commonword"] {
		t.Fatalf("SessionIDF[rareterm]=%v should exceed SessionIDF[commonword]=%v", res.SessionIDF["rareterm"], res.SessionIDF["commonword"])
	}

	hits, err := search.Run(res.Sessions, search.Options{Query: "commonword rareterm", All: true, Now: now})
	if err != nil {
		t.Fatalf("search.Run: %v", err)
	}
	if len(hits) != 10 || hits[0].Session.ID != "rare-heavy" {
		t.Fatalf("global BM25 IDF failed to rank rare-heavy #1: got len=%d top=%v", len(hits), hits)
	}
}

func TestPod2KeptFreshServableAndRoleDialogueAndSummaryFallback(t *testing.T) {
	tmp := hermeticIndexEnv(t)
	dir := filepath.Join(tmp, "index.db")
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	sessions := []model.Session{
		{
			Harness: "antigravity",
			ID:      "artifact-only",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: roleSummary, Text: "artifact summary digest mentioning zephyrine", Time: now},
			},
		},
		{
			Harness: "claude",
			ID:      "mixed-dialogue",
			Project: "app",
			Started: now.Add(-time.Minute),
			Updated: now.Add(-time.Minute),
			Messages: []model.Message{
				{Role: "user", Text: "user dialogue turn about zephyrine", Time: now.Add(-time.Minute)},
				{Role: "assistant", Text: "assistant dialogue reply on zephyrine", Time: now.Add(-30 * time.Second)},
				{Role: roleCommand, Text: "echo command zephyrine", Time: now.Add(-20 * time.Second)},
				{Role: roleToolOutput, Text: "tool output zephyrine", Time: now.Add(-10 * time.Second)},
				{Role: roleSummary, Text: "hidden compaction summary quazzlebolt", Time: now},
			},
		},
	}
	writeTestStore(t, dir, sessions...)

	// 1. KeptFreshServable starts false and flips true once KeepFresh starts.
	if ok, stale := KeptFreshServable(dir); ok || stale {
		t.Fatalf("KeptFreshServable before KeepFresh = (%v, %v), want (false, false)", ok, stale)
	}
	stop := KeepFresh(dir, 50*time.Millisecond, nil, io.Discard)
	t.Cleanup(stop)
	deadline := time.Now().Add(2 * time.Second)
	var ok bool
	for time.Now().Before(deadline) {
		ok, _ = KeptFreshServable(dir)
		if ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ok {
		t.Fatal("KeptFreshServable remained false while KeepFresh is active")
	}

	// 2. Critical invariant: recordServable still hides roleSummary when Role == "".
	if recordServable(roleSummary, query.Options{}) {
		t.Fatal("recordServable(roleSummary, empty Role) must remain false")
	}

	// 3. servableRoles("dialogue") loads both user and assistant and drops tool/summary.
	roles := servableRoles(query.Options{Role: "dialogue"})
	if !roles["user"] || !roles["assistant"] || len(roles) != 2 {
		t.Fatalf("servableRoles(dialogue) = %v, want {user:true, assistant:true}", roles)
	}
	m, err := readManifestCached(dir)
	if err != nil {
		t.Fatal(err)
	}
	metas := []SessionMeta{m.Sessions["antigravity:artifact-only"], m.Sessions["claude:mixed-dialogue"]}
	dlg, err := sessionsServableWindowed(dir, metas, nil, query.Options{Role: "dialogue"})
	if err != nil {
		t.Fatalf("sessionsServableWindowed(dialogue): %v", err)
	}
	if len(dlg) != 1 || dlg[0].ID != "mixed-dialogue" || len(dlg[0].Messages) != 2 {
		t.Fatalf("dialogue filter got %+v, want only mixed-dialogue with 2 user/assistant msgs", dlg)
	}
	for _, msg := range dlg[0].Messages {
		if msg.Role != "user" && msg.Role != "assistant" {
			t.Fatalf("dialogue filter leaked role %q", msg.Role)
		}
	}

	// 4. RoleSummary fallback in sessionsServableWindowed rescues summary-only sessions
	// in rank order without leaking summary into speech-bearing sessions.
	rescued, err := sessionsServableWindowed(dir, metas, nil, query.Options{})
	if err != nil {
		t.Fatalf("sessionsServableWindowed(default): %v", err)
	}
	if len(rescued) != 2 {
		t.Fatalf("rescued %d sessions, want 2", len(rescued))
	}
	if rescued[0].ID != "artifact-only" || len(rescued[0].Messages) != 1 || rescued[0].Messages[0].Role != roleSummary {
		t.Fatalf("expected artifact-only summary rescue at rank 0, got %+v", rescued[0])
	}
	if rescued[1].ID != "mixed-dialogue" {
		t.Fatalf("expected mixed-dialogue at rank 1, got %+v", rescued[1])
	}
	for _, msg := range rescued[1].Messages {
		if msg.Role == roleSummary || msg.Role == roleCommand || msg.Role == roleFiles || msg.Role == roleEdit || msg.Role == roleWrote {
			t.Fatalf("speech-bearing session leaked %q message", msg.Role)
		}
	}
}

func TestPod2IncrementalOverlayBucketCacheAndENOENTResilience(t *testing.T) {
	tmp := hermeticIndexEnv(t)
	dir := filepath.Join(tmp, "index.db")
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	words := []string{
		"albatross", "brimstone", "capybara", "driftwood", "ephemera",
		"filament", "gargoyle", "halcyon", "isobar", "juniper",
		"kestrel", "labyrinth", "mandrake", "nautilus", "obsidian",
		"parchment", "quicksilver", "rhododendron", "salamander", "tamarind",
	}
	var ss []model.Session
	for i, w := range words {
		at := now.Add(-time.Duration(i) * time.Minute)
		ss = append(ss, model.Session{
			Harness: "claude",
			ID:      fmt.Sprintf("s-%02d", i),
			Project: "app",
			Started: at,
			Updated: at,
			Messages: []model.Message{
				{Role: "user", Text: fmt.Sprintf("investigating %s subsystem behavior", w), Time: at},
			},
		})
	}
	writeTestStore(t, dir, ss...)

	// Warm the incremental substring bucket directory cache.
	dropSubBucketDirCache(dir)
	posts, _, err := intersectSubstringPostingsDetailed(dir, []string{"albatr"})
	if err != nil || len(posts) != 1 {
		t.Fatalf("warm substring query posts=%v err=%v", posts, err)
	}
	before := bucketDirReads.Load()
	posts2, _, err := intersectSubstringPostingsDetailed(dir, []string{"albatr"})
	if err != nil || len(posts2) != 1 {
		t.Fatalf("repeat substring query posts=%v err=%v", posts2, err)
	}
	if delta := bucketDirReads.Load() - before; delta != 0 {
		t.Fatalf("warm repeat read %d bucket dirs, want 0", delta)
	}

	// Add ONE new .ov file: ONLY that 1 file should be opened/parsed, NOT all buckets.
	bpath, ok := bucketPath(dir, "talbatross")
	if !ok {
		t.Fatal("bucketPath failed")
	}
	body, err := os.ReadFile(bpath)
	if err != nil {
		t.Fatal(err)
	}
	ov := overlayPath(bpath, 1)
	if err := os.WriteFile(ov, body, 0o600); err != nil {
		t.Fatal(err)
	}
	before = bucketDirReads.Load()
	posts3, _, err := intersectSubstringPostingsDetailed(dir, []string{"albatr"})
	if err != nil || len(posts3) == 0 {
		t.Fatalf("after 1 .ov added: posts=%v err=%v", posts3, err)
	}
	if delta := bucketDirReads.Load() - before; delta != 1 {
		t.Fatalf("adding 1 .ov caused %d bucket dir reads, want exactly 1", delta)
	}

	// Simulate an .ov retired mid-listing between ReadDir and openBucketDir.
	dropSubBucketDirCache(dir)
	listed := 0
	subBucketDirListed = func() {
		listed++
		if listed == 1 {
			_ = os.Remove(ov)
		}
	}
	t.Cleanup(func() { subBucketDirListed = nil })
	dirs, err := substringBucketDirsCached(dir)
	if err != nil {
		t.Fatalf("substringBucketDirsCached failed on retired overlay: %v", err)
	}
	if listed != 2 {
		t.Fatalf("listed = %d, want 2 (1 retry after ENOENT)", listed)
	}
	for _, d := range dirs {
		if d.path == ov {
			t.Fatalf("retired overlay %s still present after retry", ov)
		}
	}
	subBucketDirListed = nil

	// Simulate an .ov present in cached dirs but retired before substringPostingsFrom reads it.
	if err := os.WriteFile(ov, body, 0o600); err != nil {
		t.Fatal(err)
	}
	dirsWithOv, err := substringBucketDirsCached(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ov); err != nil {
		t.Fatal(err)
	}
	gotPosts, _, okSub, err := substringPostingsFrom(dirsWithOv, []string{"albatr"}, nil)
	if err != nil || !okSub || len(gotPosts) == 0 {
		t.Fatalf("substringPostingsFrom failed when .ov vanished mid-scan: posts=%v ok=%v err=%v", gotPosts, okSub, err)
	}
}

func TestPod2RegexExactFastPathAndPerSessionCap(t *testing.T) {
	// Verify AST boundary soundness without breaking regexPrefilterBranches.
	specs := regexPrefilterBranchSpecs(`\bWalkRecords\b`)
	if len(specs) != 1 || len(specs[0]) != 1 || !specs[0][0].exact || specs[0][0].text != "walkrecords" {
		t.Fatalf(`\bWalkRecords\b specs = %+v, want exact "walkrecords"`, specs)
	}
	for _, nonExact := range []string{`store_bucket\.go`, `err_conn_reset_\d+`, `foo.*`, `\bweb-socket\b`, `\bsupercalifragilisticexpialidocious\b`} {
		sp := regexPrefilterBranchSpecs(nonExact)
		if len(sp) != 1 || len(sp[0]) == 0 {
			t.Fatalf("specs(%q) unexpected empty: %+v", nonExact, sp)
		}
		for _, tok := range sp[0] {
			if tok.exact {
				t.Fatalf("specs(%q) falsely marked %q exact", nonExact, tok.text)
			}
		}
	}
	if sp := regexPrefilterBranchSpecs(`^runtime error:\s+\d+`); len(sp) != 1 || len(sp[0]) != 2 || !sp[0][0].exact || !sp[0][1].exact {
		t.Fatalf("^runtime error: specs = %+v, want both tokens exact", sp)
	}

	tmp := hermeticIndexEnv(t)
	dir := filepath.Join(tmp, "index.db")
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	var marathonMsgs []model.Message
	for i := range 200 {
		at := now.Add(-time.Duration(i+1) * time.Second)
		marathonMsgs = append(marathonMsgs, model.Message{
			Role: "user",
			Text: fmt.Sprintf("elapsed 9 min on step %d minute minimum", i),
			Time: at,
		})
	}
	ss := []model.Session{
		{
			Harness:  "claude",
			ID:       "marathon",
			Project:  "app",
			Started:  now.Add(-time.Hour),
			Updated:  now,
			Messages: marathonMsgs,
		},
		{
			Harness: "claude",
			ID:      "exact-target",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "assistant", Text: "Calling WalkRecords over pinned fd", Time: now},
				{Role: "user", Text: "Check foobar prefix and x-web-socket boundary", Time: now},
			},
		},
	}
	for i := range 20 {
		at := now.Add(-time.Duration(i+2) * time.Hour)
		ss = append(ss, model.Session{
			Harness: "claude",
			ID:      fmt.Sprintf("filler-%02d", i),
			Project: "app",
			Started: at,
			Updated: at,
			Messages: []model.Message{
				{Role: "user", Text: fmt.Sprintf("unrelated chatter %d", i), Time: at},
			},
		})
	}
	writeTestStore(t, dir, ss...)

	// Warm bucket dir of "walkrecords" once, then verify \bWalkRecords\b does
	// ZERO bucket directory scans and hits exact-target cleanly.
	if _, err := postingsFor(dir, "twalkrecords"); err != nil {
		t.Fatal(err)
	}
	dropSubBucketDirCache(dir)
	before := bucketDirReads.Load()
	res, err := SearchDetailed(dir, query.Options{Query: `\bWalkRecords\b`, Regex: true})
	if err != nil {
		t.Fatalf("SearchDetailed exact regex: %v", err)
	}
	if delta := bucketDirReads.Load() - before; delta != 0 {
		t.Fatalf(`\bWalkRecords\b caused %d bucketDirReads, want 0 (O(1) intersectPostings)`, delta)
	}
	if len(res.Sessions) != 1 || res.Sessions[0].ID != "exact-target" {
		t.Fatalf(`\bWalkRecords\b sessions = %+v, want [exact-target]`, res.Sessions)
	}

	// Soundness: foo.* must STILL find "foobar", and \bweb-socket\b must STILL find "x-web-socket".
	for _, pat := range []string{`foo.*`, `\bweb-socket\b`} {
		resSub, err := SearchDetailed(dir, query.Options{Query: pat, Regex: true})
		if err != nil {
			t.Fatalf("SearchDetailed %q: %v", pat, err)
		}
		if len(resSub.Sessions) != 1 || resSub.Sessions[0].ID != "exact-target" {
			t.Fatalf("%q missed exact-target: %+v", pat, resSub.Sessions)
		}
	}

	// Per-session candidate cap: 200 marathon records must be capped to <= perSessionCandidates (64).
	resCap, err := SearchDetailed(dir, query.Options{Query: `9\s*min`, Regex: true})
	if err != nil {
		t.Fatalf("SearchDetailed marathon regex: %v", err)
	}
	if len(resCap.Sessions) != 1 || resCap.Sessions[0].ID != "marathon" {
		t.Fatalf("9\\s*min sessions = %+v, want [marathon]", resCap.Sessions)
	}
	if len(resCap.Sessions[0].Messages) > perSessionCandidates {
		t.Fatalf("regex prefilter loaded %d messages, want <= perSessionCandidates (%d)", len(resCap.Sessions[0].Messages), perSessionCandidates)
	}
}

func TestPod2FiveWordNLSentenceSkipsConjunctiveRungs(t *testing.T) {
	tmp := hermeticIndexEnv(t)
	dir := filepath.Join(tmp, "index.db")
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	ss := make([]model.Session, 0, 264)
	for i := range 260 {
		at := now.Add(-time.Duration(i+1) * time.Minute)
		ss = append(ss, model.Session{
			Harness: "claude",
			ID:      fmt.Sprintf("noise-%02d", i),
			Project: "app",
			Started: at,
			Updated: at,
			Messages: []model.Message{
				{Role: "user", Text: fmt.Sprintf("routine telemetry notes for service %d", i), Time: at},
			},
		})
	}
	ss = append(ss,
		model.Session{
			Harness: "claude",
			ID:      "best-match",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "user", Text: "tuning kubernetes autoscaler telemetry pipelines for cluster dashboards", Time: now},
			},
		},
		model.Session{
			Harness: "claude",
			ID:      "partial-stem",
			Project: "app",
			Started: now.Add(-time.Hour),
			Updated: now.Add(-time.Hour),
			Messages: []model.Message{
				{Role: "user", Text: "autoscaling dashboard pipeline metrics", Time: now.Add(-time.Hour)},
			},
		},
	)
	writeTestStore(t, dir, ss...)

	// Clear catalog/bucket caches to verify 0 catalogReads when conjunctive rungs skip.
	resetAllSnapshotsForTest()
	dropSubBucketDirCache(dir)

	beforeRel := relevanceRuns.Load()
	beforeCat := catalogReads.Load()
	t0 := time.Now()
	// "unindexedextra" forces exact AND miss across 6 content words.
	res, err := SearchDetailed(dir, query.Options{
		Query: "kubernetes autoscaler telemetry pipelines dashboards unindexedextra",
		All:   true,
	})
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("SearchDetailed 6-word NL: %v", err)
	}
	if res.Tier != query.TierRelevance {
		t.Fatalf("Tier = %q, want %q", res.Tier, query.TierRelevance)
	}
	if relDelta := relevanceRuns.Load() - beforeRel; relDelta != 1 {
		t.Fatalf("relevanceRuns = %d, want 1", relDelta)
	}
	if catDelta := catalogReads.Load() - beforeCat; catDelta != 0 {
		t.Fatalf("catalogReads = %d, want 0 (must skip stem/fuzzy/substring rungs)", catDelta)
	}
	if len(res.Sessions) == 0 || res.Sessions[0].ID != "best-match" {
		t.Fatalf("top session = %+v, want best-match", res.Sessions)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("6-word NL query took %v, expected < 200ms", elapsed)
	}
	_ = slices.Contains([]string{}, "")
}

func BenchmarkPod2TermDocumentFreqs(b *testing.B) {
	tmp := b.TempDir()
	dir := filepath.Join(tmp, "index.db")
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	ss := make([]model.Session, 0, 100)
	for i := range 100 {
		at := now.Add(-time.Duration(i) * time.Minute)
		txt := fmt.Sprintf("commonword note %d", i)
		if i < 3 {
			txt += " rareterm"
		}
		ss = append(ss, model.Session{
			Harness: "claude", ID: fmt.Sprintf("s%03d", i), Project: "app", Started: at, Updated: at,
			Messages: []model.Message{{Role: "user", Text: txt, Time: at}},
		})
	}
	if err := os.MkdirAll(filepath.Join(dir+".tmp", "buckets"), 0o700); err != nil {
		b.Fatal(err)
	}
	if err := writeSessions(dir+".tmp", dir, ss, nil, ""); err != nil {
		b.Fatal(err)
	}
	terms := []string{"commonword", "rareterm", "missing"}
	b.ResetTimer()
	for range b.N {
		n, df := TermDocumentFreqs(dir, terms)
		if n != 100 || df["rareterm"] != 3 {
			b.Fatalf("unexpected df=%v n=%d", df, n)
		}
	}
}

func BenchmarkPod2IncrementalOverlayCache(b *testing.B) {
	tmp := b.TempDir()
	dir := filepath.Join(tmp, "index.db")
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	words := []string{"albatross", "brimstone", "capybara", "driftwood", "ephemera", "filament", "gargoyle", "halcyon", "isobar", "juniper"}
	ss := make([]model.Session, 0, len(words))
	for i, w := range words {
		ss = append(ss, model.Session{
			Harness: "claude", ID: fmt.Sprintf("s%d", i), Project: "app", Started: now, Updated: now,
			Messages: []model.Message{{Role: "user", Text: "subsystem " + w, Time: now}},
		})
	}
	if err := os.MkdirAll(filepath.Join(dir+".tmp", "buckets"), 0o700); err != nil {
		b.Fatal(err)
	}
	if err := writeSessions(dir+".tmp", dir, ss, nil, ""); err != nil {
		b.Fatal(err)
	}
	_, _, _ = intersectSubstringPostingsDetailed(dir, []string{"albatr"})
	b.ResetTimer()
	for range b.N {
		posts, _, err := intersectSubstringPostingsDetailed(dir, []string{"albatr"})
		if err != nil || len(posts) == 0 {
			b.Fatalf("posts=%v err=%v", posts, err)
		}
	}
}

func BenchmarkPod2RegexExactFastPath(b *testing.B) {
	tmp := b.TempDir()
	dir := filepath.Join(tmp, "index.db")
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	ss := make([]model.Session, 0, 40)
	for i := range 40 {
		txt := fmt.Sprintf("filler turn %d", i)
		if i == 0 {
			txt = "Calling WalkRecords on pinned dir"
		}
		ss = append(ss, model.Session{
			Harness: "claude", ID: fmt.Sprintf("s%02d", i), Project: "app", Started: now, Updated: now,
			Messages: []model.Message{{Role: "user", Text: txt, Time: now}},
		})
	}
	if err := os.MkdirAll(filepath.Join(dir+".tmp", "buckets"), 0o700); err != nil {
		b.Fatal(err)
	}
	if err := writeSessions(dir+".tmp", dir, ss, nil, ""); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		res, err := SearchDetailed(dir, query.Options{Query: `\bWalkRecords\b`, Regex: true})
		if err != nil || len(res.Sessions) != 1 {
			b.Fatalf("res=%+v err=%v", res, err)
		}
	}
}
