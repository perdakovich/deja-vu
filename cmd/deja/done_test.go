package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
)

func TestDoneLifecycleKeepsSessionIndexedSkipsWIPAndSupportsUndo(t *testing.T) {
	tmp := hermeticEnv(t)
	projDir := filepath.Join(tmp, "work", "app")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(projDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	root := os.Getenv("DEJA_CLAUDE_ROOT")
	standbyTS := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	writeClaudeFixture(t, filepath.Join(root, "-work-app", "standby.jsonl"), "standby11", []string{
		`{"type":"user","sessionId":"standby11","cwd":"` + projDir + `","timestamp":"` + standbyTS + `","message":{"role":"user","content":"investigate connection pool stall on standby"}}`,
		`{"type":"assistant","sessionId":"standby11","cwd":"` + projDir + `","timestamp":"` + standbyTS + `","message":{"role":"assistant","content":[{"type":"text","text":"Decided to hold off until pgx pool metrics land in src/pool.go."}]}}`,
	})
	doneTS := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	writeClaudeFixture(t, filepath.Join(root, "-work-app", "finished.jsonl"), "finish22", []string{
		`{"type":"user","sessionId":"finish22","cwd":"` + projDir + `","timestamp":"` + doneTS + `","message":{"role":"user","content":"fix herdr snooze cgroup thaw race"}}`,
		`{"type":"assistant","sessionId":"finish22","cwd":"` + projDir + `","timestamp":"` + doneTS + `","message":{"role":"assistant","content":[{"type":"text","text":"Fixed cgroup.freeze rebind in src/snooze.py and verified tests pass."}]}}`,
	})

	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// Before marking done, wip picks the newest session (finish22).
	wipBefore, err := captureRun(t, "wip", "--json")
	if err != nil {
		t.Fatalf("wip before done: %v", err)
	}
	if !strings.Contains(wipBefore, `"session": "finish22"`) {
		t.Fatalf("expected wip before done to pick finish22, got:\n%s", wipBefore)
	}

	// Mark finish22 done.
	out, err := captureRun(t, "done", "finish22")
	if err != nil {
		t.Fatalf("deja done finish22: %v", err)
	}
	if !strings.Contains(out, "marked claude:finish22 done") {
		t.Fatalf("unexpected done output: %q", out)
	}

	// Still 100% indexed and searchable.
	hits := searchHits(t, dir, "cgroup thaw race")
	if len(hits) == 0 || hits[0].Session.ID != "finish22" {
		t.Fatalf("done session must remain searchable in index, got %+v", hits)
	}

	// deja last --json exposes status:"done" only on finish22, leaving standby11 unmarked.
	lastJSON, err := captureRun(t, "last", "10", "--json")
	if err != nil {
		t.Fatalf("deja last --json: %v", err)
	}
	var parsed recentJSON
	if err := json.Unmarshal([]byte(lastJSON), &parsed); err != nil {
		t.Fatalf("unmarshal last --json: %v\n%s", err, lastJSON)
	}
	statuses := map[string]string{}
	for _, s := range parsed.Sessions {
		statuses[s.ID] = s.Status
	}
	if statuses["finish22"] != "done" {
		t.Fatalf("finish22 status = %q, want \"done\"", statuses["finish22"])
	}
	if statuses["standby11"] != "" {
		t.Fatalf("standby11 status = %q, want empty (standby)", statuses["standby11"])
	}

	// deja last text and deja show text carry [done].
	lastText, err := captureRun(t, "last", "10")
	if err != nil {
		t.Fatalf("deja last: %v", err)
	}
	if !strings.Contains(lastText, "[done]") {
		t.Fatalf("expected [done] in deja last output:\n%s", lastText)
	}
	showText, err := captureRun(t, "show", "finish22")
	if err != nil {
		t.Fatalf("deja show finish22: %v", err)
	}
	if !strings.Contains(showText, "[done]") {
		t.Fatalf("expected [done] in deja show header:\n%s", showText)
	}

	// deja wip now skips finish22 and hands over standby11.
	wipAfter, err := captureRun(t, "wip", "--json")
	if err != nil {
		t.Fatalf("wip after done: %v", err)
	}
	if !strings.Contains(wipAfter, `"session": "standby11"`) {
		t.Fatalf("expected wip after done to skip finish22 and pick standby11, got:\n%s", wipAfter)
	}

	// deja done --list reports claude:finish22.
	listOut, err := captureRun(t, "done", "--list")
	if err != nil {
		t.Fatalf("deja done --list: %v", err)
	}
	if !strings.Contains(listOut, "claude:finish22") {
		t.Fatalf("expected claude:finish22 in --list, got:\n%s", listOut)
	}

	// deja done --undo clears the mark.
	if _, err := captureRun(t, "done", "--undo", "finish22"); err != nil {
		t.Fatalf("deja done --undo: %v", err)
	}
	wipReopened, err := captureRun(t, "wip", "--json")
	if err != nil {
		t.Fatalf("wip after undo: %v", err)
	}
	if !strings.Contains(wipReopened, `"session": "finish22"`) {
		t.Fatalf("expected wip after undo to pick finish22 again, got:\n%s", wipReopened)
	}
}

func TestDoneAcceptsLivePreIndexSessionWithKnownHarness(t *testing.T) {
	hermeticEnv(t)
	out, err := captureRun(t, "done", "claude:live99887766", "--json")
	if err != nil {
		t.Fatalf("deja done pre-index session: %v", err)
	}
	if !strings.Contains(out, `"session":"claude:live99887766"`) || !strings.Contains(out, `"status":"done"`) {
		t.Fatalf("unexpected pre-index JSON output: %s", out)
	}
}
