package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vshulcz/deja-vu/internal/evidence"
	"github.com/vshulcz/deja-vu/internal/hookengine"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestMCPRecallRuleFrameBudgetReRenderDoesNotReSearch(t *testing.T) {
	hermeticEnv(t)
	workApp := filepath.Join(t.TempDir(), "work", "rerender")
	if err := os.MkdirAll(workApp, 0o755); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-rerender")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		sid := fmt.Sprintf("rr-sess-%02d", i)
		userMsg := fmt.Sprintf("topazledger shard tuning attempt %d. %s", i, strings.Repeat("details ", 45))
		if i == 19 {
			userMsg = "Always run `make check-topazledger` before merging changes to topazledger.\n" + strings.Repeat("details ", 40)
		}
		writeClaudeFixture(t, filepath.Join(proj, sid+".jsonl"), sid, []string{
			fmt.Sprintf(`{"type":"user","entrypoint":"cli","sessionId":%q,"cwd":%q,"timestamp":"2026-10-%02dT10:00:00Z","message":{"role":"user","content":%q}}`, sid, workApp, i+1, userMsg),
			fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":%q,"timestamp":"2026-10-%02dT10:01:00Z","message":{"role":"assistant","content":%q}}`, sid, workApp, i+1, "Resolved topazledger tuning with bounded backoff. "+strings.Repeat("trace ", 40)),
		})
	}
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	t.Chdir(workApp)

	searches := countRecallSearches(t)
	out, err := callMCPTool(dir, "recall", json.RawMessage(`{"query":"topazledger","project":"*","limit":20}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > recallMCPBudget {
		t.Fatalf("user-rule recall len = %d exceeds recallMCPBudget %d", len(out), recallMCPBudget)
	}
	if !strings.Contains(out, evidence.LabelUserRule) || !strings.HasPrefix(out, hookengine.RuleFrameHeader) {
		t.Fatalf("expected user-rule label and RuleFrameHeader:\n%.400s", out)
	}
	if *searches != 1 {
		t.Fatalf("budget re-render ran %d searches, want 1 (must re-render cached hits)", *searches)
	}
}

func TestProjectFirstRecallReusesFullRelevancePoolAndSkipsPass2Embed(t *testing.T) {
	hermeticEnv(t)
	base := t.TempDir()
	projA := filepath.Join(base, "work", "projA")
	projB := filepath.Join(base, "work", "projB")
	for _, d := range []string{projA, projB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	storeA := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-projA")
	storeB := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-projB")
	for _, d := range []string{storeA, storeB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Neither session holds 3 of the 4 words, forcing TierRelevance with no unread pool.
	writeClaudeFixture(t, filepath.Join(storeA, "a-rel.jsonl"), "a-rel", []string{
		fmt.Sprintf(`{"type":"user","sessionId":"a-rel","cwd":%q,"timestamp":"2026-10-10T10:00:00Z","message":{"role":"user","content":"Check opalqueue shard metrics"}}`, projA),
		fmt.Sprintf(`{"type":"assistant","sessionId":"a-rel","cwd":%q,"timestamp":"2026-10-10T10:01:00Z","message":{"role":"assistant","content":"Fixed opalqueue shard backpressure."}}`, projA),
	})
	writeClaudeFixture(t, filepath.Join(storeB, "b-rel.jsonl"), "b-rel", []string{
		fmt.Sprintf(`{"type":"user","sessionId":"b-rel","cwd":%q,"timestamp":"2026-10-12T10:00:00Z","message":{"role":"user","content":"Check emeraldcache flux eviction"}}`, projB),
		fmt.Sprintf(`{"type":"assistant","sessionId":"b-rel","cwd":%q,"timestamp":"2026-10-12T10:01:00Z","message":{"role":"assistant","content":"Fixed emeraldcache flux eviction."}}`, projB),
	})
	// Thin exact match in projA (< thinAND) to exercise Pass 2 default branch.
	writeClaudeFixture(t, filepath.Join(storeA, "a-thin.jsonl"), "a-thin", []string{
		fmt.Sprintf(`{"type":"user","sessionId":"a-thin","cwd":%q,"timestamp":"2026-10-11T10:00:00Z","message":{"role":"user","content":"Tune garnetpool timeout"}}`, projA),
		fmt.Sprintf(`{"type":"assistant","sessionId":"a-thin","cwd":%q,"timestamp":"2026-10-11T10:01:00Z","message":{"role":"assistant","content":"Set garnetpool timeout to 5s."}}`, projA),
	})
	writeClaudeFixture(t, filepath.Join(storeB, "b-thin.jsonl"), "b-thin", []string{
		fmt.Sprintf(`{"type":"user","sessionId":"b-thin","cwd":%q,"timestamp":"2026-10-13T10:00:00Z","message":{"role":"user","content":"Tune garnetpool timeout"}}`, projB),
		fmt.Sprintf(`{"type":"assistant","sessionId":"b-thin","cwd":%q,"timestamp":"2026-10-13T10:01:00Z","message":{"role":"assistant","content":"Set garnetpool timeout to 9s."}}`, projB),
	})

	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	t.Chdir(projA)

	// 1. Full relevance pool (Unread == nil) should run only 1 search and still put projA first.
	searches := countRecallSearches(t)
	_, _, _, ids, _, err := recallTextResultFrom(dir, "opalqueue emeraldcache shard flux", "", 5, 0, 8000)
	if err != nil {
		t.Fatal(err)
	}
	if *searches != 1 {
		t.Errorf("full relevance pool ran %d searches, want 1", *searches)
	}
	if len(ids) == 0 || ids[0] != "a-rel" {
		t.Errorf("expected projA hit a-rel first, got %v", ids)
	}

	// 2. When Pass 2 runs (thin exact match) with an embed endpoint configured,
	// Pass 2 must have NoEmbed=true and never fire a second embed HTTP request.
	var embedCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embedCalls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	t.Setenv("DEJA_EMBED_URL", srv.URL)
	if _, _, _, _, _, err := recallTextResultFrom(dir, "garnetpool timeout", "", 5, 0, 8000); err != nil {
		t.Fatal(err)
	}
	if n := embedCalls.Load(); n > 1 {
		t.Errorf("project-first Pass 2 fired duplicate embed HTTP calls: got %d, want <= 1", n)
	}
}

func TestAttachAnswersFindsMidSessionTurnInsteadOfMessages0(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-midturn")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	// Multi-turn session: Turn 0 is unrelated opening chatter; Turn 1 is the actual
	// matched Q->A; Turn 2 is a command-only match whose answer lives in Turn 2's reply.
	writeClaudeFixture(t, filepath.Join(proj, "mid-1.jsonl"), "mid-1", []string{
		`{"type":"user","sessionId":"mid-1","cwd":"/work/midturn","timestamp":"2026-10-10T10:00:00Z","message":{"role":"user","content":"Hello, let us inspect the repo layout today."}}`,
		`{"type":"assistant","sessionId":"mid-1","cwd":"/work/midturn","timestamp":"2026-10-10T10:00:30Z","message":{"role":"assistant","content":"We chose to keep the opening layout unchanged."}}`,
		`{"type":"user","sessionId":"mid-1","cwd":"/work/midturn","timestamp":"2026-10-10T10:05:00Z","message":{"role":"user","content":"Why did obsidianflux fail under load?"}}`,
		`{"type":"assistant","sessionId":"mid-1","cwd":"/work/midturn","timestamp":"2026-10-10T10:06:00Z","message":{"role":"assistant","content":"Root cause was missing ReadHeaderTimeout; fixed by setting ReadHeaderTimeout to 5s."}}`,
		`{"type":"user","sessionId":"mid-1","cwd":"/work/midturn","timestamp":"2026-10-10T10:10:00Z","message":{"role":"user","content":"Now check the retry worker."}}`,
		`{"type":"assistant","sessionId":"mid-1","cwd":"/work/midturn","timestamp":"2026-10-10T10:10:10Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test -run TestAmberRetryJitter ./pkg/retry"}}]}}`,
		`{"type":"user","sessionId":"mid-1","cwd":"/work/midturn","timestamp":"2026-10-10T10:10:20Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":false,"content":"ok"}]}}`,
		`{"type":"assistant","sessionId":"mid-1","cwd":"/work/midturn","timestamp":"2026-10-10T10:11:00Z","message":{"role":"assistant","content":"Fixed by adding full jitter to the retry backoff timer."}}`,
	})
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// Query 1: matches Turn 1 user question -> must attach Turn 1's ReadHeaderTimeout fix, not Turn 0's reply.
	r1, err := rankRecallInFor(dir, "/work/midturn", "obsidianflux", "", "*", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(r1.hits) == 0 {
		t.Fatal("expected hit for obsidianflux")
	}
	search.RenderSnippets(r1.hits, r1.o, -1)
	attachAnswers(dir, r1.hits)
	joined1 := strings.Join(r1.hits[0].Snippets, "\n")
	if !strings.Contains(joined1, "→ ") || !strings.Contains(joined1, "ReadHeaderTimeout") {
		t.Errorf("expected mid-session Turn 1 answer attached, got snippets:\n%s", joined1)
	}
	if strings.Contains(joined1, "opening layout unchanged") {
		t.Errorf("attachAnswers wrongly attached Turn 0 opening answer:\n%s", joined1)
	}

	// Query 2: matches Turn 2 command only (no user message matches TestAmberRetryJitter) ->
	// must resolve enclosing Turn 2 user turn and attach Turn 2's jitter fix!
	r2, err := rankRecallInFor(dir, "/work/midturn", "role:command TestAmberRetryJitter", "", "*", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(r2.hits) == 0 {
		t.Fatal("expected hit for TestAmberRetryJitter")
	}
	search.RenderSnippets(r2.hits, r2.o, -1)
	attachAnswers(dir, r2.hits)
	joined2 := strings.Join(r2.hits[0].Snippets, "\n")
	if !strings.Contains(joined2, "→ ") || !strings.Contains(joined2, "jitter") {
		t.Errorf("expected enclosing Turn 2 answer attached for command-matched hit, got snippets:\n%s", joined2)
	}
}
