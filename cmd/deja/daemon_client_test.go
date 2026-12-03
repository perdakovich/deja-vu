package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
)

func seedDaemonFixture(t *testing.T) (dir string, repoDir string) {
	t.Helper()
	hermeticEnv(t)
	repoDir = filepath.Join(t.TempDir(), "work", "app")
	filePath := filepath.Join(repoDir, "pkg", "net", "dialer.go")
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte("package net\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-app")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		sid := "daemon-sess-" + string(rune('0'+i))
		lines := []string{
			`{"type":"user","sessionId":"` + sid + `","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:00:00Z","message":{"role":"user","content":"Investigate veloxdialer timeout in ` + filepath.ToSlash(filePath) + `"}}`,
			`{"type":"assistant","sessionId":"` + sid + `","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test -tags=netfast ./pkg/net"}}]}}`,
			`{"type":"user","sessionId":"` + sid + `","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:01:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"dial tcp 127.0.0.1:5432: connect: connection refused"}]}}`,
			`{"type":"assistant","sessionId":"` + sid + `","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:02:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"e1","name":"Edit","input":{"file_path":"` + filepath.ToSlash(filePath) + `","old_string":"timeout := 10","new_string":"timeout := 120"}}]}}`,
			`{"type":"assistant","sessionId":"` + sid + `","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:03:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c2","name":"Bash","input":{"command":"go test -tags=netfast -timeout=30s ./pkg/net"}}]}}`,
			`{"type":"user","sessionId":"` + sid + `","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:03:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c2","is_error":false,"content":"ok pkg/net 0.1s"}]}}`,
			`{"type":"assistant","sessionId":"` + sid + `","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-1` + string(rune('0'+i)) + `T10:04:00Z","message":{"role":"assistant","content":"Fixed veloxdialer timeout by raising dialer timeout to 120ms."}}`,
		}
		writeClaudeFixture(t, filepath.Join(proj, sid+".jsonl"), sid, lines)
	}
	dir = index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	return dir, repoDir
}

func TestWarmDaemonCLIFastPathAllSixCommandsAndProxyImmunity(t *testing.T) {
	dir, repoDir := seedDaemonFixture(t)
	t.Chdir(repoDir)

	var cliHits atomic.Int32
	base := newMCPHTTPHandler(dir, false, "")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cli" {
			cliHits.Add(1)
		}
		base.ServeHTTP(w, r)
	}))
	defer ts.Close()

	// Point CLI at our ephemeral loopback daemon AND poison HTTP_PROXY to prove
	// http.Transport{Proxy: nil} ignores ambient proxy env vars.
	t.Setenv(envDejaNoDaemon, "")
	t.Setenv(envDejaDaemonAddr, strings.TrimPrefix(ts.URL, "http://"))
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")

	// 1. recall
	var out bytes.Buffer
	if err := runRecall(dir, []string{"veloxdialer"}, &out); err != nil {
		t.Fatalf("daemon recall: %v", err)
	}
	if !strings.Contains(out.String(), "daemon-sess-") {
		t.Errorf("daemon recall missing session:\n%s", out.String())
	}

	// 2. blame
	blameOut, err := captureRun(t, "blame", filepath.Join("pkg", "net", "dialer.go"))
	if err != nil {
		t.Fatalf("daemon blame: %v", err)
	}
	if !strings.Contains(blameOut, "daemon-sess-") {
		t.Errorf("daemon blame missing session:\n%s", blameOut)
	}

	// 3. fix
	out.Reset()
	if err := runFix(dir, []string{"dial tcp 127.0.0.1:5432: connect: connection refused"}, &out); err != nil {
		t.Fatalf("daemon fix: %v", err)
	}
	if !strings.Contains(out.String(), "go test -tags=netfast") && !strings.Contains(out.String(), "dialer.go") {
		t.Errorf("daemon fix missing remedy:\n%s", out.String())
	}

	// 4. how
	out.Reset()
	if err := runHow(dir, []string{"go test"}, &out); err != nil {
		t.Fatalf("daemon how: %v", err)
	}
	if !strings.Contains(out.String(), "go test -tags=netfast") {
		t.Errorf("daemon how missing command:\n%s", out.String())
	}

	// 5. orient
	out.Reset()
	if err := runOrient(dir, nil, &out); err != nil {
		t.Fatalf("daemon orient: %v", err)
	}
	if !strings.Contains(out.String(), "go test -tags=netfast") {
		t.Errorf("daemon orient missing command:\n%s", out.String())
	}

	// 6. ctx (both map and verbatim offset)
	ctxOut, err := captureRun(t, "ctx", "daemon-sess-1", "--offset", "0", "--limit", "3")
	if err != nil {
		t.Fatalf("daemon ctx: %v", err)
	}
	if !strings.Contains(ctxOut, "Investigate veloxdialer timeout") {
		t.Errorf("daemon ctx missing verbatim turn:\n%s", ctxOut)
	}

	// 7. inspect (warm daemon /cli fast-path)
	out.Reset()
	if err := runInspect(dir, []string{"daemon-sess-1", "--view", "state"}, &out); err != nil {
		t.Fatalf("daemon inspect: %v", err)
	}
	if !strings.Contains(out.String(), "daemon-sess-1") || !strings.Contains(out.String(), "Fixed veloxdialer timeout") {
		t.Errorf("daemon inspect missing state output:\n%s", out.String())
	}

	if got := cliHits.Load(); got != 7 {
		t.Errorf("expected all 7 CLI commands to hit warm daemon /cli, got %d hits", got)
	}
}

func TestDaemonClientSandboxIsolationAndBypass(t *testing.T) {
	daemonDir, _ := seedDaemonFixture(t)

	// Start daemon serving daemonDir.
	var sawConflict atomic.Int32
	base := newMCPHTTPHandler(daemonDir, false, "")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &statusCaptureWriter{ResponseWriter: w}
		base.ServeHTTP(rw, r)
		if rw.status == http.StatusConflict {
			sawConflict.Add(1)
		}
	}))
	defer ts.Close()

	// Create a SECOND completely isolated sandbox index with distinct content.
	sandboxDir := filepath.Join(t.TempDir(), "sandbox-index.db")
	sandboxClaude := filepath.Join(t.TempDir(), "sandbox-claude", "-work-sand")
	if err := os.MkdirAll(sandboxClaude, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_CLAUDE_ROOT", filepath.Dir(sandboxClaude))
	t.Setenv("DEJA_INDEX_DIR", sandboxDir)
	writeClaudeFixture(t, filepath.Join(sandboxClaude, "sand-only.jsonl"), "sand-only", []string{
		`{"type":"user","sessionId":"sand-only","cwd":"/work/sand","timestamp":"2026-10-20T10:00:00Z","message":{"role":"user","content":"veloxdialer SANDBOX_ISOLATED_TOKEN"}}`,
	})
	if err := index.Ensure(sandboxDir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	t.Setenv(envDejaNoDaemon, "")
	t.Setenv(envDejaDaemonAddr, strings.TrimPrefix(ts.URL, "http://"))

	// Recall on sandboxDir MUST get 409 from daemon and fall back cleanly to sandboxDir!
	var out bytes.Buffer
	if err := runRecall(sandboxDir, []string{"veloxdialer"}, &out); err != nil {
		t.Fatal(err)
	}
	if sawConflict.Load() == 0 {
		t.Fatalf("expected daemon to reject mismatched X-Deja-Index-Dir with 409 Conflict")
	}
	if !strings.Contains(out.String(), "SANDBOX_ISOLATED_TOKEN") {
		t.Errorf("fallback did not read local sandboxDir:\n%s", out.String())
	}
	if strings.Contains(out.String(), "daemon-sess-") {
		t.Fatalf("SANDBOX VIOLATION: CLI read sessions from mismatched daemon index:\n%s", out.String())
	}

	// DEJA_NO_DAEMON=1 must never dial the daemon at all.
	beforeConflicts := sawConflict.Load()
	t.Setenv(envDejaNoDaemon, "1")
	out.Reset()
	if err := runRecall(sandboxDir, []string{"veloxdialer"}, &out); err != nil {
		t.Fatal(err)
	}
	if sawConflict.Load() != beforeConflicts {
		t.Errorf("DEJA_NO_DAEMON=1 still contacted daemon")
	}
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func TestDaemonConcurrentCLIAndMCPUnderRace(t *testing.T) {
	dir, repoDir := seedDaemonFixture(t)
	ts := httptest.NewServer(newMCPHTTPHandler(dir, false, ""))
	defer ts.Close()

	t.Setenv(envDejaNoDaemon, "")
	t.Setenv(envDejaDaemonAddr, strings.TrimPrefix(ts.URL, "http://"))

	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for i := range 6 {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			var out, errBuf bytes.Buffer
			cmds := [][]string{
				{"recall", "veloxdialer"},
				{"how", "go test"},
				{"orient"},
				{"ctx", "daemon-sess-1", "--offset", "0", "--limit", "2"},
				{"fix", "dial tcp 127.0.0.1:5432: connect: connection refused"},
				{"blame", filepath.Join("pkg", "net", "dialer.go")},
			}
			c := cmds[idx%len(cmds)]
			handled, err := tryDaemonCLI(dir, repoDir, c[0], c[1:], "", &out, &errBuf)
			if err != nil {
				errCh <- err
				return
			}
			if !handled || out.Len() == 0 {
				errCh <- os.ErrInvalid
			}
		}(i)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
			req.Header.Set("Content-Type", "application/json")
			resp, err := ts.Client().Do(req)
			if err != nil {
				errCh <- err
				return
			}
			defer resp.Body.Close()
			if canonicalIndexDir(resp.Header.Get(headerDejaIndexDir)) != canonicalIndexDir(dir) {
				errCh <- os.ErrPermission
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent /cli + /mcp error: %v", err)
	}
}

func TestCLIFallbackNonBlockingStaleAndBlockingFirstBuild(t *testing.T) {
	hermeticEnv(t)
	repoDir := filepath.Join(t.TempDir(), "work", "app")
	filePath := filepath.Join(repoDir, "pkg", "fast.go")
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repoDir)

	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-app")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	writeClaudeFixture(t, filepath.Join(proj, "first-build.jsonl"), "first-build", []string{
		`{"type":"user","sessionId":"first-build","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-12T10:00:00Z","message":{"role":"user","content":"Check fast.go"}}`,
		`{"type":"assistant","sessionId":"first-build","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-12T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test -tags=firstbuild ./pkg"}}]}}`,
		`{"type":"user","sessionId":"first-build","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-12T10:01:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"dial tcp 127.0.0.1:5433: connect: connection refused"}]}}`,
		`{"type":"assistant","sessionId":"first-build","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-12T10:02:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"e1","name":"Edit","input":{"file_path":"` + filepath.ToSlash(filePath) + `","old_string":"a","new_string":"b"}}]}}`,
		`{"type":"assistant","sessionId":"first-build","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-12T10:03:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c2","name":"Bash","input":{"command":"go test -tags=firstbuild -race ./pkg"}}]}}`,
		`{"type":"user","sessionId":"first-build","cwd":"` + filepath.ToSlash(repoDir) + `","timestamp":"2026-10-12T10:03:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c2","is_error":false,"content":"ok pkg"}]}}`,
	})
	dir := index.DefaultDir()

	// 1. First build (no index on disk yet): `how` MUST block and build the index so it answers immediately!
	var out, errBuf bytes.Buffer
	if err := runHowIO(dir, repoDir, []string{"go test"}, &out, &errBuf); err != nil {
		t.Fatalf("first-build how failed: %v", err)
	}
	if !strings.Contains(out.String(), "go test -tags=firstbuild") {
		t.Fatalf("first-build how did not build index synchronously:\n%s", out.String())
	}

	// 2. Existing index on disk: `blame`, `fix`, `how` all answer non-blockingly via EnsureForSearchStale.
	out.Reset()
	errBuf.Reset()
	if err := runBlameIO(dir, repoDir, []string{filepath.Join("pkg", "fast.go")}, &out, &errBuf); err != nil {
		t.Fatalf("stale blame failed: %v", err)
	}
	if !strings.Contains(out.String(), "first-build") {
		t.Errorf("stale blame missing session:\n%s", out.String())
	}
	out.Reset()
	errBuf.Reset()
	if err := runFixIO(dir, repoDir, []string{"dial tcp 127.0.0.1:5433: connect: connection refused"}, nil, &out, &errBuf); err != nil {
		t.Fatalf("stale fix failed: %v", err)
	}
	if !strings.Contains(out.String(), "go test -tags=firstbuild") && !strings.Contains(out.String(), "fast.go") {
		t.Errorf("stale fix missing remedy:\n%s", out.String())
	}
}

func TestDaemonHTTPDoesNotBleedMCPClientIdentityIntoCLIAndCapturesCtxStderr(t *testing.T) {
	hermeticEnv(t)
	alpha := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	beta := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-beta")
	if err := os.MkdirAll(alpha, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(beta, 0o755); err != nil {
		t.Fatal(err)
	}
	// Two sessions sharing a 6-char prefix ("ambig0") so ctx triggers an ambiguous-prefix warning,
	// plus a work/beta session that a restricted MCP client must NOT bleed onto CLI.
	writeClaudeFixture(t, filepath.Join(alpha, "ambig001.jsonl"), "ambig001", []string{
		`{"type":"user","sessionId":"ambig001","cwd":"/work/alpha","timestamp":"2026-10-10T10:00:00Z","message":{"role":"user","content":"alpha ambig session one"}}`,
	})
	writeClaudeFixture(t, filepath.Join(alpha, "ambig002.jsonl"), "ambig002", []string{
		`{"type":"user","sessionId":"ambig002","cwd":"/work/alpha","timestamp":"2026-10-11T10:00:00Z","message":{"role":"user","content":"alpha ambig session two"}}`,
	})
	writeClaudeFixture(t, filepath.Join(beta, "beta-only-99.jsonl"), "beta-only-99", []string{
		`{"type":"user","sessionId":"beta-only-99","cwd":"/work/beta","timestamp":"2026-10-12T10:00:00Z","message":{"role":"user","content":"betaonlymarker visible to cli"}}`,
	})
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// Policy restricts MCP client "restricted-mcp" to work/alpha ONLY, while "cli" can read all projects.
	polFile := filepath.Join(t.TempDir(), "policy.json")
	polJSON := `{"clients":{"restricted-mcp":{"read":true,"projects":["work/alpha"]},"cli":{"read":true,"projects":["*"]}}}`
	if err := os.WriteFile(polFile, []byte(polJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	// Start the shared HTTP daemon handler under this policy.
	t.Setenv("DEJA_POLICY_FILE", polFile)
	setMCPClient("")
	t.Cleanup(func() { setMCPClient("") })

	ts := httptest.NewServer(newMCPHTTPHandler(dir, false, ""))
	defer ts.Close()

	// 1. An MCP client initializes over HTTP as "restricted-mcp".
	initReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"restricted-mcp"}}}`))
	initReq.Header.Set("Content-Type", "application/json")
	initResp, err := ts.Client().Do(initReq)
	if err != nil {
		t.Fatal(err)
	}
	sessID := initResp.Header.Get("Mcp-Session-Id")
	_ = initResp.Body.Close()
	if sessID == "" {
		t.Fatal("HTTP initialize did not return Mcp-Session-Id")
	}
	// Process-global mcpClient MUST remain empty so POST /cli never inherits "restricted-mcp"!
	if got := mcpClientName(); got != "" {
		t.Fatalf("HTTP initialize polluted global mcpClient = %q, want empty", got)
	}

	// 2. The restricted MCP HTTP session MUST be denied work/beta under its per-session identity.
	mcpReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"proj:work/beta betaonlymarker"}}}`))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Mcp-Session-Id", sessID)
	mcpResp, err := ts.Client().Do(mcpReq)
	if err != nil {
		t.Fatal(err)
	}
	var mcpBody bytes.Buffer
	_, _ = mcpBody.ReadFrom(mcpResp.Body)
	_ = mcpResp.Body.Close()
	if !strings.Contains(mcpBody.String(), "outside client scope") {
		t.Fatalf("restricted HTTP MCP session should be denied work/beta, got:\n%s", mcpBody.String())
	}

	// 2b. Even WITHOUT explicit proj:, the restricted HTTP MCP session MUST NOT see work/beta!
	mcpUnscopedReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"betaonlymarker"}}}`))
	mcpUnscopedReq.Header.Set("Content-Type", "application/json")
	mcpUnscopedReq.Header.Set("Mcp-Session-Id", sessID)
	mcpUnscopedResp, err := ts.Client().Do(mcpUnscopedReq)
	if err != nil {
		t.Fatal(err)
	}
	var mcpUnscopedBody bytes.Buffer
	_, _ = mcpUnscopedBody.ReadFrom(mcpUnscopedResp.Body)
	_ = mcpUnscopedResp.Body.Close()
	if strings.Contains(mcpUnscopedBody.String(), "beta-only-99") {
		t.Fatalf("restricted HTTP MCP session leaked work/beta on unscoped recall:\n%s", mcpUnscopedBody.String())
	}

	// 3. Direct POST /cli on the SAME daemon MUST evaluate as "cli" (NOT "restricted-mcp")
	// and read work/beta cleanly!
	cliBody := `{"command":"recall","args":["--project","work/beta","betaonlymarker"],"cwd":"/work/beta","index_dir":` + quoteJSON(canonicalIndexDir(dir)) + `}`
	cliReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/cli", strings.NewReader(cliBody))
	cliReq.Header.Set("Content-Type", "application/json")
	cliReq.Header.Set(headerDejaIndexDir, canonicalIndexDir(dir))
	cliResp, err := ts.Client().Do(cliReq)
	if err != nil {
		t.Fatal(err)
	}
	var cliRaw bytes.Buffer
	_, _ = cliRaw.ReadFrom(cliResp.Body)
	_ = cliResp.Body.Close()
	if cliResp.StatusCode != http.StatusOK || !strings.Contains(cliRaw.String(), "beta-only-99") {
		t.Fatalf("POST /cli inherited restricted MCP client or failed: status=%d body=%s", cliResp.StatusCode, cliRaw.String())
	}

	// 4. POST /cli `ctx` on ambiguous prefix "ambig0" MUST return the warning in response stderr!
	ctxBody := `{"command":"ctx","args":["ambig0"],"cwd":"/work/alpha","index_dir":` + quoteJSON(canonicalIndexDir(dir)) + `}`
	ctxReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/cli", strings.NewReader(ctxBody))
	ctxReq.Header.Set("Content-Type", "application/json")
	ctxReq.Header.Set(headerDejaIndexDir, canonicalIndexDir(dir))
	ctxResp, err := ts.Client().Do(ctxReq)
	if err != nil {
		t.Fatal(err)
	}
	var ctxRaw bytes.Buffer
	_, _ = ctxRaw.ReadFrom(ctxResp.Body)
	_ = ctxResp.Body.Close()
	if ctxResp.StatusCode != http.StatusOK || !strings.Contains(ctxRaw.String(), "sessions match") {
		t.Fatalf("POST /cli ctx did not capture ambiguous-prefix warning in response stderr: status=%d body=%s", ctxResp.StatusCode, ctxRaw.String())
	}
}
