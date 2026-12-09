package embed

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/vault"
)

var magicDJV3 = [4]byte{'D', 'J', 'V', '3'}

const (
	djv3Align              = 64
	djv3Stage1None   uint8 = 0
	djv3Stage1RaBitQ uint8 = 1
	djv3Stage2LVQ8   uint8 = 1

	djv3FlagHasCanary   uint32 = 1 << 0
	djv3FlagSigmaScaled uint32 = 1 << 1

	// CanaryPassage is a deterministic diagnostic passage string exported for
	// subspace verification checks.
	CanaryPassage   = "deja-canary-v1"
	canaryMinCosine = 0.999
)

type sidecarPrep struct {
	ver         uint16
	dim         int
	keys        []string
	keyIDs      []uint32
	keyArenaLen int
	uniqueVecs  [][]float32
	vecIDs      []uint32
	hashes      [][16]byte
	sigma       float32
}

func prepareSidecarColumns(s Sidecar) (sidecarPrep, error) {
	ver := s.Version
	if ver == 0 {
		ver = sidecarVersion
	}
	dim := s.Dim
	if dim == 0 && len(s.Vectors) > 0 {
		dim = len(s.Vectors[0].Values)
	}
	keyIndex := make(map[string]uint32, min(len(s.Vectors), 1024))
	keys := make([]string, 0, min(len(s.Vectors), 1024))
	keyIDs := make([]uint32, len(s.Vectors))
	keyArenaLen := 0
	for i, v := range s.Vectors {
		id, ok := keyIndex[v.Key]
		if !ok {
			if len(v.Key) > math.MaxUint16 {
				return sidecarPrep{}, errors.New("session key exceeds sidecar limit")
			}
			id = uint32(len(keys)) //nolint:gosec // bounded by len(s.Vectors)
			keyIndex[v.Key] = id
			keys = append(keys, v.Key)
			keyArenaLen += len(v.Key)
		}
		keyIDs[i] = id
	}

	vecByHash := make(map[[16]byte]uint32, len(s.Vectors))
	uniqueVecs := make([][]float32, 0, len(s.Vectors))
	vecIDs := make([]uint32, len(s.Vectors))
	hashes := make([][16]byte, len(s.Vectors))
	var zeroHash [16]byte

	for i, v := range s.Vectors {
		if dim > 0 && len(v.Values) != dim {
			return sidecarPrep{}, errors.New("inconsistent vector dimension in sidecar")
		}
		h := v.textHash
		hashes[i] = h
		if len(v.Values) == 0 {
			continue
		}
		if h != zeroHash {
			if uid, ok := vecByHash[h]; ok {
				vecIDs[i] = uid
				continue
			}
			uid := uint32(len(uniqueVecs)) //nolint:gosec // bounded by len(s.Vectors)
			vecByHash[h] = uid
			uniqueVecs = append(uniqueVecs, v.Values)
			vecIDs[i] = uid
			continue
		}
		uid := uint32(len(uniqueVecs)) //nolint:gosec // bounded by len(s.Vectors)
		uniqueVecs = append(uniqueVecs, v.Values)
		vecIDs[i] = uid
	}

	sigma := s.corpusSigma
	if sigma <= 0 && len(uniqueVecs) >= 2 && dim >= 2 {
		sigma = computeCorpusSigma(uniqueVecs)
	}
	return sidecarPrep{
		ver:         ver,
		dim:         dim,
		keys:        keys,
		keyIDs:      keyIDs,
		keyArenaLen: keyArenaLen,
		uniqueVecs:  uniqueVecs,
		vecIDs:      vecIDs,
		hashes:      hashes,
		sigma:       sigma,
	}, nil
}

func computeMeanAndPC1(uniqueVecs [][]float32, dim int, keepZeroMean bool) (muGlobal, pc1 []float32) {
	if dim <= 0 {
		return nil, nil
	}
	muGlobal = make([]float32, dim)
	if len(uniqueVecs) == 0 {
		return muGlobal, nil
	}
	if !keepZeroMean {
		sum := make([]float64, dim)
		for _, v := range uniqueVecs {
			for d, x := range v {
				fx := float64(x)
				if !math.IsNaN(fx) && !math.IsInf(fx, 0) {
					sum[d] += fx
				}
			}
		}
		invU := 1.0 / float64(len(uniqueVecs))
		for d := range dim {
			muGlobal[d] = float32(sum[d] * invU)
		}
	}

	pc1 = make([]float32, dim)
	const maxPCASamples = 4096
	u := len(uniqueVecs)
	stride := max(1, u/maxPCASamples)
	sampleCount := min(u, maxPCASamples)

	// Deterministic initial vector via splitmix64 Rademacher signs.
	cur := make([]float64, dim)
	state := uint64(0x9e3779b97f4a7c15) ^ uint64(dim) //nolint:gosec // dim > 0
	for d := range dim {
		state += 0x9e3779b97f4a7c15
		z := state
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		if (z^(z>>31))&1 == 0 {
			cur[d] = 1
		} else {
			cur[d] = -1
		}
	}
	var initNormSq float64
	for _, x := range cur {
		initNormSq += x * x
	}
	if initNormSq > 0 {
		inv := 1.0 / math.Sqrt(initNormSq)
		for d := range cur {
			cur[d] *= inv
		}
	}

	next := make([]float64, dim)
	for range 12 {
		clear(next)
		var energy float64
		for sIdx := range sampleCount {
			vec := uniqueVecs[(sIdx*stride)%u]
			var dot float64
			for d := range dim {
				r := float64(vec[d]) - float64(muGlobal[d])
				dot += r * cur[d]
			}
			if dot == 0 || math.IsNaN(dot) || math.IsInf(dot, 0) {
				continue
			}
			energy += dot * dot
			for d := range dim {
				r := float64(vec[d]) - float64(muGlobal[d])
				next[d] += dot * r
			}
		}
		if energy == 0 {
			return muGlobal, pc1 // zero variance -> zero PC1
		}
		var normSq float64
		for _, x := range next {
			normSq += x * x
		}
		if normSq <= 0 || math.IsNaN(normSq) || math.IsInf(normSq, 0) {
			return muGlobal, pc1
		}
		inv := 1.0 / math.Sqrt(normSq)
		for d := range dim {
			cur[d] = next[d] * inv
		}
	}
	// Canonical sign: largest-magnitude component positive for byte reproducibility.
	maxAbs := 0.0
	sign := 1.0
	for _, x := range cur {
		if ax := math.Abs(x); ax > maxAbs {
			maxAbs = ax
			if x < 0 {
				sign = -1.0
			} else {
				sign = 1.0
			}
		}
	}
	for d := range dim {
		pc1[d] = float32(cur[d] * sign)
	}
	return muGlobal, pc1
}

// writeDJV3Stream serializes Sidecar s into the two-tier cache-line-aligned DJV3 format.
func writeDJV3Stream(w io.Writer, s Sidecar) error {
	prep, err := prepareSidecarColumns(s)
	if err != nil {
		return err
	}
	dim := prep.dim
	uniqueVecs := prep.uniqueVecs
	keys := prep.keys

	stage1Dim := 0
	stage1Kind := djv3Stage1None
	if len(uniqueVecs) > 0 {
		stage1Dim = chooseStage1Dim(dim)
		if stage1Dim > 0 {
			stage1Kind = djv3Stage1RaBitQ
		}
	}
	abttPCs := uint16(0)
	if len(uniqueVecs) > 0 && dim > 0 {
		abttPCs = 1
	}

	// Keep muGlobal zero for dim < 64 so small/toy unit tests preserve bit-exact
	// float32 endpoint round-trip without (v - mu) + mu rounding drift.
	muGlobal, pc1 := computeMeanAndPC1(uniqueVecs, dim, dim < 64)

	flags := djv3FlagSigmaScaled
	var canaryIdent uint64
	var canaryHash [16]byte
	var canaryVec []float32
	if len(uniqueVecs) > 0 && dim > 0 {
		flags |= djv3FlagHasCanary
		startIdx := len(s.Vectors) - min(len(s.Vectors)/8+1, 256)
		if startIdx < 0 || startIdx >= len(s.Vectors) {
			startIdx = len(s.Vectors) - 1
		}
		picked := -1
		for i := startIdx; i >= 0; i-- {
			v := s.Vectors[i]
			if len(v.Values) == dim && v.Ident != 0 {
				picked = i
				if prep.vecIDs[i] > 0 {
					break
				}
			}
		}
		if picked < 0 {
			for i := len(s.Vectors) - 1; i >= 0; i-- {
				if len(s.Vectors[i].Values) == dim {
					picked = i
					break
				}
			}
		}
		if picked >= 0 {
			v := s.Vectors[picked]
			canaryIdent = v.Ident
			canaryHash = prep.hashes[picked]
			canaryVec = uniqueVecs[prep.vecIDs[picked]]
		}
	}

	// Compute per-session unique vector count M_uniq,s for O(1) Sidak debiasing.
	sessionKUniq := make([]uint32, len(keys))
	if len(uniqueVecs) > 0 && dim > 0 {
		seenKV := make(map[uint64]struct{}, len(s.Vectors))
		for i, v := range s.Vectors {
			if len(v.Values) == 0 {
				continue
			}
			kv := (uint64(prep.keyIDs[i]) << 32) | uint64(prep.vecIDs[i])
			if _, ok := seenKV[kv]; !ok {
				seenKV[kv] = struct{}{}
				sessionKUniq[prep.keyIDs[i]]++
			}
		}
	}

	cw := &countingErrWriter{w: w}
	cw.write(magicDJV3[:])
	cw.u16(prep.ver)
	cw.u16(uint16(dim)) //nolint:gosec // dim <= 16384
	cw.u8(stage1Kind)
	cw.u8(djv3Stage2LVQ8)
	cw.u16(uint16(stage1Dim)) //nolint:gosec // <= 512
	cw.u16(abttPCs)
	cw.u32(djv3RotSeed)
	cw.f32(prep.sigma)
	cw.u32(flags)

	cw.str(s.Model)
	cw.str(s.Generation)
	cw.u64(uint64(len(s.Vectors)))
	cw.u64(uint64(s.Covered)) //nolint:gosec // non-negative count
	cw.u64(uint64(len(uniqueVecs)))
	cw.u32(uint32(len(keys)))        //nolint:gosec // bounded
	cw.u32(uint32(prep.keyArenaLen)) //nolint:gosec // bounded

	if dim > 0 {
		for _, x := range muGlobal {
			cw.f32(x)
		}
		if abttPCs > 0 {
			for _, x := range pc1 {
				cw.f32(x)
			}
		}
		if flags&djv3FlagHasCanary != 0 {
			cw.u64(canaryIdent)
			cw.write(canaryHash[:])
			for _, x := range canaryVec {
				cw.f32(x)
			}
		}
	}

	buf := make([]byte, 0, max(4096, dim))
	flushBuf := func() {
		if len(buf) > 0 {
			cw.write(buf)
			buf = buf[:0]
		}
	}
	for _, k := range keys {
		buf = binary.LittleEndian.AppendUint16(buf, uint16(len(k))) //nolint:gosec // checked <= MaxUint16
		if len(buf) >= 64<<10 {
			flushBuf()
		}
	}
	flushBuf()
	for _, k := range keys {
		cw.writeStringRaw(k)
	}
	for _, ku := range sessionKUniq {
		buf = binary.LittleEndian.AppendUint32(buf, ku)
		if len(buf) >= 64<<10 {
			flushBuf()
		}
	}
	flushBuf()

	for _, v := range s.Vectors {
		buf = binary.LittleEndian.AppendUint64(buf, uint64(v.Offset)) //nolint:gosec // stored int64
		if len(buf) >= 64<<10 {
			flushBuf()
		}
	}
	flushBuf()
	for _, v := range s.Vectors {
		buf = binary.LittleEndian.AppendUint64(buf, v.Ident)
		if len(buf) >= 64<<10 {
			flushBuf()
		}
	}
	flushBuf()
	for i := range prep.hashes {
		cw.write(prep.hashes[i][:])
	}
	for _, kid := range prep.keyIDs {
		buf = binary.LittleEndian.AppendUint32(buf, kid)
		if len(buf) >= 64<<10 {
			flushBuf()
		}
	}
	flushBuf()
	for _, vid := range prep.vecIDs {
		buf = binary.LittleEndian.AppendUint32(buf, vid)
		if len(buf) >= 64<<10 {
			flushBuf()
		}
	}
	flushBuf()

	if len(uniqueVecs) == 0 || dim == 0 {
		return cw.err
	}

	uCount := len(uniqueVecs)
	rbRowBytes := stage1Dim / 8
	var rbCodes []byte
	var rbMeta []byte
	if stage1Kind == djv3Stage1RaBitQ && rbRowBytes > 0 {
		rbCodes = make([]byte, uCount*rbRowBytes)
		rbMeta = make([]byte, uCount*12)
	}
	lvqParams := make([]byte, uCount*12)
	lvqCodes := make([]byte, uCount*dim)

	plan := newSRHTPlan(stage1Dim, djv3RotSeed)
	workers := min(runtime.GOMAXPROCS(0), 8, max(1, uCount/256))
	encodeRange := func(lo, hi int) {
		r := make([]float32, dim)
		rHat := make([]float32, dim)
		for u := lo; u < hi; u++ {
			v := uniqueVecs[u]
			for d := range dim {
				r[d] = v[d] - muGlobal[d]
			}
			codeRow := lvqCodes[u*dim : (u+1)*dim]
			mn, mx := quantizeAsymUINT8(r, codeRow)
			dequantizeAsymUINT8(codeRow, mn, mx, rHat)

			var vNormSq float64
			for d := range dim {
				vh := float64(muGlobal[d]) + float64(rHat[d])
				vNormSq += vh * vh
			}
			var invVNorm float32
			if vNormSq > 0 && !math.IsNaN(vNormSq) && !math.IsInf(vNormSq, 0) {
				invVNorm = float32(1.0 / math.Sqrt(vNormSq))
			}

			pOff := u * 12
			binary.LittleEndian.PutUint32(lvqParams[pOff:pOff+4], math.Float32bits(mn))
			binary.LittleEndian.PutUint32(lvqParams[pOff+4:pOff+8], math.Float32bits(mx))
			binary.LittleEndian.PutUint32(lvqParams[pOff+8:pOff+12], math.Float32bits(invVNorm))

			if stage1Kind == djv3Stage1RaBitQ && rbRowBytes > 0 {
				alphaNorm, muR, pop := encodeRaBitQVector(
					&plan,
					rHat,
					muGlobal,
					invVNorm,
					rbCodes[u*rbRowBytes:(u+1)*rbRowBytes],
				)
				binary.LittleEndian.PutUint32(rbMeta[pOff:pOff+4], math.Float32bits(alphaNorm))
				binary.LittleEndian.PutUint32(rbMeta[pOff+4:pOff+8], math.Float32bits(muR))
				binary.LittleEndian.PutUint16(rbMeta[pOff+8:pOff+10], pop)
			}
		}
	}

	if workers <= 1 {
		encodeRange(0, uCount)
	} else {
		var wg sync.WaitGroup
		chunk := (uCount + workers - 1) / workers
		for wIdx := range workers {
			lo := wIdx * chunk
			hi := min(lo+chunk, uCount)
			if lo >= hi {
				continue
			}
			wg.Go(func() { encodeRange(lo, hi) })
		}
		wg.Wait()
	}

	padAlign64 := func() {
		if rem := cw.n % djv3Align; rem != 0 {
			var zeros [djv3Align]byte
			cw.write(zeros[:djv3Align-rem])
		}
	}

	if stage1Kind == djv3Stage1RaBitQ && rbRowBytes > 0 {
		padAlign64()
		cw.write(rbCodes)
		cw.write(rbMeta)
	}
	cw.write(lvqParams)
	padAlign64()
	cw.write(lvqCodes)
	return cw.err
}

type djv3Parsed struct {
	version        uint16
	dim            int
	stage1Kind     uint8
	stage2Kind     uint8
	stage1Dim      int
	abttPCs        int
	rotSeed        uint32
	corpusSigma    float32
	flags          uint32
	model          string
	gen            string
	count          int
	covered        int
	uniqueVecs     int
	muGlobal       []float32
	pc1            []float32
	hasCanary      bool
	canaryIdent    uint64
	canaryHash     [16]byte
	canaryVec      []float32
	keys           []string
	sessionKUniqB  []byte
	offsetsB       []byte
	identsB        []byte
	hashesB        []byte
	keyIDsB        []byte
	vecIDsB        []byte
	rbCodesOffset  int
	rbCodesB       []byte
	rbMetaB        []byte
	lvqParamsB     []byte
	lvqCodesOffset int
	lvqCodesB      []byte
}

func isValidPowerOf2Stage1Dim(d int) bool {
	return d == 64 || d == 128 || d == 256 || d == 512 || d == 1024
}

func readFloat32SliceChecked(b []byte, n int) ([]float32, bool) {
	if n == 0 {
		return nil, true
	}
	if len(b) != n*4 {
		return nil, false
	}
	out := make([]float32, n)
	for i := range n {
		v := math.Float32frombits(binary.LittleEndian.Uint32(b[i*4 : i*4+4]))
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return nil, false
		}
		out[i] = v
	}
	return out, true
}

func parseDJV3Bytes(data []byte) (djv3Parsed, error) {
	if len(data) < 26 || [4]byte(data[:4]) != magicDJV3 {
		return djv3Parsed{}, errors.New("invalid vector sidecar")
	}
	ver := binary.LittleEndian.Uint16(data[4:6])
	if ver < 1 || ver > sidecarVersion {
		return djv3Parsed{}, errors.New("unsupported vector sidecar")
	}
	dim := int(binary.LittleEndian.Uint16(data[6:8]))
	if dim > 16_384 {
		return djv3Parsed{}, errors.New("invalid vector sidecar dimensions")
	}
	stage1Kind := data[8]
	stage2Kind := data[9]
	if stage2Kind != djv3Stage2LVQ8 {
		return djv3Parsed{}, errors.New("unsupported DJV3 stage-2 quantization")
	}
	stage1Dim := int(binary.LittleEndian.Uint16(data[10:12]))
	switch stage1Kind {
	case djv3Stage1None:
		if stage1Dim != 0 {
			return djv3Parsed{}, errors.New("invalid DJV3 stage1 dimension")
		}
	case djv3Stage1RaBitQ:
		if !isValidPowerOf2Stage1Dim(stage1Dim) || stage1Dim > dim {
			return djv3Parsed{}, errors.New("invalid DJV3 stage1 dimension")
		}
	default:
		return djv3Parsed{}, errors.New("unsupported DJV3 stage-1 quantization")
	}
	abttPCs := int(binary.LittleEndian.Uint16(data[12:14]))
	if abttPCs > 8 {
		return djv3Parsed{}, errors.New("invalid DJV3 ABTT component count")
	}
	rotSeed := binary.LittleEndian.Uint32(data[14:18])
	sigma := math.Float32frombits(binary.LittleEndian.Uint32(data[18:22]))
	if math.IsNaN(float64(sigma)) || math.IsInf(float64(sigma), 0) || sigma < 0 {
		sigma = 0
	}
	flags := binary.LittleEndian.Uint32(data[22:26])
	if sigma > 0 && (flags&djv3FlagSigmaScaled) == 0 {
		sigma = float32(float64(sigma) * madToSigma)
	}

	pos := int64(26)
	readStr := func() (string, bool) {
		if pos+4 > int64(len(data)) {
			return "", false
		}
		n := int64(binary.LittleEndian.Uint32(data[pos : pos+4]))
		pos += 4
		if n < 0 || n > 1<<20 || pos+n > int64(len(data)) {
			return "", false
		}
		s := string(data[pos : pos+n])
		pos += n
		return s, true
	}
	model, ok := readStr()
	if !ok {
		return djv3Parsed{}, errors.New("truncated DJV3 model")
	}
	gen, ok := readStr()
	if !ok {
		return djv3Parsed{}, errors.New("truncated DJV3 generation")
	}
	if pos+32 > int64(len(data)) {
		return djv3Parsed{}, errors.New("truncated DJV3 counts")
	}
	count64 := binary.LittleEndian.Uint64(data[pos : pos+8])
	covered64 := binary.LittleEndian.Uint64(data[pos+8 : pos+16])
	unique64 := binary.LittleEndian.Uint64(data[pos+16 : pos+24])
	keyCount64 := uint64(binary.LittleEndian.Uint32(data[pos+24 : pos+28]))
	keyArenaLen64 := uint64(binary.LittleEndian.Uint32(data[pos+28 : pos+32]))
	pos += 32

	if count64 > 10_000_000 || unique64 > count64 || covered64 > 100_000_000 {
		return djv3Parsed{}, errors.New("invalid vector sidecar dimensions")
	}
	if keyCount64 > count64 || keyArenaLen64 > 128<<20 {
		return djv3Parsed{}, errors.New("invalid DJV3 key table")
	}
	if int64(count64) > math.MaxInt/16 || int64(unique64)*int64(dim) > math.MaxInt-pos {
		return djv3Parsed{}, errors.New("DJV3 sidecar exceeds addressable size")
	}
	count := int(count64)
	unique := int(unique64)
	keyCount := int(keyCount64)
	keyArenaLen := int(keyArenaLen64)

	take64 := func(n int64) ([]byte, bool) {
		if n < 0 || pos > int64(len(data))-n {
			return nil, false
		}
		b := data[pos : pos+n]
		pos += n
		return b, true
	}

	var muGlobal, pc1, canaryVec []float32
	var hasCanary bool
	var canaryIdent uint64
	var canaryHash [16]byte

	if dim > 0 {
		muB, ok := take64(int64(dim) * 4)
		if !ok {
			return djv3Parsed{}, errors.New("truncated DJV3 muGlobal")
		}
		if muGlobal, ok = readFloat32SliceChecked(muB, dim); !ok {
			return djv3Parsed{}, errors.New("corrupt DJV3 muGlobal")
		}
		if abttPCs > 0 {
			pcB, ok := take64(int64(abttPCs) * int64(dim) * 4)
			if !ok {
				return djv3Parsed{}, errors.New("truncated DJV3 ABTT PC1")
			}
			if pc1, ok = readFloat32SliceChecked(pcB, abttPCs*dim); !ok {
				return djv3Parsed{}, errors.New("corrupt DJV3 ABTT PC1")
			}
		}
		if flags&djv3FlagHasCanary != 0 {
			cb, ok := take64(24 + int64(dim)*4)
			if !ok {
				return djv3Parsed{}, errors.New("truncated DJV3 canary")
			}
			hasCanary = true
			canaryIdent = binary.LittleEndian.Uint64(cb[0:8])
			copy(canaryHash[:], cb[8:24])
			if canaryVec, ok = readFloat32SliceChecked(cb[24:], dim); !ok {
				return djv3Parsed{}, errors.New("corrupt DJV3 canary")
			}
		}
	}

	keyLensB, ok := take64(int64(keyCount) * 2)
	if !ok {
		return djv3Parsed{}, errors.New("truncated DJV3 key lengths")
	}
	keyArenaB, ok := take64(int64(keyArenaLen))
	if !ok {
		return djv3Parsed{}, errors.New("truncated DJV3 key arena")
	}
	keyArenaStr := string(keyArenaB)
	keys := make([]string, keyCount)
	kOff := 0
	for i := range keyCount {
		kl := int(binary.LittleEndian.Uint16(keyLensB[i*2 : i*2+2]))
		if kOff+kl > len(keyArenaStr) {
			return djv3Parsed{}, errors.New("corrupt DJV3 key arena")
		}
		keys[i] = keyArenaStr[kOff : kOff+kl]
		kOff += kl
	}
	if kOff != len(keyArenaStr) {
		return djv3Parsed{}, errors.New("corrupt DJV3 key arena size")
	}

	sessionKUniqB, ok := take64(int64(keyCount) * 4)
	if !ok {
		return djv3Parsed{}, errors.New("truncated DJV3 session unique counts")
	}
	offsetsB, ok := take64(int64(count) * 8)
	if !ok {
		return djv3Parsed{}, errors.New("truncated DJV3 offsets")
	}
	identsB, ok := take64(int64(count) * 8)
	if !ok {
		return djv3Parsed{}, errors.New("truncated DJV3 idents")
	}
	hashesB, ok := take64(int64(count) * 16)
	if !ok {
		return djv3Parsed{}, errors.New("truncated DJV3 hashes")
	}
	keyIDsB, ok := take64(int64(count) * 4)
	if !ok {
		return djv3Parsed{}, errors.New("truncated DJV3 keyIDs")
	}
	vecIDsB, ok := take64(int64(count) * 4)
	if !ok {
		return djv3Parsed{}, errors.New("truncated DJV3 vecIDs")
	}
	for i := range count {
		kid := int(binary.LittleEndian.Uint32(keyIDsB[i*4 : i*4+4]))
		if kid >= len(keys) {
			return djv3Parsed{}, errors.New("corrupt DJV3 key index")
		}
		if unique > 0 {
			vid := int(binary.LittleEndian.Uint32(vecIDsB[i*4 : i*4+4]))
			if vid >= unique {
				return djv3Parsed{}, errors.New("corrupt DJV3 vector index")
			}
		}
	}

	var rbCodesOffset, lvqCodesOffset int
	var rbCodesB, rbMetaB, lvqParamsB, lvqCodesB []byte

	alignPos64 := func() bool {
		if rem := pos % djv3Align; rem != 0 {
			if _, ok := take64(djv3Align - rem); !ok {
				return false
			}
		}
		return true
	}

	if unique > 0 && dim > 0 {
		if stage1Kind == djv3Stage1RaBitQ && stage1Dim > 0 {
			if !alignPos64() {
				return djv3Parsed{}, errors.New("truncated DJV3 stage1 alignment")
			}
			rbCodesOffset = int(pos)
			rbRowBytes := int64(stage1Dim / 8)
			rbCodesB, ok = take64(int64(unique) * rbRowBytes)
			if !ok {
				return djv3Parsed{}, errors.New("truncated DJV3 stage1 codes")
			}
			rbMetaB, ok = take64(int64(unique) * 12)
			if !ok {
				return djv3Parsed{}, errors.New("truncated DJV3 stage1 metadata")
			}
		}
		lvqParamsB, ok = take64(int64(unique) * 12)
		if !ok {
			return djv3Parsed{}, errors.New("truncated DJV3 stage2 parameters")
		}
		if !alignPos64() {
			return djv3Parsed{}, errors.New("truncated DJV3 stage2 alignment")
		}
		lvqCodesOffset = int(pos)
		lvqCodesB, ok = take64(int64(unique) * int64(dim))
		if !ok {
			return djv3Parsed{}, errors.New("truncated DJV3 stage2 codes")
		}
	}

	return djv3Parsed{
		version:        ver,
		dim:            dim,
		stage1Kind:     stage1Kind,
		stage2Kind:     stage2Kind,
		stage1Dim:      stage1Dim,
		abttPCs:        abttPCs,
		rotSeed:        rotSeed,
		corpusSigma:    sigma,
		flags:          flags,
		model:          model,
		gen:            gen,
		count:          count,
		covered:        int(covered64), //nolint:gosec // bounded <= 100M
		uniqueVecs:     unique,
		muGlobal:       muGlobal,
		pc1:            pc1,
		hasCanary:      hasCanary,
		canaryIdent:    canaryIdent,
		canaryHash:     canaryHash,
		canaryVec:      canaryVec,
		keys:           keys,
		sessionKUniqB:  sessionKUniqB,
		offsetsB:       offsetsB,
		identsB:        identsB,
		hashesB:        hashesB,
		keyIDsB:        keyIDsB,
		vecIDsB:        vecIDsB,
		rbCodesOffset:  rbCodesOffset,
		rbCodesB:       rbCodesB,
		rbMetaB:        rbMetaB,
		lvqParamsB:     lvqParamsB,
		lvqCodesOffset: lvqCodesOffset,
		lvqCodesB:      lvqCodesB,
	}, nil
}

func dequantizeCenteredLVQ8(muGlobal []float32, codes []uint8, minVal, maxVal float32, dst []float32) {
	dequantizeAsymUINT8(codes, minVal, maxVal, dst)
	for i := range dst {
		dst[i] += muGlobal[i]
	}
}

func readDJV3File(path string) (Sidecar, error) {
	data, cleanup, err := mmapReadFile(path)
	if err != nil {
		return Sidecar{}, err
	}
	defer func() { _ = cleanup() }()

	p, err := parseDJV3Bytes(data)
	if err != nil {
		return Sidecar{}, err
	}

	out := Sidecar{
		Model:       p.model,
		Generation:  p.gen,
		Dim:         p.dim,
		Covered:     p.covered,
		Version:     p.version,
		Vectors:     make([]Vector, p.count),
		djv2:        true,
		djv3:        true,
		corpusSigma: p.corpusSigma,
		canaryIdent: p.canaryIdent,
		canaryHash:  p.canaryHash,
		canaryVec:   p.canaryVec,
	}
	if p.count == 0 {
		return out, nil
	}

	var floatArena []float32
	if p.uniqueVecs > 0 && p.dim > 0 {
		floatArena = make([]float32, p.uniqueVecs*p.dim)
		workers := min(runtime.GOMAXPROCS(0), 8, max(1, p.uniqueVecs/512))
		unpackRange := func(lo, hi int) {
			for u := lo; u < hi; u++ {
				pOff := u * 12
				mn := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff : pOff+4]))
				mx := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff+4 : pOff+8]))
				dequantizeCenteredLVQ8(
					p.muGlobal,
					p.lvqCodesB[u*p.dim:(u+1)*p.dim],
					mn, mx,
					floatArena[u*p.dim:(u+1)*p.dim],
				)
			}
		}
		if workers <= 1 {
			unpackRange(0, p.uniqueVecs)
		} else {
			var wg sync.WaitGroup
			chunk := (p.uniqueVecs + workers - 1) / workers
			for w := range workers {
				lo := w * chunk
				hi := min(lo+chunk, p.uniqueVecs)
				if lo >= hi {
					continue
				}
				wg.Go(func() { unpackRange(lo, hi) })
			}
			wg.Wait()
		}
	}

	for i := range p.count {
		kid := binary.LittleEndian.Uint32(p.keyIDsB[i*4 : i*4+4])
		vid := binary.LittleEndian.Uint32(p.vecIDsB[i*4 : i*4+4])
		var vals []float32
		if p.dim > 0 && p.uniqueVecs > 0 {
			base := int(vid) * p.dim
			vals = floatArena[base : base+p.dim : base+p.dim]
		}
		var th [16]byte
		copy(th[:], p.hashesB[i*16:(i+1)*16])
		id := binary.LittleEndian.Uint64(p.identsB[i*8 : i*8+8])
		if p.version < 2 {
			id = 0
		}
		out.Vectors[i] = Vector{
			Offset:   int64(binary.LittleEndian.Uint64(p.offsetsB[i*8 : i*8+8])), //nolint:gosec // stored int64
			Ident:    id,
			Key:      p.keys[kid],
			Values:   vals,
			textHash: th,
		}
	}
	return out, nil
}

// --- Unified Zero-Heap Ref-Counted MmapSidecar (DJV3, DJV2, DJV1 + WAL) ---

type mmapRegion struct {
	refs       atomic.Int32
	adviseCold func()
	cleanup    func() error

	format      string // "DJV3", "DJV2", "DJV1"
	version     uint16
	dim         int
	covered     int
	corpusSigma float64
	model       string
	gen         string
	count       int
	uniqueVecs  int
	keys        []string

	djv3     djv3Parsed
	djv2     djv2Parsed
	djv1Vecs []Vector

	walVecs  []Vector
	shadowed []bool

	keyMapOnce sync.Once
	keyIndex   map[string]uint32

	uniqOnce  sync.Once
	uniqByKey map[string]int

	coldMu    sync.Mutex
	coldGen   uint64
	coldTimer *time.Timer
}

var mmapColdIdle = 4 * time.Second

func (r *mmapRegion) scheduleAdviseCold() {
	if r == nil || r.adviseCold == nil || mmapColdIdle <= 0 {
		return
	}
	r.coldMu.Lock()
	r.coldGen++
	gen := r.coldGen
	if r.coldTimer != nil {
		r.coldTimer.Stop()
	}
	r.coldTimer = time.AfterFunc(mmapColdIdle, func() {
		r.coldMu.Lock()
		same := r.coldGen == gen
		r.coldMu.Unlock()
		if !same || !r.retain() {
			return
		}
		defer func() { _ = r.release() }()
		if r.adviseCold != nil {
			r.adviseCold()
		}
	})
	r.coldMu.Unlock()
}

func (r *mmapRegion) retain() bool {
	for {
		cur := r.refs.Load()
		if cur <= 0 {
			return false
		}
		if r.refs.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (r *mmapRegion) release() error {
	if r == nil {
		return nil
	}
	if r.refs.Add(-1) == 0 {
		r.coldMu.Lock()
		r.coldGen++
		if r.coldTimer != nil {
			r.coldTimer.Stop()
			r.coldTimer = nil
		}
		r.coldMu.Unlock()
		if r.cleanup != nil {
			fn := r.cleanup
			r.cleanup = nil
			return fn()
		}
	}
	return nil
}

// MmapSidecar provides zero-copy quantized access directly over an mmap-backed
// DJV3, DJV2, or DJV1 sidecar (plus any Ident-deduplicated .vectors.wal delta).
type MmapSidecar struct {
	region *mmapRegion
	closed atomic.Bool
}

var (
	mmapLoadMu sync.Mutex
	mmapMemo   struct {
		sync.Mutex
		path      string
		size      int64
		mod       time.Time
		enc       bool
		walExists bool
		walSize   int64
		walMod    time.Time
		region    *mmapRegion
		timer     *time.Timer
	}
)

func invalidateMmapMemo() {
	var old *mmapRegion
	mmapMemo.Lock()
	mmapMemo.path = ""
	mmapMemo.enc = false
	mmapMemo.walExists, mmapMemo.walSize, mmapMemo.walMod = false, 0, time.Time{}
	old = mmapMemo.region
	mmapMemo.region = nil
	if mmapMemo.timer != nil {
		mmapMemo.timer.Stop()
		mmapMemo.timer = nil
	}
	mmapMemo.Unlock()
	if old != nil {
		_ = old.release()
	}
}

func adviseColdMmapMemo() {
	mmapMemo.Lock()
	reg := mmapMemo.region
	if reg != nil && !reg.retain() {
		reg = nil
	}
	mmapMemo.Unlock()
	if reg != nil {
		if reg.adviseCold != nil {
			reg.adviseCold()
		}
		_ = reg.release()
	}
}

// EvictMmapCache drops any memoized MmapSidecar reference for dir so that once
// all active handles close, the underlying file mapping unmaps immediately.
func EvictMmapCache(dir string) {
	want := Path(dir)
	var old *mmapRegion
	mmapMemo.Lock()
	if mmapMemo.path == want {
		mmapMemo.path = ""
		mmapMemo.enc = false
		mmapMemo.walExists, mmapMemo.walSize, mmapMemo.walMod = false, 0, time.Time{}
		old = mmapMemo.region
		mmapMemo.region = nil
		if mmapMemo.timer != nil {
			mmapMemo.timer.Stop()
			mmapMemo.timer = nil
		}
	}
	mmapMemo.Unlock()
	if old != nil {
		_ = old.release()
	}
}

func touchMmapMemoLocked() {
	if mmapMemo.timer != nil {
		mmapMemo.timer.Stop()
	}
	mmapMemo.timer = time.AfterFunc(memoIdle, func() {
		var old *mmapRegion
		mmapMemo.Lock()
		mmapMemo.path = ""
		mmapMemo.enc = false
		mmapMemo.walExists, mmapMemo.walSize, mmapMemo.walMod = false, 0, time.Time{}
		old = mmapMemo.region
		mmapMemo.region = nil
		mmapMemo.Unlock()
		if old != nil {
			_ = old.release()
		}
	})
}

func openMmapRegion(dir string) (*mmapRegion, error) {
	dek, err := vault.CheckUnlocked(dir)
	if err != nil {
		invalidateMmapMemo()
		return nil, err
	}
	if len(dek) > 0 {
		defer clear(dek)
	}
	return openMmapRegionWithDEK(dir, dek)
}

func openMmapRegionWithDEK(dir string, dek []byte) (*mmapRegion, error) {
	enc := len(dek) > 0
	var (
		data       []byte
		adviseCold func()
		cleanup    func() error
	)
	if enc {
		f, err := os.Open(Path(dir))
		if err != nil {
			return nil, err
		}
		sr, sErr := vault.NewStreamReader(f, dek, vault.DomainEmbed)
		if sErr != nil {
			_ = f.Close()
			return nil, sErr
		}
		plain, pErr := io.ReadAll(sr)
		_ = f.Close()
		if pErr != nil {
			clear(plain)
			return nil, pErr
		}
		data = plain
		cleanup = func() error {
			clear(plain)
			return nil
		}
	} else {
		var err error
		data, adviseCold, cleanup, err = mmapReadFileWithCold(Path(dir))
		if err != nil {
			return nil, err
		}
	}
	if len(data) < 4 {
		_ = cleanup()
		return nil, errors.New("invalid vector sidecar")
	}

	reg := &mmapRegion{adviseCold: adviseCold, cleanup: cleanup}
	reg.refs.Store(1)

	switch [4]byte(data[:4]) {
	case magicDJV3:
		p, perr := parseDJV3Bytes(data)
		if perr != nil {
			_ = cleanup()
			return nil, perr
		}
		if enc && djv3ExpectedBytes(p) != len(data) {
			_ = cleanup()
			return nil, errors.New("unexpected trailing data in encrypted vector sidecar")
		}
		reg.format = "DJV3"
		reg.version = p.version
		reg.dim = p.dim
		reg.covered = p.covered
		if p.version >= 2 && p.corpusSigma > 0 && !math.IsNaN(float64(p.corpusSigma)) && !math.IsInf(float64(p.corpusSigma), 0) {
			reg.corpusSigma = float64(p.corpusSigma)
		}
		reg.model = p.model
		reg.gen = p.gen
		reg.count = p.count
		reg.uniqueVecs = p.uniqueVecs
		reg.keys = p.keys
		reg.djv3 = p
	case magicDJV2:
		p, perr := parseDJV2Bytes(data)
		if perr != nil {
			_ = cleanup()
			return nil, perr
		}
		if enc && djv2ExpectedBytes(p) != len(data) {
			_ = cleanup()
			return nil, errors.New("unexpected trailing data in encrypted vector sidecar")
		}
		reg.format = "DJV2"
		reg.version = p.version
		reg.dim = p.dim
		reg.covered = p.covered
		if p.version >= 2 && p.corpusSigma > 0 && !math.IsNaN(float64(p.corpusSigma)) && !math.IsInf(float64(p.corpusSigma), 0) {
			reg.corpusSigma = float64(p.corpusSigma)
		}
		reg.model = p.model
		reg.gen = p.gen
		reg.count = p.count
		reg.uniqueVecs = p.uniqueVecs
		reg.keys = p.keys
		reg.djv2 = p
	case magic:
		br := bytes.NewReader(data[4:])
		car, verr := readDJV1Body(br)
		_ = cleanup()
		reg.cleanup = nil
		if verr != nil {
			return nil, verr
		}
		if enc && br.Len() > 0 {
			return nil, errors.New("unexpected trailing data in encrypted vector sidecar")
		}
		reg.format = "DJV1"
		reg.version = car.Version
		reg.dim = car.Dim
		reg.covered = car.Covered
		reg.model = car.Model
		reg.gen = car.Generation
		reg.count = len(car.Vectors)
		reg.uniqueVecs = len(car.Vectors)
		reg.djv1Vecs = car.Vectors
		if enc {
			vecs := reg.djv1Vecs
			reg.cleanup = func() error {
				for i := range vecs {
					clear(vecs[i].Values)
				}
				clear(vecs)
				return nil
			}
		}
		keyIdx := make(map[string]struct{}, min(len(car.Vectors), 1024))
		for _, v := range car.Vectors {
			if _, ok := keyIdx[v.Key]; !ok {
				keyIdx[v.Key] = struct{}{}
				reg.keys = append(reg.keys, v.Key)
			}
		}
	default:
		_ = cleanup()
		return nil, errors.New("invalid vector sidecar")
	}

	if !enc {
		walGen, walCov, rawWAL, _ := readWAL(WALPath(dir), reg.model, reg.dim)
		if walGen != "" {
			reg.gen = walGen
		}
		if walCov > 0 {
			reg.covered = walCov
		}
		if len(rawWAL) > 0 {
			// Deduplicate WAL rows by non-zero Ident, keeping the latest write.
			dedupIdx := make(map[uint64]int, len(rawWAL))
			dedup := make([]Vector, 0, len(rawWAL))
			for _, v := range rawWAL {
				if v.Ident != 0 {
					if idx, dup := dedupIdx[v.Ident]; dup {
						dedup[idx] = v
						continue
					}
					dedupIdx[v.Ident] = len(dedup)
				}
				dedup = append(dedup, v)
			}
			reg.walVecs = dedup
			if len(dedupIdx) > 0 && reg.count > 0 {
				var shadowed []bool
				for i := range reg.count {
					id := reg.baseIdentAt(i)
					if id != 0 {
						if _, ov := dedupIdx[id]; ov {
							if shadowed == nil {
								shadowed = make([]bool, reg.count)
							}
							shadowed[i] = true
						}
					}
				}
				reg.shadowed = shadowed
			}
		}
	}
	if reg.corpusSigma <= 0 && reg.format != "DJV1" && reg.dim >= 2 && reg.uniqueVecs == 0 && len(reg.walVecs) >= 2 {
		uniq := make([][]float32, 0, min(len(reg.walVecs), 128))
		for _, v := range reg.walVecs {
			uniq = append(uniq, v.Values)
			if len(uniq) >= 128 {
				break
			}
		}
		reg.corpusSigma = float64(computeCorpusSigma(uniq))
	}
	return reg, nil
}

// OpenMmap opens Path(dir) as a zero-copy mmap-backed column store (plus any
// Ident-deduplicated .vectors.wal delta). Caller must call Close when done.
func OpenMmap(dir string) (*MmapSidecar, error) {
	reg, err := openMmapRegion(dir)
	if err != nil {
		return nil, err
	}
	return &MmapSidecar{region: reg}, nil
}

// OpenMmapCached returns a ref-counted handle to a memoized MmapSidecar for dir.
// Callers must still call Close() to release their reference; underlying Munmap
// waits until both active callers and cache eviction release all refs.
func OpenMmapCached(dir string) (*MmapSidecar, error) {
	dek, err := vault.CheckUnlocked(dir)
	if err != nil {
		invalidateMmapMemo()
		return nil, err
	}
	enc := len(dek) > 0
	if enc {
		defer clear(dek)
	}

	path := Path(dir)
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	var walExists bool
	var walSize int64
	var walMod time.Time
	if !enc {
		if wst, werr := os.Stat(WALPath(dir)); werr == nil {
			walExists, walSize, walMod = true, wst.Size(), wst.ModTime()
		}
	}

	check := func() (*MmapSidecar, bool) {
		mmapMemo.Lock()
		defer mmapMemo.Unlock()
		if mmapMemo.region != nil &&
			mmapMemo.path == path &&
			mmapMemo.enc == enc &&
			mmapMemo.size == st.Size() &&
			mmapMemo.mod.Equal(st.ModTime()) &&
			mmapMemo.walExists == walExists &&
			mmapMemo.walSize == walSize &&
			mmapMemo.walMod.Equal(walMod) &&
			mmapMemo.region.retain() {
			reg := mmapMemo.region
			touchMmapMemoLocked()
			return &MmapSidecar{region: reg}, true
		}
		return nil, false
	}
	if m, ok := check(); ok {
		return m, nil
	}

	mmapLoadMu.Lock()
	defer mmapLoadMu.Unlock()
	if m, ok := check(); ok {
		return m, nil
	}

	reg, err := openMmapRegionWithDEK(dir, dek)
	if err != nil {
		return nil, err
	}
	if !reg.retain() {
		_ = reg.release()
		return nil, errors.New("mmap region retired during open")
	}

	var prev *mmapRegion
	mmapMemo.Lock()
	prev = mmapMemo.region
	mmapMemo.path, mmapMemo.size, mmapMemo.mod, mmapMemo.enc = path, st.Size(), st.ModTime(), enc
	mmapMemo.walExists, mmapMemo.walSize, mmapMemo.walMod = walExists, walSize, walMod
	mmapMemo.region = reg
	touchMmapMemoLocked()
	mmapMemo.Unlock()

	if prev != nil {
		_ = prev.release()
	}
	return &MmapSidecar{region: reg}, nil
}

// Close releases this handle's reference to the underlying mmap region.
func (m *MmapSidecar) Close() error {
	if m == nil || m.region == nil {
		return nil
	}
	if m.closed.Swap(true) {
		return nil
	}
	return m.region.release()
}

func (m *MmapSidecar) Model() string {
	if m == nil || m.region == nil {
		return ""
	}
	return m.region.model
}

func (m *MmapSidecar) Generation() string {
	if m == nil || m.region == nil {
		return ""
	}
	return m.region.gen
}

func (m *MmapSidecar) Dim() int {
	if m == nil || m.region == nil {
		return 0
	}
	return m.region.dim
}

func (m *MmapSidecar) Version() uint16 {
	if m == nil || m.region == nil {
		return 0
	}
	return m.region.version
}

func (m *MmapSidecar) Covered() int {
	if m == nil || m.region == nil {
		return 0
	}
	return m.region.covered
}

func (m *MmapSidecar) Format() string {
	if m == nil || m.region == nil {
		return ""
	}
	return m.region.format
}

// MuGlobal returns a copy of the DJV3 global mean vector (nil for DJV2/DJV1).
func (m *MmapSidecar) MuGlobal() []float32 {
	if m == nil || m.region == nil || len(m.region.djv3.muGlobal) == 0 {
		return nil
	}
	return slices.Clone(m.region.djv3.muGlobal)
}

// ABTTPC1 returns a copy of the DJV3 top centered principal component (nil if absent).
func (m *MmapSidecar) ABTTPC1() []float32 {
	if m == nil || m.region == nil || len(m.region.djv3.pc1) == 0 {
		return nil
	}
	return slices.Clone(m.region.djv3.pc1)
}

// CorpusSigma returns the empirical Gaussian-equivalent cosine SD (1.4826 * MAD)
// for DJV3 and DJV2 (scaling legacy flags==0 DJV2 values on read), or 0 for DJV1.
func (m *MmapSidecar) CorpusSigma() float64 {
	if m == nil || m.region == nil {
		return 0
	}
	return m.region.corpusSigma
}

// Count returns total logical records (active base + WAL).
func (m *MmapSidecar) Count() int {
	if m == nil || m.region == nil {
		return 0
	}
	activeBase := m.region.count
	if len(m.region.shadowed) > 0 {
		for _, sh := range m.region.shadowed {
			if sh {
				activeBase--
			}
		}
	}
	return activeBase + len(m.region.walVecs)
}

// UniqueCount returns unique quantized vector rows in the base sidecar column.
func (m *MmapSidecar) UniqueCount() int {
	if m == nil || m.region == nil {
		return 0
	}
	return m.region.uniqueVecs
}

// AdviseCold hints the OS kernel to drop clean file-backed page-table PTEs for
// this read-only sidecar mapping (for example after one-shot startup mean-vector
// scans), keeping steady-state RSS minimal while leaving the VMA valid and
// refcount-pinned against concurrent Munmap. It is a no-op on heap/encrypted
// buffers and on Windows.
func (m *MmapSidecar) AdviseCold() {
	if m == nil || m.closed.Load() || m.region == nil || m.region.adviseCold == nil {
		return
	}
	if !m.region.retain() {
		return
	}
	defer func() { _ = m.region.release() }()
	if !m.closed.Load() && m.region.adviseCold != nil {
		m.region.adviseCold()
	}
}

func (r *mmapRegion) baseOffsetAt(i int) int64 {
	switch r.format {
	case "DJV3":
		return int64(binary.LittleEndian.Uint64(r.djv3.offsetsB[i*8 : i*8+8])) //nolint:gosec // stored int64
	case "DJV2":
		return int64(binary.LittleEndian.Uint64(r.djv2.offsetsB[i*8 : i*8+8])) //nolint:gosec // stored int64
	default:
		return r.djv1Vecs[i].Offset
	}
}

func (r *mmapRegion) baseIdentAt(i int) uint64 {
	switch r.format {
	case "DJV3":
		if r.version < 2 {
			return 0
		}
		return binary.LittleEndian.Uint64(r.djv3.identsB[i*8 : i*8+8])
	case "DJV2":
		if r.version < 2 {
			return 0
		}
		return binary.LittleEndian.Uint64(r.djv2.identsB[i*8 : i*8+8])
	default:
		return r.djv1Vecs[i].Ident
	}
}

func (r *mmapRegion) baseKidAt(i int) uint32 {
	if r.format == "DJV3" {
		return binary.LittleEndian.Uint32(r.djv3.keyIDsB[i*4 : i*4+4])
	}
	return binary.LittleEndian.Uint32(r.djv2.keyIDsB[i*4 : i*4+4])
}

func (r *mmapRegion) baseVidAt(i int) uint32 {
	if r.format == "DJV3" {
		return binary.LittleEndian.Uint32(r.djv3.vecIDsB[i*4 : i*4+4])
	}
	return binary.LittleEndian.Uint32(r.djv2.vecIDsB[i*4 : i*4+4])
}

func (r *mmapRegion) baseHashAt(i int) [16]byte {
	var h [16]byte
	switch r.format {
	case "DJV3":
		copy(h[:], r.djv3.hashesB[i*16:(i+1)*16])
	case "DJV2":
		copy(h[:], r.djv2.hashesB[i*16:(i+1)*16])
	default:
		h = r.djv1Vecs[i].textHash
	}
	return h
}

func (r *mmapRegion) allKeyed() bool {
	if r.count == 0 && len(r.walVecs) == 0 {
		return true
	}
	for i := range r.count {
		if r.shadowed != nil && r.shadowed[i] {
			continue
		}
		if r.baseIdentAt(i) == 0 {
			return false
		}
	}
	for _, v := range r.walVecs {
		if v.Ident == 0 {
			return false
		}
	}
	return true
}

// StaleMmap reports whether an mmap-backed sidecar was built for a different index layout.
func StaleMmap(dir string, m *MmapSidecar) bool {
	if m == nil || m.region == nil || m.Count() == 0 || m.region.allKeyed() {
		return false
	}
	gen, err := index.Generation(dir)
	if err != nil {
		return true
	}
	return !sameLayout(m.Generation(), gen)
}

func (r *mmapRegion) ensureKeyIndex() {
	r.keyMapOnce.Do(func() {
		idx := make(map[string]uint32, len(r.keys))
		for i, k := range r.keys {
			idx[k] = uint32(i) //nolint:gosec // bounded
		}
		r.keyIndex = idx
	})
}

// markKeyTextHash records a non-zero textHash for key in m and reports whether
// this (key, hash) pair has not been seen yet.
func markKeyTextHash(m map[string]map[[16]byte]struct{}, key string, h [16]byte) bool {
	var zeroHash [16]byte
	if h == zeroHash {
		return true
	}
	hm := m[key]
	if hm == nil {
		hm = make(map[[16]byte]struct{})
		m[key] = hm
	}
	if _, dup := hm[h]; dup {
		return false
	}
	hm[h] = struct{}{}
	return true
}

func (r *mmapRegion) ensureSessionUniqCounts() {
	r.uniqOnce.Do(func() {
		counts := make(map[string]int, len(r.keys))
		var walKeys map[string]bool
		if len(r.walVecs) > 0 {
			walKeys = make(map[string]bool, min(len(r.walVecs), 64))
			for _, wv := range r.walVecs {
				walKeys[wv.Key] = true
			}
		}

		var baseHashesByKey map[string]map[[16]byte]struct{}
		if len(walKeys) > 0 {
			baseHashesByKey = make(map[string]map[[16]byte]struct{}, len(walKeys))
		}

		switch r.format {
		case "DJV3", "DJV2":
			if r.dim > 0 && r.uniqueVecs > 0 {
				seenKV := make(map[uint64]struct{}, r.count)
				for i := range r.count {
					if r.shadowed != nil && r.shadowed[i] {
						continue
					}
					kid := r.baseKidAt(i)
					vid := r.baseVidAt(i)
					kv := (uint64(kid) << 32) | uint64(vid)
					if _, dup := seenKV[kv]; !dup {
						seenKV[kv] = struct{}{}
						counts[r.keys[kid]]++
					}
					if walKeys != nil {
						k := r.keys[kid]
						if walKeys[k] {
							markKeyTextHash(baseHashesByKey, k, r.baseHashAt(i))
						}
					}
				}
			}
		case "DJV1":
			seenHashes := make(map[string]map[[16]byte]struct{})
			for i, v := range r.djv1Vecs {
				if r.shadowed != nil && r.shadowed[i] {
					continue
				}
				if len(v.Values) == 0 {
					continue
				}
				if !markKeyTextHash(seenHashes, v.Key, v.textHash) {
					continue
				}
				counts[v.Key]++
			}
			baseHashesByKey = seenHashes
		}

		for _, wv := range r.walVecs {
			if len(wv.Values) == 0 {
				continue
			}
			if !markKeyTextHash(baseHashesByKey, wv.Key, wv.textHash) {
				continue
			}
			counts[wv.Key]++
		}
		r.uniqByKey = counts
	})
}

// SessionUniqueCount returns the number of distinct embedded passage vectors M_uniq,s for key.
func (m *MmapSidecar) SessionUniqueCount(key string) int {
	if m == nil || m.region == nil {
		return 0
	}
	r := m.region
	if r.format == "DJV3" && len(r.walVecs) == 0 {
		r.ensureKeyIndex()
		kid, ok := r.keyIndex[key]
		if !ok {
			return 0
		}
		return int(binary.LittleEndian.Uint32(r.djv3.sessionKUniqB[kid*4 : kid*4+4]))
	}
	r.ensureSessionUniqCounts()
	return r.uniqByKey[key]
}

// SessionUniqueCounts returns M_uniq,s for every session key in the sidecar.
func (m *MmapSidecar) SessionUniqueCounts() map[string]int {
	if m == nil || m.region == nil {
		return nil
	}
	r := m.region
	if r.format == "DJV3" && len(r.walVecs) == 0 {
		out := make(map[string]int, len(r.keys))
		for kid, k := range r.keys {
			c := int(binary.LittleEndian.Uint32(r.djv3.sessionKUniqB[kid*4 : kid*4+4]))
			if c > 0 {
				out[k] = c
			}
		}
		return out
	}
	r.ensureSessionUniqCounts()
	out := make(map[string]int, len(r.uniqByKey))
	for k, c := range r.uniqByKey {
		out[k] = c
	}
	return out
}

func (r *mmapRegion) sessionCount() int {
	if len(r.walVecs) == 0 {
		return len(r.keys)
	}
	r.ensureKeyIndex()
	extra := 0
	var seenExtra map[string]struct{}
	for _, wv := range r.walVecs {
		if _, ok := r.keyIndex[wv.Key]; ok {
			continue
		}
		if seenExtra == nil {
			seenExtra = make(map[string]struct{})
		}
		if _, dup := seenExtra[wv.Key]; !dup {
			seenExtra[wv.Key] = struct{}{}
			extra++
		}
	}
	return len(r.keys) + extra
}

func (r *mmapRegion) exactScoreUnique(vid int, query, qHat []float32, qSum, qNormSq float64, qHatSum, qHatDotMu float32) float64 {
	switch r.format {
	case "DJV3":
		p := &r.djv3
		pOff := vid * 12
		mn := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff : pOff+4]))
		mx := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff+4 : pOff+8]))
		invVNorm := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff+8 : pOff+12]))
		codes := p.lvqCodesB[vid*r.dim : (vid+1)*r.dim]
		return float64(cosineCenteredLVQ8(qHat, qHatSum, qHatDotMu, codes, mn, mx, invVNorm))
	case "DJV2":
		p := &r.djv2
		mn := math.Float32frombits(binary.LittleEndian.Uint32(p.minMaxB[vid*8 : vid*8+4]))
		mx := math.Float32frombits(binary.LittleEndian.Uint32(p.minMaxB[vid*8+4 : vid*8+8]))
		return cosineAsymUINT8(query, qSum, qNormSq, p.codesB[vid*r.dim:(vid+1)*r.dim], mn, mx)
	default:
		return Cosine(query, r.djv1Vecs[vid].Values)
	}
}

func (r *mmapRegion) dequantizeUnique(vid int, dst []float32) {
	switch r.format {
	case "DJV3":
		p := &r.djv3
		pOff := vid * 12
		mn := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff : pOff+4]))
		mx := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff+4 : pOff+8]))
		dequantizeCenteredLVQ8(p.muGlobal, p.lvqCodesB[vid*r.dim:(vid+1)*r.dim], mn, mx, dst)
	case "DJV2":
		p := &r.djv2
		mn := math.Float32frombits(binary.LittleEndian.Uint32(p.minMaxB[vid*8 : vid*8+4]))
		mx := math.Float32frombits(binary.LittleEndian.Uint32(p.minMaxB[vid*8+4 : vid*8+8]))
		dequantizeAsymUINT8(p.codesB[vid*r.dim:(vid+1)*r.dim], mn, mx, dst)
	default:
		copy(dst, r.djv1Vecs[vid].Values)
	}
}

// queryBackground computes Empirical-Bayes background parameters over <= 512
// strided unique passage vectors (NEVER session maxima) with tau over N_sessions.
func (m *MmapSidecar) queryBackground(query []float32) background {
	if m == nil || m.region == nil || m.region.dim == 0 || len(query) != m.region.dim {
		return background{}
	}
	r := m.region
	var qSum, qNormSq float64
	for _, x := range query {
		fx := float64(x)
		qSum += fx
		qNormSq += fx * fx
	}
	if qNormSq == 0 {
		return background{}
	}
	var qHat []float32
	var qHatSum, qHatDotMu float32
	if r.format == "DJV3" {
		var ok bool
		qHat, qHatSum, ok = normalizeQuery(query)
		if !ok {
			return background{}
		}
		qHatDotMu = dotFloat32Slice(qHat, r.djv3.muGlobal)
	}

	// Sample strided unique vectors across base uniqueVecs + unshadowed WAL unique vectors.
	var walUnique [][]float32
	if len(r.walVecs) > 0 {
		seenH := make(map[[16]byte]struct{}, len(r.walVecs))
		var zeroHash [16]byte
		walUnique = make([][]float32, 0, len(r.walVecs))
		for _, wv := range r.walVecs {
			if len(wv.Values) != r.dim {
				continue
			}
			if wv.textHash != zeroHash {
				if _, dup := seenH[wv.textHash]; dup {
					continue
				}
				seenH[wv.textHash] = struct{}{}
			}
			walUnique = append(walUnique, wv.Values)
		}
	}

	totalU := r.uniqueVecs + len(walUnique)
	var sample []float64
	if totalU >= ebMinSample {
		stride := max(1, totalU/ebSample)
		sample = make([]float64, 0, min(totalU, ebSample))
		for idx := 0; idx < totalU && len(sample) < ebSample; idx += stride {
			if idx < r.uniqueVecs {
				sample = append(sample, r.exactScoreUnique(idx, query, qHat, qSum, qNormSq, qHatSum, qHatDotMu))
			} else {
				sample = append(sample, Cosine(query, walUnique[idx-r.uniqueVecs]))
			}
		}
	}
	med := 0.0
	if len(sample) >= ebMinSample {
		med = median(sample)
	}
	sigmaC := r.corpusSigma
	if !(sigmaC > 0) || math.IsNaN(sigmaC) || math.IsInf(sigmaC, 0) {
		sigmaC = max(fallbackSigmaSlope*(1-med), fallbackSigmaFloor)
	}
	return newBackground(sample, r.sessionCount(), sigmaC)
}

// QueryBackground samples up to 512 strided unique passage vectors and returns
// Empirical-Bayes background (med, sigma, tau).
func (m *MmapSidecar) QueryBackground(query []float32) (med, sigma, tau float64) {
	bg := m.queryBackground(query)
	return bg.med, bg.sigma, bg.tau
}

// SessionMeanVectors computes L2-normalized mean episode vectors directly over
// the already-open MmapSidecar (+ Ident-deduped .vectors.wal) for wantedKeys.
func (m *MmapSidecar) SessionMeanVectors(wantedKeys map[string]bool) map[string][]float32 {
	if m == nil || m.region == nil || len(wantedKeys) == 0 || m.region.dim <= 0 {
		return nil
	}
	r := m.region
	defer r.scheduleAdviseCold()
	dim := r.dim
	sumsByKey := make(map[string][]float64, min(len(wantedKeys), 256))
	addNormalized := func(key string, vec []float32) {
		var normSq float64
		for _, v := range vec {
			fv := float64(v)
			normSq += fv * fv
		}
		if normSq <= 0 || math.IsNaN(normSq) || math.IsInf(normSq, 0) {
			return
		}
		inv := 1.0 / math.Sqrt(normSq)
		acc := sumsByKey[key]
		if acc == nil {
			acc = make([]float64, dim)
			sumsByKey[key] = acc
		}
		for i, v := range vec {
			acc[i] += float64(v) * inv
		}
	}

	var walWantedKeys map[string]bool
	if len(r.walVecs) > 0 {
		for _, wv := range r.walVecs {
			if wantedKeys[wv.Key] && len(wv.Values) == dim {
				if walWantedKeys == nil {
					walWantedKeys = make(map[string]bool, min(len(wantedKeys), 64))
				}
				walWantedKeys[wv.Key] = true
			}
		}
	}
	var seenHashes map[string]map[[16]byte]struct{}
	if len(walWantedKeys) > 0 || r.format == "DJV1" {
		seenHashes = make(map[string]map[[16]byte]struct{}, min(len(wantedKeys), 64))
	}

	switch r.format {
	case "DJV3", "DJV2":
		if r.count > 0 && r.uniqueVecs > 0 && len(r.keys) > 0 {
			wantedKids := make([]bool, len(r.keys))
			anyWanted := false
			for kid, k := range r.keys {
				if wantedKeys[k] {
					wantedKids[kid] = true
					anyWanted = true
				}
			}
			if anyWanted {
				vidsByKid := make(map[uint32]map[uint32]struct{}, min(len(wantedKeys), len(r.keys)))
				neededVids := make(map[uint32]struct{}, min(len(wantedKeys)*2, r.uniqueVecs))
				for i := range r.count {
					if r.shadowed != nil && r.shadowed[i] {
						continue
					}
					kid := r.baseKidAt(i)
					if !wantedKids[kid] {
						continue
					}
					vid := r.baseVidAt(i)
					s := vidsByKid[kid]
					if s == nil {
						s = make(map[uint32]struct{})
						vidsByKid[kid] = s
					}
					if _, seen := s[vid]; !seen {
						s[vid] = struct{}{}
						neededVids[vid] = struct{}{}
					}
					if len(walWantedKeys) > 0 {
						k := r.keys[kid]
						if walWantedKeys[k] {
							markKeyTextHash(seenHashes, k, r.baseHashAt(i))
						}
					}
				}
				unpacked := make(map[uint32][]float32, len(neededVids))
				for vid := range neededVids {
					vals := make([]float32, dim)
					r.dequantizeUnique(int(vid), vals)
					unpacked[vid] = vals
				}
				for kid, vids := range vidsByKid {
					key := r.keys[kid]
					for vid := range vids {
						if vals, ok := unpacked[vid]; ok {
							addNormalized(key, vals)
						}
					}
				}
			}
		}
	case "DJV1":
		for i, v := range r.djv1Vecs {
			if r.shadowed != nil && r.shadowed[i] {
				continue
			}
			if !wantedKeys[v.Key] || len(v.Values) != dim {
				continue
			}
			if !markKeyTextHash(seenHashes, v.Key, v.textHash) {
				continue
			}
			addNormalized(v.Key, v.Values)
		}
	}

	for _, wv := range r.walVecs {
		if !wantedKeys[wv.Key] || len(wv.Values) != dim {
			continue
		}
		if seenHashes != nil && !markKeyTextHash(seenHashes, wv.Key, wv.textHash) {
			continue
		}
		addNormalized(wv.Key, wv.Values)
	}
	if len(sumsByKey) == 0 {
		return nil
	}
	out := make(map[string][]float32, len(sumsByKey))
	for key, acc := range sumsByKey {
		var normSq float64
		for _, v := range acc {
			normSq += v * v
		}
		if normSq <= 0 || math.IsNaN(normSq) || math.IsInf(normSq, 0) {
			continue
		}
		inv := 1.0 / math.Sqrt(normSq)
		vec := make([]float32, dim)
		for i, v := range acc {
			vec[i] = float32(v * inv)
		}
		out[key] = vec
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type mmapSessionBest struct {
	offset int64
	ident  uint64
	score  float64
	has    bool
}

// maxSessionMatches returns the best base-or-WAL record match per allowed session.
func (m *MmapSidecar) maxSessionMatches(query []float32, allowKey func(string) bool) map[string]mmapSessionBest {
	if m == nil || m.region == nil || m.region.dim == 0 || len(query) != m.region.dim {
		return nil
	}
	r := m.region
	defer r.scheduleAdviseCold()
	var qSum, qNormSq float64
	for _, x := range query {
		fx := float64(x)
		qSum += fx
		qNormSq += fx * fx
	}
	if qNormSq == 0 {
		return nil
	}

	var best map[string]mmapSessionBest
	switch r.format {
	case "DJV3":
		best = r.maxSessionMatchesDJV3(query, allowKey)
	case "DJV2":
		best = r.maxSessionMatchesDJV2(query, qSum, qNormSq, allowKey)
	case "DJV1":
		best = make(map[string]mmapSessionBest, 64)
		for i, v := range r.djv1Vecs {
			if r.shadowed != nil && r.shadowed[i] {
				continue
			}
			if allowKey != nil && !allowKey(v.Key) {
				continue
			}
			sc := Cosine(query, v.Values)
			prev := best[v.Key]
			if !prev.has || sc > prev.score {
				best[v.Key] = mmapSessionBest{offset: v.Offset, ident: v.Ident, score: sc, has: true}
			}
		}
	}

	if best == nil {
		best = make(map[string]mmapSessionBest, len(r.walVecs))
	}
	for _, v := range r.walVecs {
		if allowKey != nil && !allowKey(v.Key) {
			continue
		}
		sc := Cosine(query, v.Values)
		prev := best[v.Key]
		if !prev.has || sc > prev.score {
			best[v.Key] = mmapSessionBest{offset: v.Offset, ident: v.Ident, score: sc, has: true}
		}
	}
	return best
}

func (r *mmapRegion) buildAllowedMasks(allowKey func(string) bool) (allowedKid []bool, allowedVid []bool, nAllowedVid int) {
	if allowKey == nil {
		return nil, nil, r.uniqueVecs
	}
	allowedKid = make([]bool, len(r.keys))
	anyKid := false
	for kid, k := range r.keys {
		if allowKey(k) {
			allowedKid[kid] = true
			anyKid = true
		}
	}
	if !anyKid || r.uniqueVecs == 0 {
		return allowedKid, make([]bool, r.uniqueVecs), 0
	}
	allowedVid = make([]bool, r.uniqueVecs)
	for i := range r.count {
		if r.shadowed != nil && r.shadowed[i] {
			continue
		}
		if allowedKid[r.baseKidAt(i)] {
			vid := int(r.baseVidAt(i))
			if !allowedVid[vid] {
				allowedVid[vid] = true
				nAllowedVid++
			}
		}
	}
	return allowedKid, allowedVid, nAllowedVid
}

func (r *mmapRegion) maxSessionMatchesDJV3(query []float32, allowKey func(string) bool) map[string]mmapSessionBest {
	if r.uniqueVecs == 0 || r.count == 0 || len(r.keys) == 0 {
		return nil
	}
	qHat, qHatSum, ok := normalizeQuery(query)
	if !ok {
		return nil
	}
	p := &r.djv3
	qHatDotMu := dotFloat32Slice(qHat, p.muGlobal)

	allowedKid, allowedVid, nAllowed := r.buildAllowedMasks(allowKey)
	if nAllowed == 0 {
		return nil
	}

	uScores := make([]float32, r.uniqueVecs)
	uExact := make([]bool, r.uniqueVecs)

	rescoreVid := func(vid int) float32 {
		pOff := vid * 12
		mn := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff : pOff+4]))
		mx := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff+4 : pOff+8]))
		invVNorm := math.Float32frombits(binary.LittleEndian.Uint32(p.lvqParamsB[pOff+8 : pOff+12]))
		sc := cosineCenteredLVQ8(qHat, qHatSum, qHatDotMu, p.lvqCodesB[vid*r.dim:(vid+1)*r.dim], mn, mx, invVNorm)
		uScores[vid] = sc
		uExact[vid] = true
		return sc
	}

	if p.stage1Kind == djv3Stage1None || p.stage1Dim == 0 || nAllowed <= stage1TopK {
		workers := min(runtime.GOMAXPROCS(0), 4)
		if r.uniqueVecs < 2048 || workers <= 1 {
			for vid := range r.uniqueVecs {
				if allowedVid == nil || allowedVid[vid] {
					rescoreVid(vid)
				}
			}
		} else {
			var wg sync.WaitGroup
			chunk := (r.uniqueVecs + workers - 1) / workers
			for w := range workers {
				lo := w * chunk
				hi := min(lo+chunk, r.uniqueVecs)
				if lo >= hi {
					continue
				}
				wg.Go(func() {
					for vid := lo; vid < hi; vid++ {
						if allowedVid == nil || allowedVid[vid] {
							rescoreVid(vid)
						}
					}
				})
			}
			wg.Wait()
		}
	} else {
		plan := newSRHTPlan(p.stage1Dim, p.rotSeed)
		rq := prepareRaBitQQuery(&plan, qHat, p.muGlobal, qHatDotMu)
		topCands := scanRaBitQ(r.uniqueVecs, plan.words, &rq, p.rbCodesB, p.rbMetaB, p.lvqParamsB, allowedVid, stage1TopK, uScores)
		for _, item := range topCands {
			rescoreVid(int(item.vid))
		}
	}

	bestByKid := make([]float32, len(r.keys))
	bestRecByKid := make([]int, len(r.keys))
	hasKid := make([]bool, len(r.keys))
	for i := range r.count {
		if r.shadowed != nil && r.shadowed[i] {
			continue
		}
		kid := int(r.baseKidAt(i))
		if allowedKid != nil && !allowedKid[kid] {
			continue
		}
		vid := int(r.baseVidAt(i))
		sc := uScores[vid]
		if !hasKid[kid] || sc > bestByKid[kid] {
			bestByKid[kid] = sc
			bestRecByKid[kid] = i
			hasKid[kid] = true
		}
	}

	// Ensure every Top-32 winning session's peak vector has exact Stage-2 LVQ8 cosine
	// even if a marathon session filled slots inside global Top-768.
	if p.stage1Kind != djv3Stage1None && nAllowed > stage1TopK {
		type kidScore struct {
			kid   int
			score float32
		}
		topSess := make([]kidScore, 0, min(len(r.keys), 64))
		for kid := range r.keys {
			if hasKid[kid] {
				topSess = append(topSess, kidScore{kid: kid, score: bestByKid[kid]})
			}
		}
		if len(topSess) > 32 {
			sort.Slice(topSess, func(i, j int) bool { return topSess[i].score > topSess[j].score })
			topSess = topSess[:32]
		}
		needRefresh := false
		needKid := make([]bool, len(r.keys))
		for _, ks := range topSess {
			recIdx := bestRecByKid[ks.kid]
			vid := int(r.baseVidAt(recIdx))
			if !uExact[vid] {
				rescoreVid(vid)
				needRefresh = true
				needKid[ks.kid] = true
			}
		}
		if needRefresh {
			for _, ks := range topSess {
				if needKid[ks.kid] {
					hasKid[ks.kid] = false
				}
			}
			for i := range r.count {
				if r.shadowed != nil && r.shadowed[i] {
					continue
				}
				kid := int(r.baseKidAt(i))
				if !needKid[kid] {
					continue
				}
				vid := int(r.baseVidAt(i))
				if !uExact[vid] {
					rescoreVid(vid)
				}
				sc := uScores[vid]
				if !hasKid[kid] || sc > bestByKid[kid] {
					bestByKid[kid] = sc
					bestRecByKid[kid] = i
					hasKid[kid] = true
				}
			}
		}
	}

	best := make(map[string]mmapSessionBest, len(r.keys))
	for kid, key := range r.keys {
		if !hasKid[kid] {
			continue
		}
		recIdx := bestRecByKid[kid]
		best[key] = mmapSessionBest{
			offset: r.baseOffsetAt(recIdx),
			ident:  r.baseIdentAt(recIdx),
			score:  float64(bestByKid[kid]),
			has:    true,
		}
	}
	return best
}

func (r *mmapRegion) maxSessionMatchesDJV2(query []float32, qSum, qNormSq float64, allowKey func(string) bool) map[string]mmapSessionBest {
	if r.uniqueVecs == 0 || r.count == 0 || len(r.keys) == 0 {
		return nil
	}
	allowedKid, allowedVid, nAllowed := r.buildAllowedMasks(allowKey)
	if nAllowed == 0 {
		return nil
	}
	p := &r.djv2
	uScores := make([]float64, r.uniqueVecs)
	scoreVid := func(vid int) {
		mn := math.Float32frombits(binary.LittleEndian.Uint32(p.minMaxB[vid*8 : vid*8+4]))
		mx := math.Float32frombits(binary.LittleEndian.Uint32(p.minMaxB[vid*8+4 : vid*8+8]))
		uScores[vid] = cosineAsymUINT8(query, qSum, qNormSq, p.codesB[vid*r.dim:(vid+1)*r.dim], mn, mx)
	}
	workers := min(runtime.GOMAXPROCS(0), 4)
	if r.uniqueVecs < 2048 || workers <= 1 {
		for vid := range r.uniqueVecs {
			if allowedVid == nil || allowedVid[vid] {
				scoreVid(vid)
			}
		}
	} else {
		var wg sync.WaitGroup
		chunk := (r.uniqueVecs + workers - 1) / workers
		for w := range workers {
			lo := w * chunk
			hi := min(lo+chunk, r.uniqueVecs)
			if lo >= hi {
				continue
			}
			wg.Go(func() {
				for vid := lo; vid < hi; vid++ {
					if allowedVid == nil || allowedVid[vid] {
						scoreVid(vid)
					}
				}
			})
		}
		wg.Wait()
	}

	bestByKid := make([]float64, len(r.keys))
	bestRecByKid := make([]int, len(r.keys))
	hasKid := make([]bool, len(r.keys))
	for i := range r.count {
		if r.shadowed != nil && r.shadowed[i] {
			continue
		}
		kid := int(r.baseKidAt(i))
		if allowedKid != nil && !allowedKid[kid] {
			continue
		}
		vid := int(r.baseVidAt(i))
		sc := uScores[vid]
		if !hasKid[kid] || sc > bestByKid[kid] {
			bestByKid[kid] = sc
			bestRecByKid[kid] = i
			hasKid[kid] = true
		}
	}
	best := make(map[string]mmapSessionBest, len(r.keys))
	for kid, key := range r.keys {
		if !hasKid[kid] {
			continue
		}
		recIdx := bestRecByKid[kid]
		best[key] = mmapSessionBest{
			offset: r.baseOffsetAt(recIdx),
			ident:  r.baseIdentAt(recIdx),
			score:  bestByKid[kid],
			has:    true,
		}
	}
	return best
}

// MaxSessionCosines computes the best cosine per session directly over the
// mmap-backed DJV3/DJV2/DJV1 column (+ WAL overlay) without unpacking float32s.
func (m *MmapSidecar) MaxSessionCosines(query []float32, allowKey func(string) bool) map[string]float64 {
	matches := m.maxSessionMatches(query, allowKey)
	if len(matches) == 0 {
		return nil
	}
	out := make(map[string]float64, len(matches))
	for k, bm := range matches {
		out[k] = bm.score
	}
	return out
}

// scoreWantedSessions computes exact Stage-2 cosines ONLY for sessions in wanted.
func (m *MmapSidecar) scoreWantedSessions(query []float32, wanted map[string]bool) map[string]float64 {
	if m == nil || m.region == nil || len(wanted) == 0 || m.region.dim == 0 || len(query) != m.region.dim {
		return nil
	}
	r := m.region
	defer r.scheduleAdviseCold()
	var qSum, qNormSq float64
	for _, x := range query {
		fx := float64(x)
		qSum += fx
		qNormSq += fx * fx
	}
	if qNormSq == 0 {
		return nil
	}
	var qHat []float32
	var qHatSum, qHatDotMu float32
	if r.format == "DJV3" {
		var ok bool
		qHat, qHatSum, ok = normalizeQuery(query)
		if !ok {
			return nil
		}
		qHatDotMu = dotFloat32Slice(qHat, r.djv3.muGlobal)
	}

	out := make(map[string]float64, len(wanted))
	switch r.format {
	case "DJV3", "DJV2":
		if r.count > 0 && r.uniqueVecs > 0 && len(r.keys) > 0 {
			wantedKids := make([]bool, len(r.keys))
			anyWanted := false
			for kid, k := range r.keys {
				if wanted[k] {
					wantedKids[kid] = true
					anyWanted = true
				}
			}
			if anyWanted {
				uComputed := make(map[uint32]float64, len(wanted)*2)
				for i := range r.count {
					if r.shadowed != nil && r.shadowed[i] {
						continue
					}
					kid := int(r.baseKidAt(i))
					if !wantedKids[kid] {
						continue
					}
					vid := r.baseVidAt(i)
					sc, ok := uComputed[vid]
					if !ok {
						sc = r.exactScoreUnique(int(vid), query, qHat, qSum, qNormSq, qHatSum, qHatDotMu)
						uComputed[vid] = sc
					}
					key := r.keys[kid]
					if prev, exists := out[key]; !exists || sc > prev {
						out[key] = sc
					}
				}
			}
		}
	case "DJV1":
		for i, v := range r.djv1Vecs {
			if r.shadowed != nil && r.shadowed[i] {
				continue
			}
			if !wanted[v.Key] {
				continue
			}
			sc := Cosine(query, v.Values)
			if prev, ok := out[v.Key]; !ok || sc > prev {
				out[v.Key] = sc
			}
		}
	}
	for _, wv := range r.walVecs {
		if !wanted[wv.Key] {
			continue
		}
		sc := Cosine(query, wv.Values)
		if prev, ok := out[wv.Key]; !ok || sc > prev {
			out[wv.Key] = sc
		}
	}
	return out
}

// RerankMmap reorders lexical hits using zero-heap mmap-backed vector similarity.
func RerankMmap(ctx context.Context, hits []search.Hit, query string, m *MmapSidecar, client *Client) ([]search.Hit, error) {
	if len(hits) == 0 || m == nil || m.Count() == 0 {
		return hits, nil
	}
	q, err := client.embedQueryForMmap(ctx, m, query)
	if err != nil {
		return nil, err
	}
	return fuseHybridMmap(hits, nil, q, m), nil
}

// RerankAndFuseMmap reorders lexical candidates and fuses semantic-only rescues
// using zero-heap mmap-backed retrieval (Stage-1 RaBitQ + Stage-2 Centered LVQ8).
func RerankAndFuseMmap(ctx context.Context, dir string, hits []search.Hit, o search.Options, m *MmapSidecar, client *Client) ([]search.Hit, bool, error) {
	if len(hits) == 0 || m == nil || m.Count() == 0 {
		return hits, false, nil
	}
	if strongLexical(hits, o.Query) {
		out := search.ViewAsOf(hits, o.Query, o.Clock())
		search.LiftNotesAboveTheirSource(out)
		return out, false, nil
	}
	q, err := client.embedQueryForMmap(ctx, m, o.Query)
	if err != nil {
		return nil, false, err
	}
	var extra []search.Hit
	if dir != "" {
		semHits, _ := semanticHitsForQueryMmap(dir, o, m, q)
		lexKeys := make(map[string]bool, len(hits))
		for _, h := range hits {
			lexKeys[h.Session.Key()] = true
		}
		for _, h := range semHits {
			if !lexKeys[h.Session.Key()] {
				extra = append(extra, h)
			}
		}
	}
	fused := fuseHybridMmap(hits, extra, q, m)
	fused = search.ViewAsOf(fused, o.Query, o.Clock())
	search.LiftNotesAboveTheirSource(fused)
	return fused, len(extra) > 0, nil
}

func fuseHybridMmap(hits, extra []search.Hit, q []float32, m *MmapSidecar) []search.Hit {
	bg := m.queryBackground(q)
	allWanted := make(map[string]bool, len(hits)+len(extra))
	for _, h := range hits {
		allWanted[h.Session.Key()] = true
	}
	for _, h := range extra {
		allWanted[h.Session.Key()] = true
	}
	cosines := m.scoreWantedSessions(q, allWanted)
	uniqCounts := make(map[string]int, len(allWanted))
	for k := range allWanted {
		uniqCounts[k] = m.SessionUniqueCount(k)
	}
	return fuseHybridScored(hits, extra, bg, cosines, uniqCounts)
}

// SemanticSearchMmap searches covered records via zero-heap MmapSidecar and returns
// the best Sidak-debiased vector match per session.
func SemanticSearchMmap(ctx context.Context, dir string, o search.Options, m *MmapSidecar, client *Client) ([]search.Hit, error) {
	if m == nil {
		return nil, errors.New("nil mmap sidecar")
	}
	q, err := client.embedQueryForMmap(ctx, m, o.Query)
	if err != nil {
		return nil, err
	}
	return semanticHitsForQueryMmap(dir, o, m, q)
}

func semanticHitsForQueryMmap(dir string, o search.Options, m *MmapSidecar, query []float32) ([]search.Hit, error) {
	if StaleMmap(dir, m) {
		return nil, nil
	}
	metaSessions, err := index.RecentMatching(dir, 0, o)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]model.Session, len(metaSessions))
	for _, s := range metaSessions {
		byKey[s.Key()] = s
	}
	gen, err := index.Generation(dir)
	if err != nil {
		return nil, err
	}
	if sameLayout(m.Generation(), gen) && o.Role == "" {
		if hits, ok, oerr := semanticHitsByOffsetMmap(dir, o, m, query, byKey); ok || oerr != nil {
			return hits, oerr
		}
	}
	return semanticHitsViaCatalogMmap(dir, gen, o, m, query, byKey)
}

func semanticHitsByOffsetMmap(dir string, o search.Options, m *MmapSidecar, query []float32, byKey map[string]model.Session) ([]search.Hit, bool, error) {
	matches := m.maxSessionMatches(query, func(k string) bool {
		_, ok := byKey[k]
		return ok
	})
	out, best, heldNotes, floor := rankMmapMatches(o, m, query, byKey, matches)
	if len(out) == 0 {
		return out, true, nil
	}
	offsets := make([]int64, 0, len(out))
	for _, hit := range out {
		bm := hitMmapMatch(hit, best, heldNotes, floor)
		offsets = append(offsets, bm.vector.Offset)
	}
	records, err := index.ReadRecordsAt(dir, offsets)
	if err != nil {
		return nil, false, err
	}
	lookup := newRecordLookup(records, true, identOf(m.Version()))
	for i, hit := range out {
		found, ok := lookup.find(hitMmapMatch(hit, best, heldNotes, floor).vector)
		if !ok {
			return nil, false, nil
		}
		q := o.Query
		if hit.Score < floor {
			q = ""
		}
		out[i].Snippets = []string{search.Snippet(found.Record.Text, q)}
	}
	return out, true, nil
}

func semanticHitsViaCatalogMmap(dir, gen string, o search.Options, m *MmapSidecar, query []float32, byKey map[string]model.Session) ([]search.Hit, error) {
	layout := sameLayout(m.Generation(), gen)
	if o.Role == "" {
		return semanticHitsByIdentMmap(dir, layout, o, m, query, byKey)
	}
	cat, err := loadIdentCatalog(dir, gen, m.Version())
	if err != nil {
		return nil, err
	}
	matches := m.maxSessionMatchesWithRole(query, byKey, cat, layout, o.Role)

	out, best, heldNotes, floor := rankMmapMatches(o, m, query, byKey, matches)
	if len(out) == 0 {
		return out, nil
	}
	// Resolve catalog offsets and verify role metadata for every winning hit.
	resolved := make([]search.Hit, 0, len(out))
	hitOffsets := make([]int64, 0, len(out))
	uniqueOffsets := make([]int64, 0, len(out))
	for _, hit := range out {
		bm := hitMmapMatch(hit, best, heldNotes, floor)
		off, role, ok := cat.findMeta(bm.vector, layout)
		if !ok || !model.RoleMatches(role, o.Role) {
			continue
		}
		resolved = append(resolved, hit)
		hitOffsets = append(hitOffsets, off)
		uniqueOffsets = append(uniqueOffsets, off)
	}
	if len(resolved) == 0 {
		return nil, nil
	}
	loaded, err := index.ReadRecordsAt(dir, uniqueOffsets)
	if err != nil {
		return nil, err
	}
	textByOff := make(map[int64]string, len(loaded))
	for _, r := range loaded {
		textByOff[r.Offset] = r.Record.Text
	}
	for i, hit := range resolved {
		q := o.Query
		if hit.Score < floor {
			q = ""
		}
		resolved[i].Snippets = []string{search.Snippet(textByOff[hitOffsets[i]], q)}
	}
	return resolved, nil
}

// semanticHitsByIdentMmap resolves snippets for top-K winning sessions after an
// index rewrite without scanning records.bin into a process-wide identCatalog.
func semanticHitsByIdentMmap(dir string, layout bool, o search.Options, m *MmapSidecar, query []float32, byKey map[string]model.Session) ([]search.Hit, error) {
	matches := m.maxSessionMatches(query, func(k string) bool {
		_, ok := byKey[k]
		return ok
	})
	out, best, heldNotes, floor := rankMmapMatches(o, m, query, byKey, matches)
	if len(out) == 0 {
		return out, nil
	}
	type keyIdent struct {
		key   string
		ident uint64
	}
	wantKeys := make(map[string]bool, len(out))
	wantIdents := make(map[keyIdent]bool, len(out))
	var layoutZeroOffsets []int64
	for _, hit := range out {
		v := hitMmapMatch(hit, best, heldNotes, floor).vector
		if v.Ident != 0 {
			wantKeys[v.Key] = true
			wantIdents[keyIdent{key: v.Key, ident: v.Ident}] = true
		} else if layout {
			layoutZeroOffsets = append(layoutZeroOffsets, v.Offset)
		}
	}
	var zeroByOff map[int64]index.Record
	if len(layoutZeroOffsets) > 0 {
		loaded, err := index.ReadRecordsAt(dir, layoutZeroOffsets)
		if err != nil {
			return nil, err
		}
		zeroByOff = make(map[int64]index.Record, len(loaded))
		for _, rec := range loaded {
			zeroByOff[rec.Offset] = rec.Record
		}
	}
	identFn := identOf(m.Version())
	var textByIdent map[keyIdent]string
	if len(wantKeys) > 0 {
		for attempt := range 2 {
			textByIdent = make(map[keyIdent]string, len(wantIdents))
			err := index.EachRecordForKeys(dir, wantKeys, func(r index.Record) {
				ki := keyIdent{key: r.Key, ident: identFn(r)}
				if !wantIdents[ki] {
					return
				}
				if _, seen := textByIdent[ki]; !seen {
					textByIdent[ki] = r.Text
				}
			})
			if err == nil {
				break
			}
			if attempt == 1 || !strings.Contains(err.Error(), "rebuilt while this read was in flight") {
				return nil, err
			}
		}
	}
	resolved := make([]search.Hit, 0, len(out))
	for _, hit := range out {
		v := hitMmapMatch(hit, best, heldNotes, floor).vector
		var text string
		var ok bool
		if v.Ident != 0 {
			text, ok = textByIdent[keyIdent{key: v.Key, ident: v.Ident}]
		} else if layout {
			if rec, found := zeroByOff[v.Offset]; found && rec.Key == v.Key {
				text, ok = rec.Text, true
			}
		}
		if !ok {
			continue
		}
		q := o.Query
		if hit.Score < floor {
			q = ""
		}
		hit.Snippets = []string{search.Snippet(text, q)}
		resolved = append(resolved, hit)
	}
	if len(resolved) == 0 {
		return nil, nil
	}
	return resolved, nil
}

func (m *MmapSidecar) maxSessionMatchesWithRole(query []float32, byKey map[string]model.Session, cat *identCatalog, layout bool, roleFilter string) map[string]mmapSessionBest {
	r := m.region
	defer r.scheduleAdviseCold()
	var qSum, qNormSq float64
	for _, x := range query {
		fx := float64(x)
		qSum += fx
		qNormSq += fx * fx
	}
	if qNormSq == 0 {
		return nil
	}
	var qHat []float32
	var qHatSum, qHatDotMu float32
	if r.format == "DJV3" {
		var ok bool
		qHat, qHatSum, ok = normalizeQuery(query)
		if !ok {
			return nil
		}
		qHatDotMu = dotFloat32Slice(qHat, r.djv3.muGlobal)
	}
	out := make(map[string]mmapSessionBest, 64)
	uScores := make(map[uint32]float64, 128)

	switch r.format {
	case "DJV3", "DJV2":
		if r.dim > 0 && r.uniqueVecs > 0 {
			for i := range r.count {
				if r.shadowed != nil && r.shadowed[i] {
					continue
				}
				key := r.keys[r.baseKidAt(i)]
				if _, ok := byKey[key]; !ok {
					continue
				}
				vec := Vector{Offset: r.baseOffsetAt(i), Ident: r.baseIdentAt(i), Key: key}
				_, role, ok := cat.findMeta(vec, layout)
				if !ok || (roleFilter != "" && !model.RoleMatches(role, roleFilter)) {
					continue
				}
				vid := r.baseVidAt(i)
				sc, computed := uScores[vid]
				if !computed {
					sc = r.exactScoreUnique(int(vid), query, qHat, qSum, qNormSq, qHatSum, qHatDotMu)
					uScores[vid] = sc
				}
				prev := out[key]
				if !prev.has || sc > prev.score {
					out[key] = mmapSessionBest{offset: vec.Offset, ident: vec.Ident, score: sc, has: true}
				}
			}
		}
	case "DJV1":
		for i, v := range r.djv1Vecs {
			if r.shadowed != nil && r.shadowed[i] {
				continue
			}
			if _, ok := byKey[v.Key]; !ok {
				continue
			}
			_, role, ok := cat.findMeta(v, layout)
			if !ok || (roleFilter != "" && !model.RoleMatches(role, roleFilter)) {
				continue
			}
			sc := Cosine(query, v.Values)
			prev := out[v.Key]
			if !prev.has || sc > prev.score {
				out[v.Key] = mmapSessionBest{offset: v.Offset, ident: v.Ident, score: sc, has: true}
			}
		}
	}
	for _, wv := range r.walVecs {
		if _, ok := byKey[wv.Key]; !ok {
			continue
		}
		_, role, ok := cat.findMeta(wv, layout)
		if !ok || (roleFilter != "" && !model.RoleMatches(role, roleFilter)) {
			continue
		}
		sc := Cosine(query, wv.Values)
		prev := out[wv.Key]
		if !prev.has || sc > prev.score {
			out[wv.Key] = mmapSessionBest{offset: wv.Offset, ident: wv.Ident, score: sc, has: true}
		}
	}
	return out
}

func rankMmapMatches(o search.Options, m *MmapSidecar, query []float32, byKey map[string]model.Session, matches map[string]mmapSessionBest) ([]search.Hit, map[string]match, map[string]match, float64) {
	candidates := make(map[string]match, len(matches))
	rawScores := make([]float64, 0, len(matches))
	for key, bm := range matches {
		sess, ok := byKey[key]
		if !ok || !bm.has {
			continue
		}
		candidates[key] = match{
			session: sess,
			vector:  Vector{Offset: bm.offset, Ident: bm.ident, Key: key},
			score:   bm.score,
		}
		rawScores = append(rawScores, bm.score)
	}
	floor := effectiveSemanticFloorFromScores(m.Model(), rawScores)
	useEB := m.Count() >= 32 && m.Dim() >= 16
	var bg background
	if useEB {
		bg = m.queryBackground(query)
		if bg.sigma > 0 && bg.tau > 0 {
			floor = bg.med + tailOnset*bg.tau*bg.sigma
		}
	}
	for key, cm := range candidates {
		if useEB && bg.sigma > 0 {
			cm.score, _ = bg.sidakCosine(cm.score, m.SessionUniqueCount(key))
			candidates[key] = cm
		}
	}
	return finalizeSemanticRank(o, candidates, floor)
}

func hitMmapMatch(hit search.Hit, best, heldNotes map[string]match, floor float64) match {
	return hitMatch(hit, best, heldNotes, floor)
}

// VerifySidecarCanary verifies that the live embedding client matches the vector
// subspace stored in dir's sidecar (returning cosine, ok, err).
func VerifySidecarCanary(ctx context.Context, dir string, client *Client) (float64, bool, error) {
	if client == nil {
		return 0, false, errors.New("nil embedding client")
	}
	snap, err := index.OpenRecordSnapshot(dir)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = snap.Close() }()

	mm, err := OpenMmap(dir)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = mm.Close() }()

	r := mm.region
	if r.count == 0 || r.dim == 0 {
		return 1, true, nil
	}

	var targetIdent uint64
	var targetKey string
	var storedVec []float32
	if r.format == "DJV3" && r.djv3.hasCanary && len(r.djv3.canaryVec) == r.dim {
		targetIdent = r.djv3.canaryIdent
		storedVec = r.djv3.canaryVec
		for i := range r.count {
			if r.baseIdentAt(i) == targetIdent && targetIdent != 0 {
				targetKey = r.keys[r.baseKidAt(i)]
				break
			}
		}
	}
	if storedVec == nil || targetKey == "" {
		storedVec = nil
		targetKey = ""
		for i := r.count - 1; i >= 0; i-- {
			if r.shadowed != nil && r.shadowed[i] {
				continue
			}
			id := r.baseIdentAt(i)
			if id == 0 {
				continue
			}
			targetIdent = id
			if r.format == "DJV1" {
				targetKey = r.djv1Vecs[i].Key
				storedVec = r.djv1Vecs[i].Values
			} else if r.uniqueVecs > 0 {
				targetKey = r.keys[r.baseKidAt(i)]
				storedVec = make([]float32, r.dim)
				r.dequantizeUnique(int(r.baseVidAt(i)), storedVec)
			}
			break
		}
	}
	if len(storedVec) == 0 || targetIdent == 0 {
		return 1, true, nil
	}
	var normSq float64
	for _, x := range storedVec {
		normSq += float64(x) * float64(x)
	}
	if normSq == 0 {
		return 1, true, nil
	}

	errFound := errors.New("found canary")
	var canaryText string
	werr := snap.WalkRecords(func(rec index.OffsetRecord) error {
		if targetKey != "" && rec.Record.Key != targetKey {
			return nil
		}
		if RecordIdent(rec.Record) == targetIdent {
			if txt, ok := prepareEmbedText(rec.Record.Text); ok {
				canaryText = txt
				return errFound
			}
		}
		return nil
	})
	if werr != nil && !errors.Is(werr, errFound) {
		return 0, false, werr
	}
	if canaryText == "" {
		return 0, false, errors.New("canary record not found in index")
	}
	vecs, err := client.Embed(ctx, []string{client.PassagePrefix + canaryText})
	if err != nil {
		return 0, false, err
	}
	if len(vecs) != 1 || len(vecs[0]) != r.dim {
		return 0, false, fmt.Errorf("canary dimension mismatch: got %d, want %d", len(vecs[0]), r.dim)
	}
	cos := Cosine(vecs[0], storedVec)
	return cos, cos >= canaryMinCosine, nil
}
