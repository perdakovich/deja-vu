package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/usage"
)

func seedInspectCLIFixture(t *testing.T) string {
	t.Helper()
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-inspect")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"user","sessionId":"insp-cli-001","cwd":"/work/inspect","timestamp":"2026-11-25T10:00:00Z","message":{"role":"user","content":"Audit inspect CLI restoration"}}`,
		`{"type":"assistant","sessionId":"insp-cli-001","cwd":"/work/inspect","timestamp":"2026-11-25T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test ./internal/inspect/..."}}]}}`,
		`{"type":"user","sessionId":"insp-cli-001","cwd":"/work/inspect","timestamp":"2026-11-25T10:01:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":false,"content":"ok internal/inspect 0.05s"}]}}`,
		`{"type":"assistant","sessionId":"insp-cli-001","cwd":"/work/inspect","timestamp":"2026-11-25T10:02:00Z","message":{"role":"assistant","content":"[Thinking]\ninspecting results\n\nAll inspect tests pass cleanly. Docs: https://example.com/inspect"}}`,
		`{"type":"user","isCompactSummary":true,"sessionId":"insp-cli-001","cwd":"/work/inspect","timestamp":"2026-11-25T10:03:00Z","message":{"role":"user","content":"Checkpoint: inspect unit suite green."}}`,
		`{"type":"user","sessionId":"insp-cli-001","cwd":"/work/inspect","timestamp":"2026-11-25T10:04:00Z","message":{"role":"user","content":"Wire MCP mode inspect next"}}`,
		`{"type":"assistant","sessionId":"insp-cli-001","cwd":"/work/inspect","timestamp":"2026-11-25T10:05:00Z","message":{"role":"assistant","content":"Wired mode inspect and verified schema headroom."}}`,
	}
	writeClaudeFixture(t, filepath.Join(proj, "insp-cli-001.jsonl"), "insp-cli-001", lines)
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCLIInspectViewsJSONAndTelemetry(t *testing.T) {
	dir := seedInspectCLIFixture(t)

	// 1. Default session view (text) + usage telemetry recorded.
	var buf bytes.Buffer
	if err := runInspect(dir, []string{"insp-cli-001"}, &buf); err != nil {
		t.Fatalf("runInspect session text: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"Target:       claude:insp-cli-001", "View:         session", "Compactions:  1"} {
		if !strings.Contains(out, want) {
			t.Errorf("session view missing %q:\n%s", want, out)
		}
	}

	// 2. --view state (used by /handoff) prints milestone + live tail without [Thinking].
	buf.Reset()
	if err := runInspect(dir, []string{"insp-cli-001", "--view", "state"}, &buf); err != nil {
		t.Fatalf("runInspect state text: %v", err)
	}
	stateText := buf.String()
	for _, want := range []string{"Milestones: 1 | Live Tail: 1", "Checkpoint: inspect unit suite green.", "Wire MCP mode inspect next"} {
		if !strings.Contains(stateText, want) {
			t.Errorf("state view missing %q:\n%s", want, stateText)
		}
	}
	if strings.Contains(stateText, "[Thinking]") {
		t.Errorf("state view leaked [Thinking]:\n%s", stateText)
	}

	// 3. --view timeline --role dialogue --json returns valid JSON with only user/assistant items.
	buf.Reset()
	if err := runInspect(dir, []string{"insp-cli-001", "--view=timeline", "--role=dialogue", "--json"}, &buf); err != nil {
		t.Fatalf("runInspect timeline dialogue json: %v", err)
	}
	var resp inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON from inspect --json: %v\n%s", err, buf.String())
	}
	if resp.View != "timeline" || resp.Timeline == nil || len(resp.Timeline.Items) != 4 {
		t.Fatalf("unexpected dialogue timeline items: %+v", resp.Timeline)
	}
	for _, it := range resp.Timeline.Items {
		if it.Role != "user" && it.Role != "assistant" {
			t.Errorf("non-dialogue item in --role dialogue timeline: %+v", it)
		}
	}

	// 4. --view resources --fields urls --json extracts URL.
	buf.Reset()
	if err := runInspect(dir, []string{"insp-cli-001", "--view", "resources", "--fields", "urls", "--json"}, &buf); err != nil {
		t.Fatalf("runInspect resources urls: %v", err)
	}
	var resResp inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &resResp); err != nil {
		t.Fatal(err)
	}
	if resResp.Resources == nil || len(resResp.Resources.URLs) != 1 || resResp.Resources.URLs[0] != "https://example.com/inspect" {
		t.Fatalf("unexpected resources URLs: %+v", resResp.Resources)
	}

	// 5. Usage telemetry must record "inspect" for both text and JSON invocations.
	events := usage.Events(dir, 50)
	inspectCount := 0
	for _, e := range events {
		if e.Kind == "inspect" {
			inspectCount++
		}
	}
	if inspectCount < 4 {
		t.Errorf("expected >= 4 recorded \"inspect\" usage events, got %d", inspectCount)
	}

	// 6. Error & validation paths.
	if err := runInspect(dir, nil, &buf); err == nil || !strings.Contains(err.Error(), "deja inspect") {
		t.Errorf("missing target should return usage error, got: %v", err)
	}
	if err := runInspect(dir, []string{"insp-cli-001", "--viwe", "state"}, &buf); err == nil || !strings.Contains(err.Error(), "did you mean --view?") {
		t.Errorf("unknown flag typo should suggest --view, got: %v", err)
	}
	if err := runInspect(dir, []string{"insp-cli-001", "--role", "notarole"}, &buf); err == nil || !strings.Contains(err.Error(), "not a role") {
		t.Errorf("invalid role should be rejected, got: %v", err)
	}
	if err := runInspect(dir, []string{"insp-cli-001", "--harness", "notaharness"}, &buf); err == nil || !strings.Contains(err.Error(), "not a harness") {
		t.Errorf("invalid harness should be rejected, got: %v", err)
	}
}

func TestCLISearchRoleDialogueValidationAndMatch(t *testing.T) {
	dir := seedInspectCLIFixture(t)

	if err := checkRole("dialogue"); err != nil {
		t.Fatalf("checkRole(dialogue) returned error: %v", err)
	}
	if note := emptyRoleNote(dir, "dialogue"); note != "" {
		t.Errorf("emptyRoleNote(dialogue) on populated store = %q, want empty", note)
	}

	// Dialogue search finds spoken text and excludes command-only token.
	out, err := captureRun(t, "search", "--role", "dialogue", "schema headroom")
	if err != nil {
		t.Fatalf("deja search --role dialogue failed: %v", err)
	}
	if !strings.Contains(out, "insp-cli-001") {
		t.Errorf("search --role dialogue missed spoken assistant turn:\n%s", out)
	}
}

func TestCLIInspectSecurityProjectGateRedactionAndSymmetricParity(t *testing.T) {
	hermeticEnv(t)
	alpha := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	beta := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-beta")
	if err := os.MkdirAll(alpha, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(beta, 0o755); err != nil {
		t.Fatal(err)
	}
	secretTok := "ghp_0123456789abcdefghijklmnopqrstuvwxyzABCD"
	writeClaudeFixture(t, filepath.Join(alpha, "alpha-insp-1.jsonl"), "alpha-insp-1", []string{
		`{"type":"user","sessionId":"alpha-insp-1","cwd":"/work/alpha","timestamp":"2026-11-25T10:00:00Z","message":{"role":"user","content":"Tune alpha shard with token ` + secretTok + `"}}`,
		`{"type":"assistant","sessionId":"alpha-insp-1","cwd":"/work/alpha","timestamp":"2026-11-25T10:01:00Z","message":{"role":"assistant","content":"Configured alpha shard pool and rotated ` + secretTok + `."}}`,
	})
	writeClaudeFixture(t, filepath.Join(beta, "beta-insp-1.jsonl"), "beta-insp-1", []string{
		`{"type":"user","sessionId":"beta-insp-1","cwd":"/work/beta","timestamp":"2026-11-25T10:02:00Z","message":{"role":"user","content":"Beta confidential migration plan"}}`,
		`{"type":"assistant","sessionId":"beta-insp-1","cwd":"/work/beta","timestamp":"2026-11-25T10:03:00Z","message":{"role":"assistant","content":"Beta migration complete."}}`,
	})
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// 1. Secret redaction across CLI inspect text, CLI inspect --json, and MCP mode=inspect.
	var buf bytes.Buffer
	if err := runInspect(dir, []string{"alpha-insp-1", "--view", "spine"}, &buf); err != nil {
		t.Fatalf("runInspect alpha spine: %v", err)
	}
	if strings.Contains(buf.String(), secretTok) {
		t.Errorf("CLI inspect spine leaked secret token:\n%s", buf.String())
	}
	buf.Reset()
	if err := runInspect(dir, []string{"alpha-insp-1", "--view", "spine", "--json"}, &buf); err != nil {
		t.Fatalf("runInspect alpha json: %v", err)
	}
	if strings.Contains(buf.String(), secretTok) {
		t.Errorf("CLI inspect --json leaked secret token:\n%s", buf.String())
	}
	mcpOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"alpha-insp-1","view":"spine"}`))
	if err != nil {
		t.Fatalf("MCP inspect failed: %v", err)
	}
	if strings.Contains(mcpOut, secretTok) {
		t.Errorf("MCP inspect leaked secret token:\n%s", mcpOut)
	}

	// 2. Symmetric CLI `deja ctx <id> --view spine` routes to inspect (matching MCP mode="context", view="spine").
	ctxViewOut, err := captureRun(t, "ctx", "alpha-insp-1", "--view", "spine")
	if err != nil {
		t.Fatalf("deja ctx --view spine failed: %v", err)
	}
	if !strings.Contains(ctxViewOut, "Dialogue Spine") || strings.Contains(ctxViewOut, secretTok) {
		t.Errorf("unexpected deja ctx --view spine output:\n%s", ctxViewOut)
	}

	// 3. Symmetric CLI `deja recall -q ... -q ...` executes deduped 4 KB batch recall.
	batchOut, err := captureRun(t, "recall", "-q", "alpha shard", "-q", "Beta confidential proj:*")
	if err != nil {
		t.Fatalf("deja recall -q batch failed: %v", err)
	}
	if !strings.Contains(batchOut, "### Q1:") || !strings.Contains(batchOut, "### Q2:") || len(batchOut) > recallMCPBudget+64 {
		t.Errorf("unexpected CLI batch recall output (len=%d):\n%s", len(batchOut), batchOut)
	}

	// 4. #6071: restricted DEJA_CLIENT scoped to work/alpha must be denied on bare `deja inspect beta-insp-1`
	// AND on `deja recall -q ... -q "proj:work/beta ..."`.
	polFile := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(polFile, []byte(`{"clients":{"restricted":{"read":true,"projects":["work/alpha"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polFile)
	t.Setenv("DEJA_CLIENT", "restricted")

	buf.Reset()
	if err := runInspect(dir, []string{"beta-insp-1", "--view", "state"}, &buf); err == nil {
		t.Fatalf("expected #6071 denial on bare CLI `deja inspect beta-insp-1` for restricted client, got:\n%s", buf.String())
	}
	buf.Reset()
	if err := runInspect(dir, []string{"alpha-insp-1", "--view", "state"}, &buf); err != nil {
		t.Fatalf("expected allowed CLI `deja inspect alpha-insp-1` within client scope, got: %v", err)
	}
	if _, err := captureRun(t, "recall", "-q", "alpha shard", "-q", "Beta confidential proj:work/beta"); err == nil {
		t.Fatalf("expected #6071 denial on CLI batch recall crossing into work/beta")
	}
}

func TestInspectProjectMismatchCtxViewDaemonAndBatchCWD(t *testing.T) {
	hermeticEnv(t)
	workRoot := t.TempDir()
	alphaRepo := filepath.Join(workRoot, "work", "alpha")
	gammaRepo := filepath.Join(workRoot, "work", "gamma")
	for _, r := range []string{alphaRepo, gammaRepo} {
		if err := os.MkdirAll(filepath.Join(r, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	alphaStore := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	gammaStore := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-gamma")
	gemRoot := filepath.Join(workRoot, "gorge-gemini")
	for _, d := range []string{alphaStore, gammaStore, gemRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DEJA_GEMINI_WEB_ROOT", gemRoot)
	writeClaudeFixture(t, filepath.Join(alphaStore, "alpha-h12-1.jsonl"), "alpha-h12-1", []string{
		`{"type":"user","sessionId":"alpha-h12-1","cwd":"` + filepath.ToSlash(alphaRepo) + `","timestamp":"2026-11-25T10:00:00Z","message":{"role":"user","content":"Check sharedbatchmarker flag -v handling"}}`,
		`{"type":"assistant","sessionId":"alpha-h12-1","cwd":"` + filepath.ToSlash(alphaRepo) + `","timestamp":"2026-11-25T10:01:00Z","message":{"role":"assistant","content":"Alpha handled -v and --view in filter cleanly."}}`,
	})
	writeClaudeFixture(t, filepath.Join(gammaStore, "gamma-h12-1.jsonl"), "gamma-h12-1", []string{
		`{"type":"user","sessionId":"gamma-h12-1","cwd":"` + filepath.ToSlash(gammaRepo) + `","timestamp":"2026-11-26T10:00:00Z","message":{"role":"user","content":"Check sharedbatchmarker in gamma"}}`,
		`{"type":"assistant","sessionId":"gamma-h12-1","cwd":"` + filepath.ToSlash(gammaRepo) + `","timestamp":"2026-11-26T10:01:00Z","message":{"role":"assistant","content":"Gamma newer session for sharedbatchmarker."}}`,
	})
	crvBody := "---yaml\n" +
		"id: \"gemini:unprojh1\"\n" +
		"chat_id: \"unprojh1\"\n" +
		"title: \"Unprojected Web Chat\"\n" +
		"created_at: \"2026-11-25T11:00:00Z\"\n" +
		"---\n" +
		"{#turn-1 date=\"2026-11-25T11:00:00Z\"}\n" +
		"::: turn\n::: user\nUnprojected standalone question\n:::\n::: model\nNo project recorded.\n:::\n:::\n"
	if err := os.WriteFile(filepath.Join(gemRoot, "2026-11-25-unproj.crv"), []byte(crvBody), 0o644); err != nil {
		t.Fatal(err)
	}

	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// H1: non-global --project must reject both mismatched project AND empty Target.Project.
	var buf bytes.Buffer
	if err := runInspect(dir, []string{"alpha-h12-1", "--project", "work/gamma"}, &buf); err == nil {
		t.Fatalf("expected CLI inspect --project mismatch error, got:\n%s", buf.String())
	}
	if s, ok, _ := index.FindByID(dir, "unprojh1"); !ok || s.Project != "" {
		t.Fatalf("expected unprojh1 to have empty project, ok=%v proj=%q", ok, s.Project)
	}
	buf.Reset()
	if err := runInspect(dir, []string{"unprojh1", "--project", "work/alpha"}, &buf); err == nil {
		t.Fatalf("expected CLI inspect --project work/alpha to reject empty-project session, got:\n%s", buf.String())
	}
	if _, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"unprojh1","project":"work/alpha"}`)); err == nil {
		t.Fatalf("expected MCP inspect project=work/alpha to reject empty-project session")
	}

	// H2a: `ctx <id> --filter -v` and `ctx <id> --filter --view` must NOT misroute to inspect!
	var outBuf, errBuf bytes.Buffer
	if err := runCtxIO(dir, alphaRepo, []string{"alpha-h12-1", "--filter", "-v"}, &outBuf, &errBuf); err != nil {
		t.Fatalf("ctx --filter -v misrouted or failed: %v", err)
	}
	if !strings.Contains(outBuf.String(), "verbatim turns") || !strings.Contains(outBuf.String(), `filter="-v"`) {
		t.Errorf("ctx --filter -v did not run verbatim filter:\n%s", outBuf.String())
	}
	outBuf.Reset()
	errBuf.Reset()
	if err := runCtxIO(dir, alphaRepo, []string{"alpha-h12-1", "--filter", "--view"}, &outBuf, &errBuf); err != nil {
		t.Fatalf("ctx --filter --view misrouted or failed: %v", err)
	}
	if !strings.Contains(outBuf.String(), `filter="--view"`) {
		t.Errorf("ctx --filter --view did not run verbatim filter:\n%s", outBuf.String())
	}

	// H2a: Warm daemon `/cli` `ctx <id> --view spine` must execute in 1 HTTP hit without self-POST re-entrancy!
	var cliHits atomic.Int32
	base := newMCPHTTPHandler(dir, false, "")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cli" {
			cliHits.Add(1)
		}
		base.ServeHTTP(w, r)
	}))
	defer ts.Close()
	t.Setenv(envDejaNoDaemon, "")
	t.Setenv(envDejaDaemonAddr, strings.TrimPrefix(ts.URL, "http://"))

	ctxSpineOut, err := captureRun(t, "ctx", "alpha-h12-1", "--view", "spine")
	if err != nil {
		t.Fatalf("warm daemon ctx --view spine failed: %v", err)
	}
	if !strings.Contains(ctxSpineOut, "Dialogue Spine") {
		t.Errorf("warm daemon ctx --view spine missing spine output:\n%s", ctxSpineOut)
	}
	if got := cliHits.Load(); got != 1 {
		t.Fatalf("warm daemon ctx --view spine triggered %d /cli hits (re-entrant self-POST!), want 1", got)
	}

	// H2b: Batch recall `runRecallIO` uses caller `cwd` (not server process `howCwd()`) and omits MCP environmentOnce!
	t.Chdir(gammaRepo) // Server process CWD is gammaRepo, while caller passes alphaRepo!
	outBuf.Reset()
	errBuf.Reset()
	if err := runRecallIO(dir, alphaRepo, []string{"-q", "sharedbatchmarker", "-q", "filter"}, &outBuf, &errBuf); err != nil {
		t.Fatalf("runRecallIO batch failed: %v", err)
	}
	batchText := outBuf.String()
	alphaIdx := strings.Index(batchText, "alpha-h12-1")
	gammaIdx := strings.Index(batchText, "gamma-h12-1")
	if alphaIdx < 0 || (gammaIdx >= 0 && alphaIdx > gammaIdx) {
		t.Errorf("CLI batch recall ignored caller cwd=%s (server cwd=%s) — alpha should rank first:\n%s", alphaRepo, gammaRepo, batchText)
	}
}

func TestInspectSnapshotFirstFallbackAndFresh(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-snap")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	hitPath := filepath.Join(proj, "snap-hit-001.jsonl")
	initialLines := []string{
		`{"type":"user","sessionId":"snap-hit-001","cwd":"/work/snap","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"Initial indexed prompt"}}`,
		`{"type":"assistant","sessionId":"snap-hit-001","cwd":"/work/snap","timestamp":"2026-12-01T10:01:00Z","message":{"role":"assistant","content":"Initial indexed answer."}}`,
	}
	writeClaudeFixture(t, hitPath, "snap-hit-001", initialLines)
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	var ensureCalls atomic.Int32
	origEnsure := inspectEnsureForCLIRead
	inspectEnsureForCLIRead = func(d string, fresh bool, stderr io.Writer) error {
		ensureCalls.Add(1)
		return origEnsure(d, fresh, stderr)
	}
	t.Cleanup(func() {
		inspectEnsureForCLIRead = origEnsure
	})

	// 1. Snapshot-first hit on already-indexed session skips ensureForCLIRead completely.
	var buf bytes.Buffer
	if err := runInspect(dir, []string{"snap-hit-001", "--view", "spine", "--json"}, &buf); err != nil {
		t.Fatalf("snapshot-first runInspect failed: %v", err)
	}
	if got := ensureCalls.Load(); got != 0 {
		t.Fatalf("snapshot-first hit called ensureForCLIRead %d times, want 0", got)
	}
	var hitResp inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &hitResp); err != nil {
		t.Fatal(err)
	}
	if hitResp.Spine == nil || hitResp.Spine.TotalTurns != 1 {
		t.Fatalf("unexpected snapshot-first spine: %+v", hitResp.Spine)
	}

	// 2. Invalid view / flag / role errors never trigger ensureForCLIRead (even with --fresh).
	for _, badArgs := range [][]string{
		{"snap-hit-001", "--view", "bogus"},
		{"snap-missing-999", "--view", "bogus"},
		{"snap-missing-999", "--view", "bogus", "--fresh"},
		{"snap-missing-999", "--role", "notarole", "--fresh"},
		{"snap-hit-001", "--max-chars="},
		{"snap-hit-001", "--max-chars", "0"},
		{"claude:", "--view", "session"},
	} {
		buf.Reset()
		if err := runInspect(dir, badArgs, &buf); err == nil {
			t.Fatalf("expected error for %v, got output:\n%s", badArgs, buf.String())
		}
		if got := ensureCalls.Load(); got != 0 {
			t.Fatalf("invalid args %v triggered ensureForCLIRead (%d calls)", badArgs, got)
		}
	}

	// 3. Write a brand-new unindexed session on disk:
	//    - Inspecting already-indexed snap-hit-001 still skips ensureForCLIRead (0 calls).
	//    - Inspecting missing snap-new-002 falls back to ensureForCLIRead (1 call) and finds it.
	newPath := filepath.Join(proj, "snap-new-002.jsonl")
	writeClaudeFixture(t, newPath, "snap-new-002", []string{
		`{"type":"user","sessionId":"snap-new-002","cwd":"/work/snap","timestamp":"2026-12-01T11:00:00Z","message":{"role":"user","content":"Brand new unindexed prompt"}}`,
		`{"type":"assistant","sessionId":"snap-new-002","cwd":"/work/snap","timestamp":"2026-12-01T11:01:00Z","message":{"role":"assistant","content":"Brand new unindexed answer."}}`,
	})
	bump := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(newPath, bump, bump)

	buf.Reset()
	if err := runInspect(dir, []string{"snap-hit-001", "--view", "session"}, &buf); err != nil {
		t.Fatalf("repeat snapshot-first inspect failed: %v", err)
	}
	if got := ensureCalls.Load(); got != 0 {
		t.Fatalf("repeat snapshot-first hit called ensureForCLIRead %d times, want 0", got)
	}

	buf.Reset()
	if err := runInspect(dir, []string{"snap-new-002", "--view", "spine", "--json"}, &buf); err != nil {
		t.Fatalf("fallback inspect on newly written session failed: %v", err)
	}
	if got := ensureCalls.Load(); got != 1 {
		t.Fatalf("missing-session fallback called ensureForCLIRead %d times, want 1", got)
	}
	var newResp inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &newResp); err != nil {
		t.Fatal(err)
	}
	if newResp.Spine == nil || newResp.Spine.TotalTurns != 1 || newResp.Spine.Turns[0].UserPrompt != "Brand new unindexed prompt" {
		t.Fatalf("unexpected fallback spine for snap-new-002: %+v", newResp.Spine)
	}

	// 4. Append a 2nd turn to already-indexed snap-hit-001:
	//    - Without --fresh: snapshot-first returns cached 1-turn snapshot with 0 new ensureForCLIRead calls.
	//    - With --fresh: forces ensureForCLIRead before inspect.Run and surfaces Turn 2.
	updatedLines := append(slices.Clone(initialLines),
		`{"type":"user","sessionId":"snap-hit-001","cwd":"/work/snap","timestamp":"2026-12-01T10:05:00Z","message":{"role":"user","content":"Appended live turn 2"}}`,
		`{"type":"assistant","sessionId":"snap-hit-001","cwd":"/work/snap","timestamp":"2026-12-01T10:06:00Z","message":{"role":"assistant","content":"Freshly indexed turn 2 reply."}}`,
	)
	writeClaudeFixture(t, hitPath, "snap-hit-001", updatedLines)
	bump2 := time.Now().Add(4 * time.Second)
	_ = os.Chtimes(hitPath, bump2, bump2)

	buf.Reset()
	if err := runInspect(dir, []string{"snap-hit-001", "--view", "spine", "--json"}, &buf); err != nil {
		t.Fatal(err)
	}
	if got := ensureCalls.Load(); got != 1 {
		t.Fatalf("snapshot-first hit after append called ensureForCLIRead (got %d, want still 1)", got)
	}
	var staleResp inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &staleResp); err != nil {
		t.Fatal(err)
	}
	if staleResp.Spine == nil || staleResp.Spine.TotalTurns != 1 {
		t.Fatalf("expected 1 turn from cached snapshot before --fresh, got %+v", staleResp.Spine)
	}

	buf.Reset()
	if err := runInspect(dir, []string{"snap-hit-001", "--view", "spine", "--fresh", "--json"}, &buf); err != nil {
		t.Fatalf("runInspect --fresh failed: %v", err)
	}
	if got := ensureCalls.Load(); got != 2 {
		t.Fatalf("--fresh ensureCalls = %d, want 2", got)
	}
	var freshResp inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &freshResp); err != nil {
		t.Fatal(err)
	}
	if freshResp.Spine == nil || freshResp.Spine.TotalTurns != 2 || freshResp.Spine.Turns[1].AssistantAnswer != "Freshly indexed turn 2 reply." {
		t.Fatalf("expected 2 turns after --fresh, got %+v", freshResp.Spine)
	}
}

func TestInspectCLIFullMaxCharsMidTurnProseAndPaging(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-u6cli")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	longArchitectureBlock := "ARCHITECTURAL_DETAIL_START " + strings.Repeat("segment-generation-invariants ", 45) + "ARCHITECTURAL_DETAIL_END"
	lines := []string{
		`{"type":"user","sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:00:00Z","message":{"role":"user","content":"Pre-compaction setup"}}`,
		`{"type":"assistant","sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:01:00Z","message":{"role":"assistant","content":"Setup complete."}}`,
		`{"type":"user","isCompactSummary":true,"sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:02:00Z","message":{"role":"user","content":"Compaction Milestone One"}}`,
		`{"type":"user","isCompactSummary":true,"sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:03:00Z","message":{"role":"user","content":"Compaction Milestone Two"}}`,
		`{"type":"user","sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:04:00Z","message":{"role":"user","content":"Document invariants and verify"}}`,
		`{"type":"assistant","sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:05:00Z","message":{"role":"assistant","content":"` + longArchitectureBlock + `"}}`,
		`{"type":"assistant","sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:06:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test ./internal/inspect/..."}}]}}`,
		`{"type":"user","sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:06:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":false,"content":"ok"}]}}`,
		`{"type":"assistant","sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:07:00Z","message":{"role":"assistant","content":"Done."}}`,
		`{"type":"user","sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:08:00Z","message":{"role":"user","content":"Second live turn"}}`,
		`{"type":"assistant","sessionId":"u6-cli-001","cwd":"/work/u6cli","timestamp":"2026-12-02T10:09:00Z","message":{"role":"assistant","content":"All green."}}`,
	}
	writeClaudeFixture(t, filepath.Join(proj, "u6-cli-001.jsonl"), "u6-cli-001", lines)
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// Registry parity check for inspectFlags vs commandSpecs["inspect"].
	spec, ok := commandSpecFor("inspect")
	if !ok {
		t.Fatal("commandSpecFor(\"inspect\") missing")
	}
	if !slices.Equal(spec.FlagNames(), inspectFlags) {
		t.Fatalf("inspect commandSpec flags = %v, want %v", spec.FlagNames(), inspectFlags)
	}

	// 1. Timeline default (400-rune clip) vs --max-chars=520 vs --full.
	var buf bytes.Buffer
	if err := runInspect(dir, []string{"u6-cli-001", "--view", "timeline", "--role", "assistant", "--json"}, &buf); err != nil {
		t.Fatal(err)
	}
	var tlDef inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &tlDef); err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(tlDef.Timeline.Items[1].Summary) != 401 {
		t.Fatalf("default timeline summary runes = %d, want 401", utf8.RuneCountInString(tlDef.Timeline.Items[1].Summary))
	}

	buf.Reset()
	if err := runInspect(dir, []string{"u6-cli-001", "--view", "timeline", "--role", "assistant", "--max-chars=520", "--json"}, &buf); err != nil {
		t.Fatal(err)
	}
	var tl520 inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &tl520); err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(tl520.Timeline.Items[1].Summary) != 521 {
		t.Fatalf("--max-chars=520 timeline summary runes = %d, want 521", utf8.RuneCountInString(tl520.Timeline.Items[1].Summary))
	}

	buf.Reset()
	if err := runInspect(dir, []string{"u6-cli-001", "--view", "timeline", "--role", "assistant", "--full", "--json"}, &buf); err != nil {
		t.Fatal(err)
	}
	var tlFull inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &tlFull); err != nil {
		t.Fatal(err)
	}
	if tlFull.Timeline.Items[1].Summary != longArchitectureBlock {
		t.Fatalf("--full timeline summary lost content: got len=%d, want %d", len(tlFull.Timeline.Items[1].Summary), len(longArchitectureBlock))
	}

	// 2. Spine text mode with --full preserves both mid-turn prose AND trailing "Done." without 1200-char clip.
	buf.Reset()
	if err := runInspect(dir, []string{"u6-cli-001", "--view", "spine", "--full"}, &buf); err != nil {
		t.Fatal(err)
	}
	spineFullText := buf.String()
	for _, want := range []string{"ARCHITECTURAL_DETAIL_START", "ARCHITECTURAL_DETAIL_END", "Done."} {
		if !strings.Contains(spineFullText, want) {
			t.Errorf("spine --full missing %q:\n%s", want, spineFullText)
		}
	}
	if strings.Contains(spineFullText, "clipped at") {
		t.Errorf("spine --full should not clip non-TTY text:\n%s", spineFullText)
	}

	// 3. Paged state (--limit 1, then --offset 1 --limit 1) and paged compactions (--limit 1).
	buf.Reset()
	if err := runInspect(dir, []string{"u6-cli-001", "--view", "state", "--limit", "1", "--json"}, &buf); err != nil {
		t.Fatal(err)
	}
	var stPage1 inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &stPage1); err != nil {
		t.Fatal(err)
	}
	if stPage1.Completeness != inspect.CompletenessTruncated || stPage1.NextCursor != "offset=1" || len(stPage1.State.LiveTail) != 1 {
		t.Fatalf("unexpected state page 1: completeness=%q next=%q tail=%d", stPage1.Completeness, stPage1.NextCursor, len(stPage1.State.LiveTail))
	}
	if !strings.Contains(stPage1.State.LiveTail[0].AssistantAnswer, "ARCHITECTURAL_DETAIL_END\n\nDone.") {
		t.Errorf("state LiveTail[0] lost mid-turn prose before Done.: %q", stPage1.State.LiveTail[0].AssistantAnswer)
	}

	buf.Reset()
	if err := runInspect(dir, []string{"u6-cli-001", "--view", "compactions", "--limit", "1", "--offset", "1", "--json"}, &buf); err != nil {
		t.Fatal(err)
	}
	var compPage2 inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &compPage2); err != nil {
		t.Fatal(err)
	}
	if compPage2.Completeness != inspect.CompletenessComplete || compPage2.NextCursor != "" || len(compPage2.Compactions.Compactions) != 1 || compPage2.Compactions.Compactions[0].SummaryText != "Compaction Milestone Two" {
		t.Fatalf("unexpected compactions page 2: %+v (comp=%+v)", compPage2, compPage2.Compactions)
	}
}

func TestInspectFreshBypassesDaemonNoAutoIndexAndKeepFresh(t *testing.T) {
	hermeticEnv(t)
	if !daemonBypassedFor("inspect", []string{"abc", "--fresh"}) {
		t.Fatal("expected daemonBypassedFor(inspect, --fresh) = true")
	}
	if !daemonBypassedFor("ctx", []string{"abc", "--view", "spine", "--fresh"}) {
		t.Fatal("expected daemonBypassedFor(ctx, --fresh) = true")
	}
	if !ctxArgsHaveInspectView([]string{"abc", "--max-chars", "500", "--view", "timeline"}) {
		t.Fatal("expected ctxArgsHaveInspectView to skip --max-chars value and detect --view")
	}

	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-fresh")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	p1 := filepath.Join(proj, "fresh-001.jsonl")
	baseLines := []string{
		`{"type":"user","sessionId":"fresh-001","cwd":"/work/fresh","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"Turn 1 prompt"}}`,
		`{"type":"assistant","sessionId":"fresh-001","cwd":"/work/fresh","timestamp":"2026-12-01T10:01:00Z","message":{"role":"assistant","content":"Turn 1 answer."}}`,
	}
	writeClaudeFixture(t, p1, "fresh-001", baseLines)
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// 1. Even under DEJA_NO_AUTO_INDEX=1, explicit --fresh refreshes and sees appended Turn 2.
	t.Setenv("DEJA_NO_AUTO_INDEX", "1")
	moreLines := append(slices.Clone(baseLines),
		`{"type":"user","sessionId":"fresh-001","cwd":"/work/fresh","timestamp":"2026-12-01T10:05:00Z","message":{"role":"user","content":"Turn 2 prompt"}}`,
		`{"type":"assistant","sessionId":"fresh-001","cwd":"/work/fresh","timestamp":"2026-12-01T10:06:00Z","message":{"role":"assistant","content":"Turn 2 answer."}}`,
	)
	writeClaudeFixture(t, p1, "fresh-001", moreLines)
	bump := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(p1, bump, bump)

	var buf bytes.Buffer
	if err := runInspectIO(dir, "", []string{"fresh-001", "--view", "spine", "--fresh", "--json"}, &buf, io.Discard); err != nil {
		t.Fatalf("inspect --fresh under DEJA_NO_AUTO_INDEX=1 failed: %v", err)
	}
	var resp inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Spine == nil || resp.Spine.TotalTurns != 2 {
		t.Fatalf("expected 2 turns after --fresh under DEJA_NO_AUTO_INDEX=1, got %+v", resp.Spine)
	}

	// 2. Inside an active KeepFresh window (warm daemon), ErrSessionNotFound still
	//    triggers synchronous index.Ensure and resolves a brand-new session.
	t.Setenv("DEJA_NO_AUTO_INDEX", "")
	stopKeep := index.KeepFresh(dir, 15*time.Second, nil, nil)
	t.Cleanup(stopKeep)

	p2 := filepath.Join(proj, "fresh-new-002.jsonl")
	writeClaudeFixture(t, p2, "fresh-new-002", []string{
		`{"type":"user","sessionId":"fresh-new-002","cwd":"/work/fresh","timestamp":"2026-12-01T11:00:00Z","message":{"role":"user","content":"Warm daemon new session"}}`,
		`{"type":"assistant","sessionId":"fresh-new-002","cwd":"/work/fresh","timestamp":"2026-12-01T11:01:00Z","message":{"role":"assistant","content":"Warm daemon reply."}}`,
	})
	bump2 := time.Now().Add(4 * time.Second)
	_ = os.Chtimes(p2, bump2, bump2)

	buf.Reset()
	if err := runInspectIO(dir, "", []string{"fresh-new-002", "--view", "spine", "--json"}, &buf, io.Discard); err != nil {
		t.Fatalf("ErrSessionNotFound fallback inside KeepFresh failed: %v", err)
	}
	var resp2 inspect.Response
	if err := json.Unmarshal(buf.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if resp2.Spine == nil || resp2.Spine.TotalTurns != 1 || resp2.Spine.Turns[0].UserPrompt != "Warm daemon new session" {
		t.Fatalf("unexpected KeepFresh fallback spine: %+v", resp2.Spine)
	}
}
