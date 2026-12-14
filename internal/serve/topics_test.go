package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/userconfig"
)

func TestTopicBoardParsingIntoTopicCardAndTopicSummary(t *testing.T) {
	topicsDir := t.TempDir()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	cards := map[string]string{
		"_TEMPLATE.md": "# TOPIC: <topic_name>\nTopic: <topic_name>\nBoard: #<board_slug>\n",
		"browser.md": `# TOPIC: browser

Topic: browser
Domain: browser
Board: #gb
Updated: 2026-12-08T10:00:00Z

## 1. Context (C1)
Firefox automation bridge and semantic wireframe daemon.

## 3. Constraints & Non-Negotiable Invariants (C3)
1. Keep JSON stdout under 4 KB.
`,
		"phorge.md": `# TOPIC: phorge

Topic: phorge
Domain: foundry
board: ` + "`foundry`" + `
Updated: 2026-12-08T10:00:00Z

## 1. Context (C1)
Ring-1 Phorge workboard and review plane.
`,
		"perdach.md": `# TOPIC: perdach

Topic: perdach
Domain: infra
Updated: 2026-12-08T10:00:00Z

## 1. Context (C1)
Unmapped legacy host topic without a Board header.
`,
	}
	for name, content := range cards {
		if err := os.WriteFile(filepath.Join(topicsDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	parsed := loadTopics(topicsDir)
	if len(parsed) != 3 {
		t.Fatalf("loadTopics = %d, want 3", len(parsed))
	}
	bySlug := map[string]parsedTopic{}
	for _, pt := range parsed {
		bySlug[pt.slug] = pt
	}
	if bySlug["browser"].board != "#gb" {
		t.Fatalf("browser.board = %q, want #gb", bySlug["browser"].board)
	}
	if bySlug["phorge"].board != "#foundry" {
		t.Fatalf("phorge.board = %q, want #foundry", bySlug["phorge"].board)
	}
	if bySlug["perdach"].board != "" {
		t.Fatalf("perdach.board = %q, want empty", bySlug["perdach"].board)
	}

	entries := []*catalogEntry{
		buildCatalogEntry(index.SessionMeta{
			ID: "sess-gb-1", Harness: "antigravity", Project: "Projects/beanp",
			Title: "Fix gb wireframe snap", Updated: now.Add(-2 * time.Hour),
			SessionWatermark: index.SessionWatermark{Words: 500},
		}, index.SessionFact{}),
		buildCatalogEntry(index.SessionMeta{
			ID: "sess-ph-1", Harness: "antigravity", Project: "Projects/beanp",
			Title: "Route phorge ticket queue", Updated: now.Add(-1 * time.Hour),
			SessionWatermark: index.SessionWatermark{Words: 400},
		}, index.SessionFact{}),
	}
	autoCat := buildAutoTopics(entries, parsed, FacetRules{}, now)
	snap := &catalogSnapshot{
		entries:    entries,
		topics:     parsed,
		autoTopics: autoCat,
	}

	tsBrowser, ok := autoCat.bySlug["browser"]
	if !ok || tsBrowser.Board != "#gb" {
		t.Fatalf("TopicSummary[browser].Board = %q (ok=%v), want #gb", tsBrowser.Board, ok)
	}
	tsPhorge, ok := autoCat.bySlug["phorge"]
	if !ok || tsPhorge.Board != "#foundry" {
		t.Fatalf("TopicSummary[phorge].Board = %q (ok=%v), want #foundry", tsPhorge.Board, ok)
	}
	tsPerdach, ok := autoCat.bySlug["perdach"]
	if !ok || tsPerdach.Board != "" {
		t.Fatalf("TopicSummary[perdach].Board = %q (ok=%v), want empty", tsPerdach.Board, ok)
	}
	rawPerdachJSON, err := json.Marshal(tsPerdach)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawPerdachJSON), `"board"`) {
		t.Fatalf("expected empty Board to be omitted from TopicSummary JSON, got: %s", rawPerdachJSON)
	}

	cardFacet := snap.matchTopic(ParseQuery("+topic:browser", now, FacetRules{}))
	if cardFacet == nil || cardFacet.Board != "#gb" {
		t.Fatalf("matchTopic(+topic:browser) = %#v, want Board=#gb", cardFacet)
	}
	cardTerm := snap.matchTopic(ParseQuery("phorge", now, FacetRules{}))
	if cardTerm == nil || cardTerm.Board != "#foundry" {
		t.Fatalf("matchTopic(phorge) = %#v, want Board=#foundry", cardTerm)
	}
	fromSummary := topicCardFromSummary(tsBrowser)
	if fromSummary.Board != "#gb" {
		t.Fatalf("topicCardFromSummary.Board = %q, want #gb", fromSummary.Board)
	}

	if !topicMatchesQuery(tsPhorge, ParseQuery("#foundry", now, FacetRules{})) {
		t.Fatal("expected topicMatchesQuery to match Board #foundry")
	}
}

func TestMultiDirSplitLoadTopicsAndEngineStampReload(t *testing.T) {
	tmp := t.TempDir()
	dir1 := filepath.Join(tmp, "dir1-topics")
	dir2 := filepath.Join(tmp, "dir2-topics")
	idxDir := filepath.Join(tmp, "index.db")
	for _, d := range []string{dir1, dir2, idxDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	for _, disabled := range []string{"", "   ", "off", "OFF", "none", "0", "false"} {
		if got := splitTopicsDirs(disabled); len(got) != 0 {
			t.Fatalf("splitTopicsDirs(%q) = %v, want empty", disabled, got)
		}
	}

	sep := string(os.PathListSeparator)
	rawParts := []string{" " + dir1 + " ", "", "off", filepath.Join(dir1, "."), dir2, dir1}
	linkDir := filepath.Join(tmp, "dir1-link")
	if symlinkErr := os.Symlink(dir1, linkDir); symlinkErr == nil {
		rawParts = append(rawParts, linkDir)
	}
	gotDirs := splitTopicsDirs(strings.Join(rawParts, sep))
	if len(gotDirs) != 2 || gotDirs[0] != filepath.Clean(dir1) || gotDirs[1] != filepath.Clean(dir2) {
		t.Fatalf("splitTopicsDirs dedupe/order = %v, want [%s %s]", gotDirs, dir1, dir2)
	}

	apinetPrimary := `# TOPIC: apinet

Topic: apinet
Domain: infra
Board: #apinet-primary
Updated: 2026-12-10T10:00:00Z

## 1. Context (C1)
Primary override card from dir1.

## 3. Constraints & Non-Negotiable Invariants (C3)
1. Primary dir1 invariant wins.
`
	apinetFallback := `# TOPIC: apinet

Topic: apinet
Domain: infra
Board: #apinet-fallback
Updated: 2026-12-08T10:00:00Z

## 1. Context (C1)
Shadowed fallback card from dir2.

## 3. Constraints & Non-Negotiable Invariants (C3)
1. Shadowed dir2 invariant must not win.
`
	dejaCard := `# TOPIC: deja

Topic: deja
Domain: memory
Board: #deja
Updated: 2026-12-10T10:00:00Z

## 1. Context (C1)
Memory index and RCU catalog.
`
	phasmaCard := `# TOPIC: phasma

Topic: phasma
Domain: relay
Board: #phasma
Updated: 2026-12-10T10:00:00Z

## 1. Context (C1)
Relay subscription router.
`
	if err := os.WriteFile(filepath.Join(dir1, "apinet.md"), []byte(apinetPrimary), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir1, "deja.md"), []byte(dejaCard), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "apinet.md"), []byte(apinetFallback), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "phasma.md"), []byte(phasmaCard), 0o644); err != nil {
		t.Fatal(err)
	}

	multiSpec := dir1 + sep + dir2
	parsed := loadTopics(multiSpec)
	if len(parsed) != 3 {
		t.Fatalf("loadTopics(multiSpec) count = %d, want 3 (%+v)", len(parsed), parsed)
	}
	bySlug := make(map[string]parsedTopic, len(parsed))
	for _, pt := range parsed {
		bySlug[pt.slug] = pt
	}
	if bySlug["apinet"].board != "#apinet-primary" || !strings.Contains(bySlug["apinet"].c1Summary, "Primary override card") {
		t.Fatalf("expected dir1 apinet card to win slug deduplication, got %+v", bySlug["apinet"])
	}
	if bySlug["deja"].board != "#deja" || bySlug["phasma"].board != "#phasma" {
		t.Fatalf("unexpected merged topics: deja=%+v phasma=%+v", bySlug["deja"], bySlug["phasma"])
	}

	stamp1 := topicsDirStamp(multiSpec)
	if stamp1 == "" || topicsDirStamp(multiSpec) != stamp1 {
		t.Fatalf("expected non-empty deterministic multi-dir stamp, got %q", stamp1)
	}

	eng, err := NewEngine(Config{
		IndexDir:  idxDir,
		TopicsDir: multiSpec,
		ReadOnly:  true,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	if got := strings.Join(eng.Meta().TopicsAvailable, ","); got != "apinet,deja,phasma" {
		t.Fatalf("initial TopicsAvailable = %q, want apinet,deja,phasma", got)
	}

	// Adding a card in sibling dir2 must change topicsDirStamp and trigger RCU snapshot reload.
	korolCard := `# TOPIC: korol

Topic: korol
Domain: infra
Board: #infra
Updated: 2026-12-11T10:00:00Z

## 1. Context (C1)
Workstation host configuration.
`
	if writeErr := os.WriteFile(filepath.Join(dir2, "korol.md"), []byte(korolCard), 0o644); writeErr != nil {
		t.Fatal(writeErr)
	}
	stamp2 := topicsDirStamp(multiSpec)
	if stamp2 == stamp1 {
		t.Fatalf("adding korol.md to dir2 did not change topicsDirStamp (%q)", stamp2)
	}
	if reloadErr := eng.ReloadIfStale(); reloadErr != nil {
		t.Fatalf("ReloadIfStale after adding korol.md: %v", reloadErr)
	}
	if got := strings.Join(eng.Meta().TopicsAvailable, ","); got != "apinet,deja,korol,phasma" {
		t.Fatalf("reloaded TopicsAvailable = %q, want apinet,deja,korol,phasma", got)
	}

	// Editing an existing card in sibling dir2 must also update topicsDirStamp and reload card metadata.
	phasmaUpdated := strings.Replace(phasmaCard, "Board: #phasma", "Board: #phasma-v2", 1) + "\n- Extra invariant.\n"
	phasmaPath := filepath.Join(dir2, "phasma.md")
	if writeErr := os.WriteFile(phasmaPath, []byte(phasmaUpdated), 0o644); writeErr != nil {
		t.Fatal(writeErr)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(phasmaPath, future, future)
	if stamp3 := topicsDirStamp(multiSpec); stamp3 == stamp2 {
		t.Fatalf("editing phasma.md in dir2 did not change topicsDirStamp (%q)", stamp3)
	}
	if reloadErr := eng.ReloadIfStale(); reloadErr != nil {
		t.Fatalf("ReloadIfStale after editing phasma.md: %v", reloadErr)
	}
	sr := eng.Search(SearchRequest{Query: "+topic:phasma"})
	if sr.Topic == nil || sr.Topic.Board != "#phasma-v2" {
		t.Fatalf("expected reloaded phasma card with Board=#phasma-v2, got %+v", sr.Topic)
	}

	// Deleting a card in sibling dir2 must change topicsDirStamp and drop it on reload.
	if rmErr := os.Remove(filepath.Join(dir2, "korol.md")); rmErr != nil {
		t.Fatal(rmErr)
	}
	if reloadErr := eng.ReloadIfStale(); reloadErr != nil {
		t.Fatalf("ReloadIfStale after deleting korol.md: %v", reloadErr)
	}
	if got := strings.Join(eng.Meta().TopicsAvailable, ","); got != "apinet,deja,phasma" {
		t.Fatalf("reloaded TopicsAvailable after delete = %q, want apinet,deja,phasma", got)
	}

	// Policy ignore gate: an ignored sibling topics dir must be skipped by loadTopics.
	policyFile := filepath.Join(tmp, "policy.json")
	if writeErr := os.WriteFile(policyFile, []byte(`{"ignore":["*dir2-topics*"]}`), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	t.Setenv("DEJA_POLICY_FILE", policyFile)
	filtered := loadTopics(multiSpec)
	sawDir1Deja := false
	for _, pt := range filtered {
		if pt.slug == "phasma" {
			t.Fatalf("loadTopics leaked card from policy-ignored dir2: %+v", pt)
		}
		if pt.slug == "deja" {
			sawDir1Deja = true
		}
	}
	if !sawDir1Deja {
		t.Fatalf("expected non-ignored dir1 deja card to remain visible, got %+v", filtered)
	}
}

func TestEngineLiveReloadsTopicsRootsFromUserConfig(t *testing.T) {
	tmp := t.TempDir()
	dir1 := filepath.Join(tmp, "topics-1")
	dir2 := filepath.Join(tmp, "topics-2")
	idxDir := filepath.Join(tmp, "index.db")
	for _, d := range []string{dir1, dir2, idxDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeCard := func(dir, name, board, body string) {
		t.Helper()
		src := "# TOPIC: " + strings.TrimSuffix(name, ".md") + "\n\nTopic: " + strings.TrimSuffix(name, ".md") + "\nBoard: " + board + "\nUpdated: 2026-12-10T10:00:00Z\n\n## 1. Context (C1)\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeCard(dir1, "deja.md", "#deja", "Memory engine from dir1.")
	writeCard(dir1, "shared.md", "#shared-dir1", "Shared card from dir1.")
	writeCard(dir2, "apinet.md", "#apinet", "Gateway from dir2.")
	writeCard(dir2, "shared.md", "#shared-dir2", "Shared card from dir2.")

	cfgPath := filepath.Join(tmp, "config.toml")
	t.Setenv("DEJA_CONFIG_FILE", cfgPath)
	t.Setenv("DEJA_TOPICS_DIR", "")
	if err := os.Unsetenv("DEJA_TOPICS_DIR"); err != nil {
		t.Fatal(err)
	}

	bumpMtime := time.Now().Add(2 * time.Second)
	writeCfg := func(roots ...string) {
		t.Helper()
		quoted := make([]string, 0, len(roots))
		for _, r := range roots {
			quoted = append(quoted, `"`+filepath.ToSlash(r)+`"`)
		}
		body := "[topics]\nroots = [" + strings.Join(quoted, ", ") + "]\n"
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		bumpMtime = bumpMtime.Add(2 * time.Second)
		_ = os.Chtimes(cfgPath, bumpMtime, bumpMtime)
	}

	// 1. Unpinned engine (empty TopicsDir) loads initial [topics] roots and live-reloads changes.
	writeCfg(dir1)
	eng, err := NewEngine(Config{
		IndexDir: idxDir,
		ReadOnly: true,
	})
	if err != nil {
		t.Fatalf("NewEngine(unpinned): %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	if got := strings.Join(eng.Meta().TopicsAvailable, ","); got != "deja,shared" {
		t.Fatalf("initial TopicsAvailable = %q, want deja,shared", got)
	}

	// Adding dir2 to config.toml triggers reload on ReloadIfStale.
	writeCfg(dir1, dir2)
	if reloadErr := eng.ReloadIfStale(); reloadErr != nil {
		t.Fatalf("ReloadIfStale(add dir2): %v", reloadErr)
	}
	if got := strings.Join(eng.Meta().TopicsAvailable, ","); got != "apinet,deja,shared" {
		t.Fatalf("reloaded TopicsAvailable = %q, want apinet,deja,shared", got)
	}
	if sr := eng.Search(SearchRequest{Query: "+topic:shared"}); sr.Topic == nil || sr.Topic.Board != "#shared-dir1" {
		t.Fatalf("expected dir1 shared card to win first, got %+v", sr.Topic)
	}

	// Reordering roots to [dir2, dir1] reloads with dir2 winning duplicate slug.
	writeCfg(dir2, dir1)
	if reloadErr := eng.ReloadIfStale(); reloadErr != nil {
		t.Fatalf("ReloadIfStale(reorder): %v", reloadErr)
	}
	if sr := eng.Search(SearchRequest{Query: "+topic:shared"}); sr.Topic == nil || sr.Topic.Board != "#shared-dir2" {
		t.Fatalf("expected dir2 shared card to win after reorder, got %+v", sr.Topic)
	}

	// Clearing [topics] roots empties topics on reload.
	writeCfg()
	if reloadErr := eng.ReloadIfStale(); reloadErr != nil {
		t.Fatalf("ReloadIfStale(clear): %v", reloadErr)
	}
	if got := eng.Meta().TopicsAvailable; len(got) != 0 {
		t.Fatalf("expected empty TopicsAvailable after clearing roots, got %v", got)
	}

	// 2. Engine started via userconfig.Apply() (matching deja serve / deja daemon startup) also live-reloads.
	writeCfg(dir1)
	restore := userconfig.Apply()
	t.Cleanup(restore)
	appliedEng, err := NewEngine(Config{
		IndexDir:  idxDir,
		TopicsDir: os.Getenv("DEJA_TOPICS_DIR"),
		ReadOnly:  true,
	})
	if err != nil {
		t.Fatalf("NewEngine(applied): %v", err)
	}
	t.Cleanup(func() { _ = appliedEng.Close() })
	if got := strings.Join(appliedEng.Meta().TopicsAvailable, ","); got != "deja,shared" {
		t.Fatalf("applied initial TopicsAvailable = %q, want deja,shared", got)
	}
	writeCfg(dir1, dir2)
	if reloadErr := appliedEng.ReloadIfStale(); reloadErr != nil {
		t.Fatalf("applied ReloadIfStale(add dir2): %v", reloadErr)
	}
	if got := strings.Join(appliedEng.Meta().TopicsAvailable, ","); got != "apinet,deja,shared" {
		t.Fatalf("applied reloaded TopicsAvailable = %q, want apinet,deja,shared", got)
	}
	restore()

	// 3. Pinned TopicsDir (--topics-dir or explicit dir) is NOT overridden when config.toml changes.
	writeCfg(dir2)
	pinnedEng, err := NewEngine(Config{
		IndexDir:  idxDir,
		TopicsDir: dir1,
		ReadOnly:  true,
	})
	if err != nil {
		t.Fatalf("NewEngine(pinned): %v", err)
	}
	t.Cleanup(func() { _ = pinnedEng.Close() })
	if got := strings.Join(pinnedEng.Meta().TopicsAvailable, ","); got != "deja,shared" {
		t.Fatalf("pinned initial TopicsAvailable = %q, want deja,shared", got)
	}
	writeCfg(dir2, dir1)
	if reloadErr := pinnedEng.ReloadIfStale(); reloadErr != nil {
		t.Fatalf("pinned ReloadIfStale: %v", reloadErr)
	}
	if got := strings.Join(pinnedEng.Meta().TopicsAvailable, ","); got != "deja,shared" {
		t.Fatalf("pinned TopicsAvailable should ignore config.toml edits, got %q", got)
	}

	// 4. Pinned "off" (--topics-dir=off) stays disabled even when config.toml sets roots.
	offEng, err := NewEngine(Config{
		IndexDir:  idxDir,
		TopicsDir: "off",
		ReadOnly:  true,
	})
	if err != nil {
		t.Fatalf("NewEngine(off): %v", err)
	}
	t.Cleanup(func() { _ = offEng.Close() })
	if got := offEng.Meta().TopicsAvailable; len(got) != 0 {
		t.Fatalf("pinned off TopicsAvailable = %v, want empty", got)
	}
}
