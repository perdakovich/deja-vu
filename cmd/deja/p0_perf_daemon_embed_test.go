package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/embed"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestCopyMessageShapesStreamingHashEquivalence(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 123, time.UTC)
	t2 := t1.Add(time.Nanosecond)
	zero := time.Time{}
	wrappedZero := time.Unix(0, zero.UnixNano())
	if wrappedZero.IsZero() || wrappedZero.UnixNano() != zero.UnixNano() {
		t.Fatalf("expected non-zero time with same UnixNano as zero: zero=%v wrapped=%v", zero, wrappedZero)
	}

	cases := []struct {
		name string
		msgs []model.Message
	}{
		{name: "empty-nil", msgs: nil},
		{name: "empty-slice", msgs: []model.Message{}},
		{name: "base", msgs: []model.Message{{Role: "user", Time: t1, Text: "hello:world\n\"quoted\"\\"}}},
		{name: "base-other-tz", msgs: []model.Message{{Role: "user", Time: t1.In(time.FixedZone("UTC+3", 10800)), Text: "hello:world\n\"quoted\"\\"}}},
		{name: "diff-role", msgs: []model.Message{{Role: "assistant", Time: t1, Text: "hello:world\n\"quoted\"\\"}}},
		{name: "diff-time", msgs: []model.Message{{Role: "user", Time: t2, Text: "hello:world\n\"quoted\"\\"}}},
		{name: "diff-text", msgs: []model.Message{{Role: "user", Time: t1, Text: "hello:world\n\"quoted\""}}},
		{name: "zero-time", msgs: []model.Message{{Role: "user", Time: zero, Text: "same"}}},
		{name: "wrapped-zero-time", msgs: []model.Message{{Role: "user", Time: wrappedZero, Text: "same"}}},
		// Tricky delimiter/boundary cases: moving bytes across Role/Text or across message boundaries.
		{name: "boundary-role-a", msgs: []model.Message{{Role: "user:", Time: t1, Text: "abc"}}},
		{name: "boundary-role-b", msgs: []model.Message{{Role: "user", Time: t1, Text: ":abc"}}},
		{name: "boundary-nul-a", msgs: []model.Message{{Role: "user\x00", Time: t1, Text: "x"}}},
		{name: "boundary-nul-b", msgs: []model.Message{{Role: "user", Time: t1, Text: "\x00x"}}},
		{name: "two-msgs-a", msgs: []model.Message{
			{Role: "user", Time: t1, Text: "ab"},
			{Role: "user", Time: t1, Text: "c"},
		}},
		{name: "two-msgs-b", msgs: []model.Message{
			{Role: "user", Time: t1, Text: "a"},
			{Role: "user", Time: t1, Text: "bc"},
		}},
		{name: "one-msg-concat", msgs: []model.Message{
			{Role: "user", Time: t1, Text: "abuserc"},
		}},
	}

	ss := make([]model.Session, len(cases))
	for i, tc := range cases {
		ss[i] = model.Session{ID: tc.name, Messages: tc.msgs}
	}
	shapes := copyMessageShapes(ss)
	for i := range ss {
		for j := range ss {
			wantEqual := i == j ||
				(cases[i].name == "empty-nil" && cases[j].name == "empty-slice") ||
				(cases[i].name == "empty-slice" && cases[j].name == "empty-nil") ||
				(cases[i].name == "base" && cases[j].name == "base-other-tz") ||
				(cases[i].name == "base-other-tz" && cases[j].name == "base")
			if got := shapes[i] == shapes[j]; got != wantEqual {
				t.Fatalf("shape equality (%s, %s) = %v, want %v (shapes %d vs %d)",
					cases[i].name, cases[j].name, got, wantEqual, shapes[i], shapes[j])
			}
		}
	}
}

func TestTwinSessionsForClientFastExitAndPolicyFiltering(t *testing.T) {
	tmp := hermeticEnv(t)
	claudeRoot := os.Getenv("DEJA_CLAUDE_ROOT")
	slugDir := filepath.Join(claudeRoot, "-work-twinapp")
	if err := os.MkdirAll(slugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	localLine := fmt.Sprintf(`{"type":"user","sessionId":"twin-orig-1","cwd":"/work/twinapp","timestamp":%q,"message":{"role":"user","content":"twin baseline work"}}`+"\n", ts.Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(slugDir, "twin-orig-1.jsonl"), []byte(localLine), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	// Fast exit: with no imported twins in the manifest, twinSessionsForClient returns nil.
	if got := twinSessionsForClient(dir, ""); len(got) != 0 {
		t.Fatalf("expected nil/empty twins when none exist, got %v", got)
	}

	// Import a synced copy with matching OrigID ("twin-orig-1") and a divergent turn so a twin pair exists.
	batch := filepath.Join(tmp, "sync-batch")
	if err := os.MkdirAll(batch, 0o755); err != nil {
		t.Fatal(err)
	}
	syncLine := `{"harness":"claude","session_id":"twin-orig-1","project":"peerbox/twinapp","role":"user","text":"twin peer machine continuation work","time":"2026-12-01T09:05:00Z"}` + "\n"
	if err := os.WriteFile(filepath.Join(batch, "deja-sync-peer-1.jsonl"), []byte(syncLine), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, importErr := captureRunStderr(t, "sync", "import", batch); importErr != nil {
		t.Fatalf("sync import: %v", importErr)
	}

	// Permissive policy: both local and imported copies are visible and paired.
	twins := twinSessionsForClient(dir, "")
	if len(twins["claude:twin-orig-1"]) != 1 {
		t.Fatalf("expected 1 twin for claude:twin-orig-1 under open policy, got %v", twins)
	}

	// Policy denying imported memory on MCP must hide the imported twin so nothing leaks.
	polPath := filepath.Join(tmp, "policy.json")
	if err := os.WriteFile(polPath, []byte(`{"activations":{"mcp":{"imported":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polPath)
	if hidden := twinSessionsForClient(dir, ""); len(hidden) != 0 {
		t.Fatalf("expected policy-filtered twins to be empty when imported denied on mcp, got %v", hidden)
	}
}

func TestRecallDeferredSnippetsLeavesTailUnrendered(t *testing.T) {
	tmp := hermeticEnv(t)
	claudeRoot := os.Getenv("DEJA_CLAUDE_ROOT")
	proj := filepath.Join(tmp, "deferproj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(proj)
	if cwd, err := os.Getwd(); err == nil {
		proj = cwd
	}
	slugDir := filepath.Join(claudeRoot, "-work-deferproj")
	if err := os.MkdirAll(slugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseTS := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	// Seed 65 matching sessions (> earlierAttemptWindow=50) so tail hits stay unrendered in rankRecall.
	for i := range 65 {
		sid := fmt.Sprintf("defer-sess-%02d", i)
		ts := baseTS.Add(-time.Duration(i) * time.Minute)
		line := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"timestamp":%q,"message":{"role":"user","content":"defertok991 diagnostics pass %d resolved cleanly"}}`+"\n",
			sid, proj, ts.Format(time.RFC3339), i)
		if err := os.WriteFile(filepath.Join(slugDir, sid+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	ranked, err := rankRecallInFor(dir, proj, "defertok991", "", "*", "", 65)
	if err != nil {
		t.Fatalf("rankRecallInFor: %v", err)
	}
	if len(ranked.hits) < 60 {
		t.Fatalf("expected >=60 hits, got %d", len(ranked.hits))
	}
	unrenderedTail := 0
	for _, h := range ranked.hits[50:] {
		if len(h.Snippets) == 0 {
			unrenderedTail++
		}
	}
	if unrenderedTail == 0 {
		t.Fatalf("expected tail hits beyond earlierAttemptWindow to remain unrendered with DeferSnippets=true")
	}

	// Offset into the tail (>50) via recallTextResultInFor must still render snippets for the displayed page!
	pageText, served, _, _, _, err := recallTextResultInFor(dir, proj, "defertok991", "", "*", "", 3, 55, recallMCPBudget)
	if err != nil {
		t.Fatalf("recallTextResultInFor(offset=55): %v", err)
	}
	if served != 3 || !strings.Contains(pageText, "defertok991 diagnostics pass") {
		t.Fatalf("expected 3 rendered tail hits with snippet text, served=%d text=%q", served, pageText)
	}

	// Batch recall with offset=55 must also render snippets for the displayed slice.
	batchText, err := callRecallBatchInFor(dir, proj, batchSurfaceCLI, policy.ActivationMCP, []string{"defertok991"}, mcpRecallArgs{
		Project: "*",
		Limit:   2,
		Offset:  55,
	}, nil, "", "")
	if err != nil {
		t.Fatalf("callRecallBatchInFor(offset=55): %v", err)
	}
	if !strings.Contains(batchText, "defertok991 diagnostics pass") {
		t.Fatalf("expected batch recall tail page to render snippets, got %q", batchText)
	}

	// contextSearchItemsFor must render snippets on returned items.
	items, _, err := contextSearchItemsFor(dir, "defertok991", "")
	if err != nil {
		t.Fatalf("contextSearchItemsFor: %v", err)
	}
	if len(items) == 0 || !strings.Contains(items[0].Content, "defertok991 diagnostics pass") {
		t.Fatalf("expected contextSearchItemsFor to render snippets, got %+v", items)
	}

	// Verify search.RenderSnippets directly renders a deferred tail hit identically.
	tailSample := append([]search.Hit(nil), ranked.hits[55:58]...)
	search.RenderSnippets(tailSample, ranked.o, -1)
	for i, h := range tailSample {
		if len(h.Snippets) == 0 || !strings.Contains(h.Snippets[0], "defertok991") {
			t.Fatalf("RenderSnippets failed on tailSample[%d]: %+v", i, h.Snippets)
		}
	}
}

func TestDaemonIdleEmbedWorkerUpdatesSidecarAndRespectsGuards(t *testing.T) {
	dir, repoDir := seedDaemonFixture(t)
	t.Chdir(repoDir)

	const dim = 16
	var embedHits atomic.Int64
	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embedHits.Add(1)
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			vec := make([]float32, dim)
			vec[i%dim] = 1.0
			data[i] = map[string]any{"embedding": vec}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embedSrv.Close()

	origInterval := daemonEmbedInterval
	origDelay := daemonEmbedInitialDelay
	daemonEmbedInterval = 40 * time.Millisecond
	daemonEmbedInitialDelay = 15 * time.Millisecond
	t.Cleanup(func() {
		daemonEmbedInterval = origInterval
		daemonEmbedInitialDelay = origDelay
	})

	t.Setenv("DEJA_EMBED_OFF", "")
	t.Setenv("DEJA_EMBED", "")
	t.Setenv("DEJA_EMBED_URL", embedSrv.URL)
	t.Setenv("DEJA_EMBED_MODEL", "mock-daemon-embed")
	t.Setenv("DEJA_DAEMON_EMBED_INTERVAL", "")

	// 1. DEJA_DAEMON_EMBED=0 disables the idle embed worker.
	t.Setenv("DEJA_DAEMON_EMBED", "0")
	_, _, stopDisabled := startTestUnifiedDaemon(t, dir, []string{
		"--addr", "127.0.0.1:0",
		"--http", "off",
		"--unix-socket", "off",
		"--no-open",
	})
	time.Sleep(80 * time.Millisecond)
	stopDisabled()
	if embedHits.Load() != 0 {
		t.Fatalf("DEJA_DAEMON_EMBED=0 should not call embed server, got %d hits", embedHits.Load())
	}
	if _, statErr := os.Stat(embed.Path(dir)); statErr == nil {
		t.Fatalf("DEJA_DAEMON_EMBED=0 unexpectedly created %s", embed.Path(dir))
	}

	// 1b. DEJA_DAEMON_EMBED_INTERVAL=off or 0 also disables the idle embed worker.
	t.Setenv("DEJA_DAEMON_EMBED", "1")
	t.Setenv("DEJA_DAEMON_EMBED_INTERVAL", "off")
	if _, ok := resolveDaemonEmbedInterval(); ok {
		t.Fatal("DEJA_DAEMON_EMBED_INTERVAL=off should disable idle embed worker")
	}
	t.Setenv("DEJA_DAEMON_EMBED_INTERVAL", "0")
	if _, ok := resolveDaemonEmbedInterval(); ok {
		t.Fatal("DEJA_DAEMON_EMBED_INTERVAL=0 should disable idle embed worker")
	}
	t.Setenv("DEJA_DAEMON_EMBED_INTERVAL", "25ms")
	if got, ok := resolveDaemonEmbedInterval(); !ok || got != 25*time.Millisecond {
		t.Fatalf("resolveDaemonEmbedInterval(25ms) = (%v, %v), want (25ms, true)", got, ok)
	}
	t.Setenv("DEJA_DAEMON_EMBED_INTERVAL", "")

	// 1c. Unconfigured or "off" DEJA_EMBED_URL disables idle daemon embedding so
	// unrelated localhost Ollama/LM Studio servers are never probed unasked.
	savedURL := os.Getenv("DEJA_EMBED_URL")
	t.Setenv("DEJA_EMBED_URL", "")
	if _, ok := resolveDaemonEmbedInterval(); ok {
		t.Fatal("unset DEJA_EMBED_URL should disable idle embed worker")
	}
	t.Setenv("DEJA_EMBED_URL", "off")
	if _, ok := resolveDaemonEmbedInterval(); ok {
		t.Fatal("DEJA_EMBED_URL=off should disable idle embed worker")
	}
	t.Setenv("DEJA_EMBED_URL", savedURL)

	// 2. --read-only disables the idle embed worker even when DEJA_DAEMON_EMBED is enabled.
	t.Setenv("DEJA_DAEMON_EMBED", "1")
	_, _, stopRO := startTestUnifiedDaemon(t, dir, []string{
		"--addr", "127.0.0.1:0",
		"--http", "off",
		"--unix-socket", "off",
		"--read-only",
		"--no-open",
	})
	time.Sleep(80 * time.Millisecond)
	stopRO()
	if embedHits.Load() != 0 {
		t.Fatalf("--read-only daemon should not call embed server, got %d hits", embedHits.Load())
	}

	// 3. Writable daemon runs idle embed worker, writes .vectors.bin, triggers reload, and exits cleanly.
	baseGoroutines := runtime.NumGoroutine()
	bound, _, stopLive := startTestUnifiedDaemon(t, dir, []string{
		"--addr", "127.0.0.1:0",
		"--http", "off",
		"--unix-socket", "off",
		"--no-open",
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(embed.Path(dir)); statErr == nil && embedHits.Load() > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, statErr := os.Stat(embed.Path(dir)); statErr != nil {
		t.Fatalf("daemon idle embed worker did not create %s: %v (embedHits=%d)", embed.Path(dir), statErr, embedHits.Load())
	}

	// Verify :8071 stays healthy after reload triggered by the idle embed pass.
	httpClient := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	code, _, body := doServeTestReq(t, httpClient, http.MethodGet, bound.ServeURL+"/api/meta", nil, "")
	if code != http.StatusOK || !strings.Contains(string(body), `"total_sessions":2`) {
		t.Fatalf("GET /api/meta after idle embed pass: code=%d body=%s", code, string(body))
	}

	stopLive()

	// Confirm clean shutdown without lingering worker goroutines.
	shutDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(shutDeadline) {
		runtime.Gosched()
		if runtime.NumGoroutine() <= baseGoroutines+4 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baseGoroutines+6 {
		t.Fatalf("possible goroutine leak after daemon stop: before=%d after=%d", baseGoroutines, after)
	}

	// 3b. With DEJA_EMBED_URL configured and .vectors.bin populated, maybeRerank
	// skips the embed HTTP call for 3+ narrow-margin exact hits on a concrete
	// code symbol, while still invoking the dense leg for 3+ exact hits on
	// multi-word / polysemous queries.
	narrowThree := []search.Hit{
		{Session: model.Session{ID: "d1", Harness: "claude"}, Score: 10.0, LexRaw: 10.0, Tier: search.TierExact},
		{Session: model.Session{ID: "d2", Harness: "claude"}, Score: 9.6, LexRaw: 9.6, Tier: search.TierExact},
		{Session: model.Session{ID: "d3", Harness: "claude"}, Score: 9.2, LexRaw: 9.2, Tier: search.TierExact},
	}
	beforeConcrete := embedHits.Load()
	gotConcrete := maybeRerank(dir, append([]search.Hit(nil), narrowThree...), search.Options{Query: "copyMessageShapes", Tier: search.TierExact}, os.Stderr)
	if embedHits.Load() != beforeConcrete {
		t.Fatalf("maybeRerank probed embed endpoint for 3+ exact hits on concrete symbol (%d -> %d)", beforeConcrete, embedHits.Load())
	}
	if len(gotConcrete) != 3 || gotConcrete[0].Session.ID != "d1" || gotConcrete[0].Score != 10.0 {
		t.Fatalf("maybeRerank altered concrete-symbol exact hits: %+v", gotConcrete)
	}
	beforeMulti := embedHits.Load()
	_ = maybeRerank(dir, append([]search.Hit(nil), narrowThree...), search.Options{Query: "systemd memory", Tier: search.TierExact}, os.Stderr)
	if embedHits.Load() <= beforeMulti {
		t.Fatalf("maybeRerank unexpectedly skipped embed endpoint for multi-word exact query (%d -> %d)", beforeMulti, embedHits.Load())
	}

	// 4. Even when .vectors.bin exists on disk, unsetting DEJA_EMBED_URL keeps
	// maybeRerank and maybeSemantic strictly opt-in (zero probes or warnings).
	t.Setenv("DEJA_EMBED_URL", "")
	beforeHits := embedHits.Load()
	in := []search.Hit{{Session: model.Session{ID: "d1", Harness: "claude"}, Score: 1.5}}
	if got := maybeRerank(dir, in, search.Options{Query: "daemon idle"}, os.Stderr); len(got) != 1 || got[0].Score != 1.5 {
		t.Fatalf("maybeRerank without DEJA_EMBED_URL altered hits: %+v", got)
	}
	if _, used := maybeSemantic(dir, nil, search.Options{Query: "daemon idle"}, os.Stderr); used {
		t.Fatal("maybeSemantic without DEJA_EMBED_URL unexpectedly fired")
	}
	if embedHits.Load() != beforeHits {
		t.Fatalf("unset DEJA_EMBED_URL still probed embed endpoint (%d -> %d)", beforeHits, embedHits.Load())
	}
}
