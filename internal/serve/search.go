package serve

import (
	"cmp"
	"context"
	"math"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/cjkfold"
	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/query"
	"github.com/vshulcz/deja-vu/internal/utf8cut"
)

var trailingShardSuffixRE = regexp.MustCompile(`(?:\s*(?:\(\d+\)|#\d+|\[part\s*\d+\]))+$`)

const (
	defaultSearchLimit = 30
	maxSearchLimit     = 200
	searchPoolWindow   = 40
	searchPoolCap      = 32
	maxTouchedBadges   = 4
	maxDisplayCommands = 2
	maxChildrenShown   = 12
	maxSnippetsPerCard = 2
	maxTurnHitsPerCard = 48
	maxSessionMessages = 500
	kwicWindowRunes    = 240
)

type scoredEpisode struct {
	entry          *catalogEntry
	score          float64
	reasons        []string
	loaded         *model.Session
	loadedHydrated bool
	matchedCount   int
	fallbackChild  *scoredEpisode
}

var cardDialogueStubRoles = map[string]bool{
	model.RoleUser:       true,
	model.RoleAssistant:  true,
	model.RoleSummary:    true,
	model.RoleCommand:    true,
	model.RoleEdit:       true,
	model.RoleFiles:      true,
	index.RoleStubOthers: true,
}

// Search executes a Booru-faceted, Action-Authority ranked search over the
// warm catalog and indexed transcripts.
func (e *Engine) Search(req SearchRequest) SearchResponse {
	return e.SearchContext(context.Background(), req)
}

// SearchContext executes Search honoring ctx cancellation between retrieval stages.
func (e *Engine) SearchContext(ctx context.Context, req SearchRequest) SearchResponse {
	if ctx == nil {
		ctx = context.Background()
	}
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
	if pq.AsOfTime.IsZero() && strings.TrimSpace(req.AsOf) != "" {
		if rawAsOf, asOfTime, ok := parseAsOfValue(req.AsOf, now); ok {
			pq.AsOfRaw = rawAsOf
			pq.AsOfTime = asOfTime
		}
	}
	includeSpawned := req.IncludeSpawned || hasExplicitSpawnedFacet(pq.ActiveFacets)

	// Step 0: Fast in-memory facet & time pre-filter (~0.1 ms). If zero catalog
	// entries match the active facets/since/as_of filter, skip all disk & embedding I/O.
	hasFilters := len(pq.ActiveFacets) > 0 || !pq.SinceTime.IsZero() || !pq.AsOfTime.IsZero()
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
				AsOf:             pq.AsOfRaw,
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
		episodes := e.buildEpisodePage(snap, visibleMatched[pageStart:pageEnd], pq, now, nil)
		elapsedMs := math.Round(float64(time.Since(start).Microseconds())/100.0) / 10.0
		return SearchResponse{
			Query:            pq.Raw,
			FreeText:         pq.FreeText,
			Terms:            pq.Terms,
			ActiveFacets:     pq.ActiveFacets,
			Since:            pq.SinceRaw,
			AsOf:             pq.AsOfRaw,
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

	effPQ := pq
	effPQ.Terms = filterSubstantiveTerms(pq.Terms)
	canceledResponse := func() SearchResponse {
		elapsedMs := math.Round(float64(time.Since(start).Microseconds())/100.0) / 10.0
		return SearchResponse{
			Query:          pq.Raw,
			FreeText:       pq.FreeText,
			Terms:          pq.Terms,
			ActiveFacets:   pq.ActiveFacets,
			Since:          pq.SinceRaw,
			AsOf:           pq.AsOfRaw,
			Sort:           sortMode,
			IncludeSpawned: includeSpawned,
			ElapsedMs:      elapsedMs,
			PolicyWithheld: snap.policyWithheld,
			PolicyRule:     snap.policyRule,
			Episodes:       []EpisodeSummary{},
		}
	}
	if ctx.Err() != nil {
		return canceledResponse()
	}

	// Step 1: Run trigram-safe full-text lookup + warm catalog scoring FIRST so
	// crisp code/identifier queries never block on cold :8090 GPU batches while
	// conceptual/cross-lingual queries with weak lexical hits get a full rescue budget.
	textHits, msgHits, sessionIDF := e.lookupTextHitsWithIDF(snap.stamp, effPQ)
	if ctx.Err() != nil {
		return canceledResponse()
	}

	var termCatalogDF map[string]int
	if len(effPQ.Terms) >= 2 {
		termCatalogDF = countCatalogAndHitsDF(snap.entries, effPQ.Terms, msgHits)
	}
	termWeights := computeQueryTermWeights(snap.visibleCount, effPQ.Terms, termCatalogDF, sessionIDF)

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
	countedVisible := make(map[string]bool, 32)
	countedCollapsedParents := make(map[string]bool, 16)
	isCodeQuery := queryHasCodeSymbol(effPQ)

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
		det := scoreEntryDetailedWithIDF(ent, preHits, effPQ, termWeights, now)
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
		if det.score > 0 && hasSubstantiveReason(det.reasons) {
			qualifies := len(effPQ.Terms) < 3 || det.phraseMatched || det.matchedCount >= 2 || (det.loneAction && termCatalogDF[det.loneTerm] <= 5)
			if includeSpawned || !ent.isSpawned {
				if det.exactMatched {
					hasExactHit = true
				}
				if qualifies {
					if !countedVisible[ent.key] {
						countedVisible[ent.key] = true
						if !countedCollapsedParents[ent.key] {
							substantiveLexCount++
						}
					}
					if det.score > topLexScore {
						topLexScore = det.score
					}
				}
			} else if ent.collapsedUnder != "" && det.score >= 4.0 {
				if rootEnt, ok := snap.byKey[ent.collapsedUnder]; ok && !rootEnt.isSpawned && matchesFacetAndTimeFilters(rootEnt, effPQ) {
					if det.exactMatched {
						hasExactHit = true
					}
					if qualifies {
						if !countedVisible[ent.collapsedUnder] && !countedCollapsedParents[ent.collapsedUnder] {
							countedCollapsedParents[ent.collapsedUnder] = true
							substantiveLexCount++
						}
						propMult := 0.60
						propCap := 18.0
						if isCodeQuery || det.exactMatched {
							propMult = 0.85
							propCap = 45.0
						}
						propEst := min(propCap, math.Round(det.score*propMult*10.0)/10.0)
						if propEst > topLexScore {
							topLexScore = propEst
						}
					}
				}
			}
		}
	}

	strongLexical := hasExactHit || (substantiveLexCount >= 5 && topLexScore >= 22.0)
	explicitEmbedTimeout := strings.TrimSpace(os.Getenv("DEJA_SERVE_EMBED_TIMEOUT_MS")) != ""
	broadStrongLexical := strongLexical && substantiveLexCount >= 20 && !explicitEmbedTimeout
	cacheOnly := hasExactHit || broadStrongLexical || (len(effPQ.Terms) == 1 && len(effPQ.Phrases) == 0 && isCodeSymbolQuery(effPQ.Terms[0], effPQ.FreeText) && substantiveLexCount > 0)
	semHits := e.lookupSemanticHitsContext(ctx, snap, effPQ, visibleEligibleByKey, strongLexical, cacheOnly, broadStrongLexical)
	if ctx.Err() != nil {
		return canceledResponse()
	}
	hasSubstantiveLex := substantiveLexCount > 0

	allMatched := make([]scoredEpisode, 0, 64)
	visibleMatched := make([]scoredEpisode, 0, 64)
	visibleIdxByKey := make(map[string]int, 64)
	parentBoost := make(map[string]float64)
	parentUnmatchedProp := make(map[string]float64)
	bestChildByParent := make(map[string]scoredEpisode)

	for i, ent := range eligibleEntries {
		lp := lexPre[i]
		score := lp.lexScore
		reasons := lp.lexReasons
		sh, hasSem := semHits[ent.key]

		// Multi-word 1-of-N lexical dilution filter: on >=3 terms without phrase
		// match or semantic support, drop single-word collisions ("architecture",
		// "sleep") unless that lone word is a rare action anchor in the catalog.
		if score > 0 && len(effPQ.Terms) >= 3 && !lp.phraseMatched && !hasSem && lp.matchedCount == 1 {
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
			score, reasons = fuseLexicalAndSemanticWithContext(ent, score, reasons, sh, now, hasSubstantiveLex)
		}
		if score <= 0 {
			continue
		}
		se := scoredEpisode{
			entry:        ent,
			score:        score,
			reasons:      reasons,
			loaded:       lp.loaded,
			matchedCount: lp.matchedCount,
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
			propMult := 0.60
			propCap := 18.0
			if isCodeQuery || lp.exactMatched {
				propMult = 0.85
				propCap = 45.0
			}
			propScore := max(boost, min(propCap, math.Round(lp.lexScore*propMult*10.0)/10.0))
			if propScore > parentUnmatchedProp[ent.collapsedUnder] {
				parentUnmatchedProp[ent.collapsedUnder] = propScore
			}
			if prev, ok := bestChildByParent[ent.collapsedUnder]; !ok || se.score > prev.score {
				bestChildByParent[ent.collapsedUnder] = se
			}
		}
	}

	// Propagate bounded boost from substantive lexical collapsed child matches to
	// their visible root parent episode (never injecting unmatched parents in sort=date).
	for rootKey, boost := range parentBoost {
		var childCopy *scoredEpisode
		if bestChild, ok := bestChildByParent[rootKey]; ok {
			c := bestChild
			childCopy = &c
		}
		if idx, ok := visibleIdxByKey[rootKey]; ok {
			visibleMatched[idx].score = math.Round((visibleMatched[idx].score+boost)*10.0) / 10.0
			if !slices.Contains(visibleMatched[idx].reasons, "swarm") {
				visibleMatched[idx].reasons = append(visibleMatched[idx].reasons, "swarm")
			}
			if visibleMatched[idx].fallbackChild == nil && childCopy != nil {
				visibleMatched[idx].fallbackChild = childCopy
			}
		} else if sortMode != "date" {
			if rootEnt, ok := snap.byKey[rootKey]; ok && !rootEnt.isSpawned && matchesFacetAndTimeFilters(rootEnt, effPQ) {
				propScore := max(boost, parentUnmatchedProp[rootKey])
				matchedCount := 0
				if childCopy != nil {
					matchedCount = childCopy.matchedCount
				}
				visibleIdxByKey[rootKey] = len(visibleMatched)
				visibleMatched = append(visibleMatched, scoredEpisode{
					entry:         rootEnt,
					score:         propScore,
					reasons:       []string{"swarm"},
					matchedCount:  matchedCount,
					fallbackChild: childCopy,
				})
			}
		}
	}

	// Sort visible episodes by Action-Authority score (applying ViewAsOf temporal
	// supersession and thread-duplicate diversity decay) or newest first.
	if sortMode == "relevance" {
		applyServeViewAsOf(visibleMatched, effPQ)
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
	if ctx.Err() != nil {
		return canceledResponse()
	}

	episodes := e.buildEpisodePage(snap, pageSlice, effPQ, now, msgHits)

	elapsedMs := math.Round(float64(time.Since(start).Microseconds())/100.0) / 10.0
	return SearchResponse{
		Query:            pq.Raw,
		FreeText:         pq.FreeText,
		Terms:            pq.Terms,
		ActiveFacets:     pq.ActiveFacets,
		Since:            pq.SinceRaw,
		AsOf:             pq.AsOfRaw,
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

func snippetCacheKey(ent *catalogEntry, freeText string, fallbackChild *scoredEpisode) string {
	snipKey := entryVersionKey(ent) + "\x00" + strings.ToLower(strings.TrimSpace(freeText))
	if fallbackChild != nil && fallbackChild.entry != nil {
		snipKey += "\x00fc:" + entryVersionKey(fallbackChild.entry)
	}
	return snipKey
}

func (e *Engine) buildEpisodePage(snap *catalogSnapshot, pageSlice []scoredEpisode, pq ParsedQuery, now time.Time, msgHits map[string]messageScoreHits) []EpisodeSummary {
	if len(pageSlice) == 0 {
		return []EpisodeSummary{}
	}
	gs := e.getGlueSnapshot(snap)
	e.batchHydratePageSessions(snap, pageSlice, pq, msgHits)
	episodes := make([]EpisodeSummary, len(pageSlice))
	if len(pageSlice) == 1 {
		episodes[0] = e.buildEpisodeSummaryWithGlue(snap, gs, pageSlice[0], pq, now)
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
				episodes[idx] = e.buildEpisodeSummaryWithGlue(snap, gs, pageSlice[idx], pq, now)
			}
		})
	}
	wg.Wait()
	return episodes
}

func (e *Engine) batchHydratePageSessions(snap *catalogSnapshot, pageSlice []scoredEpisode, pq ParsedQuery, msgHits map[string]messageScoreHits) {
	normFree := strings.ToLower(strings.TrimSpace(pq.FreeText))
	dialogueIDs := make([]index.Identity, 0, len(pageSlice))
	dialogueIdxByKey := make(map[string][]int, len(pageSlice))
	fullIDs := make([]index.Identity, 0, len(pageSlice))
	fullIdxByKey := make(map[string][]int, len(pageSlice))

	for i := range pageSlice {
		se := &pageSlice[i]
		ent := se.entry
		needsHydrate := pq.FreeText != "" || isWeakTitle(ent.rawTitle) || strings.TrimSpace(ent.meta.Settled) == ""
		if !needsHydrate || (se.loaded != nil && len(se.loaded.Messages) > 0 && (se.loadedHydrated || se.loaded.Held <= len(se.loaded.Messages))) {
			continue
		}
		snipKey := snippetCacheKey(ent, normFree, se.fallbackChild)
		if _, ok := e.getSnippetCache(snipKey); ok {
			continue
		}
		fullSessKey := "full\x00" + entryVersionKey(ent)
		if cachedSess, ok, hit := e.getSessionCache(fullSessKey); hit && ok && len(cachedSess.Messages) > 0 {
			sCopy := cachedSess
			se.loaded = &sCopy
			se.loadedHydrated = true
			continue
		}
		if ent.meta.Harness == "" || ent.meta.ID == "" {
			continue
		}
		wantFull := false
		if normFree != "" {
			if mh, hasMH := msgHits[ent.key]; hasMH && mh.toolHits > 0 {
				wantFull = true
			}
		}
		if wantFull {
			if _, seen := fullIdxByKey[ent.key]; !seen {
				fullIDs = append(fullIDs, index.Identity{Harness: ent.meta.Harness, ID: ent.meta.ID})
			}
			fullIdxByKey[ent.key] = append(fullIdxByKey[ent.key], i)
		} else {
			if _, seen := dialogueIdxByKey[ent.key]; !seen {
				dialogueIDs = append(dialogueIDs, index.Identity{Harness: ent.meta.Harness, ID: ent.meta.ID})
			}
			dialogueIdxByKey[ent.key] = append(dialogueIdxByKey[ent.key], i)
		}
	}
	if len(dialogueIDs) > 0 {
		if stubList, err := index.FindManyByIdentityInRoles(e.cfg.IndexDir, dialogueIDs, cardDialogueStubRoles); err == nil {
			for _, s := range stubList {
				if len(s.Messages) == 0 {
					continue
				}
				for _, pageIdx := range dialogueIdxByKey[s.Key()] {
					sCopy := s
					pageSlice[pageIdx].loaded = &sCopy
					pageSlice[pageIdx].loadedHydrated = true
				}
			}
		}
	}
	if len(fullIDs) > 0 {
		if fullList, err := index.FindManyByIdentity(e.cfg.IndexDir, fullIDs); err == nil {
			for _, s := range fullList {
				if len(s.Messages) == 0 {
					continue
				}
				k := s.Key()
				if ent, ok := snap.byKey[k]; ok {
					e.putSessionCache("full\x00"+entryVersionKey(ent), s, true)
				}
				for _, pageIdx := range fullIdxByKey[k] {
					sCopy := s
					pageSlice[pageIdx].loaded = &sCopy
					pageSlice[pageIdx].loadedHydrated = true
				}
			}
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

var hyphenatedStopWords = map[string]bool{
	"из-за": true, "из-под": true,
	"по-моему": true, "по-твоему": true, "по-своему": true,
	"по-прежнему": true, "по-видимому": true, "по-настоящему": true,
	"какой-то": true, "какая-то": true, "какое-то": true, "какие-то": true,
	"кого-то": true, "кому-то": true, "кем-то": true,
	"почему-то": true, "зачем-то": true, "отчего-то": true,
	"куда-то": true, "откуда-то": true,
	"где-то": true, "когда-то": true,
	"что-то": true, "чего-то": true, "чему-то": true, "чем-то": true,
	"кто-то": true, "кого-либо": true, "что-либо": true, "кто-либо": true,
	"как-то": true, "как-нибудь": true, "кто-нибудь": true, "что-нибудь": true,
	"какой-нибудь": true, "где-нибудь": true, "когда-нибудь": true,
	"кое-что": true, "кое-кто": true, "кое-как": true,
	"все-таки": true, "всё-таки": true, "то-то": true,
	"во-первых": true, "во-вторых": true,
}

func filterSubstantiveTerms(terms []string) []string {
	if len(terms) == 0 {
		return nil
	}
	out := make([]string, 0, len(terms))
	for _, t := range terms {
		if hyphenatedStopWords[foldString(t)] {
			continue
		}
		out = append(out, t)
	}
	if len(out) == 0 {
		return terms
	}
	return out
}

func isNumericOrResolutionToken(tok string) bool {
	if tok == "" {
		return false
	}
	parts := strings.FieldsFunc(tok, func(r rune) bool {
		return r == 'x' || r == '×'
	})
	if len(parts) == 0 {
		return false
	}
	// Single pure-digit token ("1920", "2026") or multi-part resolution ("1920x1080", "1280x720").
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, r := range p {
			if !unicode.IsDigit(r) {
				return false
			}
		}
	}
	return true
}

func countAlphabeticRunes(tok string) int {
	n := 0
	for _, r := range tok {
		if unicode.IsLetter(r) {
			n++
		}
	}
	return n
}

// lexicalIndexQuery builds a trigram-safe query string for index.SearchDetailed
// by extracting >= 3-byte alphanumeric/identifier runs and dropping high-DF
// stop words and standalone punctuation/dashes/gutters ("—", "│", "18–22") that
// would otherwise contain zero trigrams and trigger full records.bin scans.
func lexicalIndexQuery(pq ParsedQuery) string {
	type lexCandidate struct {
		text     string
		isNumRes bool
		score    int
		order    int
	}

	phrases := make([]string, 0, len(pq.Phrases))
	for _, p := range pq.Phrases {
		if p = strings.TrimSpace(p); len(p) >= 3 {
			phrases = append(phrases, `"`+p+`"`)
		}
	}

	seen := make(map[string]bool, len(pq.Terms))
	cands := make([]lexCandidate, 0, len(pq.Terms))
	hasAlphaTerm := len(phrases) > 0

	for _, raw := range pq.Terms {
		foldedRaw := foldString(raw)
		if hyphenatedStopWords[foldedRaw] {
			continue
		}
		for _, tok := range strings.FieldsFunc(foldedRaw, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
		}) {
			tok = strings.Trim(tok, "_")
			if len(tok) < 3 || queryStopWords[tok] || seen[tok] {
				continue
			}
			seen[tok] = true
			numRes := isNumericOrResolutionToken(tok)
			if !numRes && countAlphabeticRunes(tok) >= 3 {
				hasAlphaTerm = true
			}
			sig := len([]rune(tok))
			if strings.ContainsRune(tok, '_') {
				sig += 4
			}
			if !numRes && countAlphabeticRunes(tok) > 0 && strings.ContainsAny(tok, "0123456789") {
				sig += 2
			}
			cands = append(cands, lexCandidate{
				text:     tok,
				isNumRes: numRes,
				score:    sig,
				order:    len(cands),
			})
		}
	}

	filtered := make([]lexCandidate, 0, len(cands))
	for _, c := range cands {
		if hasAlphaTerm && c.isNumRes {
			continue
		}
		c.order = len(filtered)
		filtered = append(filtered, c)
	}

	const maxLexTokens = 8
	budget := maxLexTokens - len(phrases)
	if budget < 0 {
		phrases = phrases[:maxLexTokens]
		budget = 0
	}
	if len(filtered) > budget && budget > 0 {
		top := append([]lexCandidate(nil), filtered...)
		slices.SortFunc(top, func(a, b lexCandidate) int {
			if c := cmp.Compare(b.score, a.score); c != 0 {
				return c
			}
			return cmp.Compare(a.order, b.order)
		})
		keep := make([]bool, len(filtered))
		for i := 0; i < budget; i++ {
			keep[top[i].order] = true
		}
		kept := make([]lexCandidate, 0, budget)
		for i, c := range filtered {
			if keep[i] {
				kept = append(kept, c)
			}
		}
		filtered = kept
	} else if budget == 0 {
		filtered = nil
	}

	parts := make([]string, 0, len(phrases)+len(filtered))
	parts = append(parts, phrases...)
	for _, c := range filtered {
		parts = append(parts, c.text)
	}
	return strings.Join(parts, " ")
}

func hasInnerCamelCase(tok string) bool {
	runes := []rune(strings.TrimSpace(tok))
	if len(runes) < 3 {
		return false
	}
	for i := 1; i < len(runes); i++ {
		if unicode.IsUpper(runes[i]) && unicode.IsLower(runes[i-1]) {
			return true
		}
		if i+1 < len(runes) && (unicode.IsUpper(runes[i-1]) || unicode.IsDigit(runes[i-1])) && unicode.IsUpper(runes[i]) && unicode.IsLower(runes[i+1]) {
			return true
		}
	}
	return false
}

func isCodeSymbolQuery(term, rawQuery string) bool {
	if strings.ContainsAny(term, "_/\\.:") {
		return true
	}
	trimmed := strings.TrimSpace(rawQuery)
	if trimmed == "" {
		return false
	}
	hasUpper := false
	hasLower := false
	for _, r := range trimmed {
		if unicode.IsUpper(r) {
			hasUpper = true
		} else if unicode.IsLower(r) {
			hasLower = true
		}
	}
	if hasUpper && !hasLower && len(trimmed) >= 3 {
		return true
	}
	for _, w := range strings.Fields(trimmed) {
		w = strings.Trim(w, `"'()[]{},;!?`)
		if hasInnerCamelCase(w) {
			return true
		}
	}
	return false
}

func queryHasCodeSymbol(pq ParsedQuery) bool {
	if isCodeSymbolQuery("", pq.FreeText) {
		return true
	}
	for _, t := range pq.Terms {
		if isCodeSymbolQuery(t, pq.FreeText) {
			return true
		}
	}
	return false
}

func entryTitleText(ent *catalogEntry) string {
	if ent.title != "" {
		return ent.title
	}
	return ent.titleLow
}

func entryRawTitleText(ent *catalogEntry) string {
	if ent.rawTitle != "" {
		return ent.rawTitle
	}
	return ent.rawTitleLow
}

func entryProjectText(ent *catalogEntry) string {
	if ent.projectSafe != "" {
		return ent.projectSafe
	}
	return ent.projectLow
}

func countCatalogTermDF(entries []*catalogEntry, terms []string) map[string]int {
	return countCatalogAndHitsDF(entries, terms, nil)
}

func countCatalogAndHitsDF(entries []*catalogEntry, terms []string, msgHits map[string]messageScoreHits) map[string]int {
	df := make(map[string]int, len(terms))
	if len(terms) == 0 {
		return df
	}
	for _, ent := range entries {
		if ent.isSpawned {
			continue
		}
		var matchedTerms map[string]bool
		if msgHits != nil {
			matchedTerms = msgHits[ent.key].matchedTerms
		}
		titleText := entryTitleText(ent)
		projText := entryProjectText(ent)
		touched := ent.touchedSafe
		if len(touched) == 0 {
			touched = ent.touchedLow
		}
		cmds := ent.commands
		for _, term := range terms {
			if (matchedTerms != nil && matchedTerms[term]) ||
				containsTermFold(titleText, term) ||
				containsTermFold(ent.settledLow, term) ||
				containsTermFold(ent.noteLow, term) ||
				containsTermFold(projText, term) {
				df[term]++
				continue
			}
			hit := false
			for _, p := range touched {
				if containsTermFold(p, term) {
					hit = true
					break
				}
			}
			if !hit {
				for _, c := range cmds {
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

func computeQueryTermWeights(visibleN int, terms []string, df map[string]int, sessionIDF map[string]float64) map[string]float64 {
	weights := make(map[string]float64, len(terms))
	if len(terms) == 0 {
		return weights
	}
	if len(terms) == 1 {
		weights[terms[0]] = 1.0
		return weights
	}
	n := float64(visibleN)
	if n < 1 {
		n = 1
	}
	rawIDF := make([]float64, len(terms))
	sumIDF := 0.0
	for i, term := range terms {
		d := float64(df[term])
		if d > n {
			d = n
		}
		idf := math.Log(1.0 + (n-d+0.5)/(d+0.5))
		if sessionIDF != nil {
			if sidf, ok := sessionIDF[foldString(term)]; ok && sidf > 0 && (d == 0 || sidf < idf) {
				idf = sidf
			} else if sidf, ok := sessionIDF[term]; ok && sidf > 0 && (d == 0 || sidf < idf) {
				idf = sidf
			}
		}
		if idf < 0 {
			idf = 0
		}
		rawIDF[i] = idf
		sumIDF += idf
	}
	meanIDF := sumIDF / float64(len(terms))
	if meanIDF <= 1e-9 {
		for _, term := range terms {
			weights[term] = 1.0
		}
		return weights
	}
	for i, term := range terms {
		w := rawIDF[i] / meanIDF
		if w < 0.30 {
			w = 0.30
		} else if w > 2.80 {
			w = 2.80
		}
		weights[term] = w
	}
	return weights
}

func parseAsOfValue(raw string, now time.Time) (string, time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", time.Time{}, false
	}
	if len(raw) == len("2006-01-02") {
		if t, err := time.Parse("2006-01-02", raw); err == nil {
			return raw, t.UTC().Add(24*time.Hour - time.Nanosecond), true
		}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		utc := t.UTC()
		return utc.Format(time.RFC3339), utc, true
	}
	rel := strings.TrimPrefix(strings.ToLower(raw), "-")
	if len(rel) >= 2 {
		unit := rel[len(rel)-1]
		numStr := rel[:len(rel)-1]
		if n, err := strconv.Atoi(numStr); err == nil && n > 0 {
			var t time.Time
			switch unit {
			case 'h':
				t = now.UTC().Add(-time.Duration(n) * time.Hour)
			case 'd':
				t = now.UTC().AddDate(0, 0, -n)
			case 'w':
				t = now.UTC().AddDate(0, 0, -7*n)
			case 'm':
				t = now.UTC().AddDate(0, -n, 0)
			}
			if !t.IsZero() {
				return raw, t, true
			}
		}
	}
	return "", time.Time{}, false
}

var archivalQueryKeywords = []string{
	"originally", "initial", "initially", "before", "used to", "previous",
	"previously", "old", "deprecated", "history", "historical", "archive",
	"раньше", "изначально", "первоначально", "ранее", "старый", "старая",
	"старое", "история", "архив", "прежде",
}

func isArchivalServeQuery(q string) bool {
	if strings.TrimSpace(q) == "" {
		return false
	}
	for _, kw := range archivalQueryKeywords {
		if containsWordTermFold(q, kw) {
			return true
		}
	}
	return false
}

func concretePrimaryRepo(ent *catalogEntry) string {
	if ent == nil {
		return ""
	}
	p := strings.TrimSpace(ent.projectLow)
	switch p {
	case "", "~", ".", "/", "/tmp", "/root":
		return ""
	}
	return p
}

func isDemotedLifecycle(lc string) bool {
	switch strings.ToLower(strings.TrimSpace(lc)) {
	case model.LifecycleSuperseded, model.LifecycleRejected, model.LifecycleStale:
		return true
	}
	return false
}

func applyServeViewAsOf(episodes []scoredEpisode, pq ParsedQuery) {
	if len(episodes) == 0 || strings.TrimSpace(pq.FreeText) == "" || isArchivalServeQuery(pq.FreeText) {
		return
	}
	bestRepoAuthority := make(map[string]scoredEpisode)
	for i := range episodes {
		ep := &episodes[i]
		if ep.entry == nil || ep.score <= 0 {
			continue
		}
		lc := strings.ToLower(strings.TrimSpace(ep.entry.meta.Lifecycle))
		if isDemotedLifecycle(lc) {
			ep.score *= 0.25
			continue
		}
		// Lift accepted notes & decisions slightly so verified knowledge rises over contradicted drafts.
		if lc == model.LifecycleAccepted || (ep.entry.noteLow != "" && lc != model.LifecycleStale) {
			ep.score *= 1.15
		}
		if lc == model.LifecycleAccepted || ep.entry.noteLow != "" || ep.entry.settledLow != "" {
			if repo := concretePrimaryRepo(ep.entry); repo != "" {
				cur, ok := bestRepoAuthority[repo]
				if !ok || ep.entry.meta.Updated.After(cur.entry.meta.Updated) ||
					(ep.entry.meta.Updated.Equal(cur.entry.meta.Updated) && ep.score > cur.score) {
					bestRepoAuthority[repo] = *ep
				}
			}
		}
	}
	// Guarantee newer same-repo authorities are not outranked by contradicted sources in that repo.
	for i := range episodes {
		ep := &episodes[i]
		if ep.entry == nil || !isDemotedLifecycle(ep.entry.meta.Lifecycle) {
			continue
		}
		repo := concretePrimaryRepo(ep.entry)
		if repo == "" {
			continue
		}
		if auth, ok := bestRepoAuthority[repo]; ok && auth.entry.meta.Updated.After(ep.entry.meta.Updated) {
			if capScore := auth.score * 0.85; ep.score > capScore {
				ep.score = capScore
			}
		}
	}
	slices.SortFunc(episodes, func(a, b scoredEpisode) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		if a.entry.meta.Updated.After(b.entry.meta.Updated) {
			return -1
		}
		if b.entry.meta.Updated.After(a.entry.meta.Updated) {
			return 1
		}
		return cmp.Compare(a.entry.key, b.entry.key)
	})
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
	hits, mhMap, _ := e.lookupTextHitsWithIDF(stamp, pq)
	return hits, mhMap
}

func (e *Engine) lookupTextHitsWithIDF(stamp string, pq ParsedQuery) (map[string]model.Session, map[string]messageScoreHits, map[string]float64) {
	lexQuery := lexicalIndexQuery(pq)
	if lexQuery == "" {
		return nil, nil, nil
	}
	var harnessOpt string
	var posHarnessCount, negHarnessCount int
	for _, af := range pq.ActiveFacets {
		if af.Namespace != "harness" {
			continue
		}
		if af.Negated {
			negHarnessCount++
		} else {
			posHarnessCount++
			harnessOpt = af.Value
		}
	}
	if posHarnessCount != 1 || negHarnessCount > 0 {
		harnessOpt = ""
	}
	var sinceOpt time.Duration
	var nowOpt time.Time
	if !pq.SinceTime.IsZero() {
		nowOpt = e.now()
		if !nowOpt.Before(pq.SinceTime) {
			sinceOpt = max(time.Minute, nowOpt.Sub(pq.SinceTime)+time.Hour)
		} else {
			nowOpt = time.Time{}
		}
	}
	cacheKey := stamp + "\x00" + lexQuery + "\x00" + foldString(pq.FreeText) + "\x00" + strings.Join(pq.Terms, "\x1f") + "\x00" + strings.Join(pq.Phrases, "\x1f")
	if harnessOpt != "" || sinceOpt > 0 {
		cacheKey += "\x00h=" + harnessOpt + "\x00s=" + pq.SinceRaw
	}
	if cached, ok := e.getSearchCacheFull(cacheKey); ok {
		return cached.hits, cached.msgHits, cached.sessionIDF
	}
	res, err := index.SearchDetailed(e.cfg.IndexDir, query.Options{
		Query:      lexQuery,
		Window:     searchPoolWindow,
		PoolCap:    searchPoolCap,
		ExactOnly:  true,
		Harness:    harnessOpt,
		Since:      sinceOpt,
		Now:        nowOpt,
		Activation: policy.ActivationSearch,
	})
	if err != nil {
		return nil, nil, nil
	}
	hits := make(map[string]model.Session, len(res.Sessions))
	mhMap := make(map[string]messageScoreHits, len(res.Sessions))
	litRunes := literalQueryRunes(pq.FreeText)
	for _, s := range res.Sessions {
		k := s.Key()
		mt := make(map[string]bool, len(pq.Terms))
		mh := scoreLoadedMessages(s.Messages, pq.Terms, pq.Phrases, litRunes, mt)
		mh.matchedTerms = mt
		mhMap[k] = mh
		hits[k] = s
	}
	e.putSearchCacheFull(searchCacheEntry{
		key:        cacheKey,
		hits:       hits,
		msgHits:    mhMap,
		sessionIDF: res.SessionIDF,
	})
	return hits, mhMap, res.SessionIDF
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
	if !pq.AsOfTime.IsZero() {
		if !ent.meta.Updated.IsZero() && ent.meta.Updated.After(pq.AsOfTime) {
			return false
		}
		if !ent.meta.Started.IsZero() && ent.meta.Started.After(pq.AsOfTime) {
			return false
		}
	}
	for _, af := range pq.ActiveFacets {
		var has bool
		if af.Namespace == "file" {
			has = entryMatchesFileFacet(ent, af.Value)
		} else {
			tok := af.Namespace + ":" + af.Value
			has = ent.hasFacet(tok)
		}
		if af.Negated && has {
			return false
		}
		if !af.Negated && !has {
			return false
		}
	}
	return true
}

func entryMatchesFileFacet(ent *catalogEntry, rawVal string) bool {
	if ent == nil {
		return false
	}
	pat := strings.ToLower(strings.TrimSpace(rawVal))
	pat = strings.ReplaceAll(pat, `\`, "/")
	pat = strings.TrimPrefix(pat, "./")
	pat = strings.Trim(pat, "/")
	if pat == "" {
		return false
	}
	if singleEntryMatchesFileFacet(ent, pat) {
		return true
	}
	if !ent.isSpawned && len(ent.childEntries) > 0 {
		for _, ch := range ent.childEntries {
			if ch != nil && singleEntryMatchesFileFacet(ch, pat) {
				return true
			}
		}
	}
	return false
}

func singleEntryMatchesFileFacet(ent *catalogEntry, pat string) bool {
	if ent.hasFacet("file:" + pat) {
		return true
	}
	isGlob := strings.ContainsAny(pat, "*?[")
	hasSlash := strings.ContainsRune(pat, '/')
	if !hasSlash {
		for _, low := range ent.touchedLow {
			base := low
			if idx := strings.LastIndexByte(low, '/'); idx >= 0 {
				base = low[idx+1:]
			}
			if base == pat {
				return true
			}
			if isGlob {
				if ok, err := path.Match(pat, base); err == nil && ok {
					return true
				}
			}
		}
	}
	for _, tp := range ent.touchedLow {
		norm := strings.Trim(strings.ReplaceAll(tp, `\`, "/"), "/")
		if norm == pat || strings.HasSuffix(norm, "/"+pat) {
			return true
		}
		if isGlob {
			if ok, err := path.Match(pat, norm); err == nil && ok {
				return true
			}
		}
	}
	return false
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

func bm25fSat(tf, k1 float64) float64 {
	if tf <= 0 {
		return 0
	}
	return (tf * (k1 + 1.0)) / (tf + k1)
}

func scoreEntryWithPrecomputed(ent *catalogEntry, pre *messageScoreHits, pq ParsedQuery, now time.Time) (float64, []string) {
	det := scoreEntryDetailed(ent, pre, pq, now)
	return det.score, det.reasons
}

func scoreEntryDetailed(ent *catalogEntry, pre *messageScoreHits, pq ParsedQuery, now time.Time) entryScoreDetails {
	return scoreEntryDetailedWithIDF(ent, pre, pq, nil, now)
}

func scoreEntryDetailedWithIDF(ent *catalogEntry, pre *messageScoreHits, pq ParsedQuery, termWeights map[string]float64, now time.Time) entryScoreDetails {
	terms := pq.Terms
	if len(terms) == 0 && len(pq.Phrases) == 0 {
		return entryScoreDetails{}
	}
	termW := func(term string) float64 {
		if termWeights != nil {
			if w := termWeights[term]; w > 0 {
				return w
			}
		}
		return 1.0
	}

	matchedTerms := make(map[string]bool, len(terms))
	actionTerms := make(map[string]bool, len(terms))
	reasonSet := make(map[string]bool, 8)
	addReason := func(r string) { reasonSet[r] = true }

	touched := ent.touchedSafe
	if len(touched) == 0 {
		touched = ent.touchedLow
	}
	cmds := ent.commands
	titleText := entryTitleText(ent)
	rawTitleText := entryRawTitleText(ent)
	projectText := entryProjectText(ent)

	fileScore := 0.0
	cmdScore := 0.0
	titleScore := 0.0
	projectScore := 0.0
	userScore := 0.0
	assistantScore := 0.0
	summaryScore := 0.0
	toolScore := 0.0
	phraseMatched := false

	for _, term := range terms {
		w := termW(term)

		// 1. Touched / Edited File Paths (10x + basename bonus).
		fileHit := false
		baseHit := false
		for _, p := range touched {
			if containsTermFold(p, term) {
				fileHit = true
				baseName := path.Base(strings.ReplaceAll(p, `\`, "/"))
				if containsTermFold(baseName, term) {
					baseHit = true
				}
			}
		}
		if fileHit {
			matchedTerms[term] = true
			actionTerms[term] = true
			addReason("file")
			fileScore += 10.0 * w
			if baseHit {
				fileScore += 2.0 * w
			}
		}

		// 2. Executed Commands / SSH Hosts (8x).
		cmdHitCount := 0
		for _, c := range cmds {
			if containsTermFold(c, term) {
				cmdHitCount++
			}
		}
		if cmdHitCount > 0 {
			matchedTerms[term] = true
			actionTerms[term] = true
			addReason("cmd")
			cmdScore += 8.0 * w * bm25fSat(float64(min(cmdHitCount, 3)), 1.5)
		}

		// 3. Title / Settled / Notes (6x across subfields with BM25F saturation).
		titleFields := 0
		if containsTermFold(titleText, term) || containsTermFold(rawTitleText, term) {
			titleFields++
		}
		if containsTermFold(ent.settledLow, term) {
			titleFields++
		}
		if containsTermFold(ent.noteLow, term) {
			titleFields++
		}
		if titleFields > 0 {
			matchedTerms[term] = true
			actionTerms[term] = true
			if ent.isNote {
				addReason("note")
			} else {
				addReason("title")
			}
			titleScore += 6.0 * w * bm25fSat(float64(titleFields), 1.2)
		}

		// 4. Project name (5x).
		if containsTermFold(projectText, term) {
			matchedTerms[term] = true
			actionTerms[term] = true
			addReason("project")
			projectScore += 5.0 * w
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
		if containsTermFold(titleText, litStr) || containsTermFold(ent.settledLow, litStr) || containsTermFold(ent.noteLow, litStr) {
			exactMatched = true
			markCatalogPhrase(12.0)
		}
	}
	for _, phrase := range pq.Phrases {
		if containsTermFold(titleText, phrase) || containsTermFold(ent.settledLow, phrase) || containsTermFold(ent.noteLow, phrase) {
			markCatalogPhrase(8.0)
		}
	}

	// 5. Loaded transcript turns (Command 8x, User 4x, Assistant 2.5x, Summary 2.0x, Edit/Files 3x, Tool Output 0.15x).
	clusterBonus := 0.0
	exactInDialogue := exactMatched
	if pre != nil {
		for term := range pre.matchedTerms {
			matchedTerms[term] = true
		}
		for term, th := range pre.byTerm {
			if th.cmd+th.file+th.user+th.assistant+th.summary+th.tool > 0 {
				matchedTerms[term] = true
			}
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

		effCmdHits := float64(pre.cmdHits)
		effFileHits := float64(pre.fileHits)
		effUserHits := float64(pre.userHits)
		effAssistantHits := float64(pre.assistantHits)
		effSummaryHits := float64(pre.summaryHits)
		effToolHits := float64(pre.toolHits)
		if len(pre.byTerm) > 0 && len(terms) > 0 {
			var wCmd, wFile, wUser, wAst, wSum, wTool float64
			for _, term := range terms {
				th, ok := pre.byTerm[term]
				if !ok {
					continue
				}
				w := termW(term)
				wCmd += w * bm25fSat(float64(th.cmd), 1.5)
				wFile += w * bm25fSat(float64(th.file), 1.5)
				wUser += w * bm25fSat(float64(th.user), 1.5)
				wAst += w * bm25fSat(float64(th.assistant), 1.5)
				wSum += w * bm25fSat(float64(th.summary), 1.5)
				wTool += w * bm25fSat(float64(th.tool), 1.5)
			}
			if pre.cmdHits > 0 {
				effCmdHits = max(wCmd, 0.35*float64(min(pre.cmdHits, 2)))
			}
			if pre.fileHits > 0 {
				effFileHits = max(wFile, 0.35*float64(min(pre.fileHits, 2)))
			}
			if pre.userHits > 0 {
				effUserHits = max(wUser, 0.35*float64(min(pre.userHits, 2)))
			}
			if pre.assistantHits > 0 {
				effAssistantHits = max(wAst, 0.35*float64(min(pre.assistantHits, 2)))
			}
			if pre.summaryHits > 0 {
				effSummaryHits = max(wSum, 0.35*float64(min(pre.summaryHits, 2)))
			}
			if pre.toolHits > 0 {
				effToolHits = max(wTool, 0.25)
			}
		}

		if effCmdHits > 0 && cmdScore == 0 {
			addReason("cmd")
			cmdScore += min(24.0, 8.0*effCmdHits)
		}
		if effFileHits > 0 && fileScore == 0 {
			addReason("file")
			fileScore += min(9.0, 3.0*effFileHits)
		}
		if effUserHits > 0 {
			addReason("user")
			userScore = min(20.0, 4.0*(1.0+math.Log1p(effUserHits)))
		}
		if effAssistantHits > 0 {
			addReason("assistant")
			base := 2.5 * (1.0 + math.Log1p(effAssistantHits))
			if pre.assistantFinalHits > 0 {
				base *= 1.3
			}
			assistantScore = min(15.0, base)
		}
		if effSummaryHits > 0 {
			addReason("summary")
			summaryScore = min(12.0, 2.0*(1.0+math.Log1p(effSummaryHits)))
		}
		if effToolHits > 0 {
			addReason("tool")
			toolScore = min(2.0, 0.15*(1.0+math.Log1p(effToolHits)))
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

	rawScore := fileScore + cmdScore + titleScore + projectScore + userScore + assistantScore + summaryScore + toolScore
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

	// Multi-term IDF-weighted coverage multiplier rewards sessions matching rare anchor terms.
	coverage := 1.0
	if len(terms) > 0 {
		totalW := 0.0
		matchedW := 0.0
		for _, term := range terms {
			w := termW(term)
			totalW += w
			if matchedTerms[term] {
				matchedW += w
			}
		}
		if totalW > 0 {
			coverage = min(matchedW/totalW, 1.0)
		} else {
			coverage = min(float64(len(matchedTerms))/float64(len(terms)), 1.0)
		}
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
	for _, r := range []string{"exact", "file", "cmd", "note", "title", "project", "user", "assistant", "summary", "tool"} {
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

// fuseLexicalAndSemantic blends calibrated DJV2 cosine tail evidence and RRF
// with Action-Authority lexical scores via Bruch [0,1] Convex Combination.
func fuseLexicalAndSemantic(ent *catalogEntry, lexScore float64, lexReasons []string, sh semanticHit, now time.Time) (float64, []string) {
	return fuseLexicalAndSemanticWithContext(ent, lexScore, lexReasons, sh, now, true)
}

func fuseLexicalAndSemanticWithContext(ent *catalogEntry, lexScore float64, lexReasons []string, sh semanticHit, now time.Time, hasSubstantiveLex bool) (float64, []string) {
	semNorm := min(1.0, max(0.0, 0.70*sh.ev+0.30*sh.rrf))
	alpha := 0.35
	if hasSubstantiveLex {
		alpha = 0.65
	}
	if lexScore > 0 {
		lexNorm := lexScore / (lexScore + 20.0)
		cc := alpha*lexNorm + (1.0-alpha)*semNorm
		outReasons := lexReasons
		if !slices.Contains(outReasons, "semantic") {
			outReasons = append(slices.Clone(lexReasons), "semantic")
		}
		if !hasSubstantiveReason(lexReasons) {
			// Passive "tool" mentions stay strictly bounded <= 3.0 even with strong semantic signal.
			fused := min(3.0, lexScore+1.5*cc)
			return math.Round(fused*10.0) / 10.0, outReasons
		}
		fused := lexScore + (1.0-alpha)*14.0*semNorm + 4.0*cc
		return math.Round(fused*10.0) / 10.0, outReasons
	}
	if !sh.canRescue {
		return 0, nil
	}
	ageDays := 0.0
	if !ent.meta.Updated.IsZero() && now.After(ent.meta.Updated) {
		ageDays = now.Sub(ent.meta.Updated).Hours() / 24.0
	}
	recency := 1.0 + 0.25/(1.0+ageDays/14.0)
	cc := (1.0 - alpha) * semNorm
	var rawRescue float64
	if hasSubstantiveLex {
		// When substantive lexical hits already exist, bound zero-lex semantic rescue below strong lexical hits.
		rawRescue = min(8.5, 2.0+18.0*cc)
	} else {
		rawRescue = 4.0 + 26.0*cc
		if sh.rank <= 3 && sh.ev >= 0.75 && sh.z >= 3.2 {
			rawRescue += 2.5
		}
	}
	fused := math.Round(rawRescue*recency*10.0) / 10.0
	if hasSubstantiveLex && fused > 9.5 {
		fused = 9.5
	}
	return fused, []string{"semantic"}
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

type termRoleHits struct {
	user      int
	assistant int
	summary   int
	cmd       int
	file      int
	tool      int
}

type messageScoreHits struct {
	userHits           int
	assistantHits      int
	assistantFinalHits int
	summaryHits        int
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
	byTerm             map[string]termRoleHits
}

func prepareASCIIPrecheck(terms, phrases []string) ([]string, bool) {
	if len(terms) == 0 && len(phrases) == 0 {
		return nil, false
	}
	needles := make([]string, 0, len(terms)+len(phrases))
	for _, t := range terms {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			continue
		}
		if !isASCII(trimmed) {
			return nil, false
		}
		needles = append(needles, strings.ToLower(trimmed))
	}
	for _, p := range phrases {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if !isASCII(trimmed) {
			return nil, false
		}
		if strings.ContainsAny(trimmed, " \t\n\r") {
			for w := range strings.FieldsSeq(trimmed) {
				needles = append(needles, strings.ToLower(w))
				break
			}
		} else {
			needles = append(needles, strings.ToLower(trimmed))
		}
	}
	if len(needles) == 0 {
		return nil, false
	}
	return needles, true
}

func hasAnyASCIIFoldMatch(text string, lowerNeedles []string) bool {
	for _, n := range lowerNeedles {
		if len(n) <= len(text) && indexFoldASCII(text, n, 0) >= 0 {
			return true
		}
	}
	return false
}

func scoreLoadedMessages(msgs []model.Message, terms, phrases []string, litRunes []rune, matchedTerms map[string]bool) messageScoreHits {
	var out messageScoreHits
	if matchedTerms == nil {
		matchedTerms = make(map[string]bool, len(terms))
	}
	out.matchedTerms = matchedTerms
	nMsgs := len(msgs)
	termRunes := foldTermRunes(terms)
	phraseRunes := foldTermRunes(phrases)
	prepTerms := prepareQueryTerms(terms)
	asciiNeedles, asciiPrecheck := prepareASCIIPrecheck(terms, phrases)
	if len(terms) > 0 {
		out.byTerm = make(map[string]termRoleHits, len(terms))
	}
	for idx, msg := range msgs {
		if msg.Role == model.RoleWrote || strings.TrimSpace(msg.Text) == "" {
			continue
		}
		text := msg.Text
		if (msg.Role == model.RoleToolOutput || msg.Role == model.RoleTool) && len(text) > 32768 {
			text = text[:32768]
		}
		if asciiPrecheck && len(litRunes) == 0 && !hasAnyASCIIFoldMatch(text, asciiNeedles) {
			continue
		}
		orig := []rune(text)
		norm := foldRunes(orig)
		turnMatched := 0
		turnCounts := make([]int, len(prepTerms))
		for ti, pt := range prepTerms {
			if c := countPreparedTermRunes(orig, norm, pt, 8); c > 0 {
				matchedTerms[pt.raw] = true
				turnMatched++
				turnCounts[ti] = c
			}
		}
		for _, pr := range phraseRunes {
			if indexBoundedPhraseRunes(orig, norm, pr, 0) >= 0 {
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
			for ti, c := range turnCounts {
				if c > 0 {
					th := out.byTerm[prepTerms[ti].raw]
					th.cmd += c
					out.byTerm[prepTerms[ti].raw] = th
				}
			}
		case model.RoleFiles, model.RoleEdit:
			out.fileHits += turnMatched
			for ti, c := range turnCounts {
				if c > 0 {
					th := out.byTerm[prepTerms[ti].raw]
					th.file += c
					out.byTerm[prepTerms[ti].raw] = th
				}
			}
		case model.RoleSummary:
			if isEcho {
				out.toolHits += turnMatched
				for ti, c := range turnCounts {
					if c > 0 {
						th := out.byTerm[prepTerms[ti].raw]
						th.tool += c
						out.byTerm[prepTerms[ti].raw] = th
					}
				}
			} else {
				out.summaryHits += turnMatched
				for ti, c := range turnCounts {
					if c > 0 {
						th := out.byTerm[prepTerms[ti].raw]
						th.summary += c
						out.byTerm[prepTerms[ti].raw] = th
					}
				}
			}
		case model.RoleUser:
			if isEcho {
				out.toolHits += turnMatched
				for ti, c := range turnCounts {
					if c > 0 {
						th := out.byTerm[prepTerms[ti].raw]
						th.tool += c
						out.byTerm[prepTerms[ti].raw] = th
					}
				}
			} else {
				out.userHits += turnMatched
				for ti, c := range turnCounts {
					if c > 0 {
						th := out.byTerm[prepTerms[ti].raw]
						th.user += c
						out.byTerm[prepTerms[ti].raw] = th
					}
				}
			}
		case model.RoleAssistant:
			if isEcho {
				out.toolHits += turnMatched
				for ti, c := range turnCounts {
					if c > 0 {
						th := out.byTerm[prepTerms[ti].raw]
						th.tool += c
						out.byTerm[prepTerms[ti].raw] = th
					}
				}
			} else {
				out.assistantHits += turnMatched
				if idx*5 >= nMsgs*4 {
					out.assistantFinalHits++
				}
				for ti, c := range turnCounts {
					if c > 0 {
						th := out.byTerm[prepTerms[ti].raw]
						th.assistant += c
						out.byTerm[prepTerms[ti].raw] = th
					}
				}
			}
		default:
			out.toolHits += turnMatched
			for ti, c := range turnCounts {
				if c > 0 {
					th := out.byTerm[prepTerms[ti].raw]
					th.tool += c
					out.byTerm[prepTerms[ti].raw] = th
				}
			}
		}
	}
	return out
}

func isSelfRecallOrEcho(role, text string) bool {
	if role == model.RoleToolOutput || role == model.RoleTool {
		return true
	}
	if indexFoldASCII(text, "<deja-recall>", 0) >= 0 || indexFoldASCII(text, "&lt;deja-recall&gt;", 0) >= 0 {
		return true
	}
	if role == model.RoleAssistant || role == model.RoleSummary {
		return false
	}
	return digest.IsAgentArtifact(text) ||
		indexFoldASCII(text, "<system-reminder>", 0) >= 0 ||
		indexFoldASCII(text, "deja-vu recalled:", 0) >= 0 ||
		strings.Contains(text, "déjà vu:") ||
		strings.Contains(text, "Déjà vu:")
}

func (e *Engine) buildEpisodeSummaryWithGlue(snap *catalogSnapshot, gs *glueSnapshot, se scoredEpisode, pq ParsedQuery, now time.Time) EpisodeSummary {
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
		snipKey := snippetCacheKey(ent, pq.FreeText, se.fallbackChild)
		if cached, ok := e.getSnippetCache(snipKey); ok {
			title = cached.title
			conclusion = cached.conclusion
			totalTurns = cached.totalTurns
			snippets = cached.snippets
			turnHits = cached.turnHits
			toolMatchCount = cached.toolMatchCount
		} else {
			var msgs []model.Message
			if se.loaded != nil && len(se.loaded.Messages) > 0 && (se.loadedHydrated || se.loaded.Held <= len(se.loaded.Messages)) {
				msgs = se.loaded.Messages
				totalTurns = max(totalTurns, se.loaded.Held, len(msgs))
				if !se.loadedHydrated && se.loaded.Held <= len(se.loaded.Messages) {
					e.putSessionCache("full\x00"+entryVersionKey(ent), *se.loaded, true)
				}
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
			if len(snippets) == 0 && pq.FreeText != "" && se.fallbackChild != nil && se.fallbackChild.entry != nil {
				var childMsgs []model.Message
				fc := se.fallbackChild
				if fc.loaded != nil && len(fc.loaded.Messages) > 0 {
					childMsgs = fc.loaded.Messages
				} else if cfull, cok, cerr := e.loadSessionCached(snap.stamp, fc.entry.meta.Harness, fc.entry.meta.ID, fc.entry.meta.Path); cerr == nil && cok {
					childMsgs = cfull.Messages
				}
				if len(childMsgs) > 0 {
					snippets, turnHits, toolMatchCount = extractSnippetsAndTurnHitsForQuery(fc.entry.title, childMsgs, pq.FreeText, pq.Terms, pq.Phrases)
				}
			}
			strippedMsgs := stripCarveEnvelopeForConclusion(ent.meta.Harness, msgs)
			conclusion = extractConclusion(ent.meta.Settled, strippedMsgs, title)
			if conclusion == "" && len(snippets) == 0 && pq.FreeText != "" {
				conclusion = extractUserFallbackConclusion(strippedMsgs, title)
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

	canBucket := ent.canBucket
	sourceKind := ent.sourceKind
	if canBucket {
		if _, _, verr := ValidateBucketTranscriptPath(ent.meta.Project, ent.meta.Path); verr != nil {
			canBucket = false
			sourceKind = ""
		}
	}
	reusedCount, citedByCount, trailCount := episodeGlueSummary(snap, gs, ent)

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
		CanBucket:      canBucket,
		CanTransmute:   ent.canTransmute,
		CanFork:        ent.canFork,
		HasSourceFile:  canBucket,
		SourceKind:     sourceKind,
		ReusedCount:    reusedCount,
		CitedByCount:   citedByCount,
		TrailCount:     trailCount,
		SharedFrom:     ent.sharedFrom,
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
	prepTerms := prepareQueryTerms(terms)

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
		bestSummary   *candTurn
		bestFallback  *candTurn
		turnHits      = make([]TurnHit, 0, 16)
		toolMatches   = 0
	)

	asciiNeedles, asciiPrecheck := prepareASCIIPrecheck(terms, phrases)
	for i, m := range msgs {
		if m.Role == model.RoleWrote || strings.TrimSpace(m.Text) == "" {
			continue
		}
		scanText := m.Text
		if (m.Role == model.RoleToolOutput || m.Role == model.RoleTool) && len(scanText) > 32768 {
			scanText = scanText[:32768]
		}
		if asciiPrecheck && len(litRunes) == 0 && !hasAnyASCIIFoldMatch(scanText, asciiNeedles) {
			continue
		}
		orig := []rune(scanText)
		norm := foldRunes(orig)
		hits := 0
		distinct := 0
		for _, pr := range phraseRunes {
			hits += countBoundedPhraseRunes(orig, norm, pr, 64)
		}
		for _, pt := range prepTerms {
			c := countPreparedTermRunes(orig, norm, pt, 64)
			if c > 0 {
				distinct++
				hits += c
			}
		}
		if hits == 0 {
			continue
		}
		isEcho := isSelfRecallOrEcho(m.Role, m.Text)
		isDialogue := (m.Role == model.RoleUser || m.Role == model.RoleAssistant) && !isEcho
		roleWeight := turnRoleWeight(m.Role, isEcho)
		tScore := roleWeight * (1.0 + math.Log1p(float64(hits)))
		isExact := false
		if distinct >= 2 || len(litRunes) > 0 || len(phraseRunes) > 0 {
			_, exactHit, bonus := evalTurnCluster(scanText, len(terms), termRunes, phraseRunes, litRunes)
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
		if m.Role == model.RoleToolOutput || m.Role == model.RoleTool {
			toolMatches++
		}
		c := candTurn{idx: i, role: m.Role, text: m.Text, score: tScore, exact: isExact}
		switch {
		case m.Role == model.RoleUser && !isEcho:
			needBest := bestUser == nil || c.score > bestUser.score
			needDup := bestUserDup == nil || c.score > bestUserDup.score
			if needBest || needDup {
				if isHeadlineDuplicateTurn(title, m.Text, terms, phrases, litRunes) {
					if needDup {
						cc := c
						bestUserDup = &cc
					}
				} else if needBest {
					cc := c
					bestUser = &cc
				}
			}
		case m.Role == model.RoleAssistant && !isEcho:
			if bestAssistant == nil || c.score > bestAssistant.score || (c.score == bestAssistant.score && c.idx > bestAssistant.idx) {
				if !isHeadlineDuplicateTurn(title, m.Text, terms, phrases, litRunes) {
					cc := c
					bestAssistant = &cc
				}
			}
		case m.Role == model.RoleSummary && !isEcho:
			if bestSummary == nil || c.score > bestSummary.score || (c.score == bestSummary.score && c.idx > bestSummary.idx) {
				cc := c
				bestSummary = &cc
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
	if len(chosen) == 0 && bestSummary != nil {
		chosen = append(chosen, *bestSummary)
		topDialogue = max(topDialogue, bestSummary.score)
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
	cleaned := cleanSnippetMarkdown(clipUTF8Prefix(raw, 1024), terms, phrases)
	if !repeatsHeadline(title, cleaned) {
		return false
	}
	orig := []rune(cleaned)
	sp := bestClusterSpanOrig(orig, foldRunes(orig), foldTermRunes(terms), foldTermRunes(phrases), litRunes)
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
	case model.RoleSummary:
		return 2.0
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
	sp := bestClusterSpanOrig(runes, foldRunes(runes), foldTermRunes(terms), foldTermRunes(phrases), litRunes)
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
	orig := []rune(cleanSnippetMarkdown(text, nil, nil))
	sp := bestClusterSpanOrig(orig, foldRunes(orig), termRunes, phraseRunes, litRunes)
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

func bestClusterSpan(norm []rune, termRunes, phraseRunes [][]rune, litRunes []rune) clusterSpan {
	return bestClusterSpanOrig(nil, norm, termRunes, phraseRunes, litRunes)
}

// bestClusterSpanOrig finds the tightest, highest-coverage rune cluster of query
// terms/phrases inside norm using word-bounded matching and Russian inflections.
func bestClusterSpanOrig(orig, norm []rune, termRunes, phraseRunes [][]rune, litRunes []rune) clusterSpan {
	if len(litRunes) > 0 {
		if pos := indexBoundedPhraseRunes(orig, norm, litRunes, 0); pos >= 0 {
			n := max(len(termRunes), 1)
			return clusterSpan{start: pos, end: pos + len(litRunes), distinct: n, ordered: max(0, n-1), exact: true}
		}
	}
	phraseStart, phraseEnd := -1, -1
	for _, pr := range phraseRunes {
		if pos := indexBoundedPhraseRunes(orig, norm, pr, 0); pos >= 0 && (phraseStart < 0 || pos < phraseStart) {
			phraseStart, phraseEnd = pos, pos+len(pr)
		}
	}
	if len(termRunes) == 0 {
		return clusterSpan{start: phraseStart, end: phraseEnd, exact: phraseStart >= 0}
	}

	occs := make([]termOcc, 0, len(termRunes)*4)
	for ti, tr := range termRunes {
		pt := prepareTermRuneMatcherFromFold(string(tr), tr)
		for from, count := 0, 0; count < 256 && from < len(norm); count++ {
			pos, end := indexPreparedTermRunes(orig, norm, pt, from)
			if pos < 0 {
				break
			}
			occs = append(occs, termOcc{pos: pos, end: end, ti: ti})
			from = max(end, pos+1)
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
// code-unit ranges matching terms or phrases in text using word-bounded and
// Russian-inflection-aware matching (case- and ё/е-folded).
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

	type hlNeedle struct {
		isPhrase bool
		fold     []rune
		pt       preparedTerm
	}
	needles := make([]hlNeedle, 0, len(phrases)+len(terms))
	seen := make(map[string]bool)
	addPhrase := func(s string) {
		nr := foldRunes([]rune(strings.TrimSpace(s)))
		if len(nr) == 0 {
			return
		}
		key := "P:" + string(nr)
		if !seen[key] {
			seen[key] = true
			needles = append(needles, hlNeedle{isPhrase: true, fold: nr})
		}
	}
	addTerm := func(s string) {
		pt := prepareTermRuneMatcher(s)
		if len(pt.fold) == 0 {
			return
		}
		key := "T:" + string(pt.fold)
		if !seen[key] {
			seen[key] = true
			needles = append(needles, hlNeedle{pt: pt})
		}
	}
	for _, p := range phrases {
		addPhrase(p)
	}
	for _, t := range terms {
		addTerm(t)
	}

	var spans [][2]int
	for _, n := range needles {
		if n.isPhrase {
			from := 0
			for from <= len(norm)-len(n.fold) {
				idx := indexBoundedPhraseRunes(runes, norm, n.fold, from)
				if idx < 0 {
					break
				}
				end := idx + len(n.fold)
				if end > idx && end <= len(runes) {
					spans = append(spans, [2]int{u16[idx], u16[end]})
				}
				from = max(end, idx+1)
			}
			continue
		}
		from := 0
		for from < len(norm) {
			idx, end := indexPreparedTermRunes(runes, norm, n.pt, from)
			if idx < 0 {
				break
			}
			if end > idx && end <= len(runes) {
				spans = append(spans, [2]int{u16[idx], u16[end]})
			}
			from = max(end, idx+1)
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

var validRussianInflectionTails = map[string]bool{
	"":     true,
	"а":    true,
	"я":    true,
	"у":    true,
	"ю":    true,
	"ы":    true,
	"и":    true,
	"е":    true,
	"о":    true,
	"ь":    true,
	"ой":   true,
	"ей":   true,
	"ый":   true,
	"ий":   true,
	"ое":   true,
	"ее":   true,
	"ая":   true,
	"яя":   true,
	"ые":   true,
	"ие":   true,
	"ую":   true,
	"юю":   true,
	"ом":   true,
	"ем":   true,
	"ым":   true,
	"им":   true,
	"ам":   true,
	"ям":   true,
	"ах":   true,
	"ях":   true,
	"ов":   true,
	"ев":   true,
	"ою":   true,
	"ею":   true,
	"ью":   true,
	"ия":   true,
	"ию":   true,
	"ии":   true,
	"ых":   true,
	"их":   true,
	"ого":  true,
	"его":  true,
	"ому":  true,
	"ему":  true,
	"ами":  true,
	"ями":  true,
	"ыми":  true,
	"ими":  true,
	"иям":  true,
	"ием":  true,
	"иях":  true,
	"ией":  true,
	"ьего": true,
	"ьему": true,
	"иями": true,
}

var cyrillicStemEndings4 = []string{"иями", "ьего", "ьему"}
var cyrillicStemEndings3 = []string{"ами", "ями", "иям", "ием", "иях", "ого", "его", "ому", "ему", "ыми", "ими"}
var cyrillicStemEndings2 = []string{
	"ия", "ие", "ий", "ии", "ию", "ья", "ье", "ью",
	"ая", "яя", "ое", "ее", "ые", "ой", "ей", "ый",
	"ую", "юю", "ом", "ем", "ым", "им", "ам", "ям",
	"ах", "ях", "ов", "ев", "ых", "их", "ою", "ею",
}

func isRussianLowerRune(r rune) bool {
	return (r >= 'а' && r <= 'я') || r == 'ё'
}

func isCyrillicVowel(r rune) bool {
	switch r {
	case 'а', 'е', 'ё', 'и', 'о', 'у', 'ы', 'э', 'ю', 'я':
		return true
	}
	return false
}

func cyrillicQueryStemRunes(fold []rune) []rune {
	if len(fold) < 4 {
		return nil
	}
	for _, r := range fold {
		if !isRussianLowerRune(r) {
			return nil
		}
	}
	s := string(fold)
	if len(fold) >= 8 {
		for _, suf := range cyrillicStemEndings4 {
			if strings.HasSuffix(s, suf) {
				stem := fold[:len(fold)-4]
				if len(stem) >= 4 {
					return stem
				}
			}
		}
	}
	if len(fold) >= 7 {
		for _, suf := range cyrillicStemEndings3 {
			if strings.HasSuffix(s, suf) {
				stem := fold[:len(fold)-3]
				if len(stem) >= 4 {
					return stem
				}
			}
		}
	}
	if len(fold) >= 6 {
		for _, suf := range cyrillicStemEndings2 {
			if strings.HasSuffix(s, suf) {
				stem := fold[:len(fold)-2]
				if len(stem) >= 4 {
					return stem
				}
			}
		}
	}
	if len(fold) >= 5 {
		last := fold[len(fold)-1]
		prev := fold[len(fold)-2]
		switch last {
		case 'а', 'я', 'у', 'ю', 'ы', 'и', 'е', 'ь':
			if !isCyrillicVowel(prev) {
				return fold[:len(fold)-1]
			}
		case 'о':
			if len(fold) >= 6 && !isCyrillicVowel(prev) {
				return fold[:len(fold)-1]
			}
		}
	}
	if !isCyrillicVowel(fold[len(fold)-1]) {
		return fold
	}
	return nil
}

type preparedTerm struct {
	raw  string
	fold []rune
	stem []rune
}

func prepareTermRuneMatcher(raw string) preparedTerm {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return preparedTerm{raw: raw}
	}
	fold := foldRunes([]rune(trimmed))
	return prepareTermRuneMatcherFromFold(raw, fold)
}

func prepareTermRuneMatcherFromFold(raw string, fold []rune) preparedTerm {
	if len(fold) == 0 {
		return preparedTerm{raw: raw}
	}
	return preparedTerm{
		raw:  raw,
		fold: fold,
		stem: cyrillicQueryStemRunes(fold),
	}
}

func prepareQueryTerms(terms []string) []preparedTerm {
	out := make([]preparedTerm, 0, len(terms))
	for _, t := range terms {
		pt := prepareTermRuneMatcher(t)
		if len(pt.fold) > 0 {
			out = append(out, pt)
		}
	}
	return out
}

func isWordBoundaryLeft(orig, norm []rune, pos int) bool {
	if pos <= 0 {
		return true
	}
	ref := norm
	if len(orig) == len(norm) {
		ref = orig
	}
	prev := ref[pos-1]
	cur := ref[pos]
	if !isAlphaNumRune(prev) {
		return true
	}
	if cjkfold.Unspaced(cur) || cjkfold.Unspaced(prev) {
		return true
	}
	if len(orig) == len(norm) {
		pOrig := orig[pos-1]
		cOrig := orig[pos]
		if (unicode.IsLower(pOrig) || unicode.IsDigit(pOrig)) && unicode.IsUpper(cOrig) {
			return true
		}
		if pos+1 < len(orig) && unicode.IsUpper(pOrig) && unicode.IsUpper(cOrig) && unicode.IsLower(orig[pos+1]) {
			return true
		}
	}
	return false
}

func isWordBoundaryRight(orig, norm []rune, end int) bool {
	if end >= len(norm) {
		return true
	}
	ref := norm
	if len(orig) == len(norm) {
		ref = orig
	}
	last := ref[end-1]
	next := ref[end]
	if !isAlphaNumRune(next) {
		return true
	}
	if cjkfold.Unspaced(last) || cjkfold.Unspaced(next) {
		return true
	}
	if len(orig) == len(norm) {
		lOrig := orig[end-1]
		nOrig := orig[end]
		if (unicode.IsLower(lOrig) || unicode.IsDigit(lOrig)) && unicode.IsUpper(nOrig) {
			return true
		}
		if end+1 < len(orig) && unicode.IsUpper(lOrig) && unicode.IsUpper(nOrig) && unicode.IsLower(orig[end+1]) {
			return true
		}
	}
	return false
}

func runeSliceEqual(a, b []rune) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func indexBoundedPhraseRunes(orig, norm, needle []rune, start int) int {
	n := len(needle)
	if n == 0 || start+n > len(norm) {
		return -1
	}
	needLeft := isAlphaNumRune(needle[0])
	needRight := isAlphaNumRune(needle[n-1])
	for pos := start; pos <= len(norm)-n; {
		idx := indexRunes(norm, needle, pos)
		if idx < 0 {
			return -1
		}
		end := idx + n
		if (!needLeft || isWordBoundaryLeft(orig, norm, idx)) &&
			(!needRight || isWordBoundaryRight(orig, norm, end)) {
			return idx
		}
		pos = idx + 1
	}
	return -1
}

func countBoundedPhraseRunes(orig, norm, needle []rune, limit int) int {
	if len(needle) == 0 {
		return 0
	}
	n := 0
	for pos := 0; pos <= len(norm)-len(needle) && n < limit; {
		idx := indexBoundedPhraseRunes(orig, norm, needle, pos)
		if idx < 0 {
			break
		}
		n++
		pos = idx + len(needle)
	}
	return n
}

func indexPreparedTermRunes(orig, norm []rune, pt preparedTerm, start int) (int, int) {
	if len(pt.fold) == 0 || start >= len(norm) {
		return -1, -1
	}
	needLeft := isAlphaNumRune(pt.fold[0])
	needRight := isAlphaNumRune(pt.fold[len(pt.fold)-1])
	if len(pt.stem) == 0 {
		n := len(pt.fold)
		for pos := start; pos <= len(norm)-n; {
			idx := indexRunes(norm, pt.fold, pos)
			if idx < 0 {
				return -1, -1
			}
			end := idx + n
			if (!needLeft || isWordBoundaryLeft(orig, norm, idx)) &&
				(!needRight || isWordBoundaryRight(orig, norm, end)) {
				return idx, end
			}
			pos = idx + 1
		}
		return -1, -1
	}

	stemLen := len(pt.stem)
	for pos := start; pos <= len(norm)-stemLen; {
		idx := indexRunes(norm, pt.stem, pos)
		if idx < 0 {
			return -1, -1
		}
		if !needLeft || isWordBoundaryLeft(orig, norm, idx) {
			tailStart := idx + stemLen
			end := tailStart
			for end < len(norm) && end-tailStart <= 5 && isRussianLowerRune(norm[end]) {
				end++
			}
			if end-tailStart <= 4 && isWordBoundaryRight(orig, norm, end) {
				if runeSliceEqual(norm[idx:end], pt.fold) || validRussianInflectionTails[string(norm[tailStart:end])] {
					return idx, end
				}
			}
			if foldEnd := idx + len(pt.fold); foldEnd <= len(norm) &&
				runeSliceEqual(norm[idx:foldEnd], pt.fold) &&
				(!needRight || isWordBoundaryRight(orig, norm, foldEnd)) {
				return idx, foldEnd
			}
		}
		pos = idx + 1
	}
	return -1, -1
}

func countPreparedTermRunes(orig, norm []rune, pt preparedTerm, limit int) int {
	if len(pt.fold) == 0 {
		return 0
	}
	n := 0
	for pos := 0; pos < len(norm) && n < limit; {
		idx, end := indexPreparedTermRunes(orig, norm, pt, pos)
		if idx < 0 {
			break
		}
		n++
		pos = max(end, idx+1)
	}
	return n
}

func isASCIIAlphaNumByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isASCIIUpperByte(b byte) bool { return b >= 'A' && b <= 'Z' }
func isASCIILowerByte(b byte) bool { return b >= 'a' && b <= 'z' }
func isASCIIDigitByte(b byte) bool { return b >= '0' && b <= '9' }

func isWordBoundaryLeftASCII(hay string, pos int) bool {
	if pos <= 0 {
		return true
	}
	p, c := hay[pos-1], hay[pos]
	if !isASCIIAlphaNumByte(p) {
		return true
	}
	if (isASCIILowerByte(p) || isASCIIDigitByte(p)) && isASCIIUpperByte(c) {
		return true
	}
	return pos+1 < len(hay) && isASCIIUpperByte(p) && isASCIIUpperByte(c) && isASCIILowerByte(hay[pos+1])
}

func isWordBoundaryRightASCII(hay string, end int) bool {
	if end >= len(hay) {
		return true
	}
	l, n := hay[end-1], hay[end]
	if !isASCIIAlphaNumByte(n) {
		return true
	}
	if (isASCIILowerByte(l) || isASCIIDigitByte(l)) && isASCIIUpperByte(n) {
		return true
	}
	return end+1 < len(hay) && isASCIIUpperByte(l) && isASCIIUpperByte(n) && isASCIILowerByte(hay[end+1])
}

func containsBoundedASCII(hay, needle string) bool {
	if needle == "" || len(hay) < len(needle) {
		return false
	}
	var stack [64]byte
	var low []byte
	if len(needle) <= len(stack) {
		low = stack[:len(needle)]
	} else {
		low = make([]byte, len(needle))
	}
	for i := range len(needle) {
		b := needle[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		low[i] = b
	}
	needLeft := isASCIIAlphaNumByte(low[0])
	needRight := isASCIIAlphaNumByte(low[len(low)-1])
	n := len(low)
	limit := len(hay) - n
	first := low[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	for pos := 0; pos <= limit; pos++ {
		c := hay[pos]
		if c != first && c != firstUpper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			hc := hay[pos+j]
			if hc >= 'A' && hc <= 'Z' {
				hc += 'a' - 'A'
			}
			if hc != low[j] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		end := pos + n
		if needLeft && pos > 0 {
			if b := hay[pos-1]; b < 0x80 {
				if !isWordBoundaryLeftASCII(hay, pos) {
					continue
				}
			} else {
				prev, _ := utf8.DecodeLastRuneInString(hay[:pos])
				if isAlphaNumRune(prev) && !cjkfold.Unspaced(prev) && !(unicode.IsLower(prev) && isASCIIUpperByte(hay[pos])) {
					continue
				}
			}
		}
		if needRight && end < len(hay) {
			if b := hay[end]; b < 0x80 {
				if !isWordBoundaryRightASCII(hay, end) {
					continue
				}
			} else {
				next, _ := utf8.DecodeRuneInString(hay[end:])
				if isAlphaNumRune(next) && !cjkfold.Unspaced(next) && !(isASCIILowerByte(hay[end-1]) && unicode.IsUpper(next)) {
					continue
				}
			}
		}
		return true
	}
	return false
}

func containsWordTermFold(hay, term string) bool {
	term = strings.TrimSpace(term)
	if hay == "" || term == "" {
		return false
	}
	if isASCII(term) {
		return containsBoundedASCII(hay, term)
	}
	pt := prepareTermRuneMatcher(term)
	if len(pt.fold) == 0 {
		return false
	}
	orig := []rune(hay)
	norm := foldRunes(orig)
	idx, _ := indexPreparedTermRunes(orig, norm, pt, 0)
	return idx >= 0
}

func containsTermFold(hayLow, term string) bool {
	term = strings.TrimSpace(term)
	if term == "" || hayLow == "" {
		return false
	}
	if isASCII(term) {
		return containsBoundedASCII(hayLow, term)
	}
	if strings.ContainsAny(term, " \t\n\r") {
		nr := foldRunes([]rune(term))
		if len(nr) == 0 {
			return false
		}
		orig := []rune(hayLow)
		return indexBoundedPhraseRunes(orig, foldRunes(orig), nr, 0) >= 0
	}
	return containsWordTermFold(hayLow, term)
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
	if text == "" || (len(terms) == 0 && len(phrases) == 0) {
		return 0
	}
	orig := []rune(text)
	norm := foldRunes(orig)
	total := 0
	for _, p := range phrases {
		pr := foldRunes([]rune(strings.TrimSpace(p)))
		total += countBoundedPhraseRunes(orig, norm, pr, 256)
	}
	for _, t := range terms {
		pt := prepareTermRuneMatcher(t)
		total += countPreparedTermRunes(orig, norm, pt, 256)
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
	gs := e.getGlueSnapshot(snap)
	harness = strings.TrimSpace(harness)
	id = strings.TrimSpace(id)
	if id == "" {
		return SessionResponse{}, false, nil
	}
	ent := findCatalogEntryWithShort(snap, gs.byShortID, harness, id)
	gate := newLivePolicyGate(policy.Load(), policy.ActivationSearch)
	if ent == nil || gate.blocked(ent) {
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

	now := e.now()
	pq := ParseQuery(q, now, snap.rules)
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
	rawByteLengths := make([]int, len(rawMsgs))
	truncatedFlags := make([]bool, len(rawMsgs))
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
		isEcho := isSelfRecallOrEcho(m.Role, m.Text)
		isWork := model.IsWorkRole(m.Role) || isEcho
		isWorkFlags[i] = isWork
		rawSafe := safeText(m.Text)
		rawByteLengths[i] = len(rawSafe)
		perTurnCap := maxDialogueTurnBytes
		if isWork {
			perTurnCap = maxWorkTurnBytes
		}
		safeBody := clipMessageBodyForHarness(ent.meta.Harness, rawSafe, perTurnCap)
		redactedBodies[i] = safeBody
		truncatedFlags[i] = len(rawSafe) > perTurnCap || safeBody != rawSafe
		if pq.FreeText != "" {
			hits := countTermMatches(safeBody, pq.Terms, pq.Phrases)
			if hits > 0 {
				matchedSet[i] = true
				if isWork {
					workMatched = append(workMatched, i)
				} else {
					dialogueMatched = append(dialogueMatched, i)
				}
				tScore := turnRoleWeight(m.Role, isEcho) * (1.0 + math.Log1p(float64(hits)))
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
	turnWireCap := computeSessionWireBudgets(selectedIdx, rawMsgs, redactedBodies, matchedSet, effFocus, maxSessionWireTurnBytes)

	var userSeqToSpineTurn map[int]int
	if len(rawMsgs) > 0 {
		if spine := inspect.BuildSpine(full); spine != nil && len(spine.Turns) > 0 {
			userSeqToSpineTurn = make(map[int]int, len(spine.Turns))
			for _, st := range spine.Turns {
				userSeqToSpineTurn[st.UserSeq] = st.Turn
			}
		}
	}

	msgs := make([]SessionMessage, 0, len(selectedIdx))
	matchedTurns := make([]int, 0, min(len(dialogueMatched)+len(workMatched), len(selectedIdx)))
	dialogueMatchedOut := make([]int, 0, min(len(dialogueMatched), len(selectedIdx)))
	for pos, idx := range selectedIdx {
		m := rawMsgs[idx]
		if m.Role == model.RoleWrote {
			continue
		}
		safeBody := redactedBodies[idx]
		wasTruncated := truncatedFlags[idx]
		if pos < len(turnWireCap) && turnWireCap[pos] > 0 && len(safeBody) > turnWireCap[pos] {
			const truncSuffix = "\n… [truncated]"
			innerBudget := max(64, turnWireCap[pos]-len(truncSuffix))
			baseRaw := safeText(m.Text)
			safeBody = clipMessageBodyForHarness(ent.meta.Harness, baseRaw, innerBudget)
			if len(safeBody) > turnWireCap[pos] {
				safeBody = clipMessageBody(baseRaw, innerBudget)
			}
			wasTruncated = true
		}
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
		rawB := 0
		if wasTruncated {
			rawB = rawByteLengths[idx]
		}
		msgs = append(msgs, SessionMessage{
			TurnIndex:  idx,
			SpineTurn:  userSeqToSpineTurn[idx],
			Role:       m.Role,
			Text:       safeBody,
			Time:       formatRFC3339(m.Time),
			IsWork:     isWork,
			IsMatch:    isMatch,
			Truncated:  wasTruncated,
			RawBytes:   rawB,
			Highlights: hl,
		})
	}

	var parent *ParentSummary
	if ent.parentKey != "" {
		if p, exists := snap.byKey[ent.parentKey]; exists && !gate.blocked(p) {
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

	canBucket := ent.canBucket
	sourceKind := ent.sourceKind
	if canBucket {
		if _, _, verr := ValidateBucketTranscriptPath(ent.meta.Project, ent.meta.Path); verr != nil {
			canBucket = false
			sourceKind = ""
		}
	}
	related, _, reusedCount, citedByCount := e.buildSessionGlue(snap, gs, ent, rawMsgs, now, gate)
	allowedChildren := filterAllowedEntries(ent.childEntries, gate)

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
		CanBucket:            canBucket,
		CanTransmute:         ent.canTransmute,
		CanFork:              ent.canFork,
		IsNote:               ent.isNote,
		Lifecycle:            ent.meta.Lifecycle,
		HasSourceFile:        canBucket,
		SourceKind:           sourceKind,
		Parent:               parent,
		Children:             makeChildSummaries(allowedChildren, 0),
		MessagesTotal:        len(rawMsgs),
		MessagesCapped:       capped,
		BestMatchedTurn:      bestMatchedTurn,
		MatchedTurns:         matchedTurns,
		DialogueMatchedTurns: dialogueMatchedOut,
		Messages:             msgs,
		ReusedCount:          reusedCount,
		CitedByCount:         citedByCount,
		TrailCount:           len(related),
		SharedFrom:           ent.sharedFrom,
		RelatedEpisodes:      related,
		Glue:                 related,
	}, true, nil
}

func findCatalogEntry(snap *catalogSnapshot, harness, id string) *catalogEntry {
	return findCatalogEntryWithShort(snap, nil, harness, id)
}

func computeSessionWireBudgets(selectedIdx []int, rawMsgs []model.Message, bodies []string, matchedSet map[int]bool, focusTurn, totalBudget int) []int {
	if len(selectedIdx) == 0 || totalBudget <= 0 {
		return nil
	}
	totalBytes := 0
	nonWrote := 0
	for _, idx := range selectedIdx {
		if rawMsgs[idx].Role == model.RoleWrote {
			continue
		}
		totalBytes += len(bodies[idx])
		nonWrote++
	}
	if totalBytes <= totalBudget || nonWrote == 0 {
		return nil
	}

	caps := make([]int, len(selectedIdx))
	remaining := totalBudget
	remainingTurns := nonWrote

	// First pass: keep small turns (<= minBudgetTurnPreview) intact and reserve focusTurn up to 32 KiB.
	settled := make([]bool, len(selectedIdx))
	for pos, idx := range selectedIdx {
		if rawMsgs[idx].Role == model.RoleWrote {
			settled[pos] = true
			continue
		}
		n := len(bodies[idx])
		if idx == focusTurn {
			give := min(n, min(maxDialogueTurnBytes, max(minBudgetTurnPreview, remaining/2)))
			caps[pos] = give
			remaining -= give
			remainingTurns--
			settled[pos] = true
		} else if n <= minBudgetTurnPreview && remaining >= n+max(0, (remainingTurns-1)*256) {
			caps[pos] = n
			remaining -= n
			remainingTurns--
			settled[pos] = true
		}
	}

	// Second pass: give matched turns up to 8 KiB when budget permits.
	for pos, idx := range selectedIdx {
		if settled[pos] || !matchedSet[idx] {
			continue
		}
		share := max(256, remaining/max(1, remainingTurns))
		give := min(len(bodies[idx]), max(share, min(8192, remaining/max(2, remainingTurns/2))))
		if give > remaining {
			give = max(128, remaining)
		}
		caps[pos] = give
		remaining -= give
		remainingTurns--
		settled[pos] = true
	}

	// Third pass: divide remaining budget evenly across unsettled turns so total <= totalBudget.
	for pos, idx := range selectedIdx {
		if settled[pos] {
			continue
		}
		fair := max(128, remaining/max(1, remainingTurns))
		give := min(len(bodies[idx]), fair)
		caps[pos] = give
		remaining -= give
		remainingTurns--
	}
	return caps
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
	return utf8cut.Bytes(s, maxBytes) + "\n… [truncated]"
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
	return utf8cut.Bytes(s, maxBytes)
}
