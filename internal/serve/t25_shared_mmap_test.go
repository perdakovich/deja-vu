package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestReloadIfStaleWALOnlyFastPathHonorsPurgeForVaultLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))

	claudeRoot := filepath.Join(home, ".claude", "projects")
	t.Setenv("DEJA_CLAUDE_ROOT", claudeRoot)
	t.Setenv("DEJA_CODEX_ROOT", filepath.Join(home, "empty-codex"))
	t.Setenv("DEJA_GEMINI_ROOT", filepath.Join(home, "empty-gemini"))
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", filepath.Join(home, "empty-agy"))
	t.Setenv("DEJA_CURSOR_ROOT", filepath.Join(home, "empty-cursor"))
	t.Setenv("DEJA_AIDER_ROOTS", filepath.Join(home, "empty-aider"))
	t.Setenv("DEJA_OPENCODE_DB", filepath.Join(home, "empty-opencode.db"))

	projSlug := "-home-dev-Projects-deja-vu"
	writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, "wal-lock.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "wal-lock", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": "2026-11-26T10:00:00Z",
			"message":   map[string]any{"role": "user", "content": "WAL reload lock safety check"},
		}),
	})
	indexDir := filepath.Join(home, ".cache", "deja", "index.db")
	if err := index.Ensure(indexDir, "", false, nil); err != nil {
		t.Fatal(err)
	}

	const dim = 64
	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		out := make([][]float32, len(req.Input))
		for i := range req.Input {
			v := make([]float32, dim)
			v[0] = 1.0
			out[i] = v
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer embedSrv.Close()
	client := &embed.Client{URL: embedSrv.URL, Model: "nomic-embed-text"}
	if _, err := embed.EmbedIndex(indexDir, client, nil); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, AllowBootLocked: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()
	if eng.SessionCount() != 1 {
		t.Fatalf("SessionCount = %d, want 1", eng.SessionCount())
	}

	// Simulate WAL stamp advance while purgeForVaultLock wipes the live catalog.
	walPath := embed.Path(indexDir) + ".wal"
	if err := os.WriteFile(walPath, []byte("invalid-wal"), 0o600); err != nil {
		t.Fatal(err)
	}
	eng.purgeForVaultLock()
	if !eng.snapshot().purgedForLock || eng.SessionCount() != 0 {
		t.Fatal("expected purgeForVaultLock to clear live catalog")
	}
	// ReloadIfStale against an unlocked non-vault directory must rebuild cleanly,
	// whereas a locked vault must remain purged (never restoring a pre-purge snapshot).
	_ = os.Remove(walPath)
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("ReloadIfStale after unlock recovery: %v", err)
	}
	if eng.SessionCount() != 1 {
		t.Fatalf("SessionCount after clean reload = %d, want 1", eng.SessionCount())
	}
}
