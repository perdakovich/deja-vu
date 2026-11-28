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
	djv2QuantAsymUINT8  uint8 = 1
	djv2FlagSigmaScaled uint8 = 1 << 0
	djv2Align                 = 64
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
	q = q[:dim:dim]
	codes = codes[:dim:dim]
	var qDot0, qDot1, qDot2, qDot3 float32
	var cSq0, cSq1 uint32
	var cSum0, cSum1 uint32
	i := 0
	for ; i+3 < dim; i += 4 {
		qw := q[i : i+4 : i+4]
		cw := codes[i : i+4 : i+4]
		c0, c1, c2, c3 := cw[0], cw[1], cw[2], cw[3]
		qDot0 += qw[0] * float32(c0)
		qDot1 += qw[1] * float32(c1)
		qDot2 += qw[2] * float32(c2)
		qDot3 += qw[3] * float32(c3)
		u0, u1, u2, u3 := uint32(c0), uint32(c1), uint32(c2), uint32(c3)
		cSum0 += u0 + u1
		cSum1 += u2 + u3
		cSq0 += u0*u0 + u1*u1
		cSq1 += u2*u2 + u3*u3
	}
	for ; i < dim; i++ {
		c := codes[i]
		u := uint32(c)
		qDot0 += q[i] * float32(c)
		cSum0 += u
		cSq0 += u * u
	}
	qDotC := (qDot0 + qDot1) + (qDot2 + qDot3)
	cSum := cSum0 + cSum1
	cSq := cSq0 + cSq1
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

// computeCorpusSigma estimates the empirical Gaussian-equivalent SD (1.4826 * MAD)
// of pairwise random cosine similarities across distinct vectors in the index.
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
		// Deterministic splitmix64 pair sampler so sidecar builds are byte-reproducible.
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
	sigma := madToSigma * medianSorted(devs)
	if sigma <= 0 {
		// On tiny discrete stores (e.g. N=3 where two pairs tie), the median
		// deviation can hit 0 even when cosines vary; fall back to 1.0 * SD.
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
		sigma = math.Sqrt(sq / float64(len(samples)))
	}
	if math.IsNaN(sigma) || math.IsInf(sigma, 0) || sigma < 0 {
		return 0
	}
	return float32(sigma)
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
	prep, err := prepareSidecarColumns(s)
	if err != nil {
		return err
	}
	dim := prep.dim
	keys := prep.keys
	uniqueVecs := prep.uniqueVecs

	cw := &countingErrWriter{w: w}
	cw.write(magicDJV2[:])
	cw.u16(prep.ver)
	cw.u16(uint16(dim)) //nolint:gosec // dim <= 16384
	cw.u8(djv2QuantAsymUINT8)
	cw.u8(djv2FlagSigmaScaled) // flags: corpusSigma is already 1.4826-scaled SD
	cw.f32(prep.sigma)
	cw.str(s.Model)
	cw.str(s.Generation)
	cw.u64(uint64(len(s.Vectors)))
	cw.u64(uint64(s.Covered)) //nolint:gosec // non-negative count
	cw.u64(uint64(len(uniqueVecs)))
	cw.u32(uint32(len(keys)))       //nolint:gosec // bounded
	cw.u32(uint32(prep.keyArenaLen)) //nolint:gosec // bounded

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
	for i := range prep.hashes {
		cw.write(prep.hashes[i][:])
	}
	for _, kid := range prep.keyIDs {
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
	for _, vid := range prep.vecIDs {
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
	flags := data[9]
	sigma := math.Float32frombits(binary.LittleEndian.Uint32(data[10:14]))
	if math.IsNaN(float64(sigma)) || math.IsInf(float64(sigma), 0) || sigma < 0 {
		sigma = 0
	}
	if sigma > 0 && (flags&djv2FlagSigmaScaled) == 0 {
		// Legacy DJV2 stored raw unscaled MAD (~0.6745 * SD); scale to SD units.
		sigma = float32(float64(sigma) * madToSigma)
	}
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
	keyCount64 := uint64(binary.LittleEndian.Uint32(data[pos+24 : pos+28]))
	keyArenaLen64 := uint64(binary.LittleEndian.Uint32(data[pos+28 : pos+32]))
	pos += 32

	if count64 > 10_000_000 || unique64 > count64 || covered64 > 100_000_000 {
		return djv2Parsed{}, errors.New("invalid vector sidecar dimensions")
	}
	if keyCount64 > count64 || keyArenaLen64 > 128<<20 {
		return djv2Parsed{}, errors.New("invalid DJV2 key table")
	}
	if int64(count64) > math.MaxInt/16 || int64(unique64)*int64(dim) > math.MaxInt-int64(pos) {
		return djv2Parsed{}, errors.New("DJV2 sidecar exceeds addressable size")
	}
	count := int(count64)
	unique := int(unique64)
	keyCount := int(keyCount64)
	keyArenaLen := int(keyArenaLen64)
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
	for i := range count {
		kid := int(binary.LittleEndian.Uint32(keyIDsB[i*4 : i*4+4]))
		if kid >= len(keys) {
			return djv2Parsed{}, errors.New("corrupt DJV2 key index")
		}
		if unique > 0 {
			vid := int(binary.LittleEndian.Uint32(vecIDsB[i*4 : i*4+4]))
			if vid >= unique {
				return djv2Parsed{}, errors.New("corrupt DJV2 vector index")
			}
		}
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
