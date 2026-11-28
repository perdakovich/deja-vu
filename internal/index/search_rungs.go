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
	hit.posts, err = intersectPostings(dir, retrievalKeys(keys))
	if err != nil {
		return hit, nil, fmt.Errorf("postings: %w", err)
	}
	if len(hit.posts) > 0 {
		return hit, nil, nil
	}
	// grep expectation: "code" should find "opencode". Expand each query
	// token to all indexed tokens containing it (bucket directories only,
	// no record scan), then intersect.
	var variants map[string][]string
	bare, spelledApart := compoundQueryTokens(tokens(o.Query))

	hit.posts, variants, err = intersectSubstringPostingsDetailed(dir, bare)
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

// noPostingsLadder answers a query whose words matched no postings at all.
func noPostingsLadder(ranking *relevanceOnce, dir string, m Manifest, o query.Options) (SearchResult, error) {
	if res, done, err := wordLadder(ranking, dir, m, o); done {
		return res, err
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
	branches := regexPrefilterBranches(o.Query)
	if len(branches) == 0 {
		return nil, nil
	}
	metaByOrd := sessionMetaByOrd(m)
	var filtered []posting
	for _, bare := range branches {
		posts, _, err := intersectSubstringPostingsDetailed(dir, bare)
		if err != nil {
			return nil, fmt.Errorf("regex prefilter postings: %w", err)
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
	ss, err := scanRecords(dir, m, o, sortedUniqueOffsets(postingOffsets(filtered)))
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
		out := make([][]string, 0, len(dnf))
		allValid := true
		for _, branch := range dnf {
			runs := selectRegexWordRuns(branch.must)
			if len(runs) == 0 {
				allValid = false
				break
			}
			key := strings.Join(runs, "\x00")
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, runs)
		}
		if allValid && len(out) > 0 {
			return out
		}
	}
	if single := selectRegexWordRuns(extractRegexLiterals(re).must); len(single) > 0 {
		return [][]string{single}
	}
	return nil
}

func combineRegexLits(cur, part regexLits) regexLits {
	switch {
	case cur.isExact && part.isExact:
		joined := cur.exact + part.exact
		return regexLits{
			exact:   joined,
			isExact: true,
			prefix:  joined,
			suffix:  joined,
			must:    nonEmptyStrings(joined),
		}
	case cur.isExact:
		joined := cur.exact + part.prefix
		return regexLits{
			prefix: joined,
			suffix: part.suffix,
			must:   appendNonEmpty(part.must, cur.exact, joined),
		}
	case part.isExact:
		joined := cur.suffix + part.exact
		return regexLits{
			prefix: cur.prefix,
			suffix: joined,
			must:   appendNonEmpty(cur.must, part.exact, joined),
		}
	default:
		bridge := cur.suffix + part.prefix
		combined := make([]string, 0, len(cur.must)+len(part.must)+1)
		combined = append(combined, cur.must...)
		combined = append(combined, part.must...)
		return regexLits{
			prefix: cur.prefix,
			suffix: part.suffix,
			must:   appendNonEmpty(combined, bridge),
		}
	}
}

func extractRegexDNF(re *syntax.Regexp, maxBranches int) ([]regexLits, bool) {
	switch re.Op { //nolint:exhaustive // all other ops yield a single empty-literal clause
	case syntax.OpEmptyMatch:
		return []regexLits{{isExact: true}}, true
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
	exact   string
	isExact bool
	prefix  string
	suffix  string
	must    []string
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
	case syntax.OpLiteral:
		s := string(re.Rune)
		return regexLits{
			exact:   s,
			isExact: true,
			prefix:  s,
			suffix:  s,
			must:    nonEmptyStrings(s),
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
				prefix: sub.prefix,
				suffix: sub.suffix,
				must:   sub.must,
			}
		}
		return regexLits{}
	case syntax.OpRepeat:
		if re.Min >= 1 && len(re.Sub) == 1 {
			sub := extractRegexLiterals(re.Sub[0])
			return regexLits{
				prefix: sub.prefix,
				suffix: sub.suffix,
				must:   sub.must,
			}
		}
		return regexLits{}
	case syntax.OpConcat:
		cur := regexLits{isExact: true}
		for _, sub := range re.Sub {
			part := extractRegexLiterals(sub)
			switch {
			case cur.isExact && part.isExact:
				joined := cur.exact + part.exact
				cur = regexLits{
					exact:   joined,
					isExact: true,
					prefix:  joined,
					suffix:  joined,
					must:    nonEmptyStrings(joined),
				}
			case cur.isExact:
				joined := cur.exact + part.prefix
				cur = regexLits{
					prefix: joined,
					suffix: part.suffix,
					must:   appendNonEmpty(part.must, cur.exact, joined),
				}
			case part.isExact:
				joined := cur.suffix + part.exact
				cur = regexLits{
					prefix: cur.prefix,
					suffix: joined,
					must:   appendNonEmpty(cur.must, part.exact, joined),
				}
			default:
				bridge := cur.suffix + part.prefix
				combined := make([]string, 0, len(cur.must)+len(part.must)+1)
				combined = append(combined, cur.must...)
				combined = append(combined, part.must...)
				cur = regexLits{
					prefix: cur.prefix,
					suffix: part.suffix,
					must:   appendNonEmpty(combined, bridge),
				}
			}
		}
		return cur
	case syntax.OpAlternate:
		if len(re.Sub) == 0 {
			return regexLits{}
		}
		branches := make([]regexLits, len(re.Sub))
		for i, sub := range re.Sub {
			b := extractRegexLiterals(sub)
			if len(b.must) == 0 && b.prefix == "" && b.suffix == "" {
				return regexLits{}
			}
			branches[i] = b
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
			prefix: lcp,
			suffix: lcs,
			must:   shared,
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
