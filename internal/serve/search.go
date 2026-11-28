package serve

import (
	"cmp"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/query"
)

var trailingShardSuffixRE = regexp.MustCompile(`(?:\s*(?:\(\d+\)|#\d+|\[part\s*\d+\]))+$`)

const (
	defaultSearchLimit = 30
	maxSearchLimit     = 200
	searchPoolWindow   = 120
	maxTouchedBadges   = 4
	maxDisplayCommands = 2
	maxChildrenShown   = 12
	maxSnippetsPerCard = 2
	maxTurnHitsPerCard = 96
	maxSessionMessages = 500
	kwicWindowRunes    = 240
)

type scoredEpisode struct {
	entry   *catalogEntry
	score   float64
	reasons []string
	loaded  *model.Session
}

// Search executes a Booru-faceted, Action-Authority ranked search over the
// warm catalog and indexed transcripts.
func (e *Engine) Search(req SearchRequest) SearchResponse {
	start := time.Now()
	snap := e.snapshot()
	now := e.now()

	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	offset := max(req.Offset, 0)
	sortMode := strings.ToLower(strings.TrimSpace(req.Sort))
	if sortMode != "date" {
		sortMode = "relevance"
	}

	pq := ParseQuery(req.Query, now, snap.rules)
	includeSpawned := req.IncludeSpawned || hasExplicitSpawnedFacet(pq.ActiveFacets)

	// Step 0: Fast in-memory facet & time pre-filter (~0.1 ms). If zero catalog
	// entries match the active facets/since filter, skip all disk & embedding I/O.
	hasFilters := len(pq.ActiveFacets) > 0 || !pq.SinceTime.IsZero()
	eligibleEntries := snap.entries
	var visibleEligibleByKey map[string]*catalogEntry
	if hasFilters {
		eligibleEntries = make([]*catalogEntry, 0, 64)
		visibleEligibleByKey = make(map[string]*catalogEntry, 64)
		for _, ent := range snap.entries {
			if !matchesFacetAndTimeFilters(ent, pq) {
				continue
			}
			eligibleEntries = append(eligibleEntries, ent)
			if includeSpawned || !ent.isSpawned {
				visibleEligibleByKey[ent.key] = ent
			}
		}
		if len(eligibleEntries) == 0 {
			elapsedMs := math.Round(float64(time.Since(start).Microseconds())/100.0) / 10.0
			return SearchResponse{
				Query:            pq.Raw,
				FreeText:         pq.FreeText,
				Terms:            pq.Terms,
				ActiveFacets:     pq.ActiveFacets,
				Since:            pq.SinceRaw,
				Sort:             sortMode,
				IncludeSpawned:   includeSpawned,
				ElapsedMs:        elapsedMs,
				Total:            0,
				TotalUncollapsed: 0,
				PolicyWithheld:   snap.policyWithheld,
				PolicyRule:       snap.policyRule,
				Topic:            snap.matchTopic(pq),
				Facets:           computeFacetBuckets(nil, pq.ActiveFacets),
				Episodes:         []EpisodeSummary{},
			}
		}
	} else if !includeSpawned {
		visibleEligibleByKey = make(map[string]*catalogEntry, snap.visibleCount)
		for _, ent := range snap.entries {
			if !ent.isSpawned {
				visibleEligibleByKey[ent.key] = ent
			}
		}
	} else {
		visibleEligibleByKey = snap.byKey
	}

	if pq.FreeText == "" {
		allMatched := make([]scoredEpisode, 0, len(eligibleEntries))
		visibleMatched := make([]scoredEpisode, 0, len(eligibleEntries))
		for _, ent := range eligibleEntries {
			se := scoredEpisode{entry: ent, reasons: []string{}}
			allMatched = append(allMatched, se)
			if includeSpawned || !ent.isSpawned {
				visibleMatched = append(visibleMatched, se)
			}
		}
		slices.SortFunc(visibleMatched, func(a, b scoredEpisode) int {
			if index.NewestFirstMeta(a.entry.meta, b.entry.meta) {
				return -1
			}
			if index.NewestFirstMeta(b.entry.meta, a.entry.meta) {
				return 1
			}
			return 0
		})
		facetCounts := computeFacetBuckets(visibleMatched, pq.ActiveFacets)
		topicCard := snap.matchTopic(pq)
		pageStart := min(offset, len(visibleMatched))
		pageEnd := min(pageStart+limit, len(visibleMatched))
		episodes := e.buildEpisodePage(snap, visibleMatched[pageStart:pageEnd], pq, now)
		elapsedMs := math.Round(float64(time.Since(start).Microseconds())/100.0) / 10.0
		return SearchResponse{
			Query:            pq.Raw,
			FreeText:         pq.FreeText,
			Terms:            pq.Terms,
			ActiveFacets:     pq.ActiveFacets,
			Since:            pq.SinceRaw,
			Sort:             sortMode,
			IncludeSpawned:   includeSpawned,
			ElapsedMs:        elapsedMs,
			Total:            len(visibleMatched),
			TotalUncollapsed: len(allMatched),
			PolicyWithheld:   snap.policyWithheld,
			PolicyRule:       snap.policyRule,
			Topic:            topicCard,
			Facets:           facetCounts,
			Episodes:         episodes,
		}
	}

	// Step 1: Run trigram-safe full-text lookup + warm catalog scoring FIRST so
	// crisp code/identifier queries never block on cold :8090 GPU batches while
	// conceptual/cross-lingual queries with weak lexical hits get a full rescue budget.
	textHits, msgHits := e.lookupTextHits(snap.stamp, pq)

	var termCatalogDF map[string]int
	if len(pq.Terms) >= 3 {
		termCatalogDF = countCatalogTermDF(snap.entries, pq.Terms)
	}

	type preScored struct {
		lexScore      float64
		lexReasons    []string
		matchedCount  int
		phraseMatched bool
		exactMatched  bool
		loneTerm      string
		loneAction    bool
		loaded        *model.Session
	}
	lexPre := make([]preScored, len(eligibleEntries))
	substantiveLexCount := 0
	topLexScore := 0.0
	hasExactHit := false

	for i, ent := range eligibleEntries {
		var loadedPtr *model.Session
		if len(textHits) > 0 {
			if s, ok := textHits[ent.key]; ok {
				sCopy := s
				loadedPtr = &sCopy
			}
		}
		var preHits *messageScoreHits
		if mh, ok := msgHits[ent.key]; ok {
			mhCopy := mh
			preHits = &mhCopy
		}
		det := scoreEntryDetailed(ent, preHits, pq, now)
		lexPre[i] = preScored{
			lexScore:      det.score,
			lexReasons:    det.reasons,
			matchedCount:  det.matchedCount,
			phraseMatched: det.phraseMatched,
			exactMatched:  det.exactMatched,
			loneTerm:      det.loneTerm,
			loneAction:    det.loneAction,
			loaded:        loadedPtr,
		}
		if det.score > 0 && (includeSpawned || !ent.isSpawned) && hasSubstantiveReason(det.reasons) {
			if det.exactMatched {
				hasExactHit = true
			}
			if len(pq.Terms) < 3 || det.phraseMatched || det.matchedCount >= 2 || (det.loneAction && termCatalogDF[det.loneTerm] <= 5) {
				substantiveLexCount++
				if det.score > topLexScore {
					topLexScore = det.score
				}
			}
		}
	}

	strongLexical := hasExactHit || (substantiveLexCount >= 5 && topLexScore >= 22.0)
	cacheOnly := hasExactHit || (len(pq.Terms) == 1 && len(pq.Phrases) == 0 && isCodeSymbolQuery(pq.Terms[0], pq.Raw) && substantiveLexCount > 0)
	semHits := e.lookupSemanticHits(snap, pq, visibleEligibleByKey, strongLexical, cacheOnly)

	allMatched := make([]scoredEpisode, 0, 64)
	visibleMatched := make([]scoredEpisode, 0, 64)
	visibleIdxByKey := make(map[string]int, 64)
	parentBoost := make(map[string]float64)

	for i, ent := range eligibleEntries {
		lp := lexPre[i]
		score := lp.lexScore
		reasons := lp.lexReasons
		sh, hasSem := semHits[ent.key]

		// Multi-word 1-of-N lexical dilution filter: on >=3 terms without phrase
		// match or semantic support, drop single-word collisions ("architecture",
		// "sleep") unless that lone word is a rare action anchor in the catalog.
		if score > 0 && len(pq.Terms) >= 3 && !lp.phraseMatched && !hasSem && lp.matchedCount == 1 {
			if !lp.loneAction || termCatalogDF[lp.loneTerm] > 5 {
				score = 0
				reasons = nil
			}
		}

		if hasSem {
			// Under sort=date, when genuine lexical matches exist, do not mix in
			// zero-keyword semantic neighbors ahead of actual keyword matches.
			if sortMode == "date" && substantiveLexCount > 0 && score <= 0 {
				continue
			}
			score, reasons = fuseLexicalAndSemantic(ent, score, reasons, sh, now)
		}
		if score <= 0 {
			continue
		}
		se := scoredEpisode{
			entry:   ent,
			score:   score,
			reasons: reasons,
			loaded:  lp.loaded,
		}
		allMatched = append(allMatched, se)
		if includeSpawned || !ent.isSpawned {
			visibleIdxByKey[ent.key] = len(visibleMatched)
			visibleMatched = append(visibleMatched, se)
		} else if ent.collapsedUnder != "" && lp.lexScore >= 4.0 && hasSubstantiveReason(lp.lexReasons) {
			boost := min(6.0, math.Round(lp.lexScore*0.35*10.0)/10.0)
			if boost > parentBoost[ent.collapsedUnder] {
				parentBoost[ent.collapsedUnder] = boost
			}
		}
	}

	// Propagate bounded boost from substantive lexical collapsed child matches to
	// their visible root parent episode (never injecting unmatched parents in sort=date).
	for rootKey, boost := range parentBoost {
		if idx, ok := visibleIdxByKey[rootKey]; ok {
			visibleMatched[idx].score = math.Round((visibleMatched[idx].score+boost)*10.0) / 10.0
			if !slices.Contains(visibleMatched[idx].reasons, "swarm") {
				visibleMatched[idx].reasons = append(visibleMatched[idx].reasons, "swarm")
			}
		} else if sortMode != "date" {
			if rootEnt, ok := snap.byKey[rootKey]; ok && !rootEnt.isSpawned && matchesFacetAndTimeFilters(rootEnt, pq) {
				visibleIdxByKey[rootKey] = len(visibleMatched)
				visibleMatched = append(visibleMatched, scoredEpisode{
					entry:   rootEnt,
					score:   boost,
					reasons: []string{"swarm"},
				})
			}
		}
	}

	// Sort visible episodes by Action-Authority score (with thread-duplicate
	// diversity decay so branched/shard clones never monopolize Top 5) or newest first.
	if sortMode == "relevance" {
		applyThreadDiversityDecay(visibleMatched)
		slices.SortFunc(visibleMatched, func(a, b scoredEpisode) int {
			if c := cmp.Compare(b.score, a.score); c != 0 {
				return c
			}
			if index.NewestFirstMeta(a.entry.meta, b.entry.meta) {
				return -1
			}
			if index.NewestFirstMeta(b.entry.meta, a.entry.meta) {
				return 1
			}
			return 0
		})
	} else {
		slices.SortFunc(visibleMatched, func(a, b scoredEpisode) int {
			if index.NewestFirstMeta(a.entry.meta, b.entry.meta) {
				return -1
			}
			if index.NewestFirstMeta(b.entry.meta, a.entry.meta) {
				return 1
			}
			return 0
		})
	}

	facetCounts := computeFacetBuckets(visibleMatched, pq.ActiveFacets)
	topicCard := snap.matchTopic(pq)

	pageStart := min(offset, len(visibleMatched))
	pageEnd := min(pageStart+limit, len(visibleMatched))
	pageSlice := visibleMatched[pageStart:pageEnd]

	episodes := e.buildEpisodePage(snap, pageSlice, pq, now)

	elapsedMs := math.Round(float64(time.Since(start).Microseconds())/100.0) / 10.0
	return SearchResponse{
		Query:            pq.Raw,
		FreeText:         pq.FreeText,
		Terms:            pq.Terms,
		ActiveFacets:     pq.ActiveFacets,
		Since:            pq.SinceRaw,
		Sort:             sortMode,
		IncludeSpawned:   includeSpawned,
		ElapsedMs:        elapsedMs,
		Total:            len(visibleMatched),
		TotalUncollapsed: len(allMatched),
		PolicyWithheld:   snap.policyWithheld,
		PolicyRule:       snap.policyRule,
		Topic:            topicCard,
		Facets:           facetCounts,
		Episodes:         episodes,
	}
}

func (e *Engine) buildEpisodePage(snap *catalogSnapshot, pageSlice []scoredEpisode, pq ParsedQuery, now time.Time) []EpisodeSummary {
	if len(pageSlice) == 0 {
		return []EpisodeSummary{}
	}
	e.batchHydratePageSessions(snap, pageSlice, pq)
	episodes := make([]EpisodeSummary, len(pageSlice))
	if len(pageSlice) == 1 {
		episodes[0] = e.buildEpisodeSummary(snap, pageSlice[0], pq, now)
		return episodes
	}
	workers := min(4, len(pageSlice))
	jobs := make(chan int, len(pageSlice))
	for i := range pageSlice {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for idx := range jobs {
				episodes[idx] = e.buildEpisodeSummary(snap, pageSlice[idx], pq, now)
			}
		})
	}
	wg.Wait()
	return episodes
}

func (e *Engine) batchHydratePageSessions(snap *catalogSnapshot, pageSlice []scoredEpisode, pq ParsedQuery) {
	normFree := strings.ToLower(strings.TrimSpace(pq.FreeText))
	wantIDs := make([]index.Identity, 0, len(pageSlice))
	wantIdxByKey := make(map[string][]int, len(pageSlice))

	for i := range pageSlice {
		se := &pageSlice[i]
		ent := se.entry
		needsHydrate := pq.FreeText != "" || isWeakTitle(ent.rawTitle) || strings.TrimSpace(ent.meta.Settled) == ""
		if !needsHydrate || (se.loaded != nil && len(se.loaded.Messages) > 0 && se.loaded.Held <= len(se.loaded.Messages)) {
			continue
		}
		snipKey := snap.stamp + "\x00" + normFree + "\x00" + ent.key
		if _, ok := e.getSnippetCache(snipKey); ok {
			continue
		}
		sessKey := snap.stamp + "\x00" + ent.meta.Harness + ":" + ent.meta.ID
		if cachedSess, ok, hit := e.getSessionCache(sessKey); hit && ok && len(cachedSess.Messages) > 0 {
			sCopy := cachedSess
			se.loaded = &sCopy
			continue
		}
		if ent.meta.Harness == "" || ent.meta.ID == "" {
			continue
		}
		if _, seen := wantIdxByKey[ent.key]; !seen {
			wantIDs = append(wantIDs, index.Identity{Harness: ent.meta.Harness, ID: ent.meta.ID})
		}
		wantIdxByKey[ent.key] = append(wantIdxByKey[ent.key], i)
	}
	if len(wantIDs) == 0 {
		return
	}
	loadedList, err := index.FindManyByIdentity(e.cfg.IndexDir, wantIDs)
	if err != nil {
		return
	}
	for _, s := range loadedList {
		if len(s.Messages) == 0 {
			continue
		}
		k := s.Key()
		sessCacheKey := snap.stamp + "\x00" + s.Harness + ":" + s.ID
		e.putSessionCache(sessCacheKey, s, true)
		for _, pageIdx := range wantIdxByKey[k] {
			sCopy := s
			pageSlice[pageIdx].loaded = &sCopy
		}
	}
}

func hasSubstantiveReason(reasons []string) bool {
	for _, r := range reasons {
		if r != "tool" {
			return true
		}
	}
	return false
}

// lexicalIndexQuery builds a trigram-safe query string for index.SearchDetailed
// by extracting >= 3-byte alphanumeric/identifier runs and dropping high-DF
// stop words and standalone punctuation/dashes/gutters ("—", "│", "18–22") that
// would otherwise contain zero trigrams and trigger full records.bin scans.
func lexicalIndexQuery(pq ParsedQuery) string {
	parts := make([]string, 0, len(pq.Phrases)+len(pq.Terms))
	seen := make(map[string]bool, len(pq.Terms))
	for _, p := range pq.Phrases {
		if p = strings.TrimSpace(p); len(p) >= 3 {
			parts = append(parts, `"`+p+`"`)
		}
	}
	for _, raw := range pq.Terms {
		for _, tok := range strings.FieldsFunc(foldString(raw), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
		}) {
			if tok = strings.Trim(tok, "_"); len(tok) >= 3 && !queryStopWords[tok] && !seen[tok] {
				seen[tok] = true
				parts = append(parts, tok)
			}
		}
	}
	return strings.Join(parts, " ")
}

func isCodeSymbolQuery(term, rawQuery string) bool {
	if strings.ContainsAny(term, "_/\\.:") {
		return true
	}
	trimmed := strings.TrimSpace(rawQuery)
	hasUpper := false
	hasLower := false
	for _, r := range trimmed {
		if unicode.IsUpper(r) {
			hasUpper = true
		} else if unicode.IsLower(r) {
			hasLower = true
		}
	}
	return hasUpper && !hasLower && len(trimmed) >= 3
}

func countCatalogTermDF(entries []*catalogEntry, terms []string) map[string]int {
	df := make(map[string]int, len(terms))
	for _, ent := range entries {
		if ent.isSpawned {
			continue
		}
		for _, term := range terms {
			if containsTermFold(ent.titleLow, term) || containsTermFold(ent.settledLow, term) || containsTermFold(ent.projectLow, term) {
				df[term]++
				continue
			}
			hit := false
			for _, p := range ent.touchedLow {
				if containsTermFold(p, term) {
					hit = true
					break
				}
			}
			if !hit {
				for _, c := range ent.cmdsLow {
					if containsTermFold(c, term) {
						hit = true
						break
					}
				}
			}
			if hit {
				df[term]++
			}
		}
	}
	return df
}

func applyThreadDiversityDecay(episodes []scoredEpisode) {
	if len(episodes) < 2 {
		return
	}
	type groupMember struct {
		idx   int
		score float64
	}
	groups := make(map[string][]groupMember)
	for i := range episodes {
		gk := canonicalThreadDedupKey(episodes[i].entry)
		if gk == "" {
			continue
		}
		groups[gk] = append(groups[gk], groupMember{idx: i, score: episodes[i].score})
	}
	for _, members := range groups {
		if len(members) < 2 {
			continue
		}
		slices.SortFunc(members, func(a, b groupMember) int {
			if c := cmp.Compare(b.score, a.score); c != 0 {
				return c
			}
			return cmp.Compare(a.idx, b.idx)
		})
		for rank := 1; rank < len(members); rank++ {
			mult := 0.35
			if rank >= 2 {
				mult = 0.20
			}
			idx := members[rank].idx
			episodes[idx].score = math.Round(episodes[idx].score*mult*10.0) / 10.0
		}
	}
}

func canonicalThreadDedupKey(ent *catalogEntry) string {
	base := stripRepeatedBranchPrefix(ent.titleLow)
	base = trailingShardSuffixRE.ReplaceAllString(base, "")
	base = strings.Trim(base, `"'.,;!?()[]{}:«»-–— `)
	base = strings.Join(strings.Fields(base), " ")
	if utf8.RuneCountInString(base) < 8 || strings.HasPrefix(base, "session ") || strings.HasPrefix(base, "edit ") || strings.HasPrefix(base, "run ") {
		return ""
	}
	return ent.meta.Harness + "\x00" + ent.projectLow + "\x00" + base
}

func (e *Engine) lookupTextHits(stamp string, pq ParsedQuery) (map[string]model.Session, map[string]messageScoreHits) {
	lexQuery := lexicalIndexQuery(pq)
	if lexQuery == "" {
		return nil, nil
	}
	cacheKey := stamp + "\x00" + lexQuery + "\x00" + foldString(pq.FreeText) + "\x00" + strings.Join(pq.Terms, "\x1f") + "\x00" + strings.Join(pq.Phrases, "\x1f")
	if mh, ok := e.getSearchCache(cacheKey); ok {
		return nil, mh
	}
	res, err := index.SearchDetailed(e.cfg.IndexDir, query.Options{
		Query:      lexQuery,
		Window:     searchPoolWindow,
		Activation: policy.ActivationSearch,
	})
	hits := make(map[string]model.Session, min(len(res.Sessions), 64))
	mhMap := make(map[string]messageScoreHits, len(res.Sessions))
	if err == nil {
		litRunes := literalQueryRunes(pq.FreeText)
		for i, s := range res.Sessions {
			k := s.Key()
			mt := make(map[string]bool, len(pq.Terms))
			mh := scoreLoadedMessages(s.Messages, pq.Terms, pq.Phrases, litRunes, mt)
			mh.matchedTerms = mt
			mhMap[k] = mh
			if i < 64 || mh.exactMatched {
				hits[k] = s
			}
		}
	}
	e.putSearchCache(cacheKey, mhMap)
	return hits, mhMap
}

func hasExplicitSpawnedFacet(facets []ActiveFacet) bool {
	for _, af := range facets {
		if !af.Negated && af.Namespace == "kind" && af.Value == "spawned" {
			return true
		}
	}
	return false
}

func matchesFacetAndTimeFilters(ent *catalogEntry, pq ParsedQuery) bool {
	if !pq.SinceTime.IsZero() && ent.meta.Updated.Before(pq.SinceTime) {
		return false
	}
	for _, af := range pq.ActiveFacets {
		tok := af.Namespace + ":" + af.Value
		has := ent.facetSet[tok]
		if af.Negated && has {
			return false
		}
		if !af.Negated && !has {
			return false
		}
	}
	return true
}

// scoreEntry computes the Action-Authority relevance score for an episode:
// Touched/Edited Files (10x) > Commands/SSH (8x) > Title/Notes (6x) >
// Project (5x) > User Prompts (4x) > Assistant Conclusions (2.5x) >>
// Passive Tool Output / Self-Recall Echoes (0.15x, strictly capped at 2.0).
func scoreEntry(ent *catalogEntry, loaded *model.Session, pq ParsedQuery, now time.Time) (float64, []string) {
	var pre *messageScoreHits
	if loaded != nil && len(loaded.Messages) > 0 {
		mt := make(map[string]bool, len(pq.Terms))
		mh := scoreLoadedMessages(loaded.Messages, pq.Terms, pq.Phrases, literalQueryRunes(pq.FreeText), mt)
		mh.matchedTerms = mt
		pre = &mh
	}
	return scoreEntryWithPrecomputed(ent, pre, pq, now)
}

type entryScoreDetails struct {
	score         float64
	reasons       []string
	matchedCount  int
	phraseMatched bool
	exactMatched  bool
	loneTerm      string
	loneAction    bool
}

func scoreEntryWithPrecomputed(ent *catalogEntry, pre *messageScoreHits, pq ParsedQuery, now time.Time) (float64, []string) {
	det := scoreEntryDetailed(ent, pre, pq, now)
	return det.score, det.reasons
}

func scoreEntryDetailed(ent *catalogEntry, pre *messageScoreHits, pq ParsedQuery, now time.Time) entryScoreDetails {
	terms := pq.Terms
	if len(terms) == 0 && len(pq.Phrases) == 0 {
		return entryScoreDetails{}
	}
	matchedTerms := make(map[string]bool, len(terms))
	actionTerms := make(map[string]bool, len(terms))
	reasonSet := make(map[string]bool, 6)
	addReason := func(r string) { reasonSet[r] = true }

	fileScore := 0.0
	cmdScore := 0.0
	titleScore := 0.0
	projectScore := 0.0
	userScore := 0.0
	assistantScore := 0.0
	toolScore := 0.0
	phraseMatched := false

	for _, term := range terms {
		// 1. Touched / Edited File Paths (10x + basename bonus).
		fileHit := false
		baseHit := false
		for i, p := range ent.touchedLow {
			if containsTermFold(p, term) {
				fileHit = true
				if i < len(ent.touchedBaseLow) && containsTermFold(ent.touchedBaseLow[i], term) {
					baseHit = true
				}
			}
		}
		if fileHit {
			matchedTerms[term] = true
			actionTerms[term] = true
			addReason("file")
			fileScore += 10.0
			if baseHit {
				fileScore += 2.0
			}
		}

		// 2. Executed Commands / SSH Hosts (8x).
		for _, c := range ent.cmdsLow {
			if containsTermFold(c, term) {
				matchedTerms[term] = true
				actionTerms[term] = true
				addReason("cmd")
				cmdScore += 8.0
				break
			}
		}

		// 3. Title / Settled / Notes (6x).
		if containsTermFold(ent.titleLow, term) || containsTermFold(ent.rawTitleLow, term) ||
			containsTermFold(ent.settledLow, term) || containsTermFold(ent.noteLow, term) {
			matchedTerms[term] = true
			actionTerms[term] = true
			if ent.isNote {
				addReason("note")
			} else {
				addReason("title")
			}
			titleScore += 6.0
		}

		// 4. Project name (5x).
		if containsTermFold(ent.projectLow, term) {
			matchedTerms[term] = true
			actionTerms[term] = true
			addReason("project")
			projectScore += 5.0
		}
	}

	// Check quoted phrases and multi-word literal spans against warm catalog fields.
	exactMatched := false
	markCatalogPhrase := func(minTitle float64) {
		phraseMatched = true
		if ent.isNote {
			addReason("note")
		} else {
			addReason("title")
		}
		titleScore = max(titleScore, minTitle)
	}
	if litRunes := literalQueryRunes(pq.FreeText); len(litRunes) > 0 {
		litStr := string(litRunes)
		if containsTermFold(ent.titleLow, litStr) || containsTermFold(ent.settledLow, litStr) || containsTermFold(ent.noteLow, litStr) {
			exactMatched = true
			markCatalogPhrase(12.0)
		}
	}
	for _, phrase := range pq.Phrases {
		if containsTermFold(ent.titleLow, phrase) || containsTermFold(ent.settledLow, phrase) || containsTermFold(ent.noteLow, phrase) {
			markCatalogPhrase(8.0)
		}
	}

	// 5. Loaded transcript turns (User 4x, Assistant 2.5x, Command 8x, Edit/Files 3x, Tool Output 0.15x).
	clusterBonus := 0.0
	exactInDialogue := exactMatched
	if pre != nil {
		for term := range pre.matchedTerms {
			matchedTerms[term] = true
		}
		if pre.phraseMatched {
			phraseMatched = true
		}
		if pre.exactMatched {
			exactMatched = true
			phraseMatched = true
			if pre.exactDialogue {
				exactInDialogue = true
			}
		}
		if pre.cmdHits > 0 && cmdScore == 0 {
			addReason("cmd")
			cmdScore += min(24.0, 8.0*float64(pre.cmdHits))
		}
		if pre.fileHits > 0 && fileScore == 0 {
			addReason("file")
			fileScore += min(9.0, 3.0*float64(pre.fileHits))
		}
		if pre.userHits > 0 {
			addReason("user")
			userScore = min(20.0, 4.0*(1.0+math.Log1p(float64(pre.userHits))))
		}
		if pre.assistantHits > 0 {
			addReason("assistant")
			base := 2.5 * (1.0 + math.Log1p(float64(pre.assistantHits)))
			if pre.assistantFinalHits > 0 {
				base *= 1.3
			}
			assistantScore = min(15.0, base)
		}
		if pre.toolHits > 0 {
			addReason("tool")
			toolScore = min(2.0, 0.15*(1.0+math.Log1p(float64(pre.toolHits))))
		}
		if len(terms) >= 2 && pre.bestDistinct >= 2 {
			cov := min(float64(pre.bestDistinct)/float64(len(terms)), 1.0)
			ord := float64(pre.bestOrdered) / float64(max(1, len(terms)-1))
			tight := 120.0 / (120.0 + float64(max(0, pre.bestSpan-10*pre.bestDistinct)))
			clusterBonus = cov * (16.0*tight + 22.0*ord)
		}
	}

	if len(matchedTerms) == 0 && !phraseMatched {
		return entryScoreDetails{}
	}

	fileScore = min(fileScore, 30.0)
	cmdScore = min(cmdScore, 24.0)
	titleScore = min(titleScore, 18.0)
	projectScore = min(projectScore, 15.0)
	if ent.isNote && titleScore > 0 {
		titleScore += 3.0
	}

	rawScore := fileScore + cmdScore + titleScore + projectScore + userScore + assistantScore + toolScore
	if rawScore <= 0 && !exactMatched {
		return entryScoreDetails{}
	}

	// Dampen marathon bag-of-words scatter when >= 4 query terms never meet in a single turn or catalog title.
	if len(terms) >= 4 && !exactMatched && !phraseMatched && pre != nil && pre.bestDistinct < (len(terms)+1)/2 && titleScore < 12.0 {
		rawScore *= 0.55
	}

	rawScore += clusterBonus
	if exactMatched {
		addReason("exact")
		if exactInDialogue {
			rawScore += 50.0
		} else {
			rawScore += 38.0
		}
	} else if len(pq.Phrases) > 0 && phraseMatched {
		rawScore *= 1.25
	}

	// Multi-term coverage multiplier rewards sessions matching all query terms.
	coverage := 1.0
	if len(terms) > 0 {
		coverage = min(float64(len(matchedTerms))/float64(len(terms)), 1.0)
	}
	rawScore *= 0.4 + 0.6*coverage

	// Gentle recency decay blend: today gets 1.45x, 14d gets 1.225x, 1y gets 1.016x.
	// Passive tool mentions (<= 2.0 * 1.45 = 2.9) can never outrank a real edit (>= 10.0).
	ageDays := 0.0
	if !ent.meta.Updated.IsZero() && now.After(ent.meta.Updated) {
		ageDays = now.Sub(ent.meta.Updated).Hours() / 24.0
	}
	recency := 1.0 + 0.45/(1.0+ageDays/14.0)
	finalScore := math.Round(rawScore*recency*10.0) / 10.0

	orderedReasons := make([]string, 0, len(reasonSet))
	for _, r := range []string{"exact", "file", "cmd", "note", "title", "project", "user", "assistant", "tool"} {
		if reasonSet[r] {
			orderedReasons = append(orderedReasons, r)
		}
	}
	loneTerm := ""
	loneAction := false
	if len(matchedTerms) == 1 {
		for k := range matchedTerms {
			loneTerm = k
			loneAction = actionTerms[k]
		}
	}
	return entryScoreDetails{
		score:         finalScore,
		reasons:       orderedReasons,
		matchedCount:  len(matchedTerms),
		phraseMatched: phraseMatched,
		exactMatched:  exactMatched,
		loneTerm:      loneTerm,
		loneAction:    loneAction,
	}
}

// fuseLexicalAndSemantic blends calibrated DJV2 cosine tail evidence and
// Reciprocal Rank Fusion with Action-Authority lexical scores so exact
// file/command/identifier hits remain #1 while conceptual and cross-lingual
// RU<->EN queries rescue high-cosine episodes with zero verbatim token overlap.
func fuseLexicalAndSemantic(ent *catalogEntry, lexScore float64, lexReasons []string, sh semanticHit, now time.Time) (float64, []string) {
	if lexScore > 0 {
		boost := 4.5*sh.ev + 3.0*sh.rrf
		if !hasSubstantiveReason(lexReasons) {
			boost *= 0.15
		}
		outReasons := lexReasons
		if !slices.Contains(outReasons, "semantic") {
			outReasons = append(slices.Clone(lexReasons), "semantic")
		}
		return math.Round((lexScore+boost)*10.0) / 10.0, outReasons
	}
	if !sh.canRescue {
		return 0, nil
	}
	ageDays := 0.0
	if !ent.meta.Updated.IsZero() && now.After(ent.meta.Updated) {
		ageDays = now.Sub(ent.meta.Updated).Hours() / 24.0
	}
	recency := 1.0 + 0.25/(1.0+ageDays/14.0)
	rawRescue := 4.0 + 13.5*sh.ev + 4.5*sh.rrf
	if sh.rank <= 3 && sh.ev >= 0.75 && sh.z >= 3.2 {
		rawRescue += 3.0
	}
	return math.Round(rawRescue*recency*10.0) / 10.0, []string{"semantic"}
}

func stripCarveEnvelopeForConclusion(harness string, msgs []model.Message) []model.Message {
	if len(msgs) == 0 || (harness != "gemini-web" && harness != "ai-mode" && harness != "carve") {
		return msgs
	}
	out := make([]model.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role != model.RoleAssistant {
			out = append(out, m)
			continue
		}
		txt := m.Text
		if strings.HasPrefix(txt, "[Thinking]\n") {
			if _, after, ok := strings.Cut(txt, "\n\n"); ok {
				txt = after
			} else {
				txt = ""
			}
		}
		if before, _, ok := strings.Cut(txt, "\n\nSources:\n"); ok {
			txt = before
		} else if strings.HasPrefix(txt, "Sources:\n") {
			txt = ""
		}
		mCopy := m
		mCopy.Text = strings.TrimSpace(txt)
		out = append(out, mCopy)
	}
	return out
}

type messageScoreHits struct {
	userHits           int
	assistantHits      int
	assistantFinalHits int
	toolHits           int
	cmdHits            int
	fileHits           int
	phraseMatched      bool
	exactMatched       bool
	exactDialogue      bool
	bestDistinct       int
	bestOrdered        int
	bestSpan           int
	matchedTerms       map[string]bool
}

func scoreLoadedMessages(msgs []model.Message, terms, phrases []string, litRunes []rune, matchedTerms map[string]bool) messageScoreHits {
	var out messageScoreHits
	nMsgs := len(msgs)
	termRunes := foldTermRunes(terms)
	phraseRunes := foldTermRunes(phrases)
	for idx, msg := range msgs {
		if msg.Role == model.RoleWrote || strings.TrimSpace(msg.Text) == "" {
			continue
		}
		text := msg.Text
		if (msg.Role == model.RoleToolOutput || msg.Role == model.RoleTool) && len(text) > 32768 {
			text = text[:32768]
		}
		turnMatched := 0
		for _, term := range terms {
			if containsFoldFast(text, term) {
				matchedTerms[term] = true
				turnMatched++
			}
		}
		for _, phrase := range phrases {
			if containsFoldFast(text, phrase) {
				out.phraseMatched = true
				turnMatched++
			}
		}
		if turnMatched == 0 && len(litRunes) == 0 {
			continue
		}
		isEcho := isSelfRecallOrEcho(msg.Role, msg.Text)
		isDialogue := (msg.Role == model.RoleUser || msg.Role == model.RoleAssistant) && !isEcho
		if turnMatched >= 2 || (len(litRunes) > 0 && turnMatched >= max(1, len(terms)/2)) {
			sp, isExact, _ := evalTurnCluster(text, len(terms), termRunes, phraseRunes, litRunes)
			if isExact {
				out.exactMatched = true
				if isDialogue || msg.Role == model.RoleCommand {
					out.exactDialogue = true
				}
			}
			if sp.distinct > out.bestDistinct ||
				(sp.distinct == out.bestDistinct && sp.ordered > out.bestOrdered) ||
				(sp.distinct == out.bestDistinct && sp.ordered == out.bestOrdered && sp.end-sp.start < out.bestSpan) {
				out.bestDistinct = sp.distinct
				out.bestOrdered = sp.ordered
				out.bestSpan = sp.end - sp.start
			}
		} else if turnMatched > out.bestDistinct {
			out.bestDistinct = turnMatched
		}
		if turnMatched == 0 && !out.exactMatched {
			continue
		}
		switch msg.Role {
		case model.RoleCommand:
			out.cmdHits += turnMatched
		case model.RoleFiles, model.RoleEdit:
			out.fileHits += turnMatched
		case model.RoleUser:
			if isEcho {
				out.toolHits += turnMatched
			} else {
				out.userHits += turnMatched
			}
		case model.RoleAssistant:
			if isEcho {
				out.toolHits += turnMatched
			} else {
				out.assistantHits += turnMatched
				if idx*5 >= nMsgs*4 {
					out.assistantFinalHits++
				}
			}
		default:
			out.toolHits += turnMatched
		}
	}
	return out
}

func isSelfRecallOrEcho(role, text string) bool {
	if role == model.RoleToolOutput || role == model.RoleTool || role == model.RoleSummary {
		return true
	}
	if indexFoldASCII(text, "<deja-recall>", 0) >= 0 || indexFoldASCII(text, "&lt;deja-recall&gt;", 0) >= 0 {
		return true
	}
	if role == model.RoleAssistant {
		return false
	}
	return digest.IsAgentArtifact(text) ||
		indexFoldASCII(text, "<system-reminder>", 0) >= 0 ||
		indexFoldASCII(text, "deja-vu recalled:", 0) >= 0 ||
		strings.Contains(text, "déjà vu:") ||
		strings.Contains(text, "Déjà vu:")
}

func (e *Engine) buildEpisodeSummary(snap *catalogSnapshot, se scoredEpisode, pq ParsedQuery, now time.Time) EpisodeSummary {
	ent := se.entry
	title := ent.title
	conclusion := ""
	totalTurns := ent.meta.Counted
	snippets := []Snippet{}
	turnHits := []TurnHit{}
	toolMatchCount := 0

	// Hydrate full messages for page hits when searching, when the raw title is
	// weak, or when browsing without a manifest Settled conclusion, and cache the
	// derived payload so repeat queries and facet toggles complete in < 2ms.
	needsHydrate := pq.FreeText != "" || isWeakTitle(ent.rawTitle) || strings.TrimSpace(ent.meta.Settled) == ""
	if needsHydrate {
		snipKey := snap.stamp + "\x00" + strings.ToLower(strings.TrimSpace(pq.FreeText)) + "\x00" + ent.key
		if cached, ok := e.getSnippetCache(snipKey); ok {
			title = cached.title
			conclusion = cached.conclusion
			totalTurns = cached.totalTurns
			snippets = cached.snippets
			turnHits = cached.turnHits
			toolMatchCount = cached.toolMatchCount
		} else {
			var msgs []model.Message
			if se.loaded != nil && len(se.loaded.Messages) > 0 && se.loaded.Held <= len(se.loaded.Messages) {
				msgs = se.loaded.Messages
				totalTurns = max(totalTurns, se.loaded.Held, len(msgs))
				e.putSessionCache(snap.stamp+"\x00"+ent.meta.Harness+":"+ent.meta.ID, *se.loaded, true)
			} else if full, ok, err := e.loadSessionCached(snap.stamp, ent.meta.Harness, ent.meta.ID, ent.meta.Path); err == nil && ok {
				msgs = full.Messages
				totalTurns = len(msgs)
			}
			if len(msgs) > 0 {
				title = refineTitleFromMessages(title, ent.rawTitle, msgs)
				if pq.FreeText != "" {
					snippets, turnHits, toolMatchCount = extractSnippetsAndTurnHitsForQuery(title, msgs, pq.FreeText, pq.Terms, pq.Phrases)
				}
			}
			if pq.FreeText == "" || len(snippets) == 0 {
				strippedMsgs := stripCarveEnvelopeForConclusion(ent.meta.Harness, msgs)
				conclusion = extractConclusion(ent.meta.Settled, strippedMsgs, title)
				if conclusion == "" && pq.FreeText != "" {
					conclusion = extractUserFallbackConclusion(strippedMsgs, title)
				}
			}
			e.putSnippetCache(snipKey, snippetCacheValue{
				title:          title,
				conclusion:     conclusion,
				totalTurns:     totalTurns,
				snippets:       snippets,
				turnHits:       turnHits,
				toolMatchCount: toolMatchCount,
			})
		}
	} else {
		conclusion = extractConclusion(ent.meta.Settled, nil, title)
	}

	touchedBadges := make([]string, 0, min(len(ent.touchedSafe), maxTouchedBadges))
	for i := range min(len(ent.touchedSafe), maxTouchedBadges) {
		touchedBadges = append(touchedBadges, shortTouchedPath(ent.touchedSafe[i]))
	}
	touchedMore := max(0, len(ent.touchedSafe)-len(touchedBadges))

	cmds := rankDisplayCommands(ent.commands, pq.Terms, pq.Phrases, maxDisplayCommands)
	facets := slices.Clone(ent.facets)
	if facets == nil {
		facets = []string{}
	}
	reasons := se.reasons
	if reasons == nil {
		reasons = []string{}
	}
	rawTitle := ent.rawTitle
	if rawTitle == title {
		rawTitle = ""
	}
	resumeCmd, webURL := e.cfg.Resume(ent.meta.Harness, ent.meta.ID, ent.meta.Path)
	openInfo := e.resolveOpenInfo(ent)
	if webURL == "" && openInfo.WebURL != "" {
		webURL = openInfo.WebURL
	}
	if resumeCmd == "" && openInfo.ResumeCmd != "" {
		resumeCmd = openInfo.ResumeCmd
	}

	return EpisodeSummary{
		ID:             safeSessionID(ent.meta.ID),
		ShortID:        ent.shortID,
		Harness:        ent.meta.Harness,
		HarnessColor:   ent.harnessColor,
		Project:        ent.projectSafe,
		Title:          title,
		RawTitle:       rawTitle,
		Conclusion:     conclusion,
		Started:        formatRFC3339(ent.meta.Started),
		Updated:        formatRFC3339(ent.meta.Updated),
		RelativeTime:   formatRelativeTime(ent.meta.Updated, now),
		Score:          se.score,
		ScoreReasons:   reasons,
		IsSpawned:      ent.isSpawned,
		IsPreserved:    ent.isPreserved,
		IsNote:         ent.isNote,
		Lifecycle:      ent.meta.Lifecycle,
		Words:          ent.meta.Words,
		TotalTurns:     totalTurns,
		TouchedFiles:   touchedBadges,
		TouchedMore:    touchedMore,
		Commands:       cmds,
		Facets:         facets,
		ChildCount:     len(ent.childEntries),
		Children:       makeChildSummaries(ent.childEntries, maxChildrenShown),
		Snippets:       snippets,
		ToolMatchCount: toolMatchCount,
		TurnHits:       turnHits,
		ResumeCmd:      resumeCmd,
		WebURL:         webURL,
		OpenKind:       openInfo.OpenKind,
		OpenLabel:      openInfo.OpenLabel,
		TermURI:        openInfo.TermURI,
	}
}

func shortTouchedPath(p string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	parts := strings.Split(strings.Trim(norm, "/"), "/")
	if len(parts) <= 2 {
		return norm
	}
	return path.Join(parts[len(parts)-2], parts[len(parts)-1])
}

func extractSnippetsAndTurnHits(title string, msgs []model.Message, terms, phrases []string) ([]Snippet, []TurnHit, int) {
	return extractSnippetsAndTurnHitsForQuery(title, msgs, "", terms, phrases)
}

func extractSnippetsAndTurnHitsForQuery(title string, msgs []model.Message, freeText string, terms, phrases []string) ([]Snippet, []TurnHit, int) {
	totalTurns := len(msgs)
	if totalTurns == 0 || (len(terms) == 0 && len(phrases) == 0) {
		return []Snippet{}, []TurnHit{}, 0
	}
	litRunes := literalQueryRunes(freeText)
	termRunes := foldTermRunes(terms)
	phraseRunes := foldTermRunes(phrases)

	type candTurn struct {
		idx   int
		role  string
		text  string
		score float64
		exact bool
	}
	var (
		bestUser      *candTurn
		bestUserDup   *candTurn
		bestAssistant *candTurn
		bestFallback  *candTurn
		turnHits      = make([]TurnHit, 0, 16)
		toolMatches   = 0
	)

	for i, m := range msgs {
		if m.Role == model.RoleWrote || strings.TrimSpace(m.Text) == "" {
			continue
		}
		scanText := m.Text
		if (m.Role == model.RoleToolOutput || m.Role == model.RoleTool) && len(scanText) > 32768 {
			scanText = scanText[:32768]
		}
		hits := countTermMatches(scanText, terms, phrases)
		if hits == 0 {
			continue
		}
		distinct := 0
		for _, t := range terms {
			if containsFoldFast(scanText, t) {
				distinct++
			}
		}
		isEcho := isSelfRecallOrEcho(m.Role, m.Text)
		isDialogue := (m.Role == model.RoleUser || m.Role == model.RoleAssistant) && !isEcho
		roleWeight := turnRoleWeight(m.Role, isEcho)
		tScore := roleWeight * (1.0 + math.Log1p(float64(hits)))
		isExact := false
		if distinct >= 2 || len(litRunes) > 0 || len(phraseRunes) > 0 {
			_, exactHit, bonus := evalTurnCluster(safeText(scanText), len(terms), termRunes, phraseRunes, litRunes)
			isExact = exactHit
			tScore += bonus
		}
		tScore = math.Round(tScore*10.0) / 10.0
		turnHits = append(turnHits, TurnHit{
			TurnIndex:  i,
			TotalTurns: totalTurns,
			Role:       m.Role,
			Score:      tScore,
			IsDialogue: isDialogue,
		})
		if m.Role == model.RoleToolOutput || m.Role == model.RoleTool || m.Role == model.RoleSummary {
			toolMatches++
		}
		c := candTurn{idx: i, role: m.Role, text: m.Text, score: tScore, exact: isExact}
		switch {
		case m.Role == model.RoleUser && !isEcho:
			if isHeadlineDuplicateTurn(title, m.Text, terms, phrases, litRunes) {
				if bestUserDup == nil || c.score > bestUserDup.score {
					cc := c
					bestUserDup = &cc
				}
			} else if bestUser == nil || c.score > bestUser.score {
				cc := c
				bestUser = &cc
			}
		case m.Role == model.RoleAssistant && !isEcho:
			if !isHeadlineDuplicateTurn(title, m.Text, terms, phrases, litRunes) {
				if bestAssistant == nil || c.score > bestAssistant.score || (c.score == bestAssistant.score && c.idx > bestAssistant.idx) {
					cc := c
					bestAssistant = &cc
				}
			}
		default:
			if bestFallback == nil || c.score > bestFallback.score {
				cc := c
				bestFallback = &cc
			}
		}
	}

	chosen := make([]candTurn, 0, 3)
	topDialogue := 0.0
	if bestUser != nil {
		chosen = append(chosen, *bestUser)
		topDialogue = max(topDialogue, bestUser.score)
	}
	if bestAssistant != nil {
		chosen = append(chosen, *bestAssistant)
		topDialogue = max(topDialogue, bestAssistant.score)
	}
	if len(chosen) == 0 && bestUserDup != nil {
		chosen = append(chosen, *bestUserDup)
		topDialogue = max(topDialogue, bestUserDup.score)
	}
	if bestFallback != nil && (len(chosen) == 0 || bestFallback.exact || bestFallback.score > topDialogue) {
		chosen = append(chosen, *bestFallback)
	}
	slices.SortFunc(chosen, func(a, b candTurn) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return cmp.Compare(a.idx, b.idx)
	})
	if len(chosen) > maxSnippetsPerCard {
		chosen = chosen[:maxSnippetsPerCard]
	}

	snippets := make([]Snippet, 0, len(chosen))
	for _, c := range chosen {
		kwic, hl := buildKWICSnippetWithLit(c.text, terms, phrases, litRunes)
		if kwic == "" {
			continue
		}
		// Final post-KWIC dedup guard if another snippet exists.
		if len(chosen) > 1 && repeatsHeadline(title, kwic) {
			continue
		}
		snippets = append(snippets, Snippet{
			TurnIndex:  c.idx,
			Role:       c.role,
			Text:       kwic,
			Highlights: hl,
		})
	}
	if len(turnHits) > maxTurnHitsPerCard {
		turnHits = downsampleTurnHits(turnHits, maxTurnHitsPerCard)
	}
	return snippets, turnHits, toolMatches
}

// isHeadlineDuplicateTurn reports whether turn text starts by repeating the
// episode headline AND its strongest query cluster sits within the opening 60
// runes (when the match lies past rune 60, KWIC windows onto unseen context).
func isHeadlineDuplicateTurn(title, raw string, terms, phrases []string, litRunes []rune) bool {
	if strings.TrimSpace(title) == "" {
		return false
	}
	cleaned := cleanSnippetMarkdown(safeText(raw), terms, phrases)
	if !repeatsHeadline(title, cleaned) {
		return false
	}
	sp := bestClusterSpan(foldRunes([]rune(cleaned)), foldTermRunes(terms), foldTermRunes(phrases), litRunes)
	return sp.start <= 60
}

func turnRoleWeight(role string, isEcho bool) float64 {
	if isEcho {
		return 0.15
	}
	switch role {
	case model.RoleCommand:
		return 6.0
	case model.RoleUser:
		return 4.0
	case model.RoleEdit, model.RoleFiles:
		return 3.0
	case model.RoleAssistant:
		return 2.5
	default:
		return 0.15
	}
}

func downsampleTurnHits(hits []TurnHit, maxN int) []TurnHit {
	if len(hits) <= maxN {
		return hits
	}
	out := make([]TurnHit, 0, maxN)
	step := float64(len(hits)) / float64(maxN)
	for i := range maxN {
		start := int(float64(i) * step)
		end := min(len(hits), int(float64(i+1)*step))
		if end <= start {
			end = min(len(hits), start+1)
		}
		best := hits[start]
		for _, h := range hits[start+1 : end] {
			if h.Score > best.Score {
				best = h
			}
		}
		out = append(out, best)
	}
	return out
}

// buildKWICSnippet redacts raw text BEFORE cleaning Markdown noise and slicing
// a word-snapped KWIC window, then computes exact UTF-16 code-unit highlight
// offsets over the final string.
func buildKWICSnippet(raw string, terms, phrases []string) (string, [][2]int) {
	return buildKWICSnippetWithLit(raw, terms, phrases, nil)
}

func buildKWICSnippetWithLit(raw string, terms, phrases []string, litRunes []rune) (string, [][2]int) {
	// Redact BEFORE any cleaning or truncation so split secrets cannot slip past patterns.
	safe := safeText(raw)
	collapsed := cleanSnippetMarkdown(safe, terms, phrases)
	if collapsed == "" {
		return "", [][2]int{}
	}
	hlPhrases := phrases
	if len(litRunes) > 0 {
		hlPhrases = append(slices.Clone(phrases), string(litRunes))
	}
	runes := []rune(collapsed)
	if len(runes) <= kwicWindowRunes {
		return collapsed, utf16Highlights(collapsed, terms, hlPhrases)
	}
	sp := bestClusterSpan(foldRunes(runes), foldTermRunes(terms), foldTermRunes(phrases), litRunes)
	matchIdx := max(sp.start, 0)
	start := max(0, matchIdx-kwicWindowRunes/5)
	end := start + kwicWindowRunes
	if end > len(runes) {
		end = len(runes)
		start = max(0, end-kwicWindowRunes)
	}
	// Snap edges to word boundaries without crossing matchIdx.
	if start > 0 {
		for i := start; i < min(start+24, matchIdx); i++ {
			if runes[i] == ' ' {
				start = i + 1
				break
			}
		}
	}
	if end < len(runes) {
		floor := max(end-24, min(len(runes), max(matchIdx+1, sp.end)))
		for i := end; i > floor; i-- {
			if runes[i-1] == ' ' {
				end = i - 1
				break
			}
		}
	}
	out := strings.TrimSpace(string(runes[start:end]))
	if start > 0 {
		out = "… " + out
	}
	if end < len(runes) {
		out += " …"
	}
	return out, utf16Highlights(out, terms, hlPhrases)
}

// literalQueryRunes normalizes unquoted multi-word free text (>= 3 words, >= 16
// runes) into a folded, whitespace-collapsed phrase slice for contiguous matching.
func literalQueryRunes(freeText string) []rune {
	words := make([]string, 0, 8)
	for w := range strings.FieldsSeq(cleanSnippetMarkdown(freeText, nil, nil)) {
		if w = strings.Trim(w, `|│┃"«»`); w != "" {
			words = append(words, w)
		}
	}
	if len(words) < 3 {
		return nil
	}
	if rs := foldRunes([]rune(strings.Join(words, " "))); len(rs) >= 16 {
		return rs
	}
	return nil
}

func foldTermRunes(items []string) [][]rune {
	var out [][]rune
	for _, s := range items {
		if nr := foldRunes([]rune(strings.TrimSpace(s))); len(nr) > 0 {
			out = append(out, nr)
		}
	}
	return out
}

type clusterSpan struct {
	start, end, distinct, ordered int
	exact                         bool
}

type termOcc struct{ pos, end, ti int }

func evalTurnCluster(text string, numTerms int, termRunes, phraseRunes [][]rune, litRunes []rune) (clusterSpan, bool, float64) {
	sp := bestClusterSpan(foldRunes([]rune(cleanSnippetMarkdown(text, nil, nil))), termRunes, phraseRunes, litRunes)
	isExact := sp.exact || (numTerms >= 4 && sp.distinct == numTerms && sp.ordered == numTerms-1 && sp.end-sp.start <= 20*numTerms)
	bonus := 0.0
	if isExact {
		bonus += 80.0
	}
	if sp.distinct >= 2 {
		bonus += float64(sp.distinct*sp.distinct)*3.0 + float64(sp.ordered)*10.0
	}
	return sp, isExact, bonus
}

// bestClusterSpan finds the tightest, highest-coverage rune cluster of query
// terms/phrases inside norm using a single two-pointer sliding window, checking
// literal multi-word spans and explicit phrases first.
func bestClusterSpan(norm []rune, termRunes, phraseRunes [][]rune, litRunes []rune) clusterSpan {
	if len(litRunes) > 0 {
		if pos := indexRunes(norm, litRunes, 0); pos >= 0 {
			n := max(len(termRunes), 1)
			return clusterSpan{start: pos, end: pos + len(litRunes), distinct: n, ordered: max(0, n-1), exact: true}
		}
	}
	phraseStart, phraseEnd := -1, -1
	for _, pr := range phraseRunes {
		if pos := indexRunes(norm, pr, 0); pos >= 0 && (phraseStart < 0 || pos < phraseStart) {
			phraseStart, phraseEnd = pos, pos+len(pr)
		}
	}
	if len(termRunes) == 0 {
		return clusterSpan{start: phraseStart, end: phraseEnd, exact: phraseStart >= 0}
	}

	occs := make([]termOcc, 0, len(termRunes)*4)
	for ti, tr := range termRunes {
		for from, count := 0, 0; count < 256 && from <= len(norm)-len(tr); count++ {
			pos := indexRunes(norm, tr, from)
			if pos < 0 {
				break
			}
			occs = append(occs, termOcc{pos: pos, end: pos + len(tr), ti: ti})
			from = pos + 1
		}
	}
	if len(occs) == 0 {
		return clusterSpan{start: phraseStart, end: phraseEnd, exact: phraseStart >= 0}
	}
	slices.SortFunc(occs, func(a, b termOcc) int { return cmp.Compare(a.pos, b.pos) })

	counts := make([]int, len(termRunes))
	lastEnd := make([]int, len(termRunes))
	seenPair := make([]bool, max(1, len(termRunes)-1))
	distinct, left, bestHits := 0, 0, 0
	best := clusterSpan{start: occs[0].pos, end: occs[0].end, distinct: 1}

	for right := range occs {
		if counts[occs[right].ti] == 0 {
			distinct++
		}
		counts[occs[right].ti]++
		for occs[right].pos-occs[left].pos > kwicWindowRunes-40 {
			counts[occs[left].ti]--
			if counts[occs[left].ti] == 0 {
				distinct--
			}
			left++
		}
		if distinct >= best.distinct {
			if len(termRunes) > 1 {
				for left < right && counts[occs[left].ti] > 1 {
					if occs[left].ti+1 < len(termRunes) && occs[left+1].ti == occs[left].ti+1 {
						break
					}
					counts[occs[left].ti]--
					left++
				}
			}
			ord := 0
			if len(termRunes) >= 2 && right > left {
				for i := range lastEnd {
					lastEnd[i] = -1
				}
				clear(seenPair)
				for _, o := range occs[left : right+1] {
					if o.ti > 0 && lastEnd[o.ti-1] >= 0 && o.pos >= lastEnd[o.ti-1] && o.pos-lastEnd[o.ti-1] <= 36 && !seenPair[o.ti-1] {
						seenPair[o.ti-1] = true
						ord++
					}
					lastEnd[o.ti] = o.end
				}
			}
			spanLen, hits := occs[right].end-occs[left].pos, right-left+1
			if distinct > best.distinct ||
				(distinct == best.distinct && ord > best.ordered) ||
				(distinct == best.distinct && ord == best.ordered && len(termRunes) == 1 && hits > bestHits) ||
				(distinct == best.distinct && ord == best.ordered && len(termRunes) > 1 && spanLen < best.end-best.start) {
				best = clusterSpan{start: occs[left].pos, end: occs[right].end, distinct: distinct, ordered: ord}
				bestHits = hits
			}
		}
	}
	if phraseStart >= 0 && best.distinct <= 1 {
		return clusterSpan{start: phraseStart, end: phraseEnd, distinct: max(best.distinct, 1), exact: true}
	}
	return best
}

// utf16Highlights computes sorted, non-overlapping [start, end] UTF-16
// code-unit ranges matching terms or phrases in text (case- and ё/е-folded).
// Offsets align 1:1 with JavaScript String.prototype.slice(start, end) across
// ASCII, Cyrillic, CJK, and astral emoji.
func utf16Highlights(text string, terms, phrases []string) [][2]int {
	if text == "" || (len(terms) == 0 && len(phrases) == 0) {
		return [][2]int{}
	}
	runes := []rune(text)
	norm := make([]rune, len(runes))
	u16 := make([]int, len(runes)+1)
	pos16 := 0
	for i, r := range runes {
		u16[i] = pos16
		if r > 0xFFFF {
			pos16 += 2
		} else {
			pos16++
		}
		norm[i] = foldRune(r)
	}
	u16[len(runes)] = pos16

	needles := make([][]rune, 0, len(phrases)+len(terms))
	seen := make(map[string]bool)
	addNeedle := func(s string) {
		nr := foldRunes([]rune(strings.TrimSpace(s)))
		if len(nr) == 0 {
			return
		}
		key := string(nr)
		if !seen[key] {
			seen[key] = true
			needles = append(needles, nr)
		}
	}
	for _, p := range phrases {
		addNeedle(p)
	}
	for _, t := range terms {
		addNeedle(t)
	}

	var spans [][2]int
	for _, needle := range needles {
		from := 0
		for from <= len(norm)-len(needle) {
			idx := indexRunes(norm, needle, from)
			if idx < 0 {
				break
			}
			spans = append(spans, [2]int{u16[idx], u16[idx+len(needle)]})
			from = idx + len(needle)
		}
	}
	if len(spans) == 0 {
		return [][2]int{}
	}
	slices.SortFunc(spans, func(a, b [2]int) int {
		if c := cmp.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return cmp.Compare(a[1], b[1])
	})
	merged := spans[:0]
	for _, sp := range spans {
		if len(merged) == 0 || sp[0] > merged[len(merged)-1][1] {
			merged = append(merged, sp)
		} else if sp[1] > merged[len(merged)-1][1] {
			merged[len(merged)-1][1] = sp[1]
		}
	}
	return merged
}

func foldRune(r rune) rune {
	r = unicode.ToLower(r)
	if r == 'ё' {
		return 'е'
	}
	return r
}

func foldRunes(in []rune) []rune {
	out := make([]rune, len(in))
	for i, r := range in {
		out[i] = foldRune(r)
	}
	return out
}

func foldString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		b.WriteRune(foldRune(r))
	}
	return b.String()
}

func containsTermFold(hayLow, term string) bool {
	if term == "" || hayLow == "" {
		return false
	}
	if isASCII(term) {
		return strings.Contains(hayLow, term)
	}
	return strings.Contains(foldString(hayLow), foldString(term))
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// containsFoldFast checks whether lowerNeedle appears case-insensitively in hay
// with zero allocations for ASCII needles, falling back to full Unicode/ё-e
// folding for non-ASCII needles.
func containsFoldFast(hay, lowerNeedle string) bool {
	if lowerNeedle == "" || len(hay) < len(lowerNeedle) {
		return false
	}
	if !isASCII(lowerNeedle) {
		return strings.Contains(foldString(hay), foldString(lowerNeedle))
	}
	return indexFoldASCII(hay, lowerNeedle, 0) >= 0
}

func countFoldASCII(hay, lowerNeedle string) int {
	if lowerNeedle == "" || len(hay) < len(lowerNeedle) {
		return 0
	}
	n := 0
	pos := 0
	step := len(lowerNeedle)
	for pos <= len(hay)-step {
		idx := indexFoldASCII(hay, lowerNeedle, pos)
		if idx < 0 {
			break
		}
		n++
		pos = idx + step
	}
	return n
}

func indexFoldASCII(hay, lowerNeedle string, start int) int {
	n := len(lowerNeedle)
	limit := len(hay) - n
	first := lowerNeedle[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	for i := start; i <= limit; i++ {
		c := hay[i]
		if c != first && c != firstUpper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			hc := hay[i+j]
			if hc >= 'A' && hc <= 'Z' {
				hc += 'a' - 'A'
			}
			if hc != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func indexRunes(hay, needle []rune, start int) int {
	n := len(needle)
	if n == 0 || start+n > len(hay) {
		return -1
	}
	first := needle[0]
	limit := len(hay) - n
	for i := start; i <= limit; i++ {
		if hay[i] != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			if hay[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func countTermMatches(text string, terms, phrases []string) int {
	total := 0
	var folded string
	getFolded := func() string {
		if folded == "" {
			folded = foldString(text)
		}
		return folded
	}
	for _, p := range phrases {
		if p == "" {
			continue
		}
		if isASCII(p) {
			total += countFoldASCII(text, p)
		} else {
			total += strings.Count(getFolded(), foldString(p))
		}
	}
	for _, t := range terms {
		if t == "" {
			continue
		}
		if isASCII(t) {
			total += countFoldASCII(text, t)
		} else {
			total += strings.Count(getFolded(), foldString(t))
		}
	}
	return total
}

func computeFacetBuckets(episodes []scoredEpisode, active []ActiveFacet) map[string][]FacetBucket {
	const maxPerNamespace = 16
	counts := map[string]map[string]int{
		"repo":    {},
		"host":    {},
		"harness": {},
		"lang":    {},
		"kind":    {},
	}
	for _, se := range episodes {
		for _, tok := range se.entry.facets {
			ns, val, ok := strings.Cut(tok, ":")
			if !ok {
				continue
			}
			if m, exists := counts[ns]; exists {
				m[val]++
			}
		}
	}
	activePos := make(map[string]bool, len(active))
	activeNeg := make(map[string]bool, len(active))
	for _, af := range active {
		key := af.Namespace + ":" + af.Value
		if af.Negated {
			activeNeg[key] = true
			if m, exists := counts[af.Namespace]; exists {
				if _, present := m[af.Value]; !present {
					m[af.Value] = 0
				}
			}
		} else {
			activePos[key] = true
			if m, exists := counts[af.Namespace]; exists {
				if _, present := m[af.Value]; !present {
					m[af.Value] = 0
				}
			}
		}
	}

	out := make(map[string][]FacetBucket, len(counts))
	for ns, m := range counts {
		buckets := make([]FacetBucket, 0, len(m))
		for val, c := range m {
			key := ns + ":" + val
			buckets = append(buckets, FacetBucket{
				Value:   val,
				Count:   c,
				Active:  activePos[key],
				Negated: activeNeg[key],
			})
		}
		slices.SortFunc(buckets, func(a, b FacetBucket) int {
			if (a.Active || a.Negated) != (b.Active || b.Negated) {
				if a.Active || a.Negated {
					return -1
				}
				return 1
			}
			if c := cmp.Compare(b.Count, a.Count); c != 0 {
				return c
			}
			return strings.Compare(a.Value, b.Value)
		})
		if len(buckets) > maxPerNamespace {
			buckets = buckets[:maxPerNamespace]
		}
		out[ns] = buckets
	}
	return out
}

// Session returns a policy-checked, redacted full transcript with UTF-16
// highlights and matched turn indices for GET /api/session.
func (e *Engine) Session(harness, id, q string) (SessionResponse, bool, error) {
	return e.SessionWithFocus(harness, id, q, -1)
}

// SessionWithFocus is Session retaining an optional target focusTurn (and ±1
// adjacent turns) at Priority 0 when capping marathon transcripts.
func (e *Engine) SessionWithFocus(harness, id, q string, focusTurn int) (SessionResponse, bool, error) {
	snap := e.snapshot()
	harness = strings.TrimSpace(harness)
	id = strings.TrimSpace(id)
	if id == "" {
		return SessionResponse{}, false, nil
	}
	ent := findCatalogEntry(snap, harness, id)
	if ent == nil {
		// Never leak policy-withheld or nonexistent sessions.
		return SessionResponse{}, false, nil
	}

	full, ok, err := e.loadSessionCached(snap.stamp, ent.meta.Harness, ent.meta.ID, ent.meta.Path)
	if err != nil {
		return SessionResponse{}, false, err
	}
	var rawMsgs []model.Message
	if ok {
		rawMsgs = full.Messages
	}

	pq := ParseQuery(q, e.now(), snap.rules)
	litRunes := literalQueryRunes(pq.FreeText)
	termRunes := foldTermRunes(pq.Terms)
	phraseRunes := foldTermRunes(pq.Phrases)
	hlPhrases := pq.Phrases
	if len(litRunes) > 0 {
		hlPhrases = append(slices.Clone(pq.Phrases), string(litRunes))
	}
	title := refineTitleFromMessages(ent.title, ent.rawTitle, rawMsgs)
	rawTitle := ent.rawTitle
	if rawTitle == title {
		rawTitle = ""
	}

	// Redact BEFORE matching so raw secrets in legacy indexes can never act as
	// a match oracle through matched_turns or is_match. Treat self-recall echoes
	// as work turns so dialogue stepping skips injected recall noise.
	redactedBodies := make([]string, len(rawMsgs))
	isWorkFlags := make([]bool, len(rawMsgs))
	dialogueMatched := make([]int, 0, 8)
	workMatched := make([]int, 0, 8)
	matchedSet := make(map[int]bool)
	bestMatchedTurn := 0
	bestTurnScore := -1.0
	for i, m := range rawMsgs {
		if m.Role == model.RoleWrote {
			isWorkFlags[i] = true
			continue
		}
		isWork := model.IsWorkRole(m.Role) || isSelfRecallOrEcho(m.Role, m.Text)
		isWorkFlags[i] = isWork
		safeBody := clipMessageBodyForHarness(ent.meta.Harness, safeText(m.Text), 16000)
		redactedBodies[i] = safeBody
		if pq.FreeText != "" {
			hits := countTermMatches(safeBody, pq.Terms, pq.Phrases)
			if hits > 0 {
				matchedSet[i] = true
				if isWork {
					workMatched = append(workMatched, i)
				} else {
					dialogueMatched = append(dialogueMatched, i)
				}
				tScore := turnRoleWeight(m.Role, isWork) * (1.0 + math.Log1p(float64(hits)))
				if len(pq.Terms) >= 2 || len(litRunes) > 0 || len(phraseRunes) > 0 {
					_, _, bonus := evalTurnCluster(safeBody, len(pq.Terms), termRunes, phraseRunes, litRunes)
					tScore += bonus
				}
				if tScore > bestTurnScore {
					bestTurnScore = tScore
					bestMatchedTurn = i
				}
			}
		}
	}

	effFocus := focusTurn
	if effFocus < 0 && bestTurnScore > 0 {
		effFocus = bestMatchedTurn
	}
	selectedIdx, capped := selectSessionMessageIndicesWithFocus(len(rawMsgs), isWorkFlags, dialogueMatched, workMatched, maxSessionMessages, effFocus)
	msgs := make([]SessionMessage, 0, len(selectedIdx))
	matchedTurns := make([]int, 0, min(len(dialogueMatched)+len(workMatched), len(selectedIdx)))
	dialogueMatchedOut := make([]int, 0, min(len(dialogueMatched), len(selectedIdx)))
	for _, idx := range selectedIdx {
		m := rawMsgs[idx]
		if m.Role == model.RoleWrote {
			continue
		}
		safeBody := redactedBodies[idx]
		var hl [][2]int
		isMatch := matchedSet[idx]
		isWork := isWorkFlags[idx]
		if pq.FreeText != "" && isMatch {
			hl = utf16Highlights(safeBody, pq.Terms, hlPhrases)
			matchedTurns = append(matchedTurns, idx)
			if !isWork {
				dialogueMatchedOut = append(dialogueMatchedOut, idx)
			}
		} else {
			hl = [][2]int{}
		}
		msgs = append(msgs, SessionMessage{
			TurnIndex:  idx,
			Role:       m.Role,
			Text:       safeBody,
			Time:       formatRFC3339(m.Time),
			IsWork:     isWork,
			IsMatch:    isMatch,
			Highlights: hl,
		})
	}

	var parent *ParentSummary
	if ent.parentKey != "" {
		if p, exists := snap.byKey[ent.parentKey]; exists {
			parent = &ParentSummary{
				ID:      safeSessionID(p.meta.ID),
				ShortID: p.shortID,
				Harness: p.meta.Harness,
				Title:   p.title,
			}
		}
	}

	touched := slices.Clone(ent.touchedSafe)
	if touched == nil {
		touched = []string{}
	}
	cmds := rankDisplayCommands(ent.commands, pq.Terms, pq.Phrases, 4)
	facets := slices.Clone(ent.facets)
	if facets == nil {
		facets = []string{}
	}
	resumeCmd, webURL := e.cfg.Resume(ent.meta.Harness, ent.meta.ID, ent.meta.Path)
	openInfo := e.resolveOpenInfo(ent)
	if webURL == "" && openInfo.WebURL != "" {
		webURL = openInfo.WebURL
	}
	if resumeCmd == "" && openInfo.ResumeCmd != "" {
		resumeCmd = openInfo.ResumeCmd
	}

	return SessionResponse{
		ID:                   safeSessionID(ent.meta.ID),
		ShortID:              ent.shortID,
		Harness:              ent.meta.Harness,
		HarnessColor:         ent.harnessColor,
		Project:              ent.projectSafe,
		Title:                title,
		RawTitle:             rawTitle,
		Started:              formatRFC3339(ent.meta.Started),
		Updated:              formatRFC3339(ent.meta.Updated),
		Words:                ent.meta.Words,
		TouchedFiles:         touched,
		Commands:             cmds,
		Facets:               facets,
		ResumeCmd:            resumeCmd,
		WebURL:               webURL,
		OpenKind:             openInfo.OpenKind,
		OpenLabel:            openInfo.OpenLabel,
		TermURI:              openInfo.TermURI,
		Parent:               parent,
		Children:             makeChildSummaries(ent.childEntries, 0),
		MessagesTotal:        len(rawMsgs),
		MessagesCapped:       capped,
		BestMatchedTurn:      bestMatchedTurn,
		MatchedTurns:         matchedTurns,
		DialogueMatchedTurns: dialogueMatchedOut,
		Messages:             msgs,
	}, true, nil
}

func findCatalogEntry(snap *catalogSnapshot, harness, id string) *catalogEntry {
	if harness != "" {
		if ent, ok := snap.byKey[model.SessionKey(harness, id)]; ok {
			return ent
		}
		return nil
	}
	if cands := snap.byID[id]; len(cands) > 0 {
		return cands[0]
	}
	return nil
}

// selectSessionMessageIndices keeps turns deterministically under capN using
// dialogue-first priority: (1) dialogueMatched + ±1 adjacent dialogue turns,
// (2) opening turns (0..10) + final concluding dialogue turns, (3) workMatched,
// (4) remaining chronological turns.
func selectSessionMessageIndices(total int, isWork []bool, dialogueMatched, workMatched []int, capN int) ([]int, bool) {
	return selectSessionMessageIndicesWithFocus(total, isWork, dialogueMatched, workMatched, capN, -1)
}

func selectSessionMessageIndicesWithFocus(total int, isWork []bool, dialogueMatched, workMatched []int, capN, focusTurn int) ([]int, bool) {
	if total <= capN {
		out := make([]int, total)
		for i := range total {
			out[i] = i
		}
		return out, false
	}
	keep := make(map[int]bool, capN)
	addIdx := func(i int) {
		if i >= 0 && i < total && len(keep) < capN {
			keep[i] = true
		}
	}
	isDialogueAt := func(i int) bool {
		return i >= 0 && i < len(isWork) && !isWork[i]
	}

	// 0. Explicit focusTurn (e.g. sparkline tick click on a marathon session) + ±1 neighbors.
	if focusTurn >= 0 && focusTurn < total {
		addIdx(focusTurn)
		addIdx(focusTurn - 1)
		addIdx(focusTurn + 1)
	}

	// 1. All dialogue matches + ±1 adjacent dialogue context turns.
	for _, idx := range dialogueMatched {
		addIdx(idx)
		if isDialogueAt(idx - 1) {
			addIdx(idx - 1)
		}
		if isDialogueAt(idx + 1) {
			addIdx(idx + 1)
		}
	}
	// 2. Opener (0..10) and final concluding dialogue turns.
	for i := range min(total, 11) {
		addIdx(i)
	}
	finalDialogueBudget := min(24, max(0, capN-len(keep)))
	for i := total - 1; i >= 0 && finalDialogueBudget > 0 && len(keep) < capN; i-- {
		if isDialogueAt(i) && !keep[i] {
			keep[i] = true
			finalDialogueBudget--
		}
	}
	// 3. Matching work turns.
	for _, idx := range workMatched {
		addIdx(idx)
	}
	// 4. Remaining chronological turns (dialogue first, then tail turns).
	for i := range total {
		if len(keep) >= capN {
			break
		}
		if isDialogueAt(i) {
			addIdx(i)
		}
	}
	for i := total - 1; i >= 0 && len(keep) < capN; i-- {
		addIdx(i)
	}

	out := make([]int, 0, len(keep))
	for idx := range keep {
		out = append(out, idx)
	}
	slices.Sort(out)
	return out, true
}

func clipMessageBody(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n… [truncated]"
}

func clipMessageBodyForHarness(harness, s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if IsWebHarness(harness) {
		if prose, sourcesTail, ok := strings.Cut(s, "\n\nSources:\n"); ok {
			tail := "\n\nSources:\n" + clipUTF8Prefix(sourcesTail, min(6000, maxBytes/3))
			if len(sourcesTail) > min(6000, maxBytes/3) {
				tail += "\n… [truncated]"
			}
			proseBudget := max(1024, maxBytes-len(tail)-20)
			if len(prose) > proseBudget {
				return clipUTF8Prefix(prose, proseBudget) + "\n… [truncated]" + tail
			}
			return prose + tail
		}
	}
	return clipMessageBody(s, maxBytes)
}

func clipUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
