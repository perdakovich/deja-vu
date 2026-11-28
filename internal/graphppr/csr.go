// Package graphppr implements a pointer-free, L3-resident Compressed Sparse Row
// (CSR) developer graph and sub-millisecond Andersen-Chung-Lang forward-push
// Personalized PageRank solver.
package graphppr

import (
	"math"
	"slices"
)

// EdgeKind identifies the causal/associative provenance of an edge in CSRGraph.
type EdgeKind uint8

const (
	EdgeLineage EdgeKind = 1 + iota
	EdgeSameFile
	EdgeRareEntity
	EdgeErrorFix
	EdgeCoOpen
	EdgeTwin
)

// CSRGraph is a pointer-free Compressed Sparse Row directed weighted graph.
// All backing arrays hold flat value types so Go's GC performs zero pointer scans.
type CSRGraph struct {
	NumNodes  uint32
	RowPtr    []uint32   // len = NumNodes + 1
	ColIdx    []uint32   // len = NumEdges
	Weights   []float32  // len = NumEdges (row-normalized transition probabilities)
	EdgeKinds []EdgeKind // len = NumEdges

	// realNodes tracks the non-virtual node range [0, realNodes) when constructed
	// via Builder with AddFeatureGroup virtual nodes. Zero means all NumNodes are real.
	realNodes uint32
}

// ByteSize returns the exact memory footprint in bytes of the CSR graph's
// flat backing slices.
func (g *CSRGraph) ByteSize() int {
	if g == nil {
		return 0
	}
	return len(g.RowPtr)*4 + len(g.ColIdx)*4 + len(g.Weights)*4 + len(g.EdgeKinds)
}

type rawEdge struct {
	u      uint32
	v      uint32
	weight float32
	kind   EdgeKind
}

// Builder accumulates directed, undirected, and feature-group hyperedges before
// compiling them into a deduplicated, hub-dampened, row-normalized CSRGraph.
type Builder struct {
	baseNodes  uint32
	totalNodes uint32
	edges      []rawEdge
}

// NewBuilder returns a CSRGraph builder for numNodes real nodes [0, numNodes).
func NewBuilder(numNodes uint32) *Builder {
	return &Builder{
		baseNodes:  numNodes,
		totalNodes: numNodes,
	}
}

// AddDirected adds a directed edge u -> v with positive weight and edge kind.
func (b *Builder) AddDirected(u, v uint32, weight float32, kind EdgeKind) {
	if b == nil || u == v || u >= b.baseNodes || v >= b.baseNodes {
		return
	}
	if weight <= 0 || math.IsNaN(float64(weight)) || math.IsInf(float64(weight), 0) {
		return
	}
	b.edges = append(b.edges, rawEdge{u: u, v: v, weight: weight, kind: kind})
}

// AddUndirected adds symmetric edges u -> v and v -> u.
func (b *Builder) AddUndirected(u, v uint32, weight float32, kind EdgeKind) {
	if b == nil || u == v || u >= b.baseNodes || v >= b.baseNodes {
		return
	}
	if weight <= 0 || math.IsNaN(float64(weight)) || math.IsInf(float64(weight), 0) {
		return
	}
	b.edges = append(b.edges,
		rawEdge{u: u, v: v, weight: weight, kind: kind},
		rawEdge{u: v, v: u, weight: weight, kind: kind},
	)
}

// AddFeatureGroup projects a shared feature hyperedge (e.g. file, error hash,
// or rare entity) onto a single virtual feature node connected to each member u,
// keeping edge count O(df) instead of O(df^2) clique expansion.
//
// Features with df < 2 or df > maxDF carry zero specificity and are skipped.
func (b *Builder) AddFeatureGroup(nodes []uint32, nodeWeights []float32, corpusN, maxDF int, kind EdgeKind) {
	if b == nil || len(nodes) < 2 || maxDF <= 0 {
		return
	}
	type member struct {
		u uint32
		w float32
	}
	var members []member
	seen := make(map[uint32]int, len(nodes))
	for i, u := range nodes {
		if u >= b.baseNodes {
			continue
		}
		w := float32(1.0)
		if nodeWeights != nil {
			if i >= len(nodeWeights) {
				continue
			}
			w = nodeWeights[i]
			if w <= 0 || math.IsNaN(float64(w)) || math.IsInf(float64(w), 0) {
				continue
			}
		}
		if idx, ok := seen[u]; ok {
			if w > members[idx].w {
				members[idx].w = w
			}
			continue
		}
		seen[u] = len(members)
		members = append(members, member{u: u, w: w})
	}
	df := len(members)
	if df < 2 || df > maxDF {
		return
	}
	if corpusN <= 0 {
		corpusN = max(int(b.baseNodes), df)
	}
	phi := math.Log(1.0+float64(corpusN)/float64(df)) / float64(df)
	if phi <= 0 || math.IsNaN(phi) || math.IsInf(phi, 0) {
		return
	}

	fNode := b.totalNodes
	b.totalNodes++
	phi32 := float32(phi)
	for _, m := range members {
		b.edges = append(b.edges,
			rawEdge{u: m.u, v: fNode, weight: m.w * phi32, kind: kind},
			rawEdge{u: fNode, v: m.u, weight: m.w, kind: kind},
		)
	}
}

// Build deduplicates parallel edges, applies inverse-sqrt hub dampening to real
// destination nodes, and row-normalizes transition weights into a pointer-free CSRGraph.
func (b *Builder) Build() *CSRGraph {
	if b == nil || b.totalNodes == 0 {
		return &CSRGraph{}
	}
	n := b.totalNodes
	rowPtr := make([]uint32, n+1)
	if len(b.edges) == 0 {
		return &CSRGraph{
			NumNodes:  n,
			RowPtr:    rowPtr,
			realNodes: b.baseNodes,
		}
	}

	// Sort edges by (u, v) to merge parallel edges cleanly per row.
	slices.SortFunc(b.edges, func(a, c rawEdge) int {
		if a.u != c.u {
			if a.u < c.u {
				return -1
			}
			return 1
		}
		if a.v != c.v {
			if a.v < c.v {
				return -1
			}
			return 1
		}
		return 0
	})

	// Compact parallel (u, v) edges in-place, summing weights and keeping the
	// strongest edge's kind.
	dedup := b.edges[:0]
	for i := 0; i < len(b.edges); {
		cur := b.edges[i]
		bestW := cur.weight
		j := i + 1
		for j < len(b.edges) && b.edges[j].u == cur.u && b.edges[j].v == cur.v {
			cur.weight += b.edges[j].weight
			if b.edges[j].weight > bestW {
				bestW = b.edges[j].weight
				cur.kind = b.edges[j].kind
			}
			j++
		}
		dedup = append(dedup, cur)
		i = j
	}
	b.edges = dedup

	// Count unique out-degree per node for hub dampening and RowPtr offsets.
	deg := make([]uint32, n)
	for _, e := range dedup {
		deg[e.u]++
	}
	invSqrtDeg := make([]float32, n)
	for u := uint32(0); u < n; u++ {
		if deg[u] > 0 {
			invSqrtDeg[u] = float32(1.0 / math.Sqrt(float64(deg[u])))
		}
	}

	for u := uint32(0); u < n; u++ {
		rowPtr[u+1] = rowPtr[u] + deg[u]
	}

	m := len(dedup)
	colIdx := make([]uint32, m)
	weights := make([]float32, m)
	kinds := make([]EdgeKind, m)

	for u := uint32(0); u < n; u++ {
		start, end := rowPtr[u], rowPtr[u+1]
		if start == end {
			continue
		}
		var rowSum float64
		for idx := start; idx < end; idx++ {
			e := dedup[idx]
			w := e.weight
			// Apply 1/sqrt(deg(v)) dampening on real destination nodes to resist hub dominance;
			// virtual feature nodes already carry phi(df) = ln(1 + N/df) / df specificity.
			if e.v < b.baseNodes {
				w *= invSqrtDeg[e.v]
			}
			colIdx[idx] = e.v
			weights[idx] = w
			kinds[idx] = e.kind
			rowSum += float64(w)
		}
		if rowSum > 0 {
			invSum := float32(1.0 / rowSum)
			for idx := start; idx < end; idx++ {
				weights[idx] *= invSum
			}
		}
	}

	return &CSRGraph{
		NumNodes:  n,
		RowPtr:    rowPtr,
		ColIdx:    colIdx,
		Weights:   weights,
		EdgeKinds: kinds,
		realNodes: b.baseNodes,
	}
}
