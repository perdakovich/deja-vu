package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/serve"
	"github.com/vshulcz/deja-vu/internal/vault"
)

func startTestUnifiedDaemon(t *testing.T, dir string, args []string) (daemonBoundAddrs, *bytes.Buffer, func()) {
	t.Helper()
	stopCh := make(chan struct{})
	doneCh := make(chan error, 1)
	readyCh := make(chan daemonBoundAddrs, 1)
	var out bytes.Buffer

	go func() {
		doneCh <- daemonUntil(dir, args, &out, stopCh, func(b daemonBoundAddrs) {
			readyCh <- b
		})
	}()

	var bound daemonBoundAddrs
	select {
	case bound = <-readyCh:
	case err := <-doneCh:
		t.Fatalf("daemonUntil exited before ready: %v", err)
	case <-time.After(10 * time.Second):
		close(stopCh)
		err := <-doneCh
		t.Fatalf("timed out waiting for daemonUntil ready (err=%v)", err)
	}

	var once sync.Once
	stopFn := func() {
		once.Do(func() {
			close(stopCh)
			if err := <-doneCh; err != nil {
				t.Errorf("daemonUntil exit error: %v", err)
			}
		})
	}
	t.Cleanup(stopFn)
	return bound, &out, stopFn
}

func TestDaemonParseFlagsAndBindValidation(t *testing.T) {
	hermeticEnv(t)
	if runtime.GOOS != "windows" {
		shortState := shortUnixSockPath(t, "state")
		t.Setenv("XDG_STATE_HOME", shortState)
	}

	opts, err := parseDaemonFlags(nil)
	if err != nil {
		t.Fatalf("parseDaemonFlags(nil): %v", err)
	}
	if opts.addr != defaultServeAddr || opts.httpAddr != defaultDaemonAddr {
		t.Fatalf("unexpected default TCP listeners: %+v", opts)
	}
	if runtime.GOOS != "windows" && opts.unixSocket == "" {
		t.Fatalf("expected default unixSocket on %s, got empty", runtime.GOOS)
	}

	opts, err = parseDaemonFlags([]string{
		"--addr=127.0.0.1:0",
		"--http", "off",
		"--unix-socket=none",
		"--read-only",
		"--no-open",
		"--context-search",
		"--topics-dir=/tmp/topics",
	})
	if err != nil {
		t.Fatalf("parseDaemonFlags custom: %v", err)
	}
	if opts.addr != "127.0.0.1:0" || opts.httpAddr != "" || opts.unixSocket != "" || !opts.readOnly || !opts.noOpen || !opts.contextOnly || opts.topicsDir != "/tmp/topics" {
		t.Fatalf("unexpected parsed opts: %+v", opts)
	}

	badCases := []struct {
		name string
		args []string
		want string
	}{
		{"all off", []string{"--addr", "off", "--http", "off", "--unix-socket", "off"}, "at least one listener"},
		{"missing addr", []string{"--addr"}, "--addr requires a listen address"},
		{"blank addr eq", []string{"--addr="}, "--addr requires a listen address"},
		{"missing http", []string{"--http"}, "--http requires a listen address"},
		{"blank http eq", []string{"--http="}, "--http requires a listen address"},
		{"missing unix", []string{"--unix-socket"}, "--unix-socket requires a socket path"},
		{"blank unix eq", []string{"--unix-socket="}, "--unix-socket requires a socket path"},
		{"missing topics", []string{"--topics-dir"}, "--topics-dir needs a path"},
		{"typo addr", []string{"--adr", "127.0.0.1:8071"}, "did you mean --addr?"},
		{"typo http", []string{"--htp", "127.0.0.1:8788"}, "did you mean --http?"},
		{"typo readonly", []string{"--readonly"}, "did you mean --read-only?"},
		{"unknown", []string{"--bogus"}, `daemon: unknown flag "--bogus"`},
		{"positional", []string{"extra"}, `daemon: unexpected argument "extra"`},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, perr := parseDaemonFlags(tc.args)
			if perr == nil || !strings.Contains(perr.Error(), tc.want) {
				t.Fatalf("parseDaemonFlags(%v) = %v, want %q", tc.args, perr, tc.want)
			}
		})
	}

	// Non-loopback bind guards without tokens must fail before opening listeners.
	stopCh := make(chan struct{})
	close(stopCh)
	if err := daemonUntil("", []string{"--addr", "0.0.0.0:8071", "--http", "off", "--unix-socket", "off", "--read-only"}, nil, stopCh, nil); err == nil || !strings.Contains(err.Error(), "DEJA_SERVE_TOKEN") {
		t.Fatalf("expected DEJA_SERVE_TOKEN guard on 0.0.0.0:8071, got %v", err)
	}
	if err := daemonUntil("", []string{"--addr", "off", "--http", "0.0.0.0:8788", "--unix-socket", "off", "--read-only"}, nil, stopCh, nil); err == nil || !strings.Contains(err.Error(), "DEJA_MCP_TOKEN") {
		t.Fatalf("expected DEJA_MCP_TOKEN guard on 0.0.0.0:8788, got %v", err)
	}
}

func TestDaemonUnifiedServeMCPAndUnixSocketWithLiveReload(t *testing.T) {
	dir, repoDir := seedDaemonFixture(t)
	t.Chdir(repoDir)

	daemonArgs := []string{"--addr", "127.0.0.1:0", "--http", "127.0.0.1:0", "--no-open"}
	if runtime.GOOS == "windows" {
		daemonArgs = append(daemonArgs, "--unix-socket", "off")
	} else {
		shortState := shortUnixSockPath(t, "state")
		t.Setenv("XDG_STATE_HOME", shortState)
	}

	bound, bannerBuf, stopDaemon := startTestUnifiedDaemon(t, dir, daemonArgs)
	defer stopDaemon()

	if bound.ServeURL == "" || bound.MCPHTTPAddr == "" {
		t.Fatalf("expected bound ServeURL and MCPHTTPAddr, got %+v", bound)
	}
	if !strings.Contains(bannerBuf.String(), "daemon serving 2 sessions") {
		t.Errorf("unexpected daemon banner: %q", bannerBuf.String())
	}

	httpClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}

	// 1. Verify :8071 Web UI API endpoints (/api/meta, /api/search, /api/graph?zoom=l0).
	code, hdr, body := doServeTestReq(t, httpClient, http.MethodGet, bound.ServeURL+"/api/meta", nil, "")
	if code != http.StatusOK || hdr.Get("X-Deja-Serve") != "1" {
		t.Fatalf("GET /api/meta code=%d hdr=%v body=%s", code, hdr, string(body))
	}
	var meta serve.MetaResponse
	if err := json.Unmarshal(body, &meta); err != nil {
		t.Fatalf("decode /api/meta: %v", err)
	}
	if meta.TotalSessions != 2 {
		t.Fatalf("TotalSessions = %d, want 2", meta.TotalSessions)
	}

	code, _, body = doServeTestReq(t, httpClient, http.MethodGet, bound.ServeURL+"/api/search?q=veloxdialer", nil, "")
	if code != http.StatusOK || !strings.Contains(string(body), "daemon-sess-") {
		t.Fatalf("GET /api/search code=%d body=%s", code, string(body))
	}

	code, _, body = doServeTestReq(t, httpClient, http.MethodGet, bound.ServeURL+"/api/graph?zoom=l0", nil, "")
	if code != http.StatusOK || !strings.Contains(string(body), `"zoom"`) {
		t.Fatalf("GET /api/graph?zoom=l0 code=%d body=%s", code, string(body))
	}

	// 2. Verify :8788 Streamable HTTP MCP (initialize + recall + remember) and live RCU visibility on :8071.
	mcpURL := "http://" + bound.MCPHTTPAddr + "/mcp"
	initReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, mcpURL,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"daemon-test"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	initReq.Header.Set("Content-Type", "application/json")
	initResp, err := httpClient.Do(initReq)
	if err != nil {
		t.Fatalf("MCP initialize: %v", err)
	}
	_ = initResp.Body.Close()
	sessID := strings.TrimSpace(initResp.Header.Get("Mcp-Session-Id"))
	if initResp.StatusCode != http.StatusOK || sessID == "" {
		t.Fatalf("MCP initialize status=%d sessID=%q", initResp.StatusCode, sessID)
	}

	recallReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, mcpURL,
		strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"veloxdialer"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	recallReq.Header.Set("Content-Type", "application/json")
	recallReq.Header.Set("Mcp-Session-Id", sessID)
	recallResp, err := httpClient.Do(recallReq)
	if err != nil {
		t.Fatalf("MCP recall: %v", err)
	}
	var recallBuf bytes.Buffer
	_, _ = recallBuf.ReadFrom(recallResp.Body)
	_ = recallResp.Body.Close()
	if recallResp.StatusCode != http.StatusOK || !strings.Contains(recallBuf.String(), "daemon-sess-") {
		t.Fatalf("MCP recall status=%d body=%s", recallResp.StatusCode, recallBuf.String())
	}

	// Store a new durable note via MCP and verify :8071 /api/notes sees it cleanly.
	remReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, mcpURL,
		strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"remember","q":"UNIFIED_DAEMON_NOTE_T25","project":"app"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	remReq.Header.Set("Content-Type", "application/json")
	remReq.Header.Set("Mcp-Session-Id", sessID)
	remResp, err := httpClient.Do(remReq)
	if err != nil {
		t.Fatalf("MCP remember: %v", err)
	}
	_ = remResp.Body.Close()
	if remResp.StatusCode != http.StatusOK {
		t.Fatalf("MCP remember status=%d", remResp.StatusCode)
	}

	code, _, body = doServeTestReq(t, httpClient, http.MethodGet, bound.ServeURL+"/api/notes", nil, "")
	if code != http.StatusOK || !strings.Contains(string(body), "UNIFIED_DAEMON_NOTE_T25") {
		t.Fatalf("GET /api/notes did not reflect MCP remember note: code=%d body=%s", code, string(body))
	}

	// 3. Verify 0600 Unix domain socket + automatic tryDaemonCLI discovery on Unix.
	if runtime.GOOS != "windows" {
		if bound.UnixSocket == "" {
			t.Fatal("expected default UnixSocket to be bound")
		}
		fi, statErr := os.Lstat(bound.UnixSocket)
		if statErr != nil {
			t.Fatalf("Lstat(%s): %v", bound.UnixSocket, statErr)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("unix socket mode = %04o, want 0600", perm)
		}

		replies := sendRawUnixLines(t, bound.UnixSocket,
			`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"veloxdialer"}}}`,
		)
		if len(replies) != 1 {
			t.Fatalf("raw unix replies = %d, want 1", len(replies))
		}
		rawRep, _ := json.Marshal(replies[0])
		if !strings.Contains(string(rawRep), "daemon-sess-") {
			t.Fatalf("raw unix recall missing hit: %s", string(rawRep))
		}

		// Shutdown cleans up the Unix socket file.
		stopDaemon()
		if _, afterErr := os.Lstat(bound.UnixSocket); !os.IsNotExist(afterErr) {
			t.Fatalf("expected unix socket %s to be unlinked on shutdown, stat err=%v", bound.UnixSocket, afterErr)
		}
	}
}

func TestDaemonPanicIsolationAcrossServeMCPAndUnixSocket(t *testing.T) {
	dir, repoDir := seedDaemonFixture(t)
	t.Chdir(repoDir)

	origServeHook := daemonServeHook
	origMCPHandler := mcpHandler
	t.Cleanup(func() {
		daemonServeHook = origServeHook
		mcpHandler = origMCPHandler
	})

	daemonServeHook = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/__panic_serve_t25" {
				panic("simulated :8071 serve handler panic")
			}
			next.ServeHTTP(w, r)
		})
	}
	mcpHandler = func(d string, req rpcRequest) (any, int, string) {
		if strings.Contains(string(req.Params), "PANIC_MCP_T25") {
			panic("simulated MCP worker goroutine panic")
		}
		return origMCPHandler(d, req)
	}

	daemonArgs := []string{"--addr", "127.0.0.1:0", "--http", "127.0.0.1:0", "--no-open"}
	if runtime.GOOS == "windows" {
		daemonArgs = append(daemonArgs, "--unix-socket", "off")
	} else {
		daemonArgs = append(daemonArgs, "--unix-socket", shortUnixSockPath(t, "panic.sock"))
	}

	bound, _, _ := startTestUnifiedDaemon(t, dir, daemonArgs)
	httpClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	mcpURL := "http://" + bound.MCPHTTPAddr + "/mcp"

	// Open a stateful MCP session before triggering panics.
	initReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mcpURL,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"panic-isolation"}}}`))
	initReq.Header.Set("Content-Type", "application/json")
	initResp, err := httpClient.Do(initReq)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	_ = initResp.Body.Close()
	sessID := strings.TrimSpace(initResp.Header.Get("Mcp-Session-Id"))
	if sessID == "" {
		t.Fatal("expected Mcp-Session-Id")
	}

	// 1. Trigger panic on :8071 HTTP -> must return clean 500 JSON without killing daemon.
	code, _, body := doServeTestReq(t, httpClient, http.MethodGet, bound.ServeURL+"/__panic_serve_t25", nil, "")
	if code != http.StatusInternalServerError || !strings.Contains(string(body), "internal server error") {
		t.Fatalf("expected 500 JSON from panicking :8071 route, got code=%d body=%s", code, string(body))
	}

	// 2. Trigger panic inside MCP worker goroutine on :8788 -> must return JSON-RPC -32603.
	panicReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mcpURL,
		strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"PANIC_MCP_T25"}}}`))
	panicReq.Header.Set("Content-Type", "application/json")
	panicReq.Header.Set("Mcp-Session-Id", sessID)
	panicResp, err := httpClient.Do(panicReq)
	if err != nil {
		t.Fatalf("panicking MCP tools/call failed at transport level: %v", err)
	}
	var panicBody bytes.Buffer
	_, _ = panicBody.ReadFrom(panicResp.Body)
	_ = panicResp.Body.Close()
	if panicResp.StatusCode != http.StatusOK || !strings.Contains(panicBody.String(), "-32603") {
		t.Fatalf("expected JSON-RPC -32603 on MCP worker panic, got status=%d body=%s", panicResp.StatusCode, panicBody.String())
	}

	// 3. Trigger panic on Unix domain socket raw JSON-RPC -> must return -32603 and keep UDS alive.
	if runtime.GOOS != "windows" {
		uReplies := sendRawUnixLines(t, bound.UnixSocket,
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"PANIC_MCP_T25"}}}`,
		)
		if len(uReplies) != 1 {
			t.Fatalf("expected 1 error reply from UDS panic, got %d", len(uReplies))
		}
		uRaw, _ := json.Marshal(uReplies[0])
		if !strings.Contains(string(uRaw), "-32603") {
			t.Fatalf("expected -32603 from UDS worker panic, got %s", string(uRaw))
		}
	}

	// 4. Verify all sibling transports AND the pre-existing Mcp-Session-Id still serve 200 OK!
	code, _, body = doServeTestReq(t, httpClient, http.MethodGet, bound.ServeURL+"/api/meta", nil, "")
	if code != http.StatusOK || !strings.Contains(string(body), `"total_sessions":2`) {
		t.Fatalf("post-panic :8071 /api/meta failed: code=%d body=%s", code, string(body))
	}

	okReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mcpURL,
		strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"veloxdialer"}}}`))
	okReq.Header.Set("Content-Type", "application/json")
	okReq.Header.Set("Mcp-Session-Id", sessID)
	okResp, err := httpClient.Do(okReq)
	if err != nil {
		t.Fatalf("post-panic MCP recall failed: %v", err)
	}
	var okBody bytes.Buffer
	_, _ = okBody.ReadFrom(okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK || !strings.Contains(okBody.String(), "daemon-sess-") {
		t.Fatalf("post-panic MCP session broken: status=%d body=%s", okResp.StatusCode, okBody.String())
	}

	if runtime.GOOS != "windows" {
		uOK := sendRawUnixLines(t, bound.UnixSocket,
			`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"veloxdialer"}}}`,
		)
		uRaw, _ := json.Marshal(uOK)
		if !strings.Contains(string(uRaw), "daemon-sess-") {
			t.Fatalf("post-panic UDS recall failed: %s", string(uRaw))
		}
	}
}

func TestDaemonPartialBindRollbackAndUnixCLIAutoDiscovery(t *testing.T) {
	dir, repoDir := seedDaemonFixture(t)
	t.Chdir(repoDir)

	// Occupy a TCP port externally so --http fails after --addr succeeds.
	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupiedLn.Close() }()

	stopCh := make(chan struct{})
	defer close(stopCh)

	if berr := daemonUntil(dir, []string{
		"--addr", "127.0.0.1:0",
		"--http", occupiedLn.Addr().String(),
		"--unix-socket", "off",
		"--read-only",
	}, nil, stopCh, nil); berr == nil {
		t.Fatal("expected daemonUntil to fail when --http port is occupied")
	}

	if runtime.GOOS != "windows" {
		// When --unix-socket fails against a non-socket file, --addr and --http must roll back cleanly.
		nonSock := filepath.Join(t.TempDir(), "not-a-socket")
		if werr := os.WriteFile(nonSock, []byte("plain"), 0o600); werr != nil {
			t.Fatal(werr)
		}
		if berr := daemonUntil(dir, []string{
			"--addr", "127.0.0.1:0",
			"--http", "127.0.0.1:0",
			"--unix-socket", nonSock,
			"--read-only",
		}, nil, stopCh, nil); berr == nil || !strings.Contains(berr.Error(), "non-socket") {
			t.Fatalf("expected non-socket refusal, got %v", berr)
		}

		// Start a UDS-only daemon (--addr off --http off) at the default XDG_STATE_HOME
		// path and verify tryDaemonCLI discovers it automatically without TCP :8788.
		shortState := shortUnixSockPath(t, "uds-only")
		t.Setenv("XDG_STATE_HOME", shortState)
		t.Setenv(envDejaNoDaemon, "")
		t.Setenv(envDejaDaemonAddr, "")
		t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
		t.Setenv("ALL_PROXY", "http://127.0.0.1:1")

		bound, _, _ := startTestUnifiedDaemon(t, dir, []string{"--addr", "off", "--http", "off", "--read-only"})
		if bound.UnixSocket == "" {
			t.Fatal("expected UDS-only daemon to bind default Unix socket")
		}

		var out, errBuf bytes.Buffer
		handled, callErr := tryDaemonCLI(dir, repoDir, "recall", []string{"veloxdialer"}, "", &out, &errBuf)
		if callErr != nil || !handled || !strings.Contains(out.String(), "daemon-sess-") {
			t.Fatalf("tryDaemonCLI over default Unix socket: handled=%v err=%v out=%q", handled, callErr, out.String())
		}

		// Verify strict X-Deja-Index-Dir sandbox isolation over the default Unix socket.
		sandboxDir := filepath.Join(t.TempDir(), "isolated-index.db")
		if err := index.Ensure(sandboxDir, "", true, nil); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		handledMismatch, mismatchErr := tryDaemonCLI(sandboxDir, repoDir, "recall", []string{"veloxdialer"}, "", &out, &errBuf)
		if handledMismatch || mismatchErr != nil {
			t.Fatalf("expected mismatched sandboxDir over UDS to return handled=false, got handled=%v err=%v", handledMismatch, mismatchErr)
		}
	}
}

func TestDaemonRequireClientsPolicyAndLockedVaultBoot(t *testing.T) {
	dir, repoDir := seedDaemonFixture(t)
	t.Chdir(repoDir)

	if shouldWarnConfig("daemon") {
		t.Fatal("shouldWarnConfig(\"daemon\") = true, want false")
	}
	if !accessExemptCommands["daemon"] {
		t.Fatal("expected daemon in accessExemptCommands so --addr off boots without cli enrollment")
	}

	// 1. Under require_clients: true with "cli" unenrolled, :8071 must be refused
	// while `--addr off` MCP-only daemon boots cleanly and enforces MCP client tokens.
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	policyJSON := `{
		"require_clients": true,
		"clients": {"agent-alpha": {"read": true, "write": false}},
		"client_tokens": {"agent-alpha": "` + sha256HexToken("tok-alpha-t25") + `"}
	}`
	if err := os.WriteFile(policyPath, []byte(policyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", policyPath)

	stopNow := make(chan struct{})
	close(stopNow)
	if err := daemonUntil(dir, []string{"--addr", "127.0.0.1:0", "--http", "off", "--unix-socket", "off", "--read-only"}, nil, stopNow, nil); err == nil {
		t.Fatal("expected :8071 daemon startup to be denied when require_clients=true and cli is unenrolled")
	}

	boundMCPOnly, _, stopMCPOnly := startTestUnifiedDaemon(t, dir, []string{"--addr", "off", "--http", "127.0.0.1:0", "--unix-socket", "off", "--read-only"})
	httpClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	mcpURL := "http://" + boundMCPOnly.MCPHTTPAddr + "/mcp"

	authReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mcpURL,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"recall","q":"veloxdialer"}}}`))
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("X-Deja-Client", "agent-alpha")
	authReq.Header.Set("X-Deja-Client-Token", "tok-alpha-t25")
	authResp, err := httpClient.Do(authReq)
	if err != nil {
		t.Fatalf("enrolled MCP call: %v", err)
	}
	var authBuf bytes.Buffer
	_, _ = authBuf.ReadFrom(authResp.Body)
	_ = authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK || !strings.Contains(authBuf.String(), "daemon-sess-") {
		t.Fatalf("enrolled MCP call failed: status=%d body=%s", authResp.StatusCode, authBuf.String())
	}
	stopMCPOnly()

	// 2. Remove restrictive policy, initialize & lock an encrypted vault, and verify
	// `deja daemon` boots cleanly while locked (423 on :8071) and hydrates on unlock.
	t.Setenv("DEJA_POLICY_FILE", "")
	vaultPhrase := "daemon-boot-locked-val"
	if _, err := vault.Init(dir, vaultPhrase, 30*time.Minute); err != nil {
		t.Fatalf("vault.Init: %v", err)
	}
	if err := vault.Lock(dir, vaultPhrase); err != nil {
		t.Fatalf("vault.Lock: %v", err)
	}
	vault.ClearCache()
	t.Setenv(vault.EnvVaultPassphrase, "")
	t.Cleanup(vault.ClearCache)

	boundLocked, _, stopLocked := startTestUnifiedDaemon(t, dir, []string{
		"--addr", "127.0.0.1:0",
		"--http", "127.0.0.1:0",
		"--unix-socket", "off",
		"--read-only",
		"--no-open",
	})
	defer stopLocked()

	code, _, _ := doServeTestReq(t, httpClient, http.MethodGet, boundLocked.ServeURL+"/api/meta", nil, "")
	if code != http.StatusLocked {
		t.Fatalf("GET /api/meta while locked = %d, want 423 Locked", code)
	}

	if err := vault.Unlock(dir, vaultPhrase); err != nil {
		t.Fatalf("vault.Unlock: %v", err)
	}
	t.Setenv(vault.EnvVaultPassphrase, vaultPhrase)
	code, _, body := doServeTestReq(t, httpClient, http.MethodGet, boundLocked.ServeURL+"/api/meta", nil, "")
	if code != http.StatusOK || !strings.Contains(string(body), `"total_sessions":2`) {
		t.Fatalf("GET /api/meta after vault.Unlock: code=%d body=%s", code, string(body))
	}
}

func TestDaemonReadOnlyLivePolicyAndActiveOpsLease(t *testing.T) {
	dir, repoDir := seedDaemonFixture(t)
	t.Chdir(repoDir)

	// 1. Project-scoped "cli" allowlist ("work/alpha") must prevent :8071 startup
	// because :8071 serves multi-project catalog responses without per-client scoping.
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	restrictedCLI := `{"clients":{"cli":{"read":true,"projects":["work/alpha"]}}}`
	if err := os.WriteFile(policyPath, []byte(restrictedCLI), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", policyPath)
	stopImmediate := make(chan struct{})
	close(stopImmediate)
	if err := daemonUntil(dir, []string{"--addr", "127.0.0.1:0", "--http", "off", "--unix-socket", "off", "--read-only"}, nil, stopImmediate, nil); err == nil {
		t.Fatal("expected :8071 startup to reject project-restricted cli client")
	}

	// 2. Boot under permissive policy with --read-only, verify MCP remember is refused,
	// verify live policy.json revocation immediately blocks :8071 with 403 Forbidden,
	// and verify mcpActivityHooks.enterOp never underflows under concurrent POST /mcp.
	if err := os.WriteFile(policyPath, []byte(`{"require_clients":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bound, _, stopDaemon := startTestUnifiedDaemon(t, dir, []string{
		"--addr", "127.0.0.1:0",
		"--http", "127.0.0.1:0",
		"--unix-socket", "off",
		"--read-only",
		"--no-open",
	})
	defer stopDaemon()

	httpClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	mcpURL := "http://" + bound.MCPHTTPAddr + "/mcp"

	// MCP remember under --read-only must fail and write nothing to notes.
	remReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mcpURL,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"remember","q":"READONLY_BLOCKED_NOTE","project":"app"}}}`))
	remReq.Header.Set("Content-Type", "application/json")
	remResp, err := httpClient.Do(remReq)
	if err != nil {
		t.Fatalf("MCP remember under --read-only: %v", err)
	}
	var remBuf bytes.Buffer
	_, _ = remBuf.ReadFrom(remResp.Body)
	_ = remResp.Body.Close()
	if !strings.Contains(remBuf.String(), "read-only") {
		t.Fatalf("expected --read-only refusal from MCP remember, got: %s", remBuf.String())
	}

	code, _, body := doServeTestReq(t, httpClient, http.MethodGet, bound.ServeURL+"/api/notes", nil, "")
	if code != http.StatusOK || strings.Contains(string(body), "READONLY_BLOCKED_NOTE") {
		t.Fatalf("GET /api/notes unexpectedly contained blocked note: code=%d body=%s", code, string(body))
	}

	// Live runtime policy revocation must immediately block :8071 without restart.
	if err := os.WriteFile(policyPath, []byte(`{"clients":{"cli":{"read":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, _ = doServeTestReq(t, httpClient, http.MethodGet, bound.ServeURL+"/api/search?q=veloxdialer", nil, "")
	if code != http.StatusForbidden {
		t.Fatalf("GET /api/search after live cli.read=false revocation = %d, want 403 Forbidden", code)
	}

	// Restore permissive policy and verify :8071 recovers immediately.
	if err := os.WriteFile(policyPath, []byte(`{"require_clients":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, _ = doServeTestReq(t, httpClient, http.MethodGet, bound.ServeURL+"/api/meta", nil, "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/meta after policy restore = %d, want 200 OK", code)
	}

	// 3. Verify mcpActivityHooks.enterOp never underflows an active sibling lease
	// when POST /mcp completes (both inline ping and worker tools/call).
	var active atomic.Int64
	var touches atomic.Int64
	hooks := mcpActivityHooks{
		enterOp: func() func() {
			active.Add(1)
			var once sync.Once
			return func() {
				once.Do(func() { active.Add(-1) })
			}
		},
		touch: func() { touches.Add(1) },
	}
	siblingLeave := hooks.enter()
	mux := newMCPHTTPHandlerWithHooks(dir, false, "", false, hooks)
	for _, rpc := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"deja","arguments":{"mode":"orient"}}}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8788/mcp", strings.NewReader(rpc))
		req.Host = "127.0.0.1:8788"
		req.RemoteAddr = "127.0.0.1:54321"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("mux POST /mcp code=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := active.Load(); got != 1 {
			t.Fatalf("active sibling lease clobbered after POST /mcp: got %d, want 1", got)
		}
	}
	siblingLeave()
	if got := active.Load(); got != 0 || touches.Load() < 2 {
		t.Fatalf("after siblingLeave active=%d (want 0), touches=%d (want >=2)", got, touches.Load())
	}
}
