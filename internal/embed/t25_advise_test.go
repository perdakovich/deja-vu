package embed

import (
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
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
