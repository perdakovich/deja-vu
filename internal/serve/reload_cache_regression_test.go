package serve

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/usage"
)

func TestReloadIfStalePreservesTopicFacetsOnIncrementalUpdate(t *testing.T) {
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	topicsDir := filepath.Join(tmp, "topics")
	if err := os.MkdirAll(topicsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	card := "# TOPIC: apinet\nTopic: apinet\nDomain: infra\nUpdated: 2026-11-20T00:00:00Z\n## 1. Context (C1)\nAPI gateway.\n## 4. Connections & Canonical Pointers (C4)\n- work/apinet\n"
	if err := os.WriteFile(filepath.Join(topicsDir, "apinet.md"), []byte(card), 0o644); err != nil {
		t.Fatal(err)
	}

	writeSess := func(id, msg string, ts time.Time) {
		writeJSONLLines(t, filepath.Join(claudeRoot, "-work-apinet", id+".jsonl"), []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": id, "cwd": "/work/apinet",
				"timestamp": ts.Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": msg},
			}),
			mustJSON(t, map[string]any{
				"type": "assistant", "sessionId": id, "cwd": "/work/apinet",
				"timestamp": ts.Add(time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "assistant", "content": "Fixed " + msg},
			}),
		})
	}

	writeSess("s1", "apinet retry loop", now.Add(-2*time.Hour))
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{
		IndexDir:  indexDir,
		TopicsDir: topicsDir,
		ReadOnly:  true,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	before := eng.Search(SearchRequest{Query: "+topic:apinet"})
	if before.Total != 1 || !slices.Contains(before.Episodes[0].Facets, "topic:apinet") {
		t.Fatalf("before reload: +topic:apinet Total=%d facets=%v, want 1 with topic:apinet", before.Total, before.Episodes)
	}

	writeSess("s2", "apinet circuit breaker", now.Add(-1*time.Hour))
	if err := index.Ensure(indexDir, "", false, nil); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatal(err)
	}

	after := eng.Search(SearchRequest{Query: "+topic:apinet"})
	if after.Total != 2 {
		t.Fatalf("after ReloadIfStale: Search(+topic:apinet) Total=%d (Episodes=%d), want 2", after.Total, len(after.Episodes))
	}
}

func TestNotesCacheWithholdsNewlyImportedRestrictedProjectAfterReload(t *testing.T) {
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	polPath := os.Getenv("DEJA_POLICY_FILE")
	if err := os.WriteFile(polPath, []byte(`{"activations":{"search":{"local":true,"imported":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	writeJSONLLines(t, filepath.Join(claudeRoot, "-work-public", "pub1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "pub1", "cwd": "/work/public",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "public session"},
		}),
	})
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	usage.RecordDigestFrom(indexDir, "prompt", "from imported:secretclient/api: ledger key rotation", "", 1, 120, []string{"ledger"}, nil, []string{"sec1"})

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	_ = eng.NotesAndRecalls()

	batchDir := filepath.Join(tmp, "batch")
	if err := os.MkdirAll(batchDir, 0o755); err != nil {
		t.Fatal(err)
	}
	syncRec := `{"harness":"claude","session_id":"sec1","project":"secretclient/api","role":"user","text":"secret ledger","time":"2026-11-28T10:00:00+00:00"}` + "\n"
	if err := os.WriteFile(filepath.Join(batchDir, "deja-sync-aaaa-1.jsonl"), []byte(syncRec), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Import(indexDir, batchDir); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatal(err)
	}

	freshEng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = freshEng.Close() }()
	want := freshEng.NotesAndRecalls()
	got := eng.NotesAndRecalls()
	if got.TotalRecalls != want.TotalRecalls || got.RecallsWithheld != want.RecallsWithheld {
		t.Fatalf("reloaded engine leaked hidden-project recall: got (TotalRecalls=%d, Withheld=%d), fresh engine wants (TotalRecalls=%d, Withheld=%d)",
			got.TotalRecalls, got.RecallsWithheld, want.TotalRecalls, want.RecallsWithheld)
	}
}

func TestBatchHydratePreservesToolMatchCountOnMarathonSession(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	var lines []string
	lines = append(lines, mustJSON(t, map[string]any{
		"type": "user", "sessionId": "m1", "cwd": "/work/app",
		"timestamp": now.Add(-3 * time.Hour).Format(time.RFC3339),
		"message":   map[string]any{"role": "user", "content": "debug sigsegv crash"},
	}))
	for i := range 3 {
		lines = append(lines, mustJSON(t, map[string]any{
			"type": "user", "sessionId": "m1", "cwd": "/work/app",
			"timestamp": now.Add(-3*time.Hour + time.Duration(i+1)*time.Second).Format(time.RFC3339),
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": fmt.Sprintf("tu-%d", i), "content": fmt.Sprintf("stack trace #%d: fatal sigsegv at 0xdeadbeef", i)},
				},
			},
		}))
	}
	for i := range 180 {
		lines = append(lines, mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "m1", "cwd": "/work/app",
			"timestamp": now.Add(-2*time.Hour + time.Duration(i)*time.Second).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": fmt.Sprintf("ordinary step %d", i)},
		}))
	}
	writeJSONLLines(t, filepath.Join(claudeRoot, "-work-app", "m1.jsonl"), lines)
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	resp := eng.Search(SearchRequest{Query: "sigsegv"})
	if len(resp.Episodes) != 1 {
		t.Fatalf("got %d episodes, want 1", len(resp.Episodes))
	}
	if resp.Episodes[0].ToolMatchCount != 3 {
		t.Fatalf("EpisodeSummary.ToolMatchCount = %d, want 3", resp.Episodes[0].ToolMatchCount)
	}
}

func TestSnippetCacheInvalidatesOnIndexReload(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	writeJSONLLines(t, filepath.Join(claudeRoot, "-work-app", "s1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "s1", "cwd": "/work/app",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "help"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "s1", "cwd": "/work/app",
			"timestamp": now.Add(-119 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Initial tentative answer."},
		}),
	})
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	first := eng.Search(SearchRequest{Query: ""})
	if len(first.Episodes) != 1 {
		t.Fatalf("first episodes = %d, want 1", len(first.Episodes))
	}

	writeJSONLLines(t, filepath.Join(claudeRoot, "-work-app", "s1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "s1", "cwd": "/work/app",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "help"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "s1", "cwd": "/work/app",
			"timestamp": now.Add(-119 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Final verified fix."},
		}),
	})
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatal(err)
	}

	freshEng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = freshEng.Close() }()
	wantConc := freshEng.Search(SearchRequest{Query: ""}).Episodes[0].Conclusion
	gotConc := eng.Search(SearchRequest{Query: ""}).Episodes[0].Conclusion
	if gotConc != wantConc {
		t.Fatalf("after ReloadIfStale: Conclusion = %q, want %q", gotConc, wantConc)
	}
}

func TestAcceptsGzipHonorsQZeroAndVaryHeader(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	for i := range 12 {
		writeJSONLLines(t, filepath.Join(claudeRoot, "-work-app", fmt.Sprintf("s%02d.jsonl", i)), []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": fmt.Sprintf("s%02d", i), "cwd": "/work/app",
				"timestamp": now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": strings.Repeat("compressible json payload ", 12)},
			}),
		})
	}
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	ts := httptest.NewServer(NewHandler(eng, ""))
	defer ts.Close()

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/search", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip;q=0, identity;q=1.0")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.ReadAll(resp.Body)

	if ce := resp.Header.Get("Content-Encoding"); ce != "" {
		t.Fatalf("GET /api/search with Accept-Encoding gzip;q=0 returned Content-Encoding %q, want empty", ce)
	}
	if vary := resp.Header.Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("GET /api/search uncompressed >=2KiB response missing Vary: Accept-Encoding, got %q", vary)
	}
}
