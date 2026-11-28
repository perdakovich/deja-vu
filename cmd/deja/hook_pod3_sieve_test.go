package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func TestPod3SymmapRetainsOver64FileMtimesAndSurvivesPast60s(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	claudeProj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-proj")
	if err := os.MkdirAll(claudeProj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeProj, "seed.jsonl"),
		[]byte(`{"type":"user","message":{"role":"user","content":"seed"},"timestamp":"2026-07-01T10:00:00Z","sessionId":"seed","cwd":"/repo"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := index.Ensure(dir, "", false, nil); err != nil {
		t.Fatal(err)
	}

	prevDir := getActiveDejaDir()
	setActiveDejaDir(dir)
	t.Cleanup(func() { setActiveDejaDir(prevDir) })

	repo := filepath.Join(tmp, "big-repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repoSymbolMapCache.Delete(repo) })

	const fileCount = 100
	for i := range fileCount {
		p := filepath.Join(pkgDir, fmt.Sprintf("mod_%03d.go", i))
		body := fmt.Sprintf("package pkg\n\nfunc Handler%03d() int { return %d }\n", i, i)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	idx := loadRepoSymbolMap(repo)
	if idx.numFiles != fileCount {
		t.Fatalf("idx.numFiles = %d, want %d", idx.numFiles, fileCount)
	}
	if idx.capped {
		t.Fatalf("expected uncapped symmap for %d small files", fileCount)
	}
	if len(idx.fileMtimes) != fileCount || len(idx.fileSizes) != fileCount {
		t.Fatalf("expected >64 per-file mtimes/sizes retained: fileMtimes=%d fileSizes=%d want=%d",
			len(idx.fileMtimes), len(idx.fileSizes), fileCount)
	}

	// Age the persisted snapshot past the old 60s TTL (10m old) with unchanged mtimes.
	aged := idx
	aged.at = time.Now().Add(-10 * time.Minute)
	saveRepoSymbolMapToDisk(dir, safeScanRoot(repo), repo, aged)
	repoSymbolMapCache.Delete(repo)

	diskHit, ok := loadRepoSymbolMapFromDisk(dir, safeScanRoot(repo), repo)
	if !ok {
		t.Fatal("expected mtime-validated 100-file .symmap to survive past 60s without blind rebuild")
	}
	if diskHit.numFiles != fileCount || len(diskHit.fileMtimes) != fileCount {
		t.Fatalf("unexpected reloaded symmap: numFiles=%d fileMtimes=%d", diskHit.numFiles, len(diskHit.fileMtimes))
	}

	// In-place edit on file #85 (> 64) with restored parent dir mtime MUST invalidate cache.
	dirBefore, err := os.Stat(pkgDir)
	if err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(pkgDir, "mod_085.go")
	if err := os.WriteFile(targetFile, []byte("package pkg\n\nfunc Handler085Updated() int { return 850 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(targetFile, future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(pkgDir, dirBefore.ModTime(), dirBefore.ModTime()); err != nil {
		t.Fatal(err)
	}
	repoSymbolMapCache.Delete(repo)
	if _, ok := loadRepoSymbolMapFromDisk(dir, safeScanRoot(repo), repo); ok {
		t.Fatal("expected in-place edit to file #85 (>64) to invalidate disk .symmap even with unchanged parent dir mtime")
	}

	// Capped snapshot aged past 60s fallback TTL MUST expire.
	cappedSnap := idx
	cappedSnap.capped = true
	cappedSnap.at = time.Now().Add(-90 * time.Second)
	saveRepoSymbolMapToDisk(dir, safeScanRoot(repo), repo, cappedSnap)
	if _, ok := loadRepoSymbolMapFromDisk(dir, safeScanRoot(repo), repo); ok {
		t.Fatal("expected capped snapshot aged 90s (>60s fallback TTL) to expire")
	}
}

func TestPod3Gate2And3SilenceFillerAndSpeedupZeroOverlap(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)
	claudeRoot := os.Getenv("DEJA_CLAUDE_ROOT")

	repo := filepath.Join(tmp, "work", "deja-vu")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "scripts", "longmemeval"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/deja-vu\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lmeMain := filepath.Join(repo, "scripts", "longmemeval", "main.go")
	if err := os.WriteFile(lmeMain, []byte("package main\n\nfunc EvaluateBenchmark() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "scripts", "longmemeval", "main_test.go"),
		[]byte("package main\n\nimport \"testing\"\n\nfunc TestEvaluateBenchmark(t *testing.T) { EvaluateBenchmark() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repoSymbolMapCache.Delete(repo) })

	// Seed past sessions mentioning conversational filler & "speedup" while editing longmemeval/main.go.
	writeClaudeFixture(t, filepath.Join(claudeRoot, "deja-vu", "s-speed.jsonl"), "s-speed", []string{
		fmt.Sprintf(`{"type":"user","sessionId":"s-speed","cwd":%q,"timestamp":"2026-10-01T10:00:00Z","message":{"role":"user","content":"speedup benchmark evaluation"}}`, repo),
		fmt.Sprintf(`{"type":"assistant","sessionId":"s-speed","cwd":%q,"timestamp":"2026-10-01T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"e1","name":"Edit","input":{"file_path":%q,"old_string":"EvaluateBenchmark() {}","new_string":"EvaluateBenchmark() {}"}},{"type":"text","text":"Speedup applied to scripts/longmemeval/main.go; yeah all fully done and finished, hows it going?"}]}}`, repo, lmeMain),
	})
	writeClaudeFixture(t, filepath.Join(claudeRoot, "deja-vu", "s-ack.jsonl"), "s-ack", []string{
		fmt.Sprintf(`{"type":"user","sessionId":"s-ack","cwd":%q,"timestamp":"2026-10-02T10:00:00Z","message":{"role":"user","content":"yea yeah hows it going all fully done and finished"}}`, repo),
		fmt.Sprintf(`{"type":"assistant","sessionId":"s-ack","cwd":%q,"timestamp":"2026-10-02T10:01:00Z","message":{"role":"assistant","content":"Yes, everything is fully done and finished; yea it is going well."}}`, repo),
	})
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	for i, noisy := range []string{
		"yea",
		"yeah",
		"hows it going?",
		"all fully done and finished?",
		"speedup",
		"братан ало норм ладно",
	} {
		var out bytes.Buffer
		payload := fmt.Sprintf(`{"prompt":%q,"session_id":"live-noise-%d","cwd":%q}`, noisy, i, repo)
		if err := runHookPromptMode(dir, strings.NewReader(payload), &out, true); err != nil {
			t.Fatalf("runHookPromptMode(%q): %v", noisy, err)
		}
		if got := strings.TrimSpace(out.String()); got != "" {
			t.Errorf("noisy prompt %q emitted hook output (want empty):\n%s", noisy, got)
		}
		if loc, _ := promptTaskTargetsLine(dir, repo, noisy, nil, nil); loc != "" {
			t.Errorf("promptTaskTargetsLine(%q) emitted %q, want empty", noisy, loc)
		}
	}

	// Direct regression guard for hook_nudge_localize.go:1667 zero-match synthetic anchorHit.
	params := &taskScoreParams{
		histBoost:    map[string]float64{"scripts/longmemeval/main.go": 3.5},
		histSessions: map[string]int{"scripts/longmemeval/main.go": 1},
		bm25Boost:    map[string]float64{"scripts/longmemeval/main.go": 3.5},
		bm25Sessions: map[string]int{"scripts/longmemeval/main.go": 1},
	}
	addScore, addRare, anchor := scoreSessionBoostSignals("scripts/longmemeval/main.go", params, 0, 0, false)
	if anchor || addRare > 0 || addScore > 0 {
		t.Fatalf("scoreSessionBoostSignals fabricated zero-overlap anchor: addScore=%.2f addRare=%d anchor=%v", addScore, addRare, anchor)
	}
}

func TestPod3Gate1WebResearchQuarantineAndNotesAllowlist(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	aimodeRoot := filepath.Join(tmp, "gorge", "ai-mode")
	geminiRoot := filepath.Join(tmp, "gorge", "gemini")
	if err := os.MkdirAll(aimodeRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(geminiRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_AIMODE_ROOT", aimodeRoot)
	t.Setenv("DEJA_GEMINI_WEB_ROOT", geminiRoot)

	aiCrv := `---yaml
id: "ai-mode:b0ce605d"
chat_id: "b0ce605d"
title: "quasarchronicle philosophy inquiry"
generator: "gorge:ai-mode@1"
created_at: "2026-11-24T02:07:28Z"
updated_at: "2026-11-24T09:53:31Z"
---

{#turn-t_1 turn-num=1 date="2026-11-24T02:07:28Z"}
::: turn [#1 id="t_1"]
::: user
quasarchronicle metaphysical doctrine overview
:::

::: model
quasarchronicle metaphysical doctrine explains Kantian antinomies in web research.
:::
:::
`
	gemCrv := `---yaml
id: "gemini-web:99aabbcc"
chat_id: "99aabbcc"
title: "nebulaorchard recipe notes"
generator: "gorge:gemini@1"
created_at: "2026-11-24T03:00:00Z"
updated_at: "2026-11-24T03:05:00Z"
---

{#turn-t_1 turn-num=1 date="2026-11-24T03:00:00Z"}
::: turn [#1 id="t_1"]
::: user
nebulaorchard botanical syrup method
:::

::: model
nebulaorchard botanical syrup uses cold maceration and citrus peel.
:::
:::
`
	if err := os.WriteFile(filepath.Join(aimodeRoot, "b0ce605d-quasarchronicle.crv"), []byte(aiCrv), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(geminiRoot, "99aabbcc-nebulaorchard.crv"), []byte(gemCrv), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	if cwdAllowsWebResearchHarnesses("/work/myrepo") || cwdAllowsWebResearchHarnesses("/tmp/ai") {
		t.Fatal("coding workspaces must quarantine web research harnesses")
	}
	if !cwdAllowsWebResearchHarnesses("/home/user/Documents/Notes/gorge") || !cwdAllowsWebResearchHarnesses("/home/user/Documents/Notes") {
		t.Fatal("gorge/Notes directories must allow web research harnesses")
	}

	// Coding repo cwd: ai-mode and gemini-web MUST be quarantined from ambient hooks.
	codingRepo := filepath.Join(tmp, "work", "myrepo")
	if err := os.MkdirAll(filepath.Join(codingRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sid    string
		prompt string
	}{
		{"code-1", "quasarchronicle metaphysical doctrine"},
		{"code-2", "nebulaorchard botanical syrup"},
	} {
		var out bytes.Buffer
		payload := fmt.Sprintf(`{"prompt":%q,"session_id":%q,"cwd":%q}`, tc.prompt, tc.sid, codingRepo)
		if err := runHookPromptMode(dir, strings.NewReader(payload), &out, true); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(out.String()) != "" {
			t.Fatalf("web-research session leaked into coding hook (%q):\n%s", tc.prompt, out.String())
		}
	}

	// Notes/gorge cwd: web-research sessions ARE allowed in ambient hooks.
	notesDir := filepath.Join(tmp, "Documents", "Notes", "gorge")
	if err := os.MkdirAll(notesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var notesOut bytes.Buffer
	notesPayload := fmt.Sprintf(`{"prompt":"quasarchronicle metaphysical doctrine","session_id":"notes-1","cwd":%q}`, notesDir)
	if err := runHookPromptMode(dir, strings.NewReader(notesPayload), &notesOut, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(notesOut.String(), "Kantian antinomies") {
		t.Fatalf("expected Notes/gorge cwd to allow ai-mode hook recall, got:\n%s", notesOut.String())
	}

	// Explicit CLI `deja recall` MUST still see ai-mode & gemini-web from any cwd.
	var recallOut bytes.Buffer
	if err := runRecall(dir, []string{"quasarchronicle", "metaphysical"}, &recallOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(recallOut.String(), "Kantian antinomies") {
		t.Fatalf("explicit deja recall must retain full cross-domain access, got:\n%s", recallOut.String())
	}
}

func TestPod3Gate4SwarmAndArtifactSelfEchoSuppression(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	agyRoot := filepath.Join(tmp, "antigravity-cli")
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", agyRoot)

	repo := filepath.Join(tmp, "work", "myproj")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	const coordID = "coord-5555-aaaa"
	const workerID = "worker-7777-bbbb"
	const pastID = "past-9999-cccc"

	coordDir := filepath.Join(agyRoot, "brain", coordID)
	coordLogs := filepath.Join(coordDir, ".system_generated", "logs")
	coordSwarm := filepath.Join(coordDir, ".system_generated", "swarm")
	coordSubs := filepath.Join(coordDir, ".system_generated", "subagents")
	workerLogs := filepath.Join(agyRoot, "brain", workerID, ".system_generated", "logs")
	for _, d := range []string{coordLogs, coordSwarm, coordSubs, workerLogs} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Coordinator transcript, active swarm board, active plan artifact, and worker subagent descriptor.
	coordTranscript := filepath.Join(coordLogs, "transcript.jsonl")
	if err := os.WriteFile(coordTranscript, []byte(
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-11-28T01:00:00Z","content":"<USER_REQUEST>\nCoordinate xylophonequadrant rollout in `+repo+`\n</USER_REQUEST>"}`+"\n"+
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-11-28T01:00:05Z","content":"Starting xylophonequadrant swarm."}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coordSwarm, "board.jsonl"), []byte(
		`{"seq":1,"agent":"coordinator","time":"2026-11-28T01:01:00Z","text":"LIVE_SWARM_ECHO_MARKER xylophonequadrant checklist for `+repo+`"}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coordDir, "implementation_plan.md"), []byte(
		"# Implementation Plan\n\nLIVE_ARTIFACT_ECHO_MARKER xylophonequadrant rollout plan for "+repo+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coordSubs, workerID+".json"), []byte(
		fmt.Sprintf(`{"subagentDescriptor":{"role":"pod3-impl"},"workspaceUris":["file://%s"]}`, filepath.ToSlash(repo)),
	), 0o644); err != nil {
		t.Fatal(err)
	}
	workerTranscript := filepath.Join(workerLogs, "transcript.jsonl")
	if err := os.WriteFile(workerTranscript, []byte(
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-11-28T01:02:00Z","content":"<USER_REQUEST>\nWork on xylophonequadrant\n</USER_REQUEST>"}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	// Unrelated historical session on the same topic that SHOULD still be recalled.
	claudeRoot := os.Getenv("DEJA_CLAUDE_ROOT")
	writeClaudeFixture(t, filepath.Join(claudeRoot, "myproj", pastID+".jsonl"), pastID, []string{
		fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"timestamp":"2026-11-20T10:00:00Z","message":{"role":"user","content":"how did we configure xylophonequadrant thresholds?"}}`, pastID, repo),
		fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":%q,"timestamp":"2026-11-20T10:01:00Z","message":{"role":"assistant","content":"PAST_VALID_RECALL_MARKER: We settled on xylophonequadrant threshold=42 in myproj."}}`, pastID, repo),
	})

	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name           string
		sessionID      string
		transcriptPath string
	}{
		{"coordinator", coordID, coordTranscript},
		{"swarm_worker", workerID, workerTranscript},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Reset project-wide injection cooldown between subtests so both
			// coordinator and swarm_worker independently observe past-9999-cccc.
			_ = os.Remove(dir + ".hookseen")
			var out bytes.Buffer
			payload := fmt.Sprintf(`{"prompt":"check xylophonequadrant thresholds","session_id":%q,"transcript_path":%q,"harness":"antigravity","cwd":%q}`,
				tc.sessionID, tc.transcriptPath, repo)
			if err := runHookPromptMode(dir, strings.NewReader(payload), &out, true); err != nil {
				t.Fatal(err)
			}
			got := out.String()
			if strings.Contains(got, "LIVE_SWARM_ECHO_MARKER") || strings.Contains(got, "swarm-"+coordID) {
				t.Fatalf("%s echoed active swarm board back into <deja-recall>:\n%s", tc.name, got)
			}
			if strings.Contains(got, "LIVE_ARTIFACT_ECHO_MARKER") || strings.Contains(got, "artifact-"+coordID) {
				t.Fatalf("%s echoed active artifact back into <deja-recall>:\n%s", tc.name, got)
			}
			if !strings.Contains(got, "PAST_VALID_RECALL_MARKER") {
				t.Fatalf("%s failed to recall legitimate past session %s:\n%s", tc.name, pastID, got)
			}
		})
	}
}

func TestPod3Gate4And5WeakPointerCrossRepoAndBoilerplateGuards(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)
	claudeRoot := os.Getenv("DEJA_CLAUDE_ROOT")

	// 1. Unconfident or non-digest-worthy match MUST NOT emit weak pointer.
	sample := []model.Session{{
		Harness: "claude", ID: "s1", Project: "work/app", Updated: time.Now(),
		Messages: []model.Message{{Role: "user", Text: "something about widget"}},
	}}
	if _, _, _, built := buildPromptBlockCandidate(dir, "", "live", "widget", "", "", sample, sample, []int{1}, []int{0}, nil, []string{"widget"}, false, false, false, nil, nil, 0); built {
		t.Fatal("expected !confident && !pickerWorthDigest to emit no weak pointer")
	}
	if _, _, _, built := buildPromptBlockCandidate(dir, "", "live", "widget", "", "", sample, sample, []int{1}, []int{0}, nil, []string{"widget"}, false, true, false, nil, nil, 0); built {
		t.Fatal("expected !confident to emit no weak pointer")
	}

	// 2. Cross-repo file bleed from sibling repo under HOME or another repo MUST be blocked.
	homeDir := os.Getenv("HOME")
	apinetRepo := filepath.Join(homeDir, "Projects", "apinet")
	phasmaRepo := filepath.Join(homeDir, "Projects", "phasma")
	if err := os.MkdirAll(filepath.Join(apinetRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(apinetRepo, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(phasmaRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	listenerPy := filepath.Join(apinetRepo, "scripts", "listener.py")
	if err := os.WriteFile(listenerPy, []byte("def listen():\n    return True\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(phasmaRepo, "vpn.go"), []byte("package phasma\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		sid := fmt.Sprintf("api-%d", i)
		writeClaudeFixture(t, filepath.Join(claudeRoot, "apinet", sid+".jsonl"), sid, []string{
			fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"timestamp":"2026-11-1%dT10:00:00Z","message":{"role":"user","content":"fix listener port binding"}}`, sid, apinetRepo, i),
			fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":%q,"timestamp":"2026-11-1%dT10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"e%d","name":"Edit","input":{"file_path":%q,"old_string":"True","new_string":"True"}}]}}`, sid, apinetRepo, i, i, listenerPy),
		})
	}
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	ranked := []model.Session{
		{Harness: "claude", ID: "api-1", Project: "Projects/apinet"},
		{Harness: "claude", ID: "api-2", Project: "Projects/apinet"},
	}
	if got := sessionActionMapLineForPrompt(dir, homeDir, "listener", ranked, nil); got != "" {
		t.Fatalf("expected HOME cwd to block cross-repo sessionActionMapLineForPrompt bleed, got %q", got)
	}
	if got, _ := rankedTouchedConsensusLineForPrompt(dir, homeDir, "listener", ranked, []int{2, 2}, []int{1, 1}, nil, nil); got != "" {
		t.Fatalf("expected HOME cwd to block cross-repo rankedTouchedConsensusLine bleed, got %q", got)
	}
	if got := sessionActionMapLineForPrompt(dir, phasmaRepo, "listener", ranked, nil); got != "" {
		t.Fatalf("expected phasma repo cwd to block apinet sessionActionMapLineForPrompt bleed, got %q", got)
	}

	// 3. Antigravity boilerplate stripping & tool-file command target compatibility.
	rawText := "Created At: 2026-11-28T05:10:12+03:00\nCompleted At: 2026-11-28T05:10:15+03:00\nTask Description: Run audit\nThe tool's output was truncated due to being too long. You can find it in /tmp/x.\nWe settled on keeping retry budget at 3."
	cleaned := stripAntigravityBoilerplate(rawText)
	if cleaned != "We settled on keeping retry budget at 3." {
		t.Fatalf("stripAntigravityBoilerplate = %q", cleaned)
	}
	if !isEphemeralCompletionReport("Task Description: investigate cache") ||
		!isEphemeralCompletionReport("The tool's output was truncated due to being too long.") ||
		!isEphemeralCompletionReport("Created At: 2026-11-28T05:10:12+03:00") {
		t.Fatal("expected isEphemeralCompletionReport to reject Antigravity boilerplate")
	}

	// 4. ranMatchesFileTarget rejects cross-language, doc/unit, and wrong-subdir test commands.
	if ranMatchesFileTarget(phasmaRepo, "xentg-history-sync.service", " — ran here and passed: `pytest src/gb/tests/` (3 sessions)") {
		t.Fatal("expected systemd .service file to reject pytest src/gb/tests/")
	}
	if ranMatchesFileTarget(phasmaRepo, "docs/omniroute.md", " — ran here and passed: `pytest src/agyctl/tests/` (2 sessions)") {
		t.Fatal("expected markdown doc to reject pytest src/agyctl/tests/")
	}
	if ranMatchesFileTarget(phasmaRepo, "internal/index/fixpair.go", " — ran here and passed: `go test ./internal/search/...` (3 sessions)") {
		t.Fatal("expected wrong Go subdir test command to be rejected")
	}
	if !ranMatchesFileTarget(phasmaRepo, "internal/search/worth.go", " — ran here and passed: `go test ./internal/search/...` (3 sessions)") {
		t.Fatal("expected matching Go subdir test command to pass")
	}
	if !ranMatchesFileTarget(phasmaRepo, "src/gb/client.py", " — ran here and passed: `pytest src/gb/tests/` (3 sessions)") {
		t.Fatal("expected matching Python subdir test command to pass")
	}

	// 5. Read-only file hook preserves .deja/memory.jsonl guardrails while suppressing bare test_cmd_only.
	memRepo := filepath.Join(tmp, "work", "memrepo")
	if err := os.MkdirAll(filepath.Join(memRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	srvPy := filepath.Join(memRepo, "server.py")
	if err := os.WriteFile(srvPy, []byte("def handle_request():\n    pass\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sources.AddRepoEntries(memRepo, []sources.RepoEntry{{
		ID:    "srv-guard",
		Kind:  "rule",
		Text:  "Always bind server.py to loopback 127.0.0.1 only.",
		Files: []string{"server.py"},
		From:  "deja 2026-11-28",
	}}); err != nil {
		t.Fatal(err)
	}
	if got := fileHookLineOutsideWithMode(dir, memRepo, srvPy, "", true, nil); !strings.Contains(got, "Always bind server.py to loopback 127.0.0.1 only.") {
		t.Fatalf("readOnly file hook must preserve .deja/memory.jsonl guardrail, got %q", got)
	}
}
