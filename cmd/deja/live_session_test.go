package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func TestLiveSessionConcurrent16GoroutineWriteRetention(t *testing.T) {
	hermeticEnv(t)
	dir := filepath.Join(t.TempDir(), "index.db")

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	for g := range workers {
		wg.Go(func() {
			<-start
			sid := fmt.Sprintf("live-worker-%02d", g)
			for range 5 {
				markSessionLive(dir, sid)
			}
		})
	}
	close(start)
	wg.Wait()

	got := liveSessionIDs(dir)
	if len(got) != workers {
		t.Fatalf("retained %d/%d live sessions after 16-goroutine concurrent writes: %v", len(got), workers, got)
	}
	for g := range workers {
		sid := fmt.Sprintf("live-worker-%02d", g)
		if !got[sid] {
			t.Errorf("lost concurrent live session %s", sid)
		}
	}
}

func TestLiveSessionEndPrunesStaleAndSubagentID(t *testing.T) {
	hermeticEnv(t)
	hostsNoWarmup(t)
	dir := filepath.Join(t.TempDir(), "index.db")

	staleStamp := time.Now().UTC().Add(-liveSessionWindow - time.Minute).Format(time.RFC3339)
	freshStamp := time.Now().UTC().Format(time.RFC3339)
	body := strings.Join([]string{
		"stale-gone " + staleStamp,
		"parent-sess " + freshStamp,
		"sub-agent-9 " + freshStamp,
		"other-active " + freshStamp,
	}, "\n") + "\n"
	if err := os.WriteFile(liveSessionsPath(dir), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	payload := `{"session_id":"parent-sess","agent_id":"sub-agent-9","hook_event_name":"SubagentStop"}`
	runHookSessionEnd(dir, strings.NewReader(payload))

	rows := readLiveSessions(dir)
	if _, ok := rows["stale-gone"]; ok {
		t.Errorf("stale entry survived SessionEnd prune: %v", rows)
	}
	if _, ok := rows["parent-sess"]; ok {
		t.Errorf("parent session survived SessionEnd: %v", rows)
	}
	if _, ok := rows["sub-agent-9"]; ok {
		t.Errorf("subagent session survived SessionEnd: %v", rows)
	}
	if _, ok := rows["other-active"]; !ok {
		t.Errorf("unrelated active session was dropped: %v", rows)
	}
}

func TestFreshNotesDecisionSurfacesBeforeReindex(t *testing.T) {
	hermeticEnv(t)
	hostsNoWarmup(t)
	now := withFrozenCoordClock(t, time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC))

	tmp := t.TempDir()
	notesPath := filepath.Join(tmp, "notes.jsonl")
	t.Setenv("DEJA_NOTES_FILE", notesPath)

	repo := filepath.Join(tmp, "fresh-proj")
	makeFakeGitRepo(t, repo)
	workerFile := filepath.Join(repo, "pkg", "worker.go")
	if err := os.MkdirAll(filepath.Dir(workerFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workerFile, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write one fresh (<24h) note and one stale (>48h) note without building the index.
	freshLine := fmt.Sprintf(`{"project":"fresh-proj","ts":%q,"text":"worker.go must flush checkpoint offsets before releasing shard locks"}`, now.Add(-2*time.Hour).Format(time.RFC3339))
	staleLine := fmt.Sprintf(`{"project":"fresh-proj","ts":%q,"text":"stale_only.go uses legacy retry backoff"}`, now.Add(-72*time.Hour).Format(time.RFC3339))
	if err := os.WriteFile(notesPath, []byte(freshLine+"\n"+staleLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Cold store: index does not exist at all.
	coldDir := filepath.Join(tmp, "cold-index.db")
	got := fileHookLineOutsideWithEdit(coldDir, repo, workerFile, "", nil)
	if !strings.Contains(got, "flush checkpoint offsets") {
		t.Fatalf("expected fresh (<24h) notes.jsonl decision on cold store, got %q", got)
	}

	// Stale (>24h) note must not surface via the fresh-note fast path.
	staleFile := filepath.Join(repo, "pkg", "stale_only.go")
	if err := os.WriteFile(staleFile, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotStale := fileHookLineOutsideWithEdit(coldDir, repo, staleFile, "", nil)
	if strings.Contains(gotStale, "legacy retry backoff") {
		t.Fatalf("stale (>24h) note unexpectedly surfaced on cold store: %q", gotStale)
	}

	// Verify freshNotesDecisionForFile respects auto-activation policy deny.
	polFile := filepath.Join(tmp, "deny-policy.json")
	if err := os.WriteFile(polFile, []byte(`{"activations":{"auto":{"local":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polFile)
	denyPol := policy.Load()
	if denied := freshNotesDecisionForFile(repo, workerFile, nil, func() []string { return []string{"fresh-proj"} }, denyPol, *now); denied != "" {
		t.Fatalf("freshNotesDecisionForFile bypassed auto-activation deny policy: %q", denied)
	}
	_ = index.DefaultDir()
	_ = sources.NotesFile()
}
