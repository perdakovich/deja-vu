package embed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"runtime"
	"sync"
)

const (
	rabitqMaxDim = 512
	rabitqMaxW   = rabitqMaxDim / 64 // 8 uint64 words
	djv3RotSeed  = uint32(0x517cc1b7)
	stage1TopK   = 768
)

// chooseStage1Dim selects the Matryoshka binary prefix dimension for Stage-1
// RaBitQ filtering: 512d when dim >= 512 (exact 1 Zen-2 64B cache line/vec),
// largest power of 2 <= dim for [64, 512), and 0 (direct Stage-2) below 64d.
func chooseStage1Dim(dim int) int {
	if dim >= 512 {
		return 512
	}
	if dim >= 256 {
		return 256
	}
	if dim >= 128 {
		return 128
	}
	if dim >= 64 {
		return 64
	}
	return 0
}

// srhtPlan holds the deterministic Fast Walsh-Hadamard orthogonal rotation
// P = (1/sqrt(D)) H D2 (1/sqrt(D)) H D1 for D in {64, 128, 256, 512}.
type srhtPlan struct {
	dim    int
	words  int
	invD   float32
	signs1 [rabitqMaxW]uint64
	signs2 [rabitqMaxW]uint64
}

func newSRHTPlan(dim int, seed uint32) srhtPlan {
	if dim < 64 || dim > rabitqMaxDim || (dim&(dim-1)) != 0 {
		return srhtPlan{}
	}
	p := srhtPlan{
		dim:   dim,
		words: dim / 64,
		invD:  1.0 / float32(dim),
	}
	state := uint64(0x9e3779b97f4a7c15) ^ (uint64(seed) * 0xbf58476d1ce4e5b9)
	next := func() uint64 {
		state += 0x9e3779b97f4a7c15
		z := state
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		return z ^ (z >> 31)
	}
	for w := range p.words {
		p.signs1[w] = next()
		p.signs2[w] = next()
	}
	return p
}

func applySignMask(x []float32, signs *[rabitqMaxW]uint64, words int) {
	for w := range words {
		mask := signs[w]
		base := w * 64
		s := x[base : base+64 : base+64]
		for b := range 64 {
			if (mask>>b)&1 != 0 {
				s[b] = -s[b]
			}
		}
	}
}

func fwhtInPlace(x []float32) {
	n := len(x)
	for h := 1; h < n; h <<= 1 {
		step := h << 1
		for i := 0; i < n; i += step {
			a := x[i : i+h : i+h]
			b := x[i+h : i+step : i+step]
			for j := range h {
				u, v := a[j], b[j]
				a[j] = u + v
				b[j] = u - v
			}
		}
	}
}

// transform writes P(src[:dim]) into dst[:dim], where len(dst) >= p.dim and len(src) >= p.dim.
func (p *srhtPlan) transform(dst, src []float32) {
	d := p.dim
	if d == 0 || len(dst) < d || len(src) < d {
		return
	}
	dst = dst[:d:d]
	copy(dst, src[:d])
	applySignMask(dst, &p.signs1, p.words)
	fwhtInPlace(dst)
	applySignMask(dst, &p.signs2, p.words)
	fwhtInPlace(dst)
	scale := p.invD
	for i := range dst {
		dst[i] *= scale
	}
}

// rabitqQuery holds the pre-rotated 4-bit bit-sliced query planes and affine
// scalars on stack/registers for L3-resident AND+POPCNT Stage-1 scanning.
type rabitqQuery struct {
	words     int
	planes    [4][rabitqMaxW]uint64
	yMin      float32
	yDelta    float32
	ySum      float32
	qHatDotMu float32
}

func prepareRaBitQQuery(plan *srhtPlan, qHat, muGlobal []float32, qHatDotMu float32) rabitqQuery {
	out := rabitqQuery{
		words:     plan.words,
		qHatDotMu: qHatDotMu,
	}
	d := plan.dim
	if d == 0 || len(qHat) < d || len(muGlobal) < d {
		return out
	}
	var qc [rabitqMaxDim]float32
	var rot [rabitqMaxDim]float32
	for i := range d {
		qc[i] = qHat[i] - muGlobal[i]
	}
	plan.transform(rot[:d], qc[:d])

	yMin, yMax := rot[0], rot[0]
	var ySum float64
	for i := range d {
		v := rot[i]
		if v < yMin {
			yMin = v
		}
		if v > yMax {
			yMax = v
		}
		ySum += float64(v)
	}
	out.yMin = yMin
	out.ySum = float32(ySum)
	span := yMax - yMin
	if span <= 0 {
		return out
	}
	out.yDelta = span / 15.0
	invStep := 15.0 / float64(span)

	for w := range plan.words {
		var p0, p1, p2, p3 uint64
		base := w * 64
		r := rot[base : base+64 : base+64]
		for b := range 64 {
			q := int(math.Round((float64(r[b]) - float64(yMin)) * invStep))
			if q < 0 {
				q = 0
			} else if q > 15 {
				q = 15
			}
			bit := uint64(1) << b
			if q&1 != 0 {
				p0 |= bit
			}
			if q&2 != 0 {
				p1 |= bit
			}
			if q&4 != 0 {
				p2 |= bit
			}
			if q&8 != 0 {
				p3 |= bit
			}
		}
		out.planes[0][w] = p0
		out.planes[1][w] = p1
		out.planes[2][w] = p2
		out.planes[3][w] = p3
	}
	return out
}

// encodeRaBitQVector packs the 1-bit SRHT sign code and affine metadata for one
// reconstructed centered residual rHat = vHat - muGlobal.
func encodeRaBitQVector(plan *srhtPlan, rHat, muGlobal []float32, invVNorm float32, dstCodes []byte) (alphaNorm, muR float32, pop uint16) {
	if invVNorm == 0 || plan.dim == 0 || len(rHat) < len(muGlobal) {
		clear(dstCodes)
		return 0, 0, 0
	}
	var normFullSq, dotMuR float64
	for i, rv := range rHat {
		fr := float64(rv)
		normFullSq += fr * fr
		dotMuR += float64(muGlobal[i]) * fr
	}
	muR = float32(dotMuR * float64(invVNorm))

	d := plan.dim
	var x [rabitqMaxDim]float32
	plan.transform(x[:d], rHat[:d])

	var l1, normPrefixSq float64
	var popTotal uint16
	rowBytes := plan.words * 8
	dst := dstCodes[:rowBytes:rowBytes]
	for w := range plan.words {
		var word uint64
		base := w * 64
		xs := x[base : base+64 : base+64]
		for b := range 64 {
			val := xs[b]
			if val >= 0 {
				word |= uint64(1) << b
			}
			av := math.Abs(float64(val))
			l1 += av
			normPrefixSq += float64(val) * float64(val)
		}
		popTotal += uint16(bits.OnesCount64(word)) //nolint:gosec // <= 512
		binary.LittleEndian.PutUint64(dst[w*8:w*8+8], word)
	}
	if l1 > 0 && normPrefixSq > 0 && normFullSq > 0 {
		alpha := math.Sqrt(normFullSq*normPrefixSq) / l1
		alphaNorm = float32(alpha * float64(invVNorm))
	}
	return alphaNorm, muR, popTotal
}

// vidScore pairs a unique vector id with its cosine estimate for Top-K selection.
type vidScore struct {
	vid   uint32
	score float32
}

// vidMinHeap keeps the largest K scores with minimal heap overhead.
type vidMinHeap struct {
	items []vidScore
	capK  int
}

func newVidMinHeap(k int) vidMinHeap {
	return vidMinHeap{items: make([]vidScore, 0, k), capK: k}
}

func (h *vidMinHeap) push(vid uint32, score float32) {
	if h.capK <= 0 || math.IsNaN(float64(score)) {
		return
	}
	if len(h.items) < h.capK {
		h.items = append(h.items, vidScore{vid: vid, score: score})
		h.siftUp(len(h.items) - 1)
		return
	}
	if score <= h.items[0].score {
		return
	}
	h.items[0] = vidScore{vid: vid, score: score}
	h.siftDown(0)
}

func (h *vidMinHeap) siftUp(i int) {
	items := h.items
	for i > 0 {
		p := (i - 1) >> 1
		if items[p].score <= items[i].score {
			break
		}
		items[p], items[i] = items[i], items[p]
		i = p
	}
}

func (h *vidMinHeap) siftDown(i int) {
	items := h.items
	n := len(items)
	for {
		l := (i << 1) + 1
		if l >= n {
			break
		}
		best := l
		if r := l + 1; r < n && items[r].score < items[l].score {
			best = r
		}
		if items[i].score <= items[best].score {
			break
		}
		items[i], items[best] = items[best], items[i]
		i = best
	}
}

// scanRaBitQRange evaluates Stage-1 4b×1b RaBitQ estimates over [lo, hi) and
// maintains a local Top-K heap (optionally filtered by allowedVid).
func scanRaBitQRange(
	lo, hi int,
	words int,
	rq *rabitqQuery,
	rbCodesB, rbMetaB, lvqParamsB []byte,
	allowedVid []bool,
	topK int,
	uScores []float32,
) []vidScore {
	rowBytes := words * 8
	heap := newVidMinHeap(topK)
	qp0 := rq.planes[0]
	qp1 := rq.planes[1]
	qp2 := rq.planes[2]
	qp3 := rq.planes[3]
	yMin := rq.yMin
	yDelta := rq.yDelta
	ySum := rq.ySum
	qHatDotMu := rq.qHatDotMu

	for vid := lo; vid < hi; vid++ {
		if allowedVid != nil && !allowedVid[vid] {
			continue
		}
		rOff := vid * rowBytes
		row := rbCodesB[rOff : rOff+rowBytes : rOff+rowBytes]
		var p0, p1, p2, p3 int
		if words == 8 {
			w0 := binary.LittleEndian.Uint64(row[0:8])
			w1 := binary.LittleEndian.Uint64(row[8:16])
			w2 := binary.LittleEndian.Uint64(row[16:24])
			w3 := binary.LittleEndian.Uint64(row[24:32])
			w4 := binary.LittleEndian.Uint64(row[32:40])
			w5 := binary.LittleEndian.Uint64(row[40:48])
			w6 := binary.LittleEndian.Uint64(row[48:56])
			w7 := binary.LittleEndian.Uint64(row[56:64])
			p0 = bits.OnesCount64(w0&qp0[0]) + bits.OnesCount64(w1&qp0[1]) + bits.OnesCount64(w2&qp0[2]) + bits.OnesCount64(w3&qp0[3]) +
				bits.OnesCount64(w4&qp0[4]) + bits.OnesCount64(w5&qp0[5]) + bits.OnesCount64(w6&qp0[6]) + bits.OnesCount64(w7&qp0[7])
			p1 = bits.OnesCount64(w0&qp1[0]) + bits.OnesCount64(w1&qp1[1]) + bits.OnesCount64(w2&qp1[2]) + bits.OnesCount64(w3&qp1[3]) +
				bits.OnesCount64(w4&qp1[4]) + bits.OnesCount64(w5&qp1[5]) + bits.OnesCount64(w6&qp1[6]) + bits.OnesCount64(w7&qp1[7])
			p2 = bits.OnesCount64(w0&qp2[0]) + bits.OnesCount64(w1&qp2[1]) + bits.OnesCount64(w2&qp2[2]) + bits.OnesCount64(w3&qp2[3]) +
				bits.OnesCount64(w4&qp2[4]) + bits.OnesCount64(w5&qp2[5]) + bits.OnesCount64(w6&qp2[6]) + bits.OnesCount64(w7&qp2[7])
			p3 = bits.OnesCount64(w0&qp3[0]) + bits.OnesCount64(w1&qp3[1]) + bits.OnesCount64(w2&qp3[2]) + bits.OnesCount64(w3&qp3[3]) +
				bits.OnesCount64(w4&qp3[4]) + bits.OnesCount64(w5&qp3[5]) + bits.OnesCount64(w6&qp3[6]) + bits.OnesCount64(w7&qp3[7])
		} else {
			for w := range words {
				word := binary.LittleEndian.Uint64(row[w*8 : w*8+8])
				p0 += bits.OnesCount64(word & qp0[w])
				p1 += bits.OnesCount64(word & qp1[w])
				p2 += bits.OnesCount64(word & qp2[w])
				p3 += bits.OnesCount64(word & qp3[w])
			}
		}

		mOff := vid * 12
		meta := rbMetaB[mOff : mOff+12 : mOff+12]
		alphaNorm := math.Float32frombits(binary.LittleEndian.Uint32(meta[0:4]))
		muR := math.Float32frombits(binary.LittleEndian.Uint32(meta[4:8]))
		pop := binary.LittleEndian.Uint16(meta[8:10])
		invVNorm := math.Float32frombits(binary.LittleEndian.Uint32(lvqParamsB[mOff+8 : mOff+12]))

		wPop := p0 + (p1 << 1) + (p2 << 2) + (p3 << 3)
		ipEst := 2.0*(yMin*float32(pop)+yDelta*float32(wPop)) - ySum
		estCos := invVNorm*qHatDotMu + muR + alphaNorm*ipEst
		uScores[vid] = estCos
		heap.push(uint32(vid), estCos) //nolint:gosec // vid < uniqueVecs
	}
	return heap.items
}

// scanRaBitQ runs Stage-1 across worker goroutines and returns the Top-K candidates.
func scanRaBitQ(
	uniqueVecs, words int,
	rq *rabitqQuery,
	rbCodesB, rbMetaB, lvqParamsB []byte,
	allowedVid []bool,
	topK int,
	uScores []float32,
) []vidScore {
	if uniqueVecs <= 0 || words <= 0 {
		return nil
	}
	workers := min(runtime.GOMAXPROCS(0), 4)
	if uniqueVecs < 4096 || workers <= 1 {
		return scanRaBitQRange(0, uniqueVecs, words, rq, rbCodesB, rbMetaB, lvqParamsB, allowedVid, topK, uScores)
	}
	localHeaps := make([][]vidScore, workers)
	chunk := (uniqueVecs + workers - 1) / workers
	var wg sync.WaitGroup
	for w := range workers {
		lo := w * chunk
		hi := min(lo+chunk, uniqueVecs)
		if lo >= hi {
			continue
		}
		wg.Go(func() {
			localHeaps[w] = scanRaBitQRange(lo, hi, words, rq, rbCodesB, rbMetaB, lvqParamsB, allowedVid, topK, uScores)
		})
	}
	wg.Wait()

	merged := newVidMinHeap(topK)
	for _, lh := range localHeaps {
		for _, item := range lh {
			merged.push(item.vid, item.score)
		}
	}
	return merged.items
}

// dotFloat32Uint8 evaluates sum_i q[i] * float32(codes[i]) with 4 independent
// accumulators and BCE slicing.
func dotFloat32Uint8(q []float32, codes []uint8) float32 {
	dim := len(q)
	if dim == 0 || len(codes) < dim {
		return 0
	}
	q = q[:dim:dim]
	codes = codes[:dim:dim]
	var acc0, acc1, acc2, acc3 float32
	i := 0
	for ; i+3 < dim; i += 4 {
		qWin := q[i : i+4 : i+4]
		cWin := codes[i : i+4 : i+4]
		acc0 += qWin[0] * float32(cWin[0])
		acc1 += qWin[1] * float32(cWin[1])
		acc2 += qWin[2] * float32(cWin[2])
		acc3 += qWin[3] * float32(cWin[3])
	}
	for ; i < dim; i++ {
		acc0 += q[i] * float32(codes[i])
	}
	return (acc0 + acc1) + (acc2 + acc3)
}

// cosineCenteredLVQ8 computes exact Cosine(qHat, muGlobal + dequant(codes))
// using precomputed invVNorm and qHatDotMu/qHatSum (zero sqrt, zero IMULL).
func cosineCenteredLVQ8(qHat []float32, qHatSum, qHatDotMu float32, codes []uint8, minVal, maxVal, invVNorm float32) float32 {
	if invVNorm == 0 || len(qHat) == 0 || len(codes) != len(qHat) {
		return 0
	}
	if maxVal <= minVal {
		return invVNorm * (qHatDotMu + minVal*qHatSum)
	}
	scale := (maxVal - minVal) / 255.0
	dot := dotFloat32Uint8(qHat, codes)
	return invVNorm * (qHatDotMu + minVal*qHatSum + scale*dot)
}

func normalizeQuery(q []float32) (qHat []float32, qHatSum float32, ok bool) {
	if len(q) == 0 {
		return nil, 0, false
	}
	var normSq, sum float64
	for _, x := range q {
		fx := float64(x)
		normSq += fx * fx
		sum += fx
	}
	if normSq <= 0 || math.IsNaN(normSq) || math.IsInf(normSq, 0) {
		return nil, 0, false
	}
	inv := float32(1.0 / math.Sqrt(normSq))
	qHat = make([]float32, len(q))
	for i, x := range q {
		qHat[i] = x * inv
	}
	return qHat, float32(sum * float64(inv)), true
}

func dotFloat32Slice(a, b []float32) float32 {
	n := min(len(a), len(b))
	if n == 0 {
		return 0
	}
	a = a[:n:n]
	b = b[:n:n]
	var acc0, acc1, acc2, acc3 float32
	i := 0
	for ; i+3 < n; i += 4 {
		aw := a[i : i+4 : i+4]
		bw := b[i : i+4 : i+4]
		acc0 += aw[0] * bw[0]
		acc1 += aw[1] * bw[1]
		acc2 += aw[2] * bw[2]
		acc3 += aw[3] * bw[3]
	}
	for ; i < n; i++ {
		acc0 += a[i] * b[i]
	}
	return (acc0 + acc1) + (acc2 + acc3)
}
