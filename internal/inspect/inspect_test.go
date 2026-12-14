package inspect

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func setupInspectTestEnv(t *testing.T, stores string) (tmp, claudeRoot, aimodeRoot, agRoot string) {
	t.Helper()
	tmp = t.TempDir()
	claudeRoot = filepath.Join(tmp, "claude")
	aimodeRoot = filepath.Join(tmp, "ai-mode")
	agRoot = filepath.Join(tmp, "antigravity")
	for _, d := range []string{
		filepath.Join(claudeRoot, "-work-proj"),
		aimodeRoot,
		filepath.Join(agRoot, "brain"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{
		"HOME":                  tmp,
		"USERPROFILE":           tmp,
		"XDG_CONFIG_HOME":       filepath.Join(tmp, "cfg"),
		"XDG_DATA_HOME":         filepath.Join(tmp, "data"),
		"XDG_STATE_HOME":        filepath.Join(tmp, "state"),
		"DEJA_POLICY_FILE":      filepath.Join(tmp, "cfg", "deja", "policy.json"),
		"DEJA_CLAUDE_ROOT":      claudeRoot,
		"DEJA_AIMODE_ROOT":      aimodeRoot,
		"DEJA_GEMINI_WEB_ROOT":  filepath.Join(tmp, "gemini-web"),
		"DEJA_ANTIGRAVITY_ROOT": agRoot,
		"DEJA_CARVE_ROOTS":      "",
		"DEJA_STORES":           stores,
	} {
		t.Setenv(k, v)
	}
	return tmp, claudeRoot, aimodeRoot, agRoot
}

func TestInspectViewsAcrossHarnessesWithoutDSHCoupling(t *testing.T) {
	tmp, claudeRoot, aimodeRoot, _ := setupInspectTestEnv(t, "claude,ai-mode")
	t.Setenv("DEJA_CARVE_INCLUDE_THOUGHTS", "1")
	t.Setenv("DEJA_CARVE_INCLUDE_SOURCES", "1")

	crv := strings.Join([]string{
		"---yaml",
		"id: bb9aa9d83616c76c",
		"source: google-ai-mode",
		`title: "Minecraft Horizon"`,
		`created_at: "2026-11-24T12:00:00Z"`,
		"---",
		"",
		`{#turn-1 date="2026-11-24T12:00:00Z"}`,
		`::: turn [#1 id="t1"]`,
		"::: user",
		"minecraft horizon rust server",
		":::",
		"::: thoughts",
		"Internal chain of thought about Rust servers that should not pollute spine excerpts.",
		":::",
		"::: model",
		"Horizon is an open-source Rust server https://example.com/horizon",
		":::",
		":::",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(aimodeRoot, "horizon.crv"), []byte(crv), 0o600); err != nil {
		t.Fatal(err)
	}

	// Also seed a Claude session with commands, edits, tool error, and compaction summary.
	claudeLines := []string{
		`{"type":"user","sessionId":"cl-parent-01","cwd":"/work/proj","timestamp":"2026-11-24T10:00:00Z","message":{"role":"user","content":"Fix cache invalidation bug"}}`,
		`{"type":"assistant","sessionId":"cl-parent-01","cwd":"/work/proj","timestamp":"2026-11-24T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test ./internal/cache"}}]}}`,
		`{"type":"user","sessionId":"cl-parent-01","cwd":"/work/proj","timestamp":"2026-11-24T10:01:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"--- FAIL: TestCacheEvict\nerror: exit status 1"}]}}`,
		`{"type":"assistant","sessionId":"cl-parent-01","cwd":"/work/proj","timestamp":"2026-11-24T10:02:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"e1","name":"Edit","input":{"file_path":"/work/proj/cache.go","old_string":"ttl := 0","new_string":"ttl := 30"}}]}}`,
		`{"type":"assistant","sessionId":"cl-parent-01","cwd":"/work/proj","timestamp":"2026-11-24T10:03:00Z","message":{"role":"assistant","content":"<thinking>double checking ttl</thinking>Raised default TTL to 30s in cache.go."}}`,
		`{"type":"user","isCompactSummary":true,"sessionId":"cl-parent-01","cwd":"/work/proj","timestamp":"2026-11-24T10:04:00Z","message":{"role":"user","content":"Milestone 1: Fixed cache TTL to 30s and verified tests."}}`,
		`{"type":"user","sessionId":"cl-parent-01","cwd":"/work/proj","timestamp":"2026-11-24T10:05:00Z","message":{"role":"user","content":"Now add metrics export"}}`,
		`{"type":"assistant","sessionId":"cl-parent-01","cwd":"/work/proj","timestamp":"2026-11-24T10:06:00Z","message":{"role":"assistant","content":"Added Prometheus cache hit/miss counters."}}`,
	}
	if err := os.WriteFile(filepath.Join(claudeRoot, "-work-proj", "cl-parent-01.jsonl"), []byte(strings.Join(claudeLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// Prefix resolution without specifying harness across all 8 views.
	for _, view := range []string{"session", "state", "spine", "timeline", "resources", "lineage", "effects", "compactions"} {
		resp, err := Run(dir, Options{Target: "bb9aa9d8", View: view})
		if err != nil {
			t.Fatalf("view %s failed: %v", view, err)
		}
		if resp.Target.Harness != "ai-mode" || resp.Target.ID != "bb9aa9d83616c76c" {
			t.Fatalf("view %s resolved target = %+v", view, resp.Target)
		}
	}

	// State view on ai-mode strips [Thinking] noise cleanly.
	stateResp, err := Run(dir, Options{Target: "deja://session/ai-mode:bb9aa9d8", View: "state"})
	if err != nil {
		t.Fatal(err)
	}
	if stateResp.State == nil || len(stateResp.State.LiveTail) != 1 {
		t.Fatalf("unexpected state view: %+v", stateResp.State)
	}
	turn0 := stateResp.State.LiveTail[0]
	if turn0.UserPrompt != "minecraft horizon rust server" {
		t.Errorf("user prompt = %q", turn0.UserPrompt)
	}
	if strings.Contains(turn0.AssistantAnswer, "[Thinking]") || strings.Contains(turn0.AssistantAnswer, "Internal chain of thought") {
		t.Errorf("[Thinking] leaked into state view answer: %q", turn0.AssistantAnswer)
	}
	if !strings.Contains(turn0.AssistantAnswer, "open-source Rust server") {
		t.Errorf("missing real answer in state view: %q", turn0.AssistantAnswer)
	}

	// Resources view extracts URLs with fields filter.
	resResp, err := Run(dir, Options{Target: "bb9aa9d8", View: "resources", Fields: "urls"})
	if err != nil {
		t.Fatal(err)
	}
	if resResp.Resources == nil || len(resResp.Resources.URLs) != 1 || resResp.Resources.URLs[0] != "https://example.com/horizon" {
		t.Fatalf("unexpected resources URLs: %+v", resResp.Resources)
	}
	if len(resResp.Resources.Tools) != 0 || len(resResp.Resources.Files) != 0 {
		t.Errorf("fields=urls should omit tools/files, got %+v", resResp.Resources)
	}

	// Claude session: verify state splits compactions vs live tail, strips <thinking>, and effects/timeline work.
	clState, err := Run(dir, Options{Target: "cl-parent-01", View: "state"})
	if err != nil {
		t.Fatal(err)
	}
	if clState.State == nil || clState.State.TotalCompacted != 1 || len(clState.State.LiveTail) != 1 {
		t.Fatalf("unexpected claude state: %+v", clState.State)
	}
	if clState.State.LiveTail[0].UserPrompt != "Now add metrics export" {
		t.Errorf("unexpected live tail prompt: %+v", clState.State.LiveTail[0])
	}

	clSpine, err := Run(dir, Options{Target: "cl-parent-01", View: "spine"})
	if err != nil {
		t.Fatal(err)
	}
	if clSpine.Spine == nil || clSpine.Spine.TotalTurns != 2 {
		t.Fatalf("unexpected claude spine: %+v", clSpine.Spine)
	}
	if strings.Contains(clSpine.Spine.Turns[0].AssistantAnswer, "<thinking>") {
		t.Errorf("<thinking> leaked into spine answer: %q", clSpine.Spine.Turns[0].AssistantAnswer)
	}
	if clSpine.Spine.Turns[0].AssistantAnswer != "Raised default TTL to 30s in cache.go." {
		t.Errorf("turn 1 answer = %q", clSpine.Spine.Turns[0].AssistantAnswer)
	}

	// Timeline with --role dialogue excludes tool/command/edit/summary records.
	tlDialogue, err := Run(dir, Options{Target: "cl-parent-01", View: "timeline", Role: "dialogue"})
	if err != nil {
		t.Fatal(err)
	}
	if tlDialogue.Timeline == nil || len(tlDialogue.Timeline.Items) == 0 {
		t.Fatalf("expected dialogue items in timeline")
	}
	for _, it := range tlDialogue.Timeline.Items {
		if it.Role != model.RoleUser && it.Role != model.RoleAssistant {
			t.Errorf("timeline --role dialogue returned non-dialogue role %q: %+v", it.Role, it)
		}
	}

	// Effects with --tool bash filters to bash effects only.
	effBash, err := Run(dir, Options{Target: "cl-parent-01", View: "effects", Tool: "bash"})
	if err != nil {
		t.Fatal(err)
	}
	if effBash.Effects == nil || len(effBash.Effects.Items) == 0 {
		t.Fatalf("expected bash effects")
	}
	for _, it := range effBash.Effects.Items {
		if it.Tool != "bash" {
			t.Errorf("effects --tool bash returned tool %q", it.Tool)
		}
	}

	// Unknown view returns an error.
	if _, err := Run(dir, Options{Target: "cl-parent-01", View: "bogus-view"}); err == nil {
		t.Fatal("expected error on unknown view")
	}
}

func TestStripThinkingNoise(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "carve thinking prefix",
			in:   "[Thinking]\nstep 1\nstep 2\n\nFinal answer here.",
			want: "Final answer here.",
		},
		{
			name: "carve thinking only",
			in:   "[Thinking]\njust thoughts, no answer",
			want: "",
		},
		{
			name: "fenced thoughts block",
			in:   "::: thoughts\nhidden reasoning\n:::\n\nVisible reply.",
			want: "Visible reply.",
		},
		{
			name: "xml thinking tag",
			in:   "<thinking>plan A\nplan B</thinking>\nClean output.",
			want: "Clean output.",
		},
		{
			name: "plain text unchanged",
			in:   "Ordinary response with no tags.",
			want: "Ordinary response with no tags.",
		},
		{
			name: "multi paragraph carve thinking headings stripped",
			in:   "[Thinking]\n**Analyzing Cache**\n\nINTERNAL_COT_PARAGRAPH_2_DO_NOT_LEAK\n\n**Drafting Plan**\n\nI will now outline INTERNAL_COT_PARAGRAPH_4_DO_NOT_LEAK\n\nUse TinyLFU admission with segmented LRU.",
			want: "Use TinyLFU admission with segmented LRU.",
		},
		{
			name: "multi paragraph carve thinking only",
			in:   "[Thinking]\n**Analyzing Cache**\n\nSECRET_COT_PARA_1\n\n**Drafting Plan**\n\nNow checking SECRET_COT_PARA_2_IN_INSPECT",
			want: "",
		},
		{
			name: "carve thinking preserves multi section bold heading answer",
			in:   "[Thinking]\n**Analyzing the Problem**\n\nI need to evaluate the ring buffer sizing and explain the trade-offs clearly to the user.\n\n**Recommended Architecture**\n\nThe gateway uses a sharded lock-free ring buffer with 64-byte cache-line padding.\n\n**Memory Trade-offs**\n\nPeak resident memory stays strictly under 16 MiB per worker.",
			want: "**Recommended Architecture**\n\nThe gateway uses a sharded lock-free ring buffer with 64-byte cache-line padding.\n\n**Memory Trade-offs**\n\nPeak resident memory stays strictly under 16 MiB per worker.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripThinkingNoise(tc.in); got != tc.want {
				t.Errorf("StripThinkingNoise(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestEffectiveParentPrecedenceAndSyncIsolation(t *testing.T) {
	// 1. Explicit Parent always wins over OrigID.
	if got := effectiveParent("child-1", "antigravity", "parent-new", "orig-old", "swarm", "", "proj"); got != "parent-new" {
		t.Errorf("Parent precedence = %q, want parent-new", got)
	}
	// 2. Migrated Antigravity swarm/artifact with Parent set and OrigID empty.
	if got := effectiveParent("swarm-abc", "antigravity", "abc", "", "swarm", "", "proj"); got != "abc" {
		t.Errorf("migrated swarm Parent = %q, want abc", got)
	}
	// 3. Legacy Antigravity artifact/swarm with Parent empty falls back to OrigID.
	if got := effectiveParent("artifact-abc-plan", "antigravity", "", "abc", "", "", "proj"); got != "abc" {
		t.Errorf("legacy artifact OrigID fallback = %q, want abc", got)
	}
	if got := effectiveParent("swarm-abc", "antigravity", "", "abc", "", "", "proj"); got != "abc" {
		t.Errorf("legacy swarm OrigID fallback = %q, want abc", got)
	}
	// 4. Spawned kind with legacy OrigID fallback.
	if got := effectiveParent("sub-1", "claude", "", "parent-1", model.KindSubagent, "", "proj"); got != "parent-1" {
		t.Errorf("spawned OrigID fallback = %q, want parent-1", got)
	}
	// 5. Synced peer session MUST NEVER treat OrigID as a parent!
	if got := effectiveParent("imported-deadbeef", "claude", "", "orig-parent", "", "laptop", "imported:laptop/proj"); got != "" {
		t.Errorf("synced session falsely used OrigID as parent: %q", got)
	}
	if got := effectiveParent("imported-deadbeef", "antigravity", "", "orig-parent", model.KindSubagent, "laptop", "imported:laptop/proj"); got != "" {
		t.Errorf("synced subagent falsely used OrigID as parent: %q", got)
	}
	// 6. Promoted note MUST NEVER treat OrigID as a parent!
	if got := effectiveParent("imported-note1", model.NotesHarness, "", model.PromotedNoteID("claude:s1"), "", "", "proj"); got != "" {
		t.Errorf("promoted note falsely used OrigID as parent: %q", got)
	}
	// 7. Regular non-spawned session with OrigID MUST NOT infer a parent.
	if got := effectiveParent("regular-1", "claude", "", "orig-1", "", "", "proj"); got != "" {
		t.Errorf("regular session falsely used OrigID as parent: %q", got)
	}
}

func TestInspectLineageParentAndLegacyFallback(t *testing.T) {
	tmp, _, _, agRoot := setupInspectTestEnv(t, "antigravity")
	convID := "11111111-2222-3333-4444-555555555555"
	childID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	// Parent Antigravity conversation transcript.
	parentDir := filepath.Join(agRoot, "brain", convID, ".system_generated", "logs")
	subDir := filepath.Join(agRoot, "brain", convID, ".system_generated", "subagents")
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	parentTranscript := strings.Join([]string{
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-11-25T10:00:00Z","content":"Coordinate swarm migration"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-25T10:01:00Z","content":"Spawning worker and writing plan artifact."}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(parentDir, "transcript.jsonl"), []byte(parentTranscript), 0o600); err != nil {
		t.Fatal(err)
	}

	// Legacy Antigravity swarm board (sets OrigID = convID in c7c4f6b4, migrated to Parent = convID by Pod 3).
	swarmDir := filepath.Join(agRoot, "brain", convID, ".system_generated", "swarm")
	if err := os.MkdirAll(swarmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boardLine := `{"seq":1,"agent":"worker","text":"Completed step 1","time":"2026-11-25 10:02:00"}` + "\n"
	if err := os.WriteFile(filepath.Join(swarmDir, "board.jsonl"), []byte(boardLine), 0o600); err != nil {
		t.Fatal(err)
	}

	// Native Antigravity child session with Parent = convID via subagents descriptor.
	childDir := filepath.Join(agRoot, "brain", childID, ".system_generated", "logs")
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, childID+".json"), []byte(`{"subagentDescriptor":{"typeName":"swarm","role":"worker"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	childTranscript := strings.Join([]string{
		`{"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-25T10:03:00Z","content":"Subagent report ready."}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(childDir, "transcript.jsonl"), []byte(childTranscript), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	lin, err := Run(dir, Options{Target: convID, View: "lineage"})
	if err != nil {
		t.Fatal(err)
	}
	if lin.Lineage == nil {
		t.Fatal("expected non-nil LineageView")
	}
	foundSwarm, foundSubagent := false, false
	for _, ch := range lin.Lineage.Children {
		if ch.ID == "swarm-"+convID {
			foundSwarm = true
		}
		if ch.ID == childID {
			foundSubagent = true
		}
	}
	if !foundSwarm || !foundSubagent {
		t.Errorf("expected both swarm-%s and subagent %s in parent lineage children, got %+v", convID, childID, lin.Lineage.Children)
	}

	// Inspecting the swarm board itself should report ParentSession = convID.
	swarmLin, err := Run(dir, Options{Target: "swarm-" + convID, View: "lineage"})
	if err != nil {
		t.Fatal(err)
	}
	if swarmLin.Lineage == nil || swarmLin.Lineage.ParentSession != convID {
		t.Errorf("swarm ParentSession = %+v, want %s", swarmLin.Lineage, convID)
	}
}

func TestInspectPolicyActivationAndDiagnose(t *testing.T) {
	tmp, claudeRoot, _, _ := setupInspectTestEnv(t, "claude")
	rec := `{"type":"user","sessionId":"pol-sess-1","cwd":"/work/proj","timestamp":"2026-11-24T10:00:00Z","message":{"role":"user","content":"secret rollout plan"}}` + "\n"
	if err := os.WriteFile(filepath.Join(claudeRoot, "-work-proj", "pol-sess-1.jsonl"), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	polPath := os.Getenv("DEJA_POLICY_FILE")
	if err := os.MkdirAll(filepath.Dir(polPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(polPath, []byte(`{"activations":{"inspect":{"local":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// policy.Diagnose must recognize "inspect" as a valid activation.
	exists, unknown, err := policy.Diagnose()
	if !exists || err != nil || len(unknown) != 0 {
		t.Fatalf("Diagnose with inspect activation: exists=%v unknown=%v err=%v", exists, unknown, err)
	}
	if policy.Load().AllowsEgress("work/proj") {
		t.Errorf("AllowsEgress must deny when inspect activation denies local")
	}

	resp, err := Run(dir, Options{Target: "pol-sess-1", View: "session"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Completeness != CompletenessUnknown || resp.Notice != withheldNotice || resp.Session != nil {
		t.Fatalf("expected withheld response under inspect deny policy, got %+v", resp)
	}
}

func TestModelRoleMatchesDialogue(t *testing.T) {
	if !model.RoleMatches(model.RoleUser, "dialogue") {
		t.Error("dialogue must match user")
	}
	if !model.RoleMatches(model.RoleAssistant, "dialogue") {
		t.Error("dialogue must match assistant")
	}
	for _, work := range []string{model.RoleTool, model.RoleToolOutput, model.RoleCommand, model.RoleEdit, model.RoleFiles, model.RoleSummary, model.RoleWrote} {
		if model.RoleMatches(work, "dialogue") {
			t.Errorf("dialogue must NOT match work role %q", work)
		}
	}
	// Ensure buildSpine handles developer-only subagent turns without user prompts.
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	devSess := model.Session{
		ID:      "dev-worker-1",
		Harness: "antigravity",
		Messages: []model.Message{
			{Role: "developer", Text: "Analyze .rodata layout", Time: now},
			{Role: sources.RoleCommand, Text: "readelf -S bin", Time: now.Add(time.Second)},
			{Role: model.RoleAssistant, Text: "[Thinking]\nchecking sections\n\nVerified .rodata at 51.9%", Time: now.Add(2 * time.Second)},
		},
	}
	sp := buildSpine(devSess, "")
	if sp.TotalTurns != 1 || sp.Turns[0].UserPrompt != "Analyze .rodata layout" || sp.Turns[0].AssistantAnswer != "Verified .rodata at 51.9%" || sp.Turns[0].ToolCallCount != 1 {
		t.Fatalf("unexpected developer spine: %+v", sp)
	}
}

func TestInspectRedactsSecretsStripsControlsAndGuardsMCPPaths(t *testing.T) {
	tmp, claudeRoot, _, _ := setupInspectTestEnv(t, "claude")
	secretKey := "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEF"
	ghToken := "ghp_0123456789abcdefghijklmnopqrstuvwxyzABCD"
	oscInject := "\\u001b]52;c;ZXZpbA==\\u0007"
	lines := []string{
		`{"type":"user","sessionId":"sec-insp-01","cwd":"/work/proj","timestamp":"2026-11-25T10:00:00Z","message":{"role":"user","content":"Deploy with ANTHROPIC_API_KEY=` + secretKey + ` and ` + oscInject + `"}}`,
		`{"type":"assistant","sessionId":"sec-insp-01","cwd":"/work/proj","timestamp":"2026-11-25T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"curl -H \"Authorization: Bearer ` + ghToken + `\" https://api.example.com/v1"}}]}}`,
		`{"type":"user","sessionId":"sec-insp-01","cwd":"/work/proj","timestamp":"2026-11-25T10:01:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"error: password authentication failed for user \"admin\" with password \"S3cr3tP@ssw0rd!\""}]}}`,
		`{"type":"assistant","sessionId":"sec-insp-01","cwd":"/work/proj","timestamp":"2026-11-25T10:02:00Z","message":{"role":"assistant","content":"Rotated token ` + ghToken + ` cleanly."}}`,
		`{"type":"user","isCompactSummary":true,"sessionId":"sec-insp-01","cwd":"/work/proj","timestamp":"2026-11-25T10:03:00Z","message":{"role":"user","content":"Summary with key ` + secretKey + `"}}`,
	}
	transcriptPath := filepath.Join(claudeRoot, "-work-proj", "sec-insp-01.jsonl")
	if err := os.WriteFile(transcriptPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	for _, view := range []string{"session", "state", "spine", "timeline", "resources", "effects", "compactions"} {
		resp, err := Run(dir, Options{Target: "sec-insp-01", View: view, Activation: policy.ActivationMCP})
		if err != nil {
			t.Fatalf("view %s failed: %v", view, err)
		}
		if resp.SourceCoverage.LogFile != "" {
			t.Errorf("MCP activation leaked SourceCoverage.LogFile %q on view %s", resp.SourceCoverage.LogFile, view)
		}
		if resp.Session != nil && resp.Session.CWD != "" {
			t.Errorf("SessionView.CWD mislabeled transcript path or leaked on MCP: %q", resp.Session.CWD)
		}
		dumped := fmtViewsForLeakCheck(resp)
		for _, leak := range []string{secretKey, ghToken, "S3cr3tP@ssw0rd!", "\x1b]52"} {
			if strings.Contains(dumped, leak) {
				t.Errorf("view %s leaked secret or terminal escape %q in %s", view, leak, dumped)
			}
		}
	}
}

func fmtViewsForLeakCheck(r Response) string {
	var parts []string
	if r.Session != nil {
		parts = append(parts, r.Session.Title, r.Session.CWD)
	}
	if r.Spine != nil {
		for _, t := range r.Spine.Turns {
			parts = append(parts, t.UserPrompt, t.AssistantAnswer)
		}
	}
	if r.State != nil {
		for _, c := range r.State.Compactions {
			parts = append(parts, c.SummaryText)
		}
		for _, t := range r.State.LiveTail {
			parts = append(parts, t.UserPrompt, t.AssistantAnswer)
		}
	}
	if r.Timeline != nil {
		for _, it := range r.Timeline.Items {
			parts = append(parts, it.Summary)
		}
	}
	if r.Effects != nil {
		for _, it := range r.Effects.Items {
			parts = append(parts, it.Details)
		}
	}
	if r.Resources != nil {
		parts = append(parts, r.Resources.Commands...)
		parts = append(parts, r.Resources.URLs...)
		for _, e := range r.Resources.Errors {
			parts = append(parts, e.Message)
		}
	}
	if r.Compactions != nil {
		for _, c := range r.Compactions.Compactions {
			parts = append(parts, c.SummaryText)
		}
	}
	return strings.Join(parts, "\n")
}

func TestInspectInlineFilterOperatorsAndToolAliases(t *testing.T) {
	tmp, claudeRoot, _, _ := setupInspectTestEnv(t, "claude")
	lines := []string{
		`{"type":"user","sessionId":"inline-ops-1","cwd":"/work/proj","timestamp":"2026-11-26T10:00:00Z","message":{"role":"user","content":"Audit role:admin RBAC in https://internal.local/rbac and std::vector"}}`,
		`{"type":"assistant","sessionId":"inline-ops-1","cwd":"/work/proj","timestamp":"2026-11-26T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test ./internal/rbac"}}]}}`,
		`{"type":"user","sessionId":"inline-ops-1","cwd":"/work/proj","timestamp":"2026-11-26T10:01:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":false,"content":"ok internal/rbac"}]}}`,
		`{"type":"assistant","sessionId":"inline-ops-1","cwd":"/work/proj","timestamp":"2026-11-26T10:02:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"e1","name":"Edit","input":{"file_path":"/work/proj/rbac.go","old_string":"allow := false","new_string":"allow := true"}}]}}`,
		`{"type":"assistant","sessionId":"inline-ops-1","cwd":"/work/proj","timestamp":"2026-11-26T10:03:00Z","message":{"role":"assistant","content":"Updated rbac.go guard and verified tests."}}`,
	}
	if err := os.WriteFile(filepath.Join(claudeRoot, "-work-proj", "inline-ops-1.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// 1. filter="role:dialogue" on timeline returns only user/assistant items without requiring Role field.
	tl, err := Run(dir, Options{Target: "inline-ops-1", View: "timeline", Filter: "role:dialogue"})
	if err != nil {
		t.Fatal(err)
	}
	if tl.Timeline == nil || len(tl.Timeline.Items) != 2 {
		t.Fatalf("expected 2 dialogue items via filter=\"role:dialogue\", got %+v", tl.Timeline)
	}
	for _, it := range tl.Timeline.Items {
		if it.Role != model.RoleUser && it.Role != model.RoleAssistant {
			t.Errorf("unexpected non-dialogue item %+v", it)
		}
	}

	// 2. filter="tool:command" (alias for bash/RoleCommand) + text term on effects.
	effCmd, err := Run(dir, Options{Target: "inline-ops-1", View: "effects", Filter: "tool:command rbac"})
	if err != nil {
		t.Fatal(err)
	}
	if effCmd.Effects == nil || len(effCmd.Effects.Items) != 1 || effCmd.Effects.Items[0].Tool != "bash" {
		t.Fatalf("expected 1 bash effect for filter=\"tool:command rbac\", got %+v", effCmd.Effects)
	}

	// 3. Explicit --tool command also matches RoleCommand ("bash").
	effExplicit, err := Run(dir, Options{Target: "inline-ops-1", View: "effects", Tool: "command"})
	if err != nil {
		t.Fatal(err)
	}
	if effExplicit.Effects == nil || len(effExplicit.Effects.Items) != 1 {
		t.Fatalf("expected Tool=\"command\" to match bash effect, got %+v", effExplicit.Effects)
	}

	// 4. filter="fields:urls internal.local" on resources selects URLs only and filters them.
	resURLs, err := Run(dir, Options{Target: "inline-ops-1", View: "resources", Filter: "fields:urls internal.local"})
	if err != nil {
		t.Fatal(err)
	}
	if resURLs.Resources == nil || len(resURLs.Resources.URLs) != 1 || len(resURLs.Resources.Tools) != 0 || len(resURLs.Resources.Commands) != 0 {
		t.Fatalf("unexpected resources for fields:urls: %+v", resURLs.Resources)
	}

	// 5. Unrecognized role:admin, URLs, and C++ :: tokens stay literal text in spine/timeline!
	spLiteral, err := Run(dir, Options{Target: "inline-ops-1", View: "spine", Filter: "role:admin std::vector"})
	if err != nil {
		t.Fatal(err)
	}
	if spLiteral.Spine == nil || len(spLiteral.Spine.Turns) != 1 {
		t.Fatalf("expected literal role:admin std::vector to match turn 1, got %+v", spLiteral.Spine)
	}

	// 6. Quoted "role:dialogue" stays literal text (matches 0 turns since prompt says role:admin, not role:dialogue).
	spQuoted, err := Run(dir, Options{Target: "inline-ops-1", View: "spine", Filter: `"role:dialogue"`})
	if err != nil {
		t.Fatal(err)
	}
	if spQuoted.Spine == nil || len(spQuoted.Spine.Turns) != 0 {
		t.Fatalf("expected quoted \"role:dialogue\" to search literal text, got %+v", spQuoted.Spine)
	}

	// 7. Unquoted role:dialogue on spine returns the dialogue turns cleanly instead of 0!
	spDialogue, err := Run(dir, Options{Target: "inline-ops-1", View: "spine", Filter: "role:dialogue"})
	if err != nil {
		t.Fatal(err)
	}
	if spDialogue.Spine == nil || len(spDialogue.Spine.Turns) != 1 {
		t.Fatalf("expected unquoted role:dialogue on spine to return 1 turn, got %+v", spDialogue.Spine)
	}
}

func TestInspectStripsUnicodeBidiAndMultiParagraphCoT(t *testing.T) {
	tmp, claudeRoot, _, _ := setupInspectTestEnv(t, "claude")
	lines := []string{
		`{"type":"user","sessionId":"bidi-cot-1","cwd":"/work/proj","timestamp":"2026-11-26T10:00:00Z","message":{"role":"user","content":"Check \u202egnp.exe\u202c \u2066isolated\u2069 \ufeffbom and \u200bzwsp"}}`,
		`{"type":"assistant","sessionId":"bidi-cot-1","cwd":"/work/proj","timestamp":"2026-11-26T10:01:00Z","message":{"role":"assistant","content":"[Thinking]\n**Analyzing Input**\n\nSECRET_COT_PARA_2_IN_INSPECT\n\n**Checking Edge Cases**\n\nI need to verify SECRET_COT_PARA_4_IN_INSPECT\n\nSafe output \u202ereversed\u202c clean."}}`,
	}
	if err := os.WriteFile(filepath.Join(claudeRoot, "-work-proj", "bidi-cot-1.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	for _, view := range []string{"session", "state", "spine", "timeline"} {
		resp, err := Run(dir, Options{Target: "bidi-cot-1", View: view})
		if err != nil {
			t.Fatalf("view=%s: %v", view, err)
		}
		flat := fmtViewsForLeakCheck(resp)
		if strings.Contains(flat, "SECRET_COT_PARA") {
			t.Errorf("view=%s leaked multi-paragraph CoT: %q", view, flat)
		}
		for _, bad := range []rune{'\u202e', '\u202c', '\u2066', '\u2069', '\ufeff', '\u200b'} {
			if strings.ContainsRune(flat, bad) {
				t.Errorf("view=%s retained unsafe Unicode control U+%04X in %q", view, bad, flat)
			}
		}
	}
	// Notice in timeline we also must not match filtered text inside stripped CoT!
	tlLeak, err := Run(dir, Options{Target: "bidi-cot-1", View: "timeline", Filter: "SECRET_COT_PARA_2_IN_INSPECT"})
	if err != nil {
		t.Fatal(err)
	}
	if tlLeak.Timeline == nil || len(tlLeak.Timeline.Items) != 0 {
		t.Errorf("timeline filter matched stripped CoT text: %+v", tlLeak.Timeline)
	}
}

func TestMultiParagraphCarveThinkingAndBidiScrub(t *testing.T) {
	multiPara := "[Thinking]\n**Analyzing Cache**\n\nI need to check INTERNAL_COT_PARAGRAPH_2_DO_NOT_LEAK first.\n\n**Drafting Plan**\n\nLooking at INTERNAL_COT_PARAGRAPH_4_DO_NOT_LEAK before answering.\n\nUse TinyLFU for cache admission."
	if got := StripThinkingNoise(multiPara); got != "Use TinyLFU for cache admission." {
		t.Fatalf("StripThinkingNoise(multiPara) = %q, want clean prose without CoT", got)
	}

	boldAnswerSections := "[Thinking]\n**Analyzing the Problem**\n\nI need to evaluate the ring buffer sizing and explain the trade-offs clearly to the user.\n\n**Recommended Architecture**\n\nThe gateway uses a sharded lock-free ring buffer with 64-byte cache-line padding.\n\n**Memory Trade-offs**\n\nPeak resident memory stays strictly under 16 MiB per worker."
	wantBoldSections := "**Recommended Architecture**\n\nThe gateway uses a sharded lock-free ring buffer with 64-byte cache-line padding.\n\n**Memory Trade-offs**\n\nPeak resident memory stays strictly under 16 MiB per worker."
	if got := StripThinkingNoise(boldAnswerSections); got != wantBoldSections {
		t.Fatalf("StripThinkingNoise(boldAnswerSections) = %q, want %q", got, wantBoldSections)
	}

	singleBoldSection := "[Thinking]\n**Analyzing the Problem**\n\nI need to evaluate the ring buffer sizing.\n\n**Recommended Architecture**\n\nThe gateway uses a sharded lock-free ring buffer."
	wantSingleBold := "**Recommended Architecture**\n\nThe gateway uses a sharded lock-free ring buffer."
	if got := StripThinkingNoise(singleBoldSection); got != wantSingleBold {
		t.Fatalf("StripThinkingNoise(singleBoldSection) = %q, want %q", got, wantSingleBold)
	}

	fenced := "::: thoughts\n**Analyzing Cache**\n\nINTERNAL_COT_PARAGRAPH_2_DO_NOT_LEAK\n:::\n::: model\nUse TinyLFU for cache admission.\n:::"
	if got := StripThinkingNoise(fenced); got != "Use TinyLFU for cache admission." {
		t.Fatalf("StripThinkingNoise(fenced) = %q", got)
	}

	onlyBoldThoughts := "[Thinking]\n**Analyzing Cache**\n\nINTERNAL_COT_ONLY"
	if got := StripThinkingNoise(onlyBoldThoughts); got != "" {
		t.Fatalf("StripThinkingNoise(onlyBoldThoughts) = %q, want empty", got)
	}

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	sess := model.Session{
		ID:      "proj-bidi",
		Harness: "claude",
		Title:   "\ufeffTitle with \u202eRLO and \u2066LRI",
		Messages: []model.Message{
			{Role: model.RoleUser, Text: "Fix \u202ebidi\u202c bug", Time: now},
			{Role: sources.RoleSummary, Text: "Checkpoint \u202esummary\u202c text", Time: now.Add(time.Second)},
			{Role: model.RoleUser, Text: "Design cache", Time: now.Add(2 * time.Second)},
			{Role: model.RoleAssistant, Text: multiPara + " \u202eSAFE", Time: now.Add(3 * time.Second)},
		},
	}
	target := TargetInfo{Raw: "claude:proj-bidi", Harness: "claude", ID: "proj-bidi"}
	for _, v := range []string{"session", "spine", "state", "compactions", "timeline"} {
		resp := BuildSessionProjection(sess, target, Options{View: v})
		if resp.View != v {
			t.Fatalf("view = %q, want %q", resp.View, v)
		}
		if v == "spine" {
			if len(resp.Spine.Turns) != 2 || strings.Contains(resp.Spine.Turns[1].AssistantAnswer, "INTERNAL_COT") {
				t.Fatalf("spine leaked CoT: %+v", resp.Spine.Turns)
			}
			if strings.ContainsRune(resp.Spine.Turns[0].UserPrompt, '\u202e') || strings.ContainsRune(resp.Spine.Turns[1].AssistantAnswer, '\u202e') {
				t.Fatalf("spine leaked RLO bidi control: %+v", resp.Spine.Turns)
			}
		}
		if v == "compactions" && strings.ContainsRune(resp.Compactions.Compactions[0].SummaryText, '\u202e') {
			t.Fatalf("compactions leaked RLO bidi control: %+v", resp.Compactions.Compactions)
		}
	}
	if st := BuildState(sess); st == nil || len(st.Compactions) != 1 || len(st.LiveTail) != 1 {
		t.Fatalf("BuildState = %+v", st)
	}
	if sp := BuildSpine(sess); sp == nil || len(sp.Turns) != 2 {
		t.Fatalf("BuildSpine = %+v", sp)
	}
}

func TestReviewFixesC4_ObfuscatedSecretsRedactedBeforeControlStrip(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	plainGH := "ghp_0123456789abcdefghijklmnopqrstuvwxyzABCD"
	obfGH := "ghp_01234\u200b56789\ufeffabcdefghij\u202eklmnopqrstuvwxyz\u202cABCD"
	plainAnt := "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEF"
	obfAnt := "sk-ant-api03-abc\ufeffdef\rghij\U000e0041klmnopqrstuvwxyz0123456789ABCDEF"
	plainAWS := "AKIA0123456789ABCDEF"
	obfAWS := "AKIA\x1b]52;c;ZXZpbA==\x0701234\u206056789ABCDEF"

	unredacted := model.Session{
		ID:      "c4-raw",
		Harness: "claude",
		Title:   "Title leaking " + obfGH,
		Project: "work/proj",
		ToolCalls: map[string]int{
			"tool_" + obfAWS: 2,
		},
		Touched: []string{"/tmp/" + obfGH + ".txt"},
		Messages: []model.Message{
			{Role: model.RoleUser, Text: "Use token " + obfGH + " and key " + obfAnt, Time: now},
			{Role: sources.RoleSummary, Text: "Compacted secret " + obfAnt, Time: now.Add(time.Second)},
			{Role: sources.RoleCommand, Text: "AWS_ACCESS_KEY_ID=" + obfAWS + " curl https://api.example.com/" + obfGH, Time: now.Add(2 * time.Second)},
			{Role: sources.RoleToolOutput, Text: "error: failed with token " + obfGH, Time: now.Add(3 * time.Second)},
			{Role: model.RoleUser, Text: "Status?", Time: now.Add(4 * time.Second)},
			{Role: model.RoleAssistant, Text: "Checked " + obfGH + " and " + obfAnt + " and " + obfAWS, Time: now.Add(5 * time.Second)},
		},
	}
	target := TargetInfo{Raw: "claude:c4-raw", Harness: "claude", ID: "c4-raw"}
	for _, view := range []string{"session", "state", "spine", "compactions", "timeline", "resources", "effects"} {
		resp := BuildSessionProjection(unredacted, target, Options{View: view})
		dumped := fmtViewsForLeakCheck(resp)
		if resp.Resources != nil {
			for _, tu := range resp.Resources.Tools {
				dumped += "\n" + tu.Name
			}
			dumped += "\n" + strings.Join(resp.Resources.Files, "\n")
		}
		if resp.Session != nil {
			dumped += "\n" + strings.Join(resp.Session.Touched, "\n")
		}
		for _, plain := range []string{plainGH, plainAnt, plainAWS} {
			if strings.Contains(dumped, plain) {
				t.Errorf("C4 bypass: view=%s reassembled plaintext secret %q in:\n%s", view, plain, dumped)
			}
		}
	}
}

func TestReviewFixesC2AndM1_ClientProjectScopeAndLineageMetadataScrub(t *testing.T) {
	tmp, claudeRoot, _, _ := setupInspectTestEnv(t, "claude")
	t.Setenv("DEJA_INCLUDE_SUBAGENTS", "1")
	alphaDir := filepath.Join(claudeRoot, "-work-alpha")
	betaDir := filepath.Join(claudeRoot, "-work-beta")
	for _, d := range []string{alphaDir, betaDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	parentID := "alpha-parent-1"
	allowedSubID := "alpha-child-1"
	forbiddenSubID := "beta-child-secret"

	parentRec := `{"type":"user","sessionId":"` + parentID + `","cwd":"/work/alpha","timestamp":"2026-12-03T10:00:00Z","message":{"role":"user","content":"Parent task in alpha"}}` + "\n"
	if err := os.WriteFile(filepath.Join(alphaDir, parentID+".jsonl"), []byte(parentRec), 0o600); err != nil {
		t.Fatal(err)
	}
	// Allowed child in work/alpha whose raw title holds a zero-width-split secret (M1 filter oracle check; index.Ensure leaves obfuscated secret unredacted!).
	obfChildSecret := "ghp_99999\u200b88888abcdefghijklmnopqrstuvwxyzABCD"
	alphaChildRec := `{"type":"user","isSidechain":true,"agentId":"` + allowedSubID + `","sessionId":"` + parentID + `","cwd":"/work/alpha","timestamp":"2026-12-03T10:01:00Z","message":{"role":"user","content":"Worker ` + obfChildSecret + `"}}` + "\n"
	if err := os.WriteFile(filepath.Join(alphaDir, allowedSubID+".jsonl"), []byte(alphaChildRec), 0o600); err != nil {
		t.Fatal(err)
	}
	// Forbidden child in work/beta linked to alpha-parent-1!
	betaChildRec := `{"type":"user","isSidechain":true,"agentId":"` + forbiddenSubID + `","sessionId":"` + parentID + `","cwd":"/work/beta","timestamp":"2026-12-03T10:02:00Z","message":{"role":"user","content":"Beta confidential worker"}}` + "\n"
	if err := os.WriteFile(filepath.Join(betaDir, forbiddenSubID+".jsonl"), []byte(betaChildRec), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	polPath := os.Getenv("DEJA_POLICY_FILE")
	if err := os.MkdirAll(filepath.Dir(polPath), 0o755); err != nil {
		t.Fatal(err)
	}
	polJSON := `{"clients":{"restricted":{"read":true,"projects":["work/alpha"]}}}`
	if err := os.WriteFile(polPath, []byte(polJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Direct Run on forbidden beta session with ClientName="restricted" must be withheld!
	betaResp, err := Run(dir, Options{Target: forbiddenSubID, View: "session", ClientName: "restricted"})
	if err != nil {
		t.Fatal(err)
	}
	if betaResp.Notice != withheldNotice || betaResp.Session != nil {
		t.Fatalf("C2: expected beta session to be withheld for ClientName=restricted, got %+v", betaResp)
	}

	// 2. Lineage view on allowed alpha parent with ClientName="restricted" must strip forbidden beta child!
	linResp, err := Run(dir, Options{Target: parentID, View: "lineage", ClientName: "restricted"})
	if err != nil {
		t.Fatal(err)
	}
	if linResp.Lineage == nil {
		t.Fatal("expected non-nil LineageView")
	}
	for _, ch := range linResp.Lineage.Children {
		if ch.ID == forbiddenSubID || strings.Contains(ch.Project, "beta") {
			t.Fatalf("C2: lineage leaked out-of-scope child session %+v", ch)
		}
		if strings.Contains(ch.Title, "ghp_9999988888") {
			t.Fatalf("C4/M1: child lineage title reassembled obfuscated secret: %+v", ch)
		}
	}
	if len(linResp.Lineage.Children) != 1 || linResp.Lineage.Children[0].ID != allowedSubID {
		t.Fatalf("expected only allowed alpha child, got %+v", linResp.Lineage.Children)
	}

	// 3. M1: Filtering lineage by secret substring present in raw child Title must NOT match (zero oracle)!
	oracleResp, err := Run(dir, Options{Target: parentID, View: "lineage", ClientName: "restricted", Filter: "ghp_99999"})
	if err != nil {
		t.Fatal(err)
	}
	if oracleResp.Lineage == nil || len(oracleResp.Lineage.Children) != 0 {
		t.Fatalf("M1 oracle: lineage filter matched redacted secret in raw child Title: %+v", oracleResp.Lineage)
	}
}

func TestReviewFixesH1_BuildSessionProjectionNormalizesInlineFilterOperators(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	sess := model.Session{
		ID:      "h1-proj",
		Harness: "claude",
		Touched: []string{"/work/rbac.go"},
		ToolCalls: map[string]int{
			"Bash": 1,
		},
		Messages: []model.Message{
			{Role: model.RoleUser, Text: "Check https://internal.local/spec", Time: now},
			{Role: sources.RoleCommand, Text: "go test ./internal/rbac", Time: now.Add(time.Second)},
			{Role: sources.RoleToolOutput, Text: "ok internal/rbac", Time: now.Add(2 * time.Second)},
			{Role: model.RoleAssistant, Text: "Verified spec and rbac tests.", Time: now.Add(3 * time.Second)},
		},
	}
	target := TargetInfo{Raw: "claude:h1-proj", Harness: "claude", ID: "h1-proj"}

	// 1. filter: "role:dialogue" on timeline via BuildSessionProjection
	tl := BuildSessionProjection(sess, target, Options{View: "timeline", Filter: "role:dialogue"})
	if tl.Timeline == nil || len(tl.Timeline.Items) != 2 {
		t.Fatalf("H1: BuildSessionProjection(timeline, filter='role:dialogue') got %+v, want 2 dialogue items", tl.Timeline)
	}

	// 2. filter: "tool:command" on effects via BuildSessionProjection
	eff := BuildSessionProjection(sess, target, Options{View: "effects", Filter: "tool:command rbac"})
	if eff.Effects == nil || len(eff.Effects.Items) != 1 || eff.Effects.Items[0].Tool != "bash" {
		t.Fatalf("H1: BuildSessionProjection(effects, filter='tool:command rbac') got %+v, want 1 bash item", eff.Effects)
	}

	// 3. filter: "fields:urls" on resources via BuildSessionProjection
	res := BuildSessionProjection(sess, target, Options{View: "resources", Filter: "fields:urls"})
	if res.Resources == nil || len(res.Resources.URLs) != 1 || len(res.Resources.Tools) != 0 || len(res.Resources.Files) != 0 {
		t.Fatalf("H1: BuildSessionProjection(resources, filter='fields:urls') got %+v, want URLs only", res.Resources)
	}
}

func TestReviewFixesH3_StripThinkingNoiseRegressions(t *testing.T) {
	// 1. Leading BOM / ZWSP / bidi before [Thinking] or ::: thoughts (direct callers like transmute.go).
	for _, pfx := range []string{"\ufeff", "\u200b", "\u202e", "\ufeff\u200b"} {
		in := pfx + "[Thinking]\n**Analyzing**\n\nI need to check SECRET_COT.\n\nClean final answer."
		if got := StripThinkingNoise(in); got != "Clean final answer." {
			t.Errorf("H3a: leading control %q leaked CoT: got %q", pfx, got)
		}
	}

	// 2. Trailing colon in **Root Cause:** / **Summary:** must NOT be treated as a Carve thought heading.
	colonAnswer := "[Thinking]\n**Analyzing Logs**\n\nI inspected the crash dump.\n\n**Root Cause:**\n\nI found that the channel was closed twice."
	wantColon := "**Root Cause:**\n\nI found that the channel was closed twice."
	if got := StripThinkingNoise(colonAnswer); got != wantColon {
		t.Errorf("H3b: trailing-colon heading wiped: got %q, want %q", got, wantColon)
	}

	// 3. Generic declarative words (This, First, Next, Finally, We, Now) must NEVER wipe bold-headed answers.
	for _, opener := range []string{
		"This service shards state across 16 partitions.",
		"First, drain active HTTP connections.",
		"Next, flip the feature flag in config.",
		"Finally, remove the legacy migration table.",
		"We enforce 64-byte alignment on ring slots.",
		"Now all production nodes run kernel 6.12.",
	} {
		in := "[Thinking]\n**Evaluating Options**\n\nI need to structure the rollout guide clearly.\n\n**Implementation Plan**\n\n" + opener
		want := "**Implementation Plan**\n\n" + opener
		if got := StripThinkingNoise(in); got != want {
			t.Errorf("H3c: declarative opener %q wiped bold answer: got %q, want %q", opener, got, want)
		}
	}

	// 4. Consecutive bold headings + adversarial multi-paragraph CoT without artificial "Now let's verify".
	consec := "[Thinking]\n**Step 1**\n\n**Step 2**\n\nI need to check X.\n\nFinal answer."
	if got := StripThinkingNoise(consec); got != "Final answer." {
		t.Errorf("H3d: consecutive bold headings leaked CoT: got %q, want %q", got, "Final answer.")
	}

	advMulti := "[Thinking]\n**Step 1**\n\n**Analyzing Cache**\n\nSECRET_RAW_COT_PARAGRAPH_1\n\n**Step 2**\n\n**Evaluating Eviction**\n\nConsidering window admission trade-offs before replying.\n\n**Checking Bounds**\n\nLet me confirm 16 MiB cap.\n\nUse W-TinyLFU."
	if got := StripThinkingNoise(advMulti); got != "Use W-TinyLFU." {
		t.Errorf("H3d: adversarial multi-paragraph CoT failed: got %q, want %q", got, "Use W-TinyLFU.")
	}
}

func TestInspectRunWithholdsSymlinkIgnoredParentDirAndLineageChildren(t *testing.T) {
	tmp, claudeRoot, _, _ := setupInspectTestEnv(t, "claude")
	t.Setenv("DEJA_INCLUDE_SUBAGENTS", "1")

	vaultParent := filepath.Join(tmp, "ignored-vault")
	realVaultDir := filepath.Join(vaultParent, "store")
	parentDir := filepath.Join(claudeRoot, "-work-parent")
	symlinkDir := filepath.Join(claudeRoot, "-work-symlinked")
	for _, d := range []string{vaultParent, parentDir, symlinkDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	parentLines := []string{
		`{"type":"user","sessionId":"sym-parent-01","cwd":"/work/parent","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"Allowed parent session"}}`,
		`{"type":"assistant","sessionId":"sym-parent-01","cwd":"/work/parent","timestamp":"2026-12-08T10:01:00Z","message":{"role":"assistant","content":"Spawned helper."}}`,
	}
	if err := os.WriteFile(filepath.Join(parentDir, "sym-parent-01.jsonl"), []byte(strings.Join(parentLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	childLines := []string{
		`{"type":"user","isSidechain":true,"agentId":"sym-child-secret","attributionAgent":"vault-worker","sessionId":"sym-parent-01","cwd":"/work/symlinked","timestamp":"2026-12-08T10:02:00Z","message":{"role":"user","content":"SYMLINK_IGNORED_CHILD_TITLE"}}`,
		`{"type":"assistant","isSidechain":true,"agentId":"sym-child-secret","attributionAgent":"vault-worker","sessionId":"sym-parent-01","cwd":"/work/symlinked","timestamp":"2026-12-08T10:03:00Z","message":{"role":"assistant","content":"SYMLINK_IGNORED_CHILD_BODY"}}`,
	}
	if err := os.WriteFile(filepath.Join(symlinkDir, "sym-child-secret.jsonl"), []byte(strings.Join(childLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(symlinkDir, realVaultDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realVaultDir, symlinkDir); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	// Positive control before policy ignore: both direct inspect.Run and parent lineage see sym-child-secret!
	preLin, err := Run(dir, Options{Target: "sym-parent-01", View: "lineage"})
	if err != nil || preLin.Lineage == nil || preLin.Lineage.TotalChildren != 1 {
		t.Fatalf("positive control failed before ignore policy: err=%v lineage=%+v", err, preLin.Lineage)
	}

	polPath := os.Getenv("DEJA_POLICY_FILE")
	if err := os.MkdirAll(filepath.Dir(polPath), 0o755); err != nil {
		t.Fatal(err)
	}
	polBytes := fmt.Sprintf(`{"ignore":[%q]}`, vaultParent)
	if err := os.WriteFile(polPath, []byte(polBytes), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Direct inspect.Run on symlink-ignored session must return withheldResponse!
	directResp, err := Run(dir, Options{Target: "sym-child-secret", View: "spine"})
	if err != nil {
		t.Fatal(err)
	}
	if directResp.Notice != withheldNotice || directResp.Spine != nil {
		t.Fatalf("expected symlink-ignored target to be withheld, got %+v", directResp)
	}

	// 2. Lineage view on allowed parent must also filter out symlink-ignored child!
	linResp, err := Run(dir, Options{Target: "sym-parent-01", View: "lineage"})
	if err != nil {
		t.Fatal(err)
	}
	if linResp.Lineage == nil || linResp.Lineage.TotalChildren != 0 || len(linResp.Lineage.Children) != 0 {
		t.Fatalf("expected 0 visible children when child lives under symlink-ignored dir, got %+v", linResp.Lineage)
	}
}

func TestExtractTurnsPreservesMidTurnAssistantProseAndDedupesConsecutive(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	archProse := "We partition the index into immutable generation segments so readers stay lock-free during background compactions."
	closingNote := "Done. All race tests pass."
	sess := model.Session{
		ID:      "u6-midturn",
		Harness: "claude",
		Messages: []model.Message{
			{Role: model.RoleUser, Text: "Explain the segment design and verify tests", Time: now},
			{Role: model.RoleAssistant, Text: "[Thinking]\ndrafting architecture explanation\n\n" + archProse, Time: now.Add(time.Second)},
			{Role: model.RoleAssistant, Text: archProse, Time: now.Add(2 * time.Second)},
			{Role: sources.RoleCommand, Text: "go test -race ./internal/inspect/...", Time: now.Add(3 * time.Second)},
			{Role: sources.RoleToolOutput, Text: "ok internal/inspect 0.04s", Time: now.Add(4 * time.Second)},
			{Role: model.RoleAssistant, Text: "<thinking>final check</thinking>" + closingNote, Time: now.Add(5 * time.Second)},
			{Role: model.RoleUser, Text: "Single block follow-up", Time: now.Add(6 * time.Second)},
			{Role: model.RoleAssistant, Text: "Single reply unchanged.", Time: now.Add(7 * time.Second)},
		},
	}
	wantCombined := archProse + "\n\n" + closingNote
	target := TargetInfo{Raw: "claude:u6-midturn", Harness: "claude", ID: "u6-midturn"}

	spResp := BuildSessionProjection(sess, target, Options{View: "spine"})
	if spResp.Spine == nil || len(spResp.Spine.Turns) != 2 {
		t.Fatalf("unexpected spine turns: %+v", spResp.Spine)
	}
	gotTurn1 := spResp.Spine.Turns[0]
	if gotTurn1.AssistantAnswer != wantCombined {
		t.Fatalf("spine turn 1 AssistantAnswer = %q, want %q", gotTurn1.AssistantAnswer, wantCombined)
	}
	if gotTurn1.AssistantSeq != 5 {
		t.Errorf("spine turn 1 AssistantSeq = %d, want 5", gotTurn1.AssistantSeq)
	}
	if gotTurn1.ToolCallCount != 2 {
		t.Errorf("spine turn 1 ToolCallCount = %d, want 2", gotTurn1.ToolCallCount)
	}
	if spResp.Spine.Turns[1].AssistantAnswer != "Single reply unchanged." || spResp.Spine.Turns[1].AssistantSeq != 7 {
		t.Errorf("single-block turn changed: %+v", spResp.Spine.Turns[1])
	}

	stResp := BuildSessionProjection(sess, target, Options{View: "state"})
	if stResp.State == nil || len(stResp.State.LiveTail) != 2 {
		t.Fatalf("unexpected state LiveTail: %+v", stResp.State)
	}
	if stResp.State.LiveTail[0].AssistantAnswer != wantCombined {
		t.Errorf("state LiveTail[0] lost mid-turn prose: got %q, want %q", stResp.State.LiveTail[0].AssistantAnswer, wantCombined)
	}
}

func TestTimelineSummaryTruncationFullAndMaxChars(t *testing.T) {
	now := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)
	longMsg := strings.Repeat("αβγδε12345", 65) // 650 multi-byte runes
	if utf8.RuneCountInString(longMsg) != 650 {
		t.Fatalf("fixture rune count = %d, want 650", utf8.RuneCountInString(longMsg))
	}
	sess := model.Session{
		ID:      "u6-timeline-cliff",
		Harness: "claude",
		Messages: []model.Message{
			{Role: model.RoleUser, Text: "Show full trace", Time: now},
			{Role: model.RoleAssistant, Text: longMsg, Time: now.Add(time.Second)},
		},
	}
	target := TargetInfo{Raw: "claude:u6-timeline-cliff", Harness: "claude", ID: "u6-timeline-cliff"}

	// 1. Default (MaxChars == 0 && !Full) preserves exact 400-rune clip + ellipsis.
	defResp := BuildSessionProjection(sess, target, Options{View: "timeline"})
	if defResp.Timeline == nil || len(defResp.Timeline.Items) != 2 {
		t.Fatalf("unexpected default timeline: %+v", defResp.Timeline)
	}
	defSummary := defResp.Timeline.Items[1].Summary
	if utf8.RuneCountInString(defSummary) != 401 || !strings.HasSuffix(defSummary, "…") {
		t.Errorf("default timeline summary runes = %d (want 401 with trailing ellipsis): %q", utf8.RuneCountInString(defSummary), defSummary)
	}

	// 2. MaxChars > 0 clips to MaxChars runes + ellipsis (both below and above 400).
	for _, capRunes := range []int{120, 520} {
		mcResp := BuildSessionProjection(sess, target, Options{View: "timeline", MaxChars: capRunes})
		got := mcResp.Timeline.Items[1].Summary
		if utf8.RuneCountInString(got) != capRunes+1 || !strings.HasSuffix(got, "…") {
			t.Errorf("MaxChars=%d timeline summary runes = %d, want %d", capRunes, utf8.RuneCountInString(got), capRunes+1)
		}
	}

	// 3. Full == true disables truncation completely.
	fullResp := BuildSessionProjection(sess, target, Options{View: "timeline", Full: true})
	fullSummary := fullResp.Timeline.Items[1].Summary
	if fullSummary != longMsg {
		t.Errorf("Full=true timeline summary runes = %d, want exact 650-rune message", utf8.RuneCountInString(fullSummary))
	}
}

func TestStateAndCompactionsHonorCursorAndLimit(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	sess := model.Session{
		ID:      "u6-paged",
		Harness: "claude",
		Messages: []model.Message{
			{Role: model.RoleUser, Text: "Pre-compaction prompt", Time: now},
			{Role: model.RoleAssistant, Text: "Pre-compaction answer", Time: now.Add(time.Second)},
			{Role: sources.RoleSummary, Text: "Milestone 1", Time: now.Add(2 * time.Second)},
			{Role: sources.RoleSummary, Text: "Milestone 2", Time: now.Add(3 * time.Second)},
			{Role: sources.RoleSummary, Text: "Milestone 3", Time: now.Add(4 * time.Second)},
			{Role: model.RoleUser, Text: "Live prompt 1", Time: now.Add(5 * time.Second)},
			{Role: model.RoleAssistant, Text: "Live answer 1", Time: now.Add(6 * time.Second)},
			{Role: model.RoleUser, Text: "Live prompt 2", Time: now.Add(7 * time.Second)},
			{Role: model.RoleAssistant, Text: "Live answer 2", Time: now.Add(8 * time.Second)},
			{Role: model.RoleUser, Text: "Live prompt 3", Time: now.Add(9 * time.Second)},
			{Role: model.RoleAssistant, Text: "Live answer 3", Time: now.Add(10 * time.Second)},
		},
	}
	target := TargetInfo{Raw: "claude:u6-paged", Harness: "claude", ID: "u6-paged"}

	// Unpaged defaults preserve full slices and CompletenessComplete.
	compFull := BuildSessionProjection(sess, target, Options{View: "compactions"})
	if compFull.Completeness != CompletenessComplete || compFull.NextCursor != "" || len(compFull.Compactions.Compactions) != 3 {
		t.Fatalf("unpaged compactions = %+v (list=%+v)", compFull, compFull.Compactions)
	}
	stateFull := BuildSessionProjection(sess, target, Options{View: "state"})
	if stateFull.Completeness != CompletenessComplete || stateFull.NextCursor != "" || len(stateFull.State.LiveTail) != 3 || len(stateFull.State.Compactions) != 3 {
		t.Fatalf("unpaged state = %+v (state=%+v)", stateFull, stateFull.State)
	}

	// Paged compactions: page 1 (Limit=2) -> truncated + offset=2; page 2 (Cursor=offset=2, Limit=2) -> complete.
	compP1 := BuildSessionProjection(sess, target, Options{View: "compactions", Limit: 2})
	if compP1.Completeness != CompletenessTruncated || compP1.NextCursor != "offset=2" {
		t.Fatalf("compactions page 1 completeness=%q next=%q", compP1.Completeness, compP1.NextCursor)
	}
	if compP1.Compactions.TotalCount != 3 || len(compP1.Compactions.Compactions) != 2 || compP1.Compactions.Compactions[0].SummaryText != "Milestone 1" || compP1.Compactions.Compactions[1].SummaryText != "Milestone 2" {
		t.Fatalf("unexpected compactions page 1: %+v", compP1.Compactions)
	}
	compP2 := BuildSessionProjection(sess, target, Options{View: "compactions", Cursor: compP1.NextCursor, Limit: 2})
	if compP2.Completeness != CompletenessComplete || compP2.NextCursor != "" {
		t.Fatalf("compactions page 2 completeness=%q next=%q", compP2.Completeness, compP2.NextCursor)
	}
	if compP2.Compactions.TotalCount != 3 || len(compP2.Compactions.Compactions) != 1 || compP2.Compactions.Compactions[0].SummaryText != "Milestone 3" {
		t.Fatalf("unexpected compactions page 2: %+v", compP2.Compactions)
	}

	// Paged state (LiveTail): page 1 (Limit=2) -> truncated + offset=2; page 2 (Cursor="2", Limit=2) -> complete.
	stP1 := BuildSessionProjection(sess, target, Options{View: "state", Limit: 2})
	if stP1.Completeness != CompletenessTruncated || stP1.NextCursor != "offset=2" {
		t.Fatalf("state page 1 completeness=%q next=%q", stP1.Completeness, stP1.NextCursor)
	}
	if len(stP1.State.LiveTail) != 2 || stP1.State.LiveTail[0].UserPrompt != "Live prompt 1" || stP1.State.LiveTail[1].UserPrompt != "Live prompt 2" {
		t.Fatalf("unexpected state page 1 LiveTail: %+v", stP1.State.LiveTail)
	}
	stP2 := BuildSessionProjection(sess, target, Options{View: "state", Cursor: "2", Limit: 2})
	if stP2.Completeness != CompletenessComplete || stP2.NextCursor != "" {
		t.Fatalf("state page 2 completeness=%q next=%q", stP2.Completeness, stP2.NextCursor)
	}
	if len(stP2.State.LiveTail) != 1 || stP2.State.LiveTail[0].UserPrompt != "Live prompt 3" {
		t.Fatalf("unexpected state page 2 LiveTail: %+v", stP2.State.LiveTail)
	}
	stBeyond := BuildSessionProjection(sess, target, Options{View: "state", Cursor: "offset=99", Limit: 2})
	if stBeyond.Completeness != CompletenessComplete || stBeyond.NextCursor != "" || len(stBeyond.State.LiveTail) != 0 {
		t.Fatalf("out-of-range state cursor = %+v (tail=%+v)", stBeyond, stBeyond.State.LiveTail)
	}
}

func TestRunErrSessionNotFoundClassification(t *testing.T) {
	tmp, _, _, _ := setupInspectTestEnv(t, "claude")
	dir := filepath.Join(tmp, "index.db")

	if _, missingErr := Run(dir, Options{Target: "does-not-exist", View: "session"}); !errors.Is(missingErr, ErrSessionNotFound) {
		t.Fatalf("missing session err = %v, want errors.Is(_, ErrSessionNotFound)", missingErr)
	}
	if _, viewErr := Run(dir, Options{Target: "does-not-exist", View: "invalid-view"}); errors.Is(viewErr, ErrSessionNotFound) {
		t.Fatalf("invalid view err = %v, must NOT match ErrSessionNotFound", viewErr)
	}
	if _, targetErr := Run(dir, Options{Target: "claude:", View: "session"}); errors.Is(targetErr, ErrSessionNotFound) {
		t.Fatalf("invalid target err = %v, must NOT match ErrSessionNotFound", targetErr)
	}
}
