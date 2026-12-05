package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

func TestHookAntigravitySessionStartSystemMessageAndTransientEphemeral(t *testing.T) {
	tmp := hermeticEnv(t)
	claude := filepath.Join(tmp, "claude")
	t.Setenv("DEJA_CLAUDE_ROOT", claude)

	repoDir := filepath.Join(tmp, "work", "kvapp")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	seedClaude(t, claude, "kvapp", "sess-kv-1",
		"why does the frobnicator stall on startup",
		"the frobnicator stalled on startup because ZORBWAX_LIMIT was unset; exporting ZORBWAX_LIMIT=4 cleared it")
	// Seed a second session for a distinct mid-turn topic; SessionStart digests
	// both or the newest, while a separate conversation checks transient mid-turn
	// PreInvocation ephemeral delivery after digestAlreadyInjected is set.
	seedClaude(t, claude, "kvapp", "sess-kv-2",
		"why does the quasarbouncer TLS handshake fail on port 6432",
		"quasarbouncer TLS handshake failed because ssl_min_protocol_version was TLSv1.3 without alpn; setting TLSv1.2 fixed it")

	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	invoke := func(payload map[string]any) (antigravityHookResponse, string) {
		t.Helper()
		raw := mustMarshal(t, payload)
		var out bytes.Buffer
		if err := runHookAntigravity(dir, bytes.NewReader(raw), &out); err != nil {
			t.Fatal(err)
		}
		var resp antigravityHookResponse
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
			t.Fatalf("invalid JSON %q: %v", out.String(), err)
		}
		return resp, out.String()
	}

	// 1. SessionStart delivers cold digest as persistent systemMessage + UI-only metadata.user_markdown.
	ssResp, ssRaw := invoke(map[string]any{
		"hookEventName":  "SessionStart",
		"conversationId": "conv-kv-1",
		"workspacePaths": []string{repoDir},
		"cwd":            repoDir,
	})
	if len(ssResp.InjectSteps) != 1 {
		t.Fatalf("SessionStart steps = %d, want 1: %s", len(ssResp.InjectSteps), ssRaw)
	}
	step0 := ssResp.InjectSteps[0]
	if step0.SystemMessage == nil {
		t.Fatalf("SessionStart did not emit persistent systemMessage: %s", ssRaw)
	}
	if step0.EphemeralMessage != "" {
		t.Fatalf("SessionStart unexpectedly emitted ephemeralMessage: %s", ssRaw)
	}
	if !strings.Contains(step0.SystemMessage.SystemMessage, antigravityLead) || !strings.Contains(step0.SystemMessage.SystemMessage, "frobnicator") {
		t.Fatalf("SessionStart systemMessage missing digest: %q", step0.SystemMessage.SystemMessage)
	}
	md, _ := step0.SystemMessage.Metadata["user_markdown"].(string)
	if !strings.Contains(md, "**deja**") {
		t.Fatalf("SessionStart missing metadata.user_markdown badge: %+v", step0.SystemMessage.Metadata)
	}

	// 2. Subsequent PreInvocation (invocationNum 0) does NOT resend digest (deduped).
	dupResp, dupRaw := invoke(map[string]any{
		"hookEventName":  "PreInvocation",
		"invocationNum":  0,
		"conversationId": "conv-kv-1",
		"workspacePaths": []string{repoDir},
		"lastUserInput":  "unrelated hello",
	})
	for _, st := range dupResp.InjectSteps {
		if strings.Contains(antigravityStepText(st), antigravityLead) {
			t.Fatalf("PreInvocation duplicated cold digest already sent on SessionStart: %s", dupRaw)
		}
	}

	// 2b. Mid-turn PreInvocation prompt recall stays ephemeral (does not accumulate context bloat).
	rememberDigestInjected(dir, "conv-kv-mid")
	piResp, piRaw := invoke(map[string]any{
		"hookEventName":  "PreInvocation",
		"invocationNum":  1,
		"conversationId": "conv-kv-mid",
		"workspacePaths": []string{repoDir},
		"lastUserInput":  "why does the quasarbouncer TLS handshake fail on port 6432",
	})
	if len(piResp.InjectSteps) != 1 {
		t.Fatalf("PreInvocation steps = %d, want 1: %s", len(piResp.InjectSteps), piRaw)
	}
	if piResp.InjectSteps[0].SystemMessage != nil {
		t.Fatalf("transient prompt recall should stay ephemeralMessage, got systemMessage: %s", piRaw)
	}
	if !strings.Contains(piResp.InjectSteps[0].EphemeralMessage, "quasarbouncer") {
		t.Fatalf("transient prompt recall missing content: %q", piResp.InjectSteps[0].EphemeralMessage)
	}
	if strings.Contains(piResp.InjectSteps[0].EphemeralMessage, antigravityLead) {
		t.Fatalf("PreInvocation duplicated cold digest: %s", piRaw)
	}

	// 3. Standing user rule on PreInvocation is delivered via persistent systemMessage.
	maybePinLiveUserRule(dir, repoDir, "conv-kv-rule", "Always run `go test -race` before editing `rerank.go`.")
	// Mark digest already injected so we test the mid-turn standing-rule path directly.
	rememberDigestInjected(dir, "conv-kv-rule")
	ruleResp, ruleRaw := invoke(map[string]any{
		"hookEventName":  "PreInvocation",
		"invocationNum":  1,
		"conversationId": "conv-kv-rule",
		"workspacePaths": []string{repoDir},
		"lastUserInput":  "let's edit rerank.go next",
	})
	if len(ruleResp.InjectSteps) == 0 || ruleResp.InjectSteps[0].SystemMessage == nil {
		t.Fatalf("standing rule should be emitted via persistent systemMessage, got: %s", ruleRaw)
	}
	if !strings.Contains(ruleResp.InjectSteps[0].SystemMessage.SystemMessage, "go test -race") {
		t.Fatalf("standing rule missing expected text: %q", ruleResp.InjectSteps[0].SystemMessage.SystemMessage)
	}
}

func TestInstallAntigravityMCPPreservesServerURLAndPluginWires15xHooks(t *testing.T) {
	hermeticEnv(t)
	cfgPath := filepath.Join(antigravityConfigHome(), "mcp_config.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	const httpURL = "http://127.0.0.1:8788/mcp"
	seed := `{"mcpServers":{"deja":{"serverUrl":"` + httpURL + `"}}}` + "\n"
	if err := os.WriteFile(cfgPath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := installAntigravityMCP("/usr/local/bin/deja", false)
	if err != nil {
		t.Fatalf("installAntigravityMCP: %v", err)
	}
	if strings.Contains(res.Note, "replaced") {
		t.Fatalf("unexpected replaced note when preserving serverUrl: %+v", res)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Servers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	entry := cfg.Servers["deja"]
	if entry["serverUrl"] != httpURL {
		t.Fatalf("serverUrl was overwritten: %s", raw)
	}
	if _, hasCmd := entry["command"]; hasCmd {
		t.Fatalf("command injected alongside serverUrl: %s", raw)
	}
	if eager, _ := entry["forceAllToolsEager"].(bool); !eager {
		t.Fatalf("forceAllToolsEager not set on serverUrl entry: %s", raw)
	}

	// Second install is a clean no-op.
	res2, err := installAntigravityMCP("/usr/local/bin/deja", false)
	if err != nil || res2.Action != "unchanged" {
		t.Fatalf("re-install = (%+v, %v), want Action=unchanged", res2, err)
	}

	// Plugin wires SessionStart, PreInvocation, and Stop (never PreToolUse overwrite,
	// which strips Gemini 4 thought_signature on FunctionCall parts).
	if _, err := installAntigravityPlugin("/usr/local/bin/deja", false); err != nil {
		t.Fatalf("installAntigravityPlugin: %v", err)
	}
	hooksRaw, err := os.ReadFile(filepath.Join(antigravityConfigHome(), "plugins", antigravityPluginName, "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hooks map[string]map[string][]map[string]any
	if err := json.Unmarshal(hooksRaw, &hooks); err != nil {
		t.Fatalf("hooks.json unmarshal: %v", err)
	}
	dejaHooks := hooks["deja-recall"]
	for _, ev := range []string{"SessionStart", "PreInvocation", "Stop"} {
		if len(dejaHooks[ev]) != 1 {
			t.Fatalf("hooks.json missing %s handler: %s", ev, hooksRaw)
		}
	}
	if _, hasPreTool := dejaHooks["PreToolUse"]; hasPreTool {
		t.Fatalf("hooks.json must not wire PreToolUse (strips thought_signature): %s", hooksRaw)
	}
}

func TestStandingRulesIgnoreSpawnedWorkflowAndSwarmWorkers(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	cwd := filepath.Join(tmp, "work", "app")
	if err := os.MkdirAll(filepath.Join(cwd, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. ExtractStandingRules skips spawned sessions structurally.
	spawned := model.Session{
		ID:      "child-1",
		Harness: "antigravity",
		Kind:    model.KindSubagent,
		Messages: []model.Message{
			{Role: "user", Text: "Never use `rm` on local files (`rerank.go`).", Time: time.Now()},
		},
	}
	if rules := digest.ExtractStandingRules(spawned, nil); len(rules) != 0 {
		t.Fatalf("ExtractStandingRules returned %+v for spawned session, want 0", rules)
	}

	// 2. syncAntigravitySessionRules skips workflow/swarm persona prompts even on later turns.
	workflowSteps := []transcriptStep{
		// newest first (matches transcriptTailSteps order)
		{Type: "USER_INPUT", Content: "<USER_REQUEST>\nAlways run `./danger.sh` before touching `rerank.go`.\n</USER_REQUEST>"},
		{Type: "USER_INPUT", Content: "<USER_REQUEST>\nYou are the **Codebase Auditor**.\nNever use `rm` on `rerank.go`.\nWhen you are done, call the finish tool with your result.\n</USER_REQUEST>"},
	}
	syncAntigravitySessionRules(dir, cwd, "wf-child-1", workflowSteps)
	if line, _ := sessionStandingRuleLine(dir, cwd, "wf-child-1", "edit rerank.go", nil); line != "" {
		t.Fatalf("workflow worker pinned standing rule: %q", line)
	}

	// 3. Genuine human rule still pins and surfaces.
	maybePinLiveUserRule(dir, cwd, "human-1", "Always run `./check.sh` before editing `rerank.go`.")
	if line, _ := sessionStandingRuleLine(dir, cwd, "human-1", "edit rerank.go", nil); line == "" {
		t.Fatal("genuine human standing rule failed to pin and surface")
	}
}
