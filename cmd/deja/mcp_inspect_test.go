package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/usage"
)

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

	polFile := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(polFile, []byte(`{"clients":{"restricted":{"projects":["work/alpha"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polFile)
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
