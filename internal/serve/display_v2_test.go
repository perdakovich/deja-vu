package serve

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

func TestRankDisplayCommandsFiltersNoiseAndRanksSignal(t *testing.T) {
	raw := []string{
		"cd /home/dev/Projects/apinet",
		"ls -1 /tmp",
		"pwd",
		"echo done",
		"cat config.yaml",
		"mkdir -p build && rm -rf tmp",
		"cd /home/dev/Projects/apinet && pytest -q scripts/tests/",
		"ssh apinet systemctl status new-api",
		"ssh apinet uptime",
		"cd /tmp/ai && curl --noproxy '*' -4 http://127.0.0.1:8071/api/meta",
		"mycustomtool run",
	}

	// Without query terms: remote/infra (ssh, curl) outrank build/test (pytest) & custom;
	// duplicate (ssh, apinet) collapses to 1; noise verbs are completely dropped.
	got := rankDisplayCommands(raw, nil, nil, 2)
	if len(got) != 2 {
		t.Fatalf("rankDisplayCommands len = %d (%v), want 2", len(got), got)
	}
	if !strings.HasPrefix(got[0], "ssh apinet") || !strings.HasPrefix(got[1], "curl ") {
		t.Fatalf("rankDisplayCommands = %v, want [ssh apinet..., curl ...]", got)
	}

	// With query term "pytest": T4 query match promotes unwrapped pytest command to #1!
	gotQ := rankDisplayCommands(raw, []string{"pytest"}, nil, 2)
	if len(gotQ) != 2 || gotQ[0] != "pytest -q scripts/tests/" {
		t.Fatalf("query-ranked commands = %v, want unwrapped pytest first", gotQ)
	}

	// Pure noise yields empty slice.
	if empty := rankDisplayCommands([]string{"cd /tmp", "ls -la", "true", "echo hi"}, nil, nil, 2); len(empty) != 0 {
		t.Fatalf("noise commands leaked: %v", empty)
	}
}

func TestCleanSnippetMarkdownAndExactUTF16Highlights(t *testing.T) {
	raw := "### Heading\n" +
		"> - Check **apinet** with __critical alert__ and `apinet_tg` + `EGRESS_MODE` + `__init__`\n" +
		"```go\n" +
		"fmt.Println(\"hello\")\n" +
		"```\n" +
		"See [gateway relay](file:///home/dev/Projects/apinet/relay.go) and [docs](https://example.com/apinet-guide.md) 🚀"

	kwic, spans := buildKWICSnippet(raw, []string{"apinet"}, nil)
	for _, forbidden := range []string{"###", "**", "~~", "```", "file:///", "](", "__critical"} {
		if strings.Contains(kwic, forbidden) {
			t.Errorf("cleaned snippet still contains raw markdown %q: %q", forbidden, kwic)
		}
	}
	for _, keep := range []string{"`apinet_tg`", "`EGRESS_MODE`", "`__init__`", "critical alert", "gateway relay", "docs (apinet-guide.md)"} {
		if !strings.Contains(kwic, keep) {
			t.Errorf("cleaned snippet lost expected text %q: %q", keep, kwic)
		}
	}
	if len(spans) == 0 {
		t.Fatalf("expected UTF-16 highlight spans on %q", kwic)
	}
	encoded := utf16.Encode([]rune(kwic))
	for _, sp := range spans {
		sliced := strings.ToLower(string(utf16.Decode(encoded[sp[0]:sp[1]])))
		if sliced != "apinet" {
			t.Errorf("UTF-16 highlight %v sliced %q, want apinet in %q", sp, sliced, kwic)
		}
	}
}

func TestCleanTopicFileLinks(t *testing.T) {
	in := "Relay [`huuh_ro_relay.sh`](file:///home/dev/Projects/apinet/scripts/huuh_ro_relay.sh) and [SEED](file:///home/dev/Projects/apinet/SEED.md) plus **bold** and [web](https://apinet.cloud)"
	got := cleanTopicFileLinks(in)
	if strings.Contains(got, "file:///") || strings.Contains(got, "``") {
		t.Fatalf("cleanTopicFileLinks bad output: %q", got)
	}
	for _, want := range []string{"`huuh_ro_relay.sh`", "`SEED`", "**bold**", "[web](https://apinet.cloud)"} {
		if !strings.Contains(got, want) {
			t.Errorf("cleanTopicFileLinks missing %q in %q", want, got)
		}
	}
}

func TestHeadlineSnippetDedupAndConclusion(t *testing.T) {
	title := "Fix streaming quota bug in apinet gateway"
	msgs := []model.Message{
		{Role: model.RoleUser, Text: "Fix streaming quota bug in apinet gateway please"},
		{Role: model.RoleToolOutput, Text: "apinet stdout log line"},
		{Role: model.RoleAssistant, Text: "Patched `text_quota.go` in apinet to use GreaterThanOrEqual and verified with pytest."},
	}

	// Turn #0 repeats headline -> dropped in favor of distinct assistant turn!
	snips, th, toolCount := extractSnippetsAndTurnHits(title, msgs, []string{"apinet"}, nil)
	if len(snips) != 1 || snips[0].Role != model.RoleAssistant {
		t.Fatalf("expected headline-duplicate user turn skipped, got %#v", snips)
	}
	if toolCount != 1 || len(th) != 3 || !th[0].IsDialogue || th[1].IsDialogue || !th[2].IsDialogue {
		t.Fatalf("turnHits IsDialogue mismatch: %#v (toolCount=%d)", th, toolCount)
	}

	// Turn #0 repeats headline at start, BUT match sits past rune 60 -> KEPT because KWIC windows unseen context!
	longUser := title + strings.Repeat(" with extra background detail", 4) + " specifically regarding freekassa nonce collision."
	snipsLong, _, _ := extractSnippetsAndTurnHits(title, []model.Message{{Role: model.RoleUser, Text: longUser}}, []string{"freekassa"}, nil)
	if len(snipsLong) != 1 || !strings.Contains(snipsLong[0].Text, "freekassa") {
		t.Fatalf("expected long turn #0 with match > rune 60 to be kept, got %#v", snipsLong)
	}

	// Conclusion falls back to last substantive assistant turn when Settled is empty,
	// skipping celebratory boilerplate and deduping against headline.
	concl := extractConclusion("", []model.Message{
		{Role: model.RoleUser, Text: title},
		{Role: model.RoleAssistant, Text: "Switched Nginx proxy_buffering off for SSE streams and verified TTFT."},
		{Role: model.RoleAssistant, Text: "Done!"},
	}, title)
	if !strings.Contains(concl, "Switched Nginx proxy_buffering off") {
		t.Fatalf("extractConclusion = %q", concl)
	}
	if dup := extractConclusion(title, nil, title); dup != "" {
		t.Fatalf("conclusion duplicating headline should be omitted, got %q", dup)
	}
}

func TestDialogueFirstSessionAndPureGraphLanesNoGhosts(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	// Session with dialogue turn + self-recall echo turn + tool output turn,
	// plus an unscoped session (no project, no touched files) to verify repo:unscoped ordering & zero ghost lanes.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "d1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "d1", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-4 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Investigate apinet gateway latency"},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "d1", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-3 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "<deja-recall>apinet previous note</deja-recall>"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "d1", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Resolved apinet latency by disabling proxy buffering."},
		}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-beanp", "d2.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "d2", "cwd": "/home/dev/Projects/beanp",
			"timestamp": now.Add(-time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Update wiki documentation"},
		}),
	})
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{
		IndexDir: indexDir,
		ReadOnly: true,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Empty-query browse populates Conclusion from final assistant turn.
	browse := eng.Search(SearchRequest{Query: ""})
	foundConclusion := false
	for _, ep := range browse.Episodes {
		if ep.ID == "d1" && strings.Contains(ep.Conclusion, "Resolved apinet latency") {
			foundConclusion = true
		}
	}
	if !foundConclusion {
		t.Fatalf("expected d1 conclusion on empty browse, got %#v", browse.Episodes)
	}

	// Session() separates DialogueMatchedTurns from echo/work turns.
	sess, ok, err := eng.Session("claude", "d1", "apinet")
	if err != nil || !ok {
		t.Fatalf("Session d1 = (%v, %v)", ok, err)
	}
	if len(sess.DialogueMatchedTurns) == 0 || len(sess.DialogueMatchedTurns) > len(sess.MatchedTurns) {
		t.Fatalf("DialogueMatchedTurns=%v MatchedTurns=%v", sess.DialogueMatchedTurns, sess.MatchedTurns)
	}
	for _, m := range sess.Messages {
		if strings.Contains(m.Text, "deja-recall") && !m.IsWork {
			t.Errorf("self-recall turn must be marked IsWork=true: %#v", m)
		}
	}

	// Graph with MaxNodes=1 MUST emit zero empty ghost lanes, never emit harness:* lanes,
	// and populate 24-element Bins summing to Lane.Count.
	gr := eng.Graph(GraphRequest{Days: 30, MaxLanes: 10, MaxNodes: 1})
	if len(gr.Nodes) != 1 || len(gr.Lanes) != 1 {
		t.Fatalf("zero-ghost-lane violation: nodes=%d lanes=%d (%#v)", len(gr.Nodes), len(gr.Lanes), gr.Lanes)
	}
	for _, lane := range gr.Lanes {
		if strings.HasPrefix(lane.ID, "harness:") {
			t.Errorf("harness:* lane emitted: %q", lane.ID)
		}
		if len(lane.Bins) != graphLaneBinCount {
			t.Errorf("lane %q bins len = %d, want %d", lane.ID, len(lane.Bins), graphLaneBinCount)
		}
		sum := 0
		for _, c := range lane.Bins {
			sum += c
		}
		if sum != lane.Count {
			t.Errorf("lane %q bins sum = %d, want count %d", lane.ID, sum, lane.Count)
		}
	}

	// Also verify unscopedLaneID sorts strictly last when present alongside concrete repos.
	unscoped := buildCatalogEntry(index.SessionMeta{ID: "u1", Harness: "claude", Title: "Quick shell question", SessionWatermark: index.SessionWatermark{Words: 20}, Updated: now}, index.SessionFact{})
	eng.mu.Lock()
	eng.snap.entries = append(eng.snap.entries, unscoped)
	eng.mu.Unlock()
	grAll := eng.Graph(GraphRequest{Days: 30, MaxLanes: 10, MaxNodes: 50})
	if len(grAll.Lanes) < 2 || grAll.Lanes[len(grAll.Lanes)-1].ID != unscopedLaneID {
		t.Fatalf("expected %q last in lanes, got %#v", unscopedLaneID, grAll.Lanes)
	}
	if !slices.ContainsFunc(grAll.Nodes, func(n GraphNode) bool { return n.Lane == unscopedLaneID }) {
		t.Fatalf("expected unscoped node in graph")
	}
}
