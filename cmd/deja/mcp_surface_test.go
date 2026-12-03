package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/evidence"
	"github.com/vshulcz/deja-vu/internal/hookengine"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/usage"
)

func TestMCPToolsListSchemaHasHeadroomAndDeclaresAllProperties(t *testing.T) {
	hermeticEnv(t)
	resp := driveMCP(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	res := resp[0]["result"].(map[string]any)
	tools := res["tools"].([]any)
	payload, err := json.Marshal(tools)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("tools/list serialized size = %d bytes (budget = %d, headroom = %d)", len(payload), mcpToolsListCharBudget, mcpToolsListCharBudget-len(payload))
	if len(payload) > mcpToolsListCharBudget-100 {
		t.Fatalf("tools/list size %d leaves <100 B headroom below %d", len(payload), mcpToolsListCharBudget)
	}

	tool := tools[0].(map[string]any)
	schema := tool["inputSchema"].(map[string]any)
	props := schema["properties"].(map[string]any)
	for _, want := range []string{"mode", "q", "qs", "view", "harness", "project", "limit", "offset", "filter"} {
		if _, ok := props[want]; !ok {
			t.Errorf("deja tool schema missing property %q", want)
		}
	}
	qsProp := props["qs"].(map[string]any)
	if qsProp["type"] != "array" {
		t.Errorf("qs type = %v, want array", qsProp["type"])
	}
	projProp := props["project"].(map[string]any)
	if desc, _ := projProp["description"].(string); !strings.Contains(desc, "*") {
		t.Errorf("project description should mention \"*\" for all projects, got %q", desc)
	}
}

func TestPlainFrameOverheadReclaims221BytesAndGuardsUserRule(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-app")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	// Seed 20 sessions with a user rule in the first session and verbose bodies
	// so the framed recall fills the entire 4 KB budget.
	for i := range 20 {
		sid := fmt.Sprintf("rule-sess-%02d", i)
		userMsg := fmt.Sprintf("quartzcache shard tuning attempt %d. %s", i, strings.Repeat("details ", 45))
		if i == 0 {
			userMsg = "Always run `make check-quartzcache` before merging changes to quartzcache. " + strings.Repeat("details ", 40)
		}
		writeClaudeFixture(t, filepath.Join(proj, sid+".jsonl"), sid, []string{
			fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/app","timestamp":"2026-10-%02dT10:00:00Z","message":{"role":"user","content":%q}}`, sid, i+1, userMsg),
			fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":"/work/app","timestamp":"2026-10-%02dT10:01:00Z","message":{"role":"assistant","content":%q}}`, sid, i+1, "Resolved quartzcache tuning with bounded backoff. "+strings.Repeat("trace ", 40)),
		})
	}
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// Plain recall (no user rule in scope because cwd != /work/app) uses PlainFrameOverhead (282 B).
	plainOut, err := callMCPTool(dir, "recall", json.RawMessage(`{"query":"quartzcache","limit":20}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(plainOut, hookengine.FrameHeader) {
		t.Errorf("expected plain FrameHeader when no user rule appears:\n%.300s", plainOut)
	}
	if len(plainOut) > recallMCPBudget {
		t.Errorf("plain recall len = %d > %d", len(plainOut), recallMCPBudget)
	}

	// With cwd inside /work/app so UserRule triggers RuleFrameHeader (503 B),
	// total framed output must STILL remain strictly <= recallMCPBudget (4096 B).
	workApp := filepath.Join(t.TempDir(), "work", "app")
	if err := os.MkdirAll(workApp, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workApp)
	ruleOut, err := callMCPTool(dir, "recall", json.RawMessage(`{"query":"quartzcache","limit":20}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(ruleOut) > recallMCPBudget {
		t.Errorf("user-rule recall len = %d exceeds recallMCPBudget %d", len(ruleOut), recallMCPBudget)
	}
	if strings.Contains(ruleOut, evidence.LabelUserRule) && !strings.HasPrefix(ruleOut, hookengine.RuleFrameHeader) {
		t.Errorf("user-rule recall missing RuleFrameHeader:\n%.300s", ruleOut)
	}
}

func TestProgressive4KBRecallPacksTenHitsWithTurnTOCAndOutcomeBadge(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-app")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 10; i++ {
		sid := fmt.Sprintf("prog-%02d", i)
		lines := []string{
			fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/app","timestamp":"2026-10-%02dT10:00:00Z","message":{"role":"user","content":"Fix obsidianqueue backpressure panic in worker pool #%d"}}`, sid, i, i),
			fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":"/work/app","timestamp":"2026-10-%02dT10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test ./pkg/obsidianqueue"}}]}}`, sid, i),
			fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/app","timestamp":"2026-10-%02dT10:01:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"--- FAIL: TestBackpressure\nerror: exit status 1"}]}}`, sid, i),
			fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":"/work/app","timestamp":"2026-10-%02dT10:02:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"e1","name":"Edit","input":{"file_path":"/work/app/pkg/obsidianqueue/pool.go","old_string":"cap := 1","new_string":"cap := 64"}}]}}`, sid, i),
			fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":"/work/app","timestamp":"2026-10-%02dT10:03:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c2","name":"Bash","input":{"command":"go test ./pkg/obsidianqueue"}}]}}`, sid, i),
			fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/app","timestamp":"2026-10-%02dT10:03:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c2","is_error":false,"content":"ok  pkg/obsidianqueue 0.12s"}]}}`, sid, i),
			fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":"/work/app","timestamp":"2026-10-%02dT10:04:00Z","message":{"role":"assistant","content":"Fixed obsidianqueue backpressure by raising channel capacity to 64 and verified tests pass (session %d)."}}`, sid, i, i),
		}
		writeClaudeFixture(t, filepath.Join(proj, sid+".jsonl"), sid, lines)
	}
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	var served int
	out, err := callMCPToolServed(dir, "deja", json.RawMessage(`{"mode":"recall","q":"obsidianqueue"}`), &served)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > recallMCPBudget {
		t.Fatalf("progressive recall len = %d > %d:\n%s", len(out), recallMCPBudget, out)
	}
	if served != 10 {
		t.Fatalf("expected all 10 hits to fit without PageFull starvation, got served=%d:\n%s", served, out)
	}
	if strings.Contains(out, "(page full)") {
		t.Errorf("10 hits should fit without (page full):\n%s", out)
	}
	for i := 1; i <= 10; i++ {
		if !strings.Contains(out, fmt.Sprintf("\n%d. [", i)) {
			t.Errorf("missing hit #%d in progressive recall:\n%s", i, out)
		}
	}
	// Rich cards #1-#2 should carry outcome badge + Engelbart Turn-TOC + offset=K/N.
	if !strings.Contains(out, "[verified]") {
		t.Errorf("expected outcome badge [verified] on rich hits:\n%s", out)
	}
	if !strings.Contains(out, ":err") || !strings.Contains(out, ":edit") || !strings.Contains(out, ":fix") {
		t.Errorf("expected Engelbart Turn-TOC landmarks (:err/:edit/:fix) on rich hits:\n%s", out)
	}
	if !strings.Contains(out, "offset=0/8") {
		t.Errorf("expected offset=K/N coordinate on rich hits:\n%s", out)
	}
}

func TestMCPRecallBatchQueriesDedupInlineOpsPolicyAndEventRoom(t *testing.T) {
	hermeticEnv(t)
	alpha := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	beta := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-beta")
	if err := os.MkdirAll(alpha, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(beta, 0o755); err != nil {
		t.Fatal(err)
	}

	// Shared session matches both "zephyrpool" and "raftquorum".
	writeClaudeFixture(t, filepath.Join(alpha, "shared-1.jsonl"), "shared-1", []string{
		`{"type":"user","sessionId":"shared-1","cwd":"/work/alpha","timestamp":"2026-10-10T10:00:00Z","message":{"role":"user","content":"Tune zephyrpool and raftquorum heartbeat intervals"}}`,
		`{"type":"assistant","sessionId":"shared-1","cwd":"/work/alpha","timestamp":"2026-10-10T10:01:00Z","message":{"role":"assistant","content":"We set zephyrpool max idle to 16 and raftquorum heartbeat to 250ms."}}`,
	})
	// Distinct command session in beta matching "raftquorum" in a command.
	writeClaudeFixture(t, filepath.Join(beta, "beta-cmd.jsonl"), "beta-cmd", []string{
		`{"type":"user","sessionId":"beta-cmd","cwd":"/work/beta","timestamp":"2026-10-11T10:00:00Z","message":{"role":"user","content":"Run quorum check"}}`,
		`{"type":"assistant","sessionId":"beta-cmd","cwd":"/work/beta","timestamp":"2026-10-11T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test -run TestRaftQuorumCheck ./pkg/raftquorum"}}]}}`,
		`{"type":"user","sessionId":"beta-cmd","cwd":"/work/beta","timestamp":"2026-10-11T10:01:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":false,"content":"ok"}]}}`,
	})
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// Batch call via qs[] with independent inline operators; auto-mode should also dispatch to recall.
	var served int
	out, err := callMCPToolServed(dir, "deja", json.RawMessage(`{"qs":["zephyrpool","role:command raftquorum proj:*"]}`), &served)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > recallMCPBudget {
		t.Fatalf("batch recall len = %d > %d:\n%s", len(out), recallMCPBudget, out)
	}
	if strings.Count(out, "<deja-recall>") != 1 || strings.Count(out, "</deja-recall>") != 1 {
		t.Fatalf("batch recall must share exactly one recall frame:\n%s", out)
	}
	if !strings.Contains(out, "### Q1:") || !strings.Contains(out, "### Q2:") {
		t.Fatalf("expected Q1 and Q2 sections in batch recall:\n%s", out)
	}
	if !strings.Contains(out, "shared-1") || !strings.Contains(out, "beta-cmd") {
		t.Fatalf("expected both shared-1 and beta-cmd in batch recall:\n%s", out)
	}
	if strings.Count(out, "shared-1") > 1 {
		t.Errorf("shared-1 should be deduplicated across batch queries:\n%s", out)
	}

	// Verify per-sub-query usage recording (2 events, each within usage.EventRoom).
	rawUsage, err := os.ReadFile(usage.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	var events int
	for line := range strings.SplitSeq(strings.TrimSpace(string(rawUsage)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		events++
		if len(line) > usage.EventRoom {
			t.Errorf("usage event len %d > EventRoom %d", len(line), usage.EventRoom)
		}
	}
	if events < 2 {
		t.Errorf("expected per-sub-query usage events (>=2), got %d", events)
	}

	// #6071: restricted client cannot bypass project scope via inline proj:* or proj:work/beta inside qs[].
	polFile := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(polFile, []byte(`{"clients":{"restricted":{"access":"read","projects":["work/alpha"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polFile)
	t.Setenv("DEJA_CLIENT", "restricted")
	if _, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"recall","qs":["zephyrpool","raftquorum proj:*"]}`)); err == nil {
		t.Fatalf("expected #6071 denial for proj:* inside qs[]")
	}
	if _, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"recall","qs":["zephyrpool","raftquorum proj:work/beta"]}`)); err == nil {
		t.Fatalf("expected #6071 denial for proj:work/beta inside qs[]")
	}
	if _, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"recall","qs":["zephyrpool proj:work/alpha","raftquorum proj:work/alpha"]}`)); err != nil {
		t.Fatalf("expected allowed qs[] within client project scope, got: %v", err)
	}
}
