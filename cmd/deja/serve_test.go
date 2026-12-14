package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/serve"
)

func doServeTestReq(t *testing.T, client *http.Client, method, reqURL string, headers map[string]string, hostOverride string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, reqURL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext(%s %s): %v", method, reqURL, err)
	}
	if hostOverride != "" {
		req.Host = hostOverride
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do(%s %s): %v", method, reqURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll(%s %s): %v", method, reqURL, err)
	}
	return resp.StatusCode, resp.Header.Clone(), body
}

func TestParseServeFlags(t *testing.T) {
	opts, err := parseServeFlags(nil)
	if err != nil {
		t.Fatalf("parseServeFlags(nil): %v", err)
	}
	if opts.addr != defaultServeAddr || opts.noOpen || opts.readOnly || opts.topicsDirSet {
		t.Fatalf("default opts = %+v", opts)
	}

	opts, err = parseServeFlags([]string{"--addr", "127.0.0.1:0", "--no-open", "--read-only", "--topics-dir", "/tmp/topics"})
	if err != nil {
		t.Fatalf("parseServeFlags full: %v", err)
	}
	if opts.addr != "127.0.0.1:0" || !opts.noOpen || !opts.readOnly || !opts.topicsDirSet || opts.topicsDir != "/tmp/topics" {
		t.Fatalf("parsed opts = %+v", opts)
	}

	opts, err = parseServeFlags([]string{"--addr=localhost:18071", "--topics-dir=off"})
	if err != nil {
		t.Fatalf("parseServeFlags equals: %v", err)
	}
	if opts.addr != "localhost:18071" || !opts.topicsDirSet || opts.topicsDir != "off" {
		t.Fatalf("equals opts = %+v", opts)
	}

	badCases := []struct {
		name string
		args []string
		want string
	}{
		{"missing addr", []string{"--addr"}, "--addr requires a listen address"},
		{"flag after addr", []string{"--addr", "--no-open"}, "--addr requires a listen address"},
		{"empty addr equals", []string{"--addr="}, "--addr requires a listen address"},
		{"blank addr arg", []string{"--addr", "   "}, "--addr requires a listen address"},
		{"missing topics-dir", []string{"--topics-dir"}, "--topics-dir needs a path"},
		{"flag after topics-dir", []string{"--topics-dir", "--read-only"}, "--topics-dir needs a path"},
		{"near miss addr", []string{"--adr", "127.0.0.1:8071"}, "did you mean --addr?"},
		{"near miss read-only", []string{"--readonly"}, "did you mean --read-only?"},
		{"near miss no-open", []string{"--noopen"}, "did you mean --no-open?"},
		{"near miss topics-dir", []string{"--topic-dir", "/tmp"}, "did you mean --topics-dir?"},
		{"unknown flag", []string{"--bogus"}, `serve: unknown flag "--bogus"`},
		{"unexpected arg", []string{"apinet"}, `serve: unexpected argument "apinet"`},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, perr := parseServeFlags(tc.args)
			if perr == nil || !strings.Contains(perr.Error(), tc.want) {
				t.Fatalf("parseServeFlags(%v) = %v, want %q", tc.args, perr, tc.want)
			}
		})
	}
}

func TestValidateServeBind(t *testing.T) {
	for _, okAddr := range []string{"127.0.0.1:8071", "127.0.0.1:0", "localhost:8071", "[::1]:8071"} {
		if err := validateServeBind(okAddr, ""); err != nil {
			t.Errorf("validateServeBind(%q, empty) failed: %v", okAddr, err)
		}
	}
	if err := validateServeBind("0.0.0.0:8071", "tok-"+"12345"); err != nil {
		t.Errorf("validateServeBind(0.0.0.0:8071, token) failed: %v", err)
	}

	for _, bad := range []struct {
		addr string
		want string
	}{
		{"0.0.0.0:8071", "DEJA_SERVE_TOKEN"},
		{":8071", "DEJA_SERVE_TOKEN"},
		{"192.168.1.50:8071", "DEJA_SERVE_TOKEN"},
		{"127.0.0.1", "invalid --addr"},
		{"127.0.0.1:", "invalid --addr"},
		{"127.0.0.1:99999", "invalid --addr port"},
		{"127.0.0.1:notaport", "invalid --addr port"},
	} {
		if err := validateServeBind(bad.addr, ""); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("validateServeBind(%q) = %v, want %q", bad.addr, err, bad.want)
		}
	}
}

func TestResolveTopicsDirAndFacetsConfig(t *testing.T) {
	hermeticEnv(t)
	home := os.Getenv("HOME")
	t.Setenv(envTopicsDir, "")
	if got := resolveTopicsDir("", false); got != "" {
		t.Fatalf("empty env topics dir = %q, want empty", got)
	}

	beanpTopics := filepath.Join(home, "Projects", "beanp", "wiki", "topics")
	if err := os.MkdirAll(beanpTopics, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv(envTopicsDir); err != nil {
		t.Fatal(err)
	}
	if got := resolveTopicsDir("", false); got != beanpTopics {
		t.Fatalf("auto-discovered topics dir = %q, want %q", got, beanpTopics)
	}
	// Fallback to USERPROFILE when HOME is empty, and empty when both are empty.
	t.Setenv("HOME", "")
	if got := resolveTopicsDir("", false); got != beanpTopics {
		t.Fatalf("USERPROFILE fallback topics dir = %q, want %q", got, beanpTopics)
	}
	t.Setenv("USERPROFILE", "")
	if got := resolveTopicsDir("", false); got != "" {
		t.Fatalf("no-home topics dir = %q, want empty", got)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	if got := resolveTopicsDir("off", true); got != "" {
		t.Fatalf("disabled flag topics dir = %q, want empty", got)
	}
	if got := resolveTopicsDir("", true); got != "" {
		t.Fatalf("empty flag topics dir = %q, want empty", got)
	}

	customDir := filepath.Join(t.TempDir(), "custom-topics")
	t.Setenv(envTopicsDir, customDir)
	if got := resolveTopicsDir("", false); got != customDir {
		t.Fatalf("env topics dir = %q, want %q", got, customDir)
	}
	if got := resolveTopicsDir("/explicit/topics", true); got != "/explicit/topics" {
		t.Fatalf("explicit flag should beat env, got %q", got)
	}

	if got := resolveFacetsConfig(); got != "" {
		t.Fatalf("default facets config = %q, want empty", got)
	}
	cfgFile := filepath.Join(home, ".config", "deja", "facets.json")
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveFacetsConfig(); got != cfgFile {
		t.Fatalf("xdg facets config = %q, want %q", got, cfgFile)
	}
	explicitFacets := filepath.Join(t.TempDir(), "my-facets.json")
	t.Setenv(envFacetsFile, explicitFacets)
	if got := resolveFacetsConfig(); got != explicitFacets {
		t.Fatalf("env facets config = %q, want %q", got, explicitFacets)
	}
}

func TestResolveTopicsDirMultiDirAndSiblingDiscovery(t *testing.T) {
	hermeticEnv(t)
	home := os.Getenv("HOME")
	if err := os.Unsetenv(envTopicsDir); err != nil {
		t.Fatal(err)
	}

	beanpTopics := filepath.Join(home, "Projects", "beanp", "wiki", "topics")
	apinetTopics := filepath.Join(home, "Projects", "apinet-ops", "wiki", "topics")
	phasmaTopics := filepath.Join(home, "Projects", "phasma-infra", "wiki", "topics")
	hiddenTopics := filepath.Join(home, "Projects", ".deja-wt", "wiki", "topics")
	for _, d := range []string{beanpTopics, apinetTopics, phasmaTopics, hiddenTopics} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Symlinked sibling under ~/Projects must be deduplicated via EvalSymlinks / os.SameFile.
	_ = os.Symlink(filepath.Join(home, "Projects", "apinet-ops"), filepath.Join(home, "Projects", "apinet-link"))

	sep := string(os.PathListSeparator)
	wantAuto := strings.Join([]string{beanpTopics, apinetTopics, phasmaTopics}, sep)
	if got := resolveTopicsDir("", false); got != wantAuto {
		t.Fatalf("auto-discovered multi topics dir = %q, want %q", got, wantAuto)
	}

	// Explicit multi-dir env and --topics-dir flag preserve order, skip disabled/empty entries, and deduplicate.
	rawExplicit := strings.Join([]string{" " + phasmaTopics + " ", "", "off", apinetTopics, phasmaTopics}, sep)
	wantExplicit := phasmaTopics + sep + apinetTopics
	t.Setenv(envTopicsDir, rawExplicit)
	if got := resolveTopicsDir("", false); got != wantExplicit {
		t.Fatalf("multi-dir DEJA_TOPICS_DIR = %q, want %q", got, wantExplicit)
	}
	if got := resolveTopicsDir(rawExplicit, true); got != wantExplicit {
		t.Fatalf("multi-dir --topics-dir = %q, want %q", got, wantExplicit)
	}
	if got := resolveTopicsDir("off"+sep+"", true); got != "" {
		t.Fatalf("disabled multi-dir --topics-dir = %q, want empty", got)
	}
}

func TestResolveTopicsDirUserConfigPriority(t *testing.T) {
	tmp := hermeticEnv(t)
	home := os.Getenv("HOME")
	unsetTestEnv(t, envTopicsDir, envUmbrellaRoots)

	autoTopics := filepath.Join(home, "Projects", "beanp", "wiki", "topics")
	cfgDir1 := filepath.Join(tmp, "cfg-topics-1")
	cfgDir2 := filepath.Join(tmp, "cfg-topics-2")
	envDir := filepath.Join(tmp, "env-topics")
	flagDir := filepath.Join(tmp, "flag-topics")
	umbBase := filepath.Join(tmp, "custom-umbrella")
	umbTopics := filepath.Join(umbBase, "apinet-ops", "wiki", "topics")
	for _, d := range []string{autoTopics, cfgDir1, cfgDir2, envDir, flagDir, umbTopics} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	sep := string(os.PathListSeparator)
	cfgPath := filepath.Join(tmp, "config.toml")
	cfgSrc := "[topics]\nroots = [" +
		`"` + filepath.ToSlash(cfgDir1) + `", ` +
		`"` + filepath.ToSlash(cfgDir2) + `"]` + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_CONFIG_FILE", cfgPath)

	// 1. [topics] roots beats auto-discovery when DEJA_TOPICS_DIR and --topics-dir are unset.
	wantCfg := filepath.ToSlash(cfgDir1) + sep + filepath.ToSlash(cfgDir2)
	if got := resolveTopicsDir("", false); got != wantCfg {
		t.Fatalf("resolveTopicsDir([topics] roots) = %q, want %q", got, wantCfg)
	}

	// 2. DEJA_TOPICS_DIR env beats [topics] roots (including explicit disable "off").
	t.Setenv(envTopicsDir, envDir)
	if got := resolveTopicsDir("", false); got != envDir {
		t.Fatalf("resolveTopicsDir(env > config) = %q, want %q", got, envDir)
	}
	t.Setenv(envTopicsDir, "off")
	if got := resolveTopicsDir("", false); got != "" {
		t.Fatalf("resolveTopicsDir(DEJA_TOPICS_DIR=off) = %q, want empty", got)
	}

	// 3. --topics-dir flag beats DEJA_TOPICS_DIR and [topics] roots.
	if got := resolveTopicsDir(flagDir, true); got != flagDir {
		t.Fatalf("resolveTopicsDir(flag > env > config) = %q, want %q", got, flagDir)
	}
	if got := resolveTopicsDir("off", true); got != "" {
		t.Fatalf("resolveTopicsDir(--topics-dir=off) = %q, want empty", got)
	}

	// 4. Omitting [topics] roots falls back to [workspace] umbrella_roots + ~/Projects auto-discovery.
	if err := os.Unsetenv(envTopicsDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[workspace]\numbrella_roots = [\""+filepath.ToSlash(umbBase)+"\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantUmbAuto := umbTopics + sep + autoTopics
	if got := resolveTopicsDir("", false); got != wantUmbAuto {
		t.Fatalf("resolveTopicsDir(umbrella + auto) = %q, want %q", got, wantUmbAuto)
	}
}

func TestServeResumeResolver(t *testing.T) {
	hermeticEnv(t)
	workDir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cli, web := serveResumeResolver("antigravity", "83f04dd3-793a-4252-8991-8b596ac67a46", "")
	if cli != "agy --conversation 83f04dd3-793a-4252-8991-8b596ac67a46" &&
		cli != "wrapthrone agy --conversation 83f04dd3-793a-4252-8991-8b596ac67a46" {
		t.Errorf("antigravity cli = %q", cli)
	}
	if web != "https://127.0.0.1:41997/?cascadeId=83f04dd3-793a-4252-8991-8b596ac67a46" {
		t.Errorf("antigravity web = %q", web)
	}
	info := serveOpenResolver("antigravity", "83f04dd3-793a-4252-8991-8b596ac67a46", "")
	if info.OpenKind != "terminal" || info.OpenLabel != "st · agy" || !strings.HasPrefix(info.TermURI, "term://") {
		t.Errorf("antigravity open info = %+v", info)
	}

	// Web/Carve harnesses resolve to browser OpenInfo.
	gemInfo := serveOpenResolver("gemini-web", "002dde103f4dc54a", "")
	if gemInfo.OpenKind != "browser" || gemInfo.WebURL != "https://gemini.google.com/app/002dde103f4dc54a" || !strings.Contains(gemInfo.ResumeCmd, "https://gemini.google.com/app/002dde103f4dc54a") {
		t.Errorf("gemini-web open info = %+v", gemInfo)
	}
	aiCRV := filepath.Join(t.TempDir(), "ai.crv")
	if err := os.WriteFile(aiCRV, []byte("---yaml\ncanonical_url: \"https://www.google.com/?udm=50&q=hello%20world\"\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	aiInfo := serveOpenResolver("ai-mode", "002c4ee901eeb9a6", aiCRV)
	if aiInfo.OpenKind != "browser" || aiInfo.WebURL != "https://www.google.com/?udm=50&q=hello%20world" {
		t.Errorf("ai-mode open info = %+v", aiInfo)
	}
	dsInfo := serveOpenResolver("deepseek", "session-a20697e2-1e66-453a-a946-2b0a9a2b173d", "")
	if dsInfo.OpenKind != "browser" || dsInfo.OpenLabel != "Firefox · dsh" || dsInfo.WebURL != "http://127.0.0.1:3080/?session=a20697e2-1e66-453a-a946-2b0a9a2b173d" || !strings.Contains(dsInfo.ResumeCmd, "http://127.0.0.1:3080/?session=a20697e2-1e66-453a-a946-2b0a9a2b173d") {
		t.Errorf("deepseek default open info = %+v", dsInfo)
	}
	t.Setenv("DEJA_DSH_URL", "http://127.0.0.1:13080/")
	dsCustom := serveOpenResolver("deepseek", "ds-1234", "")
	if dsCustom.OpenKind != "browser" || dsCustom.OpenLabel != "Firefox · dsh" || dsCustom.WebURL != "http://127.0.0.1:13080/?session=ds-1234" {
		t.Errorf("deepseek custom DEJA_DSH_URL open info = %+v", dsCustom)
	}
	t.Setenv("DEJA_DSH_URL", "off")
	dsDisabled := serveOpenResolver("deepseek", "ds-1234", "")
	if dsDisabled.OpenKind != "" || !strings.Contains(dsDisabled.ResumeCmd, "deja show") {
		t.Errorf("deepseek disabled DEJA_DSH_URL open info = %+v", dsDisabled)
	}
	t.Setenv("DEJA_DSH_URL", "")

	for _, badID := range []string{"", "bad;id", "x\"><script>", "-flag"} {
		if badCLI, badWeb := serveResumeResolver("antigravity", badID, ""); badCLI != "" || badWeb != "" {
			t.Errorf("unsafe id %q was accepted: cli=%q web=%q", badID, badCLI, badWeb)
		}
	}

	cases := []struct {
		harness string
		id      string
		path    string
		wantSub string
	}{
		{"claude", "01a00feb", workDir, "claude --resume 01a00feb"},
		{"claude", "01a00feb", "/nonexistent/01a00feb.jsonl", "claude --resume 01a00feb"},
		{"claude", "01a00feb", "/nonexistent/history.jsonl", "deja show 01a00feb"},
		{"codex", "01a00feb", workDir, "codex resume 01a00feb"},
		{"opencode", "ses_1234", workDir, "opencode -s ses_1234"},
		{"gemini", "gem-1234", workDir, "gemini --resume gem-1234"},
		{"cursor", "cur-1234", workDir, "cursor-agent --resume cur-1234"},
		{"cursor", "cur-5678", "/gone/cur-5678.jsonl", "cursor-agent --resume cur-5678"},
		{"cursor", "cur-noext", "/gone/cur-noext", "deja show cur-noex"},
		{"qwen", "qwn-1234", workDir, "qwen -r qwn-1234"},
		{"gigacode", "gig-1234", workDir, "gigacode -r gig-1234"},
		{"kimi", "kim-1234", workDir, "kimi --session kim-1234"},
		{"codebuddy", "cbd-1234", workDir, "codebuddy -c -r cbd-1234"},
		{"clawcode", "clw-1234", workDir, "claw --resume clw-1234"},
		{"crush", "11111111-2222-3333-4444-555555555555", workDir, "crush --session 11111111-2222-3333-4444-555555555555"},
		{"crush", "not-a-uuid", workDir, "deja show not-a-uu"},
		{"hermes", "hrm-1234", "", "hermes --resume hrm-1234"},
		{"zed", "zed-1234", "", "deja show zed-1234"},
	}
	for _, tc := range cases {
		gotCLI, gotWeb := serveResumeResolver(tc.harness, tc.id, tc.path)
		if !strings.Contains(gotCLI, tc.wantSub) {
			t.Errorf("serveResumeResolver(%q, %q, %q) cli = %q, want substring %q",
				tc.harness, tc.id, tc.path, gotCLI, tc.wantSub)
		}
		if gotWeb != "" {
			t.Errorf("serveResumeResolver(%q) web = %q, want empty", tc.harness, gotWeb)
		}
	}
}

func TestServeListenURLAndBanner(t *testing.T) {
	if got := serveListenURL("127.0.0.1:54321", "127.0.0.1:0"); got != "http://127.0.0.1:54321" {
		t.Errorf("serveListenURL ephemeral = %q", got)
	}
	if got := serveListenURL("127.0.0.1:8071", "localhost:8071"); got != "http://localhost:8071" {
		t.Errorf("serveListenURL localhost = %q", got)
	}
	if got := serveListenURL("0.0.0.0:8071", "0.0.0.0:8071"); got != "http://127.0.0.1:8071" {
		t.Errorf("serveListenURL wildcard = %q", got)
	}
	if got := serveListenURL("not-host-port", "127.0.0.1:8071"); got != "http://not-host-port" {
		t.Errorf("serveListenURL malformed = %q", got)
	}
	if got := formatServeBanner(1, "http://127.0.0.1:8071"); got != "deja: serving 1 session at http://127.0.0.1:8071 (ctrl+c to stop)\n" {
		t.Errorf("banner(1) = %q", got)
	}
	if got := formatServeBanner(42, "http://127.0.0.1:8071"); got != "deja: serving 42 sessions at http://127.0.0.1:8071 (ctrl+c to stop)\n" {
		t.Errorf("banner(42) = %q", got)
	}
}

func TestServeCommandEphemeralE2EAndReadOnly(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := os.Getenv("DEJA_INDEX_DIR")
	claudeDir := filepath.Join(tmp, "claude", "-work-apinet")
	writeClaudeFixture(t, filepath.Join(claudeDir, "s1.jsonl"), "s1", []string{
		`{"type":"user","sessionId":"s1","cwd":"/work/apinet","timestamp":"2026-11-25T10:00:00Z","message":{"role":"user","content":"fix apinet relay retry loop"}}`,
		`{"type":"assistant","sessionId":"s1","cwd":"/work/apinet","timestamp":"2026-11-25T10:01:00Z","message":{"role":"assistant","content":"updated relay retry backoff in apinet"}}`,
	})
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	topicsDir := filepath.Join(tmp, "topics")
	if err := os.MkdirAll(topicsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	topicCard := "# TOPIC: apinet\nTopic: apinet\nDomain: infra\nUpdated: 2026-11-20T00:00:00Z\n\n## 1. Context (C1)\nAPI gateway relay.\n\n## 3. Constraints & Non-Negotiable Invariants (C3)\n- Never guess schema columns.\n\n## 4. Connections & Canonical Pointers (C4)\n- Projects/apinet\n"
	if err := os.WriteFile(filepath.Join(topicsDir, "apinet.md"), []byte(topicCard), 0o600); err != nil {
		t.Fatal(err)
	}
	cardAt := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(filepath.Join(topicsDir, "apinet.md"), cardAt, cardAt)

	manifestPath := filepath.Join(dir, "manifest.gob")
	beforeInfo, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatalf("stat manifest before: %v", err)
	}
	writeClaudeFixture(t, filepath.Join(claudeDir, "s2.jsonl"), "s2", []string{
		`{"type":"user","sessionId":"s2","cwd":"/work/apinet","timestamp":"2026-11-26T10:00:00Z","message":{"role":"user","content":"unindexed session during read-only"}}`,
	})

	stopCh := make(chan struct{})
	listenCh := make(chan string, 1)
	errCh := make(chan error, 1)
	var out bytes.Buffer
	origLauncher := serveLauncher
	mockL := &fakeResumeLauncher{resp: serve.OpenResponse{OK: true, Action: "spawned", Target: "terminal", Label: "opened in st"}}
	serveLauncher = mockL
	t.Cleanup(func() { serveLauncher = origLauncher })
	go func() {
		errCh <- serveUntil(dir, []string{"--addr", "127.0.0.1:0", "--no-open", "--read-only", "--topics-dir", topicsDir}, &out, stopCh, func(u string) {
			listenCh <- u
		})
	}()

	var baseURL string
	select {
	case baseURL = <-listenCh:
	case serveErr := <-errCh:
		t.Fatalf("serveUntil exited early: %v", serveErr)
	case <-time.After(5 * time.Second):
		close(stopCh)
		t.Fatal("timed out waiting for serve listener")
	}

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}

	status, hdrs, rootBody := doServeTestReq(t, client, http.MethodGet, baseURL+"/", nil, "")
	if status != http.StatusOK || !strings.Contains(strings.ToLower(string(rootBody)), "<!doctype html>") {
		t.Fatalf("GET / status=%d body=%q", status, string(rootBody))
	}
	if csp := hdrs.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("GET / missing expected CSP header: %q", csp)
	}

	metaStatus, _, metaBody := doServeTestReq(t, client, http.MethodGet, baseURL+"/api/meta", nil, "")
	if metaStatus != http.StatusOK {
		t.Fatalf("GET /api/meta status=%d", metaStatus)
	}
	var meta serve.MetaResponse
	if err := json.Unmarshal(metaBody, &meta); err != nil {
		t.Fatalf("decode /api/meta: %v (%s)", err, string(metaBody))
	}
	if !meta.ReadOnly || meta.TotalSessions != 1 {
		t.Errorf("unexpected meta = %+v", meta)
	}

	searchStatus, _, searchBody := doServeTestReq(t, client, http.MethodGet, baseURL+"/api/search?q=apinet", nil, "")
	if searchStatus != http.StatusOK {
		t.Fatalf("GET /api/search status=%d body=%q", searchStatus, string(searchBody))
	}
	var searchResp serve.SearchResponse
	if err := json.Unmarshal(searchBody, &searchResp); err != nil {
		t.Fatalf("decode /api/search JSON: %v (%s)", err, string(searchBody))
	}
	if len(searchResp.Episodes) != 1 || searchResp.Episodes[0].ID != "s1" {
		t.Fatalf("expected 1 episode s1, got %+v", searchResp.Episodes)
	}
	if !strings.Contains(searchResp.Episodes[0].ResumeCmd, "claude --resume s1") {
		t.Errorf("episode ResumeCmd = %q, want claude --resume s1", searchResp.Episodes[0].ResumeCmd)
	}
	if searchResp.Topic == nil || searchResp.Topic.Slug != "apinet" || searchResp.Topic.DriftCount != 1 {
		t.Errorf("expected matched topic apinet with drift_count=1, got %+v", searchResp.Topic)
	}

	evilHostStatus, _, _ := doServeTestReq(t, client, http.MethodGet, baseURL+"/api/search", nil, "evil.example.com")
	if evilHostStatus != http.StatusForbidden {
		t.Errorf("Host: evil.example.com status = %d, want 403", evilHostStatus)
	}

	evilOriginStatus, _, _ := doServeTestReq(t, client, http.MethodGet, baseURL+"/api/search", map[string]string{"Origin": "https://evil.example.com"}, "")
	if evilOriginStatus != http.StatusForbidden {
		t.Errorf("Origin: https://evil.example.com status = %d, want 403", evilOriginStatus)
	}

	postStatus, _, _ := doServeTestReq(t, client, http.MethodPost, baseURL+"/api/search", nil, "")
	if postStatus != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/search status = %d, want 405", postStatus)
	}

	// POST /api/open without X-Deja-Action header must be rejected with 403.
	openNoHdrReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/api/open", strings.NewReader(`{"harness":"claude","id":"s1"}`))
	openNoHdrResp, err := client.Do(openNoHdrReq)
	if err != nil {
		t.Fatalf("POST /api/open no header: %v", err)
	}
	_ = openNoHdrResp.Body.Close()
	if openNoHdrResp.StatusCode != http.StatusForbidden {
		t.Errorf("POST /api/open without X-Deja-Action status = %d, want 403", openNoHdrResp.StatusCode)
	}

	// Valid POST /api/open with X-Deja-Action: open succeeds even in --read-only mode (via mock launcher).
	openReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/api/open", strings.NewReader(`{"harness":"claude","id":"s1","target":"auto"}`))
	openReq.Header.Set("Content-Type", "application/json")
	openReq.Header.Set("X-Deja-Action", "open")
	openReq.Header.Set("Origin", baseURL)
	openResp, err := client.Do(openReq)
	if err != nil {
		t.Fatalf("POST /api/open valid: %v", err)
	}
	openBody, _ := io.ReadAll(openResp.Body)
	_ = openResp.Body.Close()
	if openResp.StatusCode != http.StatusOK {
		t.Errorf("POST /api/open valid status = %d, body = %s", openResp.StatusCode, string(openBody))
	}
	if len(mockL.specs) != 1 || mockL.specs[0].ID != "s1" {
		t.Errorf("mock launcher specs = %+v, want s1", mockL.specs)
	}

	close(stopCh)
	if serveErr := <-errCh; serveErr != nil {
		t.Fatalf("serveUntil shutdown error: %v", serveErr)
	}

	banner := out.String()
	if !strings.Contains(banner, "deja: serving 1 session at "+baseURL+" (ctrl+c to stop)") {
		t.Errorf("unexpected startup banner: %q", banner)
	}

	afterInfo, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatalf("stat manifest after: %v", err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) || afterInfo.Size() != beforeInfo.Size() {
		t.Errorf("--read-only mutated manifest.gob: before=(%v,%d) after=(%v,%d)",
			beforeInfo.ModTime(), beforeInfo.Size(), afterInfo.ModTime(), afterInfo.Size())
	}
}

func TestServeWritableStartupEnsureAndTokenAuth(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := os.Getenv("DEJA_INDEX_DIR")
	claudeDir := filepath.Join(tmp, "claude", "-work-autostart")
	writeClaudeFixture(t, filepath.Join(claudeDir, "s-auto.jsonl"), "s-auto", []string{
		`{"type":"user","sessionId":"s-auto","cwd":"/work/autostart","timestamp":"2026-11-26T10:00:00Z","message":{"role":"user","content":"build autostart index on serve launch"}}`,
	})
	tok := "test-bearer-" + "98765"
	t.Setenv(envServeToken, tok)

	stopCh := make(chan struct{})
	listenCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveUntil("", []string{"--addr", "127.0.0.1:0", "--no-open"}, io.Discard, stopCh, func(u string) {
			listenCh <- u
		})
	}()

	var baseURL string
	select {
	case baseURL = <-listenCh:
	case serveErr := <-errCh:
		t.Fatalf("serveUntil writable exited early: %v", serveErr)
	case <-time.After(5 * time.Second):
		close(stopCh)
		t.Fatal("timed out waiting for writable serve listener")
	}

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}

	unauthStatus, _, _ := doServeTestReq(t, client, http.MethodGet, baseURL+"/api/meta", nil, "")
	if unauthStatus != http.StatusUnauthorized {
		t.Errorf("unauth status = %d, want 401", unauthStatus)
	}

	authStatus, _, authBody := doServeTestReq(t, client, http.MethodGet, baseURL+"/api/search?q=autostart", map[string]string{"Authorization": "Bearer " + tok}, "")
	if authStatus != http.StatusOK {
		t.Fatalf("auth status = %d, body = %s", authStatus, string(authBody))
	}
	var sr serve.SearchResponse
	if err := json.Unmarshal(authBody, &sr); err != nil {
		t.Fatal(err)
	}
	if len(sr.Episodes) != 1 || sr.Episodes[0].ID != "s-auto" {
		t.Errorf("expected EnsureForSearch to index s-auto, got %+v", sr.Episodes)
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest.gob")); err != nil {
		t.Errorf("expected manifest.gob created at %s: %v", dir, err)
	}

	close(stopCh)
	if serveErr := <-errCh; serveErr != nil {
		t.Fatalf("serveUntil writable shutdown: %v", serveErr)
	}
}

func TestServeAutoOpenAndErrorPaths(t *testing.T) {
	tmp := hermeticEnv(t)
	if _, err := captureRun(t, "serve", "--addr", "0.0.0.0:8071", "--no-open"); err == nil || !strings.Contains(err.Error(), "DEJA_SERVE_TOKEN") {
		t.Fatalf("expected non-loopback refusal, got %v", err)
	}
	helpOut, err := captureRun(t, "serve", "--help")
	if err != nil {
		t.Fatalf("deja serve --help: %v", err)
	}
	for _, want := range []string{"deja serve", "--addr", "--no-open", "--read-only", "--topics-dir"} {
		if !strings.Contains(helpOut, want) {
			t.Errorf("serve --help missing %q:\n%s", want, helpOut)
		}
	}

	// Error path: index dir ancestor is a regular file (unwritable for EnsureForSearch and ENOTDIR for NewEngine).
	blocker := filepath.Join(tmp, "file-not-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	badDir := filepath.Join(blocker, "index.db")
	if err := serveUntil(badDir, []string{"--addr", "127.0.0.1:0", "--no-open"}, io.Discard, make(chan struct{}), nil); err == nil {
		t.Error("expected error when index dir parent is a file")
	}
	if _, err := buildDefaultServeRuntime(badDir, serveOptions{readOnly: true}, ""); err == nil {
		t.Error("expected buildDefaultServeRuntime error when index dir parent is a file")
	}

	// Error path: address already in use.
	var lc net.ListenConfig
	occupied, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupied.Close() }()
	if err := serveUntil(os.Getenv("DEJA_INDEX_DIR"), []string{"--addr", occupied.Addr().String(), "--no-open", "--read-only"}, io.Discard, make(chan struct{}), nil); err == nil {
		t.Error("expected listen error on occupied tcp port")
	}

	// Interactive auto-open path + verify serveRuntime.close (eng.Close) runs on both normal shutdown and early listen failure.
	dir := os.Getenv("DEJA_INDEX_DIR")
	defaultRT, err := buildDefaultServeRuntime(dir, serveOptions{readOnly: true}, "")
	if err != nil {
		t.Fatalf("buildDefaultServeRuntime valid: %v", err)
	}
	if defaultRT.close == nil {
		t.Fatal("buildDefaultServeRuntime did not populate close hook")
	}
	if closeErr := defaultRT.close(); closeErr != nil {
		t.Fatalf("defaultRT.close(): %v", closeErr)
	}

	var closeCalls int
	origBuilder := serveBuilder
	serveBuilder = func(d string, opts serveOptions, tok string) (serveRuntime, error) {
		rt, berr := origBuilder(d, opts, tok)
		if berr != nil {
			return rt, berr
		}
		origClose := rt.close
		rt.close = func() error {
			closeCalls++
			if origClose != nil {
				return origClose()
			}
			return nil
		}
		return rt, nil
	}
	t.Cleanup(func() { serveBuilder = origBuilder })

	if err := serveUntil(dir, []string{"--addr", occupied.Addr().String(), "--no-open", "--read-only"}, io.Discard, make(chan struct{}), nil); err == nil {
		t.Error("expected listen error on occupied tcp port")
	}
	if closeCalls != 1 {
		t.Errorf("closeCalls after listen error = %d, want 1", closeCalls)
	}

	var opened string
	origInteractive := serveInteractive
	origOpener := serveBrowserOpener
	serveInteractive = func() bool { return true }
	serveBrowserOpener = func(u string) { opened = u }
	t.Cleanup(func() {
		serveInteractive = origInteractive
		serveBrowserOpener = origOpener
	})

	stopCh := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveUntil(dir, []string{"--addr", "127.0.0.1:0", "--read-only"}, io.Discard, stopCh, func(_ string) {
			close(stopCh)
		})
	}()
	if serveErr := <-errCh; serveErr != nil {
		t.Fatalf("serveUntil auto-open: %v", serveErr)
	}
	if closeCalls != 2 {
		t.Errorf("closeCalls after graceful shutdown = %d, want 2", closeCalls)
	}
	if !strings.HasPrefix(opened, "http://127.0.0.1:") {
		t.Errorf("expected browser opener called with http://127.0.0.1:*, got %q", opened)
	}
}

func TestServeDefaultPortReuseAndFallback(t *testing.T) {
	hermeticEnv(t)
	dir := os.Getenv("DEJA_INDEX_DIR")
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	origDefault := serveDefaultAddr
	origInteractive := serveInteractive
	origOpener := serveBrowserOpener
	t.Cleanup(func() {
		serveDefaultAddr = origDefault
		serveInteractive = origInteractive
		serveBrowserOpener = origOpener
	})

	// Case 1: default port occupied by a non-deja process -> auto-hops to next free port.
	var lc net.ListenConfig
	foreignLn, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreignLn.Close() }()
	foreignSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("foreign server"))
		}),
		ReadHeaderTimeout: time.Second,
	}
	go func() { _ = foreignSrv.Serve(foreignLn) }()
	t.Cleanup(func() { _ = foreignSrv.Close() })

	serveDefaultAddr = foreignLn.Addr().String()
	var hoppedURL string
	var hopBuf bytes.Buffer
	stopHop := make(chan struct{})
	hopErrCh := make(chan error, 1)
	go func() {
		hopErrCh <- serveUntil(dir, []string{"--no-open", "--read-only"}, &hopBuf, stopHop, func(u string) {
			hoppedURL = u
			close(stopHop)
		})
	}()
	if hopErr := <-hopErrCh; hopErr != nil {
		t.Fatalf("expected auto-fallback when default port busy, got error: %v", hopErr)
	}
	if hoppedURL == "" || hoppedURL == "http://"+foreignLn.Addr().String() {
		t.Fatalf("expected hopped URL distinct from %s, got %q", foreignLn.Addr().String(), hoppedURL)
	}
	if !strings.Contains(hopBuf.String(), "in use, switching to "+hoppedURL) {
		t.Errorf("missing fallback notice in output: %q", hopBuf.String())
	}

	// Case 2: default port already serving deja -> reuses existing URL and opens browser without rebinding.
	stopPrimary := make(chan struct{})
	primaryListen := make(chan string, 1)
	primaryErr := make(chan error, 1)
	go func() {
		primaryErr <- serveUntil(dir, []string{"--addr", "127.0.0.1:0", "--no-open", "--read-only"}, io.Discard, stopPrimary, func(u string) {
			primaryListen <- u
		})
	}()
	primaryURL := <-primaryListen
	serveDefaultAddr = strings.TrimPrefix(primaryURL, "http://")

	var reusedOpened string
	serveInteractive = func() bool { return true }
	serveBrowserOpener = func(u string) { reusedOpened = u }
	var reuseBuf bytes.Buffer
	if reuseErr := serveUntil(dir, []string{"--read-only"}, &reuseBuf, make(chan struct{}), nil); reuseErr != nil {
		t.Fatalf("expected reuse of running deja serve, got %v", reuseErr)
	}
	if reusedOpened != primaryURL {
		t.Errorf("browser opener = %q, want %q", reusedOpened, primaryURL)
	}
	if !strings.Contains(reuseBuf.String(), "already serving") {
		t.Errorf("missing reuse notice: %q", reuseBuf.String())
	}

	close(stopPrimary)
	if pErr := <-primaryErr; pErr != nil {
		t.Fatalf("primary shutdown: %v", pErr)
	}
}
