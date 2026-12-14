package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/vshulcz/deja-vu/internal/embed"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/query"
	"github.com/vshulcz/deja-vu/internal/serve"
	"github.com/vshulcz/deja-vu/internal/vault"
)

const (
	daemonActivityReloadDebounce = 250 * time.Millisecond
	daemonIdleCacheTrimDelay     = 8 * time.Second
)

var (
	daemonEmbedInterval     = 30 * time.Minute
	daemonEmbedInitialDelay = 2 * time.Minute
)

func hasConfiguredEmbedEndpoint() bool {
	endpoint := strings.TrimSpace(os.Getenv("DEJA_EMBED_URL"))
	return endpoint != "" && !strings.EqualFold(endpoint, "off")
}

func resolveDaemonEmbedInterval() (time.Duration, bool) {
	if embedOff() || embed.Off() || !hasConfiguredEmbedEndpoint() {
		return 0, false
	}
	if raw := strings.TrimSpace(os.Getenv("DEJA_DAEMON_EMBED")); raw != "" && isDisabledListenerSetting(raw) {
		return 0, false
	}
	if raw := strings.TrimSpace(os.Getenv("DEJA_DAEMON_EMBED_INTERVAL")); raw != "" {
		if isDisabledListenerSetting(raw) {
			return 0, false
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return 0, false
		}
		return d, true
	}
	if daemonEmbedInterval <= 0 {
		return 0, false
	}
	return daemonEmbedInterval, true
}

func runDaemonEmbedPass(ctx context.Context, dir string, eng *serve.Engine, daemonClosed *atomic.Bool, activeOps *atomic.Int64) {
	if ctx.Err() != nil || daemonClosed.Load() || activeOps.Load() > 0 || (eng != nil && eng.IsReloading()) || index.Manual() || index.IsReadOnly(dir) {
		return
	}
	if !hasConfiguredEmbedEndpoint() {
		return
	}
	dek, err := vault.CheckUnlocked(dir)
	if err != nil {
		return
	}
	if len(dek) > 0 {
		clear(dek)
	}
	client, err := embed.NewContext(ctx)
	if err != nil {
		return
	}
	keep, _, err := embedPolicyKeep(dir)
	if err != nil {
		return
	}
	if err = embed.EmbedIndexOnlyContext(ctx, dir, client, keep); err != nil {
		return
	}
	if ctx.Err() != nil || daemonClosed.Load() {
		return
	}
	if eng != nil {
		_ = eng.TriggerReloadIfStaleAsync()
	}
	runtime.GC()
	debug.FreeOSMemory()
}

func startDaemonEmbedWorker(ctx context.Context, wg *sync.WaitGroup, dir string, eng *serve.Engine, daemonClosed *atomic.Bool, activeOps *atomic.Int64, interval, initialDelay time.Duration) {
	if interval <= 0 {
		return
	}
	if initialDelay < 0 {
		initialDelay = 0
	}
	wg.Go(func() {
		initTimer := time.NewTimer(initialDelay)
		defer initTimer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-initTimer.C:
		}
		runDaemonEmbedPass(ctx, dir, eng, daemonClosed, activeOps)

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runDaemonEmbedPass(ctx, dir, eng, daemonClosed, activeOps)
			}
		}
	})
}

func trimDaemonIdleCaches(dir string, eng *serve.Engine) {
	if eng != nil {
		eng.TrimIdleCaches()
	}
	repoSymbolMapCache.Clear()
	fileSessionDFCache.Clear()
	orientTreeCache.Clear()
	orientMainRepoRootCache.Clear()
	projectNamesCache.Clear()
	repoRemoteWordsCache.Clear()
	repoCheck.Clear()
	codexRolloutCache.Clear()
	embed.TrimIdleCaches()
	index.TrimDerivedCaches(dir)
	index.ScavengeIdleHeap()
}

type daemonOptions struct {
	addr         string
	addrSet      bool
	httpAddr     string
	httpSet      bool
	unixSocket   string
	unixSet      bool
	noOpen       bool
	readOnly     bool
	topicsDir    string
	topicsDirSet bool
	contextOnly  bool
}

type daemonBoundAddrs struct {
	ServeURL    string
	MCPHTTPAddr string
	UnixSocket  string
}

// daemonServeHook wraps the :8071 HTTP handler inside tests (for example, to
// inject a panicking route and verify per-transport recover() isolation).
var daemonServeHook func(http.Handler) http.Handler

func isDisabledListenerSetting(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "none", "0", "false":
		return true
	}
	return false
}

func takeDaemonFlagValue(args []string, i *int, allowEmpty bool, errMsg string) (string, error) {
	a := args[*i]
	if _, raw, hasEq := strings.Cut(a, "="); hasEq {
		v := strings.TrimSpace(raw)
		if v == "" && !allowEmpty {
			return "", errors.New(errMsg)
		}
		return v, nil
	}
	if *i+1 >= len(args) || strings.HasPrefix(args[*i+1], "-") {
		return "", errors.New(errMsg)
	}
	*i++
	v := strings.TrimSpace(args[*i])
	if v == "" && !allowEmpty {
		return "", errors.New(errMsg)
	}
	return v, nil
}

func applyListenerSetting(raw string) string {
	if isDisabledListenerSetting(raw) {
		return ""
	}
	return raw
}

func parseDaemonFlags(args []string) (daemonOptions, error) {
	opts := daemonOptions{
		addr:       serveDefaultAddr,
		httpAddr:   defaultDaemonAddr,
		unixSocket: defaultDaemonUnixSocketPath(),
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--no-open", a == "-no-open":
			opts.noOpen = true
		case a == "--read-only", a == "-read-only":
			opts.readOnly = true
		case a == "--context-search", a == "-context-search":
			opts.contextOnly = true
		case a == "--addr", a == "-addr", strings.HasPrefix(a, "--addr="), strings.HasPrefix(a, "-addr="):
			v, err := takeDaemonFlagValue(args, &i, false, "daemon: --addr requires a listen address (for example 127.0.0.1:8071) or off")
			if err != nil {
				return daemonOptions{}, err
			}
			opts.addr = applyListenerSetting(v)
			opts.addrSet = true
		case a == "--http", a == "-http", strings.HasPrefix(a, "--http="), strings.HasPrefix(a, "-http="):
			v, err := takeDaemonFlagValue(args, &i, false, "daemon: --http requires a listen address (for example 127.0.0.1:8788) or off")
			if err != nil {
				return daemonOptions{}, err
			}
			opts.httpAddr = applyListenerSetting(v)
			opts.httpSet = true
		case a == "--unix-socket", a == "-unix-socket", strings.HasPrefix(a, "--unix-socket="), strings.HasPrefix(a, "-unix-socket="):
			v, err := takeDaemonFlagValue(args, &i, false, "daemon: --unix-socket requires a socket path (for example ~/.local/state/deja/mcp.sock) or off")
			if err != nil {
				return daemonOptions{}, err
			}
			opts.unixSocket = applyListenerSetting(v)
			opts.unixSet = true
		case a == "--topics-dir", a == "-topics-dir", strings.HasPrefix(a, "--topics-dir="), strings.HasPrefix(a, "-topics-dir="):
			v, err := takeDaemonFlagValue(args, &i, true, "daemon: --topics-dir needs a path")
			if err != nil {
				return daemonOptions{}, err
			}
			opts.topicsDir = v
			opts.topicsDirSet = true
		case strings.HasPrefix(a, "-"):
			return daemonOptions{}, unknownFlag("daemon", a, daemonFlags)
		default:
			return daemonOptions{}, fmt.Errorf("daemon: unexpected argument %q", a)
		}
	}
	if !opts.unixSet && len(opts.unixSocket) > 100 && (opts.addr != "" || opts.httpAddr != "") {
		// Deeply nested temporary HOME directories can exceed sockaddr_un's
		// 104-byte limit on macOS when --unix-socket was not explicitly requested.
		fmt.Fprintf(os.Stderr, "deja: daemon skipping default unix socket %q (>100 bytes; pass --unix-socket <short-path> to enable)\n", opts.unixSocket)
		opts.unixSocket = ""
	}
	if opts.addr == "" && opts.httpAddr == "" && opts.unixSocket == "" {
		return daemonOptions{}, errors.New("daemon: at least one listener (--addr, --http, or --unix-socket) must be enabled")
	}
	return opts, nil
}

type recoverResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *recoverResponseWriter) WriteHeader(code int) {
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *recoverResponseWriter) Write(p []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(p)
}

func (w *recoverResponseWriter) Flush() {
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *recoverResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func withTransportRecover(label string, next http.Handler) http.Handler {
	if next == nil {
		return http.NotFoundHandler()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &recoverResponseWriter{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				fmt.Fprintf(os.Stderr, "deja daemon [%s]: recovered panic on %s %s: %v\n", label, r.Method, r.URL.Path, rec)
				if !rw.wroteHeader {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusInternalServerError)
					_, _ = io.WriteString(rw, `{"error":"internal server error"}`+"\n")
				}
			}
		}()
		next.ServeHTTP(rw, r)
	})
}

func formatDaemonBanner(sessions int, bound daemonBoundAddrs) string {
	var parts []string
	if bound.ServeURL != "" {
		parts = append(parts, "ui="+bound.ServeURL)
	}
	if bound.MCPHTTPAddr != "" {
		parts = append(parts, "mcp=http://"+bound.MCPHTTPAddr+"/mcp")
	}
	if bound.UnixSocket != "" {
		parts = append(parts, "unix="+bound.UnixSocket)
	}
	return fmt.Sprintf("deja: daemon serving %d session%s (%s)\n",
		sessions, pluralS(sessions), strings.Join(parts, ", "))
}

func runDaemon(dir string, args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return daemonUntil(dir, args, os.Stdout, ctx.Done(), nil)
}

func daemonUntil(dir string, args []string, stdout io.Writer, stop <-chan struct{}, onReady func(daemonBoundAddrs)) error {
	opts, err := parseDaemonFlags(args)
	if err != nil {
		return err
	}

	if dir == "" {
		dir = index.DefaultDir()
	}

	serveToken := strings.TrimSpace(os.Getenv(envServeToken))
	mcpToken := strings.TrimSpace(os.Getenv("DEJA_MCP_TOKEN"))
	if opts.addr != "" {
		if err := validateServeBind(opts.addr, serveToken); err != nil {
			return err
		}
		if err := enforceClientPolicy(dir, "cli", cliClientName(), "read", "*"); err != nil {
			return err
		}
	}
	if opts.httpAddr != "" {
		if err := validateMCPHTTPBind(opts.httpAddr, mcpToken); err != nil {
			return err
		}
	}
	var sockPath string
	if opts.unixSocket != "" {
		sockPath, err = expandMCPSocketPath(opts.unixSocket)
		if err != nil {
			return err
		}
	}

	var (
		lc            net.ListenConfig
		serveLn       net.Listener
		mcpLn         net.Listener
		unixLn        net.Listener
		unixBoundInfo os.FileInfo
		cleanups      []func()
		rollback      = true
	)
	defer func() {
		if rollback {
			for i := len(cleanups) - 1; i >= 0; i-- {
				cleanups[i]()
			}
		}
	}()

	if opts.addr != "" {
		serveLn, err = lc.Listen(context.Background(), "tcp", opts.addr)
		if err != nil {
			return err
		}
		cleanups = append(cleanups, func() { _ = serveLn.Close() })
	}
	if opts.httpAddr != "" {
		mcpLn, err = lc.Listen(context.Background(), "tcp", opts.httpAddr)
		if err != nil {
			return err
		}
		cleanups = append(cleanups, func() { _ = mcpLn.Close() })
	}
	if sockPath != "" {
		unixLn, unixBoundInfo, err = prepareMCPUnixSocket(sockPath)
		if err != nil {
			return err
		}
		cleanups = append(cleanups, func() {
			_ = unixLn.Close()
			cleanupMCPUnixSocket(sockPath, unixBoundInfo)
		})
	}

	if opts.readOnly {
		stopRO := index.HoldReadOnly(dir)
		defer stopRO()
	} else {
		_ = refreshWiringAfterUpgrade()
		if _, vErr := vault.CheckUnlocked(dir); vErr == nil {
			if _, ovErr := index.OverviewServable(dir); ovErr != nil {
				if err := index.EnsureForSearch(dir, query.Options{All: true}, false, os.Stderr); err != nil {
					if !staleUnwritableIndex(dir, err) {
						return ensureError(dir, err)
					}
				}
			}
		} else if !errors.Is(vErr, vault.ErrLocked) && !errors.Is(vErr, vault.ErrKeyUnavailable) {
			return vErr
		}
	}

	var eng *serve.Engine
	var (
		lastReloadCheckNs atomic.Int64
		activeOps         atomic.Int64
		idleMu            sync.Mutex
		idleGen           uint64
		idleTimer         *time.Timer
		daemonClosed      atomic.Bool
		scheduleIdleTrim  func()
	)
	scheduleIdleTrim = func() {
		if daemonClosed.Load() {
			return
		}
		idleMu.Lock()
		idleGen++
		gen := idleGen
		if idleTimer != nil {
			idleTimer.Stop()
		}
		idleTimer = time.AfterFunc(daemonIdleCacheTrimDelay, func() {
			idleMu.Lock()
			same := !daemonClosed.Load() && idleGen == gen
			idleMu.Unlock()
			if !same {
				return
			}
			if activeOps.Load() > 0 || (eng != nil && eng.IsReloading()) {
				scheduleIdleTrim()
				return
			}
			trimDaemonIdleCaches(dir, eng)
		})
		idleMu.Unlock()
	}

	var sessions int
	if serveLn != nil {
		topicsDir := resolveTopicsDir(opts.topicsDir, opts.topicsDirSet)
		if opts.topicsDirSet && topicsDir == "" {
			topicsDir = "off"
		}
		eng, err = serve.NewEngine(serve.Config{
			IndexDir:        dir,
			TopicsDir:       topicsDir,
			TopicsDirPinned: opts.topicsDirSet,
			FacetsConfig:    resolveFacetsConfig(),
			ReadOnly:        opts.readOnly,
			AllowBootLocked: true,
			Token:           serveToken,
			Resume:          serveResumeResolver,
			Open:            serveOpenResolver,
			Launcher:        serveLauncher,
			OnReload:        scheduleIdleTrim,
		})
		if err != nil {
			return err
		}
		sessions = eng.SessionCount()
	} else if ov, ovErr := index.OverviewServable(dir); ovErr == nil {
		sessions = ov.Sessions
		_, _ = index.AllMetaShared(dir)
	}

	// Return transient boot HeapIdle spans to the OS immediately so steady-state
	// VmRSS starts at its compact warm footprint (< 95 MiB).
	runtime.GC()
	debug.FreeOSMemory()

	rollback = false
	defer func() {
		daemonClosed.Store(true)
		idleMu.Lock()
		idleGen++
		if idleTimer != nil {
			idleTimer.Stop()
			idleTimer = nil
		}
		idleMu.Unlock()
		if serveLn != nil {
			_ = serveLn.Close()
		}
		if mcpLn != nil {
			_ = mcpLn.Close()
		}
		if unixLn != nil {
			_ = unixLn.Close()
			cleanupMCPUnixSocket(sockPath, unixBoundInfo)
		}
		if eng != nil {
			_ = eng.Close()
		}
	}()

	notifyActivity := func() {
		scheduleIdleTrim()
		if eng == nil {
			return
		}
		nowNs := time.Now().UnixNano()
		prevNs := lastReloadCheckNs.Load()
		if nowNs-prevNs < int64(daemonActivityReloadDebounce) {
			return
		}
		if lastReloadCheckNs.CompareAndSwap(prevNs, nowNs) {
			_ = eng.TriggerReloadIfStaleAsync()
		}
	}
	enterOp := func() func() {
		activeOps.Add(1)
		var once sync.Once
		return func() {
			once.Do(func() {
				activeOps.Add(-1)
				notifyActivity()
			})
		}
	}
	hooks := mcpActivityHooks{
		enterOp: enterOp,
		touch:   notifyActivity,
	}
	scheduleIdleTrim()

	if !opts.readOnly {
		stopFresh := index.KeepFresh(dir, mcpFreshEvery, func() {
			if !warmupRunning(dir) {
				requestWarmup(dir)
			}
			if eng != nil {
				_ = eng.TriggerReloadIfStaleAsync()
			}
		}, mcpProgress())
		defer stopFresh()
	}

	daemonCtx, daemonCancel := context.WithCancel(context.Background())
	var bgWG sync.WaitGroup
	defer func() {
		daemonCancel()
		bgWG.Wait()
	}()
	if !opts.readOnly {
		if interval, ok := resolveDaemonEmbedInterval(); ok {
			startDaemonEmbedWorker(daemonCtx, &bgWG, dir, eng, &daemonClosed, &activeOps, interval, daemonEmbedInitialDelay)
		}
	}

	var bound daemonBoundAddrs
	if serveLn != nil {
		bound.ServeURL = serveListenURL(serveLn.Addr().String(), opts.addr)
	}
	if mcpLn != nil {
		bound.MCPHTTPAddr = mcpLn.Addr().String()
	}
	if unixLn != nil {
		bound.UnixSocket = sockPath
	}

	if stdout != nil {
		fmt.Fprint(stdout, formatDaemonBanner(sessions, bound))
	}
	if onReady != nil {
		onReady(bound)
	}
	if bound.ServeURL != "" && !opts.noOpen && stdout == os.Stdout && serveInteractive() {
		serveBrowserOpener(bound.ServeURL)
	}

	childStop := make(chan struct{})
	var closeChildOnce sync.Once
	triggerStop := func() {
		closeChildOnce.Do(func() {
			close(childStop)
		})
	}

	var (
		serveHTTP *http.Server
		mcpHTTP   *http.Server
		srvWG     sync.WaitGroup
		errCh     = make(chan error, 3)
	)

	if serveLn != nil {
		baseServe := serve.NewHandler(eng, serveToken)
		var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leave := enterOp()
			defer leave()
			if err := enforceClientPolicy(dir, "cli", cliClientName(), "read", "*"); err != nil {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, "{\"error\":"+strconv.Quote(err.Error())+"}\n")
				return
			}
			baseServe.ServeHTTP(w, r)
		})
		if hook := daemonServeHook; hook != nil {
			h = hook(h)
		}
		serveHTTP = &http.Server{
			Handler:           withTransportRecover("serve-http", h),
			ReadHeaderTimeout: 10 * time.Second,
		}
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			if serr := serveHTTP.Serve(serveLn); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
				errCh <- fmt.Errorf("daemon serve (%s): %w", opts.addr, serr)
				triggerStop()
			}
		}()
	}

	if mcpLn != nil {
		mcpHTTP = &http.Server{
			Handler:           withTransportRecover("mcp-http", newMCPHTTPHandlerWithHooks(dir, opts.contextOnly, mcpToken, false, hooks)),
			ReadHeaderTimeout: 10 * time.Second,
		}
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			if merr := mcpHTTP.Serve(mcpLn); merr != nil && !errors.Is(merr, http.ErrServerClosed) {
				errCh <- fmt.Errorf("daemon mcp http (%s): %w", opts.httpAddr, merr)
				triggerStop()
			}
		}()
	}

	if unixLn != nil {
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			if uerr := serveBoundMCPUnixSocketWithHooks(dir, unixLn, opts.contextOnly, mcpToken, hooks, childStop); uerr != nil {
				errCh <- fmt.Errorf("daemon unix socket (%s): %w", sockPath, uerr)
				triggerStop()
			}
		}()
	}

	select {
	case <-stop:
		triggerStop()
	case <-childStop:
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var shutWG sync.WaitGroup
	if serveHTTP != nil {
		shutWG.Add(1)
		go func() {
			defer shutWG.Done()
			_ = serveHTTP.Shutdown(shutCtx)
		}()
	}
	if mcpHTTP != nil {
		shutWG.Add(1)
		go func() {
			defer shutWG.Done()
			_ = mcpHTTP.Shutdown(shutCtx)
		}()
	}
	shutWG.Wait()
	srvWG.Wait()
	close(errCh)

	for lerr := range errCh {
		if lerr != nil {
			return lerr
		}
	}
	return nil
}
