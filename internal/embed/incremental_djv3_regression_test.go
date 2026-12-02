package embed

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestEmbedIndexIncrementalReturnsPopulatedVectorValues(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	claudeDir := filepath.Join(tmp, "claude")
	t.Setenv("DEJA_CLAUDE_ROOT", claudeDir)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	writeSess := func(id, msg string, idx int) {
		p := filepath.Join(claudeDir, "proj", id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/proj","timestamp":"2026-11-28T10:%02d:00Z","message":{"role":"user","content":%q}}`+"\n", id, idx, msg)
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for i := range 12 {
		txt := fmt.Sprintf("background session number %d", i)
		if i == 0 {
			txt = "exact semantic target needle"
		}
		writeSess(fmt.Sprintf("s%d", i), txt, i)
	}
	if err := index.Ensure(dir, "claude", true, nil); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([][]float32, len(body.Input))
		for i, s := range body.Input {
			if strings.Contains(s, "needle") {
				out[i] = []float32{1, 0, 0, 0}
			} else {
				out[i] = []float32{0, 1, 0, 0}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer srv.Close()
	client := &Client{URL: srv.URL, Model: "test-m", HTTP: srv.Client()}

	coldCar, err := EmbedIndex(dir, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	coldHits, err := SemanticSearch(context.Background(), dir, search.Options{Query: "needle", Limit: 5}, coldCar, client)
	if err != nil || len(coldHits) == 0 || coldHits[0].Session.ID != "s0" {
		t.Fatalf("cold SemanticSearch = (%v, %v), want top hit s0", coldHits, err)
	}

	writeSess("s12", "incremental delta session", 12)
	if err := index.Ensure(dir, "claude", false, nil); err != nil {
		t.Fatal(err)
	}
	warmCar, err := EmbedIndex(dir, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(warmCar.Vectors) == 0 || len(warmCar.Vectors[0].Values) != warmCar.Dim {
		t.Fatalf("warm EmbedIndex returned Vector with len(Values)=%d, want Dim=%d", len(warmCar.Vectors[0].Values), warmCar.Dim)
	}
	warmHits, err := SemanticSearch(context.Background(), dir, search.Options{Query: "needle", Limit: 5}, warmCar, client)
	if err != nil || len(warmHits) == 0 || warmHits[0].Session.ID != "s0" {
		t.Fatalf("warm SemanticSearch with returned Sidecar = (%v, %v), want top hit s0", warmHits, err)
	}
}

func TestMmapWalCoveredShrinkStaysConsistentOnNoOpEmbed(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	claudeDir := filepath.Join(tmp, "claude")
	t.Setenv("DEJA_CLAUDE_ROOT", claudeDir)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	writeSess := func(sub, id, cwd, msg string, idx int) {
		p := filepath.Join(claudeDir, sub, id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"timestamp":"2026-11-28T10:%02d:00Z","message":{"role":"user","content":%q}}`+"\n", id, cwd, idx, msg)
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for i := range 8 {
		writeSess("keep", fmt.Sprintf("k%d", i), "/work/keep", fmt.Sprintf("valid embeddable text %d", i), i)
	}
	writeSess("drop", "d0", "/work/drop", "[Thinking]", 10)
	writeSess("drop", "d1", "/work/drop", "[Thinking]", 11)
	if err := index.Ensure(dir, "claude", true, nil); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([][]float32, len(body.Input))
		for i := range body.Input {
			out[i] = []float32{1, 0, 0, 0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer srv.Close()
	client := &Client{URL: srv.URL, Model: "test-m", HTTP: srv.Client()}

	if err := EmbedIndexOnly(dir, client, nil); err != nil {
		t.Fatal(err)
	}

	keepFn := func(r index.Record) bool {
		return !strings.HasPrefix(r.Key, "claude:d")
	}
	if err := EmbedIndexOnly(dir, client, keepFn); err != nil {
		t.Fatal(err)
	}
	st1, err := os.Stat(WALPath(dir))
	if err != nil {
		t.Fatalf("expected WAL after covered change: %v", err)
	}

	if err := EmbedIndexOnly(dir, client, keepFn); err != nil {
		t.Fatal(err)
	}
	st2, err := os.Stat(WALPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	mm, err := OpenMmap(dir)
	if err != nil {
		t.Fatal(err)
	}
	mmCov := mm.Covered()
	_ = mm.Close()
	rdCar, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}

	if st2.Size() != st1.Size() || mmCov != rdCar.Covered {
		t.Fatalf("WAL grew on no-op call (%d -> %d bytes) or OpenMmap.Covered()=%d != Read().Covered=%d",
			st1.Size(), st2.Size(), mmCov, rdCar.Covered)
	}
}
