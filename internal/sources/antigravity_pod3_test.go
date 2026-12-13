package sources

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

func TestAntigravityBoardTimeLocalVsRFC3339(t *testing.T) {
	// Pin time.Local to +03:00 (Europe/Moscow) deterministically so UTC vs local
	// parsing bugs (+3h clock skew) reproduce regardless of host TZ.
	origLocal := time.Local
	msk := time.FixedZone("MSK", 3*3600)
	time.Local = msk
	defer func() { time.Local = origLocal }()

	naiveSpace := parseAntigravityBoardTime("2026-11-28 05:00:00")
	wantSpace := time.Date(2026, 11, 28, 5, 0, 0, 0, msk)
	if !naiveSpace.Equal(wantSpace) {
		t.Fatalf("naive space timestamp = %v (UTC %v), want %v (UTC %v)", naiveSpace, naiveSpace.UTC(), wantSpace, wantSpace.UTC())
	}

	naiveT := parseAntigravityBoardTime("2026-11-28T05:15:30")
	wantT := time.Date(2026, 11, 28, 5, 15, 30, 0, msk)
	if !naiveT.Equal(wantT) {
		t.Fatalf("naive T timestamp = %v, want %v", naiveT, wantT)
	}

	naiveFrac := parseAntigravityBoardTime("2026-11-28 05:15:30.123456")
	wantFrac := time.Date(2026, 11, 28, 5, 15, 30, 123456000, msk)
	if !naiveFrac.Equal(wantFrac) {
		t.Fatalf("naive fractional timestamp = %v, want %v", naiveFrac, wantFrac)
	}

	zulu := parseAntigravityBoardTime("2026-11-28T02:00:00Z")
	wantZulu := time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)
	if !zulu.Equal(wantZulu) {
		t.Fatalf("RFC3339 Z timestamp = %v, want %v", zulu, wantZulu)
	}

	withOffset := parseAntigravityBoardTime("2026-11-28T05:00:00+03:00")
	if !withOffset.Equal(wantSpace) {
		t.Fatalf("RFC3339 offset timestamp = %v, want %v", withOffset, wantSpace)
	}
}

func TestAntigravityRootsDeduplicatesSymlinkedBrainAndKeepsCacheProject(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("AGY_ACP_GEMINI_DIR", "")
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", "")

	// rootA (~/.gemini/antigravity) sorts first alphabetically, holds cache/,
	// and symlinks brain -> ../antigravity-cli/brain (real brain dir).
	rootA := filepath.Join(home, ".gemini", "antigravity")
	rootB := filepath.Join(home, ".gemini", "antigravity-cli")
	rootC := filepath.Join(home, ".gemini", "antigravity-ide")
	rootOther := filepath.Join(home, ".gemini", "antigravity-browser-profile")

	convID := "conv-symlink-1"
	planDir := filepath.Join(rootB, "brain", convID)
	swarmDir := filepath.Join(planDir, ".system_generated", "swarm")
	logsDir := filepath.Join(planDir, ".system_generated", "logs")
	subLogsDir := filepath.Join(planDir, ".system_generated", "subagents", "sub-1", ".system_generated", "logs")
	ideLogsDir := filepath.Join(rootC, "brain", "conv-ide-2", ".system_generated", "logs")

	for _, d := range []string{
		filepath.Join(rootA, "cache"),
		swarmDir,
		logsDir,
		subLogsDir,
		ideLogsDir,
		rootOther,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(rootB, "brain"), filepath.Join(rootA, "brain")); err != nil {
		t.Fatal(err)
	}

	// Put workspace attribution only in rootA/cache/conversation_metadata.json.
	metaCache := `{"conversations":{"conv-symlink-1":{"summary":{"WorkspaceURIs":["file:///work/alpha-cache"]}}}}`
	if err := os.WriteFile(filepath.Join(rootA, "cache", "conversation_metadata.json"), []byte(metaCache), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootA, "settings.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	transcriptLine := `{"step_index":0,"source":"USER_EXPLICIT","created_at":"2026-11-28T02:00:00Z","content":"hello"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-11-28T02:00:05Z","content":"ok"}` + "\n"
	for _, p := range []string{
		filepath.Join(logsDir, "transcript.jsonl"),
		filepath.Join(subLogsDir, "transcript.jsonl"),
		filepath.Join(ideLogsDir, "transcript.jsonl"),
	} {
		if err := os.WriteFile(p, []byte(transcriptLine), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	planMD := filepath.Join(planDir, "plan.md")
	if err := os.WriteFile(planMD, []byte("# Plan\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	boardJSONL := filepath.Join(swarmDir, "board.jsonl")
	if err := os.WriteFile(boardJSONL, []byte(`{"seq":1,"agent":"coordinator","time":"2026-11-28T02:00:00Z","text":"hi"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	roots := AntigravityRoots()
	if slices.Contains(roots, rootA) {
		t.Fatalf("AntigravityRoots kept symlink-brain root %q alongside target %q: %v", rootA, rootB, roots)
	}
	if !slices.Contains(roots, rootB) || !slices.Contains(roots, rootC) || !slices.Contains(roots, rootOther) {
		t.Fatalf("AntigravityRoots = %v, want to keep %q, %q, %q", roots, rootB, rootC, rootOther)
	}

	if got := AntigravityTranscripts(); len(got) != 2 {
		t.Fatalf("AntigravityTranscripts count = %d (%v), want 2 (no symlink double-walk)", len(got), got)
	}
	if got := AntigravityArtifactFiles(); len(got) != 1 || got[0] != planMD {
		t.Fatalf("AntigravityArtifactFiles = %v, want [%s]", got, planMD)
	}
	if got := AntigravitySwarmBoardFiles(); len(got) != 1 || got[0] != boardJSONL {
		t.Fatalf("AntigravitySwarmBoardFiles = %v, want [%s]", got, boardJSONL)
	}

	// Project attribution still resolves from rootA/cache even though rootA was
	// deduplicated from AntigravityRoots().
	if gotProj := antigravityProject(convID); gotProj != "work/alpha-cache" {
		t.Fatalf("antigravityProject(%q) = %q, want %q", convID, gotProj, "work/alpha-cache")
	}
	artSS, err := ParseAntigravityArtifactFile(planMD)
	if err != nil || len(artSS) != 1 {
		t.Fatalf("ParseAntigravityArtifactFile = (%v, %v)", artSS, err)
	}
	if artSS[0].OrigID != "" || artSS[0].Kind != "artifact" || artSS[0].Parent != convID || artSS[0].Project != "work/alpha-cache" {
		t.Fatalf("artifact metadata = %+v", artSS[0])
	}
	boardSS, err := ParseAntigravitySwarmBoardFile(boardJSONL)
	if err != nil || len(boardSS) != 1 {
		t.Fatalf("ParseAntigravitySwarmBoardFile = (%v, %v)", boardSS, err)
	}
	if boardSS[0].OrigID != "" || boardSS[0].Kind != "swarm" || boardSS[0].Parent != convID || boardSS[0].Project != "work/alpha-cache" {
		t.Fatalf("board metadata = %+v", boardSS[0])
	}
}

func TestAntigravitySubagentResumesIncrementalAppends(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", root)
	t.Setenv("DEJA_INCLUDE_SUBAGENTS", "")
	t.Setenv("DEJA_FULL", "")

	subDir := filepath.Join(root, "brain", "worker-1", ".system_generated", "logs")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	subMetaDir := filepath.Join(root, "brain", "parent-1", ".system_generated", "subagents")
	if err := os.MkdirAll(subMetaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subMetaDir, "worker-1.json"), []byte(`{"subagentDescriptor":{"role":"worker"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	subPath := filepath.Join(subDir, "transcript.jsonl")

	prefix := `{"step_index":0,"source":"USER_EXPLICIT","created_at":"2026-11-28T02:00:00Z","content":"run task"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-11-28T02:00:01Z","content":"working"}` + "\n"
	safeTail := `{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-11-28T02:00:05Z","content":"still working"}` + "\n"
	if err := os.WriteFile(subPath, []byte(prefix+safeTail), 0o600); err != nil {
		t.Fatal(err)
	}
	if !AntigravitySubagentFile(subPath) {
		t.Fatalf("AntigravitySubagentFile(%q) = false, want true", subPath)
	}

	var agyKind *FileKind
	for _, h := range Registry() {
		if h.Name == "antigravity" && len(h.Kinds) > 0 {
			k := h.Kinds[0]
			agyKind = &k
			break
		}
	}
	if agyKind == nil || agyKind.Resumes == nil {
		t.Fatal("antigravity registry entry missing Resumes hook")
	}
	if !agyKind.Resumes(subPath, int64(len(prefix))) {
		t.Fatalf("Resumes(subagent normal append) = false, want true (must not storm full-reparse subagents)")
	}

	// Appending a denied call before any PLANNER_RESPONSE in the tail MUST still
	// force full re-parse (returns false).
	deniedTail := `{"step_index":2,"source":"MODEL","type":"RUN_COMMAND","status":"ERROR","created_at":"2026-11-28T02:00:06Z","content":"Encountered error in tool execution: tool call denied"}` + "\n"
	if err := os.WriteFile(subPath, []byte(prefix+deniedTail), 0o600); err != nil {
		t.Fatal(err)
	}
	if agyKind.Resumes(subPath, int64(len(prefix))) {
		t.Fatalf("Resumes(subagent denied tail) = true, want false")
	}

	// Appending an exit-stamped RUN_COMMAND before any PLANNER_RESPONSE in the
	// tail MUST also return false.
	exitTail := `{"step_index":2,"source":"MODEL","type":"RUN_COMMAND","status":"DONE","created_at":"2026-11-28T02:00:07Z","content":"Command exited with code 0.\nOutput:\nok"}` + "\n"
	if err := os.WriteFile(subPath, []byte(prefix+exitTail), 0o600); err != nil {
		t.Fatal(err)
	}
	if agyKind.Resumes(subPath, int64(len(prefix))) {
		t.Fatalf("Resumes(subagent exit tail) = true, want false")
	}

	// Ensure ParseFrom works for subagent incremental tail cleanly and marks KindSubagent.
	if err := os.WriteFile(subPath, []byte(prefix+safeTail), 0o600); err != nil {
		t.Fatal(err)
	}
	tailSS, err := agyKind.ParseFrom(subPath, int64(len(prefix)), 0)
	if err != nil {
		t.Fatalf("ParseFrom(subagent) error: %v", err)
	}
	if len(tailSS) != 1 || tailSS[0].Kind != model.KindSubagent || tailSS[0].Parent != "parent-1" {
		t.Fatalf("subagent ParseFrom = %+v, want 1 KindSubagent session with Parent parent-1", tailSS)
	}
}
