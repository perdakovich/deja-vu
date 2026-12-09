package embed

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestMmapSidecarAdviseColdPreservesScoresUnderConcurrency(t *testing.T) {
	const dim = 64
	mk := func(seed int) []float32 {
		v := make([]float32, dim)
		var norm float64
		for i := range dim {
			x := float64((seed+i*3)%11 - 5)
			if x == 0 {
				x = 1
			}
			v[i] = float32(x)
			norm += x * x
		}
		inv := float32(1.0 / math.Sqrt(norm))
		for i := range v {
			v[i] *= inv
		}
		return v
	}

	base := Sidecar{
		Model: "advise-cold-m", Generation: "g1", Dim: dim, Covered: 3,
		Vectors: []Vector{
			{Offset: 10, Ident: 1, Key: "claude:s1", Values: mk(1), textHash: textHash128("one")},
			{Offset: 20, Ident: 2, Key: "claude:s1", Values: mk(2), textHash: textHash128("two")},
			{Offset: 30, Ident: 3, Key: "antigravity:s2", Values: mk(3), textHash: textHash128("three")},
		},
	}
	dir := filepath.Join(t.TempDir(), "advise.db")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := write(dir, base); err != nil {
		t.Fatalf("write DJV3: %v", err)
	}

	m1, err := OpenMmapCached(dir)
	if err != nil {
		t.Fatalf("OpenMmapCached m1: %v", err)
	}
	defer func() { _ = m1.Close() }()
	m2, err := OpenMmapCached(dir)
	if err != nil {
		t.Fatalf("OpenMmapCached m2: %v", err)
	}
	defer func() { _ = m2.Close() }()
	if m1.region != m2.region {
		t.Fatal("OpenMmapCached should share one ref-counted mmapRegion across handles")
	}

	q := mk(4)
	wantScores := m1.MaxSessionCosines(q, nil)
	if len(wantScores) == 0 {
		t.Fatal("expected non-empty MaxSessionCosines before AdviseCold")
	}

	// Hammer AdviseCold + MaxSessionCosines + SessionMeanVectors concurrently to prove
	// zero SIGBUS, zero data race, and bit-identical cosine scores after page reclaim.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				m1.AdviseCold()
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				got := m2.MaxSessionCosines(q, nil)
				for k, v := range wantScores {
					if got[k] != v {
						t.Errorf("score drift for %s after AdviseCold: got %v want %v", k, got[k], v)
					}
				}
				_ = m2.SessionMeanVectors(map[string]bool{"claude:s1": true})
			}
		}()
	}
	wg.Wait()

	var nilSidecar *MmapSidecar
	nilSidecar.AdviseCold()
	_ = m2.Close()
	m2.AdviseCold()
	_ = m1.Close()
	EvictMmapCache(dir)
	if got := m1.region.refs.Load(); got != 0 {
		t.Fatalf("expected mmapRegion refs == 0 after Close + EvictMmapCache, got %d", got)
	}
}

func TestSemanticSearchMmapPostRewriteSkipsIdentCatalogAndTrimIdleCaches(t *testing.T) {
	dir, _ := threeSessionStore(t)
	vec := func(text string) []float32 {
		switch {
		case strings.Contains(text, "vault"):
			return []float32{1, 0, 0}
		case strings.Contains(text, "kafka"):
			return []float32{0, 1, 0}
		}
		return []float32{0, 0, 1}
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		out := make([][]float32, len(body.Input))
		for i, text := range body.Input {
			out[i] = vec(text)
		}
		payload, _ := json.Marshal(map[string]any{"embeddings": out})
		_, _ = w.Write(payload)
	}))
	defer ts.Close()
	client := &Client{URL: ts.URL, Model: "test"}
	if _, err := EmbedIndex(dir, client, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "project", "a.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	TrimIdleCaches()
	mm, err := OpenMmapCached(dir)
	if err != nil {
		t.Fatalf("OpenMmapCached: %v", err)
	}
	defer func() {
		_ = mm.Close()
		EvictMmapCache(dir)
	}()
	gen, err := index.Generation(dir)
	if err != nil {
		t.Fatal(err)
	}
	if sameLayout(mm.Generation(), gen) {
		t.Fatalf("expected index generation %q to differ from sidecar generation %q after force rebuild", gen, mm.Generation())
	}

	hits, err := SemanticSearchMmap(context.Background(), dir, search.Options{Query: "the scheduler", All: true}, mm, client)
	if err != nil {
		t.Fatalf("SemanticSearchMmap: %v", err)
	}
	if len(hits) == 0 || hits[0].Session.ID != "ccc" || !strings.Contains(hits[0].Snippets[0], "scheduler") {
		t.Fatalf("post-rewrite SemanticSearchMmap got %+v", hits)
	}
	for _, h := range hits {
		if h.Session.ID == "aaa" {
			t.Fatalf("dropped session aaa returned: %+v", h)
		}
	}

	identCatalogMemo.Lock()
	gotCat := identCatalogMemo.cat
	identCatalogMemo.Unlock()
	if gotCat != nil {
		t.Fatal("Role==\"\" post-rewrite SemanticSearchMmap must not materialize process-wide identCatalogMemo")
	}

	roleHits, err := SemanticSearchMmap(context.Background(), dir, search.Options{Query: "the scheduler", Role: "user", All: true}, mm, client)
	if err != nil {
		t.Fatalf("SemanticSearchMmap with Role: %v", err)
	}
	if len(roleHits) == 0 || roleHits[0].Session.ID != "ccc" {
		t.Fatalf("post-rewrite Role=user SemanticSearchMmap got %+v", roleHits)
	}
	if _, err := Read(dir); err != nil {
		t.Fatalf("Read: %v", err)
	}
	identCatalogMemo.Lock()
	hasCat := identCatalogMemo.cat != nil
	identCatalogMemo.Unlock()
	if !hasCat {
		t.Fatal("expected Role=user SemanticSearchMmap to populate identCatalogMemo")
	}

	TrimIdleCaches()
	identCatalogMemo.Lock()
	clearedCat := identCatalogMemo.cat == nil
	identCatalogMemo.Unlock()
	readMemo.Lock()
	clearedRead := readMemo.path == "" && len(readMemo.car.Vectors) == 0
	readMemo.Unlock()
	if !clearedCat || !clearedRead {
		t.Fatalf("TrimIdleCaches left caches populated (clearedCat=%v clearedRead=%v)", clearedCat, clearedRead)
	}
}
