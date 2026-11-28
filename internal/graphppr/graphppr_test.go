package graphppr

import (
	"math"
	"reflect"
	"sync"
	"testing"
)

func TestCSRGraphIsPointerFree(t *testing.T) {
	b := NewBuilder(4)
	b.AddDirected(0, 1, 1.0, EdgeLineage)
	b.AddUndirected(1, 2, 0.8, EdgeCoOpen)
	b.AddFeatureGroup([]uint32{0, 2, 3}, nil, 100, 10, EdgeSameFile)
	g := b.Build()

	for _, slice := range []any{g.RowPtr, g.ColIdx, g.Weights, g.EdgeKinds} {
		elem := reflect.TypeOf(slice).Elem()
		if hasPointers(elem) {
			t.Fatalf("slice element type %v contains pointers", elem)
		}
	}
	if g.ByteSize() <= 0 {
		t.Fatalf("ByteSize() = %d, want > 0", g.ByteSize())
	}
}

func hasPointers(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Ptr, reflect.UnsafePointer, reflect.Slice, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface, reflect.String:
		return true
	case reflect.Array:
		return hasPointers(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			if hasPointers(t.Field(i).Type) {
				return true
			}
		}
	}
	return false
}

func TestBuilderRowNormalizedAndHubDampened(t *testing.T) {
	b := NewBuilder(5)
	// Node 0 connects to node 1 (deg=1) and node 2 (hub deg=3).
	b.AddDirected(0, 1, 1.0, EdgeCoOpen)
	b.AddDirected(0, 2, 1.0, EdgeCoOpen)
	b.AddDirected(2, 3, 1.0, EdgeCoOpen)
	b.AddDirected(2, 4, 1.0, EdgeCoOpen)
	b.AddDirected(2, 0, 1.0, EdgeCoOpen)
	// Duplicate edge to test merging.
	b.AddDirected(0, 1, 1.0, EdgeLineage)

	g := b.Build()
	for u := uint32(0); u < g.NumNodes; u++ {
		start, end := g.RowPtr[u], g.RowPtr[u+1]
		if start == end {
			continue
		}
		var sum float64
		for i := start; i < end; i++ {
			sum += float64(g.Weights[i])
		}
		if math.Abs(sum-1.0) > 1e-5 {
			t.Fatalf("row %d sum = %v, want 1.0", u, sum)
		}
	}

	// Edge 0->1 (merged weight 2, dest deg 0->Wait: node 1 has out-deg 0, check hub vs non-hub with out-deg > 0).
	b2 := NewBuilder(6)
	b2.AddDirected(0, 1, 1.0, EdgeCoOpen)
	b2.AddDirected(1, 5, 1.0, EdgeCoOpen) // deg(1) = 1
	b2.AddDirected(0, 2, 1.0, EdgeCoOpen)
	b2.AddDirected(2, 3, 1.0, EdgeCoOpen)
	b2.AddDirected(2, 4, 1.0, EdgeCoOpen)
	b2.AddDirected(2, 5, 1.0, EdgeCoOpen)
	b2.AddDirected(2, 1, 1.0, EdgeCoOpen) // deg(2) = 4
	g2 := b2.Build()

	var w1, w2 float32
	for i := g2.RowPtr[0]; i < g2.RowPtr[1]; i++ {
		if g2.ColIdx[i] == 1 {
			w1 = g2.Weights[i]
		}
		if g2.ColIdx[i] == 2 {
			w2 = g2.Weights[i]
		}
	}
	if w1 <= w2*1.9 || w1 >= w2*2.1 {
		t.Fatalf("expected hub dampening 2:1 ratio (sqrt(4)/sqrt(1)), got w1=%v w2=%v", w1, w2)
	}
}

func TestAddFeatureGroupVirtualNodesAndDFCap(t *testing.T) {
	b := NewBuilder(6)
	// Feature A shared by 0 and 4 (df=2 <= 3) -> bridges 0 <-> 4.
	b.AddFeatureGroup([]uint32{0, 4}, nil, 50, 3, EdgeRareEntity)
	// Feature B shared by 0, 1, 2, 3, 5 (df=5 > maxDF=3) -> must be ignored!
	b.AddFeatureGroup([]uint32{0, 1, 2, 3, 5}, nil, 50, 3, EdgeRareEntity)
	// Two-hop feature chain: 4 <-> 5 via Feature C (df=2).
	b.AddFeatureGroup([]uint32{4, 5}, nil, 50, 3, EdgeSameFile)

	g := b.Build()
	// Base 6 nodes + 2 virtual feature nodes = 8.
	if g.NumNodes != 8 {
		t.Fatalf("NumNodes = %d, want 8 (6 real + 2 virtual)", g.NumNodes)
	}
	// Edge count should be O(df): 2*2 + 2*2 = 8 edges.
	if len(g.ColIdx) != 8 {
		t.Fatalf("numEdges = %d, want 8", len(g.ColIdx))
	}

	scores := g.ForwardPushPPR([]uint32{0}, nil, PushOptions{Alpha: 0.15, Epsilon: 1e-4})
	scoreOf := map[uint32]float32{}
	for _, ns := range scores {
		if ns.Node >= 6 {
			t.Fatalf("virtual node %d leaked into ForwardPushPPR output", ns.Node)
		}
		scoreOf[ns.Node] = ns.Score
	}
	if scoreOf[4] <= 0 {
		t.Fatalf("1-hop bridged node 4 score = %v, want > 0", scoreOf[4])
	}
	if scoreOf[5] <= 0 {
		t.Fatalf("2-hop bridged node 5 score = %v, want > 0", scoreOf[5])
	}
	if scoreOf[4] <= scoreOf[5] {
		t.Fatalf("expected 1-hop node 4 (%v) > 2-hop node 5 (%v)", scoreOf[4], scoreOf[5])
	}
	for _, isolated := range []uint32{1, 2, 3} {
		if scoreOf[isolated] != 0 {
			t.Fatalf("over-df node %d leaked activation %v", isolated, scoreOf[isolated])
		}
	}
}

func TestForwardPushPPRConcurrentAndPoolClean(t *testing.T) {
	b := NewBuilder(200)
	for i := uint32(0); i < 199; i++ {
		b.AddUndirected(i, i+1, 1.0, EdgeCoOpen)
	}
	g := b.Build()

	want := g.ForwardPushPPR([]uint32{0}, nil, PushOptions{Alpha: 0.15, Epsilon: 1e-4})
	if len(want) == 0 {
		t.Fatal("empty PPR output")
	}

	// Sequential call from a disjoint component (wait: make a disconnected tail test for zero contamination).
	b2 := NewBuilder(10)
	b2.AddUndirected(0, 1, 1.0, EdgeLineage)
	b2.AddUndirected(8, 9, 1.0, EdgeLineage)
	g2 := b2.Build()
	_ = g2.ForwardPushPPR([]uint32{0}, nil, PushOptions{Alpha: 0.15, Epsilon: 1e-4})
	s2 := g2.ForwardPushPPR([]uint32{8}, nil, PushOptions{Alpha: 0.15, Epsilon: 1e-4})
	for _, ns := range s2 {
		if ns.Node == 0 || ns.Node == 1 {
			t.Fatalf("pool contamination from prior run: node %d got score %v", ns.Node, ns.Score)
		}
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				got := g.ForwardPushPPR([]uint32{0}, nil, PushOptions{Alpha: 0.15, Epsilon: 1e-4})
				if len(got) != len(want) {
					t.Errorf("concurrent length mismatch: %d vs %d", len(got), len(want))
					return
				}
				for i := range want {
					if got[i].Node != want[i].Node || math.Abs(float64(got[i].Score-want[i].Score)) > 1e-6 {
						t.Errorf("concurrent mismatch at %d: got %+v want %+v", i, got[i], want[i])
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

func buildSyntheticDejaGraph(numNodes int) *CSRGraph {
	b := NewBuilder(uint32(numNodes))
	// Realistic sparse session graph: lineage chain + co-open edges + shared files/errors.
	for i := 0; i < numNodes; i++ {
		if i > 0 && i%7 != 0 {
			b.AddUndirected(uint32(i-1), uint32(i), 1.0, EdgeLineage)
		}
		if i+11 < numNodes {
			b.AddUndirected(uint32(i), uint32(i+11), 0.7, EdgeCoOpen)
		}
		if i+97 < numNodes && i%3 == 0 {
			b.AddUndirected(uint32(i), uint32(i+97), 0.5, EdgeTwin)
		}
	}
	// Virtual feature groups of size 3..6 with stride across the graph.
	for f := 0; f < numNodes/4; f++ {
		u := uint32((f * 13) % numNodes)
		v := uint32((f*13 + 37) % numNodes)
		w := uint32((f*13 + 101) % numNodes)
		b.AddFeatureGroup([]uint32{u, v, w}, nil, numNodes, 10, EdgeSameFile)
	}
	return b.Build()
}

func TestGraphL3FootprintUnderLimit(t *testing.T) {
	for _, n := range []int{8000, 30000} {
		g := buildSyntheticDejaGraph(n)
		const maxBytes = 3584 * 1024 // 3.5 MiB
		if g.ByteSize() >= maxBytes {
			t.Fatalf("N=%d ByteSize=%d exceeds 3.5 MiB (%d)", n, g.ByteSize(), maxBytes)
		}
		scores := g.ForwardPushPPR([]uint32{0, 1, 2}, nil, PushOptions{Alpha: 0.15, Epsilon: 1e-4})
		if len(scores) == 0 {
			t.Fatalf("N=%d returned no scores", n)
		}
	}
}

func BenchmarkForwardPushPPR(b *testing.B) {
	for _, tc := range []struct {
		name string
		n    int
	}{
		{"8k", 8000},
		{"30k", 30000},
	} {
		b.Run(tc.name, func(b *testing.B) {
			g := buildSyntheticDejaGraph(tc.n)
			const maxBytes = 3584 * 1024 // 3.5 MiB
			if g.ByteSize() >= maxBytes {
				b.Fatalf("%s ByteSize=%d exceeds 3.5 MiB", tc.name, g.ByteSize())
			}
			seeds := []uint32{0, 1, 2}
			opt := PushOptions{Alpha: 0.15, Epsilon: 1e-4, MaxPushes: 65536}
			// Warm pool once before timing.
			_ = g.ForwardPushPPR(seeds, nil, opt)
			b.ResetTimer()
			for b.Loop() {
				out := g.ForwardPushPPR(seeds, nil, opt)
				if len(out) == 0 {
					b.Fatal("empty result")
				}
			}
			b.ReportMetric(float64(g.ByteSize())/(1024*1024), "MiB")
		})
	}
}
