package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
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
