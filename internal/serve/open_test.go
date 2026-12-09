package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/policy"
)

type mockLauncher struct {
	mu    sync.Mutex
	specs []LaunchSpec
	resp  OpenResponse
	err   error
}

func (m *mockLauncher) Launch(_ context.Context, spec LaunchSpec) (OpenResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.specs = append(m.specs, spec)
	if m.err != nil {
		return OpenResponse{}, m.err
	}
	return m.resp, nil
}

func TestParseCarveFrontmatterAndResolveWebSession(t *testing.T) {
	tmp := t.TempDir()
	ledgerPath := filepath.Join(tmp, "gemini.google.com.json")
	ledger := map[string]gorgeLedgerEntry{
		"002dde103f4dc54a": {Account: "a01086329553@gmail.com", CookieStoreID: "firefox-container-10"},
		"otherchat1234567": {Account: "deniska008007@gmail.com", CookieStoreID: "firefox-default"},
	}
	rawLedger, err := json.Marshal(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ledgerPath, rawLedger, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_GORGE_LEDGER", ledgerPath)

	// 1. Real ---yaml frontmatter with canonical_url and account -> resolves container from ledger.
	gemCRV := filepath.Join(tmp, "gem.crv")
	if err := os.WriteFile(gemCRV, []byte("---yaml\nid: \"gemini:002dde103f4dc54a\"\nchat_id: \"002dde103f4dc54a\"\ncanonical_url: \"https://gemini.google.com/app/002dde103f4dc54a\"\naccount: \"a01086329553@gmail.com\"\nprogress:\n  status: \"complete\"\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u, c := ResolveWebSession("gemini-web", "002dde103f4dc54a", gemCRV)
	if u != "https://gemini.google.com/app/002dde103f4dc54a" || c != "firefox-container-10" {
		t.Fatalf("ResolveWebSession gemini-web = (%q, %q)", u, c)
	}

	// 2. ai-mode with %20 URL and account-based ledger match (chat_id not in ledger).
	aiCRV := filepath.Join(tmp, "aimode.crv")
	aiURL := "https://www.google.com/?udm=50&mstk=tok123&q=hello%20world&aep=146"
	if err := os.WriteFile(aiCRV, []byte("---yaml\nid: \"ai-mode:002c4ee901eeb9a6\"\ncanonical_url: '"+aiURL+"'\naccount: \"deniska008007@gmail.com\"\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u, c = ResolveWebSession("ai-mode", "ai-mode:002c4ee901eeb9a6", aiCRV)
	if u != aiURL || c != "firefox-default" {
		t.Fatalf("ResolveWebSession ai-mode = (%q, %q)", u, c)
	}

	// 3. Explicit cookie_store_id in frontmatter overrides ledger; url fallback works.
	explicitCRV := filepath.Join(tmp, "explicit.crv")
	if err := os.WriteFile(explicitCRV, []byte("---\n# comment\nurl: https://example.com/thread/1\ncookie_store_id: firefox-container-3\n...\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u, c = ResolveWebSession("carve", "t1", explicitCRV)
	if u != "https://example.com/thread/1" || c != "firefox-container-3" {
		t.Fatalf("ResolveWebSession explicit = (%q, %q)", u, c)
	}

	// 4. Missing canonical_url in gemini-web falls back to canonical Gemini URL.
	u, c = ResolveWebSession("gemini-web", "gemini:deadbeef12345678", filepath.Join(tmp, "missing.crv"))
	if u != "https://gemini.google.com/app/deadbeef12345678" || c != "" {
		t.Fatalf("ResolveWebSession gemini fallback = (%q, %q)", u, c)
	}

	// 5. Non-frontmatter file & unsafe URLs are rejected cleanly.
	noFence := filepath.Join(tmp, "plain.crv")
	if err := os.WriteFile(noFence, []byte("plain markdown without fence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if u, _ := ResolveWebSession("ai-mode", "x1", noFence); u != "" {
		t.Fatalf("expected empty URL for plain file, got %q", u)
	}
	if IsSafeHTTPURL("javascript:alert(1)") || IsSafeHTTPURL("https://example.com/a b") || IsSafeHTTPURL("") || IsSafeHTTPURL("file:///etc/passwd") {
		t.Fatal("IsSafeHTTPURL accepted unsafe URL")
	}
	if !IsSafeHTTPURL("https://127.0.0.1:41997/?cascadeId=abc") {
		t.Fatal("IsSafeHTTPURL rejected valid loopback URL")
	}
}

func TestBuildTermURIAndBrowserResumeCommand(t *testing.T) {
	uri := BuildTermURI("cd '/work/a+b' && agy --conversation abc-123")
	if !strings.HasPrefix(uri, "term://") {
		t.Fatalf("BuildTermURI prefix: %q", uri)
	}
	if strings.Contains(uri, "+") || strings.Contains(uri, " ") {
		t.Fatalf("BuildTermURI left unencoded + or space (unquote_plus hazard): %q", uri)
	}
	if !strings.Contains(uri, "%2B") {
		t.Fatalf("BuildTermURI did not encode + as %%2B: %q", uri)
	}
	if BuildTermURI("   ") != "" {
		t.Fatal("BuildTermURI blank should be empty")
	}

	aiURL := "https://www.google.com/?udm=50&q=hello%20world"
	if got := BrowserResumeCommand("linux", aiURL); got != "xdg-open '"+aiURL+"'" {
		t.Errorf("linux browser cmd = %q", got)
	}
	if got := BrowserResumeCommand("darwin", aiURL); got != "open '"+aiURL+"'" {
		t.Errorf("darwin browser cmd = %q", got)
	}
	if got := BrowserResumeCommand("windows", aiURL); !strings.HasPrefix(got, "rundll32 url.dll,FileProtocolHandler ") {
		t.Errorf("windows browser cmd = %q", got)
	}
	if got := BrowserResumeCommand("linux", "javascript:alert(1)"); got != "" {
		t.Errorf("unsafe URL browser cmd = %q, want empty", got)
	}
}

func TestSanitizeDesktopEnv(t *testing.T) {
	home := t.TempDir()
	localBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []string{
		"HOME=" + home,
		"DISPLAY=:0",
		"NO_PROXY=*",
		"no_proxy=*",
		"HTTP_PROXY=",
		"HTTPS_PROXY=",
		"ALL_PROXY=socks5://bad",
		"GOMAXPROCS=2",
		"GOMEMLIMIT=500MiB",
		"GOGC=50",
		"DEJA_SERVE_TOKEN=secret",
		"DEJA_MCP_TOKEN=secret2",
		"PATH=/usr/bin:/bin:" + localBin,
	}
	clean := SanitizeDesktopEnv(raw)
	for _, forbidden := range []string{"NO_PROXY=", "no_proxy=", "HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "GOMAXPROCS=", "GOMEMLIMIT=", "GOGC=", "DEJA_SERVE_TOKEN=", "DEJA_MCP_TOKEN="} {
		for _, kv := range clean {
			if strings.HasPrefix(kv, forbidden) {
				t.Errorf("SanitizeDesktopEnv kept forbidden var %q", kv)
			}
		}
	}
	if envValue(clean, "DISPLAY") != ":0" {
		t.Errorf("SanitizeDesktopEnv dropped DISPLAY")
	}
	gotPath := envValue(clean, "PATH")
	if !strings.HasPrefix(gotPath, localBin+string(os.PathListSeparator)) {
		t.Errorf("SanitizeDesktopEnv PATH = %q, want %s first", gotPath, localBin)
	}
	if strings.Count(gotPath, localBin) != 1 {
		t.Errorf("SanitizeDesktopEnv duplicated localBin in PATH: %q", gotPath)
	}
}

func TestDesktopLauncherTerminalNoRealSpawn(t *testing.T) {
	home := t.TempDir()
	localBin := filepath.Join(home, ".local", "bin")
	workDir := filepath.Join(home, "work", "proj")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeAgy := filepath.Join(localBin, "agy")
	fakeWrap := filepath.Join(localBin, "wrapthrone")
	fakeSt := filepath.Join(localBin, "st")
	for _, p := range []string{fakeAgy, fakeWrap, fakeSt} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var captured *exec.Cmd
	launcher := &DesktopLauncher{
		lookPath: lookPathInEnv,
		startCmd: func(cmd *exec.Cmd) (int, error) {
			captured = cmd
			return 4242, nil
		},
		environ: func() []string {
			return []string{
				"HOME=" + home,
				"DISPLAY=:0",
				"NO_PROXY=*",
				"PATH=/usr/bin:/bin",
			}
		},
		homeDir:  func() string { return home },
		gbSocket: func() string { return "" },
		goos:     "linux",
	}

	resp, err := launcher.Launch(t.Context(), LaunchSpec{
		Harness: "antigravity",
		ID:      "83f04dd3-793a-4252-8991-8b596ac67a46",
		ShortID: "83f04dd3",
		Target:  "terminal",
		WorkDir: workDir,
		Argv:    []string{"agy", "--conversation", "83f04dd3-793a-4252-8991-8b596ac67a46"},
		Title:   "deja: agy 83f04dd3",
	})
	if err != nil {
		t.Fatalf("Launch terminal: %v", err)
	}
	if !resp.OK || resp.Action != "spawned" || resp.Label != "opened in st" {
		t.Fatalf("unexpected resp: %+v", resp)
	}
	if captured == nil {
		t.Fatal("startCmd was not called")
	}
	if captured.Dir != workDir {
		t.Errorf("cmd.Dir = %q, want %q", captured.Dir, workDir)
	}
	if captured.Path != fakeSt {
		t.Errorf("cmd.Path = %q, want %q", captured.Path, fakeSt)
	}
	// Verify constant sh -c script with positional argv (zero user string interpolation).
	wantTail := []string{"-t", "deja: agy 83f04dd3", "-e", "sh", "-c", terminalHoldScript, "_", fakeWrap, fakeAgy, "--conversation", "83f04dd3-793a-4252-8991-8b596ac67a46"}
	if !slices.Equal(captured.Args[1:], wantTail) {
		t.Errorf("cmd.Args[1:] = %#v\nwant: %#v", captured.Args[1:], wantTail)
	}
	if envValue(captured.Env, "NO_PROXY") != "" {
		t.Errorf("NO_PROXY leaked into spawned st env")
	}

	// Non-existent WorkDir falls back cleanly to $HOME.
	_, err = launcher.Launch(t.Context(), LaunchSpec{
		Harness: "codex",
		ID:      "c1",
		ShortID: "c1",
		Target:  "terminal",
		WorkDir: filepath.Join(home, "deleted-dir"),
		Argv:    []string{"codex", "resume", "c1"},
	})
	if err != nil {
		t.Fatalf("Launch deleted workdir: %v", err)
	}
	if captured.Dir != home {
		t.Errorf("deleted workdir cmd.Dir = %q, want home %q", captured.Dir, home)
	}
}

func TestDesktopLauncherBrowserViaGBSocketAndFallback(t *testing.T) {
	// Spin up a real in-process Unix socket mimicking gorge.sock (zero Firefox!).
	sockPath := filepath.Join(t.TempDir(), "gorge.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	var calls []string
	var lastNav map[string]any
	var lastSwitch map[string]any
	var openTabs []gbTab

	srv := &http.Server{
		ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.URL.Path)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/tabs":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":   true,
					"data": map[string]any{"tabs": openTabs},
				})
			case "/switch":
				lastSwitch = body
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			case "/navigate":
				lastNav = body
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":   true,
					"data": map[string]any{"tab_id": 777},
				})
			default:
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	var fallbackCmd *exec.Cmd
	launcher := &DesktopLauncher{
		lookPath: lookPathInEnv,
		startCmd: func(cmd *exec.Cmd) (int, error) {
			fallbackCmd = cmd
			return 9001, nil
		},
		environ:  func() []string { return []string{"DISPLAY=:0", "NO_PROXY=*"} },
		homeDir:  func() string { return t.TempDir() },
		gbSocket: func() string { return sockPath },
		goos:     "linux",
	}

	// Case 1: Matching Gemini tab already open (with ?google_abuse query suffix) -> switches & focuses it!
	openTabs = []gbTab{
		{ID: 101, URL: "https://gemini.google.com/app/002dde103f4dc54a?google_abuse=1", CookieStoreID: "firefox-default"},
		{ID: 202, URL: "https://gemini.google.com/app/002dde103f4dc54a#turn-3", CookieStoreID: "firefox-container-10"},
	}
	resp, err := launcher.Launch(t.Context(), LaunchSpec{
		Harness:   "gemini-web",
		ID:        "002dde103f4dc54a",
		ShortID:   "002dde10",
		Target:    "browser",
		WebURL:    "https://gemini.google.com/app/002dde103f4dc54a",
		Container: "firefox-container-10",
	})
	if err != nil {
		t.Fatalf("Launch focus existing tab: %v", err)
	}
	if resp.Action != "focused" || resp.Label != "focused Firefox tab" || resp.Container != "firefox-container-10" {
		t.Fatalf("unexpected focus resp: %+v", resp)
	}
	if gotID, _ := lastSwitch["tab_id"].(float64); int(gotID) != 202 {
		t.Errorf("switched tab_id = %v, want 202 (matching container)", lastSwitch["tab_id"])
	}

	// Case 2: No matching tab -> opens in matching container via /navigate then activates via /switch!
	openTabs = nil
	calls = nil
	lastNav = nil
	lastSwitch = nil
	resp, err = launcher.Launch(t.Context(), LaunchSpec{
		Harness:   "ai-mode",
		ID:        "002c4ee901eeb9a6",
		ShortID:   "002c4ee9",
		Target:    "browser",
		WebURL:    "https://www.google.com/?udm=50&mstk=abc123&q=test",
		Container: "firefox-container-3",
	})
	if err != nil {
		t.Fatalf("Launch open new tab: %v", err)
	}
	if resp.Action != "opened" || resp.Label != "opened in Firefox" {
		t.Fatalf("unexpected open resp: %+v", resp)
	}
	if lastNav["cookie_store_id"] != "firefox-container-3" || lastNav["new_tab"] != true {
		t.Errorf("navigate payload = %#v", lastNav)
	}
	if gotID, _ := lastSwitch["tab_id"].(float64); int(gotID) != 777 || lastSwitch["focus"] != true {
		t.Errorf("post-navigate switch payload = %#v, want tab_id=777 focus=true", lastSwitch)
	}

	// Case 3: agy-web matches existing tab on 127.0.0.1:41997/?cascadeId=<id> (including artifact-<uuid>-<slug> IDs).
	openTabs = []gbTab{
		{ID: 303, URL: "https://127.0.0.1:41997/?cascadeId=ag-123"},
		{ID: 304, URL: "https://127.0.0.1:41997/?cascadeId=83f04dd3-793a-4252-8991-8b596ac67a46"},
	}
	lastSwitch = nil
	resp, err = launcher.Launch(t.Context(), LaunchSpec{
		Harness: "antigravity",
		ID:      "ag-123",
		ShortID: "ag-123",
		Target:  "agy-web",
		WebURL:  "https://127.0.0.1:41997/?cascadeId=ag-123",
	})
	if err != nil || resp.Action != "focused" || resp.Target != "agy-web" {
		t.Fatalf("agy-web focus resp=%+v err=%v", resp, err)
	}
	if gotID, _ := lastSwitch["tab_id"].(float64); int(gotID) != 303 {
		t.Errorf("agy-web switched tab = %v, want 303", lastSwitch["tab_id"])
	}

	lastSwitch = nil
	resp, err = launcher.Launch(t.Context(), LaunchSpec{
		Harness: "antigravity",
		ID:      "artifact-83f04dd3-793a-4252-8991-8b596ac67a46-implementation-plan",
		ShortID: "artifact",
		Target:  "agy-web",
		WebURL:  "https://127.0.0.1:41997/?cascadeId=83f04dd3-793a-4252-8991-8b596ac67a46",
	})
	if err != nil || resp.Action != "focused" || resp.Target != "agy-web" {
		t.Fatalf("agy-web artifact focus resp=%+v err=%v", resp, err)
	}
	if gotID, _ := lastSwitch["tab_id"].(float64); int(gotID) != 304 {
		t.Errorf("agy-web artifact switched tab = %v, want 304", lastSwitch["tab_id"])
	}

	// Case 3b: deepseek DSH Web matches existing tab on :3080 (including session- prefix, token query, or #turn hash) while ignoring :8071 or other sessions.
	openTabs = []gbTab{
		{ID: 401, URL: "http://127.0.0.1:8071/?s=deepseek:ds-99"},
		{ID: 402, URL: "http://127.0.0.1:3080/?session=other-session"},
		{ID: 403, URL: "http://127.0.0.1:3080/?token=tok1&session=session-ds-99#turn-4"},
	}
	lastSwitch = nil
	resp, err = launcher.Launch(t.Context(), LaunchSpec{
		Harness: "deepseek",
		ID:      "ds-99",
		ShortID: "ds-99",
		Target:  "browser",
		WebURL:  "http://127.0.0.1:3080/?session=ds-99",
	})
	if err != nil || resp.Action != "focused" || resp.Target != "browser" || resp.Label != "focused Firefox tab" {
		t.Fatalf("deepseek DSH focus resp=%+v err=%v", resp, err)
	}
	if gotID, _ := lastSwitch["tab_id"].(float64); int(gotID) != 403 {
		t.Errorf("deepseek DSH switched tab = %v, want 403", lastSwitch["tab_id"])
	}

	// Case 3c: deepseek DSH Web also matches #conversation://<uuid>#turn-2 hash routing.
	openTabs = []gbTab{
		{ID: 404, URL: "http://localhost:3080/#conversation://ds-hash-1#turn-2"},
	}
	lastSwitch = nil
	resp, err = launcher.Launch(t.Context(), LaunchSpec{
		Harness: "deepseek",
		ID:      "session-ds-hash-1",
		ShortID: "ds-hash-",
		Target:  "browser",
		WebURL:  "http://127.0.0.1:3080/?session=ds-hash-1",
	})
	if err != nil || resp.Action != "focused" {
		t.Fatalf("deepseek hash focus resp=%+v err=%v", resp, err)
	}
	if gotID, _ := lastSwitch["tab_id"].(float64); int(gotID) != 404 {
		t.Errorf("deepseek hash switched tab = %v, want 404", lastSwitch["tab_id"])
	}

	// Case 4: Socket unavailable -> OS xdg-open / open / rundll32 fallback.
	for goos, wantBin := range map[string]string{
		"linux":   "xdg-open",
		"darwin":  "open",
		"windows": "rundll32",
	} {
		launcher.gbSocket = func() string { return "" }
		launcher.goos = goos
		fallbackCmd = nil
		resp, err = launcher.Launch(t.Context(), LaunchSpec{
			Harness: "gemini-web",
			ID:      "deadbeef",
			Target:  "browser",
			WebURL:  "https://gemini.google.com/app/deadbeef",
		})
		if err != nil || resp.Action != "opened" || resp.Label != "opened in browser" {
			t.Fatalf("%s fallback resp=%+v err=%v", goos, resp, err)
		}
		if fallbackCmd == nil || filepath.Base(fallbackCmd.Args[0]) != wantBin {
			t.Errorf("%s fallback cmd = %v, want %s", goos, fallbackCmd, wantBin)
		}
	}
}

func TestHTTPOpenEndpointSecurityAndDispatch(t *testing.T) {
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "s-open-1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "s-open-1", "cwd": tmp,
			"timestamp": now.Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "check apinet open flow"},
		}),
	})
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	mock := &mockLauncher{
		resp: OpenResponse{
			OK:     true,
			Action: "spawned",
			Target: "terminal",
			Label:  "opened in st",
		},
	}
	eng, err := NewEngine(Config{
		IndexDir: indexDir,
		ReadOnly: true, // MUST NOT block POST /api/open!
		Launcher: mock,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Inject synthetic antigravity + imported + deepseek sessions into snapshot for exhaustive dispatch tests.
	snap := eng.snapshot()
	addSynthetic := func(meta index.SessionMeta) {
		ent := buildCatalogEntry(meta, index.SessionFact{})
		snap.entries = append(snap.entries, ent)
		snap.byKey[ent.key] = ent
		snap.byID[meta.ID] = append(snap.byID[meta.ID], ent)
	}
	addSynthetic(index.SessionMeta{ID: "ag-99", Harness: "antigravity", Project: "Projects/apinet", Updated: now})
	addSynthetic(index.SessionMeta{ID: "ds-1", Harness: "deepseek", Project: "Projects/apinet", Updated: now})
	addSynthetic(index.SessionMeta{ID: "zed-1", Harness: "zed", Project: "Projects/apinet", Updated: now})
	addSynthetic(index.SessionMeta{ID: "imp-1", Harness: "claude", Project: "imported:peer/apinet", Updated: now})

	ts := httptest.NewServer(NewHandler(eng, ""))
	defer ts.Close()

	doOpen := func(method, body string, hdrs map[string]string, hostOverride string) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, reqErr := http.NewRequestWithContext(t.Context(), method, ts.URL+"/api/open", rdr)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		if hostOverride != "" {
			req.Host = hostOverride
		}
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, doErr := ts.Client().Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		defer func() { _ = resp.Body.Close() }()
		b, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			t.Fatal(readErr)
		}
		return resp, b
	}

	// 1. Method guard: GET /api/open -> 405 with Allow: POST.
	resp, _ := doOpen(http.MethodGet, "", nil, "")
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "POST" {
		t.Fatalf("GET /api/open status=%d allow=%q", resp.StatusCode, resp.Header.Get("Allow"))
	}

	// 2. Missing X-Deja-Action: open -> 403.
	resp, _ = doOpen(http.MethodPost, `{"harness":"claude","id":"s-open-1"}`, map[string]string{"Content-Type": "application/json"}, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing X-Deja-Action status=%d, want 403", resp.StatusCode)
	}

	// 3. Evil Host (DNS rebinding) -> 403.
	resp, _ = doOpen(http.MethodPost, `{"id":"s-open-1"}`, map[string]string{"X-Deja-Action": "open"}, "evil.example.com:8071")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Host status=%d, want 403", resp.StatusCode)
	}

	// 4. Evil Origin -> 403; cross-port localhost Origin -> 403; cross-site Sec-Fetch-Site -> 403.
	resp, _ = doOpen(http.MethodPost, `{"id":"s-open-1"}`, map[string]string{"X-Deja-Action": "open", "Origin": "https://evil.example.com"}, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Origin status=%d, want 403", resp.StatusCode)
	}
	resp, _ = doOpen(http.MethodPost, `{"id":"s-open-1"}`, map[string]string{"X-Deja-Action": "open", "Origin": "http://127.0.0.1:9999"}, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-port loopback Origin status=%d, want 403", resp.StatusCode)
	}
	resp, _ = doOpen(http.MethodPost, `{"id":"s-open-1"}`, map[string]string{"X-Deja-Action": "open", "Sec-Fetch-Site": "cross-site"}, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site Sec-Fetch-Site status=%d, want 403", resp.StatusCode)
	}

	// 5. Payload validation: unknown field (400), trailing JSON (400), shell-metachar ID (400), invalid target (400).
	validHdrs := map[string]string{"X-Deja-Action": "open", "Origin": ts.URL, "Sec-Fetch-Site": "same-origin"}
	for _, badBody := range []string{
		`{"id":"s-open-1","cmd":"rm -rf /"}`,
		`{"id":"s-open-1"}{"id":"s-open-1"}`,
		`{"id":"s-open-1; whoami"}`,
		`{"harness":"bad;h","id":"s-open-1"}`,
		`{"id":"s-open-1","target":"exec-shell"}`,
		`{not-json`,
	} {
		resp, _ = doOpen(http.MethodPost, badBody, validHdrs, "")
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("bad body %s status=%d, want 400", badBody, resp.StatusCode)
		}
	}

	// 6. Unknown session -> 404.
	resp, _ = doOpen(http.MethodPost, `{"harness":"claude","id":"does-not-exist"}`, validHdrs, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown session status=%d, want 404", resp.StatusCode)
	}

	// 7. Non-openable sessions (zed, imported, agy-web on claude, deepseek when DEJA_DSH_URL=off) -> 422.
	for _, body := range []string{
		`{"harness":"zed","id":"zed-1"}`,
		`{"harness":"claude","id":"imp-1"}`,
		`{"harness":"claude","id":"s-open-1","target":"agy-web"}`,
	} {
		resp, _ = doOpen(http.MethodPost, body, validHdrs, "")
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("non-openable %s status=%d, want 422", body, resp.StatusCode)
		}
	}
	t.Setenv("DEJA_DSH_URL", "off")
	resp, _ = doOpen(http.MethodPost, `{"harness":"deepseek","id":"ds-1"}`, validHdrs, "")
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("disabled deepseek status=%d, want 422", resp.StatusCode)
	}
	t.Setenv("DEJA_DSH_URL", "")

	// 8. Valid POST /api/open in ReadOnly mode -> 200 and dispatches to mockLauncher.
	resp, body := doOpen(http.MethodPost, `{"harness":"claude","id":"s-open-1","target":"auto"}`, validHdrs, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid POST /api/open status=%d body=%s", resp.StatusCode, string(body))
	}
	var openResp OpenResponse
	if err := json.Unmarshal(body, &openResp); err != nil {
		t.Fatal(err)
	}
	if !openResp.OK || openResp.Action != "spawned" || openResp.ID != "s-open-1" || openResp.Target != "terminal" {
		t.Fatalf("unexpected openResp: %+v", openResp)
	}
	if len(mock.specs) != 1 || mock.specs[0].Target != "terminal" || !slices.Equal(mock.specs[0].Argv, []string{"claude", "--resume", "s-open-1"}) {
		t.Fatalf("dispatched spec = %+v", mock.specs)
	}

	// 8b. DeepSeek session dispatches as browser target to DSH Web :3080/?session=ds-1.
	mock.resp = OpenResponse{OK: true, Action: "opened", Target: "browser", Label: "opened in Firefox"}
	resp, body = doOpen(http.MethodPost, `{"harness":"deepseek","id":"ds-1","target":"auto"}`, validHdrs, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deepseek POST /api/open status=%d body=%s", resp.StatusCode, string(body))
	}
	var dsResp OpenResponse
	if err := json.Unmarshal(body, &dsResp); err != nil {
		t.Fatal(err)
	}
	if dsResp.WebURL != "http://127.0.0.1:3080/?session=ds-1" || dsResp.Target != "browser" {
		t.Fatalf("unexpected dsResp: %+v", dsResp)
	}

	// 9. Secondary antigravity target "agy-web" -> 200 with cascadeId URL.
	mock.resp = OpenResponse{OK: true, Action: "focused", Target: "agy-web", Label: "focused Firefox tab"}
	resp, body = doOpen(http.MethodPost, `{"harness":"antigravity","id":"ag-99","target":"agy-web"}`, validHdrs, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("agy-web POST /api/open status=%d body=%s", resp.StatusCode, string(body))
	}
	var agyResp OpenResponse
	if err := json.Unmarshal(body, &agyResp); err != nil {
		t.Fatal(err)
	}
	if agyResp.WebURL != "https://127.0.0.1:41997/?cascadeId=ag-99" || agyResp.Target != "agy-web" {
		t.Fatalf("unexpected agyResp: %+v", agyResp)
	}

	// 10. Launcher failure -> 502 Bad Gateway.
	mock.err = errors.New("st binary missing")
	resp, _ = doOpen(http.MethodPost, `{"harness":"claude","id":"s-open-1"}`, validHdrs, "")
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("launcher error status=%d, want 502", resp.StatusCode)
	}
	mock.err = nil

	// 11. Policy-withheld session returns 404 (no oracle).
	polPath := filepath.Join(tmp, "pol.json")
	if err := os.WriteFile(polPath, []byte(`{"activations":{"search":{"imported":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polPath)
	_ = policy.Load()
	engPol, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Launcher: mock, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if _, status, oerr := engPol.Open(t.Context(), OpenRequest{ID: "nonexistent-withheld"}); oerr == nil || status != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown/withheld session, got %d %v", status, oerr)
	}

	// 12. Token-protected mode rejects missing Bearer with 401 and accepts valid Bearer.
	tsAuth := httptest.NewServer(NewHandler(eng, "open-secret-tok"))
	defer tsAuth.Close()
	reqUnauth, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, tsAuth.URL+"/api/open", bytes.NewBufferString(`{"id":"s-open-1"}`))
	reqUnauth.Header.Set("X-Deja-Action", "open")
	rUnauth, err := tsAuth.Client().Do(reqUnauth)
	if err != nil {
		t.Fatal(err)
	}
	_ = rUnauth.Body.Close()
	if rUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth POST /api/open status=%d, want 401", rUnauth.StatusCode)
	}

	// 13. Valid Bearer POST /api/open + GET /api/topics endpoint check.
	reqAuth, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, tsAuth.URL+"/api/open", bytes.NewBufferString(`{"harness":"claude","id":"s-open-1","target":"terminal"}`))
	reqAuth.Header.Set("Authorization", "Bearer open-secret-tok")
	reqAuth.Header.Set("X-Deja-Action", "open")
	reqAuth.Header.Set("Origin", tsAuth.URL)
	rAuth, err := tsAuth.Client().Do(reqAuth)
	if err != nil {
		t.Fatal(err)
	}
	_ = rAuth.Body.Close()
	if rAuth.StatusCode != http.StatusOK {
		t.Fatalf("auth POST /api/open status=%d, want 200", rAuth.StatusCode)
	}

	reqTopics, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/topics?kind=all&sort=activity", nil)
	rTopics, err := ts.Client().Do(reqTopics)
	if err != nil {
		t.Fatal(err)
	}
	topicsBody, _ := io.ReadAll(rTopics.Body)
	_ = rTopics.Body.Close()
	if rTopics.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/topics status=%d body=%s", rTopics.StatusCode, string(topicsBody))
	}
	var topicsResp TopicsResponse
	if err := json.Unmarshal(topicsBody, &topicsResp); err != nil {
		t.Fatalf("decode /api/topics: %v", err)
	}
	if topicsResp.Kind != "all" || topicsResp.Sort != "activity" {
		t.Errorf("unexpected topicsResp header: %+v", topicsResp)
	}
}

func TestDefaultOpenResolverAndDesktopEdgeCases(t *testing.T) {
	workDir := t.TempDir()
	for _, tc := range []struct {
		harness  string
		id       string
		wantKind string
		wantBin  string
	}{
		{"antigravity", "ag-1", "terminal", "agy"},
		{"claude", "cl-1", "terminal", "claude"},
		{"codex", "cx-1", "terminal", "codex"},
		{"opencode", "oc-1", "terminal", "opencode"},
		{"gemini", "gm-1", "terminal", "gemini"},
		{"cursor", "cu-1", "terminal", "cursor-agent"},
		{"qwen", "qw-1", "terminal", "qwen"},
		{"gigacode", "gg-1", "terminal", "gigacode"},
		{"kimi", "km-1", "terminal", "kimi"},
		{"crush", "cr-1", "terminal", "crush"},
		{"hermes", "hm-1", "terminal", "hermes"},
	} {
		info := DefaultOpenResolver(tc.harness, tc.id, workDir)
		if info.OpenKind != tc.wantKind || len(info.Argv) == 0 || info.Argv[0] != tc.wantBin || info.WorkDir != workDir || !strings.HasPrefix(info.TermURI, "term://") {
			t.Errorf("DefaultOpenResolver(%q) = %+v", tc.harness, info)
		}
	}

	if info := DefaultOpenResolver("deepseek", "session-0098dd24-0035-45c7-bb8c-2b3e0f3836a1", ""); info.OpenKind != "browser" || info.OpenLabel != "Firefox · dsh" || info.WebURL != "http://127.0.0.1:3080/?session=0098dd24-0035-45c7-bb8c-2b3e0f3836a1" {
		t.Errorf("deepseek DefaultOpenResolver = %+v", info)
	}
	t.Setenv("DEJA_DSH_URL", "http://127.0.0.1:13080/")
	if info := DefaultOpenResolver("deepseek", "ds-1", ""); info.OpenKind != "browser" || info.WebURL != "http://127.0.0.1:13080/?session=ds-1" {
		t.Errorf("deepseek custom DEJA_DSH_URL = %+v", info)
	}
	t.Setenv("DEJA_DSH_URL", "javascript:alert(1)")
	if info := DefaultOpenResolver("deepseek", "ds-1", ""); info.OpenKind != "" || info.ErrReason == "" {
		t.Errorf("deepseek unsafe DEJA_DSH_URL should fail, got %+v", info)
	}
	t.Setenv("DEJA_DSH_URL", "off")
	if info := DefaultOpenResolver("deepseek", "ds-1", ""); info.OpenKind != "" || info.ErrReason == "" {
		t.Errorf("deepseek disabled DEJA_DSH_URL should fail, got %+v", info)
	}
	t.Setenv("DEJA_DSH_URL", "")
	if NormalizeDSHSessionID("session-") != "" || NormalizeDSHSessionID("bad;id") != "" {
		t.Error("NormalizeDSHSessionID accepted invalid ID")
	}
	if info := DefaultOpenResolver("zed", "z-1", ""); info.OpenKind != "" || info.ErrReason == "" {
		t.Errorf("zed DefaultOpenResolver = %+v", info)
	}
	if info := DefaultOpenResolver("claude", "bad;id", ""); info.OpenKind != "" || info.ErrReason == "" {
		t.Errorf("bad id DefaultOpenResolver = %+v", info)
	}
	if info := DefaultOpenResolver("ai-mode", "x1", filepath.Join(workDir, "missing.crv")); info.OpenKind != "" || info.ErrReason == "" {
		t.Errorf("missing ai-mode DefaultOpenResolver = %+v", info)
	}
	if info := DefaultOpenResolver("gemini-web", "deadbeef1234", ""); info.OpenKind != "browser" || info.WebURL != "https://gemini.google.com/app/deadbeef1234" {
		t.Errorf("gemini-web DefaultOpenResolver = %+v", info)
	}

	// Engine.Open browser target + auto browser target + terminal target error paths.
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	mock := &mockLauncher{resp: OpenResponse{OK: true, Action: "opened", Label: "opened in Firefox"}}
	eng := &Engine{
		cfg: Config{Launcher: mock, Open: DefaultOpenResolver, Now: func() time.Time { return now }},
		snap: &catalogSnapshot{
			byKey: map[string]*catalogEntry{},
			byID:  map[string][]*catalogEntry{},
		},
	}
	gemEnt := buildCatalogEntry(index.SessionMeta{ID: "deadbeef1234", Harness: "gemini-web", Updated: now}, index.SessionFact{})
	eng.snap.byKey[gemEnt.key] = gemEnt
	eng.snap.byID[gemEnt.meta.ID] = []*catalogEntry{gemEnt}

	resp, status, err := eng.Open(t.Context(), OpenRequest{Harness: "gemini-web", ID: "deadbeef1234", Target: "auto"})
	if err != nil || status != http.StatusOK || resp.Target != "browser" {
		t.Fatalf("gemini-web auto open: status=%d resp=%+v err=%v", status, resp, err)
	}
	resp, status, err = eng.Open(t.Context(), OpenRequest{Harness: "gemini-web", ID: "deadbeef1234", Target: "browser"})
	if err != nil || status != http.StatusOK || resp.Target != "browser" {
		t.Fatalf("gemini-web browser open: status=%d resp=%+v err=%v", status, resp, err)
	}
	if _, status, err := eng.Open(t.Context(), OpenRequest{Harness: "gemini-web", ID: "deadbeef1234", Target: "terminal"}); err == nil || status != http.StatusUnprocessableEntity {
		t.Fatalf("gemini-web terminal open should be 422, got %d %v", status, err)
	}

	// DesktopLauncher error paths (unsupported target, empty argv, invalid URL, st missing).
	dl := &DesktopLauncher{
		lookPath: func(string, []string) (string, error) { return "", errors.New("not found") },
		startCmd: func(*exec.Cmd) (int, error) { return 0, errors.New("spawn failed") },
		environ:  func() []string { return []string{"DISPLAY=:0"} },
		homeDir:  func() string { return "" },
		gbSocket: func() string { return "" },
		goos:     "linux",
	}
	if _, err := dl.Launch(t.Context(), LaunchSpec{Target: "invalid"}); err == nil {
		t.Error("expected error for unsupported target")
	}
	if _, err := dl.Launch(t.Context(), LaunchSpec{Target: "terminal"}); err == nil {
		t.Error("expected error for empty argv")
	}
	if _, err := dl.Launch(t.Context(), LaunchSpec{Target: "browser", WebURL: "javascript:alert(1)"}); err == nil {
		t.Error("expected error for unsafe web URL")
	}
	if _, err := dl.Launch(t.Context(), LaunchSpec{Target: "browser", WebURL: "https://example.com"}); err == nil {
		t.Error("expected error when fallback startCmd fails")
	}

	// defaultGBSocketPath picks GB_SOCKET_PATH when present.
	fakeSock := filepath.Join(workDir, "custom.sock")
	if err := os.WriteFile(fakeSock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GB_SOCKET_PATH", fakeSock)
	if got := defaultGBSocketPath(); got != fakeSock {
		t.Errorf("defaultGBSocketPath() = %q, want %q", got, fakeSock)
	}

	// matchOpenBrowserTab: ai-mode mstk/mtid match, carve exact URL match, and container fallback.
	aiTarget, _ := url.Parse("https://www.google.com/?udm=50&mstk=m1&mtid=t2")
	tab, ok := matchOpenBrowserTab([]gbTab{
		{ID: 1, URL: "https://www.google.com/?udm=50&mstk=m1", CookieStoreID: "firefox-default"},
	}, LaunchSpec{Harness: "ai-mode", ID: "id1", WebURL: aiTarget.String(), Container: "firefox-container-3"}, aiTarget)
	if !ok || tab.ID != 1 {
		t.Errorf("ai-mode tab fallback match = (%+v, %v)", tab, ok)
	}
	carveTarget, _ := url.Parse("https://example.com/chat/42")
	tab, ok = matchOpenBrowserTab([]gbTab{
		{ID: 5, URL: "https://example.com/chat/42#section"},
	}, LaunchSpec{Harness: "carve", ID: "42", WebURL: carveTarget.String()}, carveTarget)
	if !ok || tab.ID != 5 {
		t.Errorf("carve tab match = (%+v, %v)", tab, ok)
	}

	// lookPathInEnv direct path & missing executable check.
	execFile := filepath.Join(workDir, "mybin")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := lookPathInEnv(execFile, nil); err != nil || got != execFile {
		t.Errorf("lookPathInEnv direct = (%q, %v)", got, err)
	}
	if _, err := lookPathInEnv(filepath.Join(workDir, "nope"), nil); err == nil {
		t.Error("lookPathInEnv missing direct path should fail")
	}
	if got := NewDesktopLauncher(); got == nil || got.homeDir() == "" {
		t.Errorf("NewDesktopLauncher sanity failed")
	}

	// High-entropy ID preservation & Antigravity artifact parent UUID normalization (#102).
	hiEntID := "ses_3EfE8xK9mPqR2vWz7yBn4cJd6h"
	if got := safeSessionID(hiEntID); got != hiEntID {
		t.Fatalf("safeSessionID(%q) = %q, want unredacted ID", hiEntID, got)
	}
	opEnt := buildCatalogEntry(index.SessionMeta{ID: hiEntID, Harness: "opencode", Updated: now}, index.SessionFact{})
	if !strings.HasPrefix(opEnt.shortID, "ses_3EfE8") || strings.Contains(opEnt.shortID, "redacted") {
		t.Fatalf("high-entropy shortID was mangled: got %q", opEnt.shortID)
	}
	eng.cfg.Resume = DefaultResumeResolver
	eng.snap.entries = append(eng.snap.entries, opEnt)
	eng.snap.byKey[opEnt.key] = opEnt
	eng.snap.byID[opEnt.meta.ID] = []*catalogEntry{opEnt}
	if opResp, opCode, opErr := eng.Open(t.Context(), OpenRequest{Harness: "opencode", ID: hiEntID, Target: "auto"}); opErr != nil || opCode != http.StatusOK || opResp.ID != hiEntID {
		t.Fatalf("high-entropy Open failed: code=%d resp=%+v err=%v", opCode, opResp, opErr)
	}
	artID := "artifact-a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f-deja_01_audit"
	wantConv := "a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f"
	if got := NormalizeAntigravityID(artID); got != wantConv {
		t.Errorf("NormalizeAntigravityID(%q) = %q, want %q", artID, got, wantConv)
	}
	agInfo := DefaultOpenResolver("antigravity", artID, "")
	if !strings.Contains(agInfo.WebURL, wantConv) || strings.Contains(agInfo.WebURL, "artifact-") {
		t.Errorf("DefaultOpenResolver antigravity artifact webURL = %q", agInfo.WebURL)
	}
}

func TestLookupGorgeContainerStateSQLiteAndLegacyFallback(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not in PATH")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DEJA_GORGE_LEDGER", "")
	t.Setenv("DEJA_GORGE_STATE_DB", "")

	gorgeDir := filepath.Join(home, ".local", "state", "gorge")
	if err := os.MkdirAll(filepath.Join(gorgeDir, "ledger"), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(gorgeDir, "state.sqlite")
	initSQL := `
CREATE TABLE entities (
    domain TEXT NOT NULL,
    entity_id TEXT NOT NULL,
    site_kind TEXT NOT NULL DEFAULT '',
    canonical_url TEXT NOT NULL DEFAULT '',
    slug TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'active',
    completeness TEXT NOT NULL DEFAULT 'partial',
    completeness_rank INTEGER NOT NULL DEFAULT 2,
    expected_units INTEGER NOT NULL DEFAULT 1,
    ingested_units INTEGER NOT NULL DEFAULT 0,
    priority INTEGER NOT NULL DEFAULT 1,
    source TEXT NOT NULL DEFAULT '',
    source_rank INTEGER NOT NULL DEFAULT 0,
    hop INTEGER NOT NULL DEFAULT 0,
    primary_path TEXT NOT NULL DEFAULT '',
    all_paths_json TEXT NOT NULL DEFAULT '[]',
    site_meta_json TEXT NOT NULL DEFAULT '{}',
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (domain, entity_id)
);
INSERT INTO entities (domain, entity_id, site_meta_json, created_at_ms, updated_at_ms) VALUES
  ('gemini.google.com', 'gem-sqlite-01', '{"account":"alice@gmail.com","cookie_store_id":"firefox-container-11"}', 1000, 2000),
  ('gemini.google.com', 'gem-sqlite-02', '{"account":"bob@gmail.com","cookie_store_id":"firefox-container-12"}', 1000, 1900),
  ('ai-mode.google.com', 'aim-sqlite-01', '{"account":"bob@gmail.com","source":"aimode_rpc"}', 1000, 2100),
  ('gemini.google.com', 'gem-malformed', '{not-valid-json', 1000, 1500),
  ('reddit.com', 'ignored-domain', '{"account":"mallory@gmail.com","cookie_store_id":"firefox-container-99"}', 1000, 3000);
`
	cmd := exec.CommandContext(t.Context(), sqliteBin, dbPath, initSQL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed state.sqlite: %v\n%s", err, out)
	}

	// 1. Default ~/.local/state/gorge/state.sqlite (without legacy JSON) resolves both direct Gemini chat_id
	// and AI Mode chat_id cross-joined via account!
	gemCRV := filepath.Join(home, "gem-sqlite-01.crv")
	if err := os.WriteFile(gemCRV, []byte("---yaml\nid: \"gemini:gem-sqlite-01\"\nchat_id: \"gem-sqlite-01\"\ncanonical_url: \"https://gemini.google.com/app/gem-sqlite-01\"\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if u, c := ResolveWebSession("gemini-web", "gem-sqlite-01", gemCRV); u != "https://gemini.google.com/app/gem-sqlite-01" || c != "firefox-container-11" {
		t.Fatalf("ResolveWebSession from state.sqlite = (%q, %q), want container firefox-container-11", u, c)
	}

	aiCRV := filepath.Join(home, "aim-sqlite-01.crv")
	aiURL := "https://www.google.com/search?udm=50&mstk=abc"
	if err := os.WriteFile(aiCRV, []byte("---yaml\nid: \"ai-mode:aim-sqlite-01\"\ncanonical_url: \""+aiURL+"\"\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if u, c := ResolveWebSession("ai-mode", "ai-mode:aim-sqlite-01", aiCRV); u != aiURL || c != "firefox-container-12" {
		t.Fatalf("ResolveWebSession ai-mode account cross-join from state.sqlite = (%q, %q), want firefox-container-12", u, c)
	}
	if got := lookupGorgeContainer("ignored-domain", "mallory@gmail.com"); got != "" {
		t.Fatalf("unexpectedly matched non-Gemini/AI-Mode domain from state.sqlite: %q", got)
	}

	// 2. Legacy JSON fallback works when chat is absent from state.sqlite (or when state.sqlite is absent).
	legacyJSONPath := filepath.Join(gorgeDir, "ledger", "gemini.google.com.json")
	if err := os.WriteFile(legacyJSONPath, []byte(`{"legacy-only-chat":{"account":"legacy@gmail.com","cookie_store_id":"firefox-container-4"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := lookupGorgeContainer("legacy-only-chat", ""); got != "firefox-container-4" {
		t.Fatalf("fallback to legacy JSON when missing in state.sqlite = %q, want firefox-container-4", got)
	}

	// Point DEJA_GORGE_STATE_DB at a missing path and verify legacy JSON still resolves cleanly.
	t.Setenv("DEJA_GORGE_STATE_DB", filepath.Join(home, "missing-state.sqlite"))
	if got := lookupGorgeContainer("", "legacy@gmail.com"); got != "firefox-container-4" {
		t.Fatalf("fallback to legacy JSON when state.sqlite absent = %q, want firefox-container-4", got)
	}
}

func TestDesktopLauncherSpawnViaHerdrUDSProtocolAndFallbacks(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "deja-h-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		entries, _ := os.ReadDir(sockDir)
		for _, e := range entries {
			_ = os.Remove(filepath.Join(sockDir, e.Name()))
		}
		_ = os.Remove(sockDir)
	})
	sockPath := filepath.Join(sockDir, "herdr.sock")

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	defer func() { _ = ln.Close() }()

	home := t.TempDir()
	workDir := filepath.Join(home, "Projects", "deja-vu")
	subWorkDir := filepath.Join(workDir, "internal", "serve")
	if err := os.MkdirAll(subWorkDir, 0o755); err != nil {
		t.Fatal(err)
	}

	type rpcLog struct {
		Method string
		Params map[string]any
	}
	var (
		mu             sync.Mutex
		calls          []rpcLog
		busyLeft       int
		startFail      bool
		renamePending  int
		agentListItems []map[string]any
	)

	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				line, rerr := bufio.NewReader(c).ReadBytes('\n')
				if rerr != nil {
					return
				}
				var req struct {
					ID     string         `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if json.Unmarshal(line, &req) != nil {
					return
				}

				mu.Lock()
				calls = append(calls, rpcLog{Method: req.Method, Params: req.Params})
				var resp map[string]any
				switch req.Method {
				case "agent.list":
					resp = map[string]any{
						"id":     req.ID,
						"result": map[string]any{"agents": agentListItems},
					}
				case "tab.create":
					ws, _ := req.Params["workspace_id"].(string)
					if ws == "" {
						ws = "w-inbox"
					}
					resp = map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"tab":       map[string]any{"tab_id": "tab-42", "workspace_id": ws},
							"root_pane": map[string]any{"pane_id": ws + ":p9"},
						},
					}
				case "agent.start":
					switch {
					case busyLeft > 0:
						busyLeft--
						resp = map[string]any{
							"id":    req.ID,
							"error": map[string]any{"code": "agent_pane_busy", "message": "shell initializing"},
						}
					case startFail:
						resp = map[string]any{
							"id":    req.ID,
							"error": map[string]any{"code": "agent_spawn_failed", "message": "binary failed"},
						}
					default:
						resp = map[string]any{
							"id":     req.ID,
							"result": map[string]any{"ok": true},
						}
					}
				case "agent.rename":
					if renamePending > 0 {
						renamePending--
						resp = map[string]any{
							"id":    req.ID,
							"error": map[string]any{"code": "agent_launch_pending", "message": "pending"},
						}
					} else {
						resp = map[string]any{
							"id":     req.ID,
							"result": map[string]any{"ok": true},
						}
					}
				case "tab.close":
					resp = map[string]any{
						"id":     req.ID,
						"result": map[string]any{"ok": true},
					}
				default:
					resp = map[string]any{
						"id":    req.ID,
						"error": map[string]any{"code": "method_not_found", "message": req.Method},
					}
				}
				mu.Unlock()

				b, _ := json.Marshal(resp)
				_, _ = c.Write(append(b, '\n'))
			}(conn)
		}
	}()

	var stSpawns int
	envVars := []string{"HOME=" + home, "PATH=/usr/bin"}
	launcher := &DesktopLauncher{
		lookPath: func(bin string, _ []string) (string, error) { return "/usr/bin/" + bin, nil },
		startCmd: func(_ *exec.Cmd) (int, error) {
			stSpawns++
			return 5555, nil
		},
		environ:     func() []string { return envVars },
		homeDir:     func() string { return home },
		herdrSocket: func() string { return sockPath },
		goos:        "linux",
	}

	baseSpec := LaunchSpec{
		Harness:   "gemini-web",
		ID:        "c004c51d4d39d62b",
		ShortID:   "c004c51d",
		Target:    "transmute",
		Launcher:  "auto",
		WorkDir:   workDir,
		Argv:      []string{"agy", "-i", "seed-text"},
		AgentKind: "agy",
		AgentArgs: []string{"-i", "seed-text"},
		Title:     "deja: gemini-web c004c51d -> agy",
		SpinePath: "/tmp/spine.md",
	}

	// 1. Happy path: CWD workspace affinity + tab.create WITHOUT label + agent_pane_busy retry + 6-attempt agent.rename(nil) + pane-unique temp name.
	if herdrAgentStartIOTimeout <= 15*time.Second {
		t.Fatalf("herdrAgentStartIOTimeout = %v, must exceed 15000ms server timeout_ms (want 20s)", herdrAgentStartIOTimeout)
	}
	n1 := buildHerdrTempAgentName("w5:p9", "c004c51d", "c004c51d4d39d62b")
	n2 := buildHerdrTempAgentName("w5:p10", "c004c51d", "c004c51d4d39d62b")
	if n1 == n2 || !strings.Contains(n1, "w5-p9") || len(n1) > 32 {
		t.Fatalf("concurrent fork temp names collided or missing pane slug: n1=%q n2=%q", n1, n2)
	}

	mu.Lock()
	calls = nil
	busyLeft = 2
	renamePending = 6
	startFail = false
	agentListItems = []map[string]any{
		{"agent": "agy", "pane_id": "w5:p1", "workspace_id": "w5", "cwd": subWorkDir},
	}
	mu.Unlock()

	resp, err := launcher.Launch(t.Context(), baseSpec)
	if err != nil {
		t.Fatalf("spawnViaHerdr happy path failed: %v", err)
	}
	if stSpawns != 0 {
		t.Fatalf("expected 0 st spawns when Herdr UDS succeeds, got %d", stSpawns)
	}
	if !resp.OK || resp.Action != "transmuted" || resp.Target != "herdr" || resp.PaneID != "w5:p9" || resp.TabID != "tab-42" || resp.WorkspaceID != "w5" || resp.SpinePath != "/tmp/spine.md" {
		t.Fatalf("unexpected Herdr OpenResponse: %+v", resp)
	}

	mu.Lock()
	gotCalls := slices.Clone(calls)
	mu.Unlock()

	var sawTabCreate, sawAgentStart, sawAgentRename bool
	startAttempts := 0
	renameAttempts := 0
	for _, c := range gotCalls {
		switch c.Method {
		case "tab.create":
			sawTabCreate = true
			if _, hasLabel := c.Params["label"]; hasLabel {
				t.Errorf("herdr-fork C3 #2 violation: tab.create must NOT set label, got %+v", c.Params)
			}
			if c.Params["cwd"] != workDir || c.Params["workspace_id"] != "w5" || c.Params["focus"] != true {
				t.Errorf("unexpected tab.create params: %+v", c.Params)
			}
		case "agent.start":
			sawAgentStart = true
			startAttempts++
			if c.Params["kind"] != "agy" || c.Params["pane_id"] != "w5:p9" {
				t.Errorf("unexpected agent.start params: %+v", c.Params)
			}
			name, _ := c.Params["name"].(string)
			if !strings.HasPrefix(name, "tm-w5-p9-") {
				t.Errorf("agent.start transient name = %q, want tm-w5-p9-* prefix", name)
			}
		case "agent.rename":
			sawAgentRename = true
			renameAttempts++
			if c.Params["target"] != "w5:p9" {
				t.Errorf("agent.rename target = %v, want w5:p9", c.Params["target"])
			}
			if val, exists := c.Params["name"]; !exists || val != nil {
				t.Errorf("herdr-fork C3 #2 violation: agent.rename must pass name:nil, got exists=%v val=%v", exists, val)
			}
		}
	}
	if !sawTabCreate || !sawAgentStart || !sawAgentRename || startAttempts != 3 || renameAttempts != 7 {
		t.Fatalf("expected tab.create + 3 agent.start attempts + 7 agent.rename attempts, got start=%d rename=%d calls=%+v", startAttempts, renameAttempts, gotCalls)
	}

	// 2. HERDR_WORKSPACE_ID env fallback when no CWD match exists.
	mu.Lock()
	calls = nil
	busyLeft = 0
	renamePending = 0
	agentListItems = nil
	mu.Unlock()
	envVars = []string{"HOME=" + home, "PATH=/usr/bin", "HERDR_WORKSPACE_ID=w-from-env"}
	respEnv, err := launcher.Launch(t.Context(), baseSpec)
	if err != nil || respEnv.WorkspaceID != "w-from-env" || respEnv.PaneID != "w-from-env:p9" {
		t.Fatalf("HERDR_WORKSPACE_ID fallback resp=%+v err=%v", respEnv, err)
	}

	// 3. Orphan tab cleanup (tab.close) when agent.start fails:
	//    - Launcher: "auto" closes tab-42 AND falls back to st!
	//    - Launcher: "herdr" closes tab-42 AND returns error without spawning st!
	mu.Lock()
	calls = nil
	startFail = true
	mu.Unlock()

	autoFallbackResp, err := launcher.Launch(t.Context(), baseSpec)
	if err != nil || stSpawns != 1 || autoFallbackResp.Target != "transmute" {
		t.Fatalf("auto fallback on agent.start failure: stSpawns=%d resp=%+v err=%v", stSpawns, autoFallbackResp, err)
	}
	mu.Lock()
	closedAuto := false
	for _, c := range calls {
		if c.Method == "tab.close" && c.Params["tab_id"] == "tab-42" {
			closedAuto = true
		}
	}
	calls = nil
	mu.Unlock()
	if !closedAuto {
		t.Fatal("herdr-fork C3 #1 violation: orphan tab was NOT closed via tab.close after agent.start failure (auto)")
	}

	explicitHerdrSpec := baseSpec
	explicitHerdrSpec.Launcher = "herdr"
	if _, err := launcher.Launch(t.Context(), explicitHerdrSpec); err == nil {
		t.Fatal("explicit Launcher=herdr succeeded despite agent.start failure, want error")
	}
	if stSpawns != 1 {
		t.Fatalf("explicit Launcher=herdr spawned st on failure (stSpawns=%d, want 1)", stSpawns)
	}
	mu.Lock()
	closedExplicit := false
	for _, c := range calls {
		if c.Method == "tab.close" && c.Params["tab_id"] == "tab-42" {
			closedExplicit = true
		}
	}
	calls = nil
	startFail = false
	mu.Unlock()
	if !closedExplicit {
		t.Fatal("herdr-fork C3 #1 violation: orphan tab was NOT closed via tab.close after agent.start failure (herdr)")
	}

	// 4. Launcher: "terminal" bypasses Herdr UDS completely and spawns st directly.
	termSpec := baseSpec
	termSpec.Launcher = "terminal"
	termResp, err := launcher.Launch(t.Context(), termSpec)
	if err != nil || stSpawns != 2 || termResp.Target != "transmute" {
		t.Fatalf("Launcher=terminal expected st spawn: stSpawns=%d resp=%+v err=%v", stSpawns, termResp, err)
	}
	mu.Lock()
	if len(calls) != 0 {
		t.Errorf("Launcher=terminal unexpectedly contacted Herdr UDS: %+v", calls)
	}
	mu.Unlock()

	// 5. Explicit Launcher: "herdr" when socket unavailable or target unsupported returns error without st spawn.
	noKindSpec := explicitHerdrSpec
	noKindSpec.AgentKind = ""
	if _, err := launcher.Launch(t.Context(), noKindSpec); err == nil || stSpawns != 2 {
		t.Fatalf("Launcher=herdr with empty AgentKind = %v (stSpawns=%d), want error and no st spawn", err, stSpawns)
	}
	launcher.herdrSocket = func() string { return "" }
	if _, err := launcher.Launch(t.Context(), explicitHerdrSpec); err == nil || stSpawns != 2 {
		t.Fatalf("Launcher=herdr without socket = %v (stSpawns=%d), want error and no st spawn", err, stSpawns)
	}
}
