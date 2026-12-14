package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/proc"
	"github.com/vshulcz/deja-vu/internal/query"
	"github.com/vshulcz/deja-vu/internal/serve"
	"github.com/vshulcz/deja-vu/internal/userconfig"
)

const (
	defaultServeAddr = "127.0.0.1:8071"
	envServeToken    = "DEJA_SERVE_TOKEN" //nolint:gosec // environment variable name, not a credential
	envTopicsDir     = "DEJA_TOPICS_DIR"
	envFacetsFile    = "DEJA_FACETS_FILE"
)

type serveOptions struct {
	addr         string
	addrSet      bool
	noOpen       bool
	readOnly     bool
	topicsDir    string
	topicsDirSet bool
}

type serveRuntime struct {
	handler  http.Handler
	sessions int
	close    func() error
}

var (
	serveDefaultAddr   = defaultServeAddr
	serveInteractive   = func() bool { return briefWanted(os.Stdout) }
	serveBrowserOpener = openInBrowser
	serveBuilder       = buildDefaultServeRuntime
	serveLauncher      serve.Launcher
)

func parseServeFlags(args []string) (serveOptions, error) {
	opts := serveOptions{addr: serveDefaultAddr}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--no-open", a == "-no-open":
			opts.noOpen = true
		case a == "--read-only", a == "-read-only":
			opts.readOnly = true
		case a == "--addr", a == "-addr":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return serveOptions{}, errors.New("serve: --addr requires a listen address (for example 127.0.0.1:8071)")
			}
			i++
			v := strings.TrimSpace(args[i])
			if v == "" {
				return serveOptions{}, errors.New("serve: --addr requires a listen address (for example 127.0.0.1:8071)")
			}
			opts.addr = v
			opts.addrSet = true
		case strings.HasPrefix(a, "--addr="), strings.HasPrefix(a, "-addr="):
			_, raw, _ := strings.Cut(a, "=")
			v := strings.TrimSpace(raw)
			if v == "" {
				return serveOptions{}, errors.New("serve: --addr requires a listen address (for example 127.0.0.1:8071)")
			}
			opts.addr = v
			opts.addrSet = true
		case a == "--topics-dir", a == "-topics-dir":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return serveOptions{}, errors.New("serve: --topics-dir needs a path")
			}
			i++
			opts.topicsDir = strings.TrimSpace(args[i])
			opts.topicsDirSet = true
		case strings.HasPrefix(a, "--topics-dir="), strings.HasPrefix(a, "-topics-dir="):
			_, raw, _ := strings.Cut(a, "=")
			opts.topicsDir = strings.TrimSpace(raw)
			opts.topicsDirSet = true
		case strings.HasPrefix(a, "-"):
			return serveOptions{}, unknownFlag("serve", a, serveFlags)
		default:
			return serveOptions{}, fmt.Errorf("serve: unexpected argument %q", a)
		}
	}
	return opts, nil
}

func validateServeBind(addr, token string) error {
	if err := serve.ValidateBind(addr, token); err != nil {
		return err
	}
	_, port, splitErr := net.SplitHostPort(strings.TrimSpace(addr))
	portNum, perr := strconv.Atoi(port)
	if splitErr != nil || perr != nil || portNum < 0 || portNum > 65535 {
		return fmt.Errorf("serve: invalid --addr port in %q (want 0-65535)", addr)
	}
	return nil
}

func isDisabledDirSetting(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "off", "none", "0", "false":
		return true
	}
	return false
}

func normalizeExplicitTopicsDirList(raw string) string {
	if isDisabledDirSetting(raw) {
		return ""
	}
	parts := filepath.SplitList(raw)
	kept := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts)*2)
	var seenInfos []os.FileInfo
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if isDisabledDirSetting(trimmed) {
			continue
		}
		expanded := expandTopicHomePath(trimmed)
		clean := filepath.Clean(expanded)
		if seen[expanded] || seen[clean] {
			continue
		}
		canon := clean
		if resolved, evalErr := filepath.EvalSymlinks(clean); evalErr == nil && resolved != "" {
			canon = filepath.Clean(resolved)
		}
		if seen[canon] {
			continue
		}
		if fi, statErr := os.Stat(clean); statErr == nil && fi.IsDir() {
			if hasSameFileInfo(seenInfos, fi) {
				continue
			}
			seenInfos = append(seenInfos, fi)
		}
		seen[expanded] = true
		seen[clean] = true
		seen[canon] = true
		kept = append(kept, expanded)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

func resolveTopicsDir(flagVal string, flagSet bool) string {
	if flagSet {
		return normalizeExplicitTopicsDirList(flagVal)
	}
	if env, ok := os.LookupEnv(envTopicsDir); ok {
		return normalizeExplicitTopicsDirList(env)
	}
	if cfg := userconfig.Load(); len(cfg.Topics.Roots) > 0 {
		return normalizeExplicitTopicsDirList(strings.Join(cfg.Topics.Roots, string(os.PathListSeparator)))
	}
	col := newTopicDirCollector()
	for _, umbrella := range resolveConfiguredUmbrellaRoots() {
		addSiblingWikiTopicsDirs(col, umbrella, false)
	}
	home := strings.TrimSpace(os.Getenv("HOME"))
	if home == "" {
		home = strings.TrimSpace(os.Getenv("USERPROFILE"))
	}
	if home != "" {
		addSiblingWikiTopicsDirs(col, filepath.Join(home, "Projects"), true)
		addGoSrcHostSiblingWikiTopicsDirs(col, filepath.Join(home, "src"))
	}
	return strings.Join(col.dirs, string(os.PathListSeparator))
}

func resolveFacetsConfig() string {
	if v := strings.TrimSpace(os.Getenv(envFacetsFile)); v != "" {
		return v
	}
	if cfg := xdgConfigHome(); cfg != "" {
		p := filepath.Join(cfg, "deja", "facets.json")
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

func harnessUsesWorkspaceCWD(harness string) bool {
	switch harness {
	case "claude", "opencode", "kilocode", "mimo", "gemini", "cursor",
		"muse", "mcode", "omnigent", "orca", "ante", "zcode", "continue",
		"commandcode", "kiro", "senpi", "kimchi", "gjc", "grok", "cline",
		"devin", "codewhale", "junie", "reasonix", "codebuddy", "qwen",
		"gigacode", "kimi", "clawcode", "crush", "pi", "prime":
		return true
	}
	return false
}

func fallbackHarnessResume(harness, id, path string) (string, string) {
	dir := existingDir(path)
	switch harness {
	case "gemini":
		return dir, "gemini --resume " + id
	case "cursor":
		if dir != "" || strings.HasSuffix(path, ".jsonl") {
			return dir, "cursor-agent --resume " + id
		}
	case "qwen":
		return dir, "qwen -r " + id
	case "gigacode":
		return dir, "gigacode -r " + id
	case "kimi":
		return dir, "kimi --session " + id
	case "codebuddy":
		return dir, "codebuddy -c -r " + id
	case "clawcode":
		return dir, "claw --resume " + id
	case "crush":
		if crushSessionID.MatchString(id) {
			return dir, "crush --session " + id
		}
	}
	return "", ""
}

func hasWrapthroneBinary() bool {
	if _, err := proc.LookPath("wrapthrone"); err == nil {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if fi, statErr := os.Stat(filepath.Join(home, ".local", "bin", "wrapthrone")); statErr == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func antigravityServeResumeCmd(id string) string {
	if hasWrapthroneBinary() {
		return "wrapthrone agy --conversation " + id
	}
	return "agy --conversation " + id
}

func serveOpenResolver(harness, id, path string) serve.OpenInfo {
	harness = strings.TrimSpace(harness)
	id = strings.TrimSpace(id)
	path = strings.TrimSpace(path)

	if serve.IsWebHarness(harness) {
		webURL, container := serve.ResolveWebSession(harness, id, path)
		if webURL == "" {
			return serve.OpenInfo{
				ResumeCmd: "deja show " + digest.Short(id),
				ErrReason: fmt.Sprintf("%s session has no resolvable web URL", harness),
			}
		}
		return serve.OpenInfo{
			OpenKind:  "browser",
			OpenLabel: "Firefox · " + strings.ToLower(harness),
			ResumeCmd: serve.BrowserResumeCommand(runtime.GOOS, webURL),
			WebURL:    webURL,
			Container: container,
		}
	}

	if id == "" || !resumeIDPattern.MatchString(id) {
		return serve.OpenInfo{ErrReason: "session id contains unsupported characters"}
	}
	if strings.EqualFold(harness, "antigravity") {
		convID := serve.NormalizeAntigravityID(id)
		cmd := antigravityServeResumeCmd(convID)
		return serve.OpenInfo{
			OpenKind:  "terminal",
			OpenLabel: "st · agy",
			ResumeCmd: cmd,
			WebURL:    "https://127.0.0.1:41997/?cascadeId=" + convID,
			TermURI:   serve.BuildTermURI(cmd),
			Argv:      []string{"agy", "--conversation", convID},
		}
	}
	if strings.EqualFold(harness, "deepseek") {
		webURL := serve.ResolveDSHWebURL(id)
		if webURL == "" {
			return serve.OpenInfo{
				ResumeCmd: "deja show " + digest.Short(id),
				ErrReason: "deepseek session has no resolvable DSH web URL",
			}
		}
		return serve.OpenInfo{
			OpenKind:  "browser",
			OpenLabel: "Firefox · dsh",
			ResumeCmd: serve.BrowserResumeCommand(runtime.GOOS, webURL),
			WebURL:    webURL,
		}
	}

	workdir, cmdline, err := resumeCommand(model.Session{Harness: harness, ID: id, Path: path})
	if err != nil {
		if fbDir, fbCmd := fallbackHarnessResume(harness, id, path); fbCmd != "" {
			workdir, cmdline, err = fbDir, fbCmd, nil
		}
	}
	if err != nil {
		return serve.OpenInfo{
			ResumeCmd: "deja show " + digest.Short(id),
			ErrReason: err.Error(),
		}
	}
	if workdir == "" && existingDir(path) != "" && harnessUsesWorkspaceCWD(harness) {
		workdir = path
	}
	line, _ := resumeLine(runtime.GOOS, workdir, cmdline)
	parts, parseErr := resumeArgv(cmdline)
	if parseErr != nil || len(parts) == 0 {
		return serve.OpenInfo{
			ResumeCmd: line,
			ErrReason: "unable to parse resume command",
		}
	}
	return serve.OpenInfo{
		OpenKind:  "terminal",
		OpenLabel: "st · " + filepath.Base(parts[0]),
		ResumeCmd: line,
		TermURI:   serve.BuildTermURI(line),
		WorkDir:   workdir,
		Argv:      parts,
	}
}

func serveResumeResolver(harness, id, path string) (string, string) {
	info := serveOpenResolver(harness, id, path)
	return info.ResumeCmd, info.WebURL
}

func serveListenURL(boundAddr, requestedAddr string) string {
	boundHost, boundPort, err := net.SplitHostPort(boundAddr)
	if err != nil {
		return "http://" + boundAddr
	}
	reqHost, _, reqErr := net.SplitHostPort(strings.TrimSpace(requestedAddr))
	displayHost := boundHost
	if reqErr == nil && strings.EqualFold(reqHost, "localhost") {
		displayHost = "localhost"
	} else if displayHost == "" || displayHost == "0.0.0.0" || displayHost == "::" {
		displayHost = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(displayHost, boundPort)
}

func formatServeBanner(sessions int, listenURL string) string {
	return fmt.Sprintf("deja: serving %d session%s at %s (ctrl+c to stop)\n",
		sessions, pluralS(sessions), listenURL)
}

func probeRunningDejaServe(addr, token string) (int, string, bool) {
	baseURL := serveListenURL(addr, addr)
	client := &http.Client{
		Timeout:   350 * time.Millisecond,
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/api/meta", nil)
	if err != nil {
		return 0, "", false
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Deja-Serve") != "1" {
		return 0, "", false
	}
	var meta serve.MetaResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&meta); err != nil {
		return 0, "", false
	}
	return meta.TotalSessions, baseURL, true
}

func listenServeWithFallback(addr string, allowFallback bool) (net.Listener, bool, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", addr)
	if err == nil || !allowFallback {
		return ln, false, err
	}
	host, portStr, splitErr := net.SplitHostPort(strings.TrimSpace(addr))
	basePort, perr := strconv.Atoi(portStr)
	if splitErr != nil || perr != nil || basePort <= 0 {
		return nil, false, err
	}
	for delta := 1; delta <= 18; delta++ {
		nextPort := basePort + delta
		if nextPort > 65535 {
			break
		}
		cand := net.JoinHostPort(host, strconv.Itoa(nextPort))
		if candLn, cerr := lc.Listen(context.Background(), "tcp", cand); cerr == nil {
			return candLn, true, nil
		}
	}
	candLn, cerr := lc.Listen(context.Background(), "tcp", net.JoinHostPort(host, "0"))
	if cerr != nil {
		return nil, false, err
	}
	return candLn, true, nil
}

func runServe(dir string, args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serveUntil(dir, args, os.Stdout, ctx.Done(), nil)
}

func serveUntil(dir string, args []string, stdout io.Writer, stop <-chan struct{}, onListen func(string)) error {
	opts, err := parseServeFlags(args)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(os.Getenv(envServeToken))
	if err := validateServeBind(opts.addr, token); err != nil {
		return err
	}
	if !opts.addrSet {
		if sessions, existingURL, ok := probeRunningDejaServe(opts.addr, token); ok {
			fmt.Fprintf(stdout, "deja: already serving %d session%s at %s\n",
				sessions, pluralS(sessions), existingURL)
			if onListen != nil {
				onListen(existingURL)
			}
			if !opts.noOpen && serveInteractive() {
				serveBrowserOpener(existingURL)
			}
			return nil
		}
	}
	if dir == "" {
		dir = index.DefaultDir()
	}
	if !opts.readOnly {
		if err := index.EnsureForSearch(dir, query.Options{All: true}, false, os.Stderr); err != nil {
			if !staleUnwritableIndex(dir, err) {
				return ensureError(dir, err)
			}
		}
		stopFresh := index.KeepFresh(dir, mcpFreshEvery, func() {
			if !warmupRunning(dir) {
				requestWarmup(dir)
			}
		}, mcpProgress())
		defer stopFresh()
	}

	rt, err := serveBuilder(dir, opts, token)
	if err != nil {
		return err
	}
	if rt.close != nil {
		defer func() { _ = rt.close() }()
	}

	ln, hopped, err := listenServeWithFallback(opts.addr, !opts.addrSet)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()

	listenURL := serveListenURL(ln.Addr().String(), opts.addr)
	if hopped {
		fmt.Fprintf(stdout, "deja: %s in use, switching to %s\n", opts.addr, listenURL)
	}
	fmt.Fprint(stdout, formatServeBanner(rt.sessions, listenURL))
	if onListen != nil {
		onListen(listenURL)
	}
	if !opts.noOpen && serveInteractive() {
		serveBrowserOpener(listenURL)
	}

	httpSrv := &http.Server{
		Handler:           rt.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(ln)
	}()

	select {
	case serveErr := <-errCh:
		if errors.Is(serveErr, http.ErrServerClosed) {
			return nil
		}
		return serveErr
	case <-stop:
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		return nil
	}
}

func buildDefaultServeRuntime(dir string, opts serveOptions, token string) (serveRuntime, error) {
	topicsDir := resolveTopicsDir(opts.topicsDir, opts.topicsDirSet)
	if opts.topicsDirSet && topicsDir == "" {
		topicsDir = "off"
	}
	eng, err := serve.NewEngine(serve.Config{
		IndexDir:        dir,
		TopicsDir:       topicsDir,
		TopicsDirPinned: opts.topicsDirSet,
		FacetsConfig:    resolveFacetsConfig(),
		ReadOnly:     opts.readOnly,
		Token:        token,
		Resume:       serveResumeResolver,
		Open:         serveOpenResolver,
		Launcher:     serveLauncher,
	})
	if err != nil {
		return serveRuntime{}, err
	}
	return serveRuntime{
		handler:  serve.NewHandler(eng, token),
		sessions: eng.SessionCount(),
		close:    eng.Close,
	}, nil
}
