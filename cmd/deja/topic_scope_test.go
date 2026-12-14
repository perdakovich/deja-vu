package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestTopicScopeCardDiscoveryAndExtraction(t *testing.T) {
	tmp := hermeticEnv(t)
	beanp := filepath.Join(tmp, "Projects", "beanp")
	topicsDir := filepath.Join(beanp, "wiki", "topics")
	dejaRepo := filepath.Join(tmp, "Projects", "deja-vu")
	for _, d := range []string{
		filepath.Join(beanp, ".git"),
		topicsDir,
		filepath.Join(dejaRepo, ".git"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	dejaCard := `# TOPIC: deja

Topic: deja
Board: #deja
Aliases: deja-memory, episodic-memory

## 1. Context (C1)
` + "`deja`" + ` in ` + "`" + filepath.ToSlash(dejaRepo) + "`" + ` is the local episodic memory engine.

## 2. Concepts & Mental Model (C2)
- **Unified RCU Daemon (` + "`cmd/deja/daemon.go`" + `, ` + "`internal/embed/djv3.go`" + `)**: Shares one engine and mmap sidecar.

## 4. Connections & Canonical Pointers (C4)
- **Repository Root**: [` + filepath.ToSlash(dejaRepo) + `](file://` + filepath.ToSlash(dejaRepo) + `)
- **Core Files**: [cmd/deja/recall_cli.go](file://` + filepath.ToSlash(dejaRepo) + `/cmd/deja/recall_cli.go) · [internal/embed/djv3.go](file://` + filepath.ToSlash(dejaRepo) + `/internal/embed/djv3.go)
- **Sibling Topics**: [herdr-fork.md](file://` + filepath.ToSlash(topicsDir) + `/herdr-fork.md), [gorge.md](file://` + filepath.ToSlash(topicsDir) + `/gorge.md)
`
	if err := os.WriteFile(filepath.Join(topicsDir, "deja.md"), []byte(dejaCard), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_TOPIC_CARDS_DIR", topicsDir)

	spec := resolveTopicScope(dejaRepo, "deja", policy.Load(), policy.ActivationMCP, "")
	if spec.CardName != "deja.md" {
		t.Fatalf("CardName = %q, want deja.md", spec.CardName)
	}
	if spec.Board != "#deja" {
		t.Errorf("Board = %q, want #deja", spec.Board)
	}
	if !slices.Contains(spec.Repos, "deja-vu") {
		t.Errorf("Repos = %v, want deja-vu", spec.Repos)
	}
	if slices.Contains(spec.Repos, "beanp") {
		t.Errorf("Repos should not include umbrella beanp for topic:deja: %v", spec.Repos)
	}
	for _, wantPath := range []string{"wiki/topics/deja.md", "beanp/wiki/topics/deja.md", "cmd/deja/", "internal/embed/"} {
		if !slices.Contains(spec.Paths, wantPath) {
			t.Errorf("Paths = %v, missing %q", spec.Paths, wantPath)
		}
	}
	for _, bad := range []string{"herdr-fork", "gorge", "wiki/topics/herdr-fork.md"} {
		if slices.Contains(spec.Tokens, bad) || slices.Contains(spec.Repos, bad) || slices.Contains(spec.Paths, bad) {
			t.Errorf("sibling topic %q leaked into spec: %+v", bad, spec)
		}
	}
	if !slices.Contains(spec.Tokens, "deja-memory") {
		t.Errorf("Tokens = %v, missing alias deja-memory", spec.Tokens)
	}

	// Alias resolution finds deja.md when queried by alias.
	aliasSpec := resolveTopicScope(dejaRepo, "deja-memory", policy.Load(), policy.ActivationMCP, "")
	if aliasSpec.CardName != "deja.md" {
		t.Errorf("alias lookup CardName = %q, want deja.md", aliasSpec.CardName)
	}

	// Missing card degrades cleanly to slug-based tokens/repos without error.
	missingSpec := resolveTopicScope(dejaRepo, "god-thread", policy.Load(), policy.ActivationMCP, "")
	if missingSpec.CardName != "" {
		t.Errorf("missing card CardName = %q, want empty", missingSpec.CardName)
	}
	if !slices.Contains(missingSpec.Tokens, "god-thread") || !slices.Contains(missingSpec.Tokens, "god thread") || missingSpec.QueryFallback != "god-thread" {
		t.Errorf("missing card fallback spec unexpected: %+v", missingSpec)
	}
}

func TestTopicScopeFilterHitsByTopicCrossRepo(t *testing.T) {
	spec := topicScopeSpec{
		Slug:          "deja",
		CardName:      "deja.md",
		Board:         "#deja",
		Tokens:        []string{"deja", "deja-vu"},
		Repos:         []string{"deja-vu", "deja"},
		Paths:         []string{"wiki/topics/deja.md", "beanp/wiki/topics/deja.md", "cmd/deja/", "internal/embed/"},
		QueryFallback: "deja",
	}

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	hits := []search.Hit{
		{
			Session: model.Session{
				ID: "s-dejavu", Harness: "claude", Project: "deja-vu",
				Title:   "Tune strongLexical threshold",
				Updated: now,
			},
		},
		{
			Session: model.Session{
				ID: "s-umbrella", Harness: "claude", Project: "umbrella",
				Title:   "Umbrella debugging",
				Touched: []string{"/home/dev/Projects/deja-vu/cmd/deja/recall_cli.go"},
				Updated: now.Add(-time.Hour),
			},
		},
		{
			Session: model.Session{
				ID: "s-beanp-deja", Harness: "claude", Project: "beanp",
				Title:   "Refresh #deja topic card",
				Touched: []string{"/home/dev/Projects/beanp/wiki/topics/deja.md"},
				Updated: now.Add(-2 * time.Hour),
			},
		},
		{
			Session: model.Session{
				ID: "s-beanp-other", Harness: "claude", Project: "beanp",
				Title:   "Fix agyctl dashboard",
				Touched: []string{"/home/dev/Projects/beanp/wiki/topics/agyctl.md"},
				Updated: now.Add(-3 * time.Hour),
			},
		},
		{
			Session: model.Session{
				ID: "s-unrelated", Harness: "claude", Project: "other-repo",
				Title:   "Nginx TLS config",
				Updated: now.Add(-4 * time.Hour),
			},
			Snippets: []string{"strongLexical proxy header"},
		},
	}

	got := filterHitsByTopic(hits, spec)
	gotIDs := make([]string, 0, len(got))
	for _, h := range got {
		gotIDs = append(gotIDs, h.Session.ID)
	}
	wantIDs := []string{"s-dejavu", "s-umbrella", "s-beanp-deja"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("filterHitsByTopic IDs = %v, want %v", gotIDs, wantIDs)
	}
}

func seedTopicCrossRepoFixture(t *testing.T) (dir, dejaRepo, topicsDir string) {
	t.Helper()
	tmp := hermeticEnv(t)
	beanp := filepath.Join(tmp, "Projects", "beanp")
	topicsDir = filepath.Join(beanp, "wiki", "topics")
	dejaRepo = filepath.Join(tmp, "Projects", "deja-vu")
	umbrellaDir := filepath.Join(tmp, "umbrella")
	otherRepo := filepath.Join(tmp, "Projects", "other-repo")
	for _, d := range []string{
		filepath.Join(beanp, ".git"),
		topicsDir,
		filepath.Join(dejaRepo, ".git"),
		umbrellaDir,
		filepath.Join(otherRepo, ".git"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	dejaCard := `# TOPIC: deja

Topic: deja
Board: #deja

## 1. Context (C1)
` + "`deja`" + ` (` + "`" + filepath.ToSlash(dejaRepo) + "`" + `) is the local episodic memory engine.

## 4. Connections & Canonical Pointers (C4)
- **Repository Root**: [` + filepath.ToSlash(dejaRepo) + `](file://` + filepath.ToSlash(dejaRepo) + `)
- **CLI & Embed**: [cmd/deja/recall_cli.go](file://` + filepath.ToSlash(dejaRepo) + `/cmd/deja/recall_cli.go) · [internal/embed/djv3.go](file://` + filepath.ToSlash(dejaRepo) + `/internal/embed/djv3.go)
`
	if err := os.WriteFile(filepath.Join(topicsDir, "deja.md"), []byte(dejaCard), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_TOPIC_CARDS_DIR", topicsDir)

	claudeRoot := os.Getenv("DEJA_CLAUDE_ROOT")
	writeSess := func(dirKey, cwd, sid, ts, userMsg, assistantMsg, editPath string) {
		t.Helper()
		pDir := filepath.Join(claudeRoot, dirKey)
		if err := os.MkdirAll(pDir, 0o755); err != nil {
			t.Fatal(err)
		}
		lines := []string{
			fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"timestamp":%q,"message":{"role":"user","content":%q}}`, sid, cwd, ts, userMsg),
		}
		if editPath != "" {
			lines = append(lines,
				fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":%q,"timestamp":%q,"message":{"role":"assistant","content":[{"type":"tool_use","id":"e1","name":"Edit","input":{"file_path":%q,"old_string":"a","new_string":"b"}}]}}`, sid, cwd, ts, editPath),
			)
		}
		lines = append(lines,
			fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":%q,"timestamp":%q,"message":{"role":"assistant","content":%q}}`, sid, cwd, ts, assistantMsg),
		)
		writeClaudeFixture(t, filepath.Join(pDir, sid+".jsonl"), sid, lines)
	}

	// 1. deja-vu repo session: mentions strongLexical without saying "deja" in text.
	writeSess("-deja-vu", dejaRepo, "sess-dejavu-1", "2026-12-12T10:00:00Z",
		"Tune strongLexical threshold in bm25 ranking",
		"Updated strongLexical cutoff to 0.72 and verified bm25 tests.",
		filepath.Join(dejaRepo, "internal", "search", "bm25.go"),
	)
	// 2. umbrella umbrella session: discusses strongLexical and touches cmd/deja/recall_cli.go.
	writeSess("-umbrella", umbrellaDir, "sess-umbrella-1", "2026-12-13T10:00:00Z",
		"Wire strongLexical into cmd/deja/recall_cli.go for cross-repo recall",
		"Finished wiring cmd/deja/recall_cli.go and verified strongLexical behavior.",
		filepath.Join(dejaRepo, "cmd", "deja", "recall_cli.go"),
	)
	// 3. beanp session: discusses strongLexical and #deja topic card.
	writeSess("-beanp", beanp, "sess-beanp-deja", "2026-12-14T10:00:00Z",
		"Document strongLexical invariant in #deja wiki/topics/deja.md",
		"Updated wiki/topics/deja.md with strongLexical rule.",
		filepath.Join(topicsDir, "deja.md"),
	)
	// 4. beanp unrelated session: mentions strongLexical for another subsystem.
	writeSess("-beanp", beanp, "sess-beanp-other", "2026-12-11T10:00:00Z",
		"Check strongLexical helper in agyctl dashboard",
		"Fixed agyctl dashboard rendering.",
		filepath.Join(beanp, "src", "agyctl", "dashboard.py"),
	)
	// 5. completely unrelated repo session: mentions strongLexical.
	writeSess("-other-repo", otherRepo, "sess-other-1", "2026-12-14T11:00:00Z",
		"Experiment with strongLexical parser in nginx module",
		"Completed unrelated strongLexical test in other-repo.",
		filepath.Join(otherRepo, "nginx.conf"),
	)
	// 6. god-thread session (no wiki/topics/god-thread.md card exists).
	writeSess("-umbrella", umbrellaDir, "sess-god-thread", "2026-12-10T10:00:00Z",
		"Investigate god-thread compiler lock contention",
		"Added flock guard for god-thread builds.",
		"",
	)

	dir = index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	return dir, dejaRepo, topicsDir
}

func TestTopicScopeRecallAndSearchEndToEnd(t *testing.T) {
	dir, dejaRepo, _ := seedTopicCrossRepoFixture(t)
	t.Chdir(dejaRepo)

	// Case A: CLI recall with topic:deja + query text bridges deja-vu, umbrella, and beanp.
	var cliBuf bytes.Buffer
	if err := runRecallIO(dir, dejaRepo, []string{"topic:deja strongLexical"}, &cliBuf, &bytes.Buffer{}); err != nil {
		t.Fatalf("CLI recall Case A: %v", err)
	}
	cliOut := cliBuf.String()
	if !strings.Contains(cliOut, "[topic:deja]") {
		t.Errorf("CLI recall Case A missing [topic:deja] header:\n%s", cliOut)
	}
	for _, want := range []string{"sess-dejavu-1", "sess-umbrella-1", "sess-beanp-deja"} {
		if !strings.Contains(cliOut, want) {
			t.Errorf("CLI recall Case A missing cross-repo session %q:\n%s", want, cliOut)
		}
	}
	for _, unwanted := range []string{"sess-other-1", "sess-beanp-other"} {
		if strings.Contains(cliOut, unwanted) {
			t.Errorf("CLI recall Case A leaked non-topic session %q:\n%s", unwanted, cliOut)
		}
	}

	// Case B: CLI recall with bare topic:deja (no extra query text) must succeed and bridge all 3 repos.
	cliBuf.Reset()
	if err := runRecallIO(dir, dejaRepo, []string{"topic:deja"}, &cliBuf, &bytes.Buffer{}); err != nil {
		t.Fatalf("CLI recall Case B (bare topic): %v", err)
	}
	bareOut := cliBuf.String()
	if !strings.Contains(bareOut, "[topic:deja]") {
		t.Errorf("CLI recall Case B missing [topic:deja] header:\n%s", bareOut)
	}
	for _, want := range []string{"sess-dejavu-1", "sess-umbrella-1", "sess-beanp-deja"} {
		if !strings.Contains(bareOut, want) {
			t.Errorf("CLI recall Case B missing cross-repo session %q:\n%s", want, bareOut)
		}
	}
	for _, unwanted := range []string{"sess-other-1", "sess-beanp-other"} {
		if strings.Contains(bareOut, unwanted) {
			t.Errorf("CLI recall Case B leaked non-topic session %q:\n%s", unwanted, bareOut)
		}
	}

	// Explicit proj:beanp with topic:deja honors proj:beanp (does not clobber).
	cliBuf.Reset()
	if err := runRecallIO(dir, dejaRepo, []string{"topic:deja proj:beanp strongLexical"}, &cliBuf, &bytes.Buffer{}); err != nil {
		t.Fatalf("CLI recall explicit proj: %v", err)
	}
	projOut := cliBuf.String()
	if !strings.Contains(projOut, "sess-beanp-deja") {
		t.Errorf("explicit proj:beanp missing sess-beanp-deja:\n%s", projOut)
	}
	for _, unwanted := range []string{"sess-dejavu-1", "sess-umbrella-1", "sess-other-1", "sess-beanp-other"} {
		if strings.Contains(projOut, unwanted) {
			t.Errorf("explicit proj:beanp leaked %q:\n%s", unwanted, projOut)
		}
	}

	// Missing topic card fallback: bare topic:god-thread finds sess-god-thread.
	cliBuf.Reset()
	if err := runRecallIO(dir, dejaRepo, []string{"topic:god-thread"}, &cliBuf, &bytes.Buffer{}); err != nil {
		t.Fatalf("CLI recall missing card bare topic: %v", err)
	}
	if !strings.Contains(cliBuf.String(), "sess-god-thread") || !strings.Contains(cliBuf.String(), "[topic:god-thread]") {
		t.Errorf("missing-card bare topic failed:\n%s", cliBuf.String())
	}

	// MCP single recall: Case A and Case B.
	mcpCaseA, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"recall","q":"topic:deja strongLexical"}`))
	if err != nil {
		t.Fatalf("MCP recall Case A: %v", err)
	}
	if !strings.Contains(mcpCaseA, "[topic:deja]") || !strings.Contains(mcpCaseA, "sess-dejavu-1") || !strings.Contains(mcpCaseA, "sess-umbrella-1") || !strings.Contains(mcpCaseA, "sess-beanp-deja") {
		t.Errorf("MCP recall Case A unexpected:\n%s", mcpCaseA)
	}
	if strings.Contains(mcpCaseA, "sess-other-1") {
		t.Errorf("MCP recall Case A leaked sess-other-1:\n%s", mcpCaseA)
	}

	mcpCaseB, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"recall","q":"topic:deja"}`))
	if err != nil {
		t.Fatalf("MCP recall Case B: %v", err)
	}
	if !strings.Contains(mcpCaseB, "[topic:deja]") || !strings.Contains(mcpCaseB, "sess-dejavu-1") || !strings.Contains(mcpCaseB, "sess-umbrella-1") || !strings.Contains(mcpCaseB, "sess-beanp-deja") {
		t.Errorf("MCP recall Case B unexpected:\n%s", mcpCaseB)
	}

	// MCP batch recall with bare topic + topic+query.
	mcpBatch, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"recall","qs":["topic:deja","topic:god-thread"]}`))
	if err != nil {
		t.Fatalf("MCP batch recall: %v", err)
	}
	if !strings.Contains(mcpBatch, "[topic:deja]") || !strings.Contains(mcpBatch, "[topic:god-thread]") || !strings.Contains(mcpBatch, "sess-god-thread") {
		t.Errorf("MCP batch recall unexpected:\n%s", mcpBatch)
	}

	// CLI search --json: Case A and Case B.
	type searchOut struct {
		Hits []search.Hit `json:"hits"`
	}
	rawSearchA, err := captureRun(t, "search", "--json", "topic:deja strongLexical")
	if err != nil {
		t.Fatalf("CLI search Case A: %v", err)
	}
	var parsedA searchOut
	if uerr := json.Unmarshal([]byte(rawSearchA), &parsedA); uerr != nil {
		t.Fatalf("unmarshal CLI search Case A: %v\nraw=%s", uerr, rawSearchA)
	}
	idsA := make([]string, 0, len(parsedA.Hits))
	for _, h := range parsedA.Hits {
		idsA = append(idsA, h.Session.ID)
	}
	for _, want := range []string{"sess-dejavu-1", "sess-umbrella-1", "sess-beanp-deja"} {
		if !slices.Contains(idsA, want) {
			t.Errorf("CLI search Case A missing %q, got %v", want, idsA)
		}
	}
	if slices.Contains(idsA, "sess-other-1") || slices.Contains(idsA, "sess-beanp-other") {
		t.Errorf("CLI search Case A leaked non-topic hits: %v", idsA)
	}

	rawSearchB, err := captureRun(t, "search", "--json", "topic:deja")
	if err != nil {
		t.Fatalf("CLI search Case B (bare topic): %v", err)
	}
	var parsedB searchOut
	if uerr := json.Unmarshal([]byte(rawSearchB), &parsedB); uerr != nil {
		t.Fatalf("unmarshal CLI search Case B: %v\nraw=%s", uerr, rawSearchB)
	}
	idsB := make([]string, 0, len(parsedB.Hits))
	for _, h := range parsedB.Hits {
		idsB = append(idsB, h.Session.ID)
	}
	for _, want := range []string{"sess-dejavu-1", "sess-umbrella-1", "sess-beanp-deja"} {
		if !slices.Contains(idsB, want) {
			t.Errorf("CLI search Case B missing %q, got %v", want, idsB)
		}
	}
	if slices.Contains(idsB, "sess-other-1") || slices.Contains(idsB, "sess-beanp-other") {
		t.Errorf("CLI search Case B leaked non-topic hits: %v", idsB)
	}
}

func TestTopicScopeEnforcesClientPolicyGates(t *testing.T) {
	dir, dejaRepo, _ := seedTopicCrossRepoFixture(t)
	t.Chdir(dejaRepo)

	metas, err := index.AllMetaShared(dir)
	if err != nil {
		t.Fatal(err)
	}
	beanpProj := ""
	for _, m := range metas {
		if m.ID == "sess-beanp-deja" {
			beanpProj = m.Project
			break
		}
	}
	if beanpProj == "" {
		t.Fatal("could not find indexed project for sess-beanp-deja")
	}

	polPath := policy.Path()
	if mkErr := os.MkdirAll(filepath.Dir(polPath), 0o755); mkErr != nil {
		t.Fatal(mkErr)
	}
	polBytes, err := json.Marshal(policy.Policy{
		Clients: map[string]policy.ClientRule{
			"restricted": {
				Projects: []string{beanpProj},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if wErr := os.WriteFile(polPath, polBytes, 0o600); wErr != nil {
		t.Fatal(wErr)
	}

	// Cross-repo widening from topic:deja must NOT bypass client project allowlist on MCP.
	if _, mcpErr := callMCPRecallFor(dir, json.RawMessage(`{"query":"topic:deja strongLexical"}`), nil, "restricted", ""); mcpErr == nil || !strings.Contains(mcpErr.Error(), "project outside client scope") {
		t.Fatalf("expected restricted client MCP recall(topic:deja strongLexical) policy denial, got err=%v", mcpErr)
	}
	if _, mcpErr := callMCPRecallFor(dir, json.RawMessage(`{"query":"topic:deja"}`), nil, "restricted", ""); mcpErr == nil || !strings.Contains(mcpErr.Error(), "project outside client scope") {
		t.Fatalf("expected restricted client MCP bare recall(topic:deja) policy denial, got err=%v", mcpErr)
	}

	// Explicit proj:<allowed> stays within the restricted client's allowlist and never leaks other repos.
	allowedReq, err := json.Marshal(map[string]string{"query": "topic:deja proj:" + beanpProj})
	if err != nil {
		t.Fatal(err)
	}
	out, err := callMCPRecallFor(dir, allowedReq, nil, "restricted", "")
	if err != nil {
		t.Fatalf("restricted client topic:deja proj:%s failed: %v", beanpProj, err)
	}
	if !strings.Contains(out, "sess-beanp-deja") {
		t.Errorf("restricted client expected sess-beanp-deja:\n%s", out)
	}
	for _, leaked := range []string{"sess-dejavu-1", "sess-umbrella-1", "sess-other-1", "sess-beanp-other"} {
		if strings.Contains(out, leaked) {
			t.Errorf("restricted client leaked %q:\n%s", leaked, out)
		}
	}

	// CLI recall and CLI search also enforce the same client project allowlist.
	t.Setenv("DEJA_CLIENT", "restricted")
	if cliErr := runRecallIO(dir, dejaRepo, []string{"topic:deja"}, &bytes.Buffer{}, &bytes.Buffer{}); cliErr == nil || !strings.Contains(cliErr.Error(), "project outside client scope") {
		t.Fatalf("expected restricted client CLI recall(topic:deja) policy denial, got err=%v", cliErr)
	}
	if _, searchErr := captureRun(t, "search", "--json", "topic:deja"); searchErr == nil || !strings.Contains(searchErr.Error(), "project outside client scope") {
		t.Fatalf("expected restricted client CLI search(topic:deja) policy denial, got err=%v", searchErr)
	}
}
