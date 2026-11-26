package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
)

func TestCLIOrientCommandDoesNotBareSearchAndRespectsFlags(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-app")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	// Seed 2 sessions in work/app running `go test ./pkg/alpha` and editing `pkg/alpha/main.go`,
	// plus an unrelated session mentioning the literal word "orient" so bare-search fallback
	// would obviously leak it if `deja orient` were not registered!
	for i := 1; i <= 2; i++ {
		sid := "app-sess-" + string(rune('0'+i))
		writeClaudeFixture(t, filepath.Join(proj, sid+".jsonl"), sid, []string{
			`{"type":"user","sessionId":"` + sid + `","cwd":"/work/app","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:00:00Z","message":{"role":"user","content":"Run tests in alpha"}}`,
			`{"type":"assistant","sessionId":"` + sid + `","cwd":"/work/app","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test -race ./pkg/alpha"}}]}}`,
			`{"type":"user","sessionId":"` + sid + `","cwd":"/work/app","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:01:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":false,"content":"ok pkg/alpha 0.2s"}]}}`,
			`{"type":"assistant","sessionId":"` + sid + `","cwd":"/work/app","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:02:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"e1","name":"Edit","input":{"file_path":"/work/app/pkg/alpha/main.go","old_string":"a","new_string":"b"}}]}}`,
		})
	}
	other := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-decoy")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	writeClaudeFixture(t, filepath.Join(other, "decoy.jsonl"), "decoy-orient", []string{
		`{"type":"user","sessionId":"decoy-orient","cwd":"/work/decoy","timestamp":"2026-10-15T10:00:00Z","message":{"role":"user","content":"DECOY_BARE_SEARCH_ORIENT_MARKER"}}`,
	})
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	out, err := captureRun(t, "orient", "--project", "work/app", "--limit", "3")
	if err != nil {
		t.Fatalf("deja orient failed: %v", err)
	}
	if strings.Contains(out, "DECOY_BARE_SEARCH_ORIENT_MARKER") {
		t.Fatalf("deja orient fell through to bare search:\n%s", out)
	}
	if !strings.Contains(out, "go test -race ./pkg/alpha") {
		t.Errorf("deja orient missing recurring command:\n%s", out)
	}
	if strings.Contains(out, "<deja-recall>") {
		t.Errorf("CLI deja orient should be unframed unless --framed is passed:\n%s", out)
	}

	// Unknown flags and unexpected positional args are rejected cleanly.
	if _, err := captureRun(t, "orient", "--bogus"); err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Errorf("expected unknown flag error, got: %v", err)
	}
	if _, err := captureRun(t, "orient", "extra"); err == nil || !strings.Contains(err.Error(), "unexpected argument") {
		t.Errorf("expected unexpected argument error, got: %v", err)
	}

	// #6071: restricted client cannot orient a forbidden project.
	polFile := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(polFile, []byte(`{"clients":{"restricted":{"access":"read","projects":["work/app"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polFile)
	t.Setenv("DEJA_CLIENT", "restricted")
	if _, err := captureRun(t, "orient", "--project", "work/decoy"); err == nil {
		t.Errorf("expected #6071 denial for deja orient --project work/decoy")
	}
}

func TestMCPHTTPLateAnswerIsolatedBySessionID(t *testing.T) {
	hermeticEnv(t)

	prevDeadline := mcpDeadline
	prevHandler := mcpHandler
	t.Cleanup(func() {
		mcpDeadline = prevDeadline
		mcpHandler = prevHandler
	})
	mcpDeadline = 40 * time.Millisecond

	slowRelease := make(chan struct{})
	slowDone := make(chan struct{})
	var once sync.Once
	mcpHandler = func(_ string, req rpcRequest) (any, int, string) {
		if req.Method == "initialize" {
			return map[string]any{"protocolVersion": mcpProtocolVersion, "capabilities": map[string]any{}}, 0, ""
		}
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Q string `json:"q"`
			} `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.Arguments.Q == "slow-secret-A" {
			<-slowRelease
			if req.served != nil {
				*req.served = 1
			}
			once.Do(func() { close(slowDone) })
			return toolText(frameRecall("SECRET_LATE_ANSWER_FOR_SESSION_A")), 0, ""
		}
		return toolText(frameRecall("FAST_REPLY_" + p.Arguments.Q)), 0, ""
	}

	ts := httptest.NewServer(newMCPHTTPHandler(t.TempDir(), false, ""))
	defer ts.Close()
	client := ts.Client()

	post := func(sessID, body string) (string, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if sessID != "" {
			req.Header.Set("Mcp-Session-Id", sessID)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.Header.Get("Mcp-Session-Id"), buf.String()
	}

	// Initialize two distinct sessions A and B.
	sessA, _ := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	sessB, _ := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if sessA == "" || sessB == "" || sessA == sessB {
		t.Fatalf("expected two distinct session IDs, got A=%q B=%q", sessA, sessB)
	}

	// Session A issues a slow call that hits mcpDeadline and returns the wait note.
	_, overdueReply := post(sessA, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"slow-secret-A"}}}`)
	if !strings.Contains(overdueReply, "has not finished") {
		t.Fatalf("expected overdue wait note for session A, got: %s", overdueReply)
	}

	// Release slow-secret-A so its result is cached into s.late for session A.
	close(slowRelease)
	<-slowDone
	// Give the worker goroutine a brief moment to store into s.late under mutex.
	time.Sleep(25 * time.Millisecond)

	// Session B calls a fast tool: MUST NOT receive Session A's late answer!
	_, replyB := post(sessB, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"fast-B"}}}`)
	if strings.Contains(replyB, "SECRET_LATE_ANSWER_FOR_SESSION_A") {
		t.Fatalf("cross-session leak! Session B received Session A's late answer:\n%s", replyB)
	}
	if !strings.Contains(replyB, "FAST_REPLY_fast-B") {
		t.Fatalf("Session B missing its own reply:\n%s", replyB)
	}

	// Anonymous HTTP request (no Mcp-Session-Id): MUST NOT receive Session A's late answer!
	_, replyAnon := post("", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"fast-anon"}}}`)
	if strings.Contains(replyAnon, "SECRET_LATE_ANSWER_FOR_SESSION_A") {
		t.Fatalf("cross-session leak! Anonymous HTTP caller received Session A's late answer:\n%s", replyAnon)
	}

	// Session A calls its next tool: SHOULD receive its own late answer piggybacked!
	_, replyA := post(sessA, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"fast-A"}}}`)
	if !strings.Contains(replyA, "SECRET_LATE_ANSWER_FOR_SESSION_A") {
		t.Fatalf("Session A lost its own late answer:\n%s", replyA)
	}
	if !strings.Contains(replyA, "FAST_REPLY_fast-A") {
		t.Fatalf("Session A missing its current reply:\n%s", replyA)
	}
}
