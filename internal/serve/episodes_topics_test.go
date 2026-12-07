package serve

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

func TestSpawnedDetectionAndLineageCollapse(t *testing.T) {
	now := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)

	rootMeta := index.SessionMeta{
		ID: "root-1", Harness: "antigravity", Project: "Projects/apinet",
		Title: "Fix streaming relay 503", Started: now.Add(-2 * time.Hour), Updated: now.Add(-10 * time.Minute),
		SessionWatermark: index.SessionWatermark{Words: 1200},
		SessionDerived:   index.SessionDerived{Touched: []string{"/home/dev/Projects/apinet/main.go"}},
	}
	childMeta := index.SessionMeta{
		ID: "child-1", Harness: "antigravity", Project: "Projects/apinet",
		Title: "Verify patch", Kind: model.KindSubagent, Parent: "root-1", Agent: "verifier",
		Started: now.Add(-90 * time.Minute), Updated: now.Add(-30 * time.Minute), SessionWatermark: index.SessionWatermark{Words: 300},
	}
	grandChildMeta := index.SessionMeta{
		ID: "grandchild-1", Harness: "antigravity", Project: "Projects/apinet",
		Title: "tool output: pytest", Kind: model.KindSubagent, Parent: "child-1", Agent: "runner",
		Started: now.Add(-80 * time.Minute), Updated: now.Add(-20 * time.Minute), SessionWatermark: index.SessionWatermark{Words: 80},
	}
	swarmWorkerMeta := index.SessionMeta{
		ID: "swarm-1", Harness: "antigravity", Project: "Projects/apinet",
		Title:   `agent: "@coordinator You have just started. Your assignment (recorded on the board as #5)"`,
		Started: now.Add(-60 * time.Minute), Updated: now.Add(-15 * time.Minute), SessionWatermark: index.SessionWatermark{Words: 400},
	}
	forkMeta := index.SessionMeta{
		ID: "fork-1", Harness: "claude", Project: "Projects/apinet",
		Title: "Explore alternate caching strategy", Kind: model.KindFork, Parent: "root-1",
		Started: now.Add(-50 * time.Minute), Updated: now.Add(-5 * time.Minute), SessionWatermark: index.SessionWatermark{Words: 500},
	}
	emptyShard := index.SessionMeta{
		ID: "empty-1", Harness: "claude", Project: "Projects/apinet",
		Title: "", SessionWatermark: index.SessionWatermark{Words: 0},
	}

	if isSpawnedSession(rootMeta) {
		t.Fatal("rootMeta should not be spawned")
	}
	if isSpawnedSession(forkMeta) {
		t.Fatal("user KindFork should not be spawned")
	}
	for _, m := range []index.SessionMeta{childMeta, grandChildMeta, swarmWorkerMeta, emptyShard} {
		if !isSpawnedSession(m) {
			t.Errorf("%s should be detected as spawned", m.ID)
		}
	}

	entries := []*catalogEntry{
		buildCatalogEntry(rootMeta, index.SessionFact{}),
		buildCatalogEntry(childMeta, index.SessionFact{}),
		buildCatalogEntry(grandChildMeta, index.SessionFact{}),
		buildCatalogEntry(swarmWorkerMeta, index.SessionFact{}),
		buildCatalogEntry(forkMeta, index.SessionFact{}),
		buildCatalogEntry(emptyShard, index.SessionFact{}),
	}
	buildLineage(entries)

	root := entries[0]
	if len(root.childEntries) != 3 {
		t.Fatalf("root.childEntries = %d, want 3 (child, grandchild, swarmWorker)", len(root.childEntries))
	}
	if entries[2].collapsedUnder != root.key {
		t.Fatalf("grandchild collapsedUnder = %q, want %q", entries[2].collapsedUnder, root.key)
	}
	if entries[3].collapsedUnder != root.key {
		t.Fatalf("swarmWorker collapsedUnder = %q, want %q", entries[3].collapsedUnder, root.key)
	}
	if entries[4].parentKey != root.key {
		t.Fatalf("fork parentKey = %q, want %q", entries[4].parentKey, root.key)
	}

	summaries := makeChildSummaries(root.childEntries, 2)
	if len(summaries) != 2 {
		t.Fatalf("makeChildSummaries capped = %d, want 2", len(summaries))
	}

	// Verify cycle guard in buildLineage and remaining spawned/weak title branches.
	cycA := buildCatalogEntry(index.SessionMeta{ID: "cyc-a", Harness: "claude", Kind: model.KindSubagent, Parent: "cyc-b"}, index.SessionFact{})
	cycB := buildCatalogEntry(index.SessionMeta{ID: "cyc-b", Harness: "claude", Kind: model.KindSubagent, Parent: "cyc-a"}, index.SessionFact{})
	buildLineage([]*catalogEntry{cycA, cycB})
	for _, title := range []string{"harness output: ok", "[swarm] worker", "You have just started", "Subagent: helper"} {
		if !isSpawnedSession(index.SessionMeta{ID: "sp", Title: title, SessionWatermark: index.SessionWatermark{Words: 10}}) {
			t.Errorf("expected spawned detection for %q", title)
		}
	}
}

func TestSynthesizeAndRefineTitles(t *testing.T) {
	// 1. Strong raw title preserved.
	title, raw := synthesizeTitle(index.SessionMeta{ID: "s1", Title: "Fix PostgreSQL connection leak"}, nil)
	if title != "Fix PostgreSQL connection leak" || raw != title {
		t.Fatalf("strong title = (%q, %q)", title, raw)
	}

	// 2. Weak title "ye" falls back to Settled.
	title, raw = synthesizeTitle(index.SessionMeta{
		ID: "s2", Title: "ye", SessionDerived: index.SessionDerived{Settled: "Switched Nginx proxy_buffering off for SSE streams. Verified TTFT."},
	}, nil)
	if !strings.Contains(title, "Switched Nginx proxy_buffering off") || raw != "ye" {
		t.Fatalf("settled fallback = (%q, %q)", title, raw)
	}

	// 3. Weak title "tool output: ..." falls back to Touched files.
	title, _ = synthesizeTitle(index.SessionMeta{
		ID: "s3", Title: "tool output: ok", Project: "Projects/apinet",
		SessionDerived: index.SessionDerived{Touched: []string{"/a/pseudo_error.go", "/a/text_quota.go", "/a/main.go"}},
	}, nil)
	if !strings.Contains(title, "pseudo_error.go") || !strings.Contains(title, "+1 files") || !strings.Contains(title, "(apinet)") {
		t.Fatalf("touched fallback = %q", title)
	}

	// 4. Weak title "hi deja vu" falls back to Command, then refines from user message.
	title, raw = synthesizeTitle(index.SessionMeta{ID: "s4", Title: "hi deja vu"}, []string{"ssh apinet uptime"})
	if !strings.HasPrefix(title, "Run ssh apinet") {
		t.Fatalf("command fallback = %q", title)
	}
	refined := refineTitleFromMessages(title, raw, []model.Message{
		{Role: model.RoleUser, Text: "ye"},
		{Role: model.RoleUser, Text: "Investigate why FreeKassa webhook signatures fail with nonce collisions. Please check topup_freekassa.go."},
	})
	if !strings.Contains(refined, "Investigate why FreeKassa webhook signatures fail") {
		t.Fatalf("refined = %q", refined)
	}

	// 5. Agent & bare project fallbacks.
	agentTitle, _ := synthesizeTitle(index.SessionMeta{ID: "s5", Title: "", Agent: "verifier", Project: "Projects/apinet"}, nil)
	if !strings.Contains(agentTitle, "Subagent verifier") {
		t.Fatalf("agent fallback = %q", agentTitle)
	}
	projTitle, _ := synthesizeTitle(index.SessionMeta{ID: "s6", Title: "ok", Project: "Projects/deja-vu"}, nil)
	if projTitle != "Session in Projects/deja-vu" {
		t.Fatalf("project fallback = %q", projTitle)
	}
	idTitle, _ := synthesizeTitle(index.SessionMeta{ID: "abcdef123456"}, nil)
	if !strings.HasPrefix(idTitle, "Session ") {
		t.Fatalf("id fallback = %q", idTitle)
	}
}

func TestFormatRelativeTime(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		at   time.Time
		want string
	}{
		{time.Time{}, ""},
		{now.Add(time.Minute), "just now"},
		{now.Add(-20 * time.Second), "just now"},
		{now.Add(-15 * time.Minute), "15m ago"},
		{now.Add(-5 * time.Hour), "5h ago"},
		{now.Add(-3 * 24 * time.Hour), "3d ago"},
		{now.AddDate(0, -2, 0), now.AddDate(0, -2, 0).Local().Format("Jan 2")},
		{now.AddDate(-1, 0, 0), now.AddDate(-1, 0, 0).Local().Format("Jan 2 2006")},
	}
	for _, tc := range cases {
		if got := formatRelativeTime(tc.at, now); got != tc.want {
			t.Errorf("formatRelativeTime(%v) = %q, want %q", tc.at, got, tc.want)
		}
	}
}

func TestTopicsParseMatchRedactionAndDrift(t *testing.T) {
	dir := t.TempDir()
	// Template, README, and index files must be ignored.
	for _, ignored := range []string{"_TEMPLATE.md", "README.md", "index.md"} {
		if err := os.WriteFile(filepath.Join(dir, ignored), []byte("# IGNORED\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Construct synthetic token dynamically so no raw credential literal exists in source.
	fakeGH := "ghp_" + strings.Repeat("a", 36)
	cardBody := "# TOPIC: apinet\n\n" +
		"Topic: apinet\n" +
		"Domain: infra\n" +
		"Updated: 2026-11-20T10:00:00Z\n\n" +
		"## 1. Context (C1)\n" +
		"Commercial AI gateway with token " + fakeGH + " masked.\n\n" +
		"## 3. Constraints & Non-Negotiable Invariants (C3)\n" +
		"1. Always pass curl --noproxy '*' -4 on LAN.\n" +
		"- Never leak " + fakeGH + " in journals.\n\n" +
		"## 4. Connections & Canonical Pointers (C4)\n" +
		"- Production VPS: ssh apinet\n"
	cardPath := filepath.Join(dir, "apinet.md")
	if err := os.WriteFile(cardPath, []byte(cardBody), 0o644); err != nil {
		t.Fatal(err)
	}
	headerTime := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(cardPath, headerTime, headerTime); err != nil {
		t.Fatal(err)
	}

	topics := loadTopics(dir)
	if len(topics) != 1 {
		t.Fatalf("loadTopics = %d, want 1", len(topics))
	}
	if strings.Contains(topics[0].c1Summary, fakeGH) {
		t.Fatalf("topic C1 leaked raw secret: %q", topics[0].c1Summary)
	}
	for _, inv := range topics[0].c3Invariants {
		if strings.Contains(inv, fakeGH) {
			t.Fatalf("topic C3 leaked raw secret: %q", inv)
		}
	}

	// Build a snapshot with 1 older matching episode, 2 newer matching episodes, and 1 newer spawned shard.
	older := buildCatalogEntry(index.SessionMeta{
		ID: "old-1", Harness: "claude", Project: "Projects/apinet",
		Title: "Older apinet refactor", Updated: time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC),
	}, index.SessionFact{})
	older.facetSet = map[string]bool{"repo:apinet": true}

	newer1 := buildCatalogEntry(index.SessionMeta{
		ID: "new-1", Harness: "antigravity", Project: "Projects/apinet",
		Title: "Newer apinet quota fix", Updated: time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC),
	}, index.SessionFact{})
	newer1.facetSet = map[string]bool{"repo:apinet": true}

	newer2 := buildCatalogEntry(index.SessionMeta{
		ID: "new-2", Harness: "codex", Project: "tmp/ai",
		Title: "Deploy check", Updated: time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC),
		SessionDerived: index.SessionDerived{Touched: []string{"/home/dev/Projects/apinet/main.go"}},
	}, index.SessionFact{})
	newer2.facetSet = map[string]bool{"repo:apinet": true}

	newerSpawned := buildCatalogEntry(index.SessionMeta{
		ID: "sp-1", Harness: "claude", Project: "Projects/apinet",
		Title: "Subagent worker", Kind: model.KindSubagent,
		Updated: time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC),
	}, index.SessionFact{})
	newerSpawned.facetSet = map[string]bool{"repo:apinet": true}

	snap := &catalogSnapshot{
		entries: []*catalogEntry{newerSpawned, newer1, newer2, older},
		topics:  topics,
	}
	pq := ParseQuery("apinet", time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC), FacetRules{})
	card := snap.matchTopic(pq)
	if card == nil {
		t.Fatal("expected apinet topic match")
	}
	if card.Slug != "apinet" || card.Domain != "infra" {
		t.Fatalf("card header = %#v", card)
	}
	if card.DriftCount != 2 || len(card.DriftEpisodes) != 2 {
		t.Fatalf("drift = (%d, %#v), want 2 non-spawned newer episodes", card.DriftCount, card.DriftEpisodes)
	}
	if card.DriftEpisodes[0].ID != "new-1" {
		t.Fatalf("newest drift episode = %q, want new-1", card.DriftEpisodes[0].ID)
	}

	// Facet-driven topic match without free text.
	pqFacet := ParseQuery("repo:apinet", time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC), FacetRules{})
	if snap.matchTopic(pqFacet) == nil {
		t.Fatal("expected repo:apinet facet to match topic card")
	}

	// Direct entryMatchesTopic branches: project, title, touched, commands, and non-match.
	if !entryMatchesTopic(&catalogEntry{projectLow: "projects/apinet"}, topics[0]) {
		t.Fatal("projectLow match failed")
	}
	if !entryMatchesTopic(&catalogEntry{titleLow: "apinet outage"}, topics[0]) {
		t.Fatal("titleLow match failed")
	}
	if !entryMatchesTopic(&catalogEntry{touchedLow: []string{"/root/apinet/a.go"}}, topics[0]) {
		t.Fatal("touchedLow match failed")
	}
	if !entryMatchesTopic(&catalogEntry{cmdsLow: []string{"ssh apinet"}}, topics[0]) {
		t.Fatal("cmdsLow match failed")
	}
	if entryMatchesTopic(&catalogEntry{projectLow: "other"}, topics[0]) {
		t.Fatal("unrelated entry matched topic")
	}
	if _, ok := parseTopicTime("2026-11-20"); !ok {
		t.Fatal("date-only topic timestamp failed")
	}
	if _, ok := parseTopicTime("not-a-date"); ok {
		t.Fatal("invalid date should fail parseTopicTime")
	}
}
