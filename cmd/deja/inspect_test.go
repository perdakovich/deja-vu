package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
