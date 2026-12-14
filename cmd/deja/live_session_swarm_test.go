package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
)

func TestLiveSessionSwarmCapPreservesConcurrentAgents(t *testing.T) {
	if liveSessionsMax < 256 {
		t.Fatalf("liveSessionsMax = %d, want >= 256 for large concurrent swarms", liveSessionsMax)
	}
	dir := t.TempDir()
	const swarmSize = 80
	for i := range swarmSize {
		markSessionLive(dir, fmt.Sprintf("swarm-worker-%03d", i))
	}
	live := readLiveSessions(dir)
	if len(live) != swarmSize {
		t.Fatalf("len(readLiveSessions) = %d, want %d (all concurrent swarm stamps preserved)", len(live), swarmSize)
	}
	for i := range swarmSize {
		id := fmt.Sprintf("swarm-worker-%03d", i)
		if _, ok := live[id]; !ok {
			t.Errorf("swarm session %q was evicted before cap", id)
		}
	}
}

func TestLiveSessionExclusionInCLISearch(t *testing.T) {
	cwd := fixtureEnv(t)
	now := time.Now().UTC().Format(time.RFC3339)
	past := "2026-08-15T10:00:00Z"

	fixtureStore(t, map[string][]string{
		"settled01": {
			fixtureRow("settled01", "user", past, cwd, "investigate zymurgy latch contention in worker pool"),
			fixtureRow("settled01", "assistant", past, cwd, "fixed zymurgy latch contention by sharding the ring"),
		},
		"liveparent": {
			fixtureRow("liveparent", "user", now, cwd, "investigate zymurgy latch contention in worker pool"),
		},
		"unstampedcaller": {
			fixtureRow("unstampedcaller", "user", now, cwd, "zymurgy latch contention caller prompt"),
		},
	})
	dir := index.DefaultDir()
	markSessionLive(dir, "liveparent")

	searchIDs := func(args ...string) []string {
		t.Helper()
		full := append([]string{"search", "--json"}, args...)
		m := runJSONObject(t, full...)
		rawHits, _ := m["hits"].([]any)
		ids := make([]string, 0, len(rawHits))
		for _, rh := range rawHits {
			hm, _ := rh.(map[string]any)
			sm, _ := hm["session"].(map[string]any)
			if id, _ := sm["id"].(string); id != "" {
				ids = append(ids, id)
			}
		}
		return ids
	}
	// 1. Default human CLI search (outside an active agent harness, without --exclude-live)
	// still includes live sessions so a developer searching from their terminal sees everything.
	ids := searchIDs("zymurgy")
	if !slices.Contains(ids, "settled01") || !slices.Contains(ids, "liveparent") {
		t.Fatalf("default human CLI search IDs = %v, want settled01 and liveparent included", ids)
	}

	// 2. Explicit --exclude-live omits .live sessions.
	ids = searchIDs("--exclude-live", "zymurgy")
	if !slices.Contains(ids, "settled01") || slices.Contains(ids, "liveparent") {
		t.Fatalf("--exclude-live IDs = %v, want settled01 without liveparent", ids)
	}

	// 3. DEJA_EXCLUDE_LIVE=1 omits .live sessions without needing the flag.
	t.Run("env DEJA_EXCLUDE_LIVE=1", func(t *testing.T) {
		t.Setenv("DEJA_EXCLUDE_LIVE", "1")
		got := searchIDs("zymurgy")
		if !slices.Contains(got, "settled01") || slices.Contains(got, "liveparent") {
			t.Fatalf("DEJA_EXCLUDE_LIVE=1 IDs = %v, want settled01 without liveparent", got)
		}
	})

	// 4. DEJA_CALLER_SESSION excludes both .live sessions AND an unstamped caller session,
	// unless DEJA_EXCLUDE_LIVE=0 explicitly disables automatic exclusion.
	t.Run("env DEJA_CALLER_SESSION", func(t *testing.T) {
		t.Setenv("DEJA_CALLER_SESSION", "unstampedcaller")
		got := searchIDs("zymurgy")
		if !slices.Contains(got, "settled01") || slices.Contains(got, "liveparent") || slices.Contains(got, "unstampedcaller") {
			t.Fatalf("DEJA_CALLER_SESSION IDs = %v, want only settled01", got)
		}
		t.Setenv("DEJA_EXCLUDE_LIVE", "0")
		optedOut := searchIDs("zymurgy")
		if !slices.Contains(optedOut, "liveparent") || !slices.Contains(optedOut, "unstampedcaller") {
			t.Fatalf("DEJA_EXCLUDE_LIVE=0 with DEJA_CALLER_SESSION returned %v, want liveparent and unstampedcaller restored", optedOut)
		}
	})

	// 5. Active agent harness environment automatically excludes .live sessions in swarm workers,
	// while DEJA_EXCLUDE_LIVE=0 opts back out and --session <id> still inspects a named live session.
	t.Run("active harness auto-excludes live unless opted out or --session named", func(t *testing.T) {
		t.Setenv("CLAUDECODE", "1")
		got := searchIDs("zymurgy")
		if !slices.Contains(got, "settled01") || slices.Contains(got, "liveparent") {
			t.Fatalf("active harness IDs = %v, want settled01 without liveparent", got)
		}

		bySession := searchIDs("--session", "liveparent", "zymurgy")
		if !slices.Contains(bySession, "liveparent") {
			t.Fatalf("explicit --session liveparent inside active harness returned %v, want liveparent", bySession)
		}

		t.Setenv("DEJA_EXCLUDE_LIVE", "0")
		optedOut := searchIDs("zymurgy")
		if !slices.Contains(optedOut, "liveparent") {
			t.Fatalf("DEJA_EXCLUDE_LIVE=0 inside active harness returned %v, want liveparent restored", optedOut)
		}
	})

	// Sanity-check raw JSON stdout stayed clean object output.
	out, err := captureRun(t, "search", "--json", "--exclude-live", "zymurgy")
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]any
	if uErr := json.Unmarshal([]byte(out), &env); uErr != nil {
		t.Fatalf("invalid JSON output: %v\n%s", uErr, out)
	}
}
