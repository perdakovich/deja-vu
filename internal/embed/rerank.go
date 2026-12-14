package embed

import (
	"context"
	"math"
	"sort"
	"strings"
	"unicode"

	"github.com/vshulcz/deja-vu/internal/search"
)

// Rerank reorders the lexical hits by fusing their lexical strength with the
// Empirical-Bayes tail evidence of their cosine similarity to the query.
func Rerank(ctx context.Context, hits []search.Hit, query string, sidecar Sidecar, client *Client) ([]search.Hit, error) {
	if len(hits) == 0 || len(sidecar.Vectors) == 0 {
		return hits, nil
	}
	q, err := client.embedQueryFor(ctx, sidecar, query)
	if err != nil {
		return nil, err
	}
	return rerankWithQuery(hits, q, sidecar), nil
}

// RerankAndFuse reorders the lexical candidates with Rerank and, when the
// sidecar holds sessions above semanticFloor that the lexical pass missed,
// fuses both legs on one scale using a single query embedding.
//
// Reciprocal rank (1/(60+rank)) used to do the fusing (#4976). Rank throws
// away how far apart two candidates are, and on a store embedded only in part
// it collapsed: a session the vector leg could not see scored one leg's worth
// and fell below everything both legs saw, however much better its keywords
// were. The fusion below reads strengths, not ranks — the lexical strength as
// a share of the page's best, and the cosine as evidence above what this
// corpus's background says an unrelated passage scores.
//
// The supersession view is applied last, after every re-sort: a dense prior
// that cannot tell "5432" from "6433" must not lift a replaced fact back over
// its replacement.
func RerankAndFuse(ctx context.Context, dir string, hits []search.Hit, o search.Options, sidecar Sidecar, client *Client) ([]search.Hit, bool, error) {
	if len(hits) == 0 || len(sidecar.Vectors) == 0 {
		return hits, false, nil
	}
	if strongLexical(hits, o.Query) {
		// The same view the fused order gets, so whether the embedding call
		// was skipped never decides which of two conflicting facts leads.
		out := search.ViewAsOf(hits, o.Query, o.Clock())
		search.LiftNotesAboveTheirSource(out)
		return out, false, nil
	}
	q, err := client.embedQueryFor(ctx, sidecar, o.Query)
	if err != nil {
		return nil, false, err
	}
	var extra []search.Hit
	if dir != "" {
		semHits, _ := semanticHitsForQueryWithMode(dir, o, sidecar, q, false)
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
	fused := fuseHybrid(hits, extra, q, sidecar)
	fused = search.ViewAsOf(fused, o.Query, o.Clock())
	// Preserve #2803 note-over-source for every caller of RerankAndFuse.
	search.LiftNotesAboveTheirSource(fused)
	return fused, len(extra) > 0, nil
}

func rerankWithQuery(hits []search.Hit, q []float32, sidecar Sidecar) []search.Hit {
	return fuseHybrid(hits, nil, q, sidecar)
}

// Fusion constants. None is a ranking knob a user sets: each is fixed by the
// shape of the evidence it weighs.
const (
	// ebSample is how many vectors the per-query background is measured on.
	// A stride over the sidecar, so the sample is deterministic and spans the
	// whole store rather than its oldest corner.
	ebSample = 512
	// ebMinSample is the fewest vectors a background median and spread mean
	// anything over. Below it the median of two or three cosines is one of
	// the candidates themselves, so the geometric null stands in: unrelated
	// unit vectors are orthogonal.
	ebMinSample = 5
	// madToSigma turns a median absolute deviation into the standard deviation
	// it estimates under Gaussian noise.
	madToSigma = 1.4826
	// fallbackSigmaSlope and fallbackSigmaFloor give the corpus dispersion for
	// a sidecar that does not record one (DJV1): the spread of unrelated
	// cosines narrows as the background approaches 1, as it does on
	// anisotropic models whose every vector sits in one cone.
	fallbackSigmaSlope = 0.085
	fallbackSigmaFloor = 0.015
	// tailOnset and tailRamp place the evidence on the canonical extreme-value
	// scale under uninflated Empirical-Bayes SD units: evidence begins at
	// tau_N = sqrt(2*ln N_sessions) and reaches 1.0 at 1.5 * tau_N.
	tailOnset = 1.0
	tailRamp  = 0.5
	// evidenceCap bounds what one cosine can contribute: a passage far out
	// in the tail is evidence, not proof.
	evidenceCap = 1.5
	// ebPriorWeight is the Empirical-Bayes pseudo-count n0 in w = m / (m + n0).
	ebPriorWeight = 64
	// cohortSize is how many leading lexical hits a fresh, not-yet-embedded
	// session borrows its semantic evidence from.
	cohortSize = 5
	// fuseEpsilon is how close two fused scores are before the lexical order
	// decides between them.
	fuseEpsilon = 1e-9
)

// background is what an unrelated passage scores against this query on this
// store: the median cosine, the Empirical-Bayes dispersion around it, and the
// extreme-value threshold for a store of this size.
type background struct {
	med, sigma, tau float64
}

// corpusSigmaOf reads the corpus dispersion a sidecar records (DJV2/DJV3), or
// falls back to the slope rule when it records none or nothing usable.
func corpusSigmaOf(s Sidecar, med float64) float64 {
	if cs, ok := any(s).(interface{ CorpusSigma() float64 }); ok {
		if v := cs.CorpusSigma(); v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v
		}
	}
	return max(fallbackSigmaSlope*(1-med), fallbackSigmaFloor)
}

// queryBackground measures the background over a deterministic stride sample
// of unique passage vectors in the sidecar, calibrated with tau over sessions.
func queryBackground(q []float32, s Sidecar) background {
	var zeroHash [16]byte
	seenHash := make(map[[16]byte]struct{}, min(len(s.Vectors), 1024))
	uniqIdx := make([]int, 0, len(s.Vectors))
	seenKeys := make(map[string]struct{}, min(len(s.Vectors), 256))
	for i, v := range s.Vectors {
		seenKeys[v.Key] = struct{}{}
		if v.textHash != zeroHash {
			if _, dup := seenHash[v.textHash]; dup {
				continue
			}
			seenHash[v.textHash] = struct{}{}
		}
		uniqIdx = append(uniqIdx, i)
	}
	u := len(uniqIdx)
	var sample []float64
	if u >= ebMinSample {
		stride := max(1, u/ebSample)
		sample = make([]float64, 0, min(u, ebSample))
		for i := 0; i < u && len(sample) < ebSample; i += stride {
			sample = append(sample, Cosine(q, s.Vectors[uniqIdx[i]].Values))
		}
	}
	med := 0.0
	if len(sample) >= ebMinSample {
		med = median(sample)
	}
	return newBackground(sample, len(seenKeys), corpusSigmaOf(s, med))
}

// newBackground is the background for a cosine sample drawn from a store of n
// sessions, given the corpus dispersion. Split from the sampling so its
// calibration can be checked on known distributions.
func newBackground(sample []float64, n int, sigmaCorpus float64) background {
	med, mad := 0.0, 0.0
	if len(sample) >= ebMinSample {
		med = median(sample)
		dev := make([]float64, len(sample))
		for i, c := range sample {
			dev[i] = math.Abs(c - med)
		}
		mad = madToSigma * median(dev)
	}
	if math.IsNaN(med) || math.IsInf(med, 0) {
		med = 0
	}
	if math.IsNaN(mad) || math.IsInf(mad, 0) {
		mad = 0
	}
	if !(sigmaCorpus > 0) || math.IsInf(sigmaCorpus, 0) {
		sigmaCorpus = max(fallbackSigmaSlope*(1-med), fallbackSigmaFloor)
	}
	w := 0.0
	if len(sample) >= ebMinSample {
		w = float64(len(sample)) / float64(len(sample)+ebPriorWeight)
	}
	sigmaEB := math.Sqrt(w*mad*mad + (1.0-w)*sigmaCorpus*sigmaCorpus)
	tau := math.Sqrt(2 * math.Log(float64(max(n, 2))))
	if hi := (1.0 - med) / ((tailOnset + tailRamp) * tau); hi > fallbackSigmaFloor && sigmaEB > hi {
		sigmaEB = hi
	}
	return background{
		med:   med,
		sigma: sigmaEB,
		tau:   tau,
	}
}

// sidakCosine applies closed-form Sidak extreme-value multiplicity debiasing
// for a session with mUniq distinct passage vectors, mapping raw max cosine
// onto an effective 1-draw normal scale:
//
//	z_adj = sgn(z) * sqrt(max(0, z^2 - 2*ln(mUniq)))
func (b background) sidakCosine(cos float64, mUniq int) (cosAdj, zAdj float64) {
	if b.sigma <= 0 || math.IsNaN(cos) {
		return cos, 0
	}
	z := (cos - b.med) / b.sigma
	if mUniq <= 1 {
		return cos, z
	}
	z2 := z*z - 2.0*math.Log(float64(mUniq))
	if z2 <= 0 {
		return b.med, 0
	}
	zMag := math.Sqrt(z2)
	if z < 0 {
		zAdj = -zMag
	} else {
		zAdj = zMag
	}
	return b.med + zAdj*b.sigma, zAdj
}

// excess is how far a cosine stands above the EVT noise onset 0.75*tau_N in
// Empirical-Bayes standard-deviation units (0 inside the background).
func (b background) excess(cos float64) float64 {
	if b.sigma <= 0 || b.tau <= 0 || math.IsNaN(cos) {
		return 0
	}
	z := (cos - b.med) / b.sigma
	return max(z-tailOnset*b.tau, 0)
}

// evidence is how far a cosine stands out of the background's tail, from 0
// (indistinguishable from the best of N unrelated passages) to evidenceCap.
func (b background) evidence(cos float64) float64 {
	return b.evidenceWithRamp(cos, tailRamp*b.tau)
}

// evidenceWithRamp maps tail excess onto [0, evidenceCap] using ramp.
// Using max(0.375*tau_N, maxExcess/evidenceCap) keeps the exact EVT scale for
// moderate/noise queries while preventing multiple high-cosine candidates from
// flatlining together against the hard cap — and stays strictly affine
// invariant because both excess and maxExcess are functions of z_EB alone.
func (b background) evidenceWithRamp(cos, ramp float64) float64 {
	if ramp <= 0 {
		return 0
	}
	return min(b.excess(cos)/ramp, evidenceCap)
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	m := len(s) / 2
	if len(s)%2 == 1 {
		return s[m]
	}
	return (s[m-1] + s[m]) / 2
}

// lexStrength is the lexical evidence a hit carries: the raw score kept
// before display normalisation where there is one, else its score. A hit
// that came from the vector leg alone has none.
func lexStrength(h search.Hit) float64 {
	if h.Tier == search.TierSemantic && h.Count == 0 {
		return 0
	}
	if h.LexRaw > 0 {
		return h.LexRaw
	}
	return max(h.Score, 0)
}

// fuseHybrid scores lexical hits and vector-only extras on one scale and
// sorts them. Ties keep the lexical order.
func fuseHybrid(hits, extra []search.Hit, q []float32, sidecar Sidecar) []search.Hit {
	bg := queryBackground(q, sidecar)
	wanted := make(map[string]bool, len(hits))
	for _, h := range hits {
		wanted[h.Session.Key()] = true
	}
	extraWanted := make(map[string]bool, len(extra))
	for _, h := range extra {
		extraWanted[h.Session.Key()] = true
	}
	// A session is as close as its closest record, counting distinct vectors per session for Sidak.
	cosines := make(map[string]float64, len(wanted)+len(extra))
	uniqCounts := make(map[string]int, len(wanted)+len(extra))
	var zeroHash [16]byte
	seenByKey := make(map[string]map[[16]byte]struct{}, len(wanted)+len(extra))
	for _, v := range sidecar.Vectors {
		if len(v.Values) == 0 || (!wanted[v.Key] && !extraWanted[v.Key]) {
			continue
		}
		if v.textHash != zeroHash {
			hm := seenByKey[v.Key]
			if hm == nil {
				hm = make(map[[16]byte]struct{})
				seenByKey[v.Key] = hm
			}
			if _, dup := hm[v.textHash]; !dup {
				hm[v.textHash] = struct{}{}
				uniqCounts[v.Key]++
			}
		} else {
			uniqCounts[v.Key]++
		}
		c := Cosine(q, v.Values)
		if old, ok := cosines[v.Key]; !ok || c > old {
			cosines[v.Key] = c
		}
	}
	return fuseHybridScored(hits, extra, bg, cosines, uniqCounts)
}

func fuseHybridScored(hits, extra []search.Hit, bg background, cosines map[string]float64, uniqCounts map[string]int) []search.Hit {
	cosAdj := make(map[string]float64, len(cosines))
	for k, c := range cosines {
		adj, _ := bg.sidakCosine(c, uniqCounts[k])
		cosAdj[k] = adj
	}
	type extraSidak struct {
		cAdj, zAdj float64
	}
	extraAdj := make([]extraSidak, len(extra))
	for i, h := range extra {
		k := h.Session.Key()
		var cAdj, zAdj float64
		if rawC, ok := cosines[k]; ok {
			// Recompute Sidak once from raw cosine so SemanticSearchMmap/SemanticSearch
			// extras are never penalized by -2 ln M_s twice.
			cAdj, zAdj = bg.sidakCosine(rawC, uniqCounts[k])
		} else {
			cAdj, zAdj = bg.sidakCosine(h.Score, 1)
		}
		extraAdj[i] = extraSidak{cAdj: cAdj, zAdj: zAdj}
	}

	// Normalize lexical strength cleanly against max(lexStrength) scaled by
	// topCov (the best query-term coverage achieved on the page). Never divide
	// a low-coverage rank-20 hit by its tiny LexCov — doing so inflated rawMax
	// and crushed rank-1 exact/high-coverage hits (HaluMem/LoCoMo) under vector
	// noise, whereas scaling by topCov preserves strong lexical #1 (topCov~1)
	// while still giving semantic evidence clean room on weak paraphrases (CoSQA).
	rawMax := 0.0
	topCov := 0.0
	for _, h := range hits {
		rawMax = max(rawMax, lexStrength(h))
		if h.LexCov > topCov {
			topCov = h.LexCov
		}
	}
	if topCov <= 0 {
		topCov = 1.0
	}
	pLex := func(h search.Hit) float64 {
		if rawMax <= 0 {
			return 0
		}
		return min(topCov*(lexStrength(h)/rawMax), 1)
	}
	// Effective tail ramp across all candidates: maps EVT excess into [0, 1]
	// cleanly using max(tailRamp*tau_N, maxExcess) so strong candidates never
	// flatline against a hard cap and stay strictly affine-invariant across
	// embedding cones.
	maxExcess := 0.0
	for _, c := range cosAdj {
		maxExcess = max(maxExcess, bg.excess(c))
	}
	for _, ea := range extraAdj {
		maxExcess = max(maxExcess, bg.excess(ea.cAdj))
	}
	ramp := max(tailRamp*bg.tau, maxExcess)
	// A candidate whose session has no vectors yet — indexed since the last
	// `deja embed`, or synced from another machine — is not known to be
	// unrelated. Scoring it as no evidence sank the newest sessions below
	// older ones they outranked on keywords. It borrows the mean evidence of
	// the embedded sessions among the leading lexical hits, capped at its own
	// lexical share so the borrowing can never lift it past what its keywords
	// earned; with no embedded neighbour it borrows nothing and the keyword
	// order stands.
	cohort, cohortN := 0.0, 0
	for i := range min(cohortSize, len(hits)) {
		if c, ok := cosAdj[hits[i].Session.Key()]; ok {
			cohort += min(bg.evidenceWithRamp(c, ramp), 1.0)
			cohortN++
		}
	}
	if cohortN > 0 {
		cohort /= float64(cohortN)
	}
	// Symmetric [0, 1] convex combination (Bruch et al., ACM TOIS 2023).
	fused := func(p, e float64) float64 { return (p + e) / 2 }
	hasCodingLex := false
	for _, h := range hits {
		if !isWebChatHarness(h.Session.Harness) {
			hasCodingLex = true
			break
		}
	}
	type scored struct {
		hit   search.Hit
		score float64
		order int
	}
	all := make([]scored, 0, len(hits)+len(extra))
	for i, h := range hits {
		p := pLex(h)
		e := 0.0
		if c, ok := cosAdj[h.Session.Key()]; ok {
			e = min(bg.evidenceWithRamp(c, ramp), 1.0)
		} else if cohortN > 0 {
			e = min(p, cohort)
		}
		sc := fused(p, e)
		if isDelegationBoilerplateHit(h) {
			sc *= 0.85
		}
		all = append(all, scored{h, sc, i})
	}
	for i, h := range extra {
		ea := extraAdj[i]
		e := min(bg.evidenceWithRamp(ea.cAdj, ramp), 1.0)
		score := fused(0, e)
		if bg.sigma > 0 && bg.tau >= 2.0 && ea.zAdj >= 1.25*bg.tau {
			rescueLift := 0.20 * min(max((ea.zAdj-1.25*bg.tau)/(0.25*bg.tau), 0), 1.0) * e
			score += rescueLift
		}
		if hasCodingLex && isWebChatHarness(h.Session.Harness) {
			score *= 0.85
		}
		if isDelegationBoilerplateHit(h) {
			score *= 0.85
		}
		all = append(all, scored{h, score, len(hits) + i})
	}
	sort.SliceStable(all, func(i, j int) bool {
		if d := all[i].score - all[j].score; math.Abs(d) > fuseEpsilon {
			return d > 0
		}
		return all[i].order < all[j].order
	})
	out := make([]search.Hit, len(all))
	for i, s := range all {
		s.hit.Score = s.score
		out[i] = s.hit
	}
	return out
}

// StrongLexical reports whether the lexical answer is decisive enough that the
// dense leg can only add latency or reorder noise below it, so the embedding
// call and vector scan are skipped.
//
// Two rules qualify, both requiring a strict/exact top hit with positive
// lexical evidence and a concrete name (quoted phrase, path, camelCase, or
// code-symbol token — never ordinary prose or polysemous words):
//  1. A decisive lead: the top hit leads the second by at least strongMargin (30%).
//  2. A strong exact pool: at least strongExactMinHits (3) strict/exact hits
//     with positive lexical evidence already match the concrete symbol, where
//     multiple genuine sessions discussing the same identifier compress the
//     top-1/top-2 margin below 30% without needing semantic rescue.
func StrongLexical(hits []search.Hit, q string) bool {
	return strongLexical(hits, q)
}

func strongLexical(hits []search.Hit, q string) bool {
	if len(hits) == 0 {
		return false
	}
	top := hits[0]
	if !(top.Strict || top.Tier == search.TierExact) {
		return false
	}
	if !namesSomethingConcrete(q) {
		return false
	}
	l1 := lexStrength(top)
	if l1 <= 0 {
		return false
	}
	if hasStrongExactPool(hits) {
		return true
	}
	l2 := 0.0
	if len(hits) > 1 {
		l2 = lexStrength(hits[1])
	}
	return (l1-l2)/l1 >= strongMargin
}

// strongMargin is the lead the top lexical hit needs over the second when fewer
// than strongExactMinHits strict/exact hits matched the concrete symbol.
const strongMargin = 0.30

// strongExactMinHits is the minimum number of strict/exact hits with positive
// lexical evidence on a concrete symbol/path/phrase query needed to bypass
// semantic reranking even when the top-1/top-2 BM25 margin is narrow.
const strongExactMinHits = 3

func hasStrongExactPool(hits []search.Hit) bool {
	exact := 0
	for _, h := range hits {
		if (h.Strict || h.Tier == search.TierExact) && lexStrength(h) > 0 {
			exact++
			if exact >= strongExactMinHits {
				return true
			}
		}
	}
	return false
}

// namesSomethingConcrete reports whether a query carries a quoted phrase, a
// camelCase identifier, or a concrete symbol- or path-shaped token with a letter in it.
// Natural-language hyphenated prose (e.g. "из-за", "read-only", "8-bit", "utf-8")
// and bare numbers or flags are NOT treated as concrete symbols.
func namesSomethingConcrete(q string) bool {
	terms, phrases := search.QueryParts(q)
	if len(phrases) > 0 {
		return true
	}
	for _, raw := range strings.Fields(q) {
		tok := strings.Trim(raw, `"'()[]{}.,:;!?`)
		if hasInnerCamelCase(tok) {
			return true
		}
	}
	for _, t := range terms {
		if strings.HasPrefix(t, "-") {
			continue
		}
		if isConcreteSymbolToken(t) {
			return true
		}
	}
	return false
}

// isConcreteSymbolToken returns true for real code symbols, paths, versions with
// letters, and alphanumeric identifiers while rejecting natural-language hyphenated
// prose ("из-за", "какой-то", "по-моему", "read-only", "end-to-end") and width
// modifiers ("8-bit", "16-bit", "32-bit", "64-bit", "utf-8").
func isConcreteSymbolToken(t string) bool {
	if !strings.ContainsFunc(t, unicode.IsLetter) {
		return false
	}
	if strings.ContainsAny(t, "_/.:=$") || hasInnerCamelCase(t) {
		return true
	}
	if strings.ContainsRune(t, '-') {
		for _, seg := range strings.Split(t, "-") {
			if seg == "" {
				continue
			}
			hasLetter := strings.ContainsFunc(seg, unicode.IsLetter)
			hasDigit := strings.ContainsFunc(seg, unicode.IsDigit)
			if (hasLetter && hasDigit) || hasInnerCamelCase(seg) {
				return true
			}
		}
		return false
	}
	return strings.ContainsFunc(t, unicode.IsDigit)
}

// hasInnerCamelCase reports whether tok has an uppercase letter after a
// lowercase letter (e.g. RerankAndFuse, parseConfig), distinguishing code
// identifiers from ordinary sentence-initial capitals or ALLCAPS prose.
func hasInnerCamelCase(tok string) bool {
	seenLower := false
	for _, r := range tok {
		if unicode.IsLower(r) {
			seenLower = true
		} else if seenLower && unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

func isWebChatHarness(h string) bool {
	return h == "ai-mode" || h == "gemini-web"
}

func isDelegationBoilerplateHit(h search.Hit) bool {
	if h.Session.Harness == notesHarness {
		return false
	}
	if search.IsDelegationBoilerplate(h.Session.Title) {
		return true
	}
	if len(h.Snippets) == 0 {
		return false
	}
	for _, sn := range h.Snippets {
		if !search.IsDelegationBoilerplate(sn) {
			return false
		}
	}
	return true
}

// isCodeOrIdentifierQuery reports whether q names a concrete code identifier,
// path, flag, quoted phrase, or hyphenated technical slug (such as
// "manifest-immich", "b450-bios", "--max-tokens", "internal/foo.go").
// Ordinary natural-language / cross-lingual / Cyrillic conceptual paraphrases
// return false so semantic-only paraphrase recall stays untouched.
func isCodeOrIdentifierQuery(q string) bool {
	if namesSomethingConcrete(q) {
		return true
	}
	for _, raw := range strings.Fields(q) {
		tok := strings.Trim(raw, `"'()[]{}.,:;!?`)
		if tok == "" {
			continue
		}
		if search.SymbolShaped(tok) && strings.ContainsFunc(tok, unicode.IsLetter) {
			return true
		}
	}
	return false
}

const (
	codeIdentifierTailOnset = 1.25
	webChatTailOnset        = 1.40
	codeIdentifierFloorBump = 0.08
	webChatFloorBump        = 0.12
	maxRaisedSemanticFloor  = 0.85
)

// semanticFloorsForQuery computes the acceptance floors for coding sessions vs
// web-chat sessions (ai-mode / gemini-web). Conceptual & cross-lingual prose
// queries keep the exact baseFloor for coding sessions; during 0-lexical
// fallback (zeroLex=true) on concrete code/identifier queries, coding sessions
// require a stricter tail threshold and unrequested web-chat hallucinations are
// suppressed. During hybrid fusion (zeroLex=false), coding sessions keep
// baseFloor while web-chat noise remains gated.
func semanticFloorsForQuery(o search.Options, baseFloor float64, bg background, useEB, zeroLex bool) (codingFloor, webChatFloor float64, blockWebChat bool) {
	codingFloor = baseFloor
	webChatFloor = baseFloor
	hasEB := useEB && bg.sigma > 0 && bg.tau > 0
	if isCodeOrIdentifierQuery(o.Query) {
		if zeroLex {
			if hasEB {
				codingFloor = bg.med + codeIdentifierTailOnset*bg.tau*bg.sigma
			} else {
				codingFloor = min(baseFloor+codeIdentifierFloorBump, maxRaisedSemanticFloor)
			}
		}
		webChatFloor = codingFloor
		if o.Harness == "" {
			blockWebChat = true
		}
		return codingFloor, webChatFloor, blockWebChat
	}
	if o.Harness == "" {
		if hasEB {
			webChatFloor = bg.med + webChatTailOnset*bg.tau*bg.sigma
		} else {
			webChatFloor = min(baseFloor+webChatFloorBump, maxRaisedSemanticFloor)
		}
	}
	return codingFloor, webChatFloor, false
}

var errBadQueryVector = &queryVectorError{}

type queryVectorError struct{}

func (*queryVectorError) Error() string { return "embedding endpoint returned no query vector" }
