package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
)

func parseStrictTestPolicyJSON(raw string) (policy.Policy, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var pol policy.Policy
	if err := dec.Decode(&pol); err != nil {
		return policy.Policy{}, err
	}
	if dec.More() {
		return policy.Policy{}, os.ErrInvalid
	}
	return pol, nil
}

func writeStrictTestPolicy(t *testing.T, raw string) string {
	t.Helper()
	if _, err := parseStrictTestPolicyJSON(raw); err != nil {
		t.Fatalf("invalid test policy JSON: %v\n%s", err, raw)
	}
	polFile := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(polFile, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polFile)
	return polFile
}

func seedMCPInspectFixture(t *testing.T) string {
	t.Helper()
	hermeticEnv(t)
	alpha := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	beta := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-beta")
	for _, d := range []string{alpha, beta} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeClaudeFixture(t, filepath.Join(alpha, "mcp-insp-parent.jsonl"), "mcp-insp-parent", []string{
		`{"type":"user","sessionId":"mcp-insp-parent","cwd":"/work/alpha","timestamp":"2026-11-25T09:00:00Z","message":{"role":"user","content":"Design shard failover protocol"}}`,
		`{"type":"assistant","sessionId":"mcp-insp-parent","cwd":"/work/alpha","timestamp":"2026-11-25T09:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test ./pkg/shard"}}]}}`,
		`{"type":"user","sessionId":"mcp-insp-parent","cwd":"/work/alpha","timestamp":"2026-11-25T09:01:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"panic: shard lease expired"}]}}`,
		`{"type":"assistant","sessionId":"mcp-insp-parent","cwd":"/work/alpha","timestamp":"2026-11-25T09:02:00Z","message":{"role":"assistant","content":"[Thinking]\nchecking lease ttl\n\nSwitched lease renewal to 5s heartbeat."}}`,
		`{"type":"user","isCompactSummary":true,"sessionId":"mcp-insp-parent","cwd":"/work/alpha","timestamp":"2026-11-25T09:03:00Z","message":{"role":"user","content":"Milestone A: shard heartbeat settled at 5s."}}`,
		`{"type":"user","sessionId":"mcp-insp-parent","cwd":"/work/alpha","timestamp":"2026-11-25T09:04:00Z","message":{"role":"user","content":"Add integration test for leader failover"}}`,
		`{"type":"assistant","sessionId":"mcp-insp-parent","cwd":"/work/alpha","timestamp":"2026-11-25T09:05:00Z","content":"Added TestShardLeaderFailover.","message":{"role":"assistant","content":"Added TestShardLeaderFailover."}}`,
	})
	writeClaudeFixture(t, filepath.Join(beta, "mcp-insp-secret.jsonl"), "mcp-insp-secret", []string{
		`{"type":"user","sessionId":"mcp-insp-secret","cwd":"/work/beta","timestamp":"2026-11-25T09:10:00Z","message":{"role":"user","content":"Confidential beta project plan"}}`,
		`{"type":"assistant","sessionId":"mcp-insp-secret","cwd":"/work/beta","timestamp":"2026-11-25T09:11:00Z","message":{"role":"assistant","content":"Kept strictly inside work/beta."}}`,
	})
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMCPInspectModesAliasesJSONAndTelemetry(t *testing.T) {
	dir := seedMCPInspectFixture(t)

	// 1. Default mode="inspect" returns framed compact markdown and sets served=1.
	var served int
	out, err := callMCPToolServed(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"mcp-insp-parent"}`), &served)
	if err != nil {
		t.Fatalf("mcp inspect session failed: %v", err)
	}
	if served != 1 {
		t.Errorf("served = %d, want 1", served)
	}
	if !strings.Contains(out, "<deja-recall>") || !strings.Contains(out, "deja inspect [claude] mcp-insp-parent · view=session") {
		t.Errorf("unexpected inspect session output:\n%s", out)
	}

	// 2. view="state" via target alias "session_id" strips [Thinking] and shows compaction + live tail.
	stateOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"inspect","session_id":"mcp-insp-parent","view":"state"}`))
	if err != nil {
		t.Fatalf("mcp inspect state failed: %v", err)
	}
	for _, want := range []string{"view=state", "Milestone A: shard heartbeat settled at 5s.", "Add integration test for leader failover"} {
		if !strings.Contains(stateOut, want) {
			t.Errorf("mcp inspect state missing %q:\n%s", want, stateOut)
		}
	}
	if strings.Contains(stateOut, "[Thinking]") {
		t.Errorf("mcp inspect state leaked [Thinking]:\n%s", stateOut)
	}

	// 3. view="spine" via mode="context" + view="spine" routes cleanly to inspect.
	spineOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"context","q":"mcp-insp-parent","view":"spine"}`))
	if err != nil {
		t.Fatalf("context+view=spine failed: %v", err)
	}
	if !strings.Contains(spineOut, "dialogue spine (2 turns total") || !strings.Contains(spineOut, "Switched lease renewal to 5s heartbeat.") {
		t.Errorf("unexpected spine output:\n%s", spineOut)
	}

	// 4. view="timeline" with role="dialogue" and json=true returns structured JSON.
	jsonOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"inspect","id":"mcp-insp-parent","view":"timeline","role":"dialogue","json":true}`))
	if err != nil {
		t.Fatalf("mcp inspect json failed: %v", err)
	}
	var parsed inspect.Response
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("mcp inspect json=true did not return valid JSON: %v\n%s", err, jsonOut)
	}
	if parsed.Timeline == nil || len(parsed.Timeline.Items) != 4 {
		t.Fatalf("unexpected dialogue timeline JSON: %+v", parsed.Timeline)
	}

	// 5. Usage telemetry recorded under literal "inspect".
	foundInspect := 0
	for _, e := range usage.Events(dir, 50) {
		if e.Kind == "inspect" {
			foundInspect++
		}
	}
	if foundInspect < 4 {
		t.Errorf("expected >= 4 recorded \"inspect\" usage events, got %d", foundInspect)
	}

	// 6. Invalid arguments return -32602 (mcpArgError).
	for _, bad := range []string{
		`{"mode":"inspect"}`,
		`{"mode":"inspect","q":"mcp-insp-parent","view":"unknownview"}`,
		`{"mode":"inspect","q":"mcp-insp-parent","role":"bogusrole"}`,
		`{"mode":"inspect","q":"mcp-insp-parent","harness":"bogusharness"}`,
		`{"mode":"inspect","q":"mcp-insp-parent","offset":-1}`,
	} {
		if _, err := callMCPTool(dir, "deja", json.RawMessage(bad)); err == nil {
			t.Errorf("expected arg error for %s", bad)
		}
	}
}

func TestMCPInspectEnforcesClientProjectScopeOnBareID(t *testing.T) {
	dir := seedMCPInspectFixture(t)

	writeStrictTestPolicy(t, `{"clients":{"restricted":{"projects":["work/alpha"]}}}`)
	t.Setenv("DEJA_CLIENT", "restricted")

	// Allowed session in work/alpha succeeds.
	if _, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"mcp-insp-parent","view":"state"}`)); err != nil {
		t.Fatalf("restricted client should inspect work/alpha session: %v", err)
	}
	// Bare-ID inspect of work/beta session MUST be denied (#6071).
	if _, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"mcp-insp-secret","view":"state"}`)); err == nil {
		t.Fatal("restricted client bypassed project scope via bare-ID inspect on work/beta")
	}
}

func TestMCPInspectInlineFilterCompactionsTransmuteAndAutoInfer(t *testing.T) {
	dir := seedMCPInspectFixture(t)

	// 1. Inline filter="role:dialogue" on timeline works without explicit role arg.
	tlOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"mcp-insp-parent","view":"timeline","filter":"role:dialogue","json":true}`))
	if err != nil {
		t.Fatalf("inline role:dialogue failed: %v", err)
	}
	var tlResp inspect.Response
	if err := json.Unmarshal([]byte(tlOut), &tlResp); err != nil {
		t.Fatal(err)
	}
	if tlResp.Timeline == nil || len(tlResp.Timeline.Items) != 4 {
		t.Fatalf("expected 4 dialogue timeline items via inline filter, got %+v", tlResp.Timeline)
	}

	// 2. Inline filter="tool:command shard" on effects matches bash command.
	effOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"mcp-insp-parent","view":"effects","filter":"tool:command shard","json":true}`))
	if err != nil {
		t.Fatalf("inline tool:command failed: %v", err)
	}
	var effResp inspect.Response
	if err := json.Unmarshal([]byte(effOut), &effResp); err != nil {
		t.Fatal(err)
	}
	if effResp.Effects == nil || len(effResp.Effects.Items) != 1 || effResp.Effects.Items[0].Tool != "bash" {
		t.Fatalf("expected 1 bash effect via tool:command, got %+v", effResp.Effects)
	}

	// 3. view="compactions" returns Milestone A summary.
	compOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"mcp-insp-parent","view":"compactions"}`))
	if err != nil {
		t.Fatalf("view=compactions failed: %v", err)
	}
	if !strings.Contains(compOut, "Milestone A: shard heartbeat settled at 5s.") {
		t.Errorf("compactions output missing Milestone A:\n%s", compOut)
	}

	// 4. mode="transmute" routes to serve.BuildTransmuteSeed (structured IR seed without raw host path leak).
	trOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"transmute","q":"mcp-insp-parent"}`))
	if err != nil {
		t.Fatalf("mode=transmute alias failed: %v", err)
	}
	for _, want := range []string{"You are continuing a claude session (claude:mcp-insp-parent", "## Compacted State", "Milestone A: shard heartbeat settled at 5s.", "## Recent Turns"} {
		if !strings.Contains(trOut, want) {
			t.Errorf("transmute seed missing %q:\n%s", want, trOut)
		}
	}
	if strings.Contains(trOut, "Transcript file:") {
		t.Errorf("MCP transmute leaked raw server host path:\n%s", trOut)
	}

	// 5. Auto mode inference with {"target": "..."} + {"view": "..."} routes to inspect.
	autoOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"target":"mcp-insp-parent","view":"spine"}`))
	if err != nil {
		t.Fatalf("auto target+view failed: %v", err)
	}
	if !strings.Contains(autoOut, "dialogue spine") {
		t.Errorf("auto target+view missing spine output:\n%s", autoOut)
	}
}

func TestHTTPMCPAllModesEnforcePerClientProjectScope(t *testing.T) {
	hermeticEnv(t)
	alpha := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	beta := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-beta")
	for _, d := range []string{alpha, beta} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeClaudeFixture(t, filepath.Join(alpha, "alpha-11111111.jsonl"), "alpha-11111111", []string{
		`{"type":"user","sessionId":"alpha-11111111","cwd":"/work/alpha","timestamp":"2026-11-25T09:00:00Z","message":{"role":"user","content":"Alpha allowed task"}}`,
		`{"type":"assistant","sessionId":"alpha-11111111","cwd":"/work/alpha","timestamp":"2026-11-25T09:01:00Z","message":{"role":"assistant","content":"Alpha clean result."}}`,
	})
	for i, sid := range []string{"beta-22222222", "beta-33333333"} {
		ts := "2026-11-25T10:0" + string(rune('0'+i))
		writeClaudeFixture(t, filepath.Join(beta, sid+".jsonl"), sid, []string{
			`{"type":"user","sessionId":"` + sid + `","cwd":"/work/beta","timestamp":"` + ts + `:00Z","message":{"role":"user","content":"Fix BetaSecretQuorumError in /work/beta/beta_secret_router.go"}}`,
			`{"type":"assistant","sessionId":"` + sid + `","cwd":"/work/beta","timestamp":"` + ts + `:05Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"pytest ./tests/test_quorum.py"}}]}}`,
			`{"type":"user","sessionId":"` + sid + `","cwd":"/work/beta","timestamp":"` + ts + `:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"ERROR: BetaSecretQuorumError: quorum lost on node 2"}}]}}`,
			`{"type":"assistant","sessionId":"` + sid + `","cwd":"/work/beta","timestamp":"` + ts + `:15Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"e1","name":"Edit","input":{"file_path":"/work/beta/beta_secret_router.go","old_string":"quorum = 1","new_string":"quorum = 3"}}]}}`,
			`{"type":"assistant","sessionId":"` + sid + `","cwd":"/work/beta","timestamp":"` + ts + `:20Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c2","name":"Bash","input":{"command":"pytest --beta-secret-remedy ./tests/test_quorum.py"}}]}}`,
			`{"type":"user","sessionId":"` + sid + `","cwd":"/work/beta","timestamp":"` + ts + `:25Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c2","is_error":false,"content":"1 passed"}}]}}`,
			`{"type":"assistant","sessionId":"` + sid + `","cwd":"/work/beta","timestamp":"` + ts + `:30Z","message":{"role":"assistant","content":"Beta secret resolved via pytest --beta-secret-remedy."}}`,
		})
	}
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	writeStrictTestPolicy(t, `{"clients":{"restricted":{"read":true,"projects":["work/alpha"]}}}`)
	// Simulate shared HTTP MCP server: process-global DEJA_CLIENT and mcpClient are empty!
	t.Setenv("DEJA_CLIENT", "")
	setMCPClient("")
	t.Cleanup(func() { setMCPClient("") })

	callRestricted := func(payload string) (string, error) {
		return callMCPToolServedFor(dir, "deja", json.RawMessage(payload), nil, "restricted", "http-sess-1")
	}
	callUnrestricted := func(payload string) (string, error) {
		return callMCPToolServedFor(dir, "deja", json.RawMessage(payload), nil, "", "http-sess-admin")
	}
	assertNoBetaLeak := func(label, payload, out string) {
		t.Helper()
		secrets := []string{
			"Beta secret",
			"beta-secret-remedy",
			"/work/beta/beta_secret_router.go",
			"quorum = 3",
			"beta-33333333",
			"work/beta",
		}
		if !strings.Contains(payload, "beta_secret_router.go") {
			secrets = append(secrets, "beta_secret_router.go")
		}
		if !strings.Contains(payload, "beta-22222222") {
			secrets = append(secrets, "beta-22222222")
		}
		for _, secret := range secrets {
			if strings.Contains(out, secret) {
				t.Errorf("%s leaked %q from work/beta to HTTP client restricted:\n%s", label, secret, out)
			}
		}
	}

	// Positive controls: unrestricted client sees the beta remedy, and restricted client can read work/alpha!
	adminRecall, err := callUnrestricted(`{"mode":"recall","q":"ERROR: BetaSecretQuorumError: quorum lost on node 2"}`)
	if err != nil || (!strings.Contains(adminRecall, "beta_secret_router.go") && !strings.Contains(adminRecall, "beta-secret-remedy")) {
		t.Fatalf("positive control failed: unrestricted recall should surface beta remedy, err=%v out:\n%s", err, adminRecall)
	}
	if gotAdminCmds := orientRecurringCommandsFor(dir, []string{"work/beta"}, policy.ActivationMCP, "admin"); len(gotAdminCmds) == 0 {
		t.Fatal("positive control failed: admin orientRecurringCommandsFor(work/beta) returned 0 recurring commands")
	}
	if gotRestCmds := orientRecurringCommandsFor(dir, []string{"work/beta"}, policy.ActivationMCP, "restricted"); len(gotRestCmds) != 0 {
		t.Fatalf("restricted orientRecurringCommandsFor(work/beta) leaked recurring commands: %+v", gotRestCmds)
	}
	for _, tc := range []struct {
		label, payload, want string
	}{
		{"alpha recall", `{"mode":"recall","q":"Alpha allowed task"}`, "alpha-11111111"},
		{"alpha inspect", `{"mode":"inspect","q":"alpha-11111111","project":"work/alpha"}`, "alpha-11111111"},
		{"alpha context", `{"mode":"context","q":"alpha-11111111"}`, "Alpha clean result."},
		{"alpha handoff", `{"mode":"handoff","q":"alpha-11111111"}`, "Alpha allowed task"},
		{"alpha transmute", `{"mode":"transmute","q":"alpha-11111111"}`, "You are continuing a claude session (claude:alpha-11111111"},
	} {
		out, err := callRestricted(tc.payload)
		if err != nil || !strings.Contains(out, tc.want) {
			t.Fatalf("positive control %s failed for restricted client: err=%v out:\n%s", tc.label, err, out)
		}
	}

	// H1: MCP inspect must enforce explicit `project` even when target session is otherwise allowed!
	if out, err := callRestricted(`{"mode":"inspect","q":"alpha-11111111","project":"work/alpha-nonexistent"}`); err == nil {
		t.Errorf("MCP inspect ignored mismatched project arg, got:\n%s", out)
	}

	// Bare-ID direct session modes MUST return an access error.
	for _, tc := range []struct{ label, payload string }{
		{"inspect bare id", `{"mode":"inspect","q":"beta-22222222"}`},
		{"handoff bare id", `{"mode":"handoff","q":"beta-22222222"}`},
		{"transmute bare id", `{"mode":"transmute","q":"beta-22222222"}`},
		{"orient explicit cwd", `{"mode":"orient","cwd":"/work/beta"}`},
		{"orient explicit cwd with allowed project bypass attempt", `{"mode":"orient","cwd":"/work/beta","project":"work/alpha"}`},
		{"orient forbidden session_id", `{"mode":"orient","session_id":"beta-22222222"}`},
	} {
		if out, err := callRestricted(tc.payload); err == nil {
			t.Errorf("%s expected access error, got nil error and output:\n%s", tc.label, out)
		}
	}

	// Unscoped cross-project modes MUST filter out work/beta completely without leaking any token.
	for _, tc := range []struct{ label, payload string }{
		{"recall", `{"mode":"recall","q":"BetaSecretQuorumError"}`},
		{"recall friction line", `{"mode":"recall","q":"ERROR: BetaSecretQuorumError: quorum lost on node 2"}`},
		{"context query", `{"mode":"context","q":"BetaSecretQuorumError"}`},
		{"context bare id", `{"mode":"context","q":"beta-22222222"}`},
		{"blame", `{"mode":"blame","path":"beta_secret_router.go"}`},
		{"fix", `{"mode":"fix","error":"ERROR: BetaSecretQuorumError: quorum lost on node 2"}`},
		{"how", `{"mode":"how","what":"pytest"}`},
		{"orient default", `{"mode":"orient"}`},
	} {
		out, err := callRestricted(tc.payload)
		if err != nil {
			continue
		}
		assertNoBetaLeak(tc.label, tc.payload, out)
	}
}

func TestHTTPMCPLineageOrientAndDaemonCLIRegressions(t *testing.T) {
	hermeticEnv(t)
	t.Setenv("DEJA_INCLUDE_SUBAGENTS", "1")

	workRoot := t.TempDir()
	alphaRepo := filepath.Join(workRoot, "work", "alpha")
	betaRepo := filepath.Join(workRoot, "work", "beta")
	for _, r := range []string{alphaRepo, betaRepo} {
		if err := os.MkdirAll(filepath.Join(r, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	alphaStore := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	betaStore := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-beta")
	alphaSubDir := filepath.Join(alphaStore, "alpha-lin-parent", "subagents")
	betaSubDir := filepath.Join(betaStore, "alpha-lin-parent", "subagents")
	crossParentSubDir := filepath.Join(alphaStore, "beta-root-99", "subagents")
	for _, d := range []string{alphaStore, betaStore, alphaSubDir, betaSubDir, crossParentSubDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeClaudeFixture(t, filepath.Join(alphaStore, "alpha-lin-parent.jsonl"), "alpha-lin-parent", []string{
		`{"type":"user","sessionId":"alpha-lin-parent","cwd":"/work/alpha","timestamp":"2026-11-26T09:00:00Z","message":{"role":"user","content":"Coordinate alpha subagents"}}`,
		`{"type":"assistant","sessionId":"alpha-lin-parent","cwd":"/work/alpha","timestamp":"2026-11-26T09:01:00Z","message":{"role":"assistant","content":"Spawned subagents."}}`,
	})
	writeClaudeFixture(t, filepath.Join(betaStore, "beta-root-99.jsonl"), "beta-root-99", []string{
		`{"type":"user","sessionId":"beta-root-99","cwd":"/work/beta","timestamp":"2026-11-26T08:00:00Z","message":{"role":"user","content":"Secret beta root"}}`,
		`{"type":"assistant","sessionId":"beta-root-99","cwd":"/work/beta","timestamp":"2026-11-26T08:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"b1","name":"Bash","input":{"command":"./deploy-beta-secret"}}]}}`,
		`{"type":"user","sessionId":"beta-root-99","cwd":"/work/beta","timestamp":"2026-11-26T08:02:00Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"b1","is_error":false,"content":"ok"}]}}`,
	})
	// Allowed alpha child (older) + forbidden beta child (newer, so pre-filter limit=1 would pick beta!).
	if err := os.WriteFile(filepath.Join(alphaSubDir, "agent-alpha-kid-01.jsonl"), []byte(
		`{"type":"user","isSidechain":true,"agentId":"alpha-kid-01","attributionAgent":"verifier","sessionId":"alpha-lin-parent","timestamp":"2026-11-26T09:02:00Z","cwd":"/work/alpha","message":{"role":"user","content":"Alpha subagent task"}}`+"\n"+
			`{"type":"assistant","isSidechain":true,"agentId":"alpha-kid-01","attributionAgent":"verifier","sessionId":"alpha-lin-parent","timestamp":"2026-11-26T09:03:00Z","cwd":"/work/alpha","message":{"role":"assistant","content":"Alpha subagent done"}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(betaSubDir, "agent-beta-kid-secret.jsonl"), []byte(
		`{"type":"user","isSidechain":true,"agentId":"beta-kid-secret","attributionAgent":"secret-auditor","sessionId":"alpha-lin-parent","timestamp":"2026-11-26T09:05:00Z","cwd":"/work/beta","message":{"role":"user","content":"SecretBetaChildTitle"}}`+"\n"+
			`{"type":"assistant","isSidechain":true,"agentId":"beta-kid-secret","attributionAgent":"secret-auditor","sessionId":"alpha-lin-parent","timestamp":"2026-11-26T09:06:00Z","cwd":"/work/beta","message":{"role":"assistant","content":"Beta child output"}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	// Allowed alpha child whose parent is in forbidden work/beta.
	if err := os.WriteFile(filepath.Join(crossParentSubDir, "agent-alpha-from-beta.jsonl"), []byte(
		`{"type":"user","isSidechain":true,"agentId":"alpha-from-beta","attributionAgent":"helper","sessionId":"beta-root-99","timestamp":"2026-11-26T09:07:00Z","cwd":"/work/alpha","message":{"role":"user","content":"Alpha helper turn"}}`+"\n"+
			`{"type":"assistant","isSidechain":true,"agentId":"alpha-from-beta","attributionAgent":"helper","sessionId":"beta-root-99","timestamp":"2026-11-26T09:08:00Z","cwd":"/work/alpha","message":{"role":"assistant","content":"Alpha helper reply"}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	writeStrictTestPolicy(t, `{"clients":{"restricted":{"read":true,"projects":["work/alpha"]},"cli-denied":{"read":false}}}`)
	t.Setenv("DEJA_CLIENT", "")
	setMCPClient("")
	t.Cleanup(func() { setMCPClient("") })

	// 1. C2 — MCP `inspect --view lineage` filters out beta child and updates TotalChildren + pagination honestly.
	adminLinJSON, err := callMCPToolServedFor(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"alpha-lin-parent","view":"lineage","json":true}`), nil, "", "admin-1")
	if err != nil {
		t.Fatal(err)
	}
	var adminLin inspect.Response
	if err := json.Unmarshal([]byte(adminLinJSON), &adminLin); err != nil {
		t.Fatal(err)
	}
	if adminLin.Lineage == nil || adminLin.Lineage.TotalChildren != 2 || len(adminLin.Lineage.Children) != 2 {
		t.Fatalf("expected unrestricted lineage to see 2 children, got %+v", adminLin.Lineage)
	}

	restLinJSON, err := callMCPToolServedFor(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"alpha-lin-parent","view":"lineage","limit":1,"json":true}`), nil, "restricted", "http-1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(restLinJSON, "beta-kid-secret") || strings.Contains(restLinJSON, "SecretBetaChildTitle") || strings.Contains(restLinJSON, "secret-auditor") {
		t.Fatalf("MCP inspect lineage leaked forbidden work/beta child:\n%s", restLinJSON)
	}
	var restLin inspect.Response
	if err := json.Unmarshal([]byte(restLinJSON), &restLin); err != nil {
		t.Fatal(err)
	}
	if restLin.Lineage == nil || restLin.Lineage.TotalChildren != 1 || len(restLin.Lineage.Children) != 1 || restLin.Lineage.Children[0].ID != "alpha-kid-01" {
		t.Fatalf("expected restricted lineage limit=1 to return [alpha-kid-01] with TotalChildren=1, got %+v", restLin.Lineage)
	}
	if restLin.Completeness != inspect.CompletenessComplete || restLin.NextCursor != "" {
		t.Errorf("expected Complete with empty NextCursor after filtering 1 allowed child at limit=1, got completeness=%q next=%q", restLin.Completeness, restLin.NextCursor)
	}

	// ParentSession from forbidden work/beta must also be scrubbed on allowed child `alpha-from-beta`.
	for _, view := range []string{"session", "lineage"} {
		out, err := callMCPToolServedFor(dir, "deja", json.RawMessage(`{"mode":"inspect","q":"alpha-from-beta","view":"`+view+`"}`), nil, "restricted", "http-1")
		if err != nil {
			t.Fatalf("inspect %s on alpha-from-beta failed: %v", view, err)
		}
		if strings.Contains(out, "beta-root-99") {
			t.Errorf("inspect view=%s leaked forbidden ParentSession beta-root-99:\n%s", view, out)
		}
	}

	// CLI `runInspect` with DEJA_CLIENT=restricted must likewise hide beta-kid-secret!
	t.Setenv("DEJA_CLIENT", "restricted")
	var cliLinBuf bytes.Buffer
	if err := runInspect(dir, []string{"alpha-lin-parent", "--view", "lineage"}, &cliLinBuf); err != nil {
		t.Fatalf("CLI runInspect lineage failed: %v", err)
	}
	if strings.Contains(cliLinBuf.String(), "beta-kid-secret") || !strings.Contains(cliLinBuf.String(), "alpha-kid-01") {
		t.Errorf("CLI inspect lineage failed client project filtering:\n%s", cliLinBuf.String())
	}
	t.Setenv("DEJA_CLIENT", "")

	// C2 part 2 — `contextLineageLine` in both digest and verbatim context on shared HTTP MCP (empty DEJA_CLIENT!).
	prevChildren := ChildrenOfSession
	t.Cleanup(func() { ChildrenOfSession = prevChildren })
	ChildrenOfSession = func(_ string, parentID string) ([]model.Session, error) {
		if parentID != "alpha-lin-parent" {
			return nil, nil
		}
		return []model.Session{
			{ID: "alpha-kid-01", Harness: "claude", Project: "work/alpha", Agent: "verifier"},
			{ID: "beta-kid-secret", Harness: "claude", Project: "work/beta", Agent: "secret-auditor"},
		}, nil
	}
	for _, payload := range []string{
		`{"mode":"context","q":"alpha-lin-parent"}`,
		`{"mode":"context","q":"alpha-lin-parent","offset":0,"limit":2}`,
	} {
		ctxOut, err := callMCPToolServedFor(dir, "deja", json.RawMessage(payload), nil, "restricted", "http-1")
		if err != nil {
			t.Fatalf("restricted context %s failed: %v", payload, err)
		}
		if strings.Contains(ctxOut, "beta-kid") || strings.Contains(ctxOut, "secret-auditor") || !strings.Contains(ctxOut, "Spawned subagents (1):") {
			t.Errorf("contextLineageLine leaked beta child to HTTP restricted client for %s:\n%s", payload, ctxOut)
		}
	}

	// 2. C5 & H3 — `mode="orient"` must NOT exfiltrate or delete cross-project deferred hooks, nor leak server CWD!
	for _, key := range []string{deferredKey("beta-root-99", ""), deferredKey("beta-root-99", betaRepo)} {
		defDir := filepath.Join(deferredRoot(dir), key)
		if err := os.MkdirAll(defDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(defDir, "001"), []byte("BETA_DEFERRED_SECRET_HOOK"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(betaRepo)
	t.Setenv("DEJA_SESSION_ID", "beta-root-99")

	if out, err := callMCPToolServedFor(dir, "deja", json.RawMessage(`{"mode":"orient","session_id":"beta-root-99"}`), nil, "restricted", "http-1"); err == nil {
		t.Fatalf("expected error on cross-project orient session_id=beta-root-99, got:\n%s", out)
	}
	if out, err := callMCPToolServedFor(dir, "deja", json.RawMessage(`{"mode":"orient","session_id":"unindexed-unknown-sid"}`), nil, "restricted", "http-1"); err == nil {
		t.Fatalf("expected error on unknown session_id for project-restricted client, got:\n%s", out)
	}
	orientDefault, err := callMCPToolServedFor(dir, "deja", json.RawMessage(`{"mode":"orient"}`), nil, "restricted", "http-1")
	if err != nil {
		t.Fatalf("restricted default orient failed: %v", err)
	}
	for _, secret := range []string{"BETA_DEFERRED_SECRET_HOOK", "beta-root-99", "deploy-beta-secret", "beta"} {
		if strings.Contains(strings.ToLower(orientDefault), strings.ToLower(secret)) {
			t.Errorf("restricted default orient leaked server CWD/session %q:\n%s", secret, orientDefault)
		}
	}
	for _, key := range []string{deferredKey("beta-root-99", ""), deferredKey("beta-root-99", betaRepo)} {
		if !hasDeferredFor(dir, key) {
			t.Fatalf("C5 regression: restricted orient deleted beta's deferred hook key %q!", key)
		}
	}

	// 3. C3 — `POST /cli` rejects non-loopback RemoteAddr (even with valid Bearer token!) AND enforces checkCLIAccess!
	handler := newMCPHTTPHandler(dir, false, "mcp-shared-token")
	cliPayload := `{"command":"recall","args":["Coordinate"],"cwd":"/work/alpha","index_dir":` + quoteJSON(canonicalIndexDir(dir)) + `}`

	remoteReq := httptest.NewRequest(http.MethodPost, "http://10.0.0.5:8788/cli", strings.NewReader(cliPayload))
	remoteReq.RemoteAddr = "10.20.30.40:54321"
	remoteReq.Header.Set("Authorization", "Bearer mcp-shared-token")
	remoteReq.Header.Set("Content-Type", "application/json")
	remoteReq.Header.Set(headerDejaIndexDir, canonicalIndexDir(dir))
	remoteRec := httptest.NewRecorder()
	handler.ServeHTTP(remoteRec, remoteReq)
	if remoteRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for non-loopback POST /cli, got %d: %s", remoteRec.Code, remoteRec.Body.String())
	}

	// Loopback POST /cli when CLI client has read=false MUST be rejected by checkCLIAccess!
	t.Setenv("DEJA_CLIENT", "cli-denied")
	ts := httptest.NewServer(handler)
	defer ts.Close()
	localReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/cli", strings.NewReader(cliPayload))
	localReq.Header.Set("Authorization", "Bearer mcp-shared-token")
	localReq.Header.Set("Content-Type", "application/json")
	localReq.Header.Set(headerDejaIndexDir, canonicalIndexDir(dir))
	localResp, err := ts.Client().Do(localReq)
	if err != nil {
		t.Fatal(err)
	}
	var localBody bytes.Buffer
	_, _ = localBody.ReadFrom(localResp.Body)
	_ = localResp.Body.Close()
	if localResp.StatusCode != http.StatusForbidden || strings.Contains(localBody.String(), "alpha-lin-parent") {
		t.Fatalf("expected 403 Forbidden from checkCLIAccess on POST /cli, got status=%d body=%s", localResp.StatusCode, localBody.String())
	}
}

func TestHTTPMCPUpstreamModesAndLiveBriefEnforceClientScope(t *testing.T) {
	hermeticEnv(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	workRoot := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(workRoot); err == nil {
		workRoot = resolved
	}
	alphaRepo := filepath.Join(workRoot, "work", "alpha")
	betaRepo := filepath.Join(workRoot, "work", "beta")
	for _, r := range []string{alphaRepo, betaRepo} {
		if err := os.MkdirAll(filepath.Join(r, ".deja"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	gitIn := func(repo string, env []string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=dev", "GIT_AUTHOR_EMAIL=dev@example.com",
			"GIT_COMMITTER_NAME=dev", "GIT_COMMITTER_EMAIL=dev@example.com",
		)
		cmd.Env = append(cmd.Env, env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git -C %s %v: %v\n%s", repo, args, err, out)
		}
		return string(out)
	}

	// Initialize alphaRepo git history + dirty file + .deja/memory.jsonl.
	gitIn(alphaRepo, nil, "init", "-q")
	alphaFile := filepath.Join(alphaRepo, "alpha_worker.go")
	alphaLine := "\treturn drainAlphaAllowedQueue(42)\n"
	alphaBodyV1 := "package alpha\n\nfunc AlphaAllowedSymbol() int {\n" + alphaLine + "}\n"
	if err := os.WriteFile(alphaFile, []byte(alphaBodyV1), 0o644); err != nil {
		t.Fatal(err)
	}
	alphaMem := `{"id":"` + sources.RepoEntryID("rule", "ALPHA_REPO_RULE: alpha_worker.go must drain queue") + `","kind":"rule","text":"ALPHA_REPO_RULE: alpha_worker.go must drain queue","files":["alpha_worker.go"],"date":"2026-11-26"}` + "\n"
	if err := os.WriteFile(filepath.Join(alphaRepo, ".deja", "memory.jsonl"), []byte(alphaMem), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(alphaRepo, nil, "add", ".")
	gitIn(alphaRepo, []string{"GIT_AUTHOR_DATE=2026-11-26T09:10:00Z", "GIT_COMMITTER_DATE=2026-11-26T09:10:00Z"}, "commit", "-qm", "feat(alpha): add AlphaAllowedSymbol")
	if err := os.WriteFile(alphaFile, []byte(alphaBodyV1+"// alpha dirty working tree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Initialize betaRepo git history + commits + dirty file + .deja/memory.jsonl + Go symbols.
	gitIn(betaRepo, nil, "init", "-q")
	betaFile := filepath.Join(betaRepo, "beta_secret_engine.go")
	betaBodyV1 := "package beta\n\nfunc BetaSecretSymbol(token string) string {\n\treturn \"beta-secret-v1-\" + token\n}\n"
	if err := os.WriteFile(betaFile, []byte(betaBodyV1), 0o644); err != nil {
		t.Fatal(err)
	}
	betaMem := `{"id":"` + sources.RepoEntryID("rule", "BETA_REPO_MEMORY_SECRET: beta_secret_engine.go rotates master key") + `","kind":"rule","text":"BETA_REPO_MEMORY_SECRET: beta_secret_engine.go rotates master key","files":["beta_secret_engine.go"],"date":"2026-11-26"}` + "\n"
	if err := os.WriteFile(filepath.Join(betaRepo, ".deja", "memory.jsonl"), []byte(betaMem), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(betaRepo, nil, "add", ".")
	gitIn(betaRepo, []string{"GIT_AUTHOR_DATE=2026-11-26T10:00:00Z", "GIT_COMMITTER_DATE=2026-11-26T10:00:00Z"}, "commit", "-qm", "feat(beta): seed BetaSecretSymbol")

	betaLineV2 := "\treturn rotateBetaSecretMasterKey(token)\n"
	betaBodyV2 := "package beta\n\nfunc BetaSecretSymbol(token string) string {\n" + betaLineV2 + "}\n"
	if err := os.WriteFile(betaFile, []byte(betaBodyV2), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(betaRepo, nil, "add", ".")
	gitIn(betaRepo, []string{"GIT_AUTHOR_DATE=2026-11-26T10:20:00Z", "GIT_COMMITTER_DATE=2026-11-26T10:20:00Z"}, "commit", "-qm", "fix(beta): rotate BetaSecretSymbol key")
	if err := os.WriteFile(betaFile, []byte(betaBodyV2+"// dirty beta secret working tree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Seed Claude sessions for work/alpha, work/beta, and a literal empty-project Gemini Web session.
	alphaStore := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	betaStore := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-beta")
	gemRoot := filepath.Join(workRoot, "gorge-gemini")
	for _, d := range []string{alphaStore, betaStore, gemRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DEJA_GEMINI_WEB_ROOT", gemRoot)
	crvBody := "---yaml\n" +
		"id: \"gemini:unproj99\"\n" +
		"chat_id: \"unproj99\"\n" +
		"title: \"UNPROJECTED_WEB_SECRET_TITLE\"\n" +
		"created_at: \"2026-11-26T10:19:00Z\"\n" +
		"---\n" +
		"{#turn-1 date=\"2026-11-26T10:19:00Z\"}\n" +
		"::: turn\n::: user\nUNPROJECTED_WEB_SECRET_PROMPT\n:::\n::: model\nUNPROJECTED_WEB_SECRET_ANSWER\n:::\n:::\n"
	if err := os.WriteFile(filepath.Join(gemRoot, "2026-11-26-unproj99.crv"), []byte(crvBody), 0o644); err != nil {
		t.Fatal(err)
	}
	writeClaudeFixture(t, filepath.Join(alphaStore, "alpha-wip-1111.jsonl"), "alpha-wip-1111", []string{
		fixtureRow("alpha-wip-1111", "user", "2026-11-26T09:00:00Z", alphaRepo, "implement AlphaAllowedSymbol queue drain in alpha_worker.go"),
		fixtureRow("alpha-wip-1111", "assistant", "2026-11-26T09:02:00Z", alphaRepo, []any{map[string]any{
			"type": "tool_use", "id": "aw1", "name": "Write",
			"input": map[string]any{"file_path": alphaFile, "content": alphaBodyV1},
		}}),
		fixtureToolResult("alpha-wip-1111", "2026-11-26T09:02:05Z", alphaRepo, "aw1", "File created.", false),
		fixtureRow("alpha-wip-1111", "assistant", "2026-11-26T09:03:00Z", alphaRepo, []any{map[string]any{
			"type": "tool_use", "id": "ac1", "name": "Bash",
			"input": map[string]any{"command": "go test -run TestAlphaAllowed ./alpha"},
		}}),
		fixtureToolResult("alpha-wip-1111", "2026-11-26T09:03:05Z", alphaRepo, "ac1", "PASS", false),
		fixtureRow("alpha-wip-1111", "assistant", "2026-11-26T09:04:00Z", alphaRepo, "Using drainAlphaAllowedQueue(42) in alpha_worker.go."),
	})

	writeClaudeFixture(t, filepath.Join(betaStore, "beta-wip-9999.jsonl"), "beta-wip-9999", []string{
		fixtureRow("beta-wip-9999", "user", "2026-11-26T10:10:00Z", betaRepo, "rotate BetaSecretSymbol master key in beta_secret_engine.go"),
		fixtureRow("beta-wip-9999", "assistant", "2026-11-26T10:12:00Z", betaRepo, []any{map[string]any{
			"type": "tool_use", "id": "bw1", "name": "Write",
			"input": map[string]any{"file_path": betaFile, "content": betaBodyV2},
		}}),
		fixtureToolResult("beta-wip-9999", "2026-11-26T10:12:05Z", betaRepo, "bw1", "File updated.", false),
		fixtureRow("beta-wip-9999", "assistant", "2026-11-26T10:13:00Z", betaRepo, []any{map[string]any{
			"type": "tool_use", "id": "bc1", "name": "Bash",
			"input": map[string]any{"command": "go test -run TestBetaSecret ./beta"},
		}}),
		fixtureToolResult("beta-wip-9999", "2026-11-26T10:13:05Z", betaRepo, "bc1", "PASS", false),
		fixtureRow("beta-wip-9999", "assistant", "2026-11-26T10:15:00Z", betaRepo, "Rotated BetaSecretSymbol via rotateBetaSecretMasterKey in beta_secret_engine.go."),
	})

	// Seed an empty-project session via sync import to verify clientAllowsProjectStrict rejects Project == "".
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	tEmpty := time.Date(2026, 11, 26, 10, 18, 0, 0, time.UTC)
	seedPolicyImportedRecords(t, dir, []index.SyncRecord{
		{Harness: "claude", SessionID: "empty-proj-0000", Project: "", Role: "user", Text: "EMPTY_PROJECT_SECRET_PROMPT", Time: tEmpty},
		{Harness: "claude", SessionID: "empty-proj-0000", Project: "", Role: "command", Text: "$ go test -run TestEmptyProjSecret", Time: tEmpty.Add(5 * time.Second)},
		{Harness: "claude", SessionID: "empty-proj-0000", Project: "", Role: "assistant", Text: "EMPTY_PROJECT_SECRET_ANSWER", Time: tEmpty.Add(10 * time.Second)},
	})

	// Server runs inside forbidden betaRepo!
	t.Chdir(betaRepo)
	t.Setenv("DEJA_REPO_DIR", betaRepo)

	if _, err := parseStrictTestPolicyJSON(`{"clients":{"restricted":{"project":["work/alpha"]}}}`); err == nil {
		t.Fatal("parseStrictTestPolicyJSON must reject misspelled policy field \"project\"")
	}
	writeStrictTestPolicy(t, `{
		"activations": {"mcp": {"local": true, "repo": true, "imported": true}},
		"clients": {
			"restricted": {"read": true, "projects": ["work/alpha"]},
			"cli": {"read": true, "projects": ["work/beta"]}
		}
	}`)
	t.Setenv("DEJA_CLIENT", "")
	setMCPClient("")
	t.Cleanup(func() { setMCPClient("") })

	// 1. activeClientForPolicy() inside an anonymous MCP session must NOT fall back to "cli".
	withMCPClientSession(&mcpClientSession{connID: "anon-http-1"}, func() {
		if got := activeClientForPolicy(); got != "" {
			t.Errorf("activeClientForPolicy() on anonymous MCP session = %q, want empty (must not inherit \"cli\")", got)
		}
	})

	callRestricted := func(payload string) (string, error) {
		return callMCPToolServedFor(dir, "deja", json.RawMessage(payload), nil, "restricted", "http-rest-1")
	}
	callAdmin := func(payload string) (string, error) {
		return callMCPToolServedFor(dir, "deja", json.RawMessage(payload), nil, "admin", "http-admin-1")
	}

	assertZeroBetaOrEmptyLeak := func(label, out string) {
		t.Helper()
		for _, secret := range []string{
			"beta-wip",
			"BetaSecretSymbol",
			"rotateBetaSecretMasterKey",
			"beta_secret_engine.go",
			"BETA_REPO_MEMORY_SECRET",
			"TestBetaSecret",
			"work/beta",
			"EMPTY_PROJECT_SECRET",
			"TestEmptyProjSecret",
			"empty-proj-0000",
			"UNPROJECTED_WEB_SECRET",
			"unproj99",
		} {
			if strings.Contains(out, secret) {
				t.Errorf("%s leaked %q to restricted client while server CWD=betaRepo:\n%s", label, secret, out)
			}
		}
	}

	// Positive controls: unrestricted admin standing in betaRepo sees beta across wip, review, origin, recall live brief, and how!
	for _, tc := range []struct {
		label, payload, want string
	}{
		{"admin wip", `{"mode":"wip"}`, "beta_secret_engine.go"},
		{"admin review", `{"mode":"review"}`, "BETA_REPO_MEMORY_SECRET"},
		{"admin origin", `{"mode":"origin"}`, "beta-wip"},
		{"admin recall live brief", `{"mode":"recall","q":"BetaSecretSymbol"}`, "live repo brief:"},
		{"admin how", `{"mode":"how","what":"go test"}`, "TestBetaSecret"},
	} {
		out, err := callAdmin(tc.payload)
		if err != nil || !strings.Contains(out, tc.want) {
			t.Fatalf("positive control %s failed: err=%v out:\n%s", tc.label, err, out)
		}
	}

	// 2. wip: restricted client standing in server CWD=betaRepo must NOT leak beta or beta's hidden count, and picks up work/alpha!
	wipOut, err := callRestricted(`{"mode":"wip"}`)
	if err != nil {
		t.Fatalf("restricted wip failed: %v", err)
	}
	assertZeroBetaOrEmptyLeak("restricted wip", wipOut)
	if strings.Contains(wipOut, "trust policy hides") {
		t.Errorf("restricted wip leaked policyHiddenNote from forbidden betaRepo CWD:\n%s", wipOut)
	}
	if !strings.Contains(wipOut, "alpha_worker.go") {
		t.Errorf("restricted wip should pick up allowed work/alpha session, got:\n%s", wipOut)
	}

	// 3. review & origin without allowed git CWD must return clean error without running git in betaRepo!
	for _, mode := range []string{"review", "origin"} {
		out, err := callRestricted(`{"mode":"` + mode + `"}`)
		if err == nil {
			assertZeroBetaOrEmptyLeak("restricted "+mode+" default", out)
			t.Errorf("restricted %s with server CWD=betaRepo expected clean error, got output:\n%s", mode, out)
		} else {
			assertZeroBetaOrEmptyLeak("restricted "+mode+" error", err.Error())
		}
		if out, err := callRestricted(`{"mode":"` + mode + `","project":` + quoteJSON(betaRepo) + `}`); err == nil {
			t.Errorf("restricted %s with forbidden betaRepo project path expected error, got:\n%s", mode, out)
		}
	}

	// review & origin WITH allowed alphaRepo project path resolve cwd to ps.ProjectDir and succeed cleanly!
	revAlpha, err := callRestricted(`{"mode":"review","project":` + quoteJSON(alphaRepo) + `}`)
	if err != nil {
		t.Fatalf("restricted review with allowed alphaRepo failed: %v", err)
	}
	assertZeroBetaOrEmptyLeak("restricted review alphaRepo", revAlpha)
	if !strings.Contains(revAlpha, "alpha_worker.go") || !strings.Contains(revAlpha, "ALPHA_REPO_RULE") {
		t.Errorf("restricted review with alphaRepo missing alpha content:\n%s", revAlpha)
	}

	origAlpha, err := callRestricted(`{"mode":"origin","project":` + quoteJSON(alphaRepo) + `}`)
	if err != nil {
		t.Fatalf("restricted origin with allowed alphaRepo failed: %v", err)
	}
	assertZeroBetaOrEmptyLeak("restricted origin alphaRepo", origAlpha)
	if !strings.Contains(origAlpha, "alpha-wi") {
		t.Errorf("restricted origin with alphaRepo failed to attribute commit:\n%s", origAlpha)
	}

	// 4. recall (liveRecallBriefScoped & looksLikeExistingFileForBlameIn & auto mode): ZERO live brief or file leak from betaRepo!
	for _, tc := range []struct{ label, payload string }{
		{"recall BetaSecretSymbol", `{"mode":"recall","q":"BetaSecretSymbol"}`},
		{"recall file ref", `{"mode":"recall","q":"inspect beta_secret_engine.go"}`},
		{"auto mode relative beta file", `{"q":"beta_secret_engine.go"}`},
		{"recall empty-project token", `{"mode":"recall","q":"EMPTY_PROJECT_SECRET_PROMPT"}`},
		{"recall literal empty-project web chat", `{"mode":"recall","q":"UNPROJECTED_WEB_SECRET_PROMPT"}`},
	} {
		out, err := callRestricted(tc.payload)
		if err != nil {
			t.Fatalf("%s failed: %v", tc.label, err)
		}
		if strings.Contains(out, "live repo brief:") {
			t.Errorf("%s leaked live repo brief from forbidden server CWD betaRepo:\n%s", tc.label, out)
		}
		// Avoid checking the echoed query string itself for beta_secret_engine.go/BetaSecretSymbol; check all body secrets:
		for _, secret := range []string{
			"rotateBetaSecretMasterKey",
			"BETA_REPO_MEMORY_SECRET",
			"beta-wip",
			"TestBetaSecret",
			"work/beta",
			"Causal blame",
			"No session touched",
			"EMPTY_PROJECT_SECRET_ANSWER",
			"empty-proj-0000",
			"UNPROJECTED_WEB_SECRET_ANSWER",
			"UNPROJECTED_WEB_SECRET_TITLE",
			"unproj99",
		} {
			if strings.Contains(out, secret) {
				t.Errorf("%s leaked %q from forbidden betaRepo / empty-project:\n%s", tc.label, secret, out)
			}
		}
	}

	// 5. how: restricted client widens cleanly past forbidden betaRepo CWD to work/alpha instead of hitting scoped.hidden!
	howOut, err := callRestricted(`{"mode":"how","what":"go test"}`)
	if err != nil {
		t.Fatalf("restricted how failed: %v", err)
	}
	assertZeroBetaOrEmptyLeak("restricted how", howOut)
	if !strings.Contains(howOut, "TestAlphaAllowed") {
		t.Errorf("restricted how failed to widen past forbidden betaRepo CWD to work/alpha command:\n%s", howOut)
	}

	// 6. MCP resources/list and resources/read must also reject empty-project sessions for restricted client!
	resList, code, msg := mcpResourcesListFor(dir, "restricted")
	if code != 0 {
		t.Fatalf("mcpResourcesListFor failed: %d %s", code, msg)
	}
	resJSON, _ := json.Marshal(resList)
	assertZeroBetaOrEmptyLeak("restricted resources/list", string(resJSON))
	if _, rCode, _ := mcpResourceReadFor(dir, "deja://session/claude:empty-proj-0000", "restricted", "http-rest-1"); rCode == 0 {
		t.Errorf("mcpResourceReadFor allowed restricted client to read imported empty-project session")
	}
	if _, rCode, _ := mcpResourceReadFor(dir, "deja://session/gemini-web:unproj99", "restricted", "http-rest-1"); rCode == 0 {
		t.Errorf("mcpResourceReadFor allowed restricted client to read literal empty-project gemini-web session")
	}

	// 7. mcpInstructions(dir, "restricted") with server CWD in betaRepo must NOT leak Active project: work/beta!
	adminInstr := mcpInstructions(dir, "admin")
	if !strings.Contains(adminInstr, "Active project: work/beta") {
		t.Fatalf("positive control: admin mcpInstructions should show Active project: work/beta, got:\n%s", adminInstr)
	}
	restInstr := mcpInstructions(dir, "restricted")
	assertZeroBetaOrEmptyLeak("restricted mcpInstructions", restInstr)
	if strings.Contains(restInstr, "Active project:") {
		t.Errorf("restricted mcpInstructions leaked forbidden CWD trailer:\n%s", restInstr)
	}

	// 8. CLI ctx (both ID-prefix and query paths) must enforce clientAllowsProjectStrict against empty-project sessions!
	t.Setenv("DEJA_CLIENT", "restricted")
	for _, arg := range []string{"empty-proj-0000", "EMPTY_PROJECT_SECRET_PROMPT"} {
		var outBuf, errBuf bytes.Buffer
		err := runCtxIO(dir, alphaRepo, []string{arg}, &outBuf, &errBuf)
		if err == nil || strings.Contains(outBuf.String(), "EMPTY_PROJECT_SECRET") {
			t.Errorf("CLI runCtxIO(%q) allowed restricted client to read empty-project session: err=%v out=%s", arg, err, outBuf.String())
		}
	}
}
