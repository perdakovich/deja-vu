package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
)

func TestHookSpawnAntigravityInvokeSubagentOverwriteAndSwarmExclusion(t *testing.T) {
	hermeticEnv(t)
	now := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	withFrozenCoordClock(t, now)

	repo := filepath.Join(t.TempDir(), "repo")
	makeFakeGitRepo(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "rerank.go"), []byte("package embed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := index.DefaultDir()

	seedParent := func(parentID string) {
		t.Helper()
		st := loadCoordState(dir)
		sess := ensureCoordSession(&st, parentID, now.Unix())
		sess.Worktree = repo
		sess.Edits = map[string]coordFileTouch{
			filepath.Join(repo, "rerank.go"): {AtUnix: now.Unix()},
		}
		sess.VerifyCmd = "go test ./internal/embed/..."
		sess.VerifyAt = now.Unix()
		saveCoordState(dir, st)
	}

	t.Run("invoke_subagent_lowercase_prompt_via_hook_tool", func(t *testing.T) {
		seedParent("agy-parent-1")
		raw := mustMarshal(t, map[string]any{
			"hookEventName":  "PreToolUse",
			"conversationId": "agy-parent-1",
			"workspacePaths": []string{repo},
			"cwd":            repo,
			"toolCall": map[string]any{
				"id":   "toolu_01",
				"name": "invoke_subagent",
				"args": map[string]any{
					"prompt":        "Audit rerank.go for edge cases",
					"subagent_type": "research",
				},
			},
		})
		var out bytes.Buffer
		if err := runHookTool(dir, bytes.NewReader(raw), &out); err != nil {
			t.Fatalf("runHookTool: %v", err)
		}
		var resp struct {
			Decision  string         `json:"decision"`
			Overwrite map[string]any `json:"overwrite"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
			t.Fatalf("invalid Antigravity overwrite JSON %q: %v", out.String(), err)
		}
		if resp.Decision != "allow" {
			t.Fatalf("decision = %q, want allow", resp.Decision)
		}
		gotPrompt, _ := resp.Overwrite["prompt"].(string)
		if !strings.HasPrefix(gotPrompt, "Audit rerank.go for edge cases") {
			t.Fatalf("original prompt lost: %q", gotPrompt)
		}
		if !strings.Contains(gotPrompt, "<deja-recall>") || !strings.Contains(gotPrompt, "rerank.go") {
			t.Fatalf("overwrite.prompt missing working-set brief: %q", gotPrompt)
		}
		if gotType, _ := resp.Overwrite["subagent_type"].(string); gotType != "research" {
			t.Fatalf("subagent_type = %q, want research preserved", gotType)
		}
		if strings.Contains(out.String(), "hookSpecificOutput") {
			t.Fatalf("Antigravity reply unexpectedly emitted Claude hookSpecificOutput: %s", out.String())
		}
	})

	t.Run("invoke_subagent_pascalcase_Prompt_preserved", func(t *testing.T) {
		seedParent("agy-parent-2")
		raw := mustMarshal(t, map[string]any{
			"hookEventName":  "PreToolUse",
			"conversationId": "agy-parent-2",
			"workspacePaths": []string{repo},
			"toolCall": map[string]any{
				"name": "invoke_subagent",
				"args": map[string]any{
					"Prompt": "Verify EB-TailZ constants",
					"Model":  "inherit",
					"Role":   "auditor",
				},
			},
		})
		var out bytes.Buffer
		if err := runHookTool(dir, bytes.NewReader(raw), &out); err != nil {
			t.Fatalf("runHookTool: %v", err)
		}
		var resp struct {
			Decision  string         `json:"decision"`
			Overwrite map[string]any `json:"overwrite"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
			t.Fatalf("invalid JSON %q: %v", out.String(), err)
		}
		if resp.Decision != "allow" {
			t.Fatalf("decision = %q, want allow", resp.Decision)
		}
		gotPrompt, _ := resp.Overwrite["Prompt"].(string)
		if !strings.HasPrefix(gotPrompt, "Verify EB-TailZ constants") || !strings.Contains(gotPrompt, "<deja-recall>") {
			t.Fatalf("overwrite.Prompt missing brief: %q", gotPrompt)
		}
		if _, hasLower := resp.Overwrite["prompt"]; hasLower {
			t.Fatalf("unexpected lowercase prompt key created alongside PascalCase Prompt: %+v", resp.Overwrite)
		}
		if resp.Overwrite["Model"] != "inherit" || resp.Overwrite["Role"] != "auditor" {
			t.Fatalf("sibling args lost: %+v", resp.Overwrite)
		}
	})

	t.Run("swarm_broadcast_strictly_excluded", func(t *testing.T) {
		seedParent("agy-parent-3")
		raw := mustMarshal(t, map[string]any{
			"hookEventName":  "PreToolUse",
			"conversationId": "agy-parent-3",
			"workspacePaths": []string{repo},
			"cwd":            repo,
			"toolCall": map[string]any{
				"name": "swarm",
				"args": map[string]any{
					"action": "add",
					"name":   "worker-1",
					"brief":  "Public task brief for shared board",
					"prompt": "Even if a prompt field exists, swarm must never be overwritten",
				},
			},
		})
		var out bytes.Buffer
		if err := runHookTool(dir, bytes.NewReader(raw), &out); err != nil {
			t.Fatalf("runHookTool(swarm): %v", err)
		}
		if got := strings.TrimSpace(out.String()); got != "" {
			t.Fatalf("runHookTool(swarm) leaked output onto public broadcast: %q", got)
		}
		// Also verify direct runHookSpawn rejects toolCall.name == "swarm".
		var directOut bytes.Buffer
		var in toolHookInput
		_ = json.Unmarshal(raw, &in)
		in.adopt()
		if err := runHookSpawn(dir, in, raw, &directOut); err != nil {
			t.Fatalf("runHookSpawn(swarm): %v", err)
		}
		if got := strings.TrimSpace(directOut.String()); got != "" {
			t.Fatalf("runHookSpawn(swarm) leaked output onto public broadcast: %q", got)
		}
	})
}
