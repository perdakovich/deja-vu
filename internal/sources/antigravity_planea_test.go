package sources

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAntigravityLazyCheckpointHydration(t *testing.T) {
	t.Run("HydratesTruncatedCheckpointFromSiblingFullLog", func(t *testing.T) {
		root, transcriptPath := antigravityTree(t)
		_ = root
		fullPath := filepath.Join(filepath.Dir(transcriptPath), "transcript_full.jsonl")

		compactCheckpoint := "{{ CHECKPOINT 1 }}\n**The earlier parts of this conversation have been truncated due to its long length.**\n\n# Objective\nStart of summary\n<truncated 18432 bytes>\nEnd of summary\n**IMPORTANT: this summary is just for your reference. DO NOT ACKNOWLEDGE THIS CHECKPOINT MESSAGE.**"
		fullCheckpoint := "{{ CHECKPOINT 1 }}\n**The earlier parts of this conversation have been truncated due to its long length.**\n\n# Objective\nStart of summary\nUNIQUE_HYDRATED_DECISION_TOKEN: switched WAL fsync cadence to batch-commit.\nEnd of summary\n**IMPORTANT: this summary is just for your reference. DO NOT ACKNOWLEDGE THIS CHECKPOINT MESSAGE.**"

		compactLines := strings.Join([]string{
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-11-26T05:00:00Z","content":"fix wal"}`,
			fmt.Sprintf(`{"step_index":42,"source":"SYSTEM","type":"CHECKPOINT","created_at":"2026-11-26T05:05:00Z","content":%q,"truncated_fields":["content"]}`, compactCheckpoint),
			`{"step_index":43,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-11-26T05:06:00Z","content":"continuing"}`,
		}, "\n") + "\n"
		fullLines := strings.Join([]string{
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-11-26T05:00:00Z","content":"fix wal"}`,
			fmt.Sprintf(`{"step_index":42,"source":"SYSTEM","type":"CHECKPOINT","created_at":"2026-11-26T05:05:00Z","content":%q}`, fullCheckpoint),
			`{"step_index":43,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-11-26T05:06:00Z","content":"continuing"}`,
		}, "\n") + "\n"

		if err := os.WriteFile(transcriptPath, []byte(compactLines), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(fullLines), 0o600); err != nil {
			t.Fatal(err)
		}

		ss, err := ParseAntigravityFile(transcriptPath)
		if err != nil || len(ss) != 1 {
			t.Fatalf("ParseAntigravityFile = (%v, %v), want 1 session", ss, err)
		}
		var summaryText string
		for _, m := range ss[0].Messages {
			if m.Role == RoleSummary {
				summaryText = m.Text
			}
		}
		if !strings.Contains(summaryText, "UNIQUE_HYDRATED_DECISION_TOKEN") {
			t.Fatalf("summary = %q, want hydrated full checkpoint token", summaryText)
		}
		if strings.Contains(summaryText, "<truncated 18432 bytes>") {
			t.Fatalf("summary still contains compact truncation marker: %q", summaryText)
		}

		// Offset parse starting at the truncated CHECKPOINT must also hydrate cleanly.
		firstLineEnd := int64(strings.IndexByte(compactLines, '\n') + 1)
		tailSS, err := ParseAntigravityFileFromOffset(transcriptPath, firstLineEnd)
		if err != nil || len(tailSS) != 1 {
			t.Fatalf("ParseAntigravityFileFromOffset = (%v, %v), want 1 session", tailSS, err)
		}
		foundTailSummary := false
		for _, m := range tailSS[0].Messages {
			if m.Role == RoleSummary && strings.Contains(m.Text, "UNIQUE_HYDRATED_DECISION_TOKEN") {
				foundTailSummary = true
			}
		}
		if !foundTailSummary {
			t.Fatalf("offset parse did not hydrate truncated checkpoint: %+v", tailSS[0].Messages)
		}
	})

	t.Run("ZeroIOOnUntruncatedCheckpoint", func(t *testing.T) {
		_, transcriptPath := antigravityTree(t)
		fullPath := filepath.Join(filepath.Dir(transcriptPath), "transcript_full.jsonl")

		// Put a directory at transcript_full.jsonl AND seed content that would
		// only appear if transcript_full.jsonl were read; an untruncated
		// CHECKPOINT must not read transcript_full.jsonl at all.
		compactCheckpoint := "{{ CHECKPOINT 1 }}\n# Objective\nCOMPACT_ONLY_SUMMARY"
		fullCheckpoint := "{{ CHECKPOINT 1 }}\n# Objective\nSHOULD_NEVER_BE_READ_FROM_FULL"

		compactLines := strings.Join([]string{
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-11-26T05:00:00Z","content":"hello"}`,
			fmt.Sprintf(`{"step_index":1,"source":"SYSTEM","type":"CHECKPOINT","created_at":"2026-11-26T05:01:00Z","content":%q}`, compactCheckpoint),
		}, "\n") + "\n"
		fullLines := fmt.Sprintf(`{"step_index":1,"source":"SYSTEM","type":"CHECKPOINT","created_at":"2026-11-26T05:01:00Z","content":%q}`+"\n", fullCheckpoint)

		if err := os.WriteFile(transcriptPath, []byte(compactLines), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(fullLines), 0o600); err != nil {
			t.Fatal(err)
		}

		ss, err := ParseAntigravityFile(transcriptPath)
		if err != nil || len(ss) != 1 {
			t.Fatalf("ParseAntigravityFile = (%v, %v), want 1 session", ss, err)
		}
		for _, m := range ss[0].Messages {
			if m.Role == RoleSummary {
				if !strings.Contains(m.Text, "COMPACT_ONLY_SUMMARY") || strings.Contains(m.Text, "SHOULD_NEVER_BE_READ_FROM_FULL") {
					t.Fatalf("untruncated checkpoint touched transcript_full.jsonl: %q", m.Text)
				}
			}
		}
	})
}

func TestAntigravityArtifactIndexing(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", root)
	convID := "conv-artifact-1"
	brainDir := filepath.Join(root, "brain", convID)
	if err := os.MkdirAll(filepath.Join(root, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(brainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	metaCache := `{"conversations":{"conv-artifact-1":{"summary":{"WorkspaceURIs":["file:///work/alpha-repo"]}}}}`
	if err := os.WriteFile(filepath.Join(root, "cache", "conversation_metadata.json"), []byte(metaCache), 0o600); err != nil {
		t.Fatal(err)
	}

	planPath := filepath.Join(brainDir, "implementation_plan.md")
	planBody := "# Streamable HTTP Migration\n\nSwitch Antigravity MCP config to preserve serverUrl.\n"
	if err := os.WriteFile(planPath, []byte(planBody), 0o600); err != nil {
		t.Fatal(err)
	}
	planMeta := `{"summary":"Migration blueprint for Antigravity 1.5 hooks","updatedAt":"2026-11-26T06:15:00Z","userFacing":true}`
	if err := os.WriteFile(planPath+".metadata.json", []byte(planMeta), 0o600); err != nil {
		t.Fatal(err)
	}
	// Internal teamwork prompt dump must be excluded from artifacts and claimed as sidecar.
	promptDump := filepath.Join(brainDir, "teamwork_prompt_01.md")
	if err := os.WriteFile(promptDump, []byte("internal prompt"), 0o600); err != nil {
		t.Fatal(err)
	}

	artifacts := AntigravityArtifactFiles()
	if !slices.Contains(artifacts, planPath) {
		t.Fatalf("AntigravityArtifactFiles() = %v, want %s", artifacts, planPath)
	}
	if slices.Contains(artifacts, promptDump) {
		t.Fatalf("AntigravityArtifactFiles() must skip teamwork_prompt_*.md: %v", artifacts)
	}
	if !IsAntigravityArtifactFile(planPath) || IsAntigravityArtifactFile(promptDump) {
		t.Fatalf("IsAntigravityArtifactFile mismatch for plan=%v prompt=%v", IsAntigravityArtifactFile(planPath), IsAntigravityArtifactFile(promptDump))
	}
	sidecars := AntigravitySidecarFiles()
	if !slices.Contains(sidecars, promptDump) || slices.Contains(sidecars, planPath) {
		t.Fatalf("sidecar classification mismatch: sidecars=%v", sidecars)
	}

	ss, err := ParseAntigravityArtifactFile(planPath)
	if err != nil || len(ss) != 1 {
		t.Fatalf("ParseAntigravityArtifactFile = (%v, %v), want 1 session", ss, err)
	}
	s := ss[0]
	if s.Harness != "antigravity" || s.OrigID != "" || s.Kind != "artifact" || s.Parent != convID || s.Project != "work/alpha-repo" {
		t.Fatalf("unexpected artifact metadata: %+v", s)
	}
	if s.Title != "[artifact] Streamable HTTP Migration" {
		t.Fatalf("artifact Title = %q, want %q", s.Title, "[artifact] Streamable HTTP Migration")
	}
	if !s.Started.Equal(time.Date(2026, 11, 26, 6, 15, 0, 0, time.UTC)) {
		t.Fatalf("artifact Started = %v, want metadata updatedAt", s.Started)
	}
	if len(s.Messages) != 2 {
		t.Fatalf("artifact Messages len = %d, want 2 (body + metadata summary): %+v", len(s.Messages), s.Messages)
	}
	if s.Messages[0].Role != "assistant" || s.Messages[1].Role != RoleSummary {
		t.Fatalf("artifact roles = [%s, %s], want [assistant, summary]", s.Messages[0].Role, s.Messages[1].Role)
	}
	for _, m := range s.Messages {
		if m.Role == "user" {
			t.Fatalf("artifact must NEVER emit user role: %+v", m)
		}
	}
	if !strings.Contains(s.Messages[0].Text, "preserve serverUrl") || !strings.Contains(s.Messages[1].Text, "Migration blueprint") {
		t.Fatalf("unexpected artifact message texts: %+v", s.Messages)
	}
	if sz, st := antigravityArtifactSidecar(planPath); sz == 0 || st == 0 {
		t.Fatalf("antigravityArtifactSidecar = (%d, %d), want non-zero for .metadata.json", sz, st)
	}
}

func TestAntigravitySwarmBoardAndEchoDedup(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", root)
	coordID := "coord-swarm-1"
	workerID := "worker-swarm-1"

	swarmDir := filepath.Join(root, "brain", coordID, ".system_generated", "swarm")
	subDir := filepath.Join(root, "brain", coordID, ".system_generated", "subagents")
	workerLogs := filepath.Join(root, "brain", workerID, ".system_generated", "logs")
	for _, d := range []string{swarmDir, subDir, workerLogs, filepath.Join(root, "cache")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	metaCache := `{"conversations":{"coord-swarm-1":{"summary":{"WorkspaceURIs":["file:///work/deja-vu"]}}}}`
	if err := os.WriteFile(filepath.Join(root, "cache", "conversation_metadata.json"), []byte(metaCache), 0o600); err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(swarmDir, "plan.json")
	if err := os.WriteFile(planPath, []byte(`{"goal":{"title":"Wave 5 Plane-A Hardening"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	boardPath := filepath.Join(swarmDir, "board.jsonl")
	boardLines := strings.Join([]string{
		`{"seq":1,"agent":"coordinator","time":"2026-11-26 05:00:00","text":"@coder-sources implement PR-2B"}`,
		`{"seq":2,"agent":"coder-sources","time":"2026-11-26 05:10:00","text":"@reviewer-opus [ready-for-review]"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(boardPath, []byte(boardLines), 0o600); err != nil {
		t.Fatal(err)
	}
	subDesc := `{"subagentDescriptor":{"typeName":"swarm","role":"coder-sources"},"workspaceUris":["file:///work/deja-vu"]}`
	if err := os.WriteFile(filepath.Join(subDir, workerID+".json"), []byte(subDesc), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify discovery & sidecar split for swarm/ directory.
	boards := AntigravitySwarmBoardFiles()
	if !slices.Contains(boards, boardPath) || !IsAntigravitySwarmBoardFile(boardPath) {
		t.Fatalf("swarm board not discovered: %v", boards)
	}
	sidecars := AntigravitySidecarFiles()
	if !slices.Contains(sidecars, planPath) || slices.Contains(sidecars, boardPath) {
		t.Fatalf("swarm sidecars mismatch: sidecars=%v", sidecars)
	}

	// Verify canonical board parsing (full + incremental offset) and strictly non-user roles.
	boardSS, err := ParseAntigravitySwarmBoardFile(boardPath)
	if err != nil || len(boardSS) != 1 {
		t.Fatalf("ParseAntigravitySwarmBoardFile = (%v, %v), want 1 session", boardSS, err)
	}
	bs := boardSS[0]
	if bs.ID != "swarm-"+coordID || bs.OrigID != "" || bs.Kind != "swarm" || bs.Parent != coordID || bs.Project != "work/deja-vu" {
		t.Fatalf("unexpected board session metadata: %+v", bs)
	}
	if bs.Title != "[swarm] Wave 5 Plane-A Hardening" {
		t.Fatalf("board Title = %q, want %q", bs.Title, "[swarm] Wave 5 Plane-A Hardening")
	}
	if len(bs.Messages) != 2 {
		t.Fatalf("board Messages len = %d, want 2", len(bs.Messages))
	}
	for _, m := range bs.Messages {
		if m.Role != "assistant" {
			t.Fatalf("board message Role = %q, want assistant (NEVER user)", m.Role)
		}
	}
	if !strings.Contains(bs.Messages[0].Text, "[#1 @coordinator]") || !strings.Contains(bs.Messages[1].Text, "[#2 @coder-sources]") {
		t.Fatalf("unexpected board message texts: %+v", bs.Messages)
	}
	firstBoardNL := int64(strings.IndexByte(boardLines, '\n') + 1)
	boardTail, err := ParseAntigravitySwarmBoardFileFromOffset(boardPath, firstBoardNL)
	if err != nil || len(boardTail) != 1 || len(boardTail[0].Messages) != 1 {
		t.Fatalf("ParseAntigravitySwarmBoardFileFromOffset = (%v, %v), want 1 message", boardTail, err)
	}
	if !boardTail[0].Started.Equal(bs.Started) {
		t.Fatalf("board offset Started = %v, want %v", boardTail[0].Started, bs.Started)
	}

	// Build a child worker transcript with normal read_board, middle-truncated
	// read_board, roster status, and swarm_wait echoes alongside real edits/commands.
	hugeBoardEcho := fmt.Sprintf("Created At: 2026-11-26T05:01:00Z\nCompleted At: 2026-11-26T05:01:00Z\n{\"messages\":[{\"seq\":1,\"agent\":\"coordinator\",\"text\":%q}],\"head\":2}", strings.Repeat("BOARD_BLOAD_TOKEN ", 400))
	truncBoardEcho := "Created At: 2026-11-26T05:02:00Z\nCompleted At: 2026-11-26T05:02:00Z\nThe tool's output was truncated due to being too long.\n{\"messages\":[{\"seq\":1,\"agent\":\"coordinator\",\"text\":\"TRUNCATED_BOARD_TOKEN\"}]}"
	rosterEcho := "Created At: 2026-11-26T05:02:30Z\nCompleted At: 2026-11-26T05:02:30Z\n{\"members\":[{\"name\":\"coordinator\",\"state\":\"waiting\"}]}"
	waitEcho := "Created At: 2026-11-26T05:03:00Z\nCompleted At: 2026-11-26T05:03:00Z\nWaiting for a message that calls on you by name."

	workerSteps := []map[string]any{
		{
			"step_index": 0, "source": "MODEL", "type": "PLANNER_RESPONSE",
			"created_at": "2026-11-26T05:00:30Z",
			"content":    "Reading board and updating antigravity.go",
			"tool_calls": []any{
				map[string]any{"name": "read_board", "args": map[string]any{"since": 0}},
				map[string]any{"name": "edit_file", "args": map[string]any{
					"Path":        "/work/deja-vu/internal/sources/antigravity.go",
					"Target":      "oldCode()",
					"Replacement": "func newCode(x int) int {\n\t// hydrated checkpoint helper\n\treturn x + 1\n}\n",
				}},
			},
		},
		{"step_index": 1, "source": "MODEL", "type": "GENERIC", "created_at": "2026-11-26T05:01:00Z", "content": hugeBoardEcho},
		{"step_index": 2, "source": "MODEL", "type": "GENERIC", "created_at": "2026-11-26T05:02:00Z", "content": truncBoardEcho},
		{"step_index": 3, "source": "MODEL", "type": "GENERIC", "created_at": "2026-11-26T05:02:30Z", "content": rosterEcho},
		{"step_index": 4, "source": "MODEL", "type": "GENERIC", "created_at": "2026-11-26T05:03:00Z", "content": waitEcho},
		{
			"step_index": 5, "source": "MODEL", "type": "GENERIC", "created_at": "2026-11-26T05:04:00Z",
			"content": "Created At: 2026-11-26T05:04:00Z\nCompleted At: 2026-11-26T05:04:00Z\nTask Description: go test ./internal/sources\nCommand exited with code 0.\nOutput:\nPASS\n{\"messages\":[{\"seq\":1,\"agent\":\"test\"}],\"head\":1}",
		},
	}
	var sb strings.Builder
	for _, st := range workerSteps {
		b, mErr := json.Marshal(st)
		if mErr != nil {
			t.Fatal(mErr)
		}
		sb.Write(b)
		sb.WriteByte('\n')
	}
	workerTranscript := filepath.Join(workerLogs, "transcript.jsonl")
	if err := os.WriteFile(workerTranscript, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	workerSS, err := ParseAntigravityFile(workerTranscript)
	if err != nil || len(workerSS) != 1 {
		t.Fatalf("ParseAntigravityFile(worker) = (%v, %v), want 1 session", workerSS, err)
	}
	ws := workerSS[0]
	var sawPlanner, sawEdit, sawWrote, sawCmd, sawCmdOut bool
	for _, m := range ws.Messages {
		if strings.Contains(m.Text, "BOARD_BLOAD_TOKEN") ||
			strings.Contains(m.Text, "TRUNCATED_BOARD_TOKEN") ||
			strings.Contains(m.Text, `"members":[{"name":"coordinator"`) ||
			strings.Contains(m.Text, "Waiting for a message that calls on you by name") {
			t.Fatalf("swarm board/wait echo leaked into worker transcript: role=%s text=%q", m.Role, m.Text)
		}
		switch m.Role {
		case "assistant":
			if strings.Contains(m.Text, "Reading board and updating antigravity.go") {
				sawPlanner = true
			}
		case RoleEdit:
			if strings.Contains(m.Text, "oldCode()") {
				sawEdit = true
			}
		case RoleWrote:
			if strings.Contains(m.Text, "/work/deja-vu/internal/sources/antigravity.go") {
				sawWrote = true
			}
		case RoleCommand:
			if strings.Contains(m.Text, "go test ./internal/sources") {
				sawCmd = true
			}
		case RoleToolOutput:
			if strings.Contains(m.Text, "PASS") {
				sawCmdOut = true
			}
		}
	}
	if !sawPlanner || !sawEdit || !sawWrote || !sawCmd || !sawCmdOut {
		t.Fatalf("real worker records dropped: planner=%v edit=%v wrote=%v cmd=%v cmdOut=%v msgs=%+v",
			sawPlanner, sawEdit, sawWrote, sawCmd, sawCmdOut, ws.Messages)
	}

	// Registry LoadAntigravity must load transcripts, artifacts, and swarm boards together.
	all := LoadAntigravity()
	var sawBoard, sawWorker bool
	for _, s := range all {
		if s.ID == "swarm-"+coordID {
			sawBoard = true
		}
		if s.ID == workerID {
			sawWorker = true
		}
	}
	if !sawBoard || !sawWorker {
		t.Fatalf("LoadAntigravity() missing sessions: sawBoard=%v sawWorker=%v", sawBoard, sawWorker)
	}
}
