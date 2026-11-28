package graphppr

import (
	"cmp"
	"math"
	"slices"
	"sync"
)

// PushOptions configures Andersen-Chung-Lang forward-push Personalized PageRank.
type PushOptions struct {
	Alpha     float32 // teleport probability; default 0.15
	Epsilon   float32 // residual-to-degree stopping threshold; default 1e-4
	MaxPushes int     // safety push cap; default 65536
}

// NodeScore is one reachable real node's PPR score returned by ForwardPushPPR.
type NodeScore struct {
	Node  uint32
	Score float32
}

type pushScratch struct {
	reserve     []float32
	residual    []float32
	queue       []uint32
	qHead       int
	qTail       int
	qCount      int
	inQueue     []uint64
	touchedBits []uint64
	touched     []uint32
	out         []NodeScore
}

var scratchPool = sync.Pool{
	New: func() any {
		return &pushScratch{
			queue:   make([]uint32, 1024),
			touched: make([]uint32, 0, 256),
			out:     make([]NodeScore, 0, 256),
		}
	},
}

func borrowScratch(numNodes uint32) *pushScratch {
	s := scratchPool.Get().(*pushScratch)
	n := int(numNodes)
	words := (n + 63) / 64

	if cap(s.reserve) < n {
		s.reserve = make([]float32, n)
	} else {
		s.reserve = s.reserve[:n]
	}
	if cap(s.residual) < n {
		s.residual = make([]float32, n)
	} else {
		s.residual = s.residual[:n]
	}
	if cap(s.inQueue) < words {
		s.inQueue = make([]uint64, words)
	} else {
		s.inQueue = s.inQueue[:words]
	}
	if cap(s.touchedBits) < words {
		s.touchedBits = make([]uint64, words)
	} else {
		s.touchedBits = s.touchedBits[:words]
	}

	if len(s.queue) < 1024 {
		s.queue = make([]uint32, 1024)
	}
	s.qHead = 0
	s.qTail = 0
	s.qCount = 0
	s.touched = s.touched[:0]
	s.out = s.out[:0]
	return s
}

func releaseScratch(s *pushScratch) {
	// Zero ONLY touched nodes and bitset words: O(|touched|) instead of O(N).
	for _, u := range s.touched {
		s.reserve[u] = 0
		s.residual[u] = 0
		w := u >> 6
		s.inQueue[w] = 0
		s.touchedBits[w] = 0
	}
	s.qHead = 0
	s.qTail = 0
	s.qCount = 0
	s.touched = s.touched[:0]
	s.out = s.out[:0]
	scratchPool.Put(s)
}

func (s *pushScratch) markTouched(u uint32) {
	w := u >> 6
	mask := uint64(1) << (u & 63)
	if s.touchedBits[w]&mask == 0 {
		s.touchedBits[w] |= mask
		s.touched = append(s.touched, u)
	}
}

func (s *pushScratch) enqueue(u uint32) {
	w := u >> 6
	mask := uint64(1) << (u & 63)
	if s.inQueue[w]&mask != 0 {
		return
	}
	s.inQueue[w] |= mask
	if s.qCount == len(s.queue) {
		newCap := len(s.queue) * 2
		if newCap < 1024 {
			newCap = 1024
		}
		nq := make([]uint32, newCap)
		first := len(s.queue) - s.qHead
		copy(nq, s.queue[s.qHead:])
		if s.qHead > 0 {
			copy(nq[first:], s.queue[:s.qHead])
		}
		s.queue = nq
		s.qHead = 0
		s.qTail = s.qCount
	}
	s.queue[s.qTail] = u
	s.qTail++
	if s.qTail == len(s.queue) {
		s.qTail = 0
	}
	s.qCount++
}

func (s *pushScratch) dequeue() (uint32, bool) {
	if s.qCount == 0 {
		return 0, false
	}
	u := s.queue[s.qHead]
	s.qHead++
	if s.qHead == len(s.queue) {
		s.qHead = 0
	}
	s.qCount--
	s.inQueue[u>>6] &^= uint64(1) << (u & 63)
	return u, true
}

// ForwardPushPPR runs Andersen-Chung-Lang local forward-push Personalized PageRank
// from the given seed nodes and optional weights, returning reachable real nodes
// sorted by descending Score. Safe for concurrent calls on one *CSRGraph.
func (g *CSRGraph) ForwardPushPPR(seeds []uint32, seedWeights []float32, opt PushOptions) []NodeScore {
	if g == nil || g.NumNodes == 0 || len(seeds) == 0 || len(g.RowPtr) != int(g.NumNodes)+1 {
		return nil
	}
	alpha := opt.Alpha
	if alpha <= 0 || alpha >= 1 {
		alpha = 0.15
	}
	eps := opt.Epsilon
	if eps <= 0 {
		eps = 1e-4
	}
	maxPushes := opt.MaxPushes
	if maxPushes <= 0 {
		maxPushes = 65536
	}

	var totalSeedW float64
	if len(seedWeights) == 0 {
		for _, u := range seeds {
			if u < g.NumNodes {
				totalSeedW += 1.0
			}
		}
	} else {
		for i, u := range seeds {
			if u < g.NumNodes && i < len(seedWeights) {
				w := seedWeights[i]
				if w > 0 && !math.IsNaN(float64(w)) && !math.IsInf(float64(w), 0) {
					totalSeedW += float64(w)
				}
			}
		}
	}
	if totalSeedW <= 0 {
		return nil
	}

	s := borrowScratch(g.NumNodes)
	defer releaseScratch(s)

	invSeedW := float32(1.0 / totalSeedW)
	for i, u := range seeds {
		if u >= g.NumNodes {
			continue
		}
		w := float32(1.0)
		if len(seedWeights) > 0 {
			if i >= len(seedWeights) {
				continue
			}
			w = seedWeights[i]
			if w <= 0 || math.IsNaN(float64(w)) || math.IsInf(float64(w), 0) {
				continue
			}
		}
		nw := w * invSeedW
		s.markTouched(u)
		deg := g.RowPtr[u+1] - g.RowPtr[u]
		if deg == 0 {
			s.reserve[u] += nw
			continue
		}
		s.residual[u] += nw
	}

	// Enqueue seeded nodes that exceed eps * deg(u).
	for _, u := range s.touched {
		deg := g.RowPtr[u+1] - g.RowPtr[u]
		if deg > 0 && s.residual[u] >= eps*float32(deg) {
			s.enqueue(u)
		}
	}

	oneMinusAlpha := 1 - alpha
	pushes := 0
	for pushes < maxPushes {
		u, ok := s.dequeue()
		if !ok {
			break
		}
		r := s.residual[u]
		start, end := g.RowPtr[u], g.RowPtr[u+1]
		deg := end - start
		if deg == 0 {
			s.reserve[u] += r
			s.residual[u] = 0
			continue
		}
		if r < eps*float32(deg) {
			continue
		}
		pushes++
		s.reserve[u] += alpha * r
		pushMass := oneMinusAlpha * r
		s.residual[u] = 0

		for idx := start; idx < end; idx++ {
			v := g.ColIdx[idx]
			if v >= g.NumNodes {
				continue
			}
			delta := pushMass * g.Weights[idx]
			if delta <= 0 {
				continue
			}
			s.markTouched(v)
			vDeg := g.RowPtr[v+1] - g.RowPtr[v]
			if vDeg == 0 {
				s.reserve[v] += delta
				continue
			}
			nr := s.residual[v] + delta
			s.residual[v] = nr
			if nr >= eps*float32(vDeg) {
				s.enqueue(v)
			}
		}
	}

	realLimit := g.realNodes
	if realLimit == 0 || realLimit > g.NumNodes {
		realLimit = g.NumNodes
	}
	for _, u := range s.touched {
		if u < realLimit && s.reserve[u] > 0 {
			s.out = append(s.out, NodeScore{Node: u, Score: s.reserve[u]})
		}
	}
	if len(s.out) == 0 {
		return nil
	}
	slices.SortFunc(s.out, func(a, b NodeScore) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		return cmp.Compare(a.Node, b.Node)
	})
	res := make([]NodeScore, len(s.out))
	copy(res, s.out)
	return res
}
