package serve

import (
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/embed"
	"github.com/vshulcz/deja-vu/internal/harnesscolor"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
	"github.com/vshulcz/deja-vu/internal/userconfig"
	"github.com/vshulcz/deja-vu/internal/vault"
)

const (
	searchCacheCap        = 64
	sessionCacheCap       = 64
	snippetCacheCap       = 1024
	maxCachedSessionBytes = 2 << 20  // 2 MiB max single cached transcript
	maxSessionCacheBytes  = 48 << 20 // 48 MiB total sessionCache cap
)

type catalogEntry struct {
	key            string
	shortID        string
	meta           index.SessionMeta
	title          string
	rawTitle       string
	projectSafe    string
	harnessColor   string
	isSpawned      bool
	isPreserved    bool
	isNote         bool
	canBucket      bool
	canTransmute   bool
	canFork        bool
	sourceKind     string
	sharedFrom     string
	primaryRepo    string
	commands       []string
	touchedSafe    []string
	touchedLow     []string
	glueFiles      []string
	glueFilesReady bool
	titleLow       string
	rawTitleLow    string
	settledLow     string
	projectLow     string
	noteLow        string
	facets         []string
	parentKey      string
	collapsedUnder string
	childEntries   []*catalogEntry
}

func (e *catalogEntry) hasFacet(tok string) bool {
	return e != nil && slices.Contains(e.facets, tok)
}

func (e *catalogEntry) hasAnyFacets() bool {
	return e != nil && len(e.facets) > 0
}

func (e *catalogEntry) eachFacet(fn func(string)) {
	if e == nil {
		return
	}
	for _, f := range e.facets {
		fn(f)
	}
}

type catalogSnapshot struct {
	stamp          string
	topicsStamp    string
	policyStamp    string
	vecStamp       string
	noteMetaSig    string
	purgedForLock  bool
	vec            *sidecarHandle
	policyRule     string
	policyWithheld int
	hiddenProjects map[string]bool
	entries        []*catalogEntry
	byKey          map[string]*catalogEntry
	byID           map[string][]*catalogEntry
	byFileLow      map[string][]*catalogEntry
	byOpening      map[uint64][]*catalogEntry
	byOrigID       map[string][]*catalogEntry
	visibleCount   int
	collapsedCount int
	preservedCount int
	harnesses      int
	harnessColors  map[string]string
	dateStart      string
	dateEnd        string
	topics         []parsedTopic
	topicSlugs     []string
	autoTopics     *autoTopicCatalog
	rules          FacetRules
}

type searchCacheEntry struct {
	key        string
	hits       map[string]model.Session
	msgHits    map[string]messageScoreHits
	sessionIDF map[string]float64
}

type sessionCacheEntry struct {
	key         string
	session     model.Session
	ok          bool
	approxBytes int64
}

type snippetCacheValue struct {
	title          string
	conclusion     string
	totalTurns     int
	snippets       []Snippet
	turnHits       []TurnHit
	toolMatchCount int
}

type snippetCacheEntry struct {
	key string
	val snippetCacheValue
}

// Engine holds a warm, read-only-safe catalog over a deja index directory and
// serves fast Booru-faceted searches, session reads, topic drift checks, and
// swimlane graphs.
type Engine struct {
	cfg Config

	reloadMu sync.Mutex
	mu       sync.RWMutex
	snap     *catalogSnapshot
	snapPtr  atomic.Pointer[catalogSnapshot]
	closed   bool

	cacheMu           sync.Mutex
	searchCache       []searchCacheEntry
	sessionCache      []sessionCacheEntry
	sessionCacheBytes int64
	snippetCache      []snippetCacheEntry
	notesCacheStamp   string
	notesCacheResp    NotesRecallsResponse
	notesCacheOK      bool

	glueMu    sync.Mutex
	glueStamp string
	glueState *glueSnapshot

	semMu              sync.Mutex
	queryVecCache      []queryVecCacheEntry
	semCosineCache     []semCosineCacheEntry
	breakerURL         string
	breakerUntil       time.Time
	cfgFileStamp       string
	cachedUserCfg      userconfig.Config
	embedHTTP          *http.Client
	topicsFollowConfig bool

	bgWG      sync.WaitGroup
	semBgSem  chan struct{}
	reloading atomic.Bool
}

// Close releases any open mmap-backed DJV2 vector sidecar and idle HTTP
// connections held by Engine. It is safe to call multiple times.
func (e *Engine) Close() error {
	e.reloadMu.Lock()
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		e.reloadMu.Unlock()
		return nil
	}
	e.closed = true
	cur := e.snapPtr.Load()
	if cur == nil {
		cur = e.snap
	}
	var prevVec *sidecarHandle
	if cur != nil {
		prevVec = cur.vec
		shallow := *cur
		shallow.vec = nil
		e.snap = &shallow
		e.snapPtr.Store(&shallow)
	}
	e.mu.Unlock()
	e.reloadMu.Unlock()

	e.bgWG.Wait()
	e.clearCaches()

	e.semMu.Lock()
	e.queryVecCache = nil
	e.semCosineCache = nil
	httpClient := e.embedHTTP
	e.semMu.Unlock()
	if httpClient != nil {
		httpClient.CloseIdleConnections()
	}
	retErr := prevVec.retire()
	embed.EvictMmapCache(e.cfg.IndexDir)
	index.TrimCaches(e.cfg.IndexDir)
	return retErr
}

// NewEngine loads the warm session catalog from cfg.IndexDir without mutating
// the on-disk index.
func NewEngine(cfg Config) (*Engine, error) {
	if strings.TrimSpace(cfg.IndexDir) == "" {
		cfg.IndexDir = index.DefaultDir()
	}
	if cfg.Resume == nil {
		cfg.Resume = DefaultResumeResolver
	}
	if cfg.Open == nil {
		cfg.Open = DefaultOpenResolver
	}
	if cfg.Launcher == nil {
		cfg.Launcher = NewDesktopLauncher()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	_, envTopicsSet := os.LookupEnv("DEJA_TOPICS_DIR")
	outerEnvPinned := envTopicsSet && !userconfig.WasApplied("DEJA_TOPICS_DIR")
	topicsFollowConfig := false
	if !cfg.TopicsDirPinned && !outerEnvPinned {
		trimmedTopics := strings.TrimSpace(cfg.TopicsDir)
		switch {
		case trimmedTopics == "":
			topicsFollowConfig = true
		case !isDisabledTopicsDirEntry(trimmedTopics):
			userCfg := userconfig.Load()
			if len(userCfg.Topics.Roots) > 0 && sameTopicsDirList(trimmedTopics, userCfg.Topics.Roots) {
				topicsFollowConfig = true
			}
		}
	}
	e := &Engine{
		cfg:                cfg,
		semBgSem:           make(chan struct{}, 1),
		topicsFollowConfig: topicsFollowConfig,
	}
	snap, err := e.loadSnapshotWithPrev(nil)
	if err != nil {
		if cfg.AllowBootLocked && (errors.Is(err, vault.ErrLocked) || errors.Is(err, vault.ErrKeyUnavailable)) {
			empty := emptyLockedCatalogSnapshot()
			e.snap = empty
			e.snapPtr.Store(empty)
			return e, nil
		}
		return nil, err
	}
	e.snap = snap
	e.snapPtr.Store(snap)
	return e, nil
}

func (e *Engine) now() time.Time {
	return e.cfg.Now()
}

func (e *Engine) effectiveTopicsDir() string {
	if !e.topicsFollowConfig {
		return e.cfg.TopicsDir
	}
	if env, ok := os.LookupEnv("DEJA_TOPICS_DIR"); ok && !userconfig.WasApplied("DEJA_TOPICS_DIR") {
		return env
	}
	cfg := e.loadUserConfigCached()
	if len(cfg.Topics.Roots) > 0 {
		return strings.Join(cfg.Topics.Roots, string(os.PathListSeparator))
	}
	return ""
}

func baseVecStamp(s string) string {
	base, _, _ := strings.Cut(s, "|wal:")
	return base
}

func emptyLockedCatalogSnapshot() *catalogSnapshot {
	return &catalogSnapshot{
		purgedForLock:  true,
		hiddenProjects: map[string]bool{},
		entries:        []*catalogEntry{},
		byKey:          map[string]*catalogEntry{},
		byID:           map[string][]*catalogEntry{},
		byFileLow:      map[string][]*catalogEntry{},
		byOpening:      map[uint64][]*catalogEntry{},
		byOrigID:       map[string][]*catalogEntry{},
		harnessColors:  map[string]string{},
		topicSlugs:     []string{},
		autoTopics:     &autoTopicCatalog{},
	}
}

func (e *Engine) purgeForVaultLock() {
	empty := emptyLockedCatalogSnapshot()
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	prev := e.snapPtr.Load()
	if prev == nil {
		prev = e.snap
	}
	var prevVec *sidecarHandle
	if prev != nil {
		prevVec = prev.vec
	}
	e.snap = empty
	e.snapPtr.Store(empty)
	e.mu.Unlock()

	e.clearCaches()
	e.semMu.Lock()
	e.queryVecCache = nil
	e.semCosineCache = nil
	e.semMu.Unlock()
	if prevVec != nil {
		_ = prevVec.retire()
	}
	embed.EvictMmapCache(e.cfg.IndexDir)
	index.TrimCaches(e.cfg.IndexDir)
}

// ReloadIfStale checks the index manifest, topics directory, policy file, and
// DJV2 vector sidecar mtimes and atomically swaps the in-memory catalog only
// when something changed, building the next snapshot completely outside e.mu
// so concurrent HTTP readers experience zero lock contention.
func (e *Engine) ReloadIfStale() error {
	if dek, vErr := vault.CheckUnlocked(e.cfg.IndexDir); vErr != nil {
		if errors.Is(vErr, vault.ErrLocked) || errors.Is(vErr, vault.ErrKeyUnavailable) {
			e.purgeForVaultLock()
		}
		return vErr
	} else if len(dek) > 0 {
		clear(dek)
	}

	idxStamp := index.Stamp(e.cfg.IndexDir)
	topStamp := topicsDirStamp(e.effectiveTopicsDir())
	polStamp := policyFileStamp()
	vecStamp := vectorsSidecarStamp(e.cfg.IndexDir)

	cur := e.snapshot()
	e.mu.RLock()
	isClosed := e.closed
	e.mu.RUnlock()
	if isClosed {
		return nil
	}
	if cur != nil && !cur.purgedForLock && cur.stamp == idxStamp && cur.topicsStamp == topStamp && cur.policyStamp == polStamp && cur.vecStamp == vecStamp {
		return nil
	}

	e.reloadMu.Lock()
	e.mu.RLock()
	isClosed = e.closed
	e.mu.RUnlock()
	if isClosed {
		e.reloadMu.Unlock()
		return nil
	}

	if dek, vErr := vault.CheckUnlocked(e.cfg.IndexDir); vErr != nil {
		e.reloadMu.Unlock()
		if errors.Is(vErr, vault.ErrLocked) || errors.Is(vErr, vault.ErrKeyUnavailable) {
			e.purgeForVaultLock()
		}
		return vErr
	} else if len(dek) > 0 {
		clear(dek)
	}

	cur = e.snapshot()
	idxStamp = index.Stamp(e.cfg.IndexDir)
	topStamp = topicsDirStamp(e.effectiveTopicsDir())
	polStamp = policyFileStamp()
	vecStamp = vectorsSidecarStamp(e.cfg.IndexDir)
	if cur != nil && !cur.purgedForLock && cur.stamp == idxStamp && cur.topicsStamp == topStamp && cur.policyStamp == polStamp && cur.vecStamp == vecStamp {
		e.reloadMu.Unlock()
		return nil
	}

	// WAL-only fast path: reopen sidecar handle outside e.mu and swap atomically.
	if cur != nil && !cur.purgedForLock && cur.stamp == idxStamp && cur.topicsStamp == topStamp && cur.policyStamp == polStamp &&
		cur.vec != nil && baseVecStamp(cur.vecStamp) == baseVecStamp(vecStamp) && baseVecStamp(vecStamp) != "" {
		nextVec := openSidecarHandle(e.cfg.IndexDir)
		if nextVec != nil {
			if dek, vErr := vault.CheckUnlocked(e.cfg.IndexDir); vErr != nil {
				e.reloadMu.Unlock()
				_ = nextVec.retire()
				if errors.Is(vErr, vault.ErrLocked) || errors.Is(vErr, vault.ErrKeyUnavailable) {
					e.purgeForVaultLock()
				}
				return vErr
			} else if len(dek) > 0 {
				clear(dek)
			}
			shallow := *cur
			shallow.vec = nextVec
			shallow.vecStamp = nextVec.stamp
			e.mu.Lock()
			if e.closed {
				e.mu.Unlock()
				e.reloadMu.Unlock()
				_ = nextVec.retire()
				return nil
			}
			prev := e.snapPtr.Load()
			if prev == nil {
				prev = e.snap
			}
			if prev != cur || nextVec.isClosed() {
				e.mu.Unlock()
				e.reloadMu.Unlock()
				_ = nextVec.retire()
				return e.ReloadIfStale()
			}
			prevVec := cur.vec
			e.snap = &shallow
			e.snapPtr.Store(&shallow)
			e.mu.Unlock()
			e.reloadMu.Unlock()
			if prevVec != nil {
				_ = prevVec.retire()
			}
			if e.cfg.OnReload != nil {
				e.cfg.OnReload()
			}
			return nil
		}
	}

	// Build the entire next snapshot outside e.mu so readers never stall.
	next, err := e.loadSnapshotWithPrev(cur)
	if err != nil {
		e.reloadMu.Unlock()
		if errors.Is(err, vault.ErrLocked) || errors.Is(err, vault.ErrKeyUnavailable) {
			e.purgeForVaultLock()
		}
		return err
	}

	if dek, vErr := vault.CheckUnlocked(e.cfg.IndexDir); vErr != nil {
		e.reloadMu.Unlock()
		if next.vec != nil && (cur == nil || next.vec != cur.vec) {
			_ = next.vec.retire()
		}
		if errors.Is(vErr, vault.ErrLocked) || errors.Is(vErr, vault.ErrKeyUnavailable) {
			e.purgeForVaultLock()
		}
		return vErr
	} else if len(dek) > 0 {
		clear(dek)
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		e.reloadMu.Unlock()
		if next.vec != nil && (cur == nil || next.vec != cur.vec) {
			_ = next.vec.retire()
		}
		return nil
	}
	prev := e.snapPtr.Load()
	if prev == nil {
		prev = e.snap
	}
	if (cur != nil && prev != cur) || (next.vec != nil && next.vec.isClosed()) {
		e.mu.Unlock()
		e.reloadMu.Unlock()
		if next.vec != nil && (cur == nil || next.vec != cur.vec) {
			_ = next.vec.retire()
		}
		return e.ReloadIfStale()
	}
	policyChanged := prev == nil || prev.policyStamp != next.policyStamp
	indexChanged := prev == nil || prev.stamp != next.stamp
	e.snap = next
	e.snapPtr.Store(next)
	e.mu.Unlock()
	e.reloadMu.Unlock()

	if policyChanged {
		e.clearCaches()
	} else if indexChanged {
		e.clearSearchAndSnippetCaches(next)
	}
	if prev != nil && prev.vec != nil && prev.vec != next.vec {
		_ = prev.vec.retire()
	}
	if e.cfg.OnReload != nil {
		e.cfg.OnReload()
	}
	return nil
}

// IsReloading reports whether a background TriggerReloadIfStaleAsync pass is currently running.
func (e *Engine) IsReloading() bool {
	return e != nil && e.reloading.Load()
}

// TriggerReloadIfStaleAsync serves the warm catalog immediately when present
// and launches at most one background ReloadIfStale pass when on-disk stamps
// change, preventing synchronous manifest rebuild stalls on HTTP requests.
func (e *Engine) TriggerReloadIfStaleAsync() error {
	cur := e.snapshot()
	e.mu.RLock()
	closed := e.closed
	e.mu.RUnlock()
	if closed {
		return nil
	}
	if cur == nil || cur.purgedForLock {
		return e.ReloadIfStale()
	}
	if cur.stamp == index.Stamp(e.cfg.IndexDir) &&
		cur.topicsStamp == topicsDirStamp(e.effectiveTopicsDir()) &&
		cur.policyStamp == policyFileStamp() &&
		cur.vecStamp == vectorsSidecarStamp(e.cfg.IndexDir) {
		return nil
	}
	if !e.reloading.CompareAndSwap(false, true) {
		return nil
	}
	e.mu.RLock()
	if e.closed {
		e.mu.RUnlock()
		e.reloading.Store(false)
		return nil
	}
	e.bgWG.Add(1)
	e.mu.RUnlock()
	go func() {
		defer e.bgWG.Done()
		defer e.reloading.Store(false)
		_ = e.ReloadIfStale()
	}()
	return nil
}

func (e *Engine) snapshot() *catalogSnapshot {
	if s := e.snapPtr.Load(); s != nil {
		return s
	}
	e.mu.RLock()
	s := e.snap
	e.mu.RUnlock()
	return s
}

func (e *Engine) clearCaches() {
	e.TrimIdleCaches()
	e.glueMu.Lock()
	e.glueStamp = ""
	e.glueState = nil
	e.glueMu.Unlock()
}

// TrimIdleCaches releases transient per-query transcript, snippet, notes, and
// cosine caches while preserving the warm session catalog and ThoughtDAG glue index.
func (e *Engine) TrimIdleCaches() {
	if e == nil {
		return
	}
	e.cacheMu.Lock()
	e.searchCache = nil
	e.sessionCache = nil
	e.sessionCacheBytes = 0
	e.snippetCache = nil
	e.notesCacheStamp = ""
	e.notesCacheResp = NotesRecallsResponse{}
	e.notesCacheOK = false
	e.cacheMu.Unlock()
	e.semMu.Lock()
	e.semCosineCache = nil
	e.semMu.Unlock()
	if snap := e.snapshot(); snap != nil && snap.vec != nil {
		snap.vec.clearMeanVecCache()
		snap.vec.adviseCold()
	}
}

func (e *Engine) clearSearchAndSnippetCaches(next *catalogSnapshot) {
	var validSessionKeys map[string]bool
	if next != nil && len(next.entries) > 0 {
		validSessionKeys = make(map[string]bool, len(next.entries))
		for _, ent := range next.entries {
			validSessionKeys["full\x00"+entryVersionKey(ent)] = true
		}
	}
	e.cacheMu.Lock()
	e.searchCache = nil
	e.snippetCache = nil
	if len(validSessionKeys) == 0 {
		e.sessionCache = nil
		e.sessionCacheBytes = 0
	} else if len(e.sessionCache) > 0 {
		kept := e.sessionCache[:0]
		var totalBytes int64
		for _, item := range e.sessionCache {
			if validSessionKeys[item.key] {
				kept = append(kept, item)
				totalBytes += item.approxBytes
			}
		}
		clear(e.sessionCache[len(kept):])
		e.sessionCache = kept
		e.sessionCacheBytes = totalBytes
	}
	e.cacheMu.Unlock()
	e.glueMu.Lock()
	e.glueStamp = ""
	e.glueState = nil
	e.glueMu.Unlock()
}

// SessionCount returns the number of policy-visible sessions in the warm catalog.
func (e *Engine) SessionCount() int {
	return len(e.snapshot().entries)
}

// Meta returns summary statistics and palette metadata for GET /api/meta.
func (e *Engine) Meta() MetaResponse {
	s := e.snapshot()
	nr := e.NotesAndRecalls()
	colors := maps.Clone(s.harnessColors)
	if colors == nil {
		colors = map[string]string{}
	}
	topics := slices.Clone(s.topicSlugs)
	if topics == nil {
		topics = []string{}
	}
	return MetaResponse{
		TotalSessions:     len(s.entries),
		VisibleEpisodes:   s.visibleCount,
		CollapsedSpawned:  s.collapsedCount,
		Harnesses:         s.harnesses,
		HarnessColors:     colors,
		DateStart:         s.dateStart,
		DateEnd:           s.dateEnd,
		PreservedSessions: s.preservedCount,
		TotalNotes:        nr.TotalNotes,
		TotalRecalls:      nr.TotalRecalls,
		PolicyWithheld:    s.policyWithheld,
		PolicyRule:        s.policyRule,
		ReadOnly:          e.cfg.ReadOnly,
		TopicsAvailable:   topics,
		TopicsRail:        s.autoTopics.railItems(),
		IndexStamp:        s.stamp,
	}
}

func rollupChildSignalsForFacets(ent *catalogEntry) (index.SessionMeta, []string) {
	meta := ent.meta
	seenTouched := make(map[string]bool, len(meta.Touched)+len(ent.childEntries)*2)
	touched := make([]string, 0, len(meta.Touched)+len(ent.childEntries)*2)
	for _, p := range meta.Touched {
		if !seenTouched[p] {
			seenTouched[p] = true
			touched = append(touched, p)
		}
	}
	seenCmds := make(map[string]bool, len(ent.commands)+len(ent.childEntries)*2)
	cmds := make([]string, 0, len(ent.commands)+len(ent.childEntries)*2)
	for _, c := range ent.commands {
		if !seenCmds[c] {
			seenCmds[c] = true
			cmds = append(cmds, c)
		}
	}
	childEdited := false
	for _, child := range ent.childEntries {
		for _, p := range child.meta.Touched {
			if !seenTouched[p] {
				seenTouched[p] = true
				touched = append(touched, p)
			}
		}
		for _, c := range child.commands {
			if !seenCmds[c] {
				seenCmds[c] = true
				cmds = append(cmds, c)
			}
		}
		if !childEdited && hasEditSignal(child.meta) {
			childEdited = true
		}
	}
	meta.Touched = touched
	if childEdited && !hasEditSignal(meta) {
		cloned := maps.Clone(meta.ToolCalls)
		if cloned == nil {
			cloned = make(map[string]int, 1)
		}
		cloned["child_edit"] = 1
		meta.ToolCalls = cloned
	}
	return meta, cmds
}

func (e *Engine) loadSnapshotWithPrev(prev *catalogSnapshot) (*catalogSnapshot, error) {
	dir := e.cfg.IndexDir
	metas, err := index.AllMetaShared(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		metas = nil
	}
	facts := index.ReadSessionFacts(dir)
	rules := loadFacetRules(e.cfg.FacetsConfig)
	topicsDir := e.effectiveTopicsDir()
	topics := loadTopics(topicsDir)
	pol := policy.Load()

	hiddenProjects := make(map[string]bool)
	keptMetas := make([]index.SessionMeta, 0, len(metas))
	realDirCache := make(map[string]string, 32)
	withheld := 0
	for _, meta := range metas {
		if sources.HarnessExcluded(meta.Harness) || pol.IgnoredCached(meta.Path, "", meta.Project, realDirCache) {
			continue
		}
		if !pol.Allows(policy.ActivationSearch, meta.Project) {
			withheld++
			if meta.Project != "" {
				hiddenProjects[meta.Project] = true
			}
			continue
		}
		keptMetas = append(keptMetas, meta)
	}
	slices.SortFunc(keptMetas, func(a, b index.SessionMeta) int {
		if index.NewestFirstMeta(a, b) {
			return -1
		}
		if index.NewestFirstMeta(b, a) {
			return 1
		}
		return 0
	})

	entriesBacking := make([]catalogEntry, len(keptMetas))
	entries := make([]*catalogEntry, 0, len(keptMetas))
	idBacking := make([]*catalogEntry, len(keptMetas))
	byKey := make(map[string]*catalogEntry, len(keptMetas))
	byID := make(map[string][]*catalogEntry, len(keptMetas))
	harnessNames := make([]string, 0, 12)
	harnessSeen := make(map[string]bool, 12)
	strPool := make(map[string]string, 4096)
	intern := func(s string) string {
		if s == "" || len(s) > 256 {
			return s
		}
		if v, ok := strPool[s]; ok {
			return v
		}
		// Detach substring views into a compact string before interning.
		cloned := strings.Clone(s)
		strPool[cloned] = cloned
		return cloned
	}

	for i, meta := range keptMetas {
		entriesBacking[i] = *buildCatalogEntryInterned(meta, facts[meta.Key()], intern)
		entry := &entriesBacking[i]
		entries = append(entries, entry)
		byKey[entry.key] = entry
		if cur, exists := byID[entry.meta.ID]; exists {
			byID[entry.meta.ID] = append(cur, entry)
		} else {
			idBacking[i] = entry
			byID[entry.meta.ID] = idBacking[i : i+1 : i+1]
		}
		if entry.meta.Harness != "" && !harnessSeen[entry.meta.Harness] {
			harnessSeen[entry.meta.Harness] = true
			harnessNames = append(harnessNames, entry.meta.Harness)
		}
	}
	metas = nil
	keptMetas = nil
	facts = nil

	buildLineage(entries)

	visibleCount := 0
	collapsedCount := 0
	preservedCount := 0
	byFileLow := make(map[string][]*catalogEntry, 256)
	byOpening := make(map[uint64][]*catalogEntry, 64)
	byOrigID := make(map[string][]*catalogEntry, 32)
	for _, ent := range entries {
		effectiveMeta := ent.meta
		effectiveCmds := ent.commands
		if !ent.isSpawned && len(ent.childEntries) > 0 {
			effectiveMeta, effectiveCmds = rollupChildSignalsForFacets(ent)
		}
		facets, primaryRepo := extractSessionFacets(effectiveMeta, effectiveCmds, ent.isSpawned, ent.isPreserved, len(ent.childEntries), rules)
		for i, f := range facets {
			facets[i] = intern(f)
		}
		ent.facets = facets
		ent.primaryRepo = intern(primaryRepo)
		if ent.isSpawned {
			collapsedCount++
		} else {
			visibleCount++
			seenFile := make(map[string]bool, len(ent.glueFiles)+4)
			for _, fk := range ent.glueFiles {
				if fk != "" && !seenFile[fk] {
					seenFile[fk] = true
					byFileLow[fk] = append(byFileLow[fk], ent)
				}
			}
			for _, child := range ent.childEntries {
				for _, fk := range child.glueFiles {
					if fk != "" && !seenFile[fk] {
						seenFile[fk] = true
						byFileLow[fk] = append(byFileLow[fk], ent)
					}
				}
			}
		}
		if ent.meta.Opening != 0 && !ent.isSpawned {
			byOpening[ent.meta.Opening] = append(byOpening[ent.meta.Opening], ent)
		}
		if isImportedTwinCandidate(ent.meta) {
			if orig := strings.TrimSpace(ent.meta.OrigID); orig != "" {
				byOrigID[orig] = append(byOrigID[orig], ent)
			}
		}
		if ent.isPreserved {
			preservedCount++
		}
	}
	for _, ent := range entries {
		ent.meta.ToolCalls = nil
	}
	strPool = nil

	curVecStamp := vectorsSidecarStamp(dir)
	curTopicsStamp := topicsDirStamp(topicsDir)
	curPolicyStamp := policyFileStamp()
	var vec *sidecarHandle
	if prev != nil && prev.vec != nil && curVecStamp != "" && prev.vecStamp == curVecStamp && prev.vec.acquire() {
		vec = prev.vec
		defer func() { _ = vec.release() }()
	}
	if vec == nil {
		vec = openSidecarHandle(dir)
	}
	vecDir := ""
	if vec != nil {
		vecDir = dir
	}
	vecStamp := ""
	if vec != nil {
		vecStamp = vec.stamp
	} else {
		vecStamp = curVecStamp
	}
	freshVec := vec != nil && (prev == nil || prev.vec != vec)
	autoTopics := buildAutoTopicsWithSidecar(entries, topics, rules, e.now(), true, vecDir, vec)
	if vec != nil {
		vec.clearMeanVecCache()
		if freshVec && vec.mmap != nil {
			vec.mmap.AdviseCold()
		}
	}

	var noteSigB strings.Builder
	for _, ent := range entries {
		m := ent.meta
		if m.Lifecycle == "" && m.Harness != model.NotesHarness {
			continue
		}
		noteSigB.WriteString(ent.key)
		noteSigB.WriteByte(':')
		noteSigB.WriteString(strconv.FormatInt(m.Updated.UnixNano(), 10))
		noteSigB.WriteByte(':')
		noteSigB.WriteString(strconv.Itoa(m.Counted))
		noteSigB.WriteByte(':')
		noteSigB.WriteString(m.Lifecycle)
		noteSigB.WriteByte(':')
		noteSigB.WriteString(m.Title)
		noteSigB.WriteByte(':')
		noteSigB.WriteString(m.LifecycleNote)
		noteSigB.WriteByte(';')
	}

	dateStart, dateEnd := "", ""
	if len(entries) > 0 {
		dateEnd = formatDay(entries[0].meta.Updated)
		dateStart = formatDay(entries[len(entries)-1].meta.Updated)
	}
	topicSlugs := make([]string, 0, len(topics))
	for _, t := range topics {
		topicSlugs = append(topicSlugs, t.slug)
	}
	index.TrimDerivedCaches(dir)
	return &catalogSnapshot{
		stamp:          index.Stamp(dir),
		topicsStamp:    curTopicsStamp,
		policyStamp:    curPolicyStamp,
		vecStamp:       vecStamp,
		noteMetaSig:    noteSigB.String(),
		vec:            vec,
		policyRule:     policy.ActivationSearch + ": " + pol.Describe(policy.ActivationSearch),
		policyWithheld: withheld,
		hiddenProjects: hiddenProjects,
		entries:        entries,
		byKey:          byKey,
		byID:           byID,
		byFileLow:      byFileLow,
		byOpening:      byOpening,
		byOrigID:       byOrigID,
		visibleCount:   visibleCount,
		collapsedCount: collapsedCount,
		preservedCount: preservedCount,
		harnesses:      len(harnessNames),
		harnessColors:  harnesscolor.Map(harnessNames),
		dateStart:      dateStart,
		dateEnd:        dateEnd,
		topics:         topics,
		topicSlugs:     topicSlugs,
		autoTopics:     autoTopics,
		rules:          rules,
	}, nil
}

func buildCatalogEntry(meta index.SessionMeta, fact index.SessionFact) *catalogEntry {
	return buildCatalogEntryInterned(meta, fact, func(s string) string { return s })
}

func buildCatalogEntryInterned(meta index.SessionMeta, fact index.SessionFact, intern func(string) string) *catalogEntry {
	meta.Asked = nil
	meta.TouchHits = nil
	meta.Hit = nil
	meta.Rules = nil
	meta.Revokes = nil
	meta.Planted = nil
	meta.Copies = nil
	meta.Kind = intern(meta.Kind)
	meta.Agent = intern(meta.Agent)
	meta.Lifecycle = intern(meta.Lifecycle)
	meta.Harness = intern(meta.Harness)
	meta.Project = intern(meta.Project)
	meta.From = intern(meta.From)
	cmds := make([]string, 0, len(fact.Commands))
	for _, c := range fact.Commands {
		txt := intern(safeLine(index.BareCommand(c.Text)))
		if txt == "" {
			continue
		}
		cmds = append(cmds, txt)
	}
	touchedSafe := make([]string, 0, len(meta.Touched))
	touchedLow := make([]string, 0, len(meta.Touched))
	var glueFiles []string
	var seenGlue map[string]bool
	for _, p := range meta.Touched {
		sp := intern(safePath(p))
		if sp == "" {
			continue
		}
		touchedSafe = append(touchedSafe, sp)
		low := intern(strings.ToLower(strings.ReplaceAll(sp, `\`, "/")))
		touchedLow = append(touchedLow, low)
		if fk := canonicalGlueFileKeyFromSafeLow(low); fk != "" {
			fk = intern(fk)
			if seenGlue == nil {
				seenGlue = make(map[string]bool, len(meta.Touched))
				glueFiles = make([]string, 0, len(meta.Touched))
			}
			if !seenGlue[fk] {
				seenGlue[fk] = true
				glueFiles = append(glueFiles, fk)
			}
		}
	}
	title, rawTitle := synthesizeTitle(meta, cmds)
	projSafe := intern(safePath(meta.Project))
	isNote := meta.IsPromotedNote() || meta.Lifecycle != "" || strings.EqualFold(meta.Harness, model.NotesHarness)
	canBucket := !meta.IsImported() && !isNote && isBucketableCatalogPathFast(meta.Project, meta.Path)
	sourceKind := ""
	if canBucket {
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(meta.Path)), ".crv") {
			sourceKind = "crv"
		} else {
			sourceKind = "transcript"
		}
	}
	canTransmute := !meta.IsImported() && !isNote && !strings.EqualFold(strings.TrimSpace(meta.Harness), "antigravity")
	canFork := !meta.IsImported() && !isNote
	return &catalogEntry{
		key:            meta.Key(),
		shortID:        digest.Short(safeSessionID(meta.ID)),
		meta:           meta,
		title:          title,
		rawTitle:       rawTitle,
		projectSafe:    projSafe,
		harnessColor:   intern(harnesscolor.Hex(meta.Harness)),
		isSpawned:      isSpawnedSession(meta),
		isPreserved:    !meta.IsImported() && isPreservedFile(meta),
		isNote:         isNote,
		canBucket:      canBucket,
		canTransmute:   canTransmute,
		canFork:        canFork,
		sourceKind:     sourceKind,
		sharedFrom:     intern(safeLine(strings.TrimSpace(meta.From))),
		commands:       cmds,
		touchedSafe:    touchedSafe,
		touchedLow:     touchedLow,
		glueFiles:      glueFiles,
		glueFilesReady: true,
		titleLow:       strings.ToLower(title),
		rawTitleLow:    strings.ToLower(rawTitle),
		settledLow:     strings.ToLower(safeLine(meta.Settled)),
		projectLow:     intern(strings.ToLower(projSafe)),
		noteLow:        strings.ToLower(safeLine(meta.LifecycleNote)),
	}
}

func isPreservedFile(meta index.SessionMeta) bool {
	p := strings.TrimSpace(meta.Path)
	if p == "" {
		return false
	}
	low := strings.ToLower(p)
	if !strings.HasSuffix(low, ".jsonl") && !strings.HasSuffix(low, ".jsonl.zst") && !strings.HasSuffix(low, ".jsonl.zstd") && !strings.HasSuffix(low, ".json") && !strings.HasSuffix(low, ".crv") {
		return false
	}
	if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if meta.Harness == "codex" && strings.HasSuffix(low, ".jsonl") {
		if _, err := os.Stat(p + ".zst"); err == nil {
			return false
		}
	}
	if meta.Harness == "deepseek" {
		if dir := filepath.Dir(p); dir != "" && dir != "." {
			if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
				return false
			}
		}
	}
	return true
}

func topicsDirStamp(dir string) string {
	dirs := splitTopicsDirs(dir)
	if len(dirs) == 0 {
		return ""
	}
	var b strings.Builder
	for _, d := range dirs {
		entries, readErr := os.ReadDir(d)
		if readErr != nil {
			continue
		}
		for _, de := range entries {
			name := de.Name()
			if de.IsDir() || isIgnoredTopicFile(name) {
				continue
			}
			if fi, infoErr := de.Info(); infoErr == nil {
				b.WriteString(d)
				b.WriteByte('/')
				b.WriteString(name)
				b.WriteByte(':')
				b.WriteString(fi.ModTime().UTC().Format(time.RFC3339Nano))
				b.WriteByte(':')
				b.WriteString(strconv.FormatInt(fi.Size(), 10))
				b.WriteByte(';')
			}
		}
	}
	return b.String()
}

func policyFileStamp() string {
	p := policy.Path()
	envFlag := os.Getenv("DEJA_AUTORECALL_LOCAL_ONLY")
	if p == "" {
		return "env:" + envFlag
	}
	fi, err := os.Stat(p)
	if err != nil {
		return p + ":missing:" + envFlag
	}
	return p + ":" + fi.ModTime().UTC().Format(time.RFC3339Nano) + ":" + strconv.FormatInt(fi.Size(), 10) + ":" + envFlag
}

func entryVersionKey(ent *catalogEntry) string {
	return strconv.FormatInt(ent.meta.Updated.UnixNano(), 10) + ":" +
		strconv.Itoa(ent.meta.Words) + ":" +
		strconv.Itoa(ent.meta.Counted) + ":" +
		strconv.FormatUint(ent.meta.LastMsg, 16) + ":" +
		strconv.FormatUint(ent.meta.Opening, 16) + ":" +
		ent.meta.Lifecycle + ":" +
		ent.key
}

func (e *Engine) getSearchCache(key string) (map[string]messageScoreHits, bool) {
	entry, ok := e.getSearchCacheFull(key)
	if !ok {
		return nil, false
	}
	return entry.msgHits, true
}

func (e *Engine) getSearchCacheFull(key string) (searchCacheEntry, bool) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	for i := range e.searchCache {
		if e.searchCache[i].key == key {
			hit := e.searchCache[i]
			copy(e.searchCache[i:], e.searchCache[i+1:])
			e.searchCache[len(e.searchCache)-1] = hit
			return hit, true
		}
	}
	return searchCacheEntry{}, false
}

func (e *Engine) putSearchCache(key string, msgHits map[string]messageScoreHits) {
	e.putSearchCacheFull(searchCacheEntry{key: key, msgHits: msgHits})
}

func (e *Engine) putSearchCacheFull(entry searchCacheEntry) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	for i := range e.searchCache {
		if e.searchCache[i].key == entry.key {
			e.searchCache[i] = entry
			return
		}
	}
	if len(e.searchCache) >= searchCacheCap {
		copy(e.searchCache, e.searchCache[1:])
		e.searchCache = e.searchCache[:len(e.searchCache)-1]
	}
	e.searchCache = append(e.searchCache, entry)
}

func (e *Engine) getSnippetCache(key string) (snippetCacheValue, bool) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	for i := range e.snippetCache {
		if e.snippetCache[i].key == key {
			hit := e.snippetCache[i]
			copy(e.snippetCache[i:], e.snippetCache[i+1:])
			e.snippetCache[len(e.snippetCache)-1] = hit
			return hit.val, true
		}
	}
	return snippetCacheValue{}, false
}

func (e *Engine) putSnippetCache(key string, val snippetCacheValue) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	for i := range e.snippetCache {
		if e.snippetCache[i].key == key {
			e.snippetCache[i].val = val
			return
		}
	}
	if len(e.snippetCache) >= snippetCacheCap {
		copy(e.snippetCache, e.snippetCache[1:])
		e.snippetCache = e.snippetCache[:len(e.snippetCache)-1]
	}
	e.snippetCache = append(e.snippetCache, snippetCacheEntry{key: key, val: val})
}

func sessionApproxBytes(s model.Session) int64 {
	total := int64(256 + len(s.ID) + len(s.Title) + len(s.Project) + len(s.Path))
	for _, m := range s.Messages {
		total += int64(64 + len(m.Role) + len(m.Text))
	}
	return total
}

func (e *Engine) getSessionCache(cacheKey string) (model.Session, bool, bool) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	for i := range e.sessionCache {
		if e.sessionCache[i].key == cacheKey {
			hit := e.sessionCache[i]
			copy(e.sessionCache[i:], e.sessionCache[i+1:])
			e.sessionCache[len(e.sessionCache)-1] = hit
			return hit.session, hit.ok, true
		}
	}
	return model.Session{}, false, false
}

func (e *Engine) putSessionCache(cacheKey string, s model.Session, ok bool) {
	sz := sessionApproxBytes(s)
	if sz > maxCachedSessionBytes {
		return
	}
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	for i := range e.sessionCache {
		if e.sessionCache[i].key == cacheKey {
			e.sessionCacheBytes += sz - e.sessionCache[i].approxBytes
			e.sessionCache[i].session = s
			e.sessionCache[i].ok = ok
			e.sessionCache[i].approxBytes = sz
			return
		}
	}
	for len(e.sessionCache) > 0 && (len(e.sessionCache) >= sessionCacheCap || e.sessionCacheBytes+sz > maxSessionCacheBytes) {
		e.sessionCacheBytes -= e.sessionCache[0].approxBytes
		copy(e.sessionCache, e.sessionCache[1:])
		e.sessionCache = e.sessionCache[:len(e.sessionCache)-1]
	}
	if e.sessionCacheBytes < 0 {
		e.sessionCacheBytes = 0
	}
	e.sessionCache = append(e.sessionCache, sessionCacheEntry{
		key:         cacheKey,
		session:     s,
		ok:          ok,
		approxBytes: sz,
	})
	e.sessionCacheBytes += sz
}

func (e *Engine) loadSessionCached(stamp, harness, id, sourcePath string) (model.Session, bool, error) {
	cacheKey := "full\x00" + stamp + "\x00" + harness + ":" + id
	if snap := e.snapshot(); snap != nil {
		var ent *catalogEntry
		if harness != "" {
			ent = snap.byKey[harness+":"+id]
		} else if list := snap.byID[id]; len(list) == 1 {
			ent = list[0]
		}
		if ent != nil {
			cacheKey = "full\x00" + entryVersionKey(ent)
		}
	}
	if s, ok, hit := e.getSessionCache(cacheKey); hit {
		return s, ok, nil
	}

	var (
		s   model.Session
		ok  bool
		err error
	)
	if harness != "" {
		s, ok, err = index.FindByIdentity(e.cfg.IndexDir, harness, id)
	} else {
		s, ok, err = index.FindByID(e.cfg.IndexDir, id)
	}
	if (err != nil || !ok || len(s.Messages) == 0) && strings.HasSuffix(strings.ToLower(strings.TrimSpace(sourcePath)), ".crv") {
		if crvSess, crvOK := parseCarveTranscriptFallback(harness, sourcePath); crvOK {
			s, ok, err = crvSess, true, nil
		}
	}
	if err != nil {
		return model.Session{}, false, err
	}
	e.putSessionCache(cacheKey, s, ok)
	return s, ok, nil
}

func parseCarveTranscriptFallback(harness, p string) (model.Session, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return model.Session{}, false
	}
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return model.Session{}, false
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil || resolved == "" {
		return model.Session{}, false
	}
	resolved = filepath.Clean(resolved)
	rfi, err := os.Stat(resolved)
	if err != nil || !rfi.Mode().IsRegular() {
		return model.Session{}, false
	}
	pol := policy.Load()
	if pol.Ignored(p, "") || pol.Ignored(resolved, "") {
		return model.Session{}, false
	}
	var sessions []model.Session
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "gemini-web":
		sessions, err = sources.ParseGeminiWebFile(resolved)
	case "ai-mode":
		sessions, err = sources.ParseAiModeFile(resolved)
	default:
		sessions, err = sources.ParseCarveFile(resolved)
	}
	if err != nil || len(sessions) == 0 || len(sessions[0].Messages) == 0 {
		return model.Session{}, false
	}
	return sessions[0], true
}

// snapshotWithheld matches cmd/deja/view.go's recall snapshot filtering so
// restricted projects never surface in /api/notes or /api/meta counts.
func snapshotWithheld(pol policy.Policy, sn usage.Snapshot, hidden map[string]bool) bool {
	if len(sn.Projects) > 0 {
		for _, project := range sn.Projects {
			if !pol.Allows(policy.ActivationSearch, project) {
				return true
			}
		}
		return false
	}
	for project := range hidden {
		if strings.Contains(sn.Digest, project) {
			return true
		}
	}
	return false
}
