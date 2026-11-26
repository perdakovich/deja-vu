package embed

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"runtime"
	"sort"
	"sync"
)

var magicDJV2 = [4]byte{'D', 'J', 'V', '2'}

const (
	djv2QuantAsymUINT8 uint8 = 1
	djv2Align                = 64
)

func textHash128(text string) [16]byte {
	sum := sha256.Sum256([]byte(text))
	var out [16]byte
	copy(out[:], sum[:16])
	return out
}

// quantizeAsymUINT8 encodes a float32 vector into 1 byte per dimension with
// exact endpoint preservation (0 -> minVal, 255 -> maxVal).
func quantizeAsymUINT8(vals []float32, dst []uint8) (minVal, maxVal float32) {
	if len(vals) == 0 {
		return 0, 0
	}
	minVal, maxVal = vals[0], vals[0]
	for _, v := range vals[1:] {
		if v < minVal {
			minVal = v
		}
		if v > maxVal {
			maxVal = v
		}
	}
	if maxVal <= minVal {
		clear(dst)
		return minVal, minVal
	}
	invSpan := 255.0 / (float64(maxVal) - float64(minVal))
	for i, v := range vals {
		q := int(math.Round((float64(v) - float64(minVal)) * invSpan))
		if q <= 0 {
			dst[i] = 0
		} else if q >= 255 {
			dst[i] = 255
		} else {
			dst[i] = uint8(q) //nolint:gosec // clamped to [1, 254]
		}
	}
	return minVal, maxVal
}

func dequantizeAsymUINT8(codes []uint8, minVal, maxVal float32, dst []float32) {
	if maxVal <= minVal {
		for i := range dst {
			dst[i] = minVal
		}
		return
	}
	scale := (maxVal - minVal) / 255.0
	for i, c := range codes {
		switch c {
		case 0:
			dst[i] = minVal
		case 255:
			dst[i] = maxVal
		default:
			dst[i] = minVal + float32(c)*scale
		}
	}
}

// cosineAsymUINT8 computes Cosine(q, dequant(codes, minVal, maxVal)) directly
// over the uint8 slice without allocating or unpacking float32s.
func cosineAsymUINT8(q []float32, qSum, qNormSq float64, codes []uint8, minVal, maxVal float32) float64 {
	dim := len(q)
	if dim == 0 || len(codes) != dim || qNormSq == 0 {
		return 0
	}
	if maxVal == minVal {
		if minVal == 0 {
			return 0
		}
		vVal := float64(minVal)
		dot := vVal * qSum
		vv := float64(dim) * vVal * vVal
		return dot / math.Sqrt(qNormSq*vv)
	}
	var qDotC float32
	var cSq uint32
	var cSum uint32
	i := 0
	for ; i+3 < dim; i += 4 {
		c0, c1, c2, c3 := codes[i], codes[i+1], codes[i+2], codes[i+3]
		fc0, fc1, fc2, fc3 := float32(c0), float32(c1), float32(c2), float32(c3)
		qDotC += q[i]*fc0 + q[i+1]*fc1 + q[i+2]*fc2 + q[i+3]*fc3
		u0, u1, u2, u3 := uint32(c0), uint32(c1), uint32(c2), uint32(c3)
		cSum += u0 + u1 + u2 + u3
		cSq += u0*u0 + u1*u1 + u2*u2 + u3*u3
	}
	for ; i < dim; i++ {
		c := codes[i]
		u := uint32(c)
		qDotC += q[i] * float32(c)
		cSum += u
		cSq += u * u
	}
	mn := float64(minVal)
	sc := (float64(maxVal) - mn) / 255.0
	dot := mn*qSum + sc*float64(qDotC)
	vv := float64(dim)*mn*mn + 2.0*mn*sc*float64(cSum) + sc*sc*float64(cSq)
	if vv <= 0 {
		return 0
	}
	prod := qNormSq * vv
	if math.Abs(prod-1.0) <= 1e-5 {
		return dot
	}
	return dot / math.Sqrt(prod)
}

// computeCorpusSigma estimates the empirical Median Absolute Deviation (MAD) of
// pairwise random cosine similarities across distinct vectors in the index.
func computeCorpusSigma(unique [][]float32) float32 {
	u := len(unique)
	if u < 2 {
		return 0
	}
	const targetSamples = 512
	samples := make([]float64, 0, targetSamples)
	if u <= 24 {
		for i := range u {
			for j := i + 1; j < u; j++ {
				samples = append(samples, Cosine(unique[i], unique[j]))
			}
		}
	} else {
		// Deterministic splitmix64 pair sampler so DJV2 builds are byte-reproducible.
		state := uint64(0x9e3779b97f4a7c15) ^ uint64(u) //nolint:gosec // non-negative length
		nextRand := func() uint64 {
			state += 0x9e3779b97f4a7c15
			z := state
			z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
			z = (z ^ (z >> 27)) * 0x94d049bb133111eb
			return z ^ (z >> 31)
		}
		for range targetSamples * 2 {
			if len(samples) >= targetSamples {
				break
			}
			i := int(nextRand() % uint64(u)) //nolint:gosec // u >= 25
			j := int(nextRand() % uint64(u-1))
			if j >= i {
				j++
			}
			samples = append(samples, Cosine(unique[i], unique[j]))
		}
	}
	if len(samples) < 2 {
		return 0
	}
	sort.Float64s(samples)
	med := medianSorted(samples)
	devs := make([]float64, len(samples))
	for i, c := range samples {
		devs[i] = math.Abs(c - med)
	}
	sort.Float64s(devs)
	mad := medianSorted(devs)
	if mad <= 0 {
		// On tiny discrete stores (e.g. N=3 where two pairs tie), the median
		// deviation can hit 0 even when cosines vary; fall back to 0.6745 * SD.
		var mean float64
		for _, c := range samples {
			mean += c
		}
		mean /= float64(len(samples))
		var sq float64
		for _, c := range samples {
			d := c - mean
			sq += d * d
		}
		mad = 0.67448975 * math.Sqrt(sq/float64(len(samples)))
	}
	if math.IsNaN(mad) || math.IsInf(mad, 0) || mad < 0 {
		return 0
	}
	return float32(mad)
}

func medianSorted(sorted []float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return sorted[n/2]
	}
	return 0.5 * (sorted[n/2-1] + sorted[n/2])
}

// writeDJV2Stream serializes Sidecar s in columnar DJV2 AsymUINT8 format.
func writeDJV2Stream(w io.Writer, s Sidecar) error {
	ver := s.Version
	if ver == 0 {
		ver = sidecarVersion
	}
	dim := s.Dim
	if dim == 0 && len(s.Vectors) > 0 {
		dim = len(s.Vectors[0].Values)
	}

	// Intern session keys into a compact dictionary.
	keyIndex := make(map[string]uint32, min(len(s.Vectors), 1024))
	keys := make([]string, 0, min(len(s.Vectors), 1024))
	keyIDs := make([]uint32, len(s.Vectors))
	keyArenaLen := 0
	for i, v := range s.Vectors {
		id, ok := keyIndex[v.Key]
		if !ok {
			if len(v.Key) > math.MaxUint16 {
				return errors.New("session key exceeds DJV2 limit")
			}
			id = uint32(len(keys)) //nolint:gosec // bounded by count <= 10M
			keyIndex[v.Key] = id
			keys = append(keys, v.Key)
			keyArenaLen += len(v.Key)
		}
		keyIDs[i] = id
	}

	// Deduplicate identical passage texts by SHA256_128 textHash. When textHash is
	// unset (e.g. raw Sidecar structs constructed directly in unit tests), keep one
	// vector row per logical entry so file size depends strictly on record count.
	vecByHash := make(map[[16]byte]uint32, len(s.Vectors))
	uniqueVecs := make([][]float32, 0, len(s.Vectors))
	vecIDs := make([]uint32, len(s.Vectors))
	hashes := make([][16]byte, len(s.Vectors))
	var zeroHash [16]byte

	for i, v := range s.Vectors {
		if dim > 0 && len(v.Values) != dim {
			return errors.New("inconsistent vector dimension in sidecar")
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

	cw := &countingErrWriter{w: w}
	cw.write(magicDJV2[:])
	cw.u16(ver)
	cw.u16(uint16(dim)) //nolint:gosec // dim <= 16384
	cw.u8(djv2QuantAsymUINT8)
	cw.u8(0) // flags
	cw.f32(sigma)
	cw.str(s.Model)
	cw.str(s.Generation)
	cw.u64(uint64(len(s.Vectors)))
	cw.u64(uint64(s.Covered)) //nolint:gosec // non-negative count
	cw.u64(uint64(len(uniqueVecs)))
	cw.u32(uint32(len(keys)))    //nolint:gosec // bounded
	cw.u32(uint32(keyArenaLen))  //nolint:gosec // bounded

	// Key lengths + contiguous key bytes.
	buf := make([]byte, 0, max(4096, dim))
	for _, k := range keys {
		buf = binary.LittleEndian.AppendUint16(buf, uint16(len(k))) //nolint:gosec // checked <= MaxUint16
		if len(buf) >= 64<<10 {
			cw.write(buf)
			buf = buf[:0]
		}
	}
	if len(buf) > 0 {
		cw.write(buf)
		buf = buf[:0]
	}
	for _, k := range keys {
		cw.writeStringRaw(k)
	}

	// Columnar record metadata: Offsets, Idents, Hashes, KeyIDs, VecIDs.
	for _, v := range s.Vectors {
		buf = binary.LittleEndian.AppendUint64(buf, uint64(v.Offset)) //nolint:gosec // bit pattern preserved
		if len(buf) >= 64<<10 {
			cw.write(buf)
			buf = buf[:0]
		}
	}
	if len(buf) > 0 {
		cw.write(buf)
		buf = buf[:0]
	}
	for _, v := range s.Vectors {
		buf = binary.LittleEndian.AppendUint64(buf, v.Ident)
		if len(buf) >= 64<<10 {
			cw.write(buf)
			buf = buf[:0]
		}
	}
	if len(buf) > 0 {
		cw.write(buf)
		buf = buf[:0]
	}
	for i := range hashes {
		cw.write(hashes[i][:])
	}
	for _, kid := range keyIDs {
		buf = binary.LittleEndian.AppendUint32(buf, kid)
		if len(buf) >= 64<<10 {
			cw.write(buf)
			buf = buf[:0]
		}
	}
	if len(buf) > 0 {
		cw.write(buf)
		buf = buf[:0]
	}
	for _, vid := range vecIDs {
		buf = binary.LittleEndian.AppendUint32(buf, vid)
		if len(buf) >= 64<<10 {
			cw.write(buf)
			buf = buf[:0]
		}
	}
	if len(buf) > 0 {
		cw.write(buf)
		buf = buf[:0]
	}

	// Align quantized column to 64-byte cacheline boundary for mmap.
	if rem := cw.n % djv2Align; rem != 0 {
		var zeros [djv2Align]byte
		cw.write(zeros[:djv2Align-rem])
	}

	if len(uniqueVecs) > 0 && dim > 0 {
		minMaxPairs := make([][2]float32, len(uniqueVecs))
		codeRow := make([]uint8, dim)
		// Quantize in two passes or buffer minMax + codes? Since UniqueVecs * 8 B is tiny
		// (< 1.5 MB even for 180k vectors), quantize into codes or compute min/max first!
		allCodes := make([]uint8, len(uniqueVecs)*dim)
		workers := min(runtime.GOMAXPROCS(0), 8, max(1, len(uniqueVecs)/256))
		if workers <= 1 {
			for i, vals := range uniqueVecs {
				mn, mx := quantizeAsymUINT8(vals, allCodes[i*dim:(i+1)*dim])
				minMaxPairs[i] = [2]float32{mn, mx}
			}
		} else {
			var wg sync.WaitGroup
			chunk := (len(uniqueVecs) + workers - 1) / workers
			for wIdx := range workers {
				lo := wIdx * chunk
				hi := min(lo+chunk, len(uniqueVecs))
				if lo >= hi {
					continue
				}
				wg.Go(func() {
					for i := lo; i < hi; i++ {
						mn, mx := quantizeAsymUINT8(uniqueVecs[i], allCodes[i*dim:(i+1)*dim])
						minMaxPairs[i] = [2]float32{mn, mx}
					}
				})
			}
			wg.Wait()
		}
		_ = codeRow
		for _, mm := range minMaxPairs {
			buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(mm[0]))
			buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(mm[1]))
			if len(buf) >= 64<<10 {
				cw.write(buf)
				buf = buf[:0]
			}
		}
		if len(buf) > 0 {
			cw.write(buf)
		}
		cw.write(allCodes)
	}
	return cw.err
}

type djv2Parsed struct {
	version     uint16
	dim         int
	corpusSigma float32
	model       string
	gen         string
	count       int
	covered     int
	uniqueVecs  int
	keys        []string
	offsetsB    []byte
	identsB     []byte
	hashesB     []byte
	keyIDsB     []byte
	vecIDsB     []byte
	minMaxB     []byte
	codesB      []byte
}

func parseDJV2Bytes(data []byte) (djv2Parsed, error) {
	if len(data) < 14 || [4]byte(data[:4]) != magicDJV2 {
		return djv2Parsed{}, errors.New("invalid vector sidecar")
	}
	ver := binary.LittleEndian.Uint16(data[4:6])
	if ver < 1 || ver > sidecarVersion {
		return djv2Parsed{}, errors.New("unsupported vector sidecar")
	}
	dim := int(binary.LittleEndian.Uint16(data[6:8]))
	if dim > 16_384 {
		return djv2Parsed{}, errors.New("invalid vector sidecar dimensions")
	}
	qkind := data[8]
	if qkind != djv2QuantAsymUINT8 {
		return djv2Parsed{}, errors.New("unsupported DJV2 quantization")
	}
	sigma := math.Float32frombits(binary.LittleEndian.Uint32(data[10:14]))
	pos := 14

	readStr := func() (string, bool) {
		if pos+4 > len(data) {
			return "", false
		}
		n := int(binary.LittleEndian.Uint32(data[pos : pos+4]))
		pos += 4
		if n < 0 || n > 1<<20 || pos+n > len(data) {
			return "", false
		}
		s := string(data[pos : pos+n])
		pos += n
		return s, true
	}
	model, ok := readStr()
	if !ok {
		return djv2Parsed{}, errors.New("truncated DJV2 model")
	}
	gen, ok := readStr()
	if !ok {
		return djv2Parsed{}, errors.New("truncated DJV2 generation")
	}
	if pos+32 > len(data) {
		return djv2Parsed{}, errors.New("truncated DJV2 counts")
	}
	count64 := binary.LittleEndian.Uint64(data[pos : pos+8])
	covered64 := binary.LittleEndian.Uint64(data[pos+8 : pos+16])
	unique64 := binary.LittleEndian.Uint64(data[pos+16 : pos+24])
	keyCount := int(binary.LittleEndian.Uint32(data[pos+24 : pos+28]))
	keyArenaLen := int(binary.LittleEndian.Uint32(data[pos+28 : pos+32]))
	pos += 32

	if count64 > 10_000_000 || unique64 > count64 {
		return djv2Parsed{}, errors.New("invalid vector sidecar dimensions")
	}
	count := int(count64)
	unique := int(unique64)
	if keyCount < 0 || keyCount > count || keyArenaLen < 0 || keyArenaLen > 128<<20 {
		return djv2Parsed{}, errors.New("invalid DJV2 key table")
	}
	take := func(n int) ([]byte, bool) {
		if n < 0 || pos > len(data)-n {
			return nil, false
		}
		b := data[pos : pos+n]
		pos += n
		return b, true
	}

	keyLensB, ok := take(keyCount * 2)
	if !ok {
		return djv2Parsed{}, errors.New("truncated DJV2 key lengths")
	}
	keyArenaB, ok := take(keyArenaLen)
	if !ok {
		return djv2Parsed{}, errors.New("truncated DJV2 key arena")
	}
	keyArenaStr := string(keyArenaB)
	keys := make([]string, keyCount)
	kOff := 0
	for i := range keyCount {
		kl := int(binary.LittleEndian.Uint16(keyLensB[i*2 : i*2+2]))
		if kOff+kl > len(keyArenaStr) {
			return djv2Parsed{}, errors.New("corrupt DJV2 key arena")
		}
		keys[i] = keyArenaStr[kOff : kOff+kl]
		kOff += kl
	}
	if kOff != len(keyArenaStr) {
		return djv2Parsed{}, errors.New("corrupt DJV2 key arena size")
	}

	offsetsB, ok := take(count * 8)
	if !ok {
		return djv2Parsed{}, errors.New("truncated DJV2 offsets")
	}
	identsB, ok := take(count * 8)
	if !ok {
		return djv2Parsed{}, errors.New("truncated DJV2 idents")
	}
	hashesB, ok := take(count * 16)
	if !ok {
		return djv2Parsed{}, errors.New("truncated DJV2 hashes")
	}
	keyIDsB, ok := take(count * 4)
	if !ok {
		return djv2Parsed{}, errors.New("truncated DJV2 keyIDs")
	}
	vecIDsB, ok := take(count * 4)
	if !ok {
		return djv2Parsed{}, errors.New("truncated DJV2 vecIDs")
	}

	if rem := pos % djv2Align; rem != 0 {
		if _, ok := take(djv2Align - rem); !ok {
			return djv2Parsed{}, errors.New("truncated DJV2 alignment")
		}
	}

	var minMaxB, codesB []byte
	if unique > 0 && dim > 0 {
		minMaxB, ok = take(unique * 8)
		if !ok {
			return djv2Parsed{}, errors.New("truncated DJV2 scales")
		}
		codesB, ok = take(unique * dim)
		if !ok {
			return djv2Parsed{}, errors.New("truncated DJV2 quantized column")
		}
	}

	return djv2Parsed{
		version:     ver,
		dim:         dim,
		corpusSigma: sigma,
		model:       model,
		gen:         gen,
		count:       count,
		covered:     int(covered64), //nolint:gosec // bounded
		uniqueVecs:  unique,
		keys:        keys,
		offsetsB:    offsetsB,
		identsB:     identsB,
		hashesB:     hashesB,
		keyIDsB:     keyIDsB,
		vecIDsB:     vecIDsB,
		minMaxB:     minMaxB,
		codesB:      codesB,
	}, nil
}

func readDJV2File(path string) (Sidecar, error) {
	data, cleanup, err := mmapReadFile(path)
	if err != nil {
		return Sidecar{}, err
	}
	defer func() { _ = cleanup() }()

	p, err := parseDJV2Bytes(data)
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
		corpusSigma: p.corpusSigma,
	}
	if p.count == 0 {
		return out, nil
	}

	// Unpack unique quantized vectors into one contiguous float32 arena so
	// duplicate text hashes share the same slice header with O(1) heap allocs.
	var floatArena []float32
	if p.uniqueVecs > 0 && p.dim > 0 {
		floatArena = make([]float32, p.uniqueVecs*p.dim)
		workers := min(runtime.GOMAXPROCS(0), 8, max(1, p.uniqueVecs/512))
		unpackRange := func(lo, hi int) {
			for u := lo; u < hi; u++ {
				mn := math.Float32frombits(binary.LittleEndian.Uint32(p.minMaxB[u*8 : u*8+4]))
				mx := math.Float32frombits(binary.LittleEndian.Uint32(p.minMaxB[u*8+4 : u*8+8]))
				dequantizeAsymUINT8(
					p.codesB[u*p.dim:(u+1)*p.dim],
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
		if int(kid) >= len(p.keys) {
			return Sidecar{}, errors.New("corrupt DJV2 key index")
		}
		vid := binary.LittleEndian.Uint32(p.vecIDsB[i*4 : i*4+4])
		var vals []float32
		if p.dim > 0 {
			if int(vid) >= p.uniqueVecs {
				return Sidecar{}, errors.New("corrupt DJV2 vector index")
			}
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

// MmapSidecar provides zero-copy quantized AsymUINT8 access directly over an
// mmap-backed DJV2 sidecar (~0.05 ms cold open, 0 float32 heap allocations).
type MmapSidecar struct {
	cleanup func() error
	parsed  djv2Parsed
	walVecs []Vector
}

// OpenMmap opens Path(dir) as a zero-copy mmap-backed DJV2 column store (plus
// any uncommitted .vectors.wal delta). Caller must call Close when done.
func OpenMmap(dir string) (*MmapSidecar, error) {
	data, cleanup, err := mmapReadFile(Path(dir))
	if err != nil {
		return nil, err
	}
	p, err := parseDJV2Bytes(data)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	walGen, walCov, walVecs, _ := readWAL(WALPath(dir), p.model, p.dim)
	if walGen != "" {
		p.gen = walGen
	}
	if walCov > p.covered {
		p.covered = walCov
	}
	return &MmapSidecar{cleanup: cleanup, parsed: p, walVecs: walVecs}, nil
}

// Close releases the underlying mmap mapping.
func (m *MmapSidecar) Close() error {
	if m == nil || m.cleanup == nil {
		return nil
	}
	fn := m.cleanup
	m.cleanup = nil
	return fn()
}

// CorpusSigma returns the empirical MAD of pairwise random cosines stored in the DJV2 header.
func (m *MmapSidecar) CorpusSigma() float64 {
	if m == nil || m.parsed.version < 2 || m.parsed.corpusSigma <= 0 {
		return 0
	}
	return float64(m.parsed.corpusSigma)
}

// Count returns total logical records (base DJV2 + WAL).
func (m *MmapSidecar) Count() int {
	if m == nil {
		return 0
	}
	return m.parsed.count + len(m.walVecs)
}

// UniqueCount returns unique quantized vector rows in the base DJV2 column.
func (m *MmapSidecar) UniqueCount() int {
	if m == nil {
		return 0
	}
	return m.parsed.uniqueVecs
}

// MaxSessionCosines computes the best cosine per session directly over the
// mmap-backed AsymUINT8 column without unpacking float32s.
func (m *MmapSidecar) MaxSessionCosines(query []float32, allowKey func(string) bool) map[string]float64 {
	if m == nil || m.parsed.dim == 0 || len(query) != m.parsed.dim {
		return nil
	}
	var qSum, qNormSq float64
	for _, x := range query {
		fx := float64(x)
		qSum += fx
		qNormSq += fx * fx
	}
	if qNormSq == 0 {
		return nil
	}
	dim := m.parsed.dim
	uScores := make([]float64, m.parsed.uniqueVecs)
	uComputed := make([]bool, m.parsed.uniqueVecs)
	best := make(map[string]float64, 64)

	for i := range m.parsed.count {
		kid := binary.LittleEndian.Uint32(m.parsed.keyIDsB[i*4 : i*4+4])
		key := m.parsed.keys[kid]
		if allowKey != nil && !allowKey(key) {
			continue
		}
		vid := int(binary.LittleEndian.Uint32(m.parsed.vecIDsB[i*4 : i*4+4]))
		sc := uScores[vid]
		if !uComputed[vid] {
			mn := math.Float32frombits(binary.LittleEndian.Uint32(m.parsed.minMaxB[vid*8 : vid*8+4]))
			mx := math.Float32frombits(binary.LittleEndian.Uint32(m.parsed.minMaxB[vid*8+4 : vid*8+8]))
			sc = cosineAsymUINT8(query, qSum, qNormSq, m.parsed.codesB[vid*dim:(vid+1)*dim], mn, mx)
			uScores[vid] = sc
			uComputed[vid] = true
		}
		if prev, ok := best[key]; !ok || sc > prev {
			best[key] = sc
		}
	}
	for _, v := range m.walVecs {
		if allowKey != nil && !allowKey(v.Key) {
			continue
		}
		sc := Cosine(query, v.Values)
		if prev, ok := best[v.Key]; !ok || sc > prev {
			best[v.Key] = sc
		}
	}
	return best
}

type countingErrWriter struct {
	w   io.Writer
	n   int
	err error
}

func (c *countingErrWriter) write(b []byte) {
	if c.err != nil {
		return
	}
	written, err := c.w.Write(b)
	c.n += written
	c.err = err
}

func (c *countingErrWriter) writeStringRaw(s string) {
	if c.err != nil {
		return
	}
	if sw, ok := c.w.(io.StringWriter); ok {
		written, err := sw.WriteString(s)
		c.n += written
		c.err = err
		return
	}
	c.write([]byte(s))
}

func (c *countingErrWriter) u8(v uint8) {
	c.write([]byte{v})
}

func (c *countingErrWriter) u16(v uint16) {
	var b [2]byte
	binary.LittleEndian.PutUint16(b[:], v)
	c.write(b[:])
}

func (c *countingErrWriter) u32(v uint32) {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	c.write(b[:])
}

func (c *countingErrWriter) u64(v uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	c.write(b[:])
}

func (c *countingErrWriter) f32(v float32) {
	c.u32(math.Float32bits(v))
}

func (c *countingErrWriter) str(s string) {
	c.u32(uint32(len(s))) //nolint:gosec // bounded
	c.writeStringRaw(s)
}
