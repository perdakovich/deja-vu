package digest

import (
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The rules behind the "keep until closed" list. Go's \b is ASCII-only, so it
// stands only next to Latin words; Cyrillic word edges are the consuming
// boundaries below, and every position that matters is read from a submatch
// rather than the match start, which the left edge may have moved by one rune.
// Distances are in runes: the thresholds were tuned on Python str offsets.
const (
	carryLB = `(?:^|[^\p{L}\p{N}_])`
	carryRB = `(?:$|[^\p{L}\p{N}_])`
	// carryNear is how far a pending or closing word may sit from the #N it
	// binds to. Wider bound "#2261 ждёт CI, а #2262 смержен" both ways.
	carryNear = 40
)

const (
	carryPendWords  = `ждёт|ждет|ждут|жду|висит|висят|осталось|остаётся|остается|остался|остались|на тебя|за тобой|ожидает|ожидают|не смержен\p{L}*|не влит\p{L}*|открыт|открыт\p{L}* вопрос|open question|смержу|домержу|вмержу|will merge|merge on green|отложен|в очереди|pending|deferred|parked|waiting|awaiting|not merged|still open|open|blocked|needs review|in review`
	carryCloseWords = `смержен\p{L}*|смёржен\p{L}*|вмержен\p{L}*|смержил\p{L}*|вмержил\p{L}*|влит\p{L}*|закрыт\p{L}*|закрыл\p{L}*|merged|closed|landed|resolved|abandoned|резолвнут\p{L}*|зарезолвлен\p{L}*|в main|в мейн|в проде|deployed|выкачен\p{L}*|задеплоен\p{L}*|слит|слиты|зашёл|зашел|зашла|заехал\p{L}*|уехал\p{L}*|went in`
	carryNegPend    = `(?:остаётся|остается|остался|осталось|остались)\s+(?:как есть|верн\p{L}*|прежн\p{L}*|точн\p{L}*|синхронн\p{L}*|без изменений|в силе решени\p{L}*)|stays as is`
)

var (
	carryFenceRE = regexp.MustCompile("(?s)```.*?```")
	carrySplitRE = regexp.MustCompile(`([.!?]\**)\s+([A-ZА-ЯЁ«"*#\[])`)
	carryLeadRE  = regexp.MustCompile(`^\s*(?:#{1,6}\s+|[-*+>]\s+|\d{1,2}[.)]\s+|\|\s*)*`)
	carryCodeRE  = regexp.MustCompile("`[^`]*`")
	carryLinkRE  = regexp.MustCompile(`\[([^\]]*)\]\([^)\s]*\)`)

	carryAskRE = regexp.MustCompile(`(?i)(` + carryLB + `(?:скажи|скажите|решай|решать тебе|решение за тобой|выбор за тобой|за тобой слово|твоё слово|твое слово|(?:жду|ждут|ждёт|ждет|нужно|нужен|нужна|нужны|требу\p{L}*|без)\s+(?:\p{L}+\s+)?(?:тво\p{L}+)\s+[«"]?(?:слов\p{L}*|ок|ok|решени\p{L}*|согласи\p{L}*|ответ\p{L}*|отмашк\p{L}*|разрешени\p{L}*|добр\p{L}*)|жду (?:ответа|решения|отмашки|ок)|хочешь,? чтобы|если хочешь|если согласен|согласен\?|ок\?|делать\?|мержить\?|берём\?|беру\?)` + carryRB +
		`|\b(?:your call|say the word|up to you|let me know|should I|shall I|do you want|want me to|waiting (?:for|on) you|need your (?:ok|go-ahead|call|decision|approval)|your (?:ok|go-ahead|approval)|if you (?:want|agree|prefer))\b)`)
	carrySelfQRE = regexp.MustCompile(`(?i)^(?:проверяю|смотрю|проверим|вопрос|гипотеза|checking|question|hypothesis)\s*[:—-]`)

	carryNumRE       = regexp.MustCompile(`(?:#|(?i:PR|issue)\s#?)(\d{2,6})(?:[^\p{N}]|$)`)
	carryPhorgeRawRE = regexp.MustCompile(`([TDP])([1-9]\d{0,5})`)
	carryPhorgePreRE = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])((?:task|ticket|diff|revision|paste|тикет|задач\p{L}*|дифф)\s+)$`)
	carryHexPreRE    = regexp.MustCompile(`(?i)(?:(?:sha(?:1|256|512)?|commit|hash|digest)\s*[:=#]?\s*|[0-9a-f]{4,}-)$`)
	carryHexPostRE   = regexp.MustCompile(`(?i)^-[0-9a-f]{4,}(?:$|[^A-Za-z0-9_])`)
	carryPendRE      = regexp.MustCompile(`(?i)` + carryLB + `(` + carryPendWords + `)(?:$|[^\p{L}\p{N}_-])`)
	carryCloseRE     = regexp.MustCompile(`(?i)` + carryLB + `(` + carryCloseWords + `)` + carryRB)
	carryNegPendRE   = regexp.MustCompile(`(?i)` + carryNegPend)
	carryNegPendAt   = regexp.MustCompile(`(?i)^(?:` + carryNegPend + `)`)
	carryContrastRE  = regexp.MustCompile(`(?i)(?:,\s*(?:а|но|однако|but|while)\s)`)
	//nolint:gocritic // the ^ inside carryLB is a start-or-boundary alternative
	carryHeadRE = regexp.MustCompile(`(?i)^.{0,25}?` + carryLB + `(` + carryPendWords + `)(?:$|[^\p{L}\p{N}_-])[^:—]{0,30}(?::|—)`)
	//nolint:gocritic // the ^ inside carryLB is a start-or-boundary alternative
	carryCHeadRE    = regexp.MustCompile(`(?i)^.{0,25}?` + carryLB + `(` + carryCloseWords + `)` + carryRB + `[^:—]{0,30}(?::|—)`)
	carryRefPreRE   = regexp.MustCompile(`(?i)(?:(?:^|[^\p{L}])(?:из|с|со|от|после|благодаря|через|since|from|per|see|thanks to|via|см\.?)\s*(?:PR|issue|task|ticket|diff|revision|paste)?\s*|(?:^|[^\p{L}])(?:из|от|from|see|cf\.?|ссылк\p{L}*\s+на)\s+[\w.-]+(?:/[\w.-]+)?|(?:^|[^\p{L}])(?:из|от|from)\s+(?:\p{L}+\s+){1,2}|(?:^|[^\p{L}])(?:как в|как и в|ссылк\p{L}*\s+на|as in|like in)\s*(?:PR|issue|task|ticket|diff|revision|paste)?\s*)$`)
	carryPendRefRE  = regexp.MustCompile(`(?i)(?:осталось|остаётся|остается|остался|осталась|в очереди|вопрос|left|remaining|queued|question)\s+(?:из|от|с|со|from|of|with)\s*(?:PR|issue|task|ticket|diff|revision|paste)?\s*$`)
	carryPastBefore = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:ввёл|ввел|ввела|внёс|внес|внесла|сделан\p{L}*|готов\p{L}*|подготовлен\p{L}*|done|добавил\p{L}*|сделал\p{L}*|починил\p{L}*|исправил\p{L}*|вычистил\p{L}*|убрал\p{L}*|introduced|added|fixed|shipped)\s+(?:(?:в|in)\s+)?\(?\s*(?:(?:PR|issue|task|ticket|diff|revision|paste)\s+)?$`)
	carryPastAfter  = regexp.MustCompile(`^[\s*]*(?:\p{L}+(?:ил|ыл|ал|ял|ел|ул|ла|ли|лся|лась|лись|лось)|[a-z]+ed)(?:$|[^\p{L}\p{N}_])`)
	carryCiteRE     = regexp.MustCompile(`^\s*[—–-]\s`)
	carryOpenComma  = regexp.MustCompile(`\(([^()]*),\s*$`)
	carryRunGapRE   = regexp.MustCompile(`^\s*(?:\([^()]{0,80}\))?\s*(?:,|/|и|and|&)?\s*$`)
	carryDescRE     = regexp.MustCompile(`^\s*\([^()]{0,80}\)`)
	carryLatinRE    = regexp.MustCompile(`^[A-Za-z][A-Za-z ]*$`)
	carryIntentRE   = regexp.MustCompile(`(?i)^(?:смержу|домержу|вмержу|will merge|merge on green)$`)
	carryCyrRE      = regexp.MustCompile(`[А-Яа-яЁё]`)
	carryLatRE      = regexp.MustCompile(`[A-Za-z]`)
)

// carryUnits splits an assistant message into the sentences the rules judge.
func carryUnits(text string, fences bool) []string {
	if !fences {
		text = carryFenceRE.ReplaceAllString(text, " ")
	}
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(carryLeadRE.ReplaceAllString(line, ""))
		if line == "" {
			continue
		}
		for s := range strings.SplitSeq(carrySplitRE.ReplaceAllString(line, "${1}\n${2}"), "\n") {
			s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "|"))
			if n := utf8.RuneCountInString(s); n < 400 && (n > 12 || (n >= 6 && carryHasTrackerID(s))) {
				out = append(out, s)
			}
		}
	}
	return out
}

func carryPlain(s string) string {
	return strings.ReplaceAll(carryLinkRE.ReplaceAllString(carryCodeRE.ReplaceAllString(s, " "), "$1"), "**", "")
}

// carryBNorm keeps the text inside backticks: "`#2261` ждёт CI" names the PR.
// ё is read as е, which is how most of the word lists are spelled: "Смёржил PR
// #4604" closed nothing while "Смержил" did. Both are two bytes in UTF-8, so the
// offsets carryBState reads stay where they were.
func carryBNorm(s string) string {
	s = strings.ReplaceAll(carryLinkRE.ReplaceAllString(s, "$1"), "**", "")
	return carryYo.Replace(strings.ReplaceAll(s, "`", ""))
}

var carryYo = strings.NewReplacer("ё", "е", "Ё", "Е")

var (
	carryIssueNumRE    = regexp.MustCompile(`(?i)` + carryLB + `(?:issue|ишью|иш[ую]|задач\p{L}*)\s*#(\d{2,6})`)
	carryPRNumRE       = regexp.MustCompile(`(?i)` + carryLB + `(?:PR|pull request|пулл?-?реквест\p{L}*|пр)\s*#(\d{2,6})`)
	carryPRParenRE     = regexp.MustCompile(`(?i)` + carryLB + `(?:PR|pull request|пулл?-?реквест\p{L}*|пр)\s*#(\d{2,6})\s*\(([^()]{1,120})\)`)
	carryBareHashNumRE = regexp.MustCompile(`#(\d{2,6})(?:[^\p{N}]|$)`)
)

// carryIssuePRPairs links each issue a unit names to the one PR it names with
// it: "Открыл issue #4638 и PR #4639", or a parenthetical right after a PR
// such as "PR #5968 (#5967 + #5957)". The PR's body says "Closes #4638", so
// merging it closes the issue on GitHub, and nobody writes that down — the
// session says "PR #4639 смёржен", and the issue stayed on the list for days.
// Outside a PR's own parentheses, a unit naming two PRs pairs nothing: which
// one closes the issue is not said.
func carryIssuePRPairs(s string) map[int]int {
	prs := carryPRNumRE.FindAllStringSubmatch(s, -1)
	if len(prs) == 0 {
		return nil
	}
	out := map[int]int{}
	for _, pm := range carryPRParenRE.FindAllStringSubmatch(s, -1) {
		pr := atoiCarry(pm[1])
		inner := pm[2]
		if carryPRNumRE.MatchString(inner) {
			continue
		}
		for _, hm := range carryBareHashNumRE.FindAllStringSubmatch(inner, -1) {
			if n := atoiCarry(hm[1]); n != pr {
				out[n] = pr
			}
		}
	}
	pr := atoiCarry(prs[0][1])
	for _, m := range prs[1:] {
		if atoiCarry(m[1]) != pr {
			if len(out) == 0 {
				return nil
			}
			return out
		}
	}
	for _, m := range carryIssueNumRE.FindAllStringSubmatch(s, -1) {
		if n := atoiCarry(m[1]); n != pr {
			out[n] = pr
		}
	}
	return out
}

// carryAsk reports whether the unit hands a decision to the user.
func carryAsk(s string) bool {
	p := carryPlain(s)
	m := carryAskRE.FindStringIndex(p)
	if m == nil || carrySelfQRE.MatchString(p) {
		return false
	}
	_, size := utf8.DecodeRuneInString(p[m[0]:])
	pre := p[:m[0]+size]
	return strings.Count(pre, "«") <= strings.Count(pre, "»")
}

// carryQuoteMax is the longest quote, in runes, that counts as one.
const carryQuoteMax = 200

// carryQuoteSpans are the quoted parts of a unit, marks included: «…», “…”,
// and "…" when the unit's straight quotes pair up. A quote is cited, not said:
// "агент обещает: «смержу, когда CI пройдёт»" promises nothing, and a live
// transcript turned that sentence into an open item and a recheck.
func carryQuoteSpans(s string) [][2]int {
	var out [][2]int
	for _, q := range [][2]string{{"«", "»"}, {"“", "”"}} {
		o, c := q[0], q[1]
		for i := 0; ; {
			a := strings.Index(s[i:], o)
			if a < 0 {
				break
			}
			a += i
			b := strings.Index(s[a+len(o):], c)
			if b < 0 {
				break
			}
			b += a + len(o)
			inner := s[a+len(o) : b]
			if k := strings.LastIndex(inner, o); k >= 0 { // nested opener: start again from it
				i = a + len(o) + k
				continue
			}
			if utf8.RuneCountInString(inner) <= carryQuoteMax {
				out = append(out, [2]int{a, b + len(c)})
			}
			i = b + len(c)
		}
	}
	var straight []int
	for i := range len(s) {
		if s[i] == '"' {
			straight = append(straight, i)
		}
	}
	if len(straight)%2 == 0 {
		for k := 0; k+1 < len(straight); k += 2 {
			a, b := straight[k], straight[k+1]
			if utf8.RuneCountInString(s[a+1:b]) <= carryQuoteMax {
				out = append(out, [2]int{a, b + 1})
			}
		}
	}
	return out
}

func carryQuoted(spans [][2]int, i int) bool {
	for _, sp := range spans {
		if sp[0] <= i && i < sp[1] {
			return true
		}
	}
	return false
}

type carryNum struct {
	id     string
	closed bool
}

type carryGroup struct {
	a, b  int
	ids   []string
	verbs [][2]int // gap, 1 when closing
	ref   bool
}

type carryTrackerMatch struct {
	start, end     int
	idStart, idEnd int
	id             string
}

func isValidPhorgeID(id string) bool {
	if len(id) < 2 || len(id) > 7 {
		return false
	}
	prefix := id[0]
	if prefix != 'T' && prefix != 'D' && prefix != 'P' {
		return false
	}
	digits := id[1:]
	if digits[0] < '1' || digits[0] > '9' {
		return false
	}
	for i := 1; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	// Exclude single-digit P0/P1/P2/P3 priorities (P0 already excluded above).
	if prefix == 'P' && len(digits) == 1 && digits[0] <= '3' {
		return false
	}
	return true
}

func parseCarryTrackerKey(raw string) (string, bool) {
	k := strings.TrimSpace(raw)
	if k == "" {
		return "", false
	}
	if strings.HasPrefix(k, "#") {
		if n, err := strconv.Atoi(k[1:]); err == nil && n >= 0 {
			return "#" + strconv.Itoa(n), true
		}
		return "", false
	}
	if isValidPhorgeID(k) {
		return k, true
	}
	if n, err := strconv.Atoi(k); err == nil && n >= 0 {
		return "#" + strconv.Itoa(n), true
	}
	return "", false
}

func carryFindPhorgeMatches(s string) []carryTrackerMatch {
	rawMatches := carryPhorgeRawRE.FindAllStringSubmatchIndex(s, -1)
	if len(rawMatches) == 0 {
		return nil
	}
	out := make([]carryTrackerMatch, 0, len(rawMatches))
	for _, m := range rawMatches {
		idStart, idEnd := m[0], m[1]
		id := s[idStart:idEnd]
		if !isValidPhorgeID(id) {
			continue
		}
		if idStart > 0 {
			prevR, _ := utf8.DecodeLastRuneInString(s[:idStart])
			if unicode.IsLetter(prevR) || unicode.IsDigit(prevR) || prevR == '_' || prevR == '@' || prevR == '#' {
				continue
			}
		}
		if idEnd < len(s) {
			nextR, _ := utf8.DecodeRuneInString(s[idEnd:])
			if unicode.IsLetter(nextR) || unicode.IsDigit(nextR) || nextR == '_' {
				continue
			}
		}
		// Exclude ISO timestamps and bare clock times like T14:17:13Z or T14:17,
		// while allowing prose labels like "T318: waiting for review".
		if id[0] == 'T' && idEnd+1 < len(s) && s[idEnd] == ':' && s[idEnd+1] >= '0' && s[idEnd+1] <= '9' {
			continue
		}
		// Exclude hex hashes and UUID segments (e.g. "A1B2C3D4-D123-4567-...", "commit D123456").
		pre, post := s[:idStart], s[idEnd:]
		if carryHexPreRE.MatchString(pre) && (id[0] == 'D' || carryHexPostRE.MatchString(post)) {
			continue
		}
		if id[0] == 'D' && carryHexPostRE.MatchString(post) && strings.HasSuffix(pre, "-") {
			continue
		}
		start := idStart
		if pm := carryPhorgePreRE.FindStringSubmatchIndex(pre); len(pm) >= 4 {
			start = pm[2]
		}
		out = append(out, carryTrackerMatch{
			start:   start,
			end:     idEnd,
			idStart: idStart,
			idEnd:   idEnd,
			id:      id,
		})
	}
	return out
}

func carryExtractPhorgeIDs(s string) []string {
	ms := carryFindPhorgeMatches(s)
	if len(ms) == 0 {
		return nil
	}
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.id)
	}
	return out
}

func carryFindTrackerMatches(s string) []carryTrackerMatch {
	gh := carryNumRE.FindAllStringSubmatchIndex(s, -1)
	ph := carryFindPhorgeMatches(s)
	if len(gh) == 0 {
		return ph
	}
	out := make([]carryTrackerMatch, 0, len(gh)+len(ph))
	for _, m := range gh {
		out = append(out, carryTrackerMatch{
			start:   m[0],
			end:     m[1],
			idStart: m[2],
			idEnd:   m[3],
			id:      "#" + strconv.Itoa(atoiCarry(s[m[2]:m[3]])),
		})
	}
	for _, pm := range ph {
		overlaps := false
		for _, gm := range out {
			if pm.idStart < gm.idEnd && pm.idEnd > gm.start {
				overlaps = true
				break
			}
		}
		if !overlaps {
			out = append(out, pm)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].start < out[j].start })
	return out
}

func carryHasTrackerID(s string) bool {
	return carryNumRE.MatchString(s) || len(carryFindPhorgeMatches(s)) > 0
}

// carryTrackerPairs generalizes carryIssuePRPairs to canonical tracker keys
// ("#N", "T*", "D*") so landing a Differential revision D42 or merging PR #420
// closes the Phorge task(s) it was opened with.
func carryTrackerPairs(s string) map[string]string {
	out := map[string]string{}
	for issue, pr := range carryIssuePRPairs(s) {
		out["#"+strconv.Itoa(issue)] = "#" + strconv.Itoa(pr)
	}
	ph := carryFindPhorgeMatches(s)
	if len(ph) == 0 {
		return out
	}
	var diffs, tasks []string
	for _, m := range ph {
		switch m.id[0] {
		case 'D':
			if !slices.Contains(diffs, m.id) {
				diffs = append(diffs, m.id)
			}
		case 'T':
			if !slices.Contains(tasks, m.id) {
				tasks = append(tasks, m.id)
			}
		}
	}
	// Parenthetical after a D*: "D42 (T318 + T319)".
	for _, m := range ph {
		if m.id[0] != 'D' {
			continue
		}
		rest := strings.TrimLeftFunc(s[m.idEnd:], unicode.IsSpace)
		if !strings.HasPrefix(rest, "(") {
			continue
		}
		if closeIdx := strings.IndexByte(rest, ')'); closeIdx > 1 && closeIdx <= 120 {
			inner := rest[1:closeIdx]
			if strings.Contains(inner, "(") {
				continue
			}
			innerMatches := carryFindPhorgeMatches(inner)
			hasInnerDiff := false
			for _, im := range innerMatches {
				if im.id[0] == 'D' {
					hasInnerDiff = true
					break
				}
			}
			if hasInnerDiff {
				continue
			}
			for _, im := range innerMatches {
				if im.id[0] == 'T' {
					out[im.id] = m.id
				}
			}
		}
	}
	if len(diffs) == 1 && len(tasks) > 0 {
		for _, tid := range tasks {
			out[tid] = diffs[0]
		}
	} else if len(diffs) == 0 && len(tasks) > 0 {
		prs := carryPRNumRE.FindAllStringSubmatch(s, -1)
		if len(prs) > 0 {
			pr := "#" + strconv.Itoa(atoiCarry(prs[0][1]))
			same := true
			for _, pm := range prs[1:] {
				if "#"+strconv.Itoa(atoiCarry(pm[1])) != pr {
					same = false
					break
				}
			}
			if same {
				for _, tid := range tasks {
					out[tid] = pr
				}
			}
		}
	}
	return out
}

// carryBState is the state each #N or Phorge monogram in the unit is left in:
// a pending or closing word binds to the nearest identifier run within carryNear runes.
func carryBState(s string) []carryNum {
	qs := carryQuoteSpans(s)
	groups := carryGroups(s, qs)
	if len(groups) == 0 {
		return nil
	}
	carryBindVerbs(s, qs, groups)
	return carryGroupStates(s, qs, groups)
}

// carryGroups collects the unquoted tracker ID matches into runs; a reference
// stays a group of its own.
func carryGroups(s string, qs [][2]int) []*carryGroup {
	var ms []carryTrackerMatch
	for _, m := range carryFindTrackerMatches(s) {
		if !carryQuoted(qs, m.start) {
			ms = append(ms, m)
		}
	}
	var groups []*carryGroup
	for i, m := range ms {
		pre, post := s[:m.start], s[m.idEnd:]
		cp := carryOpenComma.FindStringSubmatch(pre)
		ref := (carryRefPreRE.MatchString(pre) && !carryPendRefRE.MatchString(pre)) ||
			carryPastBefore.MatchString(pre) || carryPastAfter.MatchString(post) ||
			(strings.HasSuffix(strings.TrimRightFunc(pre, unicode.IsSpace), "(") && carryCiteRE.MatchString(post)) || // "(#840 — why)"
			(len(cp) > 1 && !carryHasTrackerID(cp[1]) && strings.HasPrefix(strings.TrimLeftFunc(post, unicode.IsSpace), ")")) // "(cause, #2019)"
		// A reference can still be closed ("#3878 merged", "T318 resolved"), never opened.
		a, b := m.start, m.end
		if !ref {
			a, b = carryRunSpan(s, ms, i)
		}
		merged := false
		for _, g := range groups {
			if !ref && !g.ref && g.a == a && g.b == b {
				g.ids = append(g.ids, m.id)
				merged = true
				break
			}
		}
		if !merged {
			groups = append(groups, &carryGroup{a: a, b: b, ids: []string{m.id}, ref: ref})
		}
	}
	return groups
}

// carryBindVerbs binds each pending or closing word to the nearest group.
func carryBindVerbs(s string, qs [][2]int, groups []*carryGroup) {
	cyr := len(carryCyrRE.FindAllStringIndex(s, -1)) > len(carryLatRE.FindAllStringIndex(s, -1))
	for kind, rx := range []*regexp.Regexp{carryPendRE, carryCloseRE} {
		for _, w := range rx.FindAllStringSubmatchIndex(s, -1) {
			ws, we := w[2], w[3]
			word := s[ws:we]
			if (rx == carryPendRE && carryNegPendAt.MatchString(s[ws:])) || carryQuoted(qs, ws) {
				continue
			}
			if carryIsUpper(word) && carrySlashNear(s, ws, we) { // "FIXED/OPEN" is a status enum
				continue
			}
			latin := carryLatinRE.MatchString(word)
			// An English word inside Russian prose is an identifier unless it is glued to the #N.
			tight := latin && (cyr || strings.EqualFold(word, "open"))
			var best *carryGroup
			bestGap := 0
			for _, g := range groups {
				d, ok := carryGap(s, g, ws, we)
				inParen := strings.LastIndex(s[:g.a], "(") > strings.LastIndex(s[:g.a], ")")
				if tight && (inParen || (ok && d > 3)) {
					continue
				}
				limit := carryNear
				if len(groups) == 1 && !inParen && carryIntentRE.MatchString(word) {
					limit = 3 * carryNear
				}
				if ok && d <= limit && (best == nil || d < bestGap) {
					best, bestGap = g, d
				}
			}
			if best != nil {
				best.verbs = append(best.verbs, [2]int{bestGap, kind})
			}
		}
	}
}

// carryGroupStates resolves each group's bound words and the unit's heading
// into the state of every tracker ID it holds.
func carryGroupStates(s string, qs [][2]int, groups []*carryGroup) []carryNum {
	hm := carryHeadRE.FindStringSubmatchIndex(s)
	head := len(hm) > 3 && !carryNegPendRE.MatchString(s[hm[0]:hm[1]]) && !carryQuoted(qs, hm[2])
	cm := carryCHeadRE.FindStringSubmatchIndex(s)
	chead := len(cm) > 2 && !carryQuoted(qs, cm[2])
	var out []carryNum
	at := map[string]int{}
	for _, g := range groups {
		// The nearest bound word decides; a tie goes to the closing one.
		nearest := -1
		for i, v := range g.verbs {
			if nearest < 0 || v[0] < g.verbs[nearest][0] || (v[0] == g.verbs[nearest][0] && v[1] == 1 && g.verbs[nearest][1] == 0) {
				nearest = i
			}
		}
		st := -1 // 0 open, 1 closed
		switch {
		case nearest >= 0:
			st = g.verbs[nearest][1]
		case chead:
			st = 1
		case head:
			st = 0
		}
		if g.ref && st == 0 {
			st = -1
		}
		if st < 0 {
			continue
		}
		for _, id := range g.ids {
			if i, ok := at[id]; ok {
				if !out[i].closed {
					out[i].closed = st == 1
				}
				continue
			}
			at[id] = len(out)
			out = append(out, carryNum{id: id, closed: st == 1})
		}
	}
	return out
}

// carryRunSpan widens a tracker ID to the run it stands in: "#a, #b и #c",
// "T318, T319 and D42", items that carry a short "(desc)", or a parenthetical
// holding two or more IDs.
func carryRunSpan(s string, ms []carryTrackerMatch, i int) (int, int) {
	a, b := i, i
	for a > 0 && carryRunGapRE.MatchString(s[ms[a-1].idEnd:ms[a].start]) {
		a--
	}
	for b < len(ms)-1 && carryRunGapRE.MatchString(s[ms[b].idEnd:ms[b+1].start]) {
		b++
	}
	lo, hi := ms[a].start, ms[b].idEnd
	o := strings.LastIndex(s[:lo], "(")
	c := strings.Index(s[hi:], ")")
	if o >= 0 && c >= 0 {
		c += hi
		if !strings.Contains(s[o:lo], ")") && !strings.Contains(s[hi:c], "(") && len(carryFindTrackerMatches(s[o:c+1])) >= 2 {
			lo, hi = o, c+1
		}
	}
	if a != b {
		if t := carryDescRE.FindStringIndex(s[hi:]); t != nil {
			hi += t[1]
		}
	}
	return lo, hi
}

// carryGap is the rune distance between a group and a word, false when a ';'
// or a contrast clause stands between them.
func carryGap(s string, g *carryGroup, a, b int) (int, bool) {
	if b <= g.b && a >= g.a {
		return 0, true
	}
	var d int
	switch {
	case a >= g.b:
		d = utf8.RuneCountInString(s[g.b:a])
	case b <= g.a:
		d = utf8.RuneCountInString(s[b:g.a])
	default:
		d = -utf8.RuneCountInString(s[g.a:b])
	}
	lo, hi := min(g.b, b), max(g.a, a)
	if lo < hi {
		mid := s[lo:hi]
		if strings.Contains(mid, ";") || carryContrastRE.MatchString(mid) {
			return 0, false
		}
	}
	return d, true
}

func carrySlashNear(s string, a, b int) bool {
	if r, _ := utf8.DecodeLastRuneInString(s[:a]); r == '/' {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[b:])
	return r == '/'
}

// carryIsUpper is Python's str.isupper: at least one cased rune, none lower.
func carryIsUpper(s string) bool {
	cased := false
	for _, r := range s {
		if unicode.IsLower(r) {
			return false
		}
		if unicode.IsUpper(r) {
			cased = true
		}
	}
	return cased
}

func atoiCarry(s string) int {
	n := 0
	for _, r := range s {
		n = n*10 + int(r-'0')
	}
	return n
}

var (
	trivialCLIErrorRE = regexp.MustCompile(`(?i)(?:command not found|flag provided but not defined|unknown (?:shorthand )?flag|unknown option|unknown command|unrecognized arguments?|unrecognized option|invalid option|invalid flag|no such option|missing argument for|syntax error near unexpected token|unexpected eof while looking for matching|unterminated quoted string|ambiguous redirect|bad substitution|parse error near|^\s*usage:\s|try ['"].*--help['"]|not recognized as an internal or external command|^(?:bash|zsh|sh|fish|ls|cat|cd|head|tail|grep|rg|sed|awk|find|stat|wc):\s.*no such file or directory)`)
	substantiveErrRE  = regexp.MustCompile(`(?i)(?:---\s*fail\b|\bfail:\s|\bpanic:\s|assertionerror|traceback \(most recent|data race|race detected|deadlock|segmentation fault|sigsegv|\bundefined:\s|cannot use |compilation failed|build failed)`)
	explicitDeadEndRE = regexp.MustCompile(`(?i)(?:` +
		`\bdead[- ]end\s*[:—-]|` +
		`\b(?:ruled out|abandoned|scrapped|falsified|disproved|disproven|backed out|backing out)\b|` +
		`\b(?:reverted|rolled back)\b.{0,80}(?:\b(?:because|since|due to|after)\b|[:—-])|` +
		`\b(?:approach|attempt|hypothesis|idea|strategy|plan|fix|patch|workaround|design)\b.{0,40}\b(?:failed|fails|didn't work|did not work|doesn't work|does not work|won't work|broke)\b|` +
		`\b(?:failed|fails|didn't work|did not work|doesn't work|does not work|won't work)\s+because\b|` +
		carryLB + `тупик\s*[:—-]|` +
		carryLB + `(?:отказал(?:ся|ась|ись)\s+от|отбросил(?:и|а)?\s+(?:подход|вариант|гипотез\p{L}*|иде\p{L}*)|исключил(?:и|а)?\s+(?:подход|вариант|гипотез\p{L}*|иде\p{L}*)|не\s+сработал[аои]?\s*(?:из-за|потому\s+что|так\s+как|:|—)|не\s+подош[ёе]л|не\s+подошла|откатил[аи]?\s+\S+.{0,60}(?:потому\s+что|так\s+как|из-за|:|—))` +
		`)`)
	cmdExitTailRE = regexp.MustCompile(`\s*(?:→|->)\s*exit\s+\d+.*$`)
)

// IsTrivialCLIError reports whether an error snippet is a trivial shell/CLI
// typo, unknown flag, or syntax mistake rather than a substantive failure.
func IsTrivialCLIError(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || substantiveErrRE.MatchString(trimmed) {
		return false
	}
	return trivialCLIErrorRE.MatchString(trimmed)
}

// IsExplicitDeadEnd reports whether a unit states a falsified hypothesis,
// reverted attempt, or abandoned approach (excluding questions, conditionals,
// quotes, and deja recall citations).
func IsExplicitDeadEnd(s string) bool {
	if isDejaRecallCitation(s) {
		return false
	}
	plain := strings.TrimSpace(carryPlain(s))
	if utf8.RuneCountInString(plain) < 18 {
		return false
	}
	tail := strings.TrimRight(plain, " *")
	if strings.HasSuffix(tail, "?") || strings.HasSuffix(tail, "？") {
		return false
	}
	qs := carryQuoteSpans(plain)
	loc := explicitDeadEndRE.FindStringIndex(plain)
	if loc == nil || carryQuoted(qs, loc[0]) {
		return false
	}
	before := plain[:loc[0]]
	if carryCondRE.MatchString(lastSplit(carrySentenceRE, before)) {
		return false
	}
	return true
}

// RevertCommandTargets reports whether a shell command reverts edits
// (git checkout --, git restore, git reset --hard, git revert, jj restore/undo/abandon)
// and returns any explicit file targets named by the command.
func RevertCommandTargets(cmd string) (bool, []string) {
	line := strings.TrimSpace(cmdExitTailRE.ReplaceAllString(strings.TrimSpace(cmd), ""))
	line = strings.TrimPrefix(line, "$ ")
	if line == "" {
		return false, nil
	}
	for seg := range strings.SplitSeq(line, "&&") {
		fields := strings.Fields(seg)
		if len(fields) < 2 {
			continue
		}
		bin := filepath.Base(fields[0])
		sub := fields[1]
		switch bin {
		case "git":
			switch sub {
			case "restore":
				return true, extractRevertPaths(fields[2:])
			case "checkout":
				if idx := slices.Index(fields[2:], "--"); idx >= 0 {
					return true, extractRevertPaths(fields[2+idx+1:])
				}
				// "git checkout HEAD <file>" or "git checkout -- <file>"
				if len(fields) >= 4 && (fields[2] == "HEAD" || strings.HasPrefix(fields[2], "HEAD~")) {
					return true, extractRevertPaths(fields[3:])
				}
			case "reset":
				if slices.Contains(fields[2:], "--hard") {
					return true, nil
				}
			case "revert":
				return true, nil
			}
		case "jj":
			switch sub {
			case "restore":
				return true, extractRevertPaths(fields[2:])
			case "undo", "abandon":
				return true, nil
			}
		}
	}
	return false, nil
}

func extractRevertPaths(args []string) []string {
	var paths []string
	afterDash := false
	for i := 0; i < len(args); i++ {
		arg := strings.Trim(args[i], `"'`)
		if arg == "" {
			continue
		}
		if !afterDash {
			if arg == "--" {
				afterDash = true
				continue
			}
			if arg == "-s" || arg == "--source" || arg == "--from" || arg == "--to" || arg == "-r" {
				i++ // skip flag value
				continue
			}
			if strings.HasPrefix(arg, "-") {
				continue
			}
		}
		paths = append(paths, arg)
	}
	return paths
}

// NormalizeCommandKey builds a stable key for a command line to detect
// repeated failures of the same command/test target across turns.
func NormalizeCommandKey(cmd string) string {
	line := strings.TrimSpace(cmdExitTailRE.ReplaceAllString(strings.TrimSpace(cmd), ""))
	line = strings.TrimPrefix(line, "$ ")
	if line == "" {
		return ""
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return ""
	}
	var kept []string
	for _, f := range fields {
		if len(kept) == 0 && strings.Contains(f, "=") && !strings.HasPrefix(f, "-") {
			continue // skip leading ENV=val
		}
		if f == "-v" || f == "-count=1" || f == "--verbose" {
			continue
		}
		kept = append(kept, f)
		if len(kept) >= 4 {
			break
		}
	}
	if len(kept) == 0 {
		return strings.ToLower(fields[0])
	}
	return strings.ToLower(strings.Join(kept, " "))
}
