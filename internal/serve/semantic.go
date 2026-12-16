package serve

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/embed"
	"github.com/vshulcz/deja-vu/internal/redact"
	"github.com/vshulcz/deja-vu/internal/userconfig"
	"github.com/vshulcz/deja-vu/internal/vault"
)

const (
	queryVecCacheCap           = 64
	semCosineCacheCap          = 64
	defaultSemanticProbeLimit  = 60 * time.Millisecond
	defaultSemanticRescueLimit = 90 * time.Millisecond
	asyncSemanticWarmLimit     = 4500 * time.Millisecond
	semanticBreakerCooldown    = 15 * time.Second
	semanticTimeoutCooldown    = 30 * time.Second
	maxSemanticQueryRunes      = 1024
	maxSemanticRescue          = 20
	semanticSampleCap          = 512
	semanticMinSample          = 5
	semanticMADToSigma         = 1.4826
	semanticFallbackSlope      = 0.085
	semanticFallbackFloor      = 0.015
	semanticTailOnset          = 1.0
	semanticTailRamp           = 0.5
	semanticMinCosine          = 0.28
	semanticRescueMinCosine    = 0.31
	semanticRescueTauShare     = 1.05
	semanticRescueZFloor       = 2.45
	crossLingualTopicCosine    = 0.84
	djv2AlignBytes             = 64
	exactSessionMeansByteLimit = 4 << 20
)

var (
	djv2FileMagic = [4]byte{'D', 'J', 'V', '2'}
	djv3FileMagic = [4]byte{'D', 'J', 'V', '3'}
	djw2FileMagic = [4]byte{'D', 'J', 'W', '2'}
	dwalFrameTag  = [4]byte{'D', 'W', 'A', 'L'}
)

type queryVecCacheEntry struct {
	key string
	vec []float32
}

type semRawCand struct {
	key    string
	cos    float64
	z      float64
	excess float64
}

type semCosineCacheEntry struct {
	key       string
	tau       float64
	maxExcess float64
	cands     []semRawCand
}

type semanticHit struct {
	cos       float64
	z         float64
	ev        float64
	rrf       float64
	rank      int
	canRescue bool
}

type embedSettings struct {
	url           string
	model         string
	apiKey        string
	queryPrefix   string
	sendInputType bool
}

type passageSampleRow struct {
	minVal float32
	maxVal float32
	codes  []byte
}

type quantizedSessionMean struct {
	minVal float32
	maxVal float32
	codes  []byte
	exact  []float32
}

// sidecarHandle manages a reference-counted mmap-backed DJV2/DJV3 vector sidecar so
// concurrent Search calls never race with ReloadIfStale or Close unmapping.
type sidecarHandle struct {
	mu      sync.Mutex
	refs    int
	retired bool
	closed  bool

	mmap              *embed.MmapSidecar
	stamp             string
	storedModel       string
	baseModel         string
	docPrefix         string
	dim               int
	isDJV3            bool
	corpusSigma       float64
	count             int
	uniqueCount       int
	passageSample     []passageSampleRow
	sessionUniqueVecs map[string]int
	sessionMeans      map[string]quantizedSessionMean

	meanVecMu    sync.Mutex
	meanVecCache map[string][]float32
}

type djv2HeaderMeta struct {
	version     uint16
	dim         int
	storedModel string
	isDJV3      bool
}

func semanticEmbedTimeoutFor(strongLexical bool) (time.Duration, bool) {
	if raw := strings.TrimSpace(os.Getenv("DEJA_SERVE_EMBED_TIMEOUT_MS")); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 && ms <= 10000 {
			return time.Duration(ms) * time.Millisecond, true
		}
	}
	if strongLexical {
		return defaultSemanticProbeLimit, false
	}
	return defaultSemanticRescueLimit, true
}

func newEmbedHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy:               nil, // strict loopback/direct --noproxy
			MaxIdleConns:        8,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     60 * time.Second,
		},
	}
}

func vectorsSidecarStamp(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	dek, err := vault.CheckUnlocked(dir)
	if err != nil {
		return ""
	}
	enc := len(dek) > 0
	if enc {
		clear(dek)
	}
	basePath := embed.Path(dir)
	fi, err := os.Stat(basePath)
	if err != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(fi.ModTime().UTC().Format(time.RFC3339Nano))
	b.WriteByte(':')
	b.WriteString(strconv.FormatInt(fi.Size(), 10))
	if enc {
		b.WriteString("|enc")
		return b.String()
	}
	if wfi, werr := os.Stat(embed.WALPath(dir)); werr == nil {
		b.WriteString("|wal:")
		b.WriteString(wfi.ModTime().UTC().Format(time.RFC3339Nano))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(wfi.Size(), 10))
	}
	return b.String()
}

func openSidecarStream(dir, path string) (io.Reader, func(), bool, bool) {
	dek, err := vault.CheckUnlocked(dir)
	if err != nil {
		return nil, nil, false, false
	}
	enc := len(dek) > 0
	if enc {
		defer clear(dek)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, false, false
	}
	if !enc {
		var once sync.Once
		return f, func() {
			once.Do(func() { _ = f.Close() })
		}, false, true
	}
	sr, sErr := vault.NewStreamReader(f, dek, vault.DomainEmbed)
	if sErr != nil {
		_ = f.Close()
		return nil, nil, false, false
	}
	plain, pErr := io.ReadAll(sr)
	_ = f.Close()
	if pErr != nil {
		clear(plain)
		return nil, nil, false, false
	}
	var once sync.Once
	return bytes.NewReader(plain), func() {
		once.Do(func() { clear(plain) })
	}, true, true
}

func readDJV2Header(path string) (djv2HeaderMeta, bool) {
	dir := strings.TrimSuffix(path, ".vectors.bin")
	r, cleanup, _, ok := openSidecarStream(dir, path)
	if !ok {
		return djv2HeaderMeta{}, false
	}
	defer cleanup()

	var hdr [18]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return djv2HeaderMeta{}, false
	}
	magic := [4]byte(hdr[:4])
	if magic != djv2FileMagic && magic != djv3FileMagic {
		return djv2HeaderMeta{}, false
	}
	ver := binary.LittleEndian.Uint16(hdr[4:6])
	dim := int(binary.LittleEndian.Uint16(hdr[6:8]))
	if magic == djv3FileMagic {
		if ver < 1 || ver > 4 || dim <= 0 || dim > 16384 {
			return djv2HeaderMeta{}, false
		}
		return djv2HeaderMeta{
			version: ver,
			dim:     dim,
			isDJV3:  true,
		}, true
	}
	qkind := hdr[8]
	if ver < 1 || ver > 3 || dim <= 0 || dim > 16384 || qkind != 1 {
		return djv2HeaderMeta{}, false
	}
	modelLen := int(binary.LittleEndian.Uint32(hdr[14:18]))
	if modelLen < 0 || modelLen > 4096 {
		return djv2HeaderMeta{}, false
	}
	var model string
	if modelLen > 0 {
		mb := make([]byte, modelLen)
		if _, err := io.ReadFull(r, mb); err != nil {
			return djv2HeaderMeta{}, false
		}
		model = string(mb)
	}
	return djv2HeaderMeta{
		version:     ver,
		dim:         dim,
		storedModel: model,
	}, true
}

type djv2ParsedView struct {
	meta              djv2HeaderMeta
	passageSample     []passageSampleRow
	sessionUniqueVecs map[string]int
	sessionMeans      map[string]quantizedSessionMean
}

func readStreamString(r *bufio.Reader, pos *int64) (string, bool) {
	var lb [4]byte
	if _, err := io.ReadFull(r, lb[:]); err != nil {
		return "", false
	}
	*pos += 4
	n := int(binary.LittleEndian.Uint32(lb[:]))
	if n < 0 || n > 1<<20 {
		return "", false
	}
	if n == 0 {
		return "", true
	}
	sb := make([]byte, n)
	if _, err := io.ReadFull(r, sb); err != nil {
		return "", false
	}
	*pos += int64(n)
	return string(sb), true
}

func discardStreamN(r *bufio.Reader, n int64, pos *int64) bool {
	if n <= 0 {
		return true
	}
	written, err := io.CopyN(io.Discard, r, n)
	*pos += written
	return err == nil && written == n
}

func parseDJV2SinglePassView(dir string) (djv2ParsedView, bool) {
	r, cleanup, enc, ok := openSidecarStream(dir, embed.Path(dir))
	if !ok {
		return djv2ParsedView{}, false
	}
	defer cleanup()

	br := bufio.NewReaderSize(r, 256<<10)
	var hdr [14]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return djv2ParsedView{}, false
	}
	magic := [4]byte(hdr[:4])
	if magic != djv2FileMagic && magic != djv3FileMagic {
		return djv2ParsedView{}, false
	}
	ver := binary.LittleEndian.Uint16(hdr[4:6])
	dim := int(binary.LittleEndian.Uint16(hdr[6:8]))
	if magic == djv3FileMagic {
		if ver < 1 || ver > 4 || dim <= 0 || dim > 16384 {
			return djv2ParsedView{}, false
		}
		return djv2ParsedView{
			meta: djv2HeaderMeta{
				version: ver,
				dim:     dim,
				isDJV3:  true,
			},
		}, true
	}
	qkind := hdr[8]
	if ver < 1 || ver > 3 || dim <= 0 || dim > 16384 || qkind != 1 {
		return djv2ParsedView{}, false
	}
	pos := int64(14)

	storedModel, ok := readStreamString(br, &pos)
	if !ok {
		return djv2ParsedView{}, false
	}
	if _, ok := readStreamString(br, &pos); !ok {
		return djv2ParsedView{}, false
	}

	var countsB [32]byte
	if _, err := io.ReadFull(br, countsB[:]); err != nil {
		return djv2ParsedView{}, false
	}
	pos += 32

	count64 := binary.LittleEndian.Uint64(countsB[0:8])
	unique64 := binary.LittleEndian.Uint64(countsB[16:24])
	keyCount := int(binary.LittleEndian.Uint32(countsB[24:28]))
	keyArenaLen := int(binary.LittleEndian.Uint32(countsB[28:32]))
	if count64 > 10_000_000 || unique64 > count64 || keyCount < 0 || keyCount > int(count64) || keyArenaLen < 0 || keyArenaLen > 128<<20 {
		return djv2ParsedView{}, false
	}
	count := int(count64)
	unique := int(unique64)

	out := djv2ParsedView{
		meta: djv2HeaderMeta{
			version:     ver,
			dim:         dim,
			storedModel: storedModel,
		},
		sessionUniqueVecs: make(map[string]int, max(keyCount, 16)),
	}

	var keys []string
	var sumsByKid [][]float32
	if count > 0 && unique > 0 && keyCount > 0 {
		keyLensB := make([]byte, keyCount*2)
		if _, err := io.ReadFull(br, keyLensB); err != nil {
			return djv2ParsedView{}, false
		}
		pos += int64(len(keyLensB))

		keyArenaB := make([]byte, keyArenaLen)
		if _, err := io.ReadFull(br, keyArenaB); err != nil {
			return djv2ParsedView{}, false
		}
		pos += int64(len(keyArenaB))

		keys = make([]string, keyCount)
		kOff := 0
		for i := range keyCount {
			kl := int(binary.LittleEndian.Uint16(keyLensB[i*2 : i*2+2]))
			if kOff+kl > len(keyArenaB) {
				return djv2ParsedView{}, false
			}
			keys[i] = string(keyArenaB[kOff : kOff+kl])
			kOff += kl
		}
		if kOff != len(keyArenaB) {
			return djv2ParsedView{}, false
		}

		// Skip offsets (8B), idents (8B), hashes (16B) = 32B per record sequentially.
		if !discardStreamN(br, int64(count)*32, &pos) {
			return djv2ParsedView{}, false
		}

		keyIDsB := make([]byte, count*4)
		if _, err := io.ReadFull(br, keyIDsB); err != nil {
			return djv2ParsedView{}, false
		}
		pos += int64(len(keyIDsB))

		vecIDsB := make([]byte, count*4)
		if _, err := io.ReadFull(br, vecIDsB); err != nil {
			return djv2ParsedView{}, false
		}
		pos += int64(len(vecIDsB))

		if rem := pos % djv2AlignBytes; rem != 0 {
			if !discardStreamN(br, djv2AlignBytes-rem, &pos) {
				return djv2ParsedView{}, false
			}
		}

		// Build unique (vid, kid) pairs sorted by vid so we stream minMax & codes in one forward pass.
		pairs := make([]uint64, 0, count)
		for i := range count {
			kid := binary.LittleEndian.Uint32(keyIDsB[i*4 : i*4+4])
			vid := binary.LittleEndian.Uint32(vecIDsB[i*4 : i*4+4])
			if int(kid) >= keyCount || int(vid) >= unique {
				continue
			}
			pairs = append(pairs, (uint64(vid)<<32)|uint64(kid))
		}
		slices.Sort(pairs)
		uniqPairs := pairs[:0]
		uniqCounts := make([]int, keyCount)
		for _, p := range pairs {
			if len(uniqPairs) > 0 && uniqPairs[len(uniqPairs)-1] == p {
				continue
			}
			uniqPairs = append(uniqPairs, p)
			kid := int(uint32(p))
			uniqCounts[kid]++
		}
		for kid, k := range keys {
			if uniqCounts[kid] > 0 {
				out.sessionUniqueVecs[k] = uniqCounts[kid]
			}
		}

		minMaxB := make([]byte, unique*8)
		if _, err := io.ReadFull(br, minMaxB); err != nil {
			return djv2ParsedView{}, false
		}
		pos += int64(len(minMaxB))

		stride := max(1, unique/semanticSampleCap)
		out.passageSample = make([]passageSampleRow, 0, min(unique, semanticSampleCap))
		sumsByKid = make([][]float32, keyCount)
		codeBuf := make([]byte, dim)
		vals := make([]float32, dim)
		pairIdx := 0

		for vid := range unique {
			if _, err := io.ReadFull(br, codeBuf); err != nil {
				return djv2ParsedView{}, false
			}
			mn := math.Float32frombits(binary.LittleEndian.Uint32(minMaxB[vid*8 : vid*8+4]))
			mx := math.Float32frombits(binary.LittleEndian.Uint32(minMaxB[vid*8+4 : vid*8+8]))
			if vid%stride == 0 && len(out.passageSample) < semanticSampleCap {
				codesCopy := make([]byte, dim)
				copy(codesCopy, codeBuf)
				out.passageSample = append(out.passageSample, passageSampleRow{
					minVal: mn,
					maxVal: mx,
					codes:  codesCopy,
				})
			}

			firstIdx := pairIdx
			for pairIdx < len(uniqPairs) && int(uniqPairs[pairIdx]>>32) == vid {
				pairIdx++
			}
			if pairIdx > firstIdx {
				dequantizeDJV2Row(codeBuf, mn, mx, vals)
				var normSq float64
				for _, v := range vals {
					fv := float64(v)
					normSq += fv * fv
				}
				if normSq > 0 && !math.IsNaN(normSq) && !math.IsInf(normSq, 0) {
					inv := float32(1.0 / math.Sqrt(normSq))
					for d := range dim {
						vals[d] *= inv
					}
					for _, p := range uniqPairs[firstIdx:pairIdx] {
						kid := int(uint32(p))
						acc := sumsByKid[kid]
						if acc == nil {
							acc = make([]float32, dim)
							sumsByKid[kid] = acc
						}
						for d := range dim {
							acc[d] += vals[d]
						}
					}
				}
			}
		}
	}

	sumsByKey := make(map[string][]float64, len(keys))
	for kid, acc := range sumsByKid {
		if acc == nil {
			continue
		}
		facc := make([]float64, dim)
		for d, v := range acc {
			facc[d] = float64(v)
		}
		sumsByKey[keys[kid]] = facc
		sumsByKid[kid] = nil
	}

	if !enc {
		// Single WAL read: incorporate WAL vectors into sessionUniqueVecs, passageSample, and sessionMeans.
		walSeenHash := make(map[string]map[[16]byte]bool)
		var zeroHash [16]byte
		readDJW2WAL(embed.WALPath(dir), storedModel, dim, func(key string, th [16]byte, vals []float32) {
			isUnique := true
			if th != zeroHash {
				seen := walSeenHash[key]
				if seen == nil {
					seen = make(map[[16]byte]bool, 4)
					walSeenHash[key] = seen
				}
				if seen[th] {
					isUnique = false
				} else {
					seen[th] = true
				}
			}
			if !isUnique {
				return
			}
			out.sessionUniqueVecs[key]++
			if len(out.passageSample) < semanticSampleCap {
				codes := make([]byte, dim)
				mn, mx := quantizeDJV2Row(vals, codes)
				out.passageSample = append(out.passageSample, passageSampleRow{
					minVal: mn,
					maxVal: mx,
					codes:  codes,
				})
			}
			var normSq float64
			for _, v := range vals {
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
			for d, v := range vals {
				acc[d] += float64(v) * inv
			}
		})
	}

	if len(sumsByKey) > 0 {
		keepExact := len(sumsByKey)*dim*4 <= exactSessionMeansByteLimit
		out.sessionMeans = make(map[string]quantizedSessionMean, len(sumsByKey))
		vecBuf := make([]float32, dim)
		for key, acc := range sumsByKey {
			var normSq float64
			for _, v := range acc {
				normSq += v * v
			}
			if normSq <= 0 || math.IsNaN(normSq) || math.IsInf(normSq, 0) {
				continue
			}
			inv := 1.0 / math.Sqrt(normSq)
			for d, v := range acc {
				vecBuf[d] = float32(v * inv)
			}
			if keepExact {
				exact := make([]float32, dim)
				copy(exact, vecBuf)
				out.sessionMeans[key] = quantizedSessionMean{exact: exact}
			} else {
				codes := make([]byte, dim)
				mn, mx := quantizeDJV2Row(vecBuf, codes)
				out.sessionMeans[key] = quantizedSessionMean{
					minVal: mn,
					maxVal: mx,
					codes:  codes,
				}
			}
		}
	}

	return out, true
}

func openSidecarHandle(dir string) *sidecarHandle {
	for range 2 {
		stamp := vectorsSidecarStamp(dir)
		if stamp == "" {
			return nil
		}
		view, ok := parseDJV2SinglePassView(dir)
		if !ok {
			return nil
		}
		mm, err := embed.OpenMmapCached(dir)
		if err != nil {
			return nil
		}
		postStamp := vectorsSidecarStamp(dir)
		if postStamp == "" {
			_ = mm.Close()
			return nil
		}
		if postStamp != stamp {
			_ = mm.Close()
			continue
		}
		if mm.Format() == "DJV1" {
			_ = mm.Close()
			return nil
		}
		storedModel := view.meta.storedModel
		if storedModel == "" {
			storedModel = mm.Model()
		}
		dim := view.meta.dim
		if dim == 0 {
			dim = mm.Dim()
		}
		sessionUniqueVecs := view.sessionUniqueVecs
		if len(sessionUniqueVecs) == 0 {
			sessionUniqueVecs = mm.SessionUniqueCounts()
		}
		baseModel, docPrefix, _ := strings.Cut(storedModel, "|")
		return &sidecarHandle{
			refs:              1,
			mmap:              mm,
			stamp:             postStamp,
			storedModel:       storedModel,
			baseModel:         strings.TrimSpace(baseModel),
			docPrefix:         docPrefix,
			dim:               dim,
			isDJV3:            view.meta.isDJV3 || mm.Format() == "DJV3",
			corpusSigma:       mm.CorpusSigma(),
			count:             mm.Count(),
			uniqueCount:       mm.UniqueCount(),
			passageSample:     view.passageSample,
			sessionUniqueVecs: sessionUniqueVecs,
			sessionMeans:      view.sessionMeans,
		}
	}
	return nil
}

func (h *sidecarHandle) acquire() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	if h.retired || h.closed || h.refs <= 0 || h.mmap == nil {
		h.mu.Unlock()
		return false
	}
	h.refs++
	h.mu.Unlock()
	return true
}

func (h *sidecarHandle) release() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	if h.refs <= 0 {
		h.mu.Unlock()
		return nil
	}
	h.refs--
	shouldClose := h.refs == 0 && !h.closed && h.mmap != nil
	if shouldClose {
		h.closed = true
		h.clearCachedViewsLocked()
	}
	h.mu.Unlock()
	if shouldClose {
		return h.mmap.Close()
	}
	return nil
}

func (h *sidecarHandle) retire() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	if h.retired {
		h.mu.Unlock()
		return nil
	}
	h.retired = true
	h.refs--
	shouldClose := h.refs == 0 && !h.closed && h.mmap != nil
	if shouldClose {
		h.closed = true
		h.clearCachedViewsLocked()
	}
	h.mu.Unlock()
	if shouldClose {
		return h.mmap.Close()
	}
	return nil
}

func (h *sidecarHandle) clearCachedViewsLocked() {
	h.passageSample = nil
	h.sessionUniqueVecs = nil
	h.sessionMeans = nil
	h.meanVecMu.Lock()
	h.meanVecCache = nil
	h.meanVecMu.Unlock()
}

func (h *sidecarHandle) isClosed() bool {
	if h == nil {
		return true
	}
	h.mu.Lock()
	c := h.closed
	h.mu.Unlock()
	return c
}

func userConfigFileStamp() string {
	p := userconfig.Path()
	if p == "" {
		return ""
	}
	fi, err := os.Stat(p)
	if err != nil {
		return p + ":missing"
	}
	return p + ":" + fi.ModTime().UTC().Format(time.RFC3339Nano) + ":" + strconv.FormatInt(fi.Size(), 10)
}

func (e *Engine) loadUserConfigCached() userconfig.Config {
	stamp := userConfigFileStamp()
	e.semMu.Lock()
	if stamp != "" && e.cfgFileStamp == stamp {
		cfg := e.cachedUserCfg
		e.semMu.Unlock()
		return cfg
	}
	e.semMu.Unlock()

	cfg := userconfig.Load()
	e.semMu.Lock()
	e.cfgFileStamp = stamp
	e.cachedUserCfg = cfg
	e.semMu.Unlock()
	return cfg
}

func defaultQueryPrefixForModel(modelName string) string {
	low := strings.ToLower(strings.TrimSpace(modelName))
	if strings.Contains(low, "omni-small-retrieval") ||
		strings.Contains(low, "omni-embed") ||
		strings.Contains(low, "jina-embeddings-v5") {
		return "Query: "
	}
	return ""
}

func wantsEmbedInputType(endpoint, modelName string) bool {
	u := strings.ToLower(endpoint)
	m := strings.ToLower(modelName)
	return strings.Contains(u, "integrate.api.nvidia.com") ||
		strings.HasPrefix(m, "nvidia/") ||
		strings.Contains(m, "nemotron") ||
		strings.Contains(m, "nv-embed")
}

func resolveEmbedAPIKey(endpoint, cfgKey string) string {
	if key := os.Getenv("DEJA_EMBED_KEY"); key != "" {
		return key
	}
	if cfgKey != "" {
		return cfgKey
	}
	parsed, err := url.Parse(endpoint)
	if err == nil && strings.EqualFold(parsed.Scheme, "https") && strings.EqualFold(parsed.Hostname(), "api.openai.com") {
		return os.Getenv("OPENAI_API_KEY")
	}
	return ""
}

func (e *Engine) resolveEmbedSettings(h *sidecarHandle) (embedSettings, bool) {
	if h == nil || h.dim <= 0 || embed.Disabled() {
		return embedSettings{}, false
	}
	if os.Getenv("DEJA_EMBED_OFF") == "1" {
		return embedSettings{}, false
	}
	ucfg := e.loadUserConfigCached()
	if _, offSet := os.LookupEnv("DEJA_EMBED_OFF"); !offSet && ucfg.Embed.Off != nil && *ucfg.Embed.Off {
		return embedSettings{}, false
	}

	endpoint := strings.TrimSpace(os.Getenv("DEJA_EMBED_URL"))
	if endpoint == "" {
		endpoint = strings.TrimSpace(ucfg.Embed.URL)
	}
	if endpoint == "" || strings.EqualFold(endpoint, "off") {
		return embedSettings{}, false
	}

	modelName := strings.TrimSpace(os.Getenv("DEJA_EMBED_MODEL"))
	if modelName == "" {
		modelName = strings.TrimSpace(ucfg.Embed.Model)
	}
	if modelName == "" {
		modelName = h.baseModel
	}
	if modelName == "" {
		return embedSettings{}, false
	}
	if h.baseModel != "" && !strings.EqualFold(modelName, h.baseModel) {
		return embedSettings{}, false
	}
	passagePrefix := os.Getenv("DEJA_EMBED_PASSAGE_PREFIX")
	if passagePrefix == "" {
		passagePrefix = ucfg.Embed.PassagePrefix
	}
	if passagePrefix != "" && h.docPrefix != "" && passagePrefix != h.docPrefix {
		return embedSettings{}, false
	}

	queryPrefix := os.Getenv("DEJA_EMBED_QUERY_PREFIX")
	if queryPrefix == "" {
		queryPrefix = ucfg.Embed.QueryPrefix
	}
	if queryPrefix == "" {
		if strings.HasSuffix(strings.TrimRight(h.docPrefix, " "), "Document:") {
			queryPrefix = "Query: "
		} else {
			queryPrefix = defaultQueryPrefixForModel(modelName)
		}
	}

	return embedSettings{
		url:           endpoint,
		model:         modelName,
		apiKey:        resolveEmbedAPIKey(endpoint, ucfg.Embed.APIKey),
		queryPrefix:   queryPrefix,
		sendInputType: wantsEmbedInputType(endpoint, modelName),
	}, true
}

func isMultiCharSemanticQuery(pq ParsedQuery) bool {
	if len(pq.Terms) == 0 && len(pq.Phrases) == 0 {
		return false
	}
	for _, p := range pq.Phrases {
		if utf8.RuneCountInString(strings.TrimSpace(p)) >= 2 {
			return true
		}
	}
	for _, t := range pq.Terms {
		if utf8.RuneCountInString(strings.TrimSpace(t)) >= 2 {
			return true
		}
	}
	return false
}

func (e *Engine) getQueryVecCache(key string) ([]float32, bool) {
	e.semMu.Lock()
	defer e.semMu.Unlock()
	for i := range e.queryVecCache {
		if e.queryVecCache[i].key == key {
			hit := e.queryVecCache[i]
			copy(e.queryVecCache[i:], e.queryVecCache[i+1:])
			e.queryVecCache[len(e.queryVecCache)-1] = hit
			return hit.vec, true
		}
	}
	return nil, false
}

func (e *Engine) putQueryVecCache(key string, vec []float32) {
	e.semMu.Lock()
	defer e.semMu.Unlock()
	for i := range e.queryVecCache {
		if e.queryVecCache[i].key == key {
			e.queryVecCache[i].vec = vec
			return
		}
	}
	if len(e.queryVecCache) >= queryVecCacheCap {
		copy(e.queryVecCache, e.queryVecCache[1:])
		e.queryVecCache = e.queryVecCache[:len(e.queryVecCache)-1]
	}
	e.queryVecCache = append(e.queryVecCache, queryVecCacheEntry{key: key, vec: vec})
}

func (e *Engine) isBreakerOpen(endpoint string) bool {
	now := e.now()
	e.semMu.Lock()
	open := e.breakerURL == endpoint && !e.breakerUntil.IsZero() && now.Before(e.breakerUntil)
	e.semMu.Unlock()
	return open
}

func (e *Engine) tripBreaker(endpoint string, d time.Duration) {
	until := e.now().Add(d)
	e.semMu.Lock()
	e.breakerURL = endpoint
	e.breakerUntil = until
	e.semMu.Unlock()
}

func (e *Engine) clearBreaker(endpoint string) {
	e.semMu.Lock()
	if e.breakerURL == endpoint {
		e.breakerUntil = time.Time{}
	}
	e.semMu.Unlock()
}

func (e *Engine) getEmbedHTTPClient() *http.Client {
	e.semMu.Lock()
	if e.embedHTTP == nil {
		e.embedHTTP = newEmbedHTTPClient()
	}
	c := e.embedHTTP
	e.semMu.Unlock()
	return c
}

func clipSemanticQuery(raw string) string {
	redacted, _ := redact.Text(raw)
	norm := strings.Join(strings.Fields(redacted), " ")
	if norm == "" {
		return ""
	}
	if utf8.RuneCountInString(norm) <= maxSemanticQueryRunes {
		return norm
	}
	rs := []rune(norm)
	return strings.TrimSpace(string(rs[:maxSemanticQueryRunes]))
}

func (e *Engine) getSemCosineCache(key string) (semCosineCacheEntry, bool) {
	e.semMu.Lock()
	defer e.semMu.Unlock()
	for i := range e.semCosineCache {
		if e.semCosineCache[i].key == key {
			hit := e.semCosineCache[i]
			copy(e.semCosineCache[i:], e.semCosineCache[i+1:])
			e.semCosineCache[len(e.semCosineCache)-1] = hit
			return hit, true
		}
	}
	return semCosineCacheEntry{}, false
}

func (e *Engine) putSemCosineCache(entry semCosineCacheEntry) {
	e.semMu.Lock()
	defer e.semMu.Unlock()
	for i := range e.semCosineCache {
		if e.semCosineCache[i].key == entry.key {
			e.semCosineCache[i] = entry
			return
		}
	}
	if len(e.semCosineCache) >= semCosineCacheCap {
		copy(e.semCosineCache, e.semCosineCache[1:])
		e.semCosineCache = e.semCosineCache[:len(e.semCosineCache)-1]
	}
	e.semCosineCache = append(e.semCosineCache, entry)
}

func (e *Engine) fetchQueryVector(h *sidecarHandle, pq ParsedQuery) ([]float32, bool) {
	if h == nil || !isMultiCharSemanticQuery(pq) {
		return nil, false
	}
	settings, ok := e.resolveEmbedSettings(h)
	if !ok {
		return nil, false
	}
	normQuery := clipSemanticQuery(pq.FreeText)
	if normQuery == "" {
		return nil, false
	}
	cacheKey := settings.url + "\x00" + settings.model + "\x00" + settings.queryPrefix + "\x00" + normQuery
	return e.fetchQueryVectorResolved(h, settings, normQuery, cacheKey, false, false)
}

func (e *Engine) fetchQueryVectorResolved(h *sidecarHandle, settings embedSettings, normQuery, cacheKey string, strongLexical, cacheOnly bool) ([]float32, bool) {
	return e.fetchQueryVectorResolvedContext(context.Background(), h, settings, normQuery, cacheKey, strongLexical, cacheOnly, false)
}

func (e *Engine) fetchQueryVectorResolvedContext(ctx context.Context, h *sidecarHandle, settings embedSettings, normQuery, cacheKey string, strongLexical, cacheOnly, warmOnMiss bool) ([]float32, bool) {
	if cached, hit := e.getQueryVecCache(cacheKey); hit && len(cached) == h.dim {
		return cached, true
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	if cacheOnly {
		if warmOnMiss && !e.isBreakerOpen(settings.url) {
			e.maybeWarmQueryVectorAsync(h.dim, settings, normQuery, cacheKey)
		}
		return nil, false
	}
	if e.isBreakerOpen(settings.url) {
		return nil, false
	}

	timeout, tripOnTimeout := semanticEmbedTimeoutFor(strongLexical)
	vec, status, err := e.requestQueryEmbeddingContext(ctx, settings, settings.queryPrefix+normQuery, timeout)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, false
		}
		if errors.Is(err, context.DeadlineExceeded) {
			if tripOnTimeout {
				e.tripBreaker(settings.url, semanticTimeoutCooldown)
			} else {
				e.maybeWarmQueryVectorAsync(h.dim, settings, normQuery, cacheKey)
			}
		} else if status == 0 || status >= 500 || status == http.StatusTooManyRequests {
			e.tripBreaker(settings.url, semanticBreakerCooldown)
		}
		return nil, false
	}
	if len(vec) != h.dim || !isValidVector(vec) {
		return nil, false
	}
	e.clearBreaker(settings.url)
	e.putQueryVecCache(cacheKey, vec)
	return vec, true
}

func (e *Engine) maybeWarmQueryVectorAsync(dim int, settings embedSettings, normQuery, cacheKey string) {
	if strings.TrimSpace(os.Getenv("DEJA_SERVE_EMBED_TIMEOUT_MS")) != "" || e.semBgSem == nil {
		return
	}
	e.mu.RLock()
	if e.closed {
		e.mu.RUnlock()
		return
	}
	select {
	case e.semBgSem <- struct{}{}:
	default:
		e.mu.RUnlock()
		return
	}
	e.bgWG.Add(1)
	e.mu.RUnlock()
	go func() {
		defer e.bgWG.Done()
		defer func() { <-e.semBgSem }()
		e.mu.RLock()
		isClosed := e.closed
		e.mu.RUnlock()
		if isClosed || e.isBreakerOpen(settings.url) {
			return
		}
		vec, status, err := e.requestQueryEmbedding(settings, settings.queryPrefix+normQuery, asyncSemanticWarmLimit)
		if err != nil {
			if !errors.Is(err, context.DeadlineExceeded) && (status == 0 || status >= 500 || status == http.StatusTooManyRequests) {
				e.tripBreaker(settings.url, semanticBreakerCooldown)
			}
			return
		}
		if len(vec) == dim && isValidVector(vec) {
			e.clearBreaker(settings.url)
			e.putQueryVecCache(cacheKey, vec)
		}
	}()
}

func (e *Engine) requestQueryEmbedding(settings embedSettings, input string, timeout time.Duration) ([]float32, int, error) {
	return e.requestQueryEmbeddingContext(context.Background(), settings, input, timeout)
}

func (e *Engine) requestQueryEmbeddingContext(parentCtx context.Context, settings embedSettings, input string, timeout time.Duration) ([]float32, int, error) {
	payload := map[string]any{
		"model": settings.model,
		"input": []string{input},
	}
	if settings.sendInputType {
		payload["input_type"] = "query"
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}

	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, settings.url, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if settings.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+settings.apiKey)
	}

	resp, err := e.getEmbedHTTPClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil, resp.StatusCode, errors.New("embedding status error")
	}

	var out struct {
		Embeddings [][]float32 `json:"embeddings"`
		Data       []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512<<10)).Decode(&out); err != nil {
		return nil, resp.StatusCode, err
	}
	if len(out.Embeddings) > 0 && len(out.Embeddings[0]) > 0 {
		return out.Embeddings[0], resp.StatusCode, nil
	}
	if len(out.Data) > 0 && len(out.Data[0].Embedding) > 0 {
		return out.Data[0].Embedding, resp.StatusCode, nil
	}
	return nil, resp.StatusCode, errors.New("empty embedding vector")
}

func isValidVector(v []float32) bool {
	var normSq float64
	for _, x := range v {
		fx := float64(x)
		if math.IsNaN(fx) || math.IsInf(fx, 0) {
			return false
		}
		normSq += fx * fx
	}
	return normSq > 0 && !math.IsInf(normSq, 0)
}

func (h *sidecarHandle) passageCosineSample(q []float32) []float64 {
	if h == nil || len(h.passageSample) == 0 || len(q) == 0 {
		return nil
	}
	var qSum, qNormSq float64
	for _, x := range q {
		fx := float64(x)
		qSum += fx
		qNormSq += fx * fx
	}
	if qNormSq <= 0 || math.IsNaN(qNormSq) || math.IsInf(qNormSq, 0) {
		return nil
	}
	out := make([]float64, 0, len(h.passageSample))
	for _, row := range h.passageSample {
		c := cosineAsymUINT8Row(q, qSum, qNormSq, row.codes, row.minVal, row.maxVal)
		if !math.IsNaN(c) && !math.IsInf(c, 0) {
			out = append(out, c)
		}
	}
	return out
}

func cosineAsymUINT8Row(q []float32, qSum, qNormSq float64, codes []uint8, minVal, maxVal float32) float64 {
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

func (e *Engine) lookupSemanticHitsContext(ctx context.Context, snap *catalogSnapshot, pq ParsedQuery, eligibleByKey map[string]*catalogEntry, strongLexical, cacheOnly, warmOnMiss bool) map[string]semanticHit {
	if snap == nil || snap.vec == nil || snap.vec.count == 0 || !isMultiCharSemanticQuery(pq) {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil
	}
	settings, ok := e.resolveEmbedSettings(snap.vec)
	if !ok {
		return nil
	}
	normQuery := clipSemanticQuery(pq.FreeText)
	if normQuery == "" {
		return nil
	}
	if utf8.RuneCountInString(normQuery) < 3 {
		cacheOnly = true
		warmOnMiss = false
	}
	vecCacheKey := settings.url + "\x00" + settings.model + "\x00" + settings.queryPrefix + "\x00" + normQuery
	cosineCacheKey := snap.vec.stamp + "\x00" + vecCacheKey
	if cachedEntry, hit := e.getSemCosineCache(cosineCacheKey); hit {
		return materializeSemanticHits(cachedEntry, eligibleByKey)
	}

	qVec, ok := e.fetchQueryVectorResolvedContext(ctx, snap.vec, settings, normQuery, vecCacheKey, strongLexical, cacheOnly, warmOnMiss)
	if !ok {
		return nil
	}
	if !snap.vec.acquire() {
		return nil
	}
	var rawCosines map[string]float64
	var passageSample []float64
	var bgMed, bgSigma float64
	var hasMmapBG bool
	corpusSigma := snap.vec.corpusSigma
	isDJV3 := snap.vec.isDJV3
	sessionUniqueVecs := snap.vec.sessionUniqueVecs
	func() {
		defer func() { _ = snap.vec.release() }()
		rawCosines = snap.vec.mmap.MaxSessionCosines(qVec, nil)
		if len(snap.vec.passageSample) > 0 {
			passageSample = snap.vec.passageCosineSample(qVec)
		} else {
			bgMed, bgSigma, _ = snap.vec.mmap.QueryBackground(qVec)
			hasMmapBG = bgSigma > 0 && !math.IsNaN(bgSigma) && !math.IsInf(bgSigma, 0)
		}
	}()

	if len(rawCosines) == 0 {
		return nil
	}
	entry, valid := buildSemCosineCacheEntryWithBG(cosineCacheKey, rawCosines, passageSample, corpusSigma, sessionUniqueVecs, isDJV3, snap.byKey, bgMed, bgSigma, hasMmapBG)
	if !valid {
		return nil
	}
	e.putSemCosineCache(entry)
	return materializeSemanticHits(entry, eligibleByKey)
}

func buildSemCosineCacheEntry(cacheKey string, rawCosines map[string]float64, passageSample []float64, corpusSigma float64, sessionUniqueVecs map[string]int, isDJV3 bool, catalogByKey map[string]*catalogEntry) (semCosineCacheEntry, bool) {
	return buildSemCosineCacheEntryWithBG(cacheKey, rawCosines, passageSample, corpusSigma, sessionUniqueVecs, isDJV3, catalogByKey, 0, 0, false)
}

func buildSemCosineCacheEntryWithBG(cacheKey string, rawCosines map[string]float64, passageSample []float64, corpusSigma float64, sessionUniqueVecs map[string]int, isDJV3 bool, catalogByKey map[string]*catalogEntry, bgMed, bgSigma float64, hasMmapBG bool) (semCosineCacheEntry, bool) {
	_ = isDJV3
	n := len(rawCosines)
	if n == 0 {
		return semCosineCacheEntry{}, false
	}
	keys := make([]string, 0, n)
	for k, c := range rawCosines {
		if !math.IsNaN(c) && !math.IsInf(c, 0) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return semCosineCacheEntry{}, false
	}
	slices.Sort(keys)

	var med, sigmaEB float64
	if hasMmapBG {
		med = bgMed
		sigmaEB = bgSigma
		if math.IsNaN(med) || math.IsInf(med, 0) {
			med = 0
		}
	} else {
		// Measure background null over unique passages when available, falling back
		// to rawCosines only if passageSample is empty (e.g. toy unit tests).
		sample := passageSample
		if len(sample) < semanticMinSample && len(keys) >= semanticMinSample {
			stride := max(1, len(keys)/semanticSampleCap)
			sample = make([]float64, 0, min(len(keys), semanticSampleCap))
			for i := 0; i < len(keys) && len(sample) < semanticSampleCap; i += stride {
				sample = append(sample, rawCosines[keys[i]])
			}
		}

		sigmaQ := 0.0
		nSample := len(sample)
		if nSample >= semanticMinSample {
			med = medianFloat64(sample)
			devs := make([]float64, nSample)
			for i, c := range sample {
				devs[i] = math.Abs(c - med)
			}
			sigmaQ = semanticMADToSigma * medianFloat64(devs)
		}
		if math.IsNaN(med) || math.IsInf(med, 0) {
			med = 0
		}
		if math.IsNaN(sigmaQ) || math.IsInf(sigmaQ, 0) {
			sigmaQ = 0
		}

		// Consistent SD units: MmapSidecar.CorpusSigma() returns SD units (1.4826 * MAD)
		// across both DJV2 and DJV3.
		sigmaPrior := corpusSigma
		if !(sigmaPrior > 0) || math.IsNaN(sigmaPrior) || math.IsInf(sigmaPrior, 0) {
			sigmaPrior = max(semanticFallbackSlope*(1.0-med), semanticFallbackFloor)
		}

		// Empirical-Bayes convex variance shrinkage (never quadrature sum!).
		w := 0.0
		if nSample >= semanticMinSample {
			w = float64(nSample) / float64(nSample+64)
		}
		sigmaEB = math.Sqrt(w*sigmaQ*sigmaQ + (1.0-w)*sigmaPrior*sigmaPrior)
	}
	if !(sigmaEB > 0) || math.IsNaN(sigmaEB) || math.IsInf(sigmaEB, 0) {
		sigmaEB = max(semanticFallbackSlope*(1.0-med), semanticFallbackFloor)
	}

	// Session-level EVT threshold (zero multiplicity double-counting since Šidák
	// already normalizes each session's M_uniq,s draws to a 1-draw equivalent).
	tau := math.Sqrt(2.0 * math.Log(float64(max(len(keys), 2))))
	if sigmaEB <= 0 || tau <= 0 {
		return semCosineCacheEntry{}, false
	}

	cands := make([]semRawCand, 0, 32)
	maxExcess := 0.0
	for _, k := range keys {
		if len(catalogByKey) > 0 && catalogByKey[k] == nil {
			continue
		}
		cos := rawCosines[k]
		if cos < semanticMinCosine {
			continue
		}
		zRaw := (cos - med) / sigmaEB
		if zRaw <= 0 || math.IsNaN(zRaw) || math.IsInf(zRaw, 0) {
			continue
		}
		mUniq := max(1, sessionUniqueVecs[k])
		zAdj := zRaw
		if mUniq > 1 {
			zAdj = math.Sqrt(max(0.0, zRaw*zRaw-2.0*math.Log(float64(mUniq))))
		}
		excess := zAdj - semanticTailOnset*tau
		if excess <= 0 {
			continue
		}
		if excess > maxExcess {
			maxExcess = excess
		}
		cands = append(cands, semRawCand{key: k, cos: cos, z: zAdj, excess: excess})
	}

	slices.SortFunc(cands, func(a, b semRawCand) int {
		if c := cmp.Compare(b.excess, a.excess); c != 0 {
			return c
		}
		if c := cmp.Compare(b.cos, a.cos); c != 0 {
			return c
		}
		return strings.Compare(a.key, b.key)
	})

	return semCosineCacheEntry{
		key:       cacheKey,
		tau:       tau,
		maxExcess: maxExcess,
		cands:     cands,
	}, true
}

func materializeSemanticHits(entry semCosineCacheEntry, eligibleByKey map[string]*catalogEntry) map[string]semanticHit {
	if len(entry.cands) == 0 {
		return nil
	}
	ramp := max(semanticTailRamp*entry.tau, entry.maxExcess)
	zRescueFloor := max(semanticRescueTauShare*entry.tau, semanticRescueZFloor)
	out := make(map[string]semanticHit, min(len(entry.cands), 64))
	eligibleRank := 0
	for i, c := range entry.cands {
		if len(eligibleByKey) > 0 && eligibleByKey[c.key] == nil {
			continue
		}
		eligibleRank++
		globalRank := i + 1
		ev := min(c.excess/ramp, 1.0)
		rrf := 60.0 / (60.0 + float64(globalRank))
		canRescue := eligibleRank <= maxSemanticRescue && c.cos >= semanticRescueMinCosine && c.z >= zRescueFloor
		out[c.key] = semanticHit{
			cos:       c.cos,
			z:         c.z,
			ev:        ev,
			rrf:       rrf,
			rank:      eligibleRank,
			canRescue: canRescue,
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func medianFloat64(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	cp := slices.Clone(xs)
	sort.Float64s(cp)
	m := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[m]
	}
	return 0.5 * (cp[m-1] + cp[m])
}

// sessionMeanVectors computes L2-normalized mean episode vectors for wantedKeys
// using the pre-parsed in-memory view in sidecarHandle with ZERO os.Open or ReadAt
// syscalls, caching decoded vectors on h for subsequent calls.
func (h *sidecarHandle) sessionMeanVectors(dir string, wantedKeys map[string]bool) map[string][]float32 {
	if len(wantedKeys) == 0 {
		return nil
	}
	if h == nil {
		return loadDJV2SessionMeanVectors(dir, wantedKeys)
	}
	h.mu.Lock()
	closed := h.closed
	isDJV3 := h.isDJV3
	dim := h.dim
	means := h.sessionMeans
	h.mu.Unlock()
	if closed || dim <= 0 {
		return nil
	}
	if len(means) == 0 {
		if isDJV3 {
			if !h.acquire() {
				return nil
			}
			defer func() { _ = h.release() }()
			h.meanVecMu.Lock()
			if h.meanVecCache == nil {
				h.meanVecCache = make(map[string][]float32, min(len(wantedKeys), 256))
			}
			out := make(map[string][]float32, len(wantedKeys))
			var missing map[string]bool
			for k, want := range wantedKeys {
				if !want {
					continue
				}
				if vec, ok := h.meanVecCache[k]; ok {
					out[k] = vec
					continue
				}
				if missing == nil {
					missing = make(map[string]bool)
				}
				missing[k] = true
			}
			h.meanVecMu.Unlock()
			if len(missing) > 0 {
				computed := h.mmap.SessionMeanVectors(missing)
				if len(computed) > 0 {
					h.meanVecMu.Lock()
					for k, vec := range computed {
						h.meanVecCache[k] = vec
						out[k] = vec
					}
					h.meanVecMu.Unlock()
				}
			}
			if len(out) == 0 {
				return nil
			}
			return out
		}
		return nil
	}

	out := make(map[string][]float32, min(len(wantedKeys), len(means)))
	h.meanVecMu.Lock()
	defer h.meanVecMu.Unlock()
	if h.meanVecCache == nil {
		h.meanVecCache = make(map[string][]float32, min(len(wantedKeys), 256))
	}
	for k, want := range wantedKeys {
		if !want {
			continue
		}
		if vec, ok := h.meanVecCache[k]; ok {
			out[k] = vec
			continue
		}
		row, ok := means[k]
		if !ok {
			continue
		}
		var vec []float32
		if len(row.exact) == dim {
			vec = row.exact
		} else if len(row.codes) == dim {
			vec = make([]float32, dim)
			dequantizeDJV2Row(row.codes, row.minVal, row.maxVal, vec)
		}
		if len(vec) == dim {
			h.meanVecCache[k] = vec
			out[k] = vec
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (h *sidecarHandle) clearMeanVecCache() {
	if h == nil {
		return
	}
	h.meanVecMu.Lock()
	h.meanVecCache = nil
	h.meanVecMu.Unlock()
}

func (h *sidecarHandle) adviseCold() {
	if h == nil || !h.acquire() {
		return
	}
	defer func() { _ = h.release() }()
	if h.mmap != nil {
		h.mmap.AdviseCold()
	}
}

// loadDJV2SessionMeanVectors computes L2-normalized mean episode vectors from
// Path(dir) (+ WALPath(dir)) strictly for session keys in wantedKeys using a
// single sequential buffered pass (zero per-vid ReadAt syscalls).
func loadDJV2SessionMeanVectors(dir string, wantedKeys map[string]bool) map[string][]float32 {
	dir = strings.TrimSpace(dir)
	if dir == "" || len(wantedKeys) == 0 {
		return nil
	}
	r, cleanup, enc, ok := openSidecarStream(dir, embed.Path(dir))
	if !ok {
		return nil
	}
	defer cleanup()

	br := bufio.NewReaderSize(r, 256<<10)
	var hdr [14]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil
	}
	magic := [4]byte(hdr[:4])
	if magic == djv3FileMagic {
		cleanup()
		mm, err := embed.OpenMmapCached(dir)
		if err != nil {
			return nil
		}
		defer func() { _ = mm.Close() }()
		if mm.Format() == "DJV1" {
			return nil
		}
		return mm.SessionMeanVectors(wantedKeys)
	}
	if magic != djv2FileMagic {
		return nil
	}
	ver := binary.LittleEndian.Uint16(hdr[4:6])
	dim := int(binary.LittleEndian.Uint16(hdr[6:8]))
	qkind := hdr[8]
	if ver < 1 || ver > 3 || dim <= 0 || dim > 16384 || qkind != 1 {
		return nil
	}
	pos := int64(14)

	storedModel, ok := readStreamString(br, &pos)
	if !ok {
		return nil
	}
	if _, ok := readStreamString(br, &pos); !ok {
		return nil
	}

	var countsB [32]byte
	if _, err := io.ReadFull(br, countsB[:]); err != nil {
		return nil
	}
	pos += 32

	count64 := binary.LittleEndian.Uint64(countsB[0:8])
	unique64 := binary.LittleEndian.Uint64(countsB[16:24])
	keyCount := int(binary.LittleEndian.Uint32(countsB[24:28]))
	keyArenaLen := int(binary.LittleEndian.Uint32(countsB[28:32]))
	if count64 > 10_000_000 || unique64 > count64 || keyCount < 0 || keyCount > int(count64) || keyArenaLen < 0 || keyArenaLen > 128<<20 {
		return nil
	}
	count := int(count64)
	unique := int(unique64)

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

	if count > 0 && unique > 0 && keyCount > 0 {
		keyLensB := make([]byte, keyCount*2)
		if _, err := io.ReadFull(br, keyLensB); err != nil {
			return nil
		}
		pos += int64(len(keyLensB))

		keyArenaB := make([]byte, keyArenaLen)
		if _, err := io.ReadFull(br, keyArenaB); err != nil {
			return nil
		}
		pos += int64(len(keyArenaB))

		wantedKidToKey := make(map[uint32]string, min(len(wantedKeys), keyCount))
		kOff := 0
		for i := range keyCount {
			kl := int(binary.LittleEndian.Uint16(keyLensB[i*2 : i*2+2]))
			if kOff+kl > len(keyArenaB) {
				return nil
			}
			k := string(keyArenaB[kOff : kOff+kl])
			kOff += kl
			if wantedKeys[k] {
				wantedKidToKey[uint32(i)] = k //nolint:gosec // bounded by keyCount
			}
		}
		if kOff != len(keyArenaB) {
			return nil
		}
		// Skip offsets (8B), idents (8B), hashes (16B) = 32B per record.
		if !discardStreamN(br, int64(count)*32, &pos) {
			return nil
		}

		if len(wantedKidToKey) > 0 {
			keyIDsB := make([]byte, count*4)
			if _, err := io.ReadFull(br, keyIDsB); err != nil {
				return nil
			}
			pos += int64(len(keyIDsB))

			vecIDsB := make([]byte, count*4)
			if _, err := io.ReadFull(br, vecIDsB); err != nil {
				return nil
			}
			pos += int64(len(vecIDsB))

			if rem := pos % djv2AlignBytes; rem != 0 {
				if !discardStreamN(br, djv2AlignBytes-rem, &pos) {
					return nil
				}
			}

			pairs := make([]uint64, 0, min(count, len(wantedKidToKey)*8))
			for i := range count {
				kid := binary.LittleEndian.Uint32(keyIDsB[i*4 : i*4+4])
				if _, match := wantedKidToKey[kid]; !match {
					continue
				}
				vid := binary.LittleEndian.Uint32(vecIDsB[i*4 : i*4+4])
				if int(vid) >= unique {
					continue
				}
				pairs = append(pairs, (uint64(vid)<<32)|uint64(kid))
			}
			slices.Sort(pairs)
			uniqPairs := pairs[:0]
			for _, p := range pairs {
				if len(uniqPairs) > 0 && uniqPairs[len(uniqPairs)-1] == p {
					continue
				}
				uniqPairs = append(uniqPairs, p)
			}

			if len(uniqPairs) > 0 {
				minMaxB := make([]byte, unique*8)
				if _, err := io.ReadFull(br, minMaxB); err == nil {
					pos += int64(len(minMaxB))
					codeBuf := make([]byte, dim)
					vals := make([]float32, dim)
					curVid := 0
					pIdx := 0
					for pIdx < len(uniqPairs) {
						targetVid := int(uniqPairs[pIdx] >> 32)
						if targetVid > curVid {
							if !discardStreamN(br, int64(targetVid-curVid)*int64(dim), &pos) {
								break
							}
							curVid = targetVid
						}
						if _, err := io.ReadFull(br, codeBuf); err != nil {
							break
						}
						pos += int64(dim)
						curVid++
						mn := math.Float32frombits(binary.LittleEndian.Uint32(minMaxB[targetVid*8 : targetVid*8+4]))
						mx := math.Float32frombits(binary.LittleEndian.Uint32(minMaxB[targetVid*8+4 : targetVid*8+8]))
						dequantizeDJV2Row(codeBuf, mn, mx, vals)
						for pIdx < len(uniqPairs) && int(uniqPairs[pIdx]>>32) == targetVid {
							kid := uint32(uniqPairs[pIdx])
							if key, ok := wantedKidToKey[kid]; ok {
								addNormalized(key, vals)
							}
							pIdx++
						}
					}
				}
			}
		}
	}

	if !enc {
		accumulateDJW2WAL(embed.WALPath(dir), storedModel, dim, wantedKeys, addNormalized)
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
		if normSq <= 0 {
			continue
		}
		inv := 1.0 / math.Sqrt(normSq)
		vec := make([]float32, dim)
		for i, v := range acc {
			vec[i] = float32(v * inv)
		}
		out[key] = vec
	}
	return out
}

func quantizeDJV2Row(vals []float32, dst []byte) (minVal, maxVal float32) {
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

func dequantizeDJV2Row(codes []byte, minVal, maxVal float32, dst []float32) {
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

func readDJW2WAL(walPath, wantModel string, wantDim int, fn func(key string, textHash [16]byte, vals []float32)) {
	data, err := os.ReadFile(walPath)
	if err != nil || len(data) < 12 || [4]byte(data[:4]) != djw2FileMagic {
		return
	}
	ver := binary.LittleEndian.Uint16(data[4:6])
	dim := int(binary.LittleEndian.Uint16(data[6:8]))
	if ver != 1 || dim != wantDim {
		return
	}
	r := bytes.NewReader(data[8:])
	readStr := func(br *bytes.Reader) (string, bool) {
		var lb [4]byte
		if _, err := io.ReadFull(br, lb[:]); err != nil {
			return "", false
		}
		n := int(binary.LittleEndian.Uint32(lb[:]))
		if n < 0 || n > 1<<20 || n > br.Len() {
			return "", false
		}
		sb := make([]byte, n)
		if _, err := io.ReadFull(br, sb); err != nil {
			return "", false
		}
		return string(sb), true
	}
	modelName, ok := readStr(r)
	if !ok || (wantModel != "" && modelName != wantModel) {
		return
	}
	codeBuf := make([]byte, dim)
	vals := make([]float32, dim)
	for r.Len() >= 12 {
		var fhdr [12]byte
		if _, err := io.ReadFull(r, fhdr[:]); err != nil || [4]byte(fhdr[:4]) != dwalFrameTag {
			return
		}
		flen := int(binary.LittleEndian.Uint32(fhdr[4:8]))
		wantCRC := binary.LittleEndian.Uint32(fhdr[8:12])
		if flen < 0 || flen > r.Len() {
			return
		}
		body := make([]byte, flen)
		if _, err := io.ReadFull(r, body); err != nil || crc32.ChecksumIEEE(body) != wantCRC {
			return
		}
		br := bytes.NewReader(body)
		if _, ok := readStr(br); !ok || br.Len() < 12 {
			return
		}
		var b12 [12]byte
		_, _ = io.ReadFull(br, b12[:])
		n := int(binary.LittleEndian.Uint32(b12[8:12]))
		if n < 0 || n > 1_000_000 {
			return
		}
		for range n {
			if br.Len() < 8+8+16+4 {
				return
			}
			var offIdent [16]byte
			_, _ = io.ReadFull(br, offIdent[:])
			var th [16]byte
			_, _ = io.ReadFull(br, th[:])
			key, ok := readStr(br)
			if !ok || br.Len() < 8+dim {
				return
			}
			var mm [8]byte
			_, _ = io.ReadFull(br, mm[:])
			_, _ = io.ReadFull(br, codeBuf)
			mn := math.Float32frombits(binary.LittleEndian.Uint32(mm[0:4]))
			mx := math.Float32frombits(binary.LittleEndian.Uint32(mm[4:8]))
			dequantizeDJV2Row(codeBuf, mn, mx, vals)
			fn(key, th, vals)
		}
	}
}

func accumulateDJW2WAL(walPath, wantModel string, wantDim int, wantedKeys map[string]bool, addFn func(string, []float32)) {
	readDJW2WAL(walPath, wantModel, wantDim, func(key string, _ [16]byte, vals []float32) {
		if wantedKeys[key] {
			addFn(key, vals)
		}
	})
}
