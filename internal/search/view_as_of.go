package search

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/cjkfold"
	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/query"
)

// ViewAsOf is the ranking read as of now: within a subject cluster — same
// logical scope, matching the same rare query subject terms, score parity, and
// deterministic supersession evidence (HEAD survival, config-slot mutation,
// gave-up repair, or IDF-squared subject coverage) — the latest authoritative
// session takes the cluster's lead slot and the superseded pass moves below it.
//
// Nothing is hidden: the earlier pass stays on the page with its label and
// the id of the session that replaced it. A query asking explicitly about the
// past (IsArchivalQuery) is left exactly as ranked.
func ViewAsOf(hits []Hit, queryStr string, now time.Time) []Hit {
	if len(hits) < 2 {
		return hits
	}
	if IsArchivalQuery(queryStr) {
		if hits[0].Superseded == "" {
			return hits
		}
		out := append([]Hit(nil), hits...)
		out[0].Superseded = ""
		out[0].SupersededBy = ""
		return out
	}
	out := append([]Hit(nil), hits...)
	markEarlierAttemptsAt(out, now)
	return promoteLatestInCluster(out, queryStr, now)
}

// viewAsOfStopwords are generic question/function words that never identify a
// specific subject cluster on their own.
var viewAsOfStopwords = map[string]bool{
	"what": true, "who": true, "where": true, "when": true, "which": true,
	"why": true, "how": true, "does": true, "did": true, "the": true,
	"and": true, "for": true, "with": true, "from": true, "that": true,
	"this": true, "have": true, "has": true, "are": true, "was": true,
	"were": true, "been": true, "into": true, "about": true, "your": true,
	"their": true, "they": true, "them": true, "some": true, "more": true,
	"than": true, "then": true, "will": true, "would": true, "could": true,
	"should": true, "can": true, "not": true, "but": true, "all": true,
	"any": true, "one": true, "two": true, "currently": true, "current": true,
	"now": true, "latest": true, "new": true, "still": true, "currently's": true,
	"tell": true, "show": true, "find": true, "give": true, "use": true,
	"using": true, "used": true, "make": true, "get": true, "set": true,
	"after": true, "most": true, "recent": true, "recently": true,
	"many": true, "much": true, "often": true, "long": true, "her": true,
	"his": true, "she": true, "him": true, "our": true, "its": true,
	"just": true, "also": true, "only": true, "very": true, "own": true,
	"like": true, "take": true, "took": true, "went": true, "going": true, "far": true,
}

func viewAsOfQueryTerms(q string) []string {
	raw := temporalWords(lower(q))
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, w := range raw {
		w = strings.Trim(w, "'\".,/\\-_")
		if utf8.RuneCountInString(w) < 3 || viewAsOfStopwords[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

var (
	reBracketDropped   = regexp.MustCompile(`(?i)\[(?:some output was dropped|output truncated)[^\]]*\]`)
	reToolTruncNotice  = regexp.MustCompile(`(?i)the tool'?s output was truncated[^\n]*`)
	reTaskDescPrefix   = regexp.MustCompile(`(?i)task description:\s*`)
	reBareHarnessTag   = regexp.MustCompile(`(?i)</?(?:task-notification|deja-recall|system-reminder)[^>]*>`)
	reConfigAssignSlot = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_.-]{2,48})\s*(?:=|:)\s*([^\s,;'"#()[\]{}]{1,64})`)
	reCLIFlagSlot      = regexp.MustCompile(`(?:^|[\s(])(--[a-z0-9][a-z0-9-]{1,40})(?:=|\s+)([^\s,;'"#()[\]{}]{1,64})`)
	rePortSlot         = regexp.MustCompile(`(?i)\bport\s*(?:=|:|to|on|is|at)?\s*(\d{2,5})\b`)
)

// harnessCloseTagPrefixes lists every closing tag handled by
// digest.StripClosedHarnessBlocks (harnessBlockTags + user_query + instructions).
var harnessCloseTagPrefixes = []string{
	"task-notification", "system-reminder", "teammate-message",
	"local-command-", "command-", "bash-",
	"environment_context", "user_instructions", "permissions instructions",
	"skill-context", "meta", "hook_result", "hook_context", "deja-recall",
	"attached_files", "additional_data", "user_query", "instructions",
}

func isASCIIString(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func hasPrefixFoldASCII(s, prefixLower string) bool {
	if len(s) < len(prefixLower) {
		return false
	}
	for i := range len(prefixLower) {
		if asciiLowerByte(s[i]) != prefixLower[i] {
			return false
		}
	}
	return true
}

// indexFoldASCII finds needleLower (pure lowercase ASCII) in s ignoring ASCII
// case without allocating a lowercased copy of s. Uses SIMD strings.IndexByte
// bounded to the next lowercase hit so rare letters skip kilobytes per call
// and frequent letters never rescan the tail for uppercase.
func indexFoldASCII(s, needleLower string) int {
	n := len(needleLower)
	if n == 0 {
		return 0
	}
	if n > len(s) {
		return -1
	}
	first := needleLower[0]
	isLetter := first >= 'a' && first <= 'z'
	hiFirst := first - ('a' - 'A')
	limit := len(s) - n
	off := 0
	for off <= limit {
		window := s[off : limit+1]
		var step int
		if isLetter {
			loIdx := strings.IndexByte(window, first)
			if loIdx == 0 {
				step = 0
			} else {
				hiWindow := window
				if loIdx > 0 {
					hiWindow = window[:loIdx]
				}
				hiIdx := strings.IndexByte(hiWindow, hiFirst)
				if hiIdx >= 0 {
					step = hiIdx
				} else if loIdx >= 0 {
					step = loIdx
				} else {
					return -1
				}
			}
		} else {
			step = strings.IndexByte(window, first)
			if step < 0 {
				return -1
			}
		}
		i := off + step
		matched := true
		for j := 1; j < n; j++ {
			if asciiLowerByte(s[i+j]) != needleLower[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
		off = i + 1
	}
	return -1
}

func containsFoldASCII(s, needleLower string) bool {
	return indexFoldASCII(s, needleLower) >= 0
}

// containsWordPrefixFoldASCII matches textContainsWordPrefix(lower(s), prefixLower)
// for pure lowercase ASCII prefixLower without allocating a lowercased copy of s.
func containsWordPrefixFoldASCII(s, prefixLower string) bool {
	if prefixLower == "" {
		return false
	}
	off := 0
	for off < len(s) {
		idx := indexFoldASCII(s[off:], prefixLower)
		if idx < 0 {
			return false
		}
		pos := off + idx
		if pos == 0 {
			return true
		}
		if b := s[pos-1]; b < utf8.RuneSelf {
			if !isASCIIAlphaNum(b) {
				return true
			}
		} else {
			prev, _ := utf8.DecodeLastRuneInString(s[:pos])
			if !unicode.IsLetter(prev) && !unicode.IsDigit(prev) {
				return true
			}
		}
		off = pos + len(prefixLower)
	}
	return false
}

func mayHaveClosedHarnessBlock(s string) bool {
	off := 0
	for off < len(s) {
		idx := strings.Index(s[off:], "</")
		if idx < 0 {
			return false
		}
		p := off + idx + 2
		for p < len(s) && (s[p] == ' ' || s[p] == '\t') {
			p++
		}
		rem := s[p:]
		for _, tag := range harnessCloseTagPrefixes {
			if hasPrefixFoldASCII(rem, tag) {
				return true
			}
		}
		off = p
	}
	return false
}

func mayHaveBareHarnessTag(s string) bool {
	off := 0
	for off < len(s) {
		idx := strings.IndexByte(s[off:], '<')
		if idx < 0 {
			return false
		}
		p := off + idx + 1
		if p < len(s) && s[p] == '/' {
			p++
		}
		rem := s[p:]
		if hasPrefixFoldASCII(rem, "task-notification") ||
			hasPrefixFoldASCII(rem, "deja-recall") ||
			hasPrefixFoldASCII(rem, "system-reminder") {
			return true
		}
		off = p
	}
	return false
}

func mayHaveSnippetBoilerplate(s string) bool {
	if s == "" {
		return false
	}
	if strings.IndexByte(s, '<') >= 0 && (mayHaveClosedHarnessBlock(s) || mayHaveBareHarnessTag(s)) {
		return true
	}
	if strings.IndexByte(s, '[') >= 0 &&
		(containsFoldASCII(s, "some output was dropped") || containsFoldASCII(s, "output truncated")) {
		return true
	}
	if containsFoldASCII(s, "output was truncated") {
		return true
	}
	return containsFoldASCII(s, "task description:")
}

// stripSnippetBoilerplate removes harness truncation and wrapper notices before
// token overlap or subject extraction so boilerplate never inflates or masks
// real semantic overlap.
func stripSnippetBoilerplate(s string) string {
	if s == "" {
		return ""
	}
	if strings.IndexByte(s, '<') >= 0 {
		if mayHaveClosedHarnessBlock(s) {
			s = digest.StripClosedHarnessBlocks(s)
		}
		if mayHaveBareHarnessTag(s) {
			s = reBareHarnessTag.ReplaceAllString(s, " ")
		}
	}
	if strings.IndexByte(s, '[') >= 0 &&
		(containsFoldASCII(s, "some output was dropped") || containsFoldASCII(s, "output truncated")) {
		s = reBracketDropped.ReplaceAllString(s, " ")
	}
	if containsFoldASCII(s, "output was truncated") {
		s = reToolTruncNotice.ReplaceAllString(s, " ")
	}
	if containsFoldASCII(s, "task description:") {
		s = reTaskDescPrefix.ReplaceAllString(s, " ")
	}
	return s
}

func snippetWordSetFromClean(cleanSnips, lowSnips []string) map[string]bool {
	set := map[string]bool{}
	for idx, low := range lowSnips {
		for raw := range strings.FieldsSeq(low) {
			w := strings.TrimFunc(raw, func(r rune) bool {
				return unicode.IsPunct(r) || unicode.IsSymbol(r)
			})
			if w == "" || viewAsOfStopwords[w] {
				continue
			}
			rc := utf8.RuneCountInString(w)
			if rc >= 3 || (rc >= 2 && strings.ContainsFunc(w, unicode.IsDigit)) {
				set[w] = true
			}
		}
		for _, b := range cjkfold.Bigrams(cleanSnips[idx]) {
			set[b] = true
		}
	}
	return set
}

func snippetWordSet(h Hit) map[string]bool {
	if len(h.Snippets) == 0 {
		return map[string]bool{}
	}
	cleanSnips := make([]string, len(h.Snippets))
	lowSnips := make([]string, len(h.Snippets))
	for i, sn := range h.Snippets {
		c := stripSnippetBoilerplate(sn)
		cleanSnips[i] = c
		lowSnips[i] = lower(c)
	}
	return snippetWordSetFromClean(cleanSnips, lowSnips)
}

// viewAsOfStem computes a conservative ASCII word stem for >=5-char English
// words so inflected forms ("moved"/"move", "purchased"/"purchase",
// "bikes"/"bike", "relocation"/"relocated") match the same subject anchor.
func viewAsOfStem(term string) string {
	if len(term) < 5 {
		return ""
	}
	for i := range len(term) {
		c := term[i]
		if c < 'a' || c > 'z' {
			return ""
		}
	}
	if len(term) == 5 && strings.HasSuffix(term, "ed") {
		return term[:4]
	}
	for _, suf := range []string{"ation", "tion", "ing", "ied", "ed", "es"} {
		if strings.HasSuffix(term, suf) {
			stem := term[:len(term)-len(suf)]
			if suf == "ied" && len(stem) >= 3 {
				return stem + "y"
			}
			if len(stem) >= 4 {
				return stem
			}
		}
	}
	if strings.HasSuffix(term, "s") && !strings.HasSuffix(term, "ss") && !strings.HasSuffix(term, "us") && !strings.HasSuffix(term, "is") {
		if len(term)-1 >= 4 {
			return term[:len(term)-1]
		}
	}
	if strings.HasSuffix(term, "e") && len(term) >= 6 {
		return term[:len(term)-1]
	}
	return ""
}

func textContainsWordPrefix(low, prefix string) bool {
	if prefix == "" {
		return false
	}
	off := 0
	for off < len(low) {
		idx := strings.Index(low[off:], prefix)
		if idx < 0 {
			return false
		}
		pos := off + idx
		if pos == 0 {
			return true
		}
		prev, _ := utf8.DecodeLastRuneInString(low[:pos])
		if !unicode.IsLetter(prev) && !unicode.IsDigit(prev) {
			return true
		}
		off = pos + len(prefix)
	}
	return false
}

type queryTermSpec struct {
	term       string
	stem       string
	stemPrefix bool
	ascii      bool
	cjkFolded  string
	checkCJK   bool
}

func buildQueryTermSpecs(qTerms []string) []queryTermSpec {
	specs := make([]queryTermSpec, len(qTerms))
	for i, t := range qTerms {
		ascii := isASCIIString(t)
		var ft string
		var checkCJK bool
		if !ascii {
			ft = cjkfold.String(t)
			checkCJK = ft != t || cjkfold.HasCJK(t)
		}
		stem := viewAsOfStem(t)
		specs[i] = queryTermSpec{
			term:       t,
			stem:       stem,
			stemPrefix: stem != "" && strings.HasPrefix(t, stem),
			ascii:      ascii,
			cjkFolded:  ft,
			checkCJK:   checkCJK,
		}
	}
	return specs
}

// evalHitQueryTerms evaluates all query terms for one hit in a single pass
// over precomputed lowered snippets and (only for terms still unmatched) a
// single pass over h.Session.Messages with zero-alloc SIMD ASCII scanning.
func evalHitQueryTerms(h Hit, lowSnips []string, specs []queryTermSpec) map[string]bool {
	m := make(map[string]bool, len(specs))
	rem := make([]queryTermSpec, 0, len(specs))
	for _, sp := range specs {
		matched := false
		for _, ls := range lowSnips {
			if strings.Contains(ls, sp.term) || (sp.stem != "" && textContainsWordPrefix(ls, sp.stem)) {
				matched = true
				break
			}
		}
		if matched {
			m[sp.term] = true
		} else {
			rem = append(rem, sp)
		}
	}
	if len(rem) == 0 || len(h.Session.Messages) == 0 {
		return m
	}
	for _, msg := range h.Session.Messages {
		if len(rem) == 0 {
			break
		}
		txt := msg.Text
		if txt == "" {
			continue
		}
		var lowMsg, cjkMsg, cleanMsg string
		var lowReady, cjkReady, cleanReady bool
		var hasCloseTag, closeTagChecked bool
		isWrote := msg.Role == "wrote"
		nextRem := rem[:0]
		for _, sp := range rem {
			hit := false
			stemPresent := true
			if sp.ascii {
				if sp.stemPrefix {
					// When stem is a prefix of term (all ASCII stems except -ied -> -y),
					// a single scan for stem short-circuits both exact and stem checks
					// when absent from txt.
					if !containsFoldASCII(txt, sp.stem) {
						stemPresent = false
					} else {
						hit = containsFoldASCII(txt, sp.term)
					}
				} else {
					hit = containsFoldASCII(txt, sp.term)
				}
			} else {
				if !lowReady {
					lowMsg = lower(txt)
					lowReady = true
				}
				if strings.Contains(lowMsg, sp.term) {
					hit = true
				} else if sp.checkCJK {
					if !cjkReady {
						cjkMsg = cjkfold.String(lowMsg)
						cjkReady = true
					}
					hit = strings.Contains(cjkMsg, sp.cjkFolded)
				}
			}
			if !hit && !isWrote && sp.stem != "" {
				// Only inspect boilerplate when raw txt actually contains the stem
				// (or has a closing harness tag `</` whose removal could join words).
				needCheck := stemPresent
				if !needCheck {
					if !closeTagChecked {
						hasCloseTag = strings.Contains(txt, "</")
						closeTagChecked = true
					}
					needCheck = hasCloseTag
				}
				if needCheck {
					if !cleanReady && mayHaveSnippetBoilerplate(txt) {
						cleanMsg = stripSnippetBoilerplate(txt)
						cleanReady = true
					}
					if cleanReady {
						hit = containsWordPrefixFoldASCII(cleanMsg, sp.stem)
					} else if stemPresent {
						hit = containsWordPrefixFoldASCII(txt, sp.stem)
					}
				}
			}
			if hit {
				m[sp.term] = true
			} else {
				nextRem = append(nextRem, sp)
			}
		}
		rem = nextRem
	}
	return m
}

func isWebChatHarness(h string) bool {
	return h == "gemini-web" || h == "ai-mode"
}

func sameProjectOrTarget(a, b model.Session) bool {
	if a.Project != "" && b.Project != "" {
		if a.Project == b.Project ||
			query.ProjectInScope(a.Project, b.Project) ||
			query.ProjectInScope(b.Project, a.Project) {
			return true
		}
	}
	return sharedTouchedTarget(a, b)
}

// sameSupersessionScope reports whether cand is in the same logical scope to
// supersede stale. Never crosses notes, rejected candidates, or separate
// gemini-web / ai-mode chats; supports cross-worktree ProjectInScope and
// shared touched files, and permits empty-project sessions only when query
// terms are present.
func sameSupersessionScope(stale, cand model.Session, hasQueryTerms bool) bool {
	if stale.Harness == notesHarness || cand.Harness == notesHarness {
		return false
	}
	if humanFirstBucket(cand) > humanFirstBucket(stale) {
		return false
	}
	if (isWebChatHarness(stale.Harness) || isWebChatHarness(cand.Harness)) && stale.ID != cand.ID {
		return false
	}
	if stale.Project != "" && cand.Project != "" {
		return sameProjectOrTarget(stale, cand)
	}
	if stale.Project == "" && cand.Project == "" {
		return hasQueryTerms
	}
	return sharedTouchedTarget(stale, cand)
}

var technicalConfigKeys = map[string]bool{
	"port": true, "host": true, "timeout": true, "limit": true, "retries": true,
	"model": true, "backend": true, "workers": true, "concurrency": true,
	"mode": true, "threshold": true, "budget": true, "interval": true,
	"ttl": true, "memory": true, "threads": true, "batch": true, "quota": true,
	"endpoint": true, "url": true, "version": true, "image": true, "tag": true,
	"branch": true, "driver": true, "provider": true, "engine": true,
	"tier": true, "level": true, "format": true, "policy": true, "strategy": true,
	"profile": true, "region": true, "zone": true, "cluster": true,
	"namespace": true, "queue": true, "topic": true, "channel": true,
	"schedule": true, "cron": true, "bind": true, "listen": true, "addr": true,
	"address": true, "socket": true, "path": true, "dir": true, "root": true,
	"prefix": true, "suffix": true, "size": true, "cap": true, "max": true,
	"min": true, "rate": true, "window": true, "delay": true, "backoff": true,
	"jitter": true,
}

func isTechnicalSlotKey(raw string) bool {
	if technicalConfigKeys[strings.ToLower(raw)] {
		return true
	}
	hasUpper, hasLower := false, false
	for _, r := range raw {
		if r == '_' || r == '.' || r == '-' {
			return true
		}
		if r >= 'A' && r <= 'Z' {
			hasUpper = true
		} else if r >= 'a' && r <= 'z' {
			hasLower = true
		}
	}
	// ALL_CAPS or camelCase technical identifier (not plain Title-cased prose like "Summary").
	if hasUpper && !hasLower && len(raw) >= 3 {
		return true
	}
	if hasUpper && hasLower {
		for _, r := range raw[1:] {
			if r >= 'A' && r <= 'Z' {
				return true
			}
		}
	}
	return false
}

func addSlot(dst map[string]map[string]bool, k, v string) {
	k = strings.ToLower(strings.TrimSpace(k))
	v = strings.ToLower(strings.Trim(strings.TrimSpace(v), `"'`+"`"))
	if k == "" || v == "" || viewAsOfStopwords[v] || strings.HasPrefix(v, "-") {
		return
	}
	if dst[k] == nil {
		dst[k] = map[string]bool{}
	}
	dst[k][v] = true
}

func extractSlotsFromCleanText(dst map[string]map[string]bool, text string) {
	if len(text) > 16384 {
		text = text[:16384]
	}
	for _, m := range rePortSlot.FindAllStringSubmatch(text, 16) {
		addSlot(dst, "port", m[1])
	}
	for _, m := range reCLIFlagSlot.FindAllStringSubmatch(text, 24) {
		addSlot(dst, m[1], m[2])
	}
	for _, m := range reConfigAssignSlot.FindAllStringSubmatch(text, 32) {
		if isTechnicalSlotKey(m[1]) {
			addSlot(dst, m[1], m[2])
		}
	}
}

func extractSlotsFromText(dst map[string]map[string]bool, text string) {
	extractSlotsFromCleanText(dst, stripSnippetBoilerplate(text))
}

func extractConfigSlotsWithCleanSnips(h Hit, cleanSnips []string) map[string]map[string]bool {
	slots := map[string]map[string]bool{}
	for _, sn := range cleanSnips {
		extractSlotsFromCleanText(slots, sn)
	}
	budget := 32768
	for _, m := range h.Session.Messages {
		if m.Role == "wrote" || budget <= 0 {
			continue
		}
		txt := m.Text
		if len(txt) > budget {
			txt = txt[:budget]
		}
		budget -= len(txt)
		extractSlotsFromText(slots, txt)
	}
	return slots
}

func hasConfigSlotMutation(a, b map[string]map[string]bool) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for k, avs := range a {
		bvs, ok := b[k]
		if !ok || len(bvs) == 0 {
			continue
		}
		newVal := false
		for bv := range bvs {
			if !avs[bv] {
				newVal = true
				break
			}
		}
		oldReplaced := false
		for av := range avs {
			if !bvs[av] {
				oldReplaced = true
				break
			}
		}
		if newVal && oldReplaced {
			return true
		}
	}
	return false
}

var failedCommandCues = []string{
	"exit status ", "exit code ", "failed:", "panic:", "error:", "returned non-zero", "command failed",
}

func sessionHasFailedCommand(s model.Session) bool {
	if s.GaveUp {
		return true
	}
	for _, m := range s.Messages {
		if m.Role != "command" && m.Role != roleToolOutput {
			continue
		}
		txt := m.Text
		if containsFoldASCII(txt, "exit status 0") || containsFoldASCII(txt, "exit code 0") {
			continue
		}
		for _, cue := range failedCommandCues {
			if containsFoldASCII(txt, cue) {
				return true
			}
		}
	}
	return false
}

func sessionHasSettledRepair(s model.Session) bool {
	if s.GaveUp {
		return false
	}
	return decidesSomething(s)
}

var stateUpdateCues = []string{
	"switched to", "moved to", "changed to", "updated to", "migrated to",
	"replaced with", "now uses", "now using", "now listens", "now runs",
	"instead of", "no longer", "settled on", "recently", "relocated",
	"purchased", "upgraded to", "pinned to", "fixed by", "resolved by",
	"переехал", "переехали", "переключились", "поменяли", "обновили",
	"заменили", "теперь ", "сейчас ", "в итоге",
}

func hasStateUpdateCueInLowSnips(lowSnips []string) bool {
	for _, low := range lowSnips {
		for _, cue := range stateUpdateCues {
			if strings.Contains(low, cue) {
				return true
			}
		}
	}
	return false
}

func hasCurrentStateCue(q string) bool {
	low := lower(q)
	words := temporalWords(low)
	for _, w := range words {
		if currentStateWords[w] {
			return true
		}
	}
	joined := " " + strings.Join(words, " ") + " "
	for _, p := range currentStatePhrases {
		if strings.Contains(joined, " "+p+" ") {
			return true
		}
	}
	for _, p := range presentStateQuestionFrames {
		if strings.Contains(joined, " "+p+" ") {
			return true
		}
	}
	if strings.Contains(joined, " how many ") && (strings.Contains(joined, " have i ") || strings.Contains(joined, " do i ") || strings.Contains(joined, " am i ") || strings.Contains(joined, " did i ") || strings.Contains(joined, " my ")) {
		return true
	}
	return false
}

type viewAsOfHitCache struct {
	cleanSnips            []string
	lowSnips              []string
	snips                 map[string]bool
	holds                 map[string]bool
	slots                 map[string]map[string]bool
	slotsComputed         bool
	stateCue              bool
	stateCueComputed      bool
	failedCmd             bool
	failedCmdComputed     bool
	settledRepair         bool
	settledRepairComputed bool
}

// promoteLatestInCluster promotes the newest authoritative superseder into the
// leading slot held by an earlier pass it directly supersedes across 4
// deterministic channels (HEAD survival, config-slot mutation, gave-up repair,
// and IDF-squared subject coverage).
func promoteLatestInCluster(hits []Hit, queryStr string, now time.Time) []Hit {
	n := min(len(hits), earlierAttemptWindow)
	qTerms := viewAsOfQueryTerms(queryStr)
	qSpecs := buildQueryTermSpecs(qTerms)
	repoRoot := cwdRepo()
	queryHasCurrCue := hasCurrentStateCue(queryStr)

	// Precompute per-hit cleaned/lowered snippets, word sets, query term
	// membership, and page-local DF in a single pass; config slots, state cues,
	// and repair/failure signals are memoized lazily per hit.
	df := make(map[string]int, len(qTerms))
	cache := make([]viewAsOfHitCache, n)
	slotAt := func(idx int) map[string]map[string]bool {
		c := &cache[idx]
		if !c.slotsComputed {
			c.slots = extractConfigSlotsWithCleanSnips(hits[idx], c.cleanSnips)
			c.slotsComputed = true
		}
		return c.slots
	}
	stateCueAt := func(idx int) bool {
		c := &cache[idx]
		if !c.stateCueComputed {
			c.stateCue = hasStateUpdateCueInLowSnips(c.lowSnips)
			c.stateCueComputed = true
		}
		return c.stateCue
	}
	failedCmdAt := func(idx int) bool {
		c := &cache[idx]
		if !c.failedCmdComputed {
			c.failedCmd = sessionHasFailedCommand(hits[idx].Session)
			c.failedCmdComputed = true
		}
		return c.failedCmd
	}
	settledRepairAt := func(idx int) bool {
		c := &cache[idx]
		if !c.settledRepairComputed {
			c.settledRepair = sessionHasSettledRepair(hits[idx].Session)
			c.settledRepairComputed = true
		}
		return c.settledRepair
	}
	for i := range n {
		snipsLen := len(hits[i].Snippets)
		cleanSnips := make([]string, snipsLen)
		lowSnips := make([]string, snipsLen)
		for k, sn := range hits[i].Snippets {
			cleaned := stripSnippetBoilerplate(sn)
			cleanSnips[k] = cleaned
			lowSnips[k] = lower(cleaned)
		}
		cache[i].cleanSnips = cleanSnips
		cache[i].lowSnips = lowSnips
		cache[i].snips = snippetWordSetFromClean(cleanSnips, lowSnips)
		if len(qSpecs) > 0 {
			m := evalHitQueryTerms(hits[i], lowSnips, qSpecs)
			for t := range m {
				df[t]++
			}
			cache[i].holds = m
		}
	}

	termWeight := make(map[string]float64, len(qTerms))
	for _, t := range qTerms {
		termWeight[t] = math.Log(1 + float64(n+1)/(float64(df[t])+0.5))
	}

	// Sort qTerms rarest-first so index 0..1 name the query's identifying entity.
	if len(qTerms) > 1 {
		sort.SliceStable(qTerms, func(a, b int) bool {
			if df[qTerms[a]] != df[qTerms[b]] {
				return df[qTerms[a]] < df[qTerms[b]]
			}
			return utf8.RuneCountInString(qTerms[a]) > utf8.RuneCountInString(qTerms[b])
		})
	}
	specificDFCap := max(3, n/2)

	supersedes := func(i, j int, staleMatched []string) bool {
		stale, cand := hits[i], hits[j]
		if cand.Session.Harness == notesHarness || stale.Session.Harness == notesHarness {
			return false
		}
		if cand.Lifecycle == model.LifecycleRejected || cand.Session.Lifecycle == model.LifecycleRejected {
			return false
		}
		if !sameSupersessionScope(stale.Session, cand.Session, len(qTerms) > 0) {
			return false
		}
		if !cand.Session.Updated.After(stale.Session.Updated.Add(supersedeGap)) {
			return false
		}
		if cand.Session.Updated.After(now) && cand.Session.Updated.UTC().Format("2006-01-02") != now.UTC().Format("2006-01-02") {
			return false
		}
		ov := snippetOverlap(cache[i].snips, cache[j].snips)
		sharedFile := sharedTouchedTarget(stale.Session, cand.Session)
		markedByCand := stale.SupersededBy != "" && stale.SupersededBy == cand.Session.ID

		// Score & marathon parity gate (relaxed for concise updates vs verbose marathons;
		// TierRelevance uses countdown ranks as Score, so allow top-10 relevance candidates).
		hasStateCue := queryHasCurrCue || stateCueAt(j)
		if j > i {
			if stale.Tier == TierRelevance {
				if j >= min(10, n) {
					return false
				}
			} else if stale.Score > 0 && cand.Score < 0.35*stale.Score {
				return false
			}
			if stale.LexRaw > 0 && cand.LexRaw > 0 && cand.LexRaw < 0.25*stale.LexRaw && (stale.Tier != TierRelevance || !hasStateCue) {
				return false
			}
		}

		// Rare query-subject parity & IDF-squared coverage.
		subjCov := 1.0
		evalTerms := staleMatched
		if len(qTerms) > 0 {
			if len(staleMatched) == 0 {
				return false
			}
			// Page-local df[t] == 1 terms belong to zero other hits on the page;
			// when staleMatched already carries a shareable specific anchor
			// (2 <= df[t] <= specificDFCap and df[t] < n), evaluate rare-anchor
			// coverage over shareable terms (df >= 2) so an extra unshareable
			// modifier on stale does not self-lock every candidate. When no
			// shareable specific anchor exists (e.g. Figaro vs Gatsby where only
			// generic boilerplate has df >= 2), keep all staleMatched terms so
			// rareOK blocks unrelated boilerplate sessions.
			hasShareableSpecific := false
			for _, t := range staleMatched {
				if df[t] >= 2 && df[t] <= specificDFCap && df[t] < n {
					hasShareableSpecific = true
					break
				}
			}
			if hasShareableSpecific {
				filtered := make([]string, 0, len(staleMatched))
				for _, t := range staleMatched {
					if df[t] >= 2 {
						filtered = append(filtered, t)
					}
				}
				evalTerms = filtered
			}
			hasSpecific := false
			matchedCount := 0
			var numW2, denW2 float64
			for _, t := range evalTerms {
				w2 := termWeight[t] * termWeight[t]
				denW2 += w2
				if cache[j].holds[t] {
					matchedCount++
					numW2 += w2
					if df[t] <= specificDFCap {
						hasSpecific = true
					}
				}
			}
			if !hasSpecific && matchedCount == len(evalTerms) {
				for _, t := range evalTerms {
					if df[t] < n {
						hasSpecific = true
						break
					}
				}
				// On TierExact / Strict retrieval every hit on the page holds
				// every query term by construction (df[t] == n); allow promotion
				// only when strong same-ground evidence exists (high snippet
				// overlap >= 0.55 or verified HEAD line replacement) so a newer
				// session that merely touched a common file cannot displace a
				// sharper older answer.
				if !hasSpecific && len(evalTerms) > 0 &&
					(stale.Tier == TierExact || stale.Strict) && (cand.Tier == TierExact || cand.Strict) &&
					(ov >= 0.55 || headSupersedes(stale.Session, cand.Session, repoRoot)) {
					hasSpecific = true
				}
			}
			rareOK := cache[j].holds[evalTerms[0]] || (len(evalTerms) >= 3 && cache[j].holds[evalTerms[1]] && matchedCount >= len(evalTerms)-1)
			if !rareOK || !hasSpecific {
				return false
			}
			if denW2 > 0 {
				subjCov = numW2 / denW2
			}
		}

		if stale.Tier == TierRelevance && !queryHasCurrCue && !sharedFile && !(ov >= 0.60 && subjCov >= 0.85) {
			return false
		}

		// Channel 1: RoleWrote HEAD line-survival replacement.
		if headSupersedes(stale.Session, cand.Session, repoRoot) {
			return true
		}
		// Channel 2: Config Key=Value / --flag / port N slot mutation.
		if hasConfigSlotMutation(slotAt(i), slotAt(j)) && (ov > 0 || sharedFile || len(staleMatched) > 0) {
			return true
		}
		// Channel 3: Failing / GaveUp session -> verified repair.
		if stale.Session.GaveUp && !cand.Session.GaveUp && (sharedFile || ov >= 0.12 || len(staleMatched) >= 1) {
			return true
		}
		if (sharedFile || ov >= 0.15) && failedCmdAt(i) && settledRepairAt(j) {
			return true
		}
		// Channel 4: IDF-squared subject-anchor coverage + content/state gate.
		if subjCov >= 0.85 {
			if ov >= 0.45 {
				return true
			}
			if ov >= 0.15 && sharedFile {
				return true
			}
			if hasStateCue && (ov >= 0.12 || (stale.Tier == TierRelevance && j < min(6, n) && ov >= 0.05)) {
				return true
			}
		}
		if markedByCand && ov >= 0.60 && subjCov >= 0.85 && (stale.Score <= 0 || cand.Score >= 0.50*stale.Score) {
			return true
		}
		if hasStateCue && stale.Tier == TierRelevance && j < min(3, n) && len(evalTerms) >= 3 && subjCov >= 0.60 && ov >= 0.05 {
			return true
		}
		return false
	}

	// Track sessions already promoted so we never oscillate.
	promoted := make(map[string]bool, n)
	for i := range n {
		stale := hits[i]
		if stale.Session.Harness == notesHarness {
			continue
		}
		if stale.Session.Project == "" && len(qTerms) == 0 {
			continue
		}

		// Collect query terms held by stale (already ordered rarest-first).
		var staleMatched []string
		for _, t := range qTerms {
			if cache[i].holds[t] {
				staleMatched = append(staleMatched, t)
			}
		}

		// Label hits superseded by an already-higher-ranked session (j < i)
		// without moving them, so chains and settled orders carry SupersededBy.
		bestAbove := -1
		for j := 0; j < i; j++ {
			if !supersedes(i, j, staleMatched) {
				continue
			}
			if bestAbove < 0 || hits[j].Session.Updated.After(hits[bestAbove].Session.Updated) {
				bestAbove = j
			}
		}
		if bestAbove >= 0 {
			hits[i].Superseded = hits[bestAbove].Session.Updated.Local().Format("2006-01-02")
			hits[i].SupersededBy = hits[bestAbove].Session.ID
		}

		if promoted[clusterID(stale.Session.Project, stale.Session.ID)] {
			continue
		}

		bestIdx := -1
		for j := i + 1; j < n; j++ {
			if !supersedes(i, j, staleMatched) {
				continue
			}
			if bestIdx < 0 || hits[j].Session.Updated.After(hits[bestIdx].Session.Updated) {
				bestIdx = j
			}
		}
		if bestIdx < 0 {
			continue
		}
		latest := hits[bestIdx]
		stale = hits[i]
		if bestAbove >= 0 && hits[bestAbove].Session.Updated.After(latest.Session.Updated) {
			stale.Superseded = hits[bestAbove].Session.Updated.Local().Format("2006-01-02")
			stale.SupersededBy = hits[bestAbove].Session.ID
		} else {
			stale.Superseded = latest.Session.Updated.Local().Format("2006-01-02")
			stale.SupersededBy = latest.Session.ID
		}
		hiScore, loScore := stale.Score, latest.Score
		if latest.Score > hiScore {
			hiScore, loScore = latest.Score, stale.Score
		}
		if bestIdx > i+1 && loScore > hits[bestIdx-1].Score {
			loScore = hits[bestIdx-1].Score
		}
		hiLex, loLex := stale.LexRaw, latest.LexRaw
		if latest.LexRaw > hiLex {
			hiLex, loLex = latest.LexRaw, stale.LexRaw
		}
		latest.Score, latest.LexRaw = hiScore, hiLex
		stale.Score, stale.LexRaw = loScore, loLex
		hits[i] = latest
		hits[bestIdx] = stale
		cache[i], cache[bestIdx] = cache[bestIdx], cache[i]
		promoted[clusterID(latest.Session.Project, latest.Session.ID)] = true
	}
	// In ViewAsOf mode, a hit should only carry "[earlier attempt]" when its
	// named superseder actually ranks above it (k < i). Clearing downward-
	// pointing marks left over from markEarlierAttemptsAt (where the candidate
	// below failed promoteLatestInCluster's relevance/subject gates) prevents
	// Rank #1 or post-ranked hits from showing contradictory supersession flags.
	seenAbove := make(map[string]bool, n)
	for i := range n {
		if hits[i].Superseded != "" {
			if hits[i].SupersededBy == "" || !seenAbove[hits[i].SupersededBy] {
				hits[i].Superseded = ""
				hits[i].SupersededBy = ""
			}
		}
		seenAbove[hits[i].Session.ID] = true
		if hits[i].Session.OrigID != "" {
			seenAbove[hits[i].Session.OrigID] = true
		}
	}
	return hits
}

func clusterID(project, id string) string { return project + "\x00" + id }

// archivalWords are explicit bilingual past-state anchors. Bare past-tense
// auxiliaries ("did", "was", "were", "had", "why", "when") are excluded because
// current-state questions routinely use them ("Where did Rachel move to?").
var archivalWords = map[string]bool{
	// English
	"previous": true, "previously": true, "before": true, "originally": true,
	"original": true, "earlier": true, "earliest": true, "old": true,
	"older": true, "oldest": true, "formerly": true, "initially": true,
	"initial": true, "ago": true, "history": true, "historical": true,
	"prior": true,
	// Calendar months (episodic timestamp anchors)
	"january": true, "february": true, "march": true, "april": true,
	"may": true, "june": true, "july": true, "august": true,
	"september": true, "october": true, "november": true, "december": true,
	// Russian
	"изначально": true, "первоначально": true, "раньше": true,
	"прежний": true, "предыдущий": true, "предыдущая": true,
	"предыдущее": true, "предыдущие": true, "старый": true,
	"старая": true, "старое": true, "старые": true, "сначала": true,
}

// archivalPhrases are multi-word explicit archival intent phrases (EN + RU).
var archivalPhrases = []string{
	"used to", "back then", "at first", "at the time", "in the past",
	"last time", "first version", "first attempt", "before we switched",
	"before we changed", "prior to",
	"when did", "when was", "when were", "what year", "which year",
	"before i got the current", "before the current", "before my current",
	"what was my previous", "what were my previous",
	"до того как", "старый вариант",
}

// currentStateWords are bilingual anchors foregrounding the current/latest state.
var currentStateWords = map[string]bool{
	// English
	"currently": true, "current": true, "now": true, "latest": true,
	"presently": true, "anymore": true,
	// Russian
	"сейчас": true, "текущий": true, "текущая": true, "текущее": true,
	"текущие": true, "теперь": true, "актуальный": true, "актуальная": true,
	"актуальное": true, "последний": true, "последняя": true, "последнее": true,
}

// currentStatePhrases are multi-word current-state or evolution anchors (EN + RU).
var currentStatePhrases = []string{
	"right now", "most recently", "most recent", "mostly recently", "these days", "settled on", "switched to",
	"moved to", "after her recent", "after his recent", "after my recent",
	"up to now", "so far", "as of",
	"in the past few", "in the past week", "in the past weeks",
	"in the past month", "in the past months", "in the past day", "in the past days",
	"в итоге", "на данный момент",
}

// presentStateQuestionFrames identify present-tense / cumulative state questions
// (used for Channel 4 state gating, not to override explicit archival anchors).
var presentStateQuestionFrames = []string{
	"what is my", "where do i", "how long have i", "how often do i",
	"personal best", "what port does", "what time do i", "do i have",
	"did i switch to", "where did i get my", "when i got my", "did i finish",
}

// historicalDateToken matches a standalone year or calendar date token.
// Checked per temporalWord so hyphenated names like `api-2025` or paths like
// `internal/2025/config.go` are never misread as historical dates.
var historicalDateToken = regexp.MustCompile(`^(?:(?:19|20)\d{2}(?:-\d{2}(?:-\d{2})?)?|\d{1,2}/\d{1,2}/\d{2,4})$`)

// IsArchivalQuery reports whether q explicitly asks about an archival past
// state rather than the current/latest state using a Two-Pole classifier:
// it returns true iff an archival pole anchor is present AND no current-state
// pole anchor appears after the last archival anchor.
func IsArchivalQuery(q string) bool {
	low := lower(q)
	words := temporalWords(low)
	if len(words) == 0 {
		return false
	}
	joined := " " + strings.Join(words, " ") + " "
	maxPastPos := -1
	maxCurrPos := -1

	// Track ending byte offset of each word in joined so single-word and
	// multi-word phrase anchors share a single monotonic position axis.
	offset := 1
	for _, w := range words {
		endPos := offset + len(w)
		if archivalWords[w] || historicalDateToken.MatchString(w) {
			if endPos > maxPastPos {
				maxPastPos = endPos
			}
		}
		if currentStateWords[w] {
			if endPos > maxCurrPos {
				maxCurrPos = endPos
			}
		}
		offset = endPos + 1
	}

	for _, p := range archivalPhrases {
		needle := " " + p + " "
		if idx := strings.LastIndex(joined, needle); idx >= 0 {
			endPos := idx + 1 + len(p)
			if endPos > maxPastPos {
				maxPastPos = endPos
			}
		}
	}
	for _, p := range currentStatePhrases {
		needle := " " + p + " "
		if idx := strings.LastIndex(joined, needle); idx >= 0 {
			endPos := idx + 1 + len(p)
			if endPos > maxCurrPos {
				maxCurrPos = endPos
			}
		}
	}

	return maxPastPos >= 0 && (maxCurrPos < 0 || maxCurrPos <= maxPastPos)
}

// HistoricalQuery reports whether a query asks about the past rather than the
// current state. Words are split on whitespace and punctuation but not on the
// hyphen, so `old-config`, `new-api`, or `api-2025` is a name, never a
// temporal modifier.
func HistoricalQuery(q string) bool {
	return IsArchivalQuery(q)
}

// temporalWords splits a lowered query into words, keeping hyphens, dots,
// slashes, underscores, apostrophes, and ampersands inside a word: those join
// names (`old-config`, `H&M`, `api-2025`), not clauses.
func temporalWords(low string) []string {
	return strings.FieldsFunc(low, func(r rune) bool {
		switch {
		case r == '-' || r == '_' || r == '.' || r == '/' || r == '\'' || r == '&':
			return false
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r > 0x7f:
			return false
		}
		return true
	})
}
