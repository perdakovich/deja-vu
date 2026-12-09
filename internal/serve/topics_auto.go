package serve

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/embed"
)

const (
	topicSparkBins           = 12
	topicMaxEmergentResearch = 36
	topicMaxRailItems        = 24
	topicMaxSubsumedTags     = 6
	topicMaxSignatureTerms   = 5
	topicMaxTopFiles         = 4
	topicMaxTopCommands      = 3
	topicMaxDriftSummaries   = 5
)

type autoTopicCatalog struct {
	dayKey          string
	visibleEpisodes int
	coveredEpisodes int
	topics          []TopicSummary
	bySlug          map[string]TopicSummary
	rail            []TopicRailItem
}

type topicDoc struct {
	entry         *catalogEntry
	threadID      int
	isWebChat     bool
	isBoilerplate bool
	cleanTitle    string
	cleanTitleLow string
	siteHints     []string
	dirStems      []string
	tokenized     bool
	titleTokens   []string
	settledTokens []string
	titleBigrams  []string
	weekBin       int // -1 if outside last 12 weeks
}

type topicCandidate struct {
	slug         string
	title        string
	kind         string // "curated" | "emergent"
	domain       string
	curated      *parsedTopic
	docIndices   []int
	docSet       map[int]bool
	uniqueCount  int
	extraTerms   []string
	mergedTitles []string
	primaryScore float64
}

var (
	branchPrefixRE   = regexp.MustCompile(`(?i)^(?:\[artifact\]\s*|(?:branch|ветвь)\s*[•·:\-]\s*|branched\s+)+`)
	bracketDateRE    = regexp.MustCompile(`\[\d{1,2}/\d{1,2}/\d{2,4}\]`)
	urlStripRE       = regexp.MustCompile(`https?://\S+`)
	siteOpRE         = regexp.MustCompile(`(?i)\bsite:([^\s]+)`)
	hexSlugRE        = regexp.MustCompile(`^(?:[0-9a-f]{16,}|[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$`)
	homeFlattenedRE  = regexp.MustCompile(`^home-[a-z0-9]+-`)
	redactedMarkerRE = regexp.MustCompile(`(?i)\[redacted(?::[^\]]*)?\]`)
)

var blockedEmergentRepos = map[string]bool{
	"ai-mode": true, "gemini-web": true, "tmp-ai": true, "huuh": true,
	"roo": true, "todo": true,
	"tmp": true, "coding": true, "html": true, "test": true, "tests": true,
	"config": true, "root": true, "history": true, "default": true,
	"workspace": true, "projects": true, "home": true, "users": true,
	"user": true, "var": true, "opt": true, "etc": true, "mnt": true,
	"srv": true, "dev": true, "bin": true, "lib": true, "src": true,
	"docs": true, "dist": true, "build": true, "out": true, "cache": true,
}

var genericSubDirStems = map[string]bool{
	"src": true, "lib": true, "pkg": true, "cmd": true, "internal": true,
	"test": true, "tests": true, "bin": true, "web": true, "client": true,
	"server": true, "ui": true, "docs": true, "scripts": true, "utils": true,
	"common": true, "core": true, "api": true, "config": true, "templates": true,
	"infra": true, "tools": true, "specs": true, "research": true, "datasets": true,
	"views": true, "tmp": true, "cache": true, "archive": true, "scratch": true,
	"logs": true, "data": true, "assets": true, "static": true, "public": true,
	"private": true, "include": true, "build": true, "dist": true, "out": true,
	"node-modules": true, "node_modules": true, "vendor": true, "venv": true,
	"extension": true, "extensions": true, "app": true, "apps": true, "misc": true,
	"todo": true, "artifacts": true, "brain": true, "conversations": true, "antigravity-cli": true,
}

var shortTechWhitelist = map[string]bool{
	"t3": true, "t4": true, "co2": true, "b1": true, "b2": true, "b3": true,
	"b6": true, "b12": true, "d3": true, "k2": true, "go": true, "ai": true,
	"ui": true, "os": true, "gb": true, "st": true, "jj": true, "wg": true,
	"vm": true, "re": true, "c++": true, "c#": true,
}

var topicBoilerplateSubstrings = []string{
	"proxy-endpoint-health-scan",
	"запрос на улучшение формулировки",
	"улучшение формулировки",
	"сделай мне самари",
	"recap / gist",
	"created gemini canvas",
	"simple addition calculation",
	"alias test successful",
	"send button test",
	"начать исследование",
	"greeting and offer",
	"reply with",
	"single word",
	"exact word",
	"word: pong",
	"new tab",
	"untitled",
	"you are pupa",
	"you are the **",
	"[peer agent message",
}

// weakTopicUnigrams are generic nouns/modifiers that may participate in specific
// 2-word research bigrams ("caveman mode", "gemini flash", "page size", "red light")
// but must never mint standalone 1-word emergent topics (#mode, #effect, #app).
var weakTopicUnigrams = map[string]bool{
	"mode": true, "modes": true, "effect": true, "effects": true,
	"page": true, "pages": true, "frame": true, "frames": true,
	"light": true, "app": true, "apps": true, "window": true, "windows": true,
	"part": true, "parts": true, "type": true, "types": true,
	"form": true, "forms": true, "line": true, "lines": true,
	"case": true, "cases": true, "point": true, "state": true,
	"model": true, "models": true, "flash": true, "pro": true,
	"arch": true, "linux": true, "gemini": true, "claude": true,
	"архитектура": true, "архитектур": true, "модель": true, "модели": true, "модел": true,
	"режим": true, "эффект": true, "эффекты": true, "окно": true, "окна": true, "окн": true,
}

var broadCrossAttachBlock = map[string]bool{
	"gemini": true, "claude": true, "deepseek": true, "openai": true,
	"linux": true, "windows": true, "android": true, "python": true,
	"architecture": true, "gemini flash": true, "gemini pro": true,
}

var topicStopWords = map[string]bool{
	// English functional & meta-query stopwords
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
	"from": true, "have": true, "has": true, "had": true, "having": true,
	"are": true, "was": true, "were": true, "been": true,
	"being": true, "into": true, "over": true, "under": true, "about": true, "after": true,
	"before": true, "between": true, "through": true, "during": true, "without": true,
	"within": true, "your": true, "their": true, "there": true, "where": true, "which": true,
	"while": true, "when": true, "what": true, "why": true, "how": true, "who": true,
	"whom": true, "whose": true, "will": true, "would": true, "could": true, "should": true,
	"can": true, "may": true, "might": true, "must": true, "not": true, "but": true,
	"all": true, "any": true, "both": true, "each": true, "more": true, "most": true,
	"some": true, "such": true, "only": true, "own": true, "same": true, "than": true,
	"too": true, "very": true, "just": true, "now": true, "then": true, "also": true,
	"here": true, "does": true, "did": true, "done": true, "doing": true, "make": true,
	"made": true, "get": true, "got": true, "use": true, "used": true, "using": true,
	"like": true, "need": true, "want": true, "know": true, "think": true, "see": true,
	"look": true, "good": true, "best": true, "better": true, "new": true, "old": true,
	"high": true, "low": true, "one": true, "two": true, "first": true, "last": true,
	"still": true, "well": true, "even": true, "much": true, "many": true, "way": true,
	"thing": true, "things": true, "something": true, "anything": true, "nothing": true, "everything": true,
	"someone": true, "anyone": true, "everyone": true, "people": true, "person": true,
	"word": true, "words": true, "mean": true, "means": true, "meaning": true, "called": true,
	"branch": true, "branched": true,
	"time": true, "work": true, "working": true,
	"alternatives": true, "alternative": true, "similar": true, "opinion": true,
	"explained": true, "explain": true, "research": true, "bleeding": true, "edge": true,
	"deep": true, "dive": true, "successful": true, "dont": true, "dude": true, "shit": true,
	"really": true, "actually": true, "basically": true, "please": true, "help": true,
	"check": true, "find": true, "list": true, "guide": true, "overview": true,
	"comparison": true, "compare": true, "versus": true, "issue": true, "error": true,
	"fix": true, "fixed": true, "update": true, "updated": true, "add": true, "added": true,
	"run": true, "running": true, "file": true, "files": true, "code": true, "session": true,
	"question": true, "answer": true, "summary": true, "based": true, "current": true,
	"system": true, "setup": true, "support": true, "full": true, "open": true,
	"show": true, "data": true, "test": true, "testing": true, "build": true,
	"reply": true, "hello": true, "say": true, "said": true, "you": true,
	"out": true, "figure": true, "map": true, "codebase": true, "ideation": true,
	"artifact": true, "artifacts": true, "tier": true, "exactly": true,
	"read": true, "reading": true, "write": true, "writing": true,
	"redacted": true,
	// Russian functional & conversational filler stopwords
	"это": true, "как": true, "что": true, "для": true, "или": true, "при": true,
	"про": true, "без": true, "под": true, "над": true, "через": true, "между": true,
	"если": true, "чтобы": true, "когда": true, "после": true, "перед": true, "пока": true,
	"уже": true, "еще": true, "ещё": true, "только": true, "даже": true, "тоже": true,
	"так": true, "вот": true, "тут": true, "там": true, "где": true, "куда": true,
	"откуда": true, "почему": true, "зачем": true, "кто": true, "кого": true, "чему": true,
	"чем": true, "все": true, "всё": true, "всех": true, "весь": true, "вся": true,
	"они": true, "она": true, "оно": true, "его": true, "её": true, "их": true,
	"наш": true, "ваш": true, "мой": true, "твой": true, "свой": true, "этот": true,
	"эта": true, "эти": true, "этого": true, "этом": true, "этой": true, "того": true,
	"том": true, "той": true, "тех": true, "тем": true, "был": true, "была": true,
	"было": true, "были": true, "быть": true, "будет": true, "будут": true, "есть": true,
	"нет": true, "надо": true, "нужно": true, "можно": true, "стоит": true, "может": true,
	"могут": true, "очень": true, "более": true, "менее": true, "просто": true, "вообще": true,
	"правда": true, "называется": true, "значит": true, "самые": true, "самый": true,
	"популярные": true, "используй": true, "сделай": true, "улучшение": true, "формулировки": true,
	"ветвь": true, "самари": true, "типа": true, "короче": true, "вопрос": true, "мнение": true,
	"уровень": true, "какие": true, "какой": true, "какая": true, "какое": true, "лучше": true,
	"хуже": true, "больше": true, "меньше": true, "сколько": true, "такое": true, "такой": true,
	"такие": true, "такая": true, "здесь": true, "сейчас": true, "потом": true, "всегда": true,
	"никогда": true, "ничего": true, "почти": true, "лишь": true, "будто": true, "словно": true,
	"раз": true, "два": true, "три": true, "лет": true, "год": true, "года": true, "день": true,
	"нужен": true, "нужна": true, "хочу": true, "знаю": true, "думаю": true, "скажи": true,
	"говорит": true, "говорить": true, "сказать": true, "сказал": true,
	"англ": true, "английский": true, "английском": true, "английски": true,
	"аналоги": true, "аналог": true, "которые": true, "который": true,
	"которая": true, "которых": true, "каких": true, "каким": true,
	"русский": true, "русском": true, "перевод": true,
	"хочешь": true, "скучно": true, "чате": true, "чат": true, "споры": true,
	"объясни": true, "расскажи": true, "подскажи": true, "помоги": true, "напиши": true,
	"переведи": true, "сравни": true, "проверь": true, "найди": true, "дай": true, "мне": true,
	"меня": true, "тебе": true, "себе": true, "вам": true, "нам": true, "них": true, "ним": true,
	"нихъ": true, "один": true, "одна": true, "одно": true, "другой": true, "другие": true,
	"новый": true, "новые": true, "работает": true, "работать": true, "делает": true, "делать": true,
	"поиск": true, "фразы": true, "фраза": true, "типо": true, "против": true,
	"синонимы": true, "слова": true, "слово": true, "цитаты": true, "цитата": true,
}

var cyrillicTranslit = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "yo",
	'ж': "zh", 'з': "z", 'и': "i", 'й': "y", 'к': "k", 'л': "l", 'м': "m",
	'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u",
	'ф': "f", 'х': "kh", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "shch",
	'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
}

// canonicalPhraseFold maps common Cyrillic/English inflectional variants of
// recurring concepts onto a canonical clustering key while preserving the
// cleanest surface title.
var canonicalTokenFold = map[string]string{
	"рэй":   "рей",
	"питу":  "пит",
	"пита":  "пит",
	"питом": "пит",
}

// Topics returns the hybrid curated + auto-discovered topic catalog for GET /api/topics.
func (e *Engine) Topics(req TopicsRequest) TopicsResponse {
	start := time.Now()
	snap := e.snapshot()
	now := e.now()

	cat := snap.autoTopics
	if cat == nil || cat.dayKey != formatDay(now) {
		vecDir := ""
		var activeVec *sidecarHandle
		if snap.vec != nil && snap.vec.acquire() {
			activeVec = snap.vec
			vecDir = e.cfg.IndexDir
			defer func() { _ = activeVec.release() }()
		}
		cat = buildAutoTopicsWithSidecar(snap.entries, snap.topics, snap.rules, now, false, vecDir, activeVec)
	}

	kind := normalizeTopicsKind(req.Kind)
	sortMode := normalizeTopicsSort(req.Sort)
	pq := ParseQuery(req.Query, now, snap.rules)

	matched := make([]TopicSummary, 0, len(cat.topics))
	curatedCount := 0
	emergentCount := 0
	driftedCount := 0

	for _, ts := range cat.topics {
		if !topicMatchesQuery(ts, pq) {
			continue
		}
		if ts.Kind == "curated" {
			curatedCount++
		} else {
			emergentCount++
		}
		if ts.DriftCount > 0 {
			driftedCount++
		}
		if kind == "curated" && ts.Kind != "curated" {
			continue
		}
		if kind == "emergent" && ts.Kind != "emergent" {
			continue
		}
		if kind == "drifted" && ts.DriftCount == 0 {
			continue
		}
		matched = append(matched, ts)
	}

	sortTopicSummaries(matched, sortMode)
	elapsedMs := math.Round(float64(time.Since(start).Microseconds())/100.0) / 10.0

	return TopicsResponse{
		Query:           pq.Raw,
		Kind:            kind,
		Sort:            sortMode,
		ElapsedMs:       elapsedMs,
		Total:           len(matched),
		CuratedCount:    curatedCount,
		EmergentCount:   emergentCount,
		DriftedCount:    driftedCount,
		CoveredEpisodes: cat.coveredEpisodes,
		VisibleEpisodes: cat.visibleEpisodes,
		Topics:          matched,
	}
}

func normalizeTopicsKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "emergent", "auto":
		return "emergent"
	case "curated", "5c":
		return "curated"
	case "drifted", "drift":
		return "drifted"
	default:
		return "all"
	}
}

func normalizeTopicsSort(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "count", "episodes":
		return "count"
	case "drift":
		return "drift"
	case "recent", "date":
		return "recent"
	default:
		return "activity"
	}
}

func topicMatchesQuery(ts TopicSummary, pq ParsedQuery) bool {
	for _, af := range pq.ActiveFacets {
		has := topicHasFacet(ts, af.Namespace, af.Value)
		if af.Negated && has {
			return false
		}
		if !af.Negated && !has {
			return false
		}
	}
	if len(pq.Terms) == 0 && len(pq.Phrases) == 0 {
		return true
	}
	for _, phrase := range pq.Phrases {
		if !topicContainsText(ts, phrase) {
			return false
		}
	}
	for _, term := range pq.Terms {
		if !topicContainsText(ts, term) {
			return false
		}
	}
	return true
}

func topicHasFacet(ts TopicSummary, ns, val string) bool {
	switch ns {
	case "topic":
		return ts.Slug == val
	case "repo":
		return slices.Contains(ts.Repos, val)
	case "host":
		return slices.Contains(ts.Hosts, val)
	case "harness":
		return slices.Contains(ts.Harnesses, val)
	default:
		return slices.Contains(ts.SubsumedTags, ns+":"+val)
	}
}

func topicContainsText(ts TopicSummary, needle string) bool {
	if containsFoldFast(ts.Slug, needle) ||
		containsFoldFast(ts.Title, needle) ||
		containsFoldFast(ts.Domain, needle) ||
		containsFoldFast(ts.Board, needle) ||
		containsFoldFast(ts.Summary, needle) ||
		containsFoldFast(ts.LatestConclusion, needle) {
		return true
	}
	for _, list := range [][]string{ts.Repos, ts.Hosts, ts.Harnesses, ts.SubsumedTags, ts.SignatureTerms, ts.TopFiles, ts.TopCommands} {
		for _, item := range list {
			if containsFoldFast(item, needle) {
				return true
			}
		}
	}
	return false
}

func sortTopicSummaries(topics []TopicSummary, mode string) {
	slices.SortFunc(topics, func(a, b TopicSummary) int {
		switch mode {
		case "count":
			if c := cmp.Compare(b.EpisodeCount, a.EpisodeCount); c != 0 {
				return c
			}
			if c := cmp.Compare(b.ActivityScore, a.ActivityScore); c != 0 {
				return c
			}
		case "drift":
			if c := cmp.Compare(b.DriftCount, a.DriftCount); c != 0 {
				return c
			}
			if c := cmp.Compare(b.ActivityScore, a.ActivityScore); c != 0 {
				return c
			}
		case "recent":
			if c := strings.Compare(b.LastActive, a.LastActive); c != 0 {
				return c
			}
			if c := cmp.Compare(b.ActivityScore, a.ActivityScore); c != 0 {
				return c
			}
		default:
			if c := cmp.Compare(b.ActivityScore, a.ActivityScore); c != 0 {
				return c
			}
			if c := cmp.Compare(b.EpisodeCount, a.EpisodeCount); c != 0 {
				return c
			}
		}
		return strings.Compare(a.Slug, b.Slug)
	})
}

// railItems returns a cloned slice of compact rail entries for GET /api/meta.
func (c *autoTopicCatalog) railItems() []TopicRailItem {
	if c == nil || len(c.rail) == 0 {
		return []TopicRailItem{}
	}
	return slices.Clone(c.rail)
}

// buildAutoTopics constructs the Hybrid Curated + Emergent Topic Catalog over
// the in-memory catalogEntry slice in <15ms without reading records.bin or vectors,
// stamping "topic:<slug>" into each matching entry's facetSet for exact extent parity.
func buildAutoTopics(entries []*catalogEntry, curated []parsedTopic, rules FacetRules, now time.Time) *autoTopicCatalog {
	return buildAutoTopicsWithVectors(entries, curated, rules, now, true, "")
}

func buildAutoTopicsWithStamp(entries []*catalogEntry, curated []parsedTopic, rules FacetRules, now time.Time, stampFacets bool) *autoTopicCatalog {
	return buildAutoTopicsWithVectors(entries, curated, rules, now, stampFacets, "")
}

func buildAutoTopicsWithVectors(entries []*catalogEntry, curated []parsedTopic, rules FacetRules, now time.Time, stampFacets bool, indexDir string) *autoTopicCatalog {
	return buildAutoTopicsWithSidecar(entries, curated, rules, now, stampFacets, indexDir, nil)
}

func buildAutoTopicsWithSidecar(entries []*catalogEntry, curated []parsedTopic, _ FacetRules, now time.Time, stampFacets bool, indexDir string, vec *sidecarHandle) *autoTopicCatalog {
	docs, globalBins, totalUniqueThreads := prepareTopicDocs(entries, now)

	// 1. Curated 5C topics.
	curatedCands, curatedClaimed := buildCuratedTopicCandidates(docs, curated)

	// 2. Track A: Structural code/infra emergent topics (repo + dir stems + host).
	trackACands, trackAClaimed := discoverStructuralTopics(docs, curatedCands)

	// 3. Track B: Bilingual lexical research topics over web & unanchored episodes.
	claimedForB := make([]bool, len(docs))
	for i := range docs {
		if curatedClaimed[i] || trackAClaimed[i] {
			claimedForB[i] = true
		}
	}
	trackBCands := discoverLexicalTopics(docs, curatedCands, trackACands, claimedForB, totalUniqueThreads, indexDir, vec)

	// Combine all candidates with guaranteed unique ASCII-clean slugs.
	allCands := make([]*topicCandidate, 0, len(curatedCands)+len(trackACands)+len(trackBCands))
	usedSlugs := make(map[string]bool, len(curatedCands)+len(trackACands)+len(trackBCands))
	for _, c := range curatedCands {
		usedSlugs[c.slug] = true
		allCands = append(allCands, c)
	}
	for _, c := range trackACands {
		if !usedSlugs[c.slug] {
			usedSlugs[c.slug] = true
			allCands = append(allCands, c)
		}
	}
	for _, c := range trackBCands {
		slug := uniqueTopicSlug(c.slug, usedSlugs)
		if slug == "" {
			continue
		}
		c.slug = slug
		usedSlugs[slug] = true
		allCands = append(allCands, c)
	}

	// Build entity tag index for Sanderson-Croft + Schmitz subsumption.
	entityIndex := buildEntityTagIndex(docs)

	// Compute c-TF-IDF signature terms across all topics in one pass.
	sigTermsByTopic := computeClassTFIDF(docs, allCands)

	// Materialize TopicSummary list in specificity order (tighter topics claim
	// their exemplar Settled conclusions before mega-umbrella repos like beanp),
	// stamp topic:<slug> facets, and compute coverage.
	covered := make([]bool, len(docs))
	docTopicCount := make([]int, len(docs))
	dirtyFacets := make([]*catalogEntry, 0, len(docs)/4)
	dirtySeen := make(map[*catalogEntry]bool, len(docs)/4)
	for _, c := range allCands {
		for _, docIdx := range c.docIndices {
			docTopicCount[docIdx]++
			covered[docIdx] = true
		}
		if stampFacets {
			tok := "topic:" + c.slug
			for _, docIdx := range c.docIndices {
				ent := docs[docIdx].entry
				if ent.facetSet == nil {
					ent.facetSet = make(map[string]bool, 4)
				}
				if !ent.facetSet[tok] {
					ent.facetSet[tok] = true
					ent.facets = append(ent.facets, tok)
					if !dirtySeen[ent] {
						dirtySeen[ent] = true
						dirtyFacets = append(dirtyFacets, ent)
					}
				} else if !slices.Contains(ent.facets, tok) {
					ent.facets = append(ent.facets, tok)
					if !dirtySeen[ent] {
						dirtySeen[ent] = true
						dirtyFacets = append(dirtyFacets, ent)
					}
				}
			}
		}
	}
	for _, ent := range dirtyFacets {
		slices.SortFunc(ent.facets, compareFacetToken)
	}

	matOrder := make([]int, len(allCands))
	for i := range matOrder {
		matOrder[i] = i
	}
	slices.SortFunc(matOrder, func(a, b int) int {
		ca, cb := allCands[a], allCands[b]
		// Umbrella repos (>25 episodes or slug == "beanp") materialize after specific sub-topics.
		ua := ca.slug == "beanp" || len(ca.docIndices) > 35
		ub := cb.slug == "beanp" || len(cb.docIndices) > 35
		if ua != ub {
			if ua {
				return 1
			}
			return -1
		}
		if c := cmp.Compare(len(ca.docIndices), len(cb.docIndices)); c != 0 {
			return c
		}
		return strings.Compare(ca.slug, cb.slug)
	})

	usedSummaries := make(map[string]bool, len(allCands))
	usedConclusions := make(map[string]bool, len(allCands))
	summaries := make([]TopicSummary, len(allCands))
	bySlug := make(map[string]TopicSummary, len(allCands))

	for _, idx := range matOrder {
		c := allCands[idx]
		subsumed := computeSubsumedTags(docs, c, entityIndex)
		ts := materializeTopicSummary(docs, c, globalBins, len(docs), sigTermsByTopic[idx], subsumed, docTopicCount, usedSummaries, usedConclusions, now)
		summaries[idx] = ts
		bySlug[ts.Slug] = ts
	}

	sortTopicSummaries(summaries, "activity")

	coveredCount := 0
	for _, ok := range covered {
		if ok {
			coveredCount++
		}
	}

	rail := make([]TopicRailItem, 0, min(len(summaries), topicMaxRailItems))
	for _, ts := range summaries {
		if ts.EpisodeCount == 0 {
			continue
		}
		rail = append(rail, TopicRailItem{
			Slug:       ts.Slug,
			Kind:       ts.Kind,
			Count:      ts.EpisodeCount,
			DriftCount: ts.DriftCount,
			BurstLevel: ts.BurstLevel,
			Query:      ts.Query,
		})
		if len(rail) >= topicMaxRailItems {
			break
		}
	}

	return &autoTopicCatalog{
		dayKey:          formatDay(now),
		visibleEpisodes: len(docs),
		coveredEpisodes: coveredCount,
		topics:          summaries,
		bySlug:          bySlug,
		rail:            rail,
	}
}

func prepareTopicDocs(entries []*catalogEntry, now time.Time) ([]topicDoc, [topicSparkBins]int, int) {
	docs := make([]topicDoc, 0, len(entries))
	threadIDs := make(map[string]int, len(entries))
	var globalBins [topicSparkBins]int

	for _, ent := range entries {
		if ent.isSpawned {
			continue
		}
		isWeb := IsWebHarness(ent.meta.Harness)
		cleaned, hints := cleanTitleForTopics(ent.title)
		cleanedLow := ""
		if cleaned == ent.title && cleaned != "" {
			cleanedLow = ent.titleLow
		} else if cleaned == "" {
			cleaned, hints = cleanTitleForTopics(ent.rawTitle)
			if cleaned == ent.rawTitle && cleaned != "" {
				cleanedLow = ent.rawTitleLow
			} else if cleaned != "" {
				cleanedLow = strings.ToLower(cleaned)
			}
		} else {
			cleanedLow = strings.ToLower(cleaned)
		}

		tKey := normalizeThreadKey(cleanedLow, ent.key)
		tid, ok := threadIDs[tKey]
		if !ok {
			tid = len(threadIDs)
			threadIDs[tKey] = tid
		}

		wb := topicWeekBin(ent.meta.Updated, now)
		if wb >= 0 {
			globalBins[wb]++
		}
		var dirStems []string
		if !isWeb {
			if len(ent.childEntries) == 0 {
				if len(ent.touchedLow) > 0 {
					dirStems = extractWorkstreamDirStems(ent.touchedLow)
				}
			} else {
				allTouched := make([]string, 0, len(ent.touchedLow)+len(ent.childEntries)*2)
				allTouched = append(allTouched, ent.touchedLow...)
				for _, child := range ent.childEntries {
					allTouched = append(allTouched, child.touchedLow...)
				}
				if len(allTouched) > 0 {
					dirStems = extractWorkstreamDirStems(allTouched)
				}
			}
		}
		docs = append(docs, topicDoc{
			entry:         ent,
			threadID:      tid,
			isWebChat:     isWeb,
			isBoilerplate: isTopicSeedBoilerplate(ent, cleanedLow),
			cleanTitle:    cleaned,
			cleanTitleLow: cleanedLow,
			siteHints:     hints,
			dirStems:      dirStems,
			weekBin:       wb,
		})
	}
	return docs, globalBins, len(threadIDs)
}

func ensureDocTokens(doc *topicDoc) {
	if doc.tokenized {
		return
	}
	doc.tokenized = true
	doc.titleTokens = tokenizeTopicText(doc.cleanTitleLow)
	// ent.settledLow is already redacted and lowercased in buildCatalogEntry.
	doc.settledTokens = tokenizeTopicText(clipBytesAtSpace(doc.entry.settledLow, 180))
	doc.titleBigrams = extractTokenBigrams(doc.titleTokens)
}

func clipBytesAtSpace(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := s[:maxBytes]
	// Trim back to a valid UTF-8 boundary and word break.
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	if idx := strings.LastIndexByte(cut, ' '); idx > 0 {
		return cut[:idx]
	}
	return cut
}

func buildCuratedTopicCandidates(docs []topicDoc, curated []parsedTopic) ([]*topicCandidate, []bool) {
	cands := make([]*topicCandidate, 0, len(curated))
	claimed := make([]bool, len(docs))

	for i := range curated {
		pt := curated[i]
		docSet := make(map[int]bool)
		var docIndices []int
		seenThreads := make(map[int]bool)

		for dIdx, doc := range docs {
			matched := entryMatchesTopic(doc.entry, pt)
			if !matched && len(doc.siteHints) > 0 {
				for _, hint := range doc.siteHints {
					if slices.Contains(pt.aliases, hint) {
						matched = true
						break
					}
				}
			}
			if !matched {
				continue
			}
			docSet[dIdx] = true
			docIndices = append(docIndices, dIdx)
			seenThreads[doc.threadID] = true
			claimed[dIdx] = true
		}

		ptCopy := pt
		cands = append(cands, &topicCandidate{
			slug:        pt.slug,
			title:       cleanCuratedTitle(pt.title, pt.slug),
			kind:        "curated",
			domain:      pt.domain,
			curated:     &ptCopy,
			docIndices:  docIndices,
			docSet:      docSet,
			uniqueCount: len(seenThreads),
		})
	}
	return cands, claimed
}

func cleanCuratedTitle(title, slug string) string {
	t := strings.TrimSpace(title)
	for _, pref := range []string{"TOPIC:", "Topic:", "topic:"} {
		if after, ok := strings.CutPrefix(t, pref); ok {
			t = strings.TrimSpace(after)
		}
	}
	if t == "" {
		return slug
	}
	return t
}

func discoverStructuralTopics(docs []topicDoc, curated []*topicCandidate) ([]*topicCandidate, []bool) {
	repoDocs := make(map[string]map[int]bool)
	dirDocs := make(map[string]map[int]bool)
	hostDocs := make(map[string]map[int]bool)

	addTo := func(m map[string]map[int]bool, key string, idx int) {
		s := m[key]
		if s == nil {
			s = make(map[int]bool, 4)
			m[key] = s
		}
		s[idx] = true
	}

	for i, doc := range docs {
		if doc.isWebChat || doc.isBoilerplate {
			continue
		}
		for f := range doc.entry.facetSet {
			ns, val, ok := strings.Cut(f, ":")
			if !ok || val == "" {
				continue
			}
			switch ns {
			case "repo":
				if !isBlockedEmergentRepo(val) {
					addTo(repoDocs, val, i)
				}
			case "host":
				addTo(hostDocs, val, i)
			}
		}
		for _, stem := range doc.dirStems {
			if !isBlockedEmergentRepo(stem) && !genericSubDirStems[stem] {
				addTo(dirDocs, stem, i)
			}
		}
	}

	// Unify dir:<stem> with repo:<stem> when slugs match.
	unified := make(map[string]map[int]bool, len(repoDocs)+len(dirDocs))
	isRepoSource := make(map[string]bool, len(repoDocs))
	for slug, set := range repoDocs {
		cp := make(map[int]bool, len(set))
		for idx := range set {
			cp[idx] = true
		}
		unified[slug] = cp
		isRepoSource[slug] = true
	}
	for stem, set := range dirDocs {
		dst := unified[stem]
		if dst == nil {
			dst = make(map[int]bool, len(set))
			unified[stem] = dst
		}
		for idx := range set {
			dst[idx] = true
		}
	}

	slugs := make([]string, 0, len(unified))
	for slug := range unified {
		slugs = append(slugs, slug)
	}
	slices.Sort(slugs)

	var out []*topicCandidate
	claimed := make([]bool, len(docs))

	for _, slug := range slugs {
		set := unified[slug]
		minThreads := 3
		if !isRepoSource[slug] {
			minThreads = 4
		}
		uniq := countUniqueThreads(docs, set)
		if uniq < minThreads {
			continue
		}
		if subsumedByCurated(slug, set, curated) {
			continue
		}
		asciiSlug := transliterateSlug(slug)
		if asciiSlug == "" {
			continue
		}
		indices := sortedDocIndices(set)
		for _, dIdx := range indices {
			claimed[dIdx] = true
		}
		out = append(out, &topicCandidate{
			slug:        asciiSlug,
			title:       slug,
			kind:        "emergent",
			domain:      "code",
			docIndices:  indices,
			docSet:      set,
			uniqueCount: uniq,
		})
	}

	// Standalone host clusters not subsumed by curated or repo topics.
	hosts := make([]string, 0, len(hostDocs))
	for h := range hostDocs {
		hosts = append(hosts, h)
	}
	slices.Sort(hosts)
	for _, h := range hosts {
		set := hostDocs[h]
		uniq := countUniqueThreads(docs, set)
		if uniq < 3 {
			continue
		}
		if subsumedByCurated(h, set, curated) || subsumedByAny(h, set, out) {
			continue
		}
		asciiSlug := transliterateSlug(h)
		if asciiSlug == "" {
			continue
		}
		indices := sortedDocIndices(set)
		for _, dIdx := range indices {
			claimed[dIdx] = true
		}
		out = append(out, &topicCandidate{
			slug:        asciiSlug,
			title:       h,
			kind:        "emergent",
			domain:      "infra",
			docIndices:  indices,
			docSet:      set,
			uniqueCount: uniq,
		})
	}

	return out, claimed
}

type lexicalTermStats struct {
	phrase      string
	isBigram    bool
	docIndices  []int
	uniqueDF    int
	weightedTF  float64
	surfaceFreq map[string]int
}

func discoverLexicalTopics(docs []topicDoc, curated, trackA []*topicCandidate, claimed []bool, totalUniqueThreads int, indexDir string, vec *sidecarHandle) []*topicCandidate {
	pool, repPool := collectLexicalPool(docs, claimed)
	nPoolThreads := len(repPool)
	if nPoolThreads < 4 {
		return nil
	}

	hotUni, hotBi, globalTokenMass := mineHotLexicalTerms(docs, pool, repPool, totalUniqueThreads)
	if len(hotUni) == 0 && len(hotBi) == 0 {
		return nil
	}

	avgClassMass := max(12.0, globalTokenMass/float64(max(1, nPoolThreads))*6.0)
	return selectAndAttachLexicalTopics(docs, curated, trackA, hotUni, hotBi, avgClassMass, indexDir, vec)
}

func collectLexicalPool(docs []topicDoc, claimed []bool) (pool, repPool []int) {
	pool = make([]int, 0, len(docs))
	repPool = make([]int, 0, len(docs)/2)
	seenThreads := make(map[int]bool, len(docs)/2)
	for i, doc := range docs {
		if doc.isBoilerplate {
			continue
		}
		if doc.isWebChat || !claimed[i] {
			pool = append(pool, i)
			if !seenThreads[doc.threadID] {
				seenThreads[doc.threadID] = true
				repPool = append(repPool, i)
			}
		}
	}
	return pool, repPool
}

func mineHotLexicalTerms(docs []topicDoc, pool, repPool []int, totalUniqueThreads int) (map[string]*lexicalTermStats, map[string]*lexicalTermStats, float64) {
	// Pass 1 (zero per-term map allocs): count unique-thread DF on representative
	// threads only so hapax terms never allocate per-term containers.
	uniDF := make(map[string]int, 512)
	biDF := make(map[string]int, 1024)
	seen := make([]string, 0, 24)
	globalTokenMass := 0.0

	for _, docIdx := range repPool {
		doc := &docs[docIdx]
		ensureDocTokens(doc)
		seen = seen[:0]
		for _, tok := range doc.titleTokens {
			key := foldClusterToken(tok)
			if !slices.Contains(seen, key) {
				seen = append(seen, key)
				uniDF[key]++
				globalTokenMass += 2.0
			}
		}
		for _, tok := range doc.settledTokens {
			key := foldClusterToken(tok)
			if !slices.Contains(seen, key) {
				seen = append(seen, key)
				uniDF[key]++
				globalTokenMass += 1.0
			}
		}
		seen = seen[:0]
		for _, bg := range doc.titleBigrams {
			key := foldBigramKey(bg)
			if !slices.Contains(seen, key) {
				seen = append(seen, key)
				biDF[key]++
				globalTokenMass += 3.0
			}
		}
	}

	nPoolThreads := len(repPool)
	maxUniDF := max(15, int(0.10*float64(max(nPoolThreads, totalUniqueThreads))))
	if nPoolThreads <= 30 {
		maxUniDF = max(12, int(0.65*float64(nPoolThreads)))
	}
	maxBiDF := max(20, int(0.20*float64(max(nPoolThreads, totalUniqueThreads))))
	if nPoolThreads <= 30 {
		maxBiDF = nPoolThreads
	}

	hotUni := make(map[string]*lexicalTermStats, 64)
	for key, df := range uniDF {
		if weakTopicUnigrams[key] {
			continue
		}
		if df >= 6 && df <= maxUniDF {
			hotUni[key] = &lexicalTermStats{
				phrase:      key,
				docIndices:  make([]int, 0, df),
				uniqueDF:    df,
				surfaceFreq: make(map[string]int, 2),
			}
		}
	}
	hotBi := make(map[string]*lexicalTermStats, 128)
	for key, df := range biDF {
		a, b, ok := strings.Cut(key, " ")
		if !ok || (weakTopicUnigrams[a] && weakTopicUnigrams[b]) {
			continue
		}
		if df >= 4 && df <= maxBiDF {
			hotBi[key] = &lexicalTermStats{
				phrase:      key,
				isBigram:    true,
				docIndices:  make([]int, 0, df),
				uniqueDF:    df,
				surfaceFreq: make(map[string]int, 2),
			}
		}
	}
	if len(hotUni) == 0 && len(hotBi) == 0 {
		return nil, nil, globalTokenMass
	}

	// Pass 2: collect sorted docIndices (append-only, zero per-doc map allocs)
	// and weighted TF strictly for hot candidates.
	for _, docIdx := range pool {
		doc := &docs[docIdx]
		ensureDocTokens(doc)
		if len(hotUni) > 0 {
			seen = seen[:0]
			for _, tok := range doc.titleTokens {
				key := foldClusterToken(tok)
				if st := hotUni[key]; st != nil && !slices.Contains(seen, key) {
					seen = append(seen, key)
					st.docIndices = append(st.docIndices, docIdx)
					st.weightedTF += 2.0
					st.surfaceFreq[tok]++
				}
			}
			for _, tok := range doc.settledTokens {
				key := foldClusterToken(tok)
				if st := hotUni[key]; st != nil && !slices.Contains(seen, key) {
					seen = append(seen, key)
					st.docIndices = append(st.docIndices, docIdx)
					st.weightedTF += 1.0
					st.surfaceFreq[tok]++
				}
			}
		}
		if len(hotBi) > 0 {
			seen = seen[:0]
			for _, bg := range doc.titleBigrams {
				key := foldBigramKey(bg)
				if st := hotBi[key]; st != nil && !slices.Contains(seen, key) {
					seen = append(seen, key)
					st.docIndices = append(st.docIndices, docIdx)
					st.weightedTF += 3.0
					st.surfaceFreq[bg]++
				}
			}
		}
	}
	return hotUni, hotBi, globalTokenMass
}

func selectAndAttachLexicalTopics(docs []topicDoc, curated, trackA []*topicCandidate, hotUni, hotBi map[string]*lexicalTermStats, avgClassMass float64, indexDir string, vec *sidecarHandle) []*topicCandidate {
	type scoredTerm struct {
		key        string
		surface    string
		isBigram   bool
		docIndices []int
		uniq       int
		score      float64
	}
	ranked := make([]scoredTerm, 0, len(hotUni)+len(hotBi))
	appendScored := func(m map[string]*lexicalTermStats) {
		for key, st := range m {
			uniq := st.uniqueDF
			if (st.isBigram && uniq < 4) || (!st.isBigram && uniq < 6) {
				continue
			}
			// Grootendorst c-TF-IDF: title-weighted TF times global-DF inverse weight.
			score := (1.0 + math.Log(max(1.0, st.weightedTF))) * math.Log(1.0+avgClassMass/float64(uniq))
			score *= math.Log1p(float64(uniq))
			if st.isBigram {
				score *= 1.45
			}
			ranked = append(ranked, scoredTerm{
				key:        key,
				surface:    pickBestSurface(st.surfaceFreq, st.phrase),
				isBigram:   st.isBigram,
				docIndices: st.docIndices,
				uniq:       uniq,
				score:      score,
			})
		}
	}
	appendScored(hotUni)
	appendScored(hotBi)

	slices.SortFunc(ranked, func(a, b scoredTerm) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.uniq, a.uniq); c != 0 {
			return c
		}
		return strings.Compare(a.key, b.key)
	})

	preMergeCap := topicMaxEmergentResearch
	if vec != nil || strings.TrimSpace(indexDir) != "" {
		preMergeCap = topicMaxEmergentResearch * 2
	}

	accepted := make([]*topicCandidate, 0, preMergeCap)
	for _, rt := range ranked {
		slug := transliterateSlug(rt.surface)
		if slug == "" || isBlockedEmergentRepo(slug) {
			continue
		}
		docSet := make(map[int]bool, len(rt.docIndices))
		for _, idx := range rt.docIndices {
			docSet[idx] = true
		}
		if subsumedByCurated(slug, docSet, curated) || subsumedByAny(slug, docSet, trackA) {
			continue
		}
		merged := false
		for _, existing := range accepted {
			inter := intersectionCount(existing.docSet, docSet)
			if inter == 0 {
				continue
			}
			covNew := float64(inter) / float64(len(docSet))
			covExist := float64(inter) / float64(len(existing.docSet))
			jaccard := float64(inter) / float64(len(existing.docSet)+len(docSet)-inter)

			// Only merge incoming docSet into existing when it is a genuine synonym
			// or narrow sub-phrase — NEVER union a 5x-50x broader constituent unigram
			// ("linux", "mode", "flash") into a specific bigram ("arch linux", "caveman mode").
			if jaccard >= 0.45 || (covNew >= 0.65 && len(docSet) <= max(len(existing.docSet)*3/2, len(existing.docSet)+3)) {
				for _, idx := range rt.docIndices {
					existing.docSet[idx] = true
				}
				if !slices.Contains(existing.extraTerms, rt.surface) && rt.surface != existing.title {
					existing.extraTerms = append(existing.extraTerms, rt.surface)
				}
				merged = true
				break
			}
			// If an incoming broad unigram is merely a constituent parent of an
			// already-accepted specific bigram and leaves <6 residual threads outside
			// existing, drop the redundant super-unigram without polluting existing.
			if !rt.isBigram && strings.Contains(existing.title, " ") && covExist >= 0.75 && len(docSet) > len(existing.docSet) {
				residual := make(map[int]bool, len(docSet)-inter)
				for idx := range docSet {
					if !existing.docSet[idx] {
						residual[idx] = true
					}
				}
				if countUniqueThreads(docs, residual) < 6 {
					merged = true
					break
				}
			}
		}
		if merged || len(accepted) >= preMergeCap {
			continue
		}
		accepted = append(accepted, &topicCandidate{
			slug:         slug,
			title:        rt.surface,
			kind:         "emergent",
			domain:       "research",
			docSet:       docSet,
			uniqueCount:  rt.uniq,
			primaryScore: rt.score,
		})
	}

	if (vec != nil || strings.TrimSpace(indexDir) != "") && len(accepted) >= 2 {
		accepted = mergeCrossLingualTopicCandidates(docs, accepted, indexDir, vec)
	}
	if len(accepted) > topicMaxEmergentResearch {
		accepted = accepted[:topicMaxEmergentResearch]
	}

	// Soft cross-attachment: attach non-boilerplate CLI episodes only on specific
	// multi-word research phrases (or rare >=7-rune domain terms), never broad
	// model/OS tokens or raw substring collisions.
	for _, cand := range accepted {
		phrases := make([]string, 0, 1+len(cand.mergedTitles))
		addPhrase := func(raw string) {
			low := strings.ToLower(strings.TrimSpace(raw))
			if low == "" || broadCrossAttachBlock[low] || slices.Contains(phrases, low) {
				return
			}
			isMulti := strings.Contains(low, " ")
			if !isMulti && (utf8.RuneCountInString(low) < 7 || cand.uniqueCount > 25) {
				return
			}
			phrases = append(phrases, low)
		}
		addPhrase(cand.title)
		for _, mt := range cand.mergedTitles {
			addPhrase(mt)
		}
		if len(phrases) > 0 {
			for i, doc := range docs {
				if doc.isWebChat || doc.isBoilerplate || cand.docSet[i] {
					continue
				}
				for _, phrase := range phrases {
					if matchTopicAlias(doc.cleanTitleLow, phrase) ||
						(strings.Contains(phrase, " ") && matchTopicAlias(doc.entry.settledLow, phrase)) {
						cand.docSet[i] = true
						break
					}
				}
			}
		}
		cand.docIndices = sortedDocIndices(cand.docSet)
		cand.uniqueCount = countUniqueThreads(docs, cand.docSet)
	}
	return accepted
}

func containsCyrillicRune(s string) bool {
	for _, r := range s {
		if unicode.In(r, unicode.Cyrillic) {
			return true
		}
	}
	return false
}

func mergeCrossLingualTopicCandidates(docs []topicDoc, cands []*topicCandidate, indexDir string, vec *sidecarHandle) []*topicCandidate {
	wantedKeys := make(map[string]bool, len(cands)*6)
	for _, c := range cands {
		for idx := range c.docSet {
			wantedKeys[docs[idx].entry.key] = true
		}
	}
	var sessionVecs map[string][]float32
	if vec != nil {
		sessionVecs = vec.sessionMeanVectors(indexDir, wantedKeys)
	} else {
		sessionVecs = loadDJV2SessionMeanVectors(indexDir, wantedKeys)
	}
	if len(sessionVecs) < 2 {
		return cands
	}

	centroids := make([][]float32, len(cands))
	isCyr := make([]bool, len(cands))
	validCount := 0
	dim := 0
	for i, c := range cands {
		isCyr[i] = containsCyrillicRune(c.title)
		centroids[i] = computeCandidateCentroid(docs, c, sessionVecs)
		if len(centroids[i]) > 0 {
			if dim == 0 {
				dim = len(centroids[i])
			}
			if len(centroids[i]) == dim {
				validCount++
			} else {
				centroids[i] = nil
			}
		}
	}
	if validCount < 2 || dim == 0 {
		return cands
	}

	// Mean-center centroids across active candidates to remove the shared
	// omni-small-retrieval anisotropic cone so unrelated multi-doc topics cannot
	// exceed 0.84 and chain-merge.
	var centered [][]float32
	if validCount >= 3 {
		mean := make([]float64, dim)
		for _, v := range centroids {
			if v == nil {
				continue
			}
			for d, x := range v {
				mean[d] += float64(x)
			}
		}
		invM := 1.0 / float64(validCount)
		for d := range mean {
			mean[d] *= invM
		}
		centered = make([][]float32, len(cands))
		for i, v := range centroids {
			if v == nil {
				continue
			}
			var normSq float64
			diff := make([]float64, dim)
			for d, x := range v {
				dv := float64(x) - mean[d]
				diff[d] = dv
				normSq += dv * dv
			}
			if normSq > 1e-12 {
				inv := 1.0 / math.Sqrt(normSq)
				cv := make([]float32, dim)
				for d, dv := range diff {
					cv[d] = float32(dv * inv)
				}
				centered[i] = cv
			}
		}
	}

	pairOK := func(i, j int) (float64, bool) {
		if centroids[i] == nil || centroids[j] == nil || isCyr[i] == isCyr[j] {
			return 0, false
		}
		rawCos := embed.Cosine(centroids[i], centroids[j])
		if rawCos < crossLingualTopicCosine {
			return 0, false
		}
		na, nb := max(1, len(cands[i].docSet)), max(1, len(cands[j].docSet))
		if max(na, nb) > 4*min(na, nb) && rawCos < 0.90 {
			return 0, false
		}
		if centered != nil && centered[i] != nil && centered[j] != nil {
			if embed.Cosine(centered[i], centered[j]) < 0.55 {
				return 0, false
			}
		}
		return rawCos, true
	}

	// Find mutual best cross-script partners without in-loop centroid mutation.
	bestPartner := make([]int, len(cands))
	for i := range bestPartner {
		bestPartner[i] = -1
		bestCos := -1.0
		for j := range cands {
			if i == j {
				continue
			}
			if cos, ok := pairOK(i, j); ok && cos > bestCos {
				bestCos = cos
				bestPartner[i] = j
			}
		}
	}

	absorbed := make([]bool, len(cands))
	out := make([]*topicCandidate, 0, len(cands))
	for i := range cands {
		if absorbed[i] {
			continue
		}
		j := bestPartner[i]
		if j > i && !absorbed[j] && bestPartner[j] == i {
			absorbed[j] = true
			dst := cands[i]
			other := cands[j]
			for idx := range other.docSet {
				dst.docSet[idx] = true
			}
			if other.title != "" && other.title != dst.title {
				if !slices.Contains(dst.mergedTitles, other.title) {
					dst.mergedTitles = append(dst.mergedTitles, other.title)
				}
				if !slices.Contains(dst.extraTerms, other.title) {
					dst.extraTerms = append(dst.extraTerms, other.title)
				}
			}
			for _, et := range other.extraTerms {
				if et != dst.title && !slices.Contains(dst.extraTerms, et) {
					dst.extraTerms = append(dst.extraTerms, et)
				}
			}
			dst.uniqueCount = countUniqueThreads(docs, dst.docSet)
		}
		out = append(out, cands[i])
	}
	return out
}

func computeCandidateCentroid(docs []topicDoc, cand *topicCandidate, sessionVecs map[string][]float32) []float32 {
	if len(cand.docSet) == 0 {
		return nil
	}
	indices := sortedDocIndices(cand.docSet)
	seenThreads := make(map[int]bool, len(indices))
	var sum []float64
	embeddedThreads := 0
	for _, idx := range indices {
		doc := docs[idx]
		if seenThreads[doc.threadID] {
			continue
		}
		vec, ok := sessionVecs[doc.entry.key]
		if !ok || len(vec) == 0 {
			continue
		}
		seenThreads[doc.threadID] = true
		if sum == nil {
			sum = make([]float64, len(vec))
		} else if len(vec) != len(sum) {
			continue
		}
		for d, v := range vec {
			sum[d] += float64(v)
		}
		embeddedThreads++
	}
	if embeddedThreads < 2 || len(sum) == 0 {
		return nil
	}
	var normSq float64
	for _, v := range sum {
		normSq += v * v
	}
	if normSq <= 0 || math.IsNaN(normSq) || math.IsInf(normSq, 0) {
		return nil
	}
	inv := 1.0 / math.Sqrt(normSq)
	out := make([]float32, len(sum))
	for d, v := range sum {
		out[d] = float32(v * inv)
	}
	return out
}

func foldBigramKey(bg string) string {
	a, b, ok := strings.Cut(bg, " ")
	if !ok {
		return foldClusterToken(bg)
	}
	fa, fb := foldClusterToken(a), foldClusterToken(b)
	if fa == a && fb == b {
		return bg
	}
	return fa + " " + fb
}

func pickBestSurface(freq map[string]int, fallback string) string {
	best := fallback
	bestCount := -1
	for k, c := range freq {
		if c > bestCount || (c == bestCount && strings.Compare(k, best) < 0) {
			best = k
			bestCount = c
		}
	}
	return best
}

func overlapCoeff(a, b map[int]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	small, large := a, b
	if len(a) > len(b) {
		small, large = b, a
	}
	inter := 0
	for k := range small {
		if large[k] {
			inter++
		}
	}
	return float64(inter) / float64(len(small))
}

func subsumedByCurated(slug string, docSet map[int]bool, curated []*topicCandidate) bool {
	if len(docSet) == 0 {
		return false
	}
	for _, c := range curated {
		if c.slug == slug || (c.curated != nil && slices.Contains(c.curated.aliases, slug)) {
			return true
		}
		if len(c.docSet) == 0 {
			continue
		}
		inter := intersectionCount(c.docSet, docSet)
		if float64(inter)/float64(len(docSet)) >= 0.80 {
			return true
		}
	}
	return false
}

func subsumedByAny(slug string, docSet map[int]bool, parents []*topicCandidate) bool {
	if len(docSet) == 0 {
		return false
	}
	for _, p := range parents {
		if p.slug == slug {
			return true
		}
		if len(p.docSet) == 0 {
			continue
		}
		inter := intersectionCount(p.docSet, docSet)
		if float64(inter)/float64(len(docSet)) >= 0.80 {
			return true
		}
	}
	return false
}

func intersectionCount(a, b map[int]bool) int {
	if len(a) > len(b) {
		a, b = b, a
	}
	n := 0
	for k := range a {
		if b[k] {
			n++
		}
	}
	return n
}

func countUniqueThreads(docs []topicDoc, set map[int]bool) int {
	seen := make(map[int]bool, len(set))
	for idx := range set {
		seen[docs[idx].threadID] = true
	}
	return len(seen)
}

func sortedDocIndices(set map[int]bool) []int {
	out := make([]int, 0, len(set))
	for idx := range set {
		out = append(out, idx)
	}
	slices.Sort(out)
	return out
}

func buildEntityTagIndex(docs []topicDoc) map[string]map[int]bool {
	index := make(map[string]map[int]bool, 64)
	add := func(tag string, idx int) {
		s := index[tag]
		if s == nil {
			s = make(map[int]bool, 4)
			index[tag] = s
		}
		s[idx] = true
	}
	for i, doc := range docs {
		if doc.isWebChat {
			continue
		}
		for f := range doc.entry.facetSet {
			ns, val, ok := strings.Cut(f, ":")
			if !ok || val == "" {
				continue
			}
			if ns == "repo" && !isBlockedEmergentRepo(val) {
				add(f, i)
			} else if ns == "host" {
				add(f, i)
			}
		}
		for _, stem := range doc.dirStems {
			if !isBlockedEmergentRepo(stem) && !genericSubDirStems[stem] {
				add("dir:"+stem, i)
			}
		}
	}
	return index
}

func topicMajorityCLI(docs []topicDoc, cand *topicCandidate) bool {
	if cand.domain != "research" {
		return true
	}
	if len(cand.docSet) == 0 {
		return false
	}
	cliCount := 0
	for idx := range cand.docSet {
		if idx >= 0 && idx < len(docs) && !docs[idx].isWebChat {
			cliCount++
		}
	}
	return float64(cliCount)/float64(len(cand.docSet)) >= 0.40
}

// computeSubsumedTags applies hardened Sanderson & Croft (1999) + Schmitz (2006)
// subsumption over entity tags ONLY (repo:*, host:*, dir:* — never lang:*/kind:*):
//
//	support(X ∩ y) >= 3 (or >= 2 for host:*) && P(X | y) >= 0.80 && |E_X| > |E_y|
//
// followed by transitive reduction so only tightest direct child tags remain.
func computeSubsumedTags(docs []topicDoc, topic *topicCandidate, entityIndex map[string]map[int]bool) []string {
	if len(topic.docSet) == 0 || len(entityIndex) == 0 || !topicMajorityCLI(docs, topic) {
		return []string{}
	}
	type subCand struct {
		tag     string
		docs    map[int]bool
		support int
	}
	var cands []subCand
	for tag, tagDocs := range entityIndex {
		if len(tagDocs) >= len(topic.docSet) {
			continue
		}
		ns, val, _ := strings.Cut(tag, ":")
		if (ns == "repo" || ns == "dir") && val == topic.slug {
			continue
		}
		minSup := 3
		if ns == "host" {
			minSup = 2
		}
		if len(tagDocs) < minSup {
			continue
		}
		inter := intersectionCount(topic.docSet, tagDocs)
		if inter < minSup {
			continue
		}
		if float64(inter)/float64(len(tagDocs)) < 0.80 {
			continue
		}
		cands = append(cands, subCand{tag: tag, docs: tagDocs, support: inter})
	}
	if len(cands) == 0 {
		return []string{}
	}

	// Transitive reduction: drop child y2 if another child y1 of this topic
	// strictly subsumes y2 (|y1| > |y2| and P(y1 | y2) >= 0.80).
	reduced := make([]subCand, 0, len(cands))
	for i, c := range cands {
		redundant := false
		for j, other := range cands {
			if i == j || len(other.docs) <= len(c.docs) {
				continue
			}
			inter := intersectionCount(other.docs, c.docs)
			if float64(inter)/float64(len(c.docs)) >= 0.80 {
				redundant = true
				break
			}
		}
		if !redundant {
			reduced = append(reduced, c)
		}
	}

	slices.SortFunc(reduced, func(a, b subCand) int {
		if c := cmp.Compare(b.support, a.support); c != 0 {
			return c
		}
		return strings.Compare(a.tag, b.tag)
	})
	if len(reduced) > topicMaxSubsumedTags {
		reduced = reduced[:topicMaxSubsumedTags]
	}
	out := make([]string, 0, len(reduced))
	for _, r := range reduced {
		out = append(out, r.tag)
	}
	return out
}

// computeClassTFIDF runs Grootendorst's class-based TF-IDF across all topics
// to extract top discriminating signature terms per topic.
func computeClassTFIDF(docs []topicDoc, cands []*topicCandidate) [][]string {
	out := make([][]string, len(cands))
	if len(cands) == 0 {
		return out
	}
	classTF := make([]map[string]float64, len(cands))
	globalFreq := make(map[string]float64, 512)
	totalMass := 0.0
	nonEmptyClasses := 0

	for i, c := range cands {
		if len(c.docIndices) == 0 {
			out[i] = []string{}
			continue
		}
		nonEmptyClasses++
		tf := make(map[string]float64, 32)
		seenThreads := make(map[int]bool, min(c.uniqueCount, 64))
		for _, dIdx := range c.docIndices {
			doc := &docs[dIdx]
			if seenThreads[doc.threadID] {
				continue
			}
			seenThreads[doc.threadID] = true
			ensureDocTokens(doc)
			for _, tok := range doc.titleTokens {
				tf[tok] += 2.0
			}
			for _, tok := range doc.settledTokens {
				tf[tok] += 1.0
			}
			for _, bg := range doc.titleBigrams {
				tf[bg] += 2.0
			}
			// Cap class sampling to the 64 newest unique threads so O(N) stays sub-millisecond.
			if len(seenThreads) >= 64 {
				break
			}
		}
		for term, val := range tf {
			globalFreq[term] += val
			totalMass += val
		}
		classTF[i] = tf
	}
	if nonEmptyClasses == 0 {
		return out
	}
	avgMass := max(1.0, totalMass/float64(nonEmptyClasses))

	type scored struct {
		term  string
		score float64
	}
	for i, c := range cands {
		tf := classTF[i]
		if len(tf) == 0 {
			out[i] = []string{}
			continue
		}
		slugLow := strings.ToLower(c.slug)
		titleLow := strings.ToLower(c.title)
		scoredList := make([]scored, 0, len(tf))
		for term, val := range tf {
			if term == slugLow || term == titleLow || termContainsSecretOrRedacted(term) {
				continue
			}
			gf := max(1.0, globalFreq[term])
			w := (1.0 + math.Log(val)) * math.Log(1.0+avgMass/gf)
			if strings.Contains(term, " ") {
				w *= 1.15
			}
			scoredList = append(scoredList, scored{term: term, score: w})
		}
		slices.SortFunc(scoredList, func(a, b scored) int {
			if cmpVal := cmp.Compare(b.score, a.score); cmpVal != 0 {
				return cmpVal
			}
			return strings.Compare(a.term, b.term)
		})
		picked := make([]string, 0, topicMaxSignatureTerms)
		for _, et := range c.extraTerms {
			if len(picked) >= topicMaxSignatureTerms {
				break
			}
			cleanET := safeLine(et)
			if cleanET != "" && !termContainsSecretOrRedacted(strings.ToLower(cleanET)) {
				picked = append(picked, cleanET)
			}
		}
		for _, sc := range scoredList {
			if len(picked) >= topicMaxSignatureTerms {
				break
			}
			cleanTerm := safeLine(sc.term)
			if cleanTerm != "" && !termContainsSecretOrRedacted(strings.ToLower(cleanTerm)) && !slices.Contains(picked, cleanTerm) {
				picked = append(picked, cleanTerm)
			}
		}
		out[i] = picked
	}
	return out
}

func materializeTopicSummary(
	docs []topicDoc,
	cand *topicCandidate,
	globalBins [topicSparkBins]int,
	totalVisible int,
	sigTerms []string,
	subsumed []string,
	docTopicCount []int,
	usedSummaries map[string]bool,
	usedConclusions map[string]bool,
	now time.Time,
) TopicSummary {
	bins := make([]int, topicSparkBins)
	repoCounts := make(map[string]int, 4)
	hostCounts := make(map[string]int, 4)
	harnessCounts := make(map[string]int, 4)
	fileCounts := make(map[string]int, 8)
	rawCmds := make([]string, 0, 8)

	cutoff7d := now.AddDate(0, 0, -7)
	cutoff30d := now.AddDate(0, 0, -30)
	recent7d := 0
	recent30d := 0
	var lastActive time.Time

	seenThreads := make(map[int]bool, cand.uniqueCount)
	hawkes := 0.0
	var driftEntries []*catalogEntry
	allowCLIMeta := topicMajorityCLI(docs, cand)

	// docs is ordered newest-first (inherited from entries).
	for _, dIdx := range cand.docIndices {
		doc := docs[dIdx]
		ent := doc.entry
		ts := ent.meta.Updated
		if ts.After(lastActive) {
			lastActive = ts
		}
		if !ts.IsZero() {
			if !ts.Before(cutoff7d) {
				recent7d++
			}
			if !ts.Before(cutoff30d) {
				recent30d++
			}
		}
		if doc.weekBin >= 0 {
			bins[doc.weekBin]++
		}
		if !seenThreads[doc.threadID] {
			seenThreads[doc.threadID] = true
			if !ts.IsZero() {
				dtDays := max(0.0, now.Sub(ts).Hours()/24.0)
				hawkes += math.Exp(-dtDays / 14.0)
			}
		}

		isDrift := cand.curated != nil && isCuratedDriftEpisode(ent, *cand.curated)
		if isDrift {
			driftEntries = append(driftEntries, ent)
		}

		if ent.meta.Harness != "" {
			harnessCounts[ent.meta.Harness]++
		}
		if allowCLIMeta || doc.isWebChat {
			for f := range ent.facetSet {
				ns, val, ok := strings.Cut(f, ":")
				if !ok || val == "" {
					continue
				}
				if ns == "repo" && !isBlockedEmergentRepo(val) {
					repoCounts[val]++
				} else if ns == "host" {
					hostCounts[val]++
				}
			}
			for _, p := range ent.touchedSafe {
				if sp := shortTouchedPath(p); sp != "" {
					fileCounts[sp]++
				}
			}
			if len(rawCmds) < 24 && len(ent.commands) > 0 {
				for _, cmd := range ent.commands {
					rawCmds = append(rawCmds, cmd)
					if len(rawCmds) >= 24 {
						break
					}
				}
			}
		}
	}

	summary, latestConclusion := pickTopicExemplars(docs, cand, sigTerms, docTopicCount, usedSummaries, usedConclusions, now)

	burstLevel := kleinbergBurstLevel(bins, globalBins, len(cand.docIndices), totalVisible)
	driftCount := len(driftEntries)
	uniqThreads := len(seenThreads)

	activityScore := hawkes +
		2.5*float64(burstLevel) +
		0.6*math.Log1p(float64(driftCount)) +
		0.8*math.Log1p(float64(uniqThreads))
	activityScore = math.Round(activityScore*10.0) / 10.0

	curatedUpdated := ""
	board := ""
	if cand.curated != nil {
		curatedUpdated = cand.curated.updatedStr
		board = cand.curated.board
	}

	var driftEps []DriftEpisode
	if driftCount > 0 {
		shown := min(driftCount, topicMaxDriftSummaries)
		driftEps = make([]DriftEpisode, 0, shown)
		for _, e := range driftEntries[:shown] {
			driftEps = append(driftEps, DriftEpisode{
				ID:      safeSessionID(e.meta.ID),
				ShortID: e.shortID,
				Harness: e.meta.Harness,
				Title:   e.title,
				Updated: formatRFC3339(e.meta.Updated),
			})
		}
	}

	if sigTerms == nil {
		sigTerms = []string{}
	}
	if subsumed == nil {
		subsumed = []string{}
	}

	return TopicSummary{
		Slug:             cand.slug,
		Title:            safeLine(cand.title),
		Kind:             cand.kind,
		Domain:           safeLine(cand.domain),
		Board:            board,
		Query:            "+topic:" + cand.slug,
		Summary:          safeLine(summary),
		LatestConclusion: safeLine(latestConclusion),
		EpisodeCount:     len(cand.docIndices),
		UniqueThreads:    uniqThreads,
		Recent7d:         recent7d,
		Recent30d:        recent30d,
		DriftCount:       driftCount,
		CuratedUpdated:   curatedUpdated,
		LastActive:       formatRFC3339(lastActive),
		RelativeTime:     formatRelativeTime(lastActive, now),
		BurstLevel:       burstLevel,
		ActivityScore:    activityScore,
		Bins:             bins,
		Repos:            topMapKeys(repoCounts, 5),
		Hosts:            topMapKeys(hostCounts, 5),
		Harnesses:        topMapKeys(harnessCounts, 5),
		SubsumedTags:     subsumed,
		SignatureTerms:   sigTerms,
		TopFiles:         topMapKeys(fileCounts, topicMaxTopFiles),
		TopCommands:      rankDisplayCommands(rawCmds, nil, nil, topicMaxTopCommands),
		DriftEpisodes:    driftEps,
	}
}

func pickTopicExemplars(
	docs []topicDoc,
	cand *topicCandidate,
	sigTerms []string,
	docTopicCount []int,
	usedSummaries map[string]bool,
	usedConclusions map[string]bool,
	now time.Time,
) (summary, latestConclusion string) {
	titleLow := strings.ToLower(strings.TrimSpace(cand.title))
	slugLow := strings.ToLower(strings.TrimSpace(cand.slug))
	hasWebDocs := false
	for _, dIdx := range cand.docIndices {
		if docs[dIdx].isWebChat {
			hasWebDocs = true
			break
		}
	}

	matchesTopicText := func(text string) bool {
		if slugLow != "" && containsFoldFast(text, slugLow) {
			return true
		}
		if titleLow != "" && titleLow != slugLow && containsFoldFast(text, titleLow) {
			return true
		}
		for _, mt := range cand.mergedTitles {
			if mt != "" && containsFoldFast(text, strings.ToLower(mt)) {
				return true
			}
		}
		return false
	}
	matchesSigTerm := func(text string) bool {
		for _, st := range sigTerms {
			if len(st) >= 3 && containsFoldFast(text, strings.ToLower(st)) {
				return true
			}
		}
		return false
	}

	type exemplarCand struct {
		text    string
		norm    string
		score   float64
		isDrift bool
	}
	var cands []exemplarCand
	var bestTitle string
	bestTitleScore := -1e9
	seenThreads := make(map[int]bool, min(len(cand.docIndices), 64))

	for _, dIdx := range cand.docIndices {
		doc := docs[dIdx]
		if doc.isBoilerplate || seenThreads[doc.threadID] {
			continue
		}
		seenThreads[doc.threadID] = true
		ent := doc.entry

		// Do not let cross-attached CLI marathons supply research topic exemplars
		// when real web research threads exist.
		domainMismatch := cand.domain == "research" && hasWebDocs && !doc.isWebChat

		ageDays := 0.0
		if !ent.meta.Updated.IsZero() && now.After(ent.meta.Updated) {
			ageDays = now.Sub(ent.meta.Updated).Hours() / 24.0
		}
		recency := 2.5 * math.Exp(-ageDays/21.0)

		repTitle := doc.cleanTitle
		if repTitle == "" {
			repTitle = stripRepeatedBranchPrefix(ent.title)
		}
		if repTitle != "" && !isWeakTitle(repTitle) && !domainMismatch {
			tNorm := normalizeHeadlineCompare(repTitle)
			tScore := recency
			if matchesTopicText(repTitle) {
				tScore += 5.0
			}
			if usedSummaries[tNorm] {
				tScore -= 12.0
			}
			if tScore > bestTitleScore {
				bestTitleScore = tScore
				bestTitle = repTitle
			}
		}

		if domainMismatch || strings.TrimSpace(ent.meta.Settled) == "" {
			if len(seenThreads) >= 64 {
				break
			}
			continue
		}
		concl := extractConclusion(ent.meta.Settled, nil, "")
		if concl == "" {
			if len(seenThreads) >= 64 {
				break
			}
			continue
		}
		norm := normalizeHeadlineCompare(concl)
		if norm == "" {
			continue
		}

		sc := recency
		textMatches := matchesTopicText(concl) || matchesTopicText(doc.cleanTitleLow)
		if textMatches {
			sc += 6.0
		} else if matchesSigTerm(concl) || matchesSigTerm(doc.cleanTitleLow) {
			sc += 3.5
		}
		if ent.primaryRepo == cand.slug ||
			(cand.domain == "code" && slices.Contains(doc.dirStems, cand.slug) && len(doc.dirStems) <= 2) ||
			(cand.domain == "infra" && ent.facetSet["host:"+cand.slug]) {
			sc += 5.0
		}
		if (cand.domain == "research") == doc.isWebChat {
			sc += 3.0
		}
		if dIdx < len(docTopicCount) && docTopicCount[dIdx] >= 4 && !matchesTopicText(concl) {
			sc -= 9.0
		}
		isDrift := cand.curated != nil && isCuratedDriftEpisode(ent, *cand.curated)
		if isDrift {
			sc += 1.5
		}
		cands = append(cands, exemplarCand{text: concl, norm: norm, score: sc, isDrift: isDrift})
		if len(seenThreads) >= 64 {
			break
		}
	}

	pickBest := func(used map[string]bool) (string, string) {
		bestIdx := -1
		bestVal := -1e9
		for i, ec := range cands {
			val := ec.score
			if used[ec.norm] {
				val -= 20.0
			}
			if val > bestVal {
				bestVal = val
				bestIdx = i
			}
		}
		if bestIdx < 0 {
			return "", ""
		}
		// Never reuse an already-claimed conclusion from another topic when its
		// penalized score is negative and doesn't explicitly name this topic.
		if used[cands[bestIdx].norm] && !matchesTopicText(cands[bestIdx].text) {
			return "", ""
		}
		return cands[bestIdx].text, cands[bestIdx].norm
	}

	bestConcl, bestConclNorm := pickBest(usedConclusions)
	if bestConclNorm != "" {
		usedConclusions[bestConclNorm] = true
		latestConclusion = bestConcl
	}

	if cand.curated != nil {
		if s := safeLine(cand.curated.c1Summary); s != "" {
			summary = clipRunesCleanCode(s, 180)
			if norm := normalizeHeadlineCompare(summary); norm != "" {
				usedSummaries[norm] = true
			}
			return summary, latestConclusion
		}
	}

	bestSum, bestSumNorm := pickBest(usedSummaries)
	if bestSum != "" {
		summary = bestSum
		usedSummaries[bestSumNorm] = true
		if latestConclusion == "" {
			latestConclusion = bestSum
		}
		return summary, latestConclusion
	}
	if bestTitle != "" {
		summary = clipRunesCleanCode(safeLine(bestTitle), 180)
		if norm := normalizeHeadlineCompare(summary); norm != "" {
			usedSummaries[norm] = true
		}
	}
	return summary, latestConclusion
}

// kleinbergBurstLevel runs Kleinberg's (KDD 2002) 3-state discrete binomial
// burst automaton over B=12 weekly bins via Viterbi DP (O(12 * 3^2)) and
// returns max(state[10], state[11]) in {0=dormant, 1=steady, 2=burst}.
func kleinbergBurstLevel(bins []int, globalBins [topicSparkBins]int, topicCount, totalVisible int) int {
	if len(bins) != topicSparkBins || topicCount == 0 || totalVisible == 0 {
		return 0
	}
	if bins[topicSparkBins-1] == 0 && bins[topicSparkBins-2] == 0 {
		return 0
	}
	baseRate := float64(topicCount) / float64(totalVisible)
	p0 := min(max(baseRate, 0.002), 0.20)
	p1 := min(2.5*p0, 0.60)
	p2 := min(6.0*p0, 0.90)
	probs := [3]float64{p0, p1, p2}
	upStepCost := math.Log(float64(topicSparkBins))

	var dp [topicSparkBins][3]float64
	var back [topicSparkBins][3]int

	for t := range topicSparkBins {
		r := bins[t]
		d := max(globalBins[t], r)
		for k := range 3 {
			em := binomialNegLogLik(r, d, probs[k])
			if t == 0 {
				dp[0][k] = float64(k)*upStepCost + em
				back[0][k] = 0
				continue
			}
			bestCost := math.Inf(1)
			bestPrev := 0
			for prev := range 3 {
				trans := 0.0
				if k > prev {
					trans = float64(k-prev) * upStepCost
				}
				cost := dp[t-1][prev] + trans + em
				if cost < bestCost {
					bestCost = cost
					bestPrev = prev
				}
			}
			dp[t][k] = bestCost
			back[t][k] = bestPrev
		}
	}

	var states [topicSparkBins]int
	bestFinal := 0
	for k := 1; k < 3; k++ {
		if dp[topicSparkBins-1][k] < dp[topicSparkBins-1][bestFinal] {
			bestFinal = k
		}
	}
	states[topicSparkBins-1] = bestFinal
	for t := topicSparkBins - 1; t > 0; t-- {
		states[t-1] = back[t][states[t]]
	}
	return max(states[topicSparkBins-2], states[topicSparkBins-1])
}

func binomialNegLogLik(r, d int, p float64) float64 {
	if d <= 0 {
		return 0
	}
	if r < 0 {
		r = 0
	}
	if r > d {
		r = d
	}
	p = min(max(p, 1e-6), 1.0-1e-6)
	lgD, _ := math.Lgamma(float64(d + 1))
	lgR, _ := math.Lgamma(float64(r + 1))
	lgDR, _ := math.Lgamma(float64(d - r + 1))
	logProb := (lgD - lgR - lgDR) + float64(r)*math.Log(p) + float64(d-r)*math.Log(1.0-p)
	return -logProb
}

func topicWeekBin(ts, now time.Time) int {
	if ts.IsZero() {
		return -1
	}
	ageDays := now.Sub(ts).Hours() / 24.0
	if ageDays < 0 {
		return topicSparkBins - 1
	}
	if ageDays >= float64(topicSparkBins*7) {
		return -1
	}
	weeksAgo := int(ageDays / 7.0)
	return min(max(topicSparkBins-1-weeksAgo, 0), topicSparkBins-1)
}

func cleanTitleForTopics(raw string) (string, []string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	var hints []string
	modified := false
	if strings.Contains(s, "site:") || strings.Contains(s, "SITE:") {
		for _, m := range siteOpRE.FindAllStringSubmatch(s, -1) {
			if len(m) >= 2 && strings.Contains(strings.ToLower(m[1]), "haidut") {
				hints = append(hints, "haidut")
			}
		}
		s = siteOpRE.ReplaceAllString(s, " ")
		modified = true
	}
	if len(s) >= 6 && (s[0] == '[' || s[0] == 'B' || s[0] == 'b' || strings.HasPrefix(s, "Ветвь") || strings.HasPrefix(s, "ветвь")) {
		next := branchPrefixRE.ReplaceAllString(s, "")
		if next != s {
			s = next
			modified = true
		}
	}
	if strings.IndexByte(s, '[') >= 0 {
		s = bracketDateRE.ReplaceAllString(s, " ")
		modified = true
	}
	if strings.Contains(s, "http") {
		s = urlStripRE.ReplaceAllString(s, " ")
		modified = true
	}
	if modified {
		s = strings.TrimSpace(s)
	}

	// 60-rune truncation guard: drop severed final word immediately before "…".
	if trimmed, ok := strings.CutSuffix(s, "…"); ok {
		if r, _ := utf8.DecodeLastRuneInString(trimmed); r != utf8.RuneError && isAlphaNumRune(r) {
			if idx := strings.LastIndexFunc(trimmed, unicode.IsSpace); idx > 0 {
				trimmed = trimmed[:idx]
			} else {
				trimmed = ""
			}
		}
		s = strings.TrimSpace(trimmed)
		modified = true
	}
	if !modified && !strings.Contains(s, "  ") && !strings.ContainsAny(s, "\t\n\r") {
		return s, hints
	}
	return strings.Join(strings.Fields(s), " "), hints
}

func normalizeThreadKey(cleanedLow, fallbackKey string) string {
	s := strings.Trim(cleanedLow, `"'.,;!?()[]{}:«»-–— `)
	if s == "" {
		return fallbackKey
	}
	return s
}

func isTopicSeedBoilerplate(ent *catalogEntry, cleanedLow string) bool {
	if cleanedLow == "" && ent.titleLow == "" {
		return true
	}
	check := func(s string) bool {
		if s == "" {
			return false
		}
		if strings.HasPrefix(s, "session in ") {
			return true
		}
		if strings.Contains(s, "coding-agent") && strings.Contains(s, "digest") {
			return true
		}
		for _, sub := range topicBoilerplateSubstrings {
			if strings.Contains(s, sub) {
				return true
			}
		}
		return false
	}
	if check(cleanedLow) {
		return true
	}
	if ent.titleLow != cleanedLow && check(ent.titleLow) {
		return true
	}
	return ent.rawTitleLow != ent.titleLow && check(ent.rawTitleLow)
}

func isBlockedEmergentRepo(slug string) bool {
	s := strings.ToLower(strings.TrimSpace(slug))
	if s == "" || len(s) > 36 || blockedEmergentRepos[s] {
		return true
	}
	return hexSlugRE.MatchString(s) || homeFlattenedRE.MatchString(s) || strings.HasPrefix(s, "run-user-") || strings.HasPrefix(s, "artifact-")
}

// extractWorkstreamDirStems decomposes mega-buckets (/tmp/ai, Projects/beanp,
// ~/.dsh, /home/<user>) by extracting the first non-generic touched directory stem.
func extractWorkstreamDirStems(touchedLow []string) []string {
	seen := make(map[string]bool, 4)
	var out []string
	add := func(raw string) {
		s := canonicalRepoAlias(cleanSlug(raw))
		if s == "" || len(s) < 2 || genericSubDirStems[s] || isBlockedEmergentRepo(s) || langFromPath(raw) != "" {
			return
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, p := range touchedLow {
		parts := strings.Split(strings.Trim(p, "/"), "/")
		if len(parts) < 2 {
			continue
		}
		// Only inspect directory segments (exclude the leaf filename).
		dirs := parts[:len(parts)-1]
		for i, seg := range dirs {
			if seg == ".dsh" {
				add("dsh")
				continue
			}
			if (seg == "ai" && i > 0 && dirs[i-1] == "tmp") || seg == "beanp" {
				for j := i + 1; j < len(dirs); j++ {
					cand := strings.TrimPrefix(dirs[j], ".")
					slug := cleanSlug(cand)
					if slug == "" || genericSubDirStems[slug] || isBlockedEmergentRepo(slug) {
						continue
					}
					add(cand)
					break
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// tokenizeTopicText slices already-lowercased text into bilingual tokens
// without per-token string allocations.
func tokenizeTopicText(low string) []string {
	if low == "" {
		return nil
	}
	if strings.Contains(low, "[redacted") {
		low = redactedMarkerRE.ReplaceAllString(low, " ")
	}
	var out []string
	start := -1
	emit := func(end int) {
		if start < 0 {
			return
		}
		raw := low[start:end]
		start = -1
		tok := strings.Trim(raw, "+#-")
		if tok == "c" && (strings.HasSuffix(raw, "++") || strings.HasSuffix(raw, "#")) {
			tok = raw
		}
		if tok == "" || isPureDigits(tok) || topicStopWords[tok] || isLikelySecretOrHashToken(tok) {
			return
		}
		if utf8.RuneCountInString(tok) < 3 && !shortTechWhitelist[tok] {
			return
		}
		out = append(out, tok)
	}
	for i, r := range low {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '+' || r == '#' {
			if start < 0 {
				start = i
			}
		} else {
			emit(i)
		}
	}
	emit(len(low))
	return out
}

func termContainsSecretOrRedacted(term string) bool {
	if term == "" {
		return false
	}
	if strings.Contains(term, "[redacted") || strings.Contains(term, "redacted") {
		return true
	}
	for w := range strings.FieldsSeq(term) {
		if isLikelySecretOrHashToken(w) {
			return true
		}
	}
	return false
}

func isLikelySecretOrHashToken(tok string) bool {
	if tok == "" || shortTechWhitelist[tok] {
		return false
	}
	if tok == "redacted" || strings.Contains(tok, "[redacted") {
		return true
	}
	n := 0
	letters := 0
	digits := 0
	hexChars := 0
	transitions := 0
	prevKind := 0 // 1=letter, 2=digit
	for _, r := range tok {
		n++
		if unicode.IsDigit(r) {
			digits++
			hexChars++
			if prevKind == 1 {
				transitions++
			}
			prevKind = 2
		} else if unicode.IsLetter(r) {
			letters++
			if (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
				hexChars++
			}
			if prevKind == 2 {
				transitions++
			}
			prevKind = 1
		}
	}
	// Pure hex hashes/UUID chunks (>= 8 chars with digits+hex, or >= 16 hex chars).
	if n >= 8 && hexChars == n && ((digits > 0 && letters > 0) || n >= 16) {
		return true
	}
	// Mixed letters+digits >= 8 chars: reject passwords / random tokens while keeping
	// natural tech names like windows7, windows11, ubuntu24, python312, sha256.
	if n >= 8 && digits > 0 && letters > 0 {
		if transitions >= 2 || digits >= 4 {
			return true
		}
		if n >= 12 && tokenShannonEntropy(tok) >= 3.5 {
			return true
		}
	}
	return false
}

func tokenShannonEntropy(s string) float64 {
	var counts [128]int
	total := 0
	for i := range len(s) {
		b := s[i]
		if b < 128 {
			counts[b]++
			total++
		}
	}
	if total == 0 {
		return 0
	}
	inv := 1.0 / float64(total)
	ent := 0.0
	for _, c := range counts {
		if c > 0 {
			p := float64(c) * inv
			ent -= p * math.Log2(p)
		}
	}
	return ent
}

func extractTokenBigrams(toks []string) []string {
	if len(toks) < 2 {
		return nil
	}
	out := make([]string, 0, len(toks)-1)
	for i := range len(toks) - 1 {
		a, b := toks[i], toks[i+1]
		if a == b {
			continue
		}
		bg := a + " " + b
		if !slices.Contains(out, bg) {
			out = append(out, bg)
		}
	}
	return out
}

// russianInflectionSuffixes are ordered strictly longest-first (in runes) for
// Porter/Snowball-style Russian inflectional stemming inside the RV region.
var russianInflectionSuffixes = [][]rune{
	[]rune("остью"),
	[]rune("иями"), []rune("ость"), []rune("ости"),
	[]rune("ами"), []rune("ями"), []rune("ого"), []rune("его"),
	[]rune("ому"), []rune("ему"), []rune("ыми"), []rune("ими"),
	[]rune("иям"), []rune("иях"), []rune("ием"), []rune("ией"),
	[]rune("иев"), []rune("ете"), []rune("ите"), []rune("ешь"), []rune("ишь"),
	[]rune("ах"), []rune("ях"), []rune("ов"), []rune("ев"), []rune("ей"),
	[]rune("ам"), []rune("ям"), []rune("ом"), []rune("ем"), []rune("ой"),
	[]rune("ую"), []rune("юю"), []rune("ия"), []rune("ии"), []rune("ие"),
	[]rune("ые"), []rune("ая"), []rune("яя"), []rune("ое"), []rune("ее"),
	[]rune("ий"), []rune("ый"), []rune("ым"), []rune("им"), []rune("ых"),
	[]rune("их"), []rune("ою"), []rune("ею"), []rune("ию"), []rune("ью"),
	[]rune("ья"), []rune("ье"), []rune("ть"), []rune("ти"), []rune("ла"),
	[]rune("ли"), []rune("ло"), []rune("ет"), []rune("ут"), []rune("ют"),
	[]rune("ит"), []rune("ат"), []rune("ят"),
	[]rune("а"), []rune("я"), []rune("о"), []rune("е"),
	[]rune("ы"), []rune("и"), []rune("у"), []rune("ю"),
	[]rune("ь"), []rune("й"),
}

func isRussianVowel(r rune) bool {
	switch r {
	case 'а', 'е', 'и', 'о', 'у', 'ы', 'э', 'ю', 'я':
		return true
	}
	return false
}

func hasRuneSuffix(rs, suf []rune) bool {
	if len(rs) < len(suf) {
		return false
	}
	off := len(rs) - len(suf)
	for i, r := range suf {
		if rs[off+i] != r {
			return false
		}
	}
	return true
}

// stemRussianWord applies a zero-dependency Porter/Snowball-style Russian
// suffix stemmer over the RV region (after the first Cyrillic vowel), keeping
// at least 3 Cyrillic runes in the stem.
func stemRussianWord(tok string) string {
	rs := []rune(tok)
	if len(rs) < 4 {
		return tok
	}
	for i, r := range rs {
		if r == 'ё' {
			rs[i] = 'е'
		}
	}
	rv := -1
	for i, r := range rs {
		if isRussianVowel(r) {
			rv = i + 1
			break
		}
	}
	if rv < 0 || rv >= len(rs) {
		return string(rs)
	}
	const minStem = 3

	// Step 1: strip reflexive -ся / -сь inside RV.
	if len(rs)-2 >= rv && len(rs)-2 >= minStem &&
		rs[len(rs)-2] == 'с' && (rs[len(rs)-1] == 'я' || rs[len(rs)-1] == 'ь') {
		rs = rs[:len(rs)-2]
	}

	// Step 2: strip longest matching adjectival/verb/noun inflectional ending in RV.
	for _, suf := range russianInflectionSuffixes {
		rem := len(rs) - len(suf)
		if rem >= rv && rem >= minStem && hasRuneSuffix(rs, suf) {
			// Guard infinitive -ть / -ти against noun stems ending in -т/-ть
			// (память/памяти/памятью -> памят, сеть/сети -> сет, нефть/нефти -> нефт).
			if len(suf) == 2 && suf[0] == 'т' {
				prev := rs[rem-1]
				if suf[1] == 'ь' && (!isRussianVowel(prev) || (prev == 'я' && len(rs) < 7)) {
					continue
				}
				if suf[1] == 'и' && prev != 'й' && prev != 'з' {
					continue
				}
			}
			rs = rs[:rem]
			break
		}
	}

	// Step 3: strip trailing -ость/-ости or soft sign / -и when remaining stem >= 3.
	if len(rs)-4 >= rv && len(rs)-4 >= minStem && hasRuneSuffix(rs, []rune("ость")) {
		rs = rs[:len(rs)-4]
	} else if len(rs)-1 >= rv && len(rs)-1 >= minStem && (rs[len(rs)-1] == 'и' || rs[len(rs)-1] == 'ь') {
		rs = rs[:len(rs)-1]
	}
	return string(rs)
}

var englishPluralExceptions = map[string]bool{
	"windows": true, "devops": true, "mlops": true, "aiops": true,
	"series": true, "species": true, "mars": true, "news": true,
	"linux": true, "macos": true, "bios": true, "cmos": true,
	"redis": true, "nginx": true, "emacs": true, "postgres": true,
	"kubernetes": true, "jenkins": true, "prometheus": true, "iptables": true,
	"systemd": true, "status": true, "focus": true, "virus": true,
	"bonus": true, "corpus": true, "campus": true, "nexus": true,
	"analysis": true, "thesis": true, "basis": true, "crisis": true,
	"axis": true, "paris": true, "physics": true, "maths": true,
	"economics": true, "electronics": true, "genetics": true, "ethics": true,
	"politics": true, "statistics": true, "dynamics": true, "analytics": true,
	"metrics": true, "graphics": true, "mechanics": true, "bioenergetics": true,
	"epigenetics": true, "probiotics": true, "antibiotics": true,
	"class": true, "glass": true, "grass": true, "pass": true, "mass": true,
	"loss": true, "boss": true, "less": true, "this": true, "thus": true,
	"plus": true, "bus": true, "gas": true, "yes": true, "its": true,
	"his": true, "was": true, "has": true, "does": true, "goes": true,
	"lens": true, "always": true, "sometimes": true, "perhaps": true,
	"towards": true, "across": true, "process": true, "access": true,
	"address": true, "express": true, "stress": true, "chess": true,
	"press": true, "canvas": true, "atlas": true, "alias": true,
	"bias": true, "chaos": true, "cosmos": true, "ethos": true,
	"logos": true, "pathos": true, "k8s": true, "aws": true, "dns": true,
	"tls": true, "css": true, "rss": true, "vps": true, "ios": true,
	"dos": true, "fps": true, "tts": true, "uds": true, "zfs": true, "nfs": true,
}

var englishIESKeepE = map[string]string{
	"movies":   "movie",
	"cookies":  "cookie",
	"calories": "calorie",
	"zombies":  "zombie",
	"caches":   "cache",
	"niches":   "niche",
	"aches":    "ache",
	"psyches":  "psyche",
}

func foldEnglishPlural(tok string) string {
	n := len(tok)
	if n < 4 || tok[n-1] != 's' || englishPluralExceptions[tok] {
		return tok
	}
	for i := range n {
		if tok[i] < 'a' || tok[i] > 'z' {
			return tok
		}
	}
	if mapped, ok := englishIESKeepE[tok]; ok {
		return mapped
	}
	if strings.HasSuffix(tok, "ss") || strings.HasSuffix(tok, "us") || strings.HasSuffix(tok, "is") ||
		strings.HasSuffix(tok, "ics") || strings.HasSuffix(tok, "ness") || strings.HasSuffix(tok, "less") ||
		strings.HasSuffix(tok, "ous") {
		return tok
	}
	if n >= 5 && strings.HasSuffix(tok, "ies") {
		prev := tok[n-4]
		if prev != 'a' && prev != 'e' && prev != 'i' && prev != 'o' && prev != 'u' {
			return tok[:n-3] + "y"
		}
	}
	if n >= 5 && (strings.HasSuffix(tok, "ches") || strings.HasSuffix(tok, "shes") ||
		strings.HasSuffix(tok, "xes") || strings.HasSuffix(tok, "zzes") || strings.HasSuffix(tok, "sses")) {
		return tok[:n-2]
	}
	return tok[:n-1]
}

func foldClusterToken(tok string) string {
	if mapped, ok := canonicalTokenFold[tok]; ok {
		return mapped
	}
	if containsCyrillicRune(tok) {
		return stemRussianWord(tok)
	}
	return foldEnglishPlural(tok)
}

func isPureDigits(s string) bool {
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return s != ""
}

// transliterateSlug produces a strictly ASCII, URL-safe, keyboard-typable slug
// matching ^[a-z0-9][a-z0-9._-]*$ from Latin or Russian Cyrillic input.
func transliterateSlug(s string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if tr, ok := cyrillicTranslit[r]; ok {
			if tr != "" {
				b.WriteString(tr)
				lastDash = false
			}
		} else if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '.' {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := cleanSlug(b.String())
	if slug == "" || !safeIDPattern.MatchString(slug) {
		return ""
	}
	return slug
}

func uniqueTopicSlug(base string, used map[string]bool) string {
	if base == "" {
		return ""
	}
	if !used[base] {
		return base
	}
	for n := 2; n < 100; n++ {
		cand := base + "-" + strconv.Itoa(n)
		if !used[cand] {
			return cand
		}
	}
	return ""
}

func topMapKeys(counts map[string]int, limit int) []string {
	if len(counts) == 0 || limit <= 0 {
		return []string{}
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if c := cmp.Compare(counts[b], counts[a]); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	if len(keys) > limit {
		keys = keys[:limit]
	}
	return keys
}
