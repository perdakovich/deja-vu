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
)

func seedQueryOpsParityStore(t *testing.T) string {
	t.Helper()
	hermeticEnv(t)
	t.Setenv("DEJA_NOW", "2026-10-15T12:00:00Z")
	t.Setenv("DEJA_INDEX_COMMANDS", "1")

	claudeAlpha := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	claudeBeta := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-beta")
	for _, d := range []string{claudeAlpha, claudeBeta} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Session 1: claude in /work/alpha, recent (1d ago), ran a command with unique token.
	writeClaudeFixture(t, filepath.Join(claudeAlpha, "sess-cmd-1.jsonl"), "sess-cmd-1", []string{
		`{"type":"user","sessionId":"sess-cmd-1","cwd":"/work/alpha","timestamp":"2026-10-14T10:00:00Z","message":{"role":"user","content":"run the zilchbuild verify script"}}`,
		`{"type":"assistant","sessionId":"sess-cmd-1","cwd":"/work/alpha","timestamp":"2026-10-14T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test -tags=strictmode42 ./cmd/api"}}]}}`,
		`{"type":"user","sessionId":"sess-cmd-1","cwd":"/work/alpha","timestamp":"2026-10-14T10:01:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"PASS strictmode42"}]}}`,
	})
	// Session 2: claude in /work/beta, old (40d ago), user speech only.
	writeClaudeFixture(t, filepath.Join(claudeBeta, "sess-old-2.jsonl"), "sess-old-2", []string{
		`{"type":"user","sessionId":"sess-old-2","cwd":"/work/beta","timestamp":"2026-09-01T10:00:00Z","message":{"role":"user","content":"old beta discussion about zilchbuild migration"}}`,
		`{"type":"assistant","sessionId":"sess-old-2","cwd":"/work/beta","timestamp":"2026-09-01T10:01:00Z","message":{"role":"assistant","content":"zilchbuild in beta uses legacy flags ERR_9912"}}`,
	})
	// Session 3: codex in /work/beta, recent (1d ago), user speech with regex token.
	writeCodexRolloutIn(t, os.Getenv("DEJA_CODEX_ROOT"), "codex-beta-3", "/work/beta",
		time.Date(2026, 10, 14, 11, 0, 0, 0, time.UTC),
		"investigating zilchbuild error code ERR_7741 in beta",
		"ERR_7741 came from stale cache",
	)

	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestInlineQueryOpsParityAcrossMCPAndCLI(t *testing.T) {
	dir := seedQueryOpsParityStore(t)

	cases := []struct {
		name      string
		q         string
		wantIn    []string
		wantNotIn []string
	}{
		{
			name:      "role_command",
			q:         "role:command strictmode42",
			wantIn:    []string{"sess-cmd-1"},
			wantNotIn: []string{"sess-old-2", "codex-beta-3"},
		},
		{
			name:      "since_7d_excludes_old_session",
			q:         "since:7d proj:* zilchbuild",
			wantIn:    []string{"sess-cmd-1", "codex-beta-3"},
			wantNotIn: []string{"sess-old-2"},
		},
		{
			name:      "regex_inline",
			q:         `proj:* re:ERR_77[0-9]{2}`,
			wantIn:    []string{"codex-beta-3"},
			wantNotIn: []string{"sess-old-2", "sess-cmd-1"},
		},
		{
			name:      "harness_and_project",
			q:         "harness:codex proj:beta zilchbuild",
			wantIn:    []string{"codex-beta-3"},
			wantNotIn: []string{"sess-cmd-1", "sess-old-2"},
		},
		{
			name:      "session_prefix_only",
			q:         "session:sess-old-2",
			wantIn:    []string{"ERR_9912"},
			wantNotIn: []string{"ERR_7741"},
		},
	}

	stripReuse := func(s string) string {
		// Consecutive calls on the same store increment the live " · reused N×" counter.
		var lines []string
		for line := range strings.SplitSeq(strings.TrimRight(s, "\n"), "\n") {
			if idx := strings.Index(line, " · reused "); idx >= 0 {
				line = line[:idx]
			}
			lines = append(lines, line)
		}
		return strings.Join(lines, "\n")
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"mode": "recall", "q": tc.q})
			if err != nil {
				t.Fatal(err)
			}
			mcpOut, err := callMCPTool(dir, "deja", raw)
			if err != nil {
				t.Fatalf("MCP recall(%q) failed: %v", tc.q, err)
			}
			var cliOut bytes.Buffer
			if err := runRecall(dir, []string{tc.q}, &cliOut); err != nil {
				t.Fatalf("CLI recall(%q) failed: %v", tc.q, err)
			}
			for _, want := range tc.wantIn {
				if !strings.Contains(mcpOut, want) {
					t.Errorf("MCP recall(%q) missing %q:\n%s", tc.q, want, mcpOut)
				}
				if !strings.Contains(cliOut.String(), want) {
					t.Errorf("CLI recall(%q) missing %q:\n%s", tc.q, want, cliOut.String())
				}
			}
			for _, bad := range tc.wantNotIn {
				if strings.Contains(mcpOut, bad) {
					t.Errorf("MCP recall(%q) leaked %q:\n%s", tc.q, bad, mcpOut)
				}
				if strings.Contains(cliOut.String(), bad) {
					t.Errorf("CLI recall(%q) leaked %q:\n%s", tc.q, bad, cliOut.String())
				}
			}
			if !strings.HasPrefix(stripReuse(mcpOut), stripReuse(cliOut.String())) {
				t.Errorf("MCP vs CLI recall mismatch for %q.\nCLI:\n%s\nMCP:\n%s", tc.q, cliOut.String(), mcpOut)
			}
		})
	}

	// CLI `deja search` honors identical inline operators.
	searchOut, err := captureRun(t, "search", "--json", "role:command strictmode42")
	if err != nil {
		t.Fatalf("CLI search inline role:command failed: %v", err)
	}
	if !strings.Contains(searchOut, "sess-cmd-1") || strings.Contains(searchOut, "sess-old-2") {
		t.Errorf("CLI search inline role:command unexpected output:\n%s", searchOut)
	}

	// MCP context and CLI ctx honor inline operators identically.
	ctxMCP, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"context","q":"harness:codex re:ERR_77[0-9]{2}"}`))
	if err != nil {
		t.Fatalf("MCP context inline ops failed: %v", err)
	}
	ctxCLI, err := captureRun(t, "ctx", "harness:codex re:ERR_77[0-9]{2}")
	if err != nil {
		t.Fatalf("CLI ctx inline ops failed: %v", err)
	}
	for name, out := range map[string]string{"mcp": ctxMCP, "cli": ctxCLI} {
		if !strings.Contains(out, "codex-beta-3") || !strings.Contains(out, "ERR_7741") {
			t.Errorf("%s context inline ops missed target:\n%s", name, out)
		}
	}
}

func TestInlineProjectOperatorEnforcesClientPolicy6071(t *testing.T) {
	dir := seedQueryOpsParityStore(t)
	polPath := filepath.Join(t.TempDir(), "policy.json")
	polBody := `{"clients":{"scoped-agent":{"read":true,"projects":["work/alpha"]}}}`
	if err := os.WriteFile(polPath, []byte(polBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polPath)
	t.Setenv("DEJA_CLIENT", "scoped-agent")

	// Inline proj:beta must be denied by #6071 client project policy.
	if _, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"recall","q":"proj:work/beta zilchbuild"}`)); err == nil || !strings.Contains(err.Error(), "outside client scope") {
		t.Errorf("inline proj:work/beta bypassed #6071 client policy: err=%v", err)
	}
	// Inline proj:* must also be denied for a project-restricted client.
	if _, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"recall","q":"proj:* zilchbuild"}`)); err == nil || !strings.Contains(err.Error(), "outside client scope") {
		t.Errorf("inline proj:* bypassed #6071 client policy: err=%v", err)
	}
	// Inline proj:work/beta on context must also be denied.
	if _, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"context","q":"proj:work/beta zilchbuild"}`)); err == nil || !strings.Contains(err.Error(), "outside client scope") {
		t.Errorf("context inline proj:work/beta bypassed #6071 client policy: err=%v", err)
	}
	// Allowed project work/alpha still succeeds on MCP.
	out, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"recall","q":"proj:work/alpha role:command strictmode42"}`))
	if err != nil || !strings.Contains(out, "sess-cmd-1") {
		t.Errorf("allowed inline proj:work/alpha failed: err=%v out=%s", err, out)
	}

	// #6071 MCP == CLI parity: CLI `recall` must deny unauthorized --project, --project "*",
	// inline proj:work/beta, and inline proj:*, while allowing work/alpha.
	for _, args := range [][]string{
		{"recall", "--project", "work/beta", "strictmode42"},
		{"recall", "--project", "*", "strictmode42"},
		{"recall", "proj:work/beta strictmode42"},
		{"recall", "proj:* strictmode42"},
	} {
		if _, err := captureRun(t, args...); err == nil || !strings.Contains(err.Error(), "outside client scope") {
			t.Errorf("CLI %v bypassed #6071 client policy: err=%v", args, err)
		}
	}
	if cliOK, err := captureRun(t, "recall", "proj:work/alpha role:command strictmode42"); err != nil || !strings.Contains(cliOK, "sess-cmd-1") {
		t.Errorf("CLI allowed recall proj:work/alpha failed: err=%v out=%s", err, cliOK)
	}

	// #6071 MCP == CLI parity: CLI `search` must deny unauthorized --project, --project "*",
	// inline proj:work/beta, and inline proj:*, while allowing work/alpha.
	for _, args := range [][]string{
		{"search", "--project", "work/beta", "strictmode42"},
		{"search", "--project", "*", "strictmode42"},
		{"search", "proj:work/beta strictmode42"},
		{"search", "proj:* strictmode42"},
	} {
		if _, err := captureRun(t, args...); err == nil || !strings.Contains(err.Error(), "outside client scope") {
			t.Errorf("CLI %v bypassed #6071 client policy: err=%v", args, err)
		}
	}
	if cliSearchOK, err := captureRun(t, "search", "proj:work/alpha role:command strictmode42"); err != nil || !strings.Contains(cliSearchOK, "sess-cmd-1") {
		t.Errorf("CLI allowed search proj:work/alpha failed: err=%v out=%s", err, cliSearchOK)
	}
}
