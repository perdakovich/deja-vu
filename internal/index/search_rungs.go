package index

import (
	"fmt"
	"regexp/syntax"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/cjkfold"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/nfcfold"
	"github.com/vshulcz/deja-vu/internal/query"
)

// postingsHit is what the postings rungs hand on to the record check.
type postingsHit struct {
	posts    []posting
	variants map[string][]string
	tier     string
	used     bool
}

// postingsRung intersects the query's postings, and the substring postings
// when the exact ones are empty. served is set when relevance answered instead.
func postingsRung(dir string, m Manifest, o query.Options, ranking *relevanceOnce) (postingsHit, *SearchResult, error) {
	hit := postingsHit{tier: query.TierExact}
	if o.Regex {
		res, err := regexPrefilterSearch(dir, m, o)
		return hit, res, err
	}
	keys := queryKeys(o.Query)
	if len(keys) == 0 {
		return hit, nil, nil
	}
	hit.used = true
	var err error
	hit.posts, err = intersectPostingsDead(dir, retrievalKeys(keys), m.DeadRecords)
	if err != nil {
		return hit, nil, fmt.Errorf("postings: %w", err)
	}
	if len(hit.posts) > 0 || o.ExactOnly {
		return hit, nil, nil
	}
	if skipConjunctiveNL(m, o, keys) {
		if result, ferr := errorSigSearch(dir, m, o); ferr != nil {
			return hit, nil, fmt.Errorf("error signature: %w", ferr)
		} else if len(result.Sessions) > 0 {
			return hit, &result, nil
		}
		res, rerr := rankedTail(ranking, dir, m, o, query.FellNoPostings)
		return hit, &res, rerr
	}
	// grep expectation: "code" should find "opencode". Expand each query
	// token to all indexed tokens containing it (bucket directories only,
	// no record scan), then intersect.
	var variants map[string][]string
	bare, spelledApart := compoundQueryTokens(tokens(o.Query))

	hit.posts, variants, err = intersectSubstringPostingsDead(dir, bare, m.DeadRecords)
	if err != nil {
		return hit, nil, fmt.Errorf("substr postings: %w", err)
	}
	// The postings above found the parts; the record check below
	// counts what the reader typed, and the text does not hold the
	// compound. Hand it the words spelled apart as this term's
	// other spelling, which is what the store actually says (#2125).
	if len(spelledApart) > 0 {
		if variants == nil {
			variants = map[string][]string{}
		}
		for tok, apart := range spelledApart {
			variants[tok] = append(variants[tok], apart)
		}
	}
	if len(hit.posts) == 0 {
		return hit, nil, nil
	}
	hit.variants = variants
	hit.tier = query.TierClose
	// A natural-language query that degraded to substring
	// intersection often lands on one incidental session and
	// the ladder used to stop there. When the query carries
	// enough informative words to rank by relevance, prefer
	// that ranking and keep the substring hits as the tail.
	if rel, rerr := ranking.get(dir, m, o); rerr == nil && len(rel.Sessions) > 0 {
		if res, ok := relevanceOverClose(dir, m, o, rel, hit.posts, variants); ok {
			return hit, &res, nil
		}
	}
	return hit, nil, nil
}

// relevanceOverClose serves the relevance ranking with the close tier as its
// tail when the substring hits do not hold relevance's best candidate.
func relevanceOverClose(dir string, m Manifest, o query.Options, rel SearchResult, posts []posting, variants map[string][]string) (SearchResult, bool) {
	// With the variants too, for the reason the scan below
	// takes them: a compound spelled apart is not a
	// substring of what the store wrote, so this
	// comparison would call the close tier empty and hand
	// the answer to relevance (#2125).
	//
	// Only when a candidate survives the filters: no offsets
	// hands the scan the whole record log, and a recall whose
	// project or session filters left none of the hits read
	// all of it, 13 s on a 4050-session store (#5370).
	var closeSS []model.Session
	var serr error
	if cut := cutPostingsBySession(posts, m, o); len(cut) > 0 {
		closeSS, serr = scanRecordsWithVariants(dir, m, o, postingOffsets(cut), variants)
	}
	agree := false
	if serr == nil {
		top := rel.Sessions[0].Key()
		for _, c := range closeSS {
			if c.Key() == top {
				agree = true
				break
			}
		}
	}
	// Substring hits that contain relevance's own best
	// candidate are trustworthy — keep the close tier
	// (and its variant annotations). When they disagree,
	// the intersection landed on an incidental session;
	// serve the relevance ranking with close as a tail.
	if serr != nil || len(closeSS) == 0 || agree {
		return SearchResult{}, false
	}
	seen := map[string]bool{}
	for _, r := range rel.Sessions {
		seen[r.Key()] = true
	}
	merged := rel.Sessions
	for _, c := range closeSS {
		if !seen[c.Key()] {
			merged = append(merged, c)
		}
	}
	// The tail carries sessions the relevance pool did
	// not hold, so they are matches too and count
	// toward the total. Adding them on both sides
	// leaves `capped` reading the relevance window,
	// which is still the only thing that withheld
	// anything here.
	tail := len(merged) - len(rel.Sessions)
	return relevanceResult(merged, rel.Total+tail, rel.TermIDF, rel.SessionIDF), true
}

// skipConjunctiveNL reports whether a 5+ content-word natural-language query
// on a non-tiny store should skip the slow conjunctive substring/stem/fuzzy/
// cooccur rungs and jump straight to disjunctive relevance ranking.
func skipConjunctiveNL(m Manifest, o query.Options, keys []string) bool {
	if o.Regex || strings.Contains(o.Query, "\"") {
		return false
	}
	if len(m.Sessions) < 256 || len(keys) < 5 {
		return false
	}
	return len(RelevanceTerms(o.Query)) >= 5
}

// noPostingsLadder answers a query whose words matched no postings at all.
func noPostingsLadder(ranking *relevanceOnce, dir string, m Manifest, o query.Options) (SearchResult, error) {
	if !skipConjunctiveNL(m, o, queryKeys(o.Query)) {
		if res, done, err := wordLadder(ranking, dir, m, o); done {
			return res, err
		}
	} else if result, ferr := errorSigSearch(dir, m, o); ferr != nil {
		return SearchResult{}, fmt.Errorf("error signature: %w", ferr)
	} else if len(result.Sessions) > 0 {
		return result, nil
	}
	return rankedTail(ranking, dir, m, o, query.FellNoPostings)
}

// rankedTail is the ladder from the ranked tier down, for a search whose
// rungs above it came back empty in the way fell says (0: not settled).
func rankedTail(ranking *relevanceOnce, dir string, m Manifest, o query.Options, fell int) (SearchResult, error) {
	ranked, rerr := ranking.get(dir, m, o)
	res, err := orLoneWord(dir, m, o, ranked, rerr)
	if fell == query.FellNoPostings && err == nil && len(res.Sessions) == 0 {
		// Nothing anywhere. The neighbour map holds the one link left to
		// try — the project's own word for what the reader asked about —
		// and asking it over the question's identifying words is what
		// makes it readable by a sentence (#2331). After the lone word: the
		// word the reader typed is a closer answer than the project's word
		// for it.
		res, err = cooccurNarrowedSearch(dir, m, o)
	}
	res.Fell = fell
	return res, err
}

// orLoneWord answers, when the rungs above found nothing at all, a question
// of two words one of which no session holds on the other word
// (loneWordSearch). It never replaces a page an earlier rung could give.
func orLoneWord(dir string, m Manifest, o query.Options, res SearchResult, err error) (SearchResult, error) {
	if err != nil || len(res.Sessions) > 0 {
		return res, err
	}
	lone, lerr := loneWordSearch(dir, m, o)
	if lerr != nil {
		return SearchResult{}, fmt.Errorf("lone word postings: %w", lerr)
	}
	if !lone.Stemmed {
		return res, nil
	}
	return lone, nil
}

// wordLadder tries the stem, fuzzy, co-occurrence and error-signature rungs in
// turn; done says one of them answered or failed.
func wordLadder(ranking *relevanceOnce, dir string, m Manifest, o query.Options) (SearchResult, bool, error) {
	if result, ferr := stemSearch(dir, m, o); ferr != nil {
		return SearchResult{}, true, fmt.Errorf("stem postings: %w", ferr)
	} else if result.Stemmed {
		return withRelevanceTail(ranking, dir, m, o, result), true, nil
	}
	if result, ferr := fuzzySearch(dir, m, o); ferr != nil {
		return SearchResult{}, true, fmt.Errorf("fuzzy postings: %w", ferr)
	} else if result.Fuzzy {
		return withRelevanceTail(ranking, dir, m, o, result), true, nil
	}
	// Two words that never appear together is the state the
	// co-occurrence rescue was written for — "login" next to "jwks"
	// — and it was called only in the other zero-result branch, so
	// the case it exists for never reached it (#1786).
	if result, ferr := cooccurSearch(dir, m, o); ferr != nil {
		return SearchResult{}, true, fmt.Errorf("cooccur postings: %w", ferr)
	} else if len(result.Sessions) > 0 {
		return withRelevanceTail(ranking, dir, m, o, result), true, nil
	}
	// A pasted error that matched no postings is the case the word
	// ladder cannot win: its identifiers are line numbers and hashes.
	// The friction hashes the store already keeps answer it exactly.
	if result, ferr := errorSigSearch(dir, m, o); ferr != nil {
		return SearchResult{}, true, fmt.Errorf("error signature: %w", ferr)
	} else if len(result.Sessions) > 0 {
		return result, true, nil
	}
	return SearchResult{}, false, nil
}

// withPoolScope reads what o.PoolScope asked for onto a settled exact answer.
func withPoolScope(dir string, m Manifest, o query.Options, res SearchResult, unread *query.Unread, scoped []posting, variants map[string][]string) SearchResult {
	// No offsets would scan the whole record log.
	var extra []model.Session
	if len(scoped) > 0 {
		var serr error
		if extra, serr = scanRecordsWithVariants(dir, m, o, postingOffsets(scoped), variants); serr != nil {
			return res
		}
	}
	for _, s := range extra {
		if unread.Scoped == nil {
			unread.Scoped = map[string]bool{}
		}
		unread.Scoped[s.Key()] = true
	}
	res.Sessions = append(res.Sessions, extra...)
	unread.ScopeWhole = true
	return res
}

const (
	regexMinLiteralRunes = 3
	regexMaxLiteralRunes = 24
	regexMaxPrefilterTok = 3
)

type regexToken struct {
	text  string
	exact bool
}

// regexPrefilterSearch narrows a --re query using mandatory literal word runs
// extracted from regexp/syntax (including bounded disjunctive foo|bar branches),
// intersecting/unioning existing posting buckets before reading records.bin.
// Whenever no safe mandatory literal exists (or when the query asks for
// edit/tool-only unindexed spans), it returns (nil, nil) so SearchDetailed
// falls back to the full record scan unchanged.
func regexPrefilterSearch(dir string, m Manifest, o query.Options) (*SearchResult, error) {
	if (o.All && o.Activation != "mcp") || o.Role == roleEdit || o.Role == roleWrote || o.Role == "tool" || o.Role == roleToolOutput {
		return nil, nil
	}
	branches := regexPrefilterBranchSpecs(o.Query)
	if len(branches) == 0 {
		return nil, nil
	}
	metaByOrd := sessionMetaByOrd(m)
	var filtered []posting
	for _, branch := range branches {
		var exactKeys []string
		var substrRuns []string
		for _, tok := range branch {
			if tok.exact {
				k := "t" + tok.text
				if !slices.Contains(exactKeys, k) {
					exactKeys = append(exactKeys, k)
				}
			} else {
				substrRuns = append(substrRuns, tok.text)
			}
		}
		var posts []posting
		if len(exactKeys) > 0 {
			ep, err := intersectPostings(dir, exactKeys)
			if err != nil {
				return nil, fmt.Errorf("regex prefilter postings: %w", err)
			}
			if len(ep) == 0 {
				continue
			}
			posts = ep
		}
		if len(substrRuns) > 0 {
			sp, _, err := intersectSubstringPostingsDetailed(dir, substrRuns)
			if err != nil {
				return nil, fmt.Errorf("regex prefilter postings: %w", err)
			}
			if len(sp) == 0 {
				continue
			}
			if len(exactKeys) > 0 {
				posts = intersectSortedPostings(posts, sp)
			} else {
				posts = sp
			}
		}
		for _, p := range posts {
			if meta, ok := metaAt(metaByOrd, p.Sid); ok && sessionMetaMatches(meta, o) {
				filtered = append(filtered, p)
			}
		}
	}
	if len(filtered) == 0 {
		return &SearchResult{Tier: query.TierExact}, nil
	}
	filtered = sortedUniquePostings(filtered)
	filtered = cutPostingsBySession(filtered, m, o)
	if len(filtered) == 0 {
		return &SearchResult{Tier: query.TierExact}, nil
	}
	ss, err := scanRecords(dir, m, o, postingOffsets(filtered))
	if err != nil {
		return nil, err
	}
	return &SearchResult{Sessions: ss, Tier: query.TierExact}, nil
}

const regexMaxPrefilterBranches = 8

// regexPrefilterBranches returns up to regexMaxPrefilterBranches conjunctive
// literal token clauses whose union covers 100% of matches of q. DNF expansion
// runs first so Go's prefix-factored alternations (e.g. `web_socket_url|webSocketUrl`
// parsed as `web(?:_socket_url|SocketUrl)`) preserve full per-branch tokens
// (`web_socket_url`, `websocketurl`) instead of collapsing to 3-letter `web`.
// When DNF exceeds maxBranches, it falls back to shared mandatory literals, and
// if any branch lacks a >=3-rune safe literal, nil falls back to full scan.
func regexPrefilterBranches(q string) [][]string {
	specs := regexPrefilterBranchSpecs(q)
	if len(specs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(specs))
	out := make([][]string, 0, len(specs))
	for _, spec := range specs {
		runs := make([]string, len(spec))
		for i, tok := range spec {
			runs[i] = tok.text
		}
		key := strings.Join(runs, "\x00")
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, runs)
	}
	return out
}

func regexPrefilterBranchSpecs(q string) [][]regexToken {
	if q == "" {
		return nil
	}
	re, err := syntax.Parse("(?im)"+q, syntax.Perl)
	if err != nil {
		return nil
	}
	re = re.Simplify()
	if dnf, ok := extractRegexDNF(re, regexMaxPrefilterBranches); ok && len(dnf) > 0 {
		seen := make(map[string]bool, len(dnf))
		out := make([][]regexToken, 0, len(dnf))
		allValid := true
		for _, branch := range dnf {
			toks := selectRegexBranchTokens(branch)
			if len(toks) == 0 {
				allValid = false
				break
			}
			var sb strings.Builder
			for i, tok := range toks {
				if i > 0 {
					sb.WriteByte(0)
				}
				sb.WriteString(tok.text)
				if tok.exact {
					sb.WriteString("\x011")
				}
			}
			key := sb.String()
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, toks)
		}
		if allValid && len(out) > 0 {
			return out
		}
	}
	singleLits := extractRegexLiterals(re)
	if single := selectRegexBranchTokens(singleLits); len(single) > 0 {
		return [][]regexToken{single}
	}
	return nil
}

func selectRegexBranchTokens(lits regexLits) []regexToken {
	runs := selectRegexWordRuns(lits.must)
	if len(runs) == 0 {
		return nil
	}
	if len(lits.exactMust) == 0 {
		out := make([]regexToken, len(runs))
		for i, r := range runs {
			out[i] = regexToken{text: r}
		}
		return out
	}
	exactSet := make(map[string]bool, len(lits.exactMust))
	for _, e := range lits.exactMust {
		exactSet[e] = true
	}
	var kept []regexToken
	for _, r := range runs {
		if exactSet[r] {
			kept = append(kept, regexToken{text: r, exact: true})
		}
	}
	// If more than regexMaxPrefilterTok runs existed and an exact-bounded token
	// lost out to longer unanchored substrings, prefer exact tokens first.
	if len(kept) == 0 {
		exactRuns := slices.Clone(lits.exactMust)
		sort.Slice(exactRuns, func(i, j int) bool {
			ri, rj := utf8.RuneCountInString(exactRuns[i]), utf8.RuneCountInString(exactRuns[j])
			if ri != rj {
				return ri > rj
			}
			return exactRuns[i] < exactRuns[j]
		})
		for _, er := range exactRuns {
			if len(kept) == regexMaxPrefilterTok {
				break
			}
			kept = append(kept, regexToken{text: er, exact: true})
		}
		for _, r := range runs {
			if len(kept) == regexMaxPrefilterTok {
				break
			}
			covered := false
			for _, prev := range kept {
				if strings.Contains(prev.text, r) {
					covered = true
					break
				}
			}
			if !covered {
				kept = append(kept, regexToken{text: r})
			}
		}
		return kept
	}
	out := make([]regexToken, len(runs))
	for i, r := range runs {
		out[i] = regexToken{text: r, exact: exactSet[r]}
	}
	return out
}

type regexBound uint8

const (
	boundNone  regexBound = 0
	boundWordB regexBound = 1
	boundHard  regexBound = 2
)

func combineRegexLits(cur, part regexLits) regexLits {
	exactMust := appendUniqueStrings(cur.exactMust, part.exactMust...)
	switch {
	case cur.isExact && part.isExact:
		joined := cur.exact + part.exact
		leftB := cur.suffixLeft
		if cur.exact == "" && cur.endBound > leftB {
			leftB = cur.endBound
		}
		rightB := part.prefixRight
		if part.exact == "" && part.startBound > rightB {
			rightB = part.startBound
		}
		exactMust = appendUniqueStrings(exactMust, collectBoundedWordRuns(joined, leftB, rightB)...)
		startB := cur.startBound
		if cur.exact == "" && cur.startBound == boundNone && cur.endBound == boundNone {
			startB = part.startBound
		}
		endB := part.endBound
		if part.exact == "" && part.startBound == boundNone && part.endBound == boundNone {
			endB = cur.endBound
		}
		return regexLits{
			exact:       joined,
			isExact:     true,
			prefix:      joined,
			suffix:      joined,
			must:        nonEmptyStrings(joined),
			exactMust:   exactMust,
			startBound:  startB,
			endBound:    endB,
			prefixRight: rightB,
			suffixLeft:  leftB,
		}
	case cur.isExact:
		joined := cur.exact + part.prefix
		leftB := cur.suffixLeft
		if cur.exact == "" && cur.endBound > leftB {
			leftB = cur.endBound
		}
		rightB := part.prefixRight
		if part.prefix == "" && part.startBound > rightB {
			rightB = part.startBound
		}
		exactMust = appendUniqueStrings(exactMust, collectBoundedWordRuns(joined, leftB, rightB)...)
		startB := cur.startBound
		if cur.exact == "" && cur.startBound == boundNone && cur.endBound == boundNone {
			startB = part.startBound
		}
		return regexLits{
			prefix:      joined,
			suffix:      part.suffix,
			must:        appendNonEmpty(part.must, cur.exact, joined),
			exactMust:   exactMust,
			startBound:  startB,
			endBound:    part.endBound,
			prefixRight: rightB,
			suffixLeft:  part.suffixLeft,
		}
	case part.isExact:
		joined := cur.suffix + part.exact
		leftB := cur.suffixLeft
		if cur.suffix == "" && cur.endBound > leftB {
			leftB = cur.endBound
		}
		rightB := part.prefixRight
		if part.exact == "" && part.startBound > rightB {
			rightB = part.startBound
		}
		exactMust = appendUniqueStrings(exactMust, collectBoundedWordRuns(joined, leftB, rightB)...)
		endB := part.endBound
		if part.exact == "" && part.startBound == boundNone && part.endBound == boundNone {
			endB = cur.endBound
		}
		return regexLits{
			prefix:      cur.prefix,
			suffix:      joined,
			must:        appendNonEmpty(cur.must, part.exact, joined),
			exactMust:   exactMust,
			startBound:  cur.startBound,
			endBound:    endB,
			prefixRight: cur.prefixRight,
			suffixLeft:  leftB,
		}
	default:
		bridge := cur.suffix + part.prefix
		leftB := cur.suffixLeft
		if cur.suffix == "" && cur.endBound > leftB {
			leftB = cur.endBound
		}
		rightB := part.prefixRight
		if part.prefix == "" && part.startBound > rightB {
			rightB = part.startBound
		}
		exactMust = appendUniqueStrings(exactMust, collectBoundedWordRuns(bridge, leftB, rightB)...)
		combined := make([]string, 0, len(cur.must)+len(part.must)+1)
		combined = append(combined, cur.must...)
		combined = append(combined, part.must...)
		return regexLits{
			prefix:      cur.prefix,
			suffix:      part.suffix,
			must:        appendNonEmpty(combined, bridge),
			exactMust:   exactMust,
			startBound:  cur.startBound,
			endBound:    part.endBound,
			prefixRight: cur.prefixRight,
			suffixLeft:  part.suffixLeft,
		}
	}
}

func extractRegexDNF(re *syntax.Regexp, maxBranches int) ([]regexLits, bool) {
	switch re.Op { //nolint:exhaustive // all other ops yield a single empty-literal clause
	case syntax.OpEmptyMatch:
		return []regexLits{{isExact: true}}, true
	case syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText, syntax.OpWordBoundary:
		return []regexLits{extractRegexLiterals(re)}, true
	case syntax.OpLiteral, syntax.OpCharClass, syntax.OpPlus, syntax.OpRepeat:
		return []regexLits{extractRegexLiterals(re)}, true
	case syntax.OpCapture:
		if len(re.Sub) == 1 {
			return extractRegexDNF(re.Sub[0], maxBranches)
		}
		return []regexLits{{}}, true
	case syntax.OpAlternate:
		if len(re.Sub) == 0 {
			return nil, false
		}
		var union []regexLits
		for _, sub := range re.Sub {
			subDNF, ok := extractRegexDNF(sub, maxBranches)
			if !ok || len(union)+len(subDNF) > maxBranches {
				return nil, false
			}
			union = append(union, subDNF...)
		}
		return union, true
	case syntax.OpConcat:
		cur := []regexLits{{isExact: true}}
		for _, sub := range re.Sub {
			part, ok := extractRegexDNF(sub, maxBranches)
			if !ok || len(cur)*len(part) > maxBranches {
				return []regexLits{extractRegexLiterals(re)}, true
			}
			next := make([]regexLits, 0, len(cur)*len(part))
			for _, a := range cur {
				for _, b := range part {
					next = append(next, combineRegexLits(a, b))
				}
			}
			cur = next
		}
		return cur, true
	default:
		return []regexLits{{}}, true
	}
}

type regexLits struct {
	exact       string
	isExact     bool
	prefix      string
	suffix      string
	must        []string
	exactMust   []string
	startBound  regexBound
	endBound    regexBound
	prefixRight regexBound
	suffixLeft  regexBound
}

func regexMandatoryWordLiterals(q string) []string {
	if q == "" {
		return nil
	}
	re, err := syntax.Parse("(?im)"+q, syntax.Perl)
	if err != nil {
		return nil
	}
	re = re.Simplify()
	extracted := extractRegexLiterals(re)
	return selectRegexWordRuns(extracted.must)
}

func extractRegexLiterals(re *syntax.Regexp) regexLits {
	switch re.Op { //nolint:exhaustive // all other ops conservatively yield no mandatory literals
	case syntax.OpEmptyMatch:
		return regexLits{isExact: true}
	case syntax.OpBeginLine, syntax.OpBeginText:
		return regexLits{isExact: true, endBound: boundHard}
	case syntax.OpEndLine, syntax.OpEndText:
		return regexLits{isExact: true, startBound: boundHard}
	case syntax.OpWordBoundary:
		return regexLits{isExact: true, startBound: boundWordB, endBound: boundWordB}
	case syntax.OpLiteral:
		s := string(re.Rune)
		if s == "" {
			return regexLits{isExact: true}
		}
		fr, _ := utf8.DecodeRuneInString(s)
		lr, _ := utf8.DecodeLastRuneInString(s)
		var sb, eb regexBound
		if isRegexWordDelim(fr) {
			sb = boundHard
		}
		if isRegexWordDelim(lr) {
			eb = boundHard
		}
		return regexLits{
			exact:      s,
			isExact:    true,
			prefix:     s,
			suffix:     s,
			must:       nonEmptyStrings(s),
			exactMust:  collectBoundedWordRuns(s, boundNone, boundNone),
			startBound: sb,
			endBound:   eb,
		}
	case syntax.OpCharClass:
		if r, ok := singleFoldedClassRune(re.Rune); ok {
			s := string(r)
			return regexLits{
				exact:   s,
				isExact: true,
				prefix:  s,
				suffix:  s,
				must:    []string{s},
			}
		}
		if isNonWordCharClass(re.Rune) {
			return regexLits{startBound: boundHard, endBound: boundHard}
		}
		return regexLits{}
	case syntax.OpCapture:
		if len(re.Sub) == 1 {
			return extractRegexLiterals(re.Sub[0])
		}
		return regexLits{}
	case syntax.OpPlus:
		if len(re.Sub) == 1 {
			sub := extractRegexLiterals(re.Sub[0])
			return regexLits{
				prefix:      sub.prefix,
				suffix:      sub.suffix,
				must:        sub.must,
				exactMust:   sub.exactMust,
				startBound:  sub.startBound,
				endBound:    sub.endBound,
				prefixRight: sub.prefixRight,
				suffixLeft:  sub.suffixLeft,
			}
		}
		return regexLits{}
	case syntax.OpRepeat:
		if re.Min >= 1 && len(re.Sub) == 1 {
			sub := extractRegexLiterals(re.Sub[0])
			return regexLits{
				prefix:      sub.prefix,
				suffix:      sub.suffix,
				must:        sub.must,
				exactMust:   sub.exactMust,
				startBound:  sub.startBound,
				endBound:    sub.endBound,
				prefixRight: sub.prefixRight,
				suffixLeft:  sub.suffixLeft,
			}
		}
		return regexLits{}
	case syntax.OpConcat:
		cur := regexLits{isExact: true}
		for _, sub := range re.Sub {
			cur = combineRegexLits(cur, extractRegexLiterals(sub))
		}
		return cur
	case syntax.OpAlternate:
		if len(re.Sub) == 0 {
			return regexLits{}
		}
		branches := make([]regexLits, len(re.Sub))
		minStart := boundHard
		minEnd := boundHard
		hasEmptyLit := false
		for i, sub := range re.Sub {
			b := extractRegexLiterals(sub)
			if b.startBound < minStart {
				minStart = b.startBound
			}
			if b.endBound < minEnd {
				minEnd = b.endBound
			}
			if len(b.must) == 0 && b.prefix == "" && b.suffix == "" {
				hasEmptyLit = true
			}
			branches[i] = b
		}
		var sharedExact []string
		for _, em := range branches[0].exactMust {
			inAll := true
			for _, b := range branches[1:] {
				if !slices.Contains(b.exactMust, em) {
					inAll = false
					break
				}
			}
			if inAll && !slices.Contains(sharedExact, em) {
				sharedExact = append(sharedExact, em)
			}
		}
		if hasEmptyLit {
			return regexLits{
				exactMust:  sharedExact,
				startBound: minStart,
				endBound:   minEnd,
			}
		}
		lcp := branches[0].prefix
		lcs := branches[0].suffix
		for _, b := range branches[1:] {
			lcp = commonRunePrefix(lcp, b.prefix)
			lcs = commonRuneSuffix(lcs, b.suffix)
		}
		var shared []string
		if lcp != "" {
			shared = append(shared, lcp)
		}
		if lcs != "" {
			shared = append(shared, lcs)
		}
		firstRuns := collectSafeWordRuns(branches[0].must)
		for _, run := range firstRuns {
			inAll := true
			for _, b := range branches[1:] {
				found := false
				for _, m := range collectSafeWordRuns(b.must) {
					if strings.Contains(m, run) {
						found = true
						break
					}
				}
				if !found {
					inAll = false
					break
				}
			}
			if inAll {
				shared = append(shared, run)
			}
		}
		return regexLits{
			prefix:     lcp,
			suffix:     lcs,
			must:       shared,
			exactMust:  sharedExact,
			startBound: minStart,
			endBound:   minEnd,
		}
	default:
		return regexLits{}
	}
}

func singleFoldedClassRune(ranges []rune) (rune, bool) {
	if len(ranges) == 0 || len(ranges)%2 != 0 {
		return 0, false
	}
	var target rune
	count := 0
	for i := 0; i < len(ranges); i += 2 {
		lo, hi := ranges[i], ranges[i+1]
		if hi-lo > 4 {
			return 0, false
		}
		for r := lo; r <= hi; r++ {
			count++
			if count > 4 || !isSafeRegexWordRune(r) {
				return 0, false
			}
			low := query.LowerRune(r)
			if target == 0 {
				target = low
			} else if low != target {
				return 0, false
			}
		}
	}
	return target, target != 0
}

// isSafeRegexWordRune reports whether r is indexed as part of a word token by
// eachWord and has clean 1-to-1 case folding consistent with query.LowerRune.
func isSafeRegexWordRune(r rune) bool {
	if r < utf8.RuneSelf {
		return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-'
	}
	if cjkfold.Unspaced(r) {
		return false
	}
	if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
		return false
	}
	switch r {
	case 'ß', 'ẞ', 'İ', 'ı', 'ſ', 'K':
		return false
	}
	if r >= 0x1C80 && r <= 0x1C88 {
		return false
	}
	comp := nfcfold.Compose(string(r))
	return utf8.RuneCountInString(comp) == 1
}

func collectSafeWordRuns(lits []string) []string {
	var runs []string
	var buf []rune
	flush := func() {
		if len(buf) >= regexMinLiteralRunes {
			if len(buf) > regexMaxLiteralRunes {
				buf = buf[:regexMaxLiteralRunes]
			}
			runs = append(runs, string(buf))
		}
		buf = buf[:0]
	}
	for _, s := range lits {
		for _, r := range s {
			if isSafeRegexWordRune(r) {
				buf = append(buf, query.LowerRune(r))
			} else {
				flush()
			}
		}
		flush()
	}
	return runs
}

func selectRegexWordRuns(lits []string) []string {
	raw := collectSafeWordRuns(lits)
	if len(raw) == 0 {
		return nil
	}
	sort.Slice(raw, func(i, j int) bool {
		ri, rj := utf8.RuneCountInString(raw[i]), utf8.RuneCountInString(raw[j])
		if ri != rj {
			return ri > rj
		}
		return raw[i] < raw[j]
	})
	var kept []string
	for _, cand := range raw {
		redundant := false
		for _, prev := range kept {
			if strings.Contains(prev, cand) {
				redundant = true
				break
			}
		}
		if !redundant {
			kept = append(kept, cand)
			if len(kept) == regexMaxPrefilterTok {
				break
			}
		}
	}
	return kept
}

func isRegexWordDelim(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && !isMark(r) && !cjkfold.Unspaced(r)
}

func isNonWordCharClass(ranges []rune) bool {
	if len(ranges) == 0 || len(ranges)%2 != 0 {
		return false
	}
	for i := 0; i < len(ranges); i += 2 {
		lo, hi := ranges[i], ranges[i+1]
		if hi-lo > 128 {
			return false
		}
		for r := lo; r <= hi; r++ {
			if !isRegexWordDelim(r) {
				return false
			}
		}
	}
	return true
}

func isASCIIWordNoHyphen(run []rune) bool {
	for _, r := range run {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}

func collectBoundedWordRuns(s string, leftB, rightB regexBound) []string {
	if s == "" {
		return nil
	}
	var out []string
	var buf []rune
	byteLen := 0
	leftDelim := leftB
	flush := func(rightDelim regexBound) {
		if len(buf) >= regexMinLiteralRunes && len(buf) <= regexMaxLiteralRunes && byteLen <= 64 &&
			leftDelim != boundNone && rightDelim != boundNone {
			if (leftDelim == boundHard && rightDelim == boundHard) || isASCIIWordNoHyphen(buf) {
				tok := string(buf)
				if !slices.Contains(out, tok) {
					out = append(out, tok)
				}
			}
		}
		buf = buf[:0]
		byteLen = 0
		leftDelim = rightDelim
	}
	for _, r := range s {
		if isSafeRegexWordRune(r) {
			low := query.LowerRune(r)
			buf = append(buf, low)
			byteLen += utf8.RuneLen(low)
			continue
		}
		if isRegexWordDelim(r) {
			flush(boundHard)
		} else {
			flush(boundNone)
		}
	}
	flush(rightB)
	return out
}

func appendUniqueStrings(dst []string, extra ...string) []string {
	for _, s := range extra {
		if s != "" && !slices.Contains(dst, s) {
			dst = append(dst, s)
		}
	}
	return dst
}

func nonEmptyStrings(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func appendNonEmpty(base []string, extra ...string) []string {
	out := slices.Clone(base)
	for _, s := range extra {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func commonRunePrefix(a, b string) string {
	ra, rb := []rune(a), []rune(b)
	n := min(len(ra), len(rb))
	i := 0
	for i < n && query.LowerRune(ra[i]) == query.LowerRune(rb[i]) {
		i++
	}
	return string(ra[:i])
}

func commonRuneSuffix(a, b string) string {
	ra, rb := []rune(a), []rune(b)
	ia, ib := len(ra), len(rb)
	for ia > 0 && ib > 0 && query.LowerRune(ra[ia-1]) == query.LowerRune(rb[ib-1]) {
		ia--
		ib--
	}
	return string(ra[ia:])
}
