package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

func TestHookPromptSuppressesGenericEnglishPhrasesAndCrossProjectNoise(t *testing.T) {
	tmp := hermeticEnv(t)
	dejaRepo := filepath.Join(tmp, "github.com", "perdakovich", "deja-vu")
	beanpRepo := filepath.Join(tmp, "forge.example", "source", "beanp")
	for _, r := range []string{dejaRepo, beanpRepo} {
		if err := os.MkdirAll(filepath.Join(r, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ts := time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)
	claudeRoot := os.Getenv("DEJA_CLAUDE_ROOT")
	writeClaudeFixture(t, filepath.Join(claudeRoot, "-source-beanp", "beanp-1.jsonl"), "beanp-1", []string{
		`{"type":"user","sessionId":"beanp-1","cwd":` + mustJSONString(t, beanpRepo) + `,"timestamp":"` + ts + `","message":{"role":"user","content":"find any opportunities for low hanging fruit and real improvement with metrics percentages on st-flexipatch and aria2"}}`,
		`{"type":"assistant","sessionId":"beanp-1","cwd":` + mustJSONString(t, beanpRepo) + `,"timestamp":"` + ts + `","message":{"role":"assistant","content":"We concluded that st-flexipatch and aria2 low hanging fruit metrics percentages gave 34% improvement."}}`,
	})
	writeClaudeFixture(t, filepath.Join(claudeRoot, "-deja-vu", "deja-1.jsonl"), "deja-1", []string{
		`{"type":"user","sessionId":"deja-1","cwd":` + mustJSONString(t, dejaRepo) + `,"timestamp":"` + ts + `","message":{"role":"user","content":"find any opportunities for low hanging fruit and real improvement with metrics percentages"}}`,
		`{"type":"assistant","sessionId":"deja-1","cwd":` + mustJSONString(t, dejaRepo) + `,"timestamp":"` + ts + `","message":{"role":"assistant","content":"Measured opportunities and metrics percentages improvement across low hanging fruit."}}`,
	})

	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	payload, err := json.Marshal(map[string]any{
		"prompt":     "find any opportunities / first the most low hanging fruit and real improvement (show with metrics percentages)",
		"session_id": "live-deja-generic",
		"cwd":        dejaRepo,
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if runErr := runHookPromptMode(dir, bytes.NewReader(payload), &out, false); runErr != nil {
		t.Fatalf("runHookPromptMode: %v", runErr)
	}
	if strings.TrimSpace(out.String()) != "" {
		t.Fatalf("generic English prompt should stay silent, got:\n%s", out.String())
	}
}

func TestFilterCrossProjectPickedSessionsRequiresStrongAnchor(t *testing.T) {
	tmp := t.TempDir()
	dejaRepo := filepath.Join(tmp, "deja-vu")
	if err := os.MkdirAll(filepath.Join(dejaRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dejaRepo, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	beanpSess := model.Session{
		ID:      "beanp-cross-1",
		Harness: "claude",
		Project: "source/beanp",
		Messages: []model.Message{
			{Role: "user", Text: "check low hanging fruit metrics opportunities for st_flexipatch"},
			{Role: "assistant", Text: "Updated st_flexipatch build flags and aria2 wrapper."},
		},
	}
	dejaSess := model.Session{
		ID:      "deja-local-1",
		Harness: "claude",
		Project: "perdakovich/deja-vu",
		Messages: []model.Message{
			{Role: "user", Text: "check hook-prompt precision"},
		},
	}

	// Generic English terms must drop cross-project beanpSess while keeping local dejaSess.
	gotGeneric := filterCrossProjectPickedSessions(
		dejaRepo,
		"find any opportunities and metrics improvement",
		[]string{"perdakovich/deja-vu", "deja-vu"},
		[]string{"opportunities", "metrics", "improvement"},
		map[string]float64{"opportunities": 4.5, "metrics": 4.2, "improvement": 4.1},
		5.0,
		[]model.Session{beanpSess, dejaSess},
	)
	if len(gotGeneric) != 1 || gotGeneric[0].ID != "deja-local-1" {
		t.Fatalf("generic cross-project candidate leaked: got %+v", gotGeneric)
	}

	// Concrete code symbol spoken in beanpSess clears the cross-project bar.
	gotConcrete := filterCrossProjectPickedSessions(
		dejaRepo,
		"how did we configure `st_flexipatch` flags?",
		[]string{"perdakovich/deja-vu", "deja-vu"},
		[]string{"configure", "st_flexipatch", "flags"},
		map[string]float64{"configure": 1.2, "st_flexipatch": 4.8, "flags": 1.5},
		5.0,
		[]model.Session{beanpSess},
	)
	if len(gotConcrete) != 1 || gotConcrete[0].ID != "beanp-cross-1" {
		t.Fatalf("concrete symbol cross-project candidate should pass, got %+v", gotConcrete)
	}

	// Naming the other project explicitly clears the cross-project bar.
	gotNamed := filterCrossProjectPickedSessions(
		dejaRepo,
		"what did beanp change for aria2?",
		[]string{"perdakovich/deja-vu", "deja-vu"},
		[]string{"beanp", "change", "aria2"},
		map[string]float64{"beanp": 3.2, "change": 1.0, "aria2": 3.5},
		5.0,
		[]model.Session{beanpSess},
	)
	if len(gotNamed) != 1 || gotNamed[0].ID != "beanp-cross-1" {
		t.Fatalf("explicitly named cross-project candidate should pass, got %+v", gotNamed)
	}
}

func TestHookPromptSuppressesSubagentBurstDuplicatesWithinWindow(t *testing.T) {
	tmp := hermeticEnv(t)
	repo := filepath.Join(tmp, "work", "burstrepo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ts := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	claudeRoot := os.Getenv("DEJA_CLAUDE_ROOT")
	writeClaudeFixture(t, filepath.Join(claudeRoot, "-work-burstrepo", "hist-1.jsonl"), "hist-1", []string{
		`{"type":"user","sessionId":"hist-1","cwd":` + mustJSONString(t, repo) + `,"timestamp":"` + ts + `","message":{"role":"user","content":"why did pgbouncer_pooler fail with prepared statements?"}}`,
		`{"type":"assistant","sessionId":"hist-1","cwd":` + mustJSONString(t, repo) + `,"timestamp":"` + ts + `","message":{"role":"assistant","content":"We decided to disable prepared statements on pgbouncer_pooler in transaction mode by setting statement_cache_mode=describe."}}`,
	})
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	runSubagent := func(sid string) string {
		payload, err := json.Marshal(map[string]any{
			"prompt":            "check pgbouncer_pooler prepared statements config",
			"session_id":        sid,
			"parent_session_id": "parent-coord-1",
			"cwd":               repo,
		})
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if runErr := runHookPromptMode(dir, bytes.NewReader(payload), &out, false); runErr != nil {
			t.Fatalf("runHookPromptMode(%s): %v", sid, runErr)
		}
		return strings.TrimSpace(out.String())
	}

	first := runSubagent("subagent-a")
	second := runSubagent("subagent-b")
	if first == "" {
		t.Fatal("first subagent should receive recall block")
	}
	if second != "" {
		t.Fatalf("second subagent within burst window should be suppressed, got:\n%s", second)
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
