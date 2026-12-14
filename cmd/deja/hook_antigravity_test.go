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
	"github.com/vshulcz/deja-vu/internal/usage"
)

func TestAntigravityParentChildLineageAndIntoAttribution(t *testing.T) {
	hermeticEnv(t)
	hostsNoWarmup(t)
	dir := index.DefaultDir()
	_ = withFrozenCoordClock(t, time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC))

	tmp := t.TempDir()
	agRoot := filepath.Join(tmp, "antigravity-cli")
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", agRoot)

	repo := filepath.Join(tmp, "orders-repo")
	makeFakeGitRepo(t, repo)
	appFile := filepath.Join(repo, "pkg", "app.go")
	if err := os.MkdirAll(filepath.Dir(appFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(appFile, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	parentID := "11111111-aaaa-4aaa-8aaa-111111111111"
	child1ID := "22222222-bbbb-4bbb-8bbb-222222222222"
	child2ID := "33333333-cccc-4ccc-8ccc-333333333333"

	// Create Antigravity brain hierarchy linking child1 and child2 under parent.
	subDir := filepath.Join(agRoot, "brain", parentID, ".system_generated", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, cid := range []string{child1ID, child2ID} {
		if err := os.WriteFile(filepath.Join(subDir, cid+".json"), []byte(`{"id":"`+cid+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	child1Transcript := filepath.Join(agRoot, "brain", child1ID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(child1Transcript), 0o755); err != nil {
		t.Fatal(err)
	}
	child1Step := map[string]any{
		"type": "PLANNER_RESPONSE",
		"tool_calls": []any{
			map[string]any{
				"name": "edit_file",
				"args": map[string]any{"Path": appFile},
			},
		},
	}
	stepBytes, err := json.Marshal(child1Step)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(child1Transcript, append(stepBytes, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify askerLineageCutForHarness and askerHeadUncached resolve Antigravity parent.
	lin, _ := askerLineageCutForHarness(dir, child1ID, child1Transcript, "antigravity")
	if !lin[parentID] {
		t.Fatalf("askerLineageCutForHarness missing Antigravity parent %s: %v", parentID, lin)
	}
	head, headOK := askerHeadUncached(child1ID, "", "antigravity")
	if !headOK || head.Parent != parentID {
		t.Fatalf("askerHeadUncached(antigravity) = (%+v, %v), want Parent=%s", head, headOK, parentID)
	}

	// Seed a cached hook digest so SessionStart records usage with `into`.
	writeHookCache(dir, repo, "prior project history digest", 2, 120, nil, 0, []string{"old-sess-1"}, []string{"orders-repo"})

	// Parent edits pkg/app.go first.
	_ = coordRunToolHook(t, dir, map[string]any{
		"hook_event_name": "PreToolUse",
		"tool_name":       "Edit",
		"tool_input":      map[string]any{"file_path": appFile},
		"session_id":      parentID,
		"harness":         "antigravity",
		"cwd":             repo,
	})

	// Child1 starts via Antigravity SessionStart -> must link parent, receive parent brief, and record into=child1ID.
	startPayload, err := json.Marshal(map[string]any{
		"hookEventName":  "SessionStart",
		"conversationId": child1ID,
		"transcriptPath": child1Transcript,
		"workspacePaths": []string{repo},
		"invocationNum":  0,
	})
	if err != nil {
		t.Fatal(err)
	}
	var startOut bytes.Buffer
	if runErr := runHookAntigravity(dir, bytes.NewReader(startPayload), &startOut); runErr != nil {
		t.Fatalf("runHookAntigravity SessionStart: %v", runErr)
	}
	if !strings.Contains(startOut.String(), "Parent session context:") || !strings.Contains(startOut.String(), "pkg/app.go") {
		t.Fatalf("expected Antigravity subagent SessionStart to receive parent brief, got:\n%s", startOut.String())
	}

	st := loadCoordState(dir)
	if st.Sessions[child1ID] == nil || st.Sessions[child1ID].ParentID != parentID {
		t.Fatalf("coordLinkParent did not record parent %s for child %s: %+v", parentID, child1ID, st.Sessions[child1ID])
	}

	usageRaw, readErr := os.ReadFile(usage.Path(dir))
	if readErr != nil {
		t.Fatalf("read usage log: %v", readErr)
	}
	if !strings.Contains(string(usageRaw), `"into":"`+child1ID+`"`) {
		t.Fatalf("usage log missing real conversation_id as into=%s:\n%s", child1ID, string(usageRaw))
	}

	// Child1 PreInvocation editing pkg/app.go must NOT trigger parallel edit radar against parent.
	prePayload, err := json.Marshal(map[string]any{
		"hookEventName":  "PreInvocation",
		"conversationId": child1ID,
		"transcriptPath": child1Transcript,
		"workspacePaths": []string{repo},
		"invocationNum":  1,
	})
	if err != nil {
		t.Fatal(err)
	}
	var preOut bytes.Buffer
	if runErr := runHookAntigravity(dir, bytes.NewReader(prePayload), &preOut); runErr != nil {
		t.Fatalf("runHookAntigravity PreInvocation: %v", runErr)
	}
	if strings.Contains(preOut.String(), "parallel edit radar") {
		t.Fatalf("Antigravity child falsely triggered parallel edit radar against parent:\n%s", preOut.String())
	}

	// Parent editing pkg/app.go after child1 edited it must also NOT trigger parallel edit radar.
	if parentWarn := coordRunToolHook(t, dir, map[string]any{
		"hook_event_name": "PreToolUse",
		"tool_name":       "Edit",
		"tool_input":      map[string]any{"file_path": appFile},
		"session_id":      parentID,
		"harness":         "antigravity",
		"cwd":             repo,
	}); strings.Contains(parentWarn, "parallel edit radar") {
		t.Fatalf("Antigravity parent falsely triggered parallel edit radar against child: %q", parentWarn)
	}

	// Sibling child2 editing pkg/app.go DOES warn against child1 (parallel sibling collision preserved).
	sibWarn := coordRunToolHook(t, dir, map[string]any{
		"hook_event_name": "PreToolUse",
		"tool_name":       "Edit",
		"tool_input":      map[string]any{"file_path": appFile},
		"session_id":      child2ID,
		"harness":         "antigravity",
		"cwd":             repo,
	})
	if !strings.Contains(sibWarn, "parallel edit radar:") || !strings.Contains(sibWarn, coordShortID(child1ID)) {
		t.Fatalf("parallel Antigravity sibling subagents should still warn each other, got %q", sibWarn)
	}
}
