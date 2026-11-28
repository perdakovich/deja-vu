package serve

import (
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
)

const (
	queryVecCacheCap           = 64
	semCosineCacheCap          = 64
	defaultSemanticProbeLimit  = 150 * time.Millisecond
	defaultSemanticRescueLimit = 4500 * time.Millisecond
	semanticBreakerCooldown    = 15 * time.Second
	semanticTimeoutCooldown    = 3 * time.Second
	maxSemanticQueryRunes      = 1024
	maxSemanticRescue          = 20
	semanticSampleCap          = 512
	semanticMinSample          = 5
	semanticMADToSigma         = 1.4826
	semanticFallbackSlope      = 0.085
	semanticFallbackFloor      = 0.015
	semanticTailOnset          = 0.75
	semanticTailRamp           = 0.375
	semanticMinCosine          = 0.28
	semanticRescueMinCosine    = 0.31
	semanticRescueTauShare     = 0.82
	semanticRescueZFloor       = 2.45
	crossLingualTopicCosine    = 0.84
	djv2AlignBytes             = 64
)

var (
	djv2FileMagic = [4]byte{'D', 'J', 'V', '2'}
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

// sidecarHandle manages a reference-counted mmap-backed DJV2 vector sidecar so
// concurrent Search calls never race with ReloadIfStale or Close unmapping.
type sidecarHandle struct {
	mu      sync.Mutex
	refs    int
	retired bool
	closed  bool

	mmap        *embed.MmapSidecar
	stamp       string
	storedModel string
	baseModel   string
	docPrefix   string
	dim         int
	corpusSigma float64
	count       int
	uniqueCount int
}

type djv2HeaderMeta struct {
	version     uint16
	dim         int
	storedModel string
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
	basePath := embed.Path(dir)
	fi, err := os.Stat(basePath)
	if err != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(fi.ModTime().UTC().Format(time.RFC3339Nano))
	b.WriteByte(':')
	b.WriteString(strconv.FormatInt(fi.Size(), 10))
	if wfi, werr := os.Stat(embed.WALPath(dir)); werr == nil {
		b.WriteString("|wal:")
		b.WriteString(wfi.ModTime().UTC().Format(time.RFC3339Nano))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(wfi.Size(), 10))
	}
	return b.String()
}

func readDJV2Header(path string) (djv2HeaderMeta, bool) {
	f, err := os.Open(path)
	if err != nil {
		return djv2HeaderMeta{}, false
	}
	defer func() { _ = f.Close() }()

	var hdr [18]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return djv2HeaderMeta{}, false
	}
	if [4]byte(hdr[:4]) != djv2FileMagic {
		return djv2HeaderMeta{}, false
	}
	ver := binary.LittleEndian.Uint16(hdr[4:6])
	dim := int(binary.LittleEndian.Uint16(hdr[6:8]))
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
		if _, err := io.ReadFull(f, mb); err != nil {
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

func openSidecarHandle(dir string) *sidecarHandle {
	for range 2 {
		stamp := vectorsSidecarStamp(dir)
		if stamp == "" {
			return nil
		}
		hdr, ok := readDJV2Header(embed.Path(dir))
		if !ok {
			return nil
		}
		mm, err := embed.OpenMmap(dir)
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
		baseModel, docPrefix, _ := strings.Cut(hdr.storedModel, "|")
		return &sidecarHandle{
			refs:        1,
			mmap:        mm,
			stamp:       postStamp,
			storedModel: hdr.storedModel,
			baseModel:   strings.TrimSpace(baseModel),
			docPrefix:   docPrefix,
			dim:         hdr.dim,
			corpusSigma: mm.CorpusSigma(),
			count:       mm.Count(),
			uniqueCount: mm.UniqueCount(),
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
	}
	h.mu.Unlock()
	if shouldClose {
		return h.mmap.Close()
	}
	return nil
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
	if cached, hit := e.getQueryVecCache(cacheKey); hit && len(cached) == h.dim {
		return cached, true
	}
	if cacheOnly || e.isBreakerOpen(settings.url) {
		return nil, false
	}

	timeout, tripOnTimeout := semanticEmbedTimeoutFor(strongLexical)
	vec, status, err := e.requestQueryEmbedding(settings, settings.queryPrefix+normQuery, timeout)
	if err != nil {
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
		vec, status, err := e.requestQueryEmbedding(settings, settings.queryPrefix+normQuery, defaultSemanticRescueLimit)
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

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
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

func (e *Engine) lookupSemanticHits(snap *catalogSnapshot, pq ParsedQuery, eligibleByKey map[string]*catalogEntry, strongLexical, cacheOnly bool) map[string]semanticHit {
	if snap == nil || snap.vec == nil || snap.vec.count == 0 || !isMultiCharSemanticQuery(pq) {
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
	vecCacheKey := settings.url + "\x00" + settings.model + "\x00" + settings.queryPrefix + "\x00" + normQuery
	cosineCacheKey := snap.vec.stamp + "\x00" + vecCacheKey
	if cachedEntry, hit := e.getSemCosineCache(cosineCacheKey); hit {
		return materializeSemanticHits(cachedEntry, eligibleByKey)
	}

	qVec, ok := e.fetchQueryVectorResolved(snap.vec, settings, normQuery, vecCacheKey, strongLexical, cacheOnly)
	if !ok {
		return nil
	}
	if !snap.vec.acquire() {
		return nil
	}
	var rawCosines map[string]float64
	corpusSigma := snap.vec.corpusSigma
	func() {
		defer func() { _ = snap.vec.release() }()
		rawCosines = snap.vec.mmap.MaxSessionCosines(qVec, nil)
	}()

	if len(rawCosines) == 0 {
		return nil
	}
	entry, valid := buildSemCosineCacheEntry(cosineCacheKey, rawCosines, corpusSigma, snap.byKey)
	if !valid {
		return nil
	}
	e.putSemCosineCache(entry)
	return materializeSemanticHits(entry, eligibleByKey)
}

func buildSemCosineCacheEntry(cacheKey string, rawCosines map[string]float64, corpusSigma float64, catalogByKey map[string]*catalogEntry) (semCosineCacheEntry, bool) {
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

	var sample []float64
	if len(keys) >= semanticMinSample {
		stride := max(1, len(keys)/semanticSampleCap)
		sample = make([]float64, 0, min(len(keys), semanticSampleCap))
		for i := 0; i < len(keys) && len(sample) < semanticSampleCap; i += stride {
			sample = append(sample, rawCosines[keys[i]])
		}
	}

	med, mad := 0.0, 0.0
	if len(sample) >= semanticMinSample {
		med = medianFloat64(sample)
		devs := make([]float64, len(sample))
		for i, c := range sample {
			devs[i] = math.Abs(c - med)
		}
		mad = semanticMADToSigma * medianFloat64(devs)
	}
	sigmaC := corpusSigma
	if !(sigmaC > 0) || math.IsNaN(sigmaC) || math.IsInf(sigmaC, 0) {
		sigmaC = max(semanticFallbackSlope*(1.0-med), semanticFallbackFloor)
	}
	sigma := math.Sqrt(mad*mad + sigmaC*sigmaC)
	tau := math.Sqrt(2.0 * math.Log(float64(max(len(keys), 2))))
	if sigma <= 0 || tau <= 0 {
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
		z := (cos - med) / sigma
		excess := z - semanticTailOnset*tau
		if excess <= 0 {
			continue
		}
		if excess > maxExcess {
			maxExcess = excess
		}
		cands = append(cands, semRawCand{key: k, cos: cos, z: z, excess: excess})
	}

	slices.SortFunc(cands, func(a, b semRawCand) int {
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

// loadDJV2SessionMeanVectors computes L2-normalized mean episode vectors from
// Path(dir) (+ WALPath(dir)) strictly for session keys in wantedKeys, closing
// all file handles before returning and making zero network calls.
func loadDJV2SessionMeanVectors(dir string, wantedKeys map[string]bool) map[string][]float32 {
	dir = strings.TrimSpace(dir)
	if dir == "" || len(wantedKeys) == 0 {
		return nil
	}
	f, err := os.Open(embed.Path(dir))
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	var hdr [14]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil || [4]byte(hdr[:4]) != djv2FileMagic {
		return nil
	}
	ver := binary.LittleEndian.Uint16(hdr[4:6])
	dim := int(binary.LittleEndian.Uint16(hdr[6:8]))
	qkind := hdr[8]
	if ver < 1 || ver > 3 || dim <= 0 || dim > 16384 || qkind != 1 {
		return nil
	}
	pos := int64(14)

	readLenStr := func() (string, bool) {
		var lb [4]byte
		if _, err := f.ReadAt(lb[:], pos); err != nil {
			return "", false
		}
		pos += 4
		n := int(binary.LittleEndian.Uint32(lb[:]))
		if n < 0 || n > 1<<20 {
			return "", false
		}
		if n == 0 {
			return "", true
		}
		sb := make([]byte, n)
		if _, err := f.ReadAt(sb, pos); err != nil {
			return "", false
		}
		pos += int64(n)
		return string(sb), true
	}

	storedModel, ok := readLenStr()
	if !ok {
		return nil
	}
	if _, ok := readLenStr(); !ok {
		return nil
	}

	var countsB [32]byte
	if _, err := f.ReadAt(countsB[:], pos); err != nil {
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
		if _, err := f.ReadAt(keyLensB, pos); err != nil {
			return nil
		}
		pos += int64(len(keyLensB))

		keyArenaB := make([]byte, keyArenaLen)
		if _, err := f.ReadAt(keyArenaB, pos); err != nil {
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
		// Skip offsets (8B), idents (8B), hashes (16B) = 32B per record.
		pos += int64(count) * 32

		keyIDsPos := pos
		pos += int64(count) * 4
		vecIDsPos := pos
		pos += int64(count) * 4
		if rem := pos % djv2AlignBytes; rem != 0 {
			pos += djv2AlignBytes - rem
		}
		minMaxPos := pos
		codesPos := minMaxPos + int64(unique)*8

		if len(wantedKidToKey) > 0 {
			keyIDsB := make([]byte, count*4)
			vecIDsB := make([]byte, count*4)
			if _, err := f.ReadAt(keyIDsB, keyIDsPos); err == nil {
				if _, err := f.ReadAt(vecIDsB, vecIDsPos); err == nil {
					vidsByKey := make(map[string][]uint32, len(wantedKidToKey))
					neededVids := make(map[uint32]bool, len(wantedKidToKey)*2)
					for i := range count {
						kid := binary.LittleEndian.Uint32(keyIDsB[i*4 : i*4+4])
						key, match := wantedKidToKey[kid]
						if !match {
							continue
						}
						vid := binary.LittleEndian.Uint32(vecIDsB[i*4 : i*4+4])
						if int(vid) >= unique {
							continue
						}
						if !slices.Contains(vidsByKey[key], vid) {
							vidsByKey[key] = append(vidsByKey[key], vid)
							neededVids[vid] = true
						}
					}

					unpacked := make(map[uint32][]float32, len(neededVids))
					var mmBuf [8]byte
					codeBuf := make([]byte, dim)
					for vid := range neededVids {
						if _, err := f.ReadAt(mmBuf[:], minMaxPos+int64(vid)*8); err != nil {
							continue
						}
						if _, err := f.ReadAt(codeBuf, codesPos+int64(vid)*int64(dim)); err != nil {
							continue
						}
						mn := math.Float32frombits(binary.LittleEndian.Uint32(mmBuf[0:4]))
						mx := math.Float32frombits(binary.LittleEndian.Uint32(mmBuf[4:8]))
						vals := make([]float32, dim)
						dequantizeDJV2Row(codeBuf, mn, mx, vals)
						unpacked[vid] = vals
					}
					for key, vids := range vidsByKey {
						for _, vid := range vids {
							if vals, ok := unpacked[vid]; ok {
								addNormalized(key, vals)
							}
						}
					}
				}
			}
		}
	}

	accumulateDJW2WAL(embed.WALPath(dir), storedModel, dim, wantedKeys, addNormalized)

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

func accumulateDJW2WAL(walPath, wantModel string, wantDim int, wantedKeys map[string]bool, addFn func(string, []float32)) {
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
			var skip32 [32]byte
			_, _ = io.ReadFull(br, skip32[:])
			key, ok := readStr(br)
			if !ok || br.Len() < 8+dim {
				return
			}
			var mm [8]byte
			_, _ = io.ReadFull(br, mm[:])
			_, _ = io.ReadFull(br, codeBuf)
			if !wantedKeys[key] {
				continue
			}
			mn := math.Float32frombits(binary.LittleEndian.Uint32(mm[0:4]))
			mx := math.Float32frombits(binary.LittleEndian.Uint32(mm[4:8]))
			dequantizeDJV2Row(codeBuf, mn, mx, vals)
			addFn(key, vals)
		}
	}
}
