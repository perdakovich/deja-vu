package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/embed"
	"github.com/vshulcz/deja-vu/internal/index"
)

func TestEngineAndMCPShareRefCountedMmapAcrossConcurrentRotation(t *testing.T) {
	_, indexDir, claudeRoot, _, _, _ := hermeticCarveDJV2Env(t)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	projSlug := "projects-deja"
	writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, "s1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type":      "user",
			"sessionId": "s1",
			"cwd":       "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "unify serve and mcp into single RCU daemon"},
		}),
		mustJSON(t, map[string]any{
			"type":      "assistant",
			"sessionId": "s1",
			"cwd":       "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-90 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "shared OpenMmapCached sidecar and atomic snapshot pointer"},
		}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, "s2.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type":      "user",
			"sessionId": "s2",
			"cwd":       "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-45 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "RCU vector sidecar rotation"},
		}),
		mustJSON(t, map[string]any{
			"type":      "assistant",
			"sessionId": "s2",
			"cwd":       "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-40 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Refcounted sidecarHandle waits for all readers before Munmap."},
		}),
	})

	if err := index.Ensure(indexDir, "", false, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	const dim = 16
	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, len(req.Input))
		for i, s := range req.Input {
			vec := make([]float32, dim)
			for d := range dim {
				vec[d] = float32((len(s)+d+1)%9+1) * 0.1
			}
			data[i] = map[string]any{"index": i, "embedding": vec}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embedSrv.Close()

	client := &embed.Client{
		URL:           embedSrv.URL,
		Model:         "omni-small-retrieval",
		QueryPrefix:   "Query: ",
		PassagePrefix: "Document: ",
		HTTP:          embedSrv.Client(),
	}
	if _, err := embed.EmbedIndex(indexDir, client, nil); err != nil {
		t.Fatalf("embed.EmbedIndex initial: %v", err)
	}

	eng, err := NewEngine(Config{
		IndexDir: indexDir,
		ReadOnly: true,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Open a concurrent MCP-style OpenMmapCached reader and verify zero SIGBUS during live rotation.
	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q := make([]float32, dim)
			for d := range dim {
				q[d] = 0.25
			}
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				_ = eng.Search(SearchRequest{Query: "RCU", Limit: 5})
				_ = eng.Graph(GraphRequest{Zoom: "l0"})
				if mm, merr := embed.OpenMmapCached(indexDir); merr == nil {
					_ = mm.MaxSessionCosines(q, nil)
					_ = mm.Close()
				}
			}
		}()
	}

	// Append a new session, re-index + re-embed, and trigger RCU ReloadIfStale while readers hammer both surfaces.
	for i := range 3 {
		id := "rot-" + string(rune('a'+i))
		writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, id+".jsonl"), []string{
			mustJSON(t, map[string]any{
				"type":      "user",
				"sessionId": id,
				"cwd":       "/home/dev/Projects/deja-vu",
				"timestamp": now.Add(-time.Duration(10-i) * time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": "Live RCU update " + id},
			}),
			mustJSON(t, map[string]any{
				"type":      "assistant",
				"sessionId": id,
				"cwd":       "/home/dev/Projects/deja-vu",
				"timestamp": now.Add(-time.Duration(9-i) * time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "assistant", "content": "Concurrent readers stay safe across sidecar updates."},
			}),
		})
		if err := index.Ensure(indexDir, "", false, nil); err != nil {
			t.Fatalf("index.Ensure wave %d: %v", i, err)
		}
		if _, err := embed.EmbedIndex(indexDir, client, nil); err != nil {
			t.Fatalf("embed.EmbedIndex wave %d: %v", i, err)
		}
		if err := eng.ReloadIfStale(); err != nil {
			t.Fatalf("eng.ReloadIfStale wave %d: %v", i, err)
		}
	}

	close(stopCh)
	wg.Wait()

	// Hold an external MCP handle across Engine.Close() to prove Engine.Close() does NOT
	// unmap out from under an active MCP reader, and unmaps cleanly once MCP releases!
	mcpHandle, err := embed.OpenMmapCached(indexDir)
	if err != nil {
		t.Fatalf("OpenMmapCached before Close: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}
	q := make([]float32, dim)
	q[0] = 1.0
	if scores := mcpHandle.MaxSessionCosines(q, nil); len(scores) == 0 {
		t.Fatal("active MCP handle lost sidecar scores while held across Engine.Close()")
	}
	if err := mcpHandle.Close(); err != nil {
		t.Fatalf("mcpHandle.Close: %v", err)
	}
	if runtime.GOOS == "linux" && procMapsContains(embed.Path(indexDir)) {
		t.Fatalf("leaked mmap mapping to %s in /proc/self/maps after both Engine and MCP handles closed", embed.Path(indexDir))
	}
}
