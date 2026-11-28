package serve

import (
	"cmp"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/model"
)

var noiseCommandVerbs = map[string]bool{
	"cd": true, "ls": true, "ll": true, "la": true, "pwd": true,
	"echo": true, "printf": true, "cat": true, "head": true, "tail": true,
	"wc": true, "true": true, "false": true, "clear": true, "which": true,
	"type": true, "stat": true, "file": true, "basename": true, "dirname": true,
	"realpath": true, "env": true, "export": true, "set": true, "sleep": true,
	"mkdir": true, "rm": true, "cp": true, "mv": true, "test": true, "[": true,
}

var remoteInfraVerbs = map[string]bool{
	"ssh": true, "scp": true, "rsync": true, "systemctl": true, "journalctl": true,
	"docker": true, "podman": true, "kubectl": true, "psql": true, "sqlite3": true,
	"curl": true, "caddy": true, "wg": true, "nginx": true,
}

var buildTestVCSVerbs = map[string]bool{
	"pytest": true, "go": true, "cargo": true, "npm": true, "bun": true,
	"pnpm": true, "make": true, "just": true, "jj": true, "git": true,
	"python": true, "python3": true, "node": true, "deja": true, "agyctl": true,
}

var (
	mdLinkRE          = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)
	mdHeadingRE       = regexp.MustCompile(`^#{1,6}\s+`)
	mdQuoteBulletRE   = regexp.MustCompile(`^(?:>\s*|(?:[-*•])\s+)`)
	leadingCDRE       = regexp.MustCompile(`^cd\s+(?:'[^']*'|"[^"]*"|[^\s;&|]+)\s*(?:&&|;)\s*`)
	leadingGitCRE     = regexp.MustCompile(`^git\s+-C\s+(?:'[^']*'|"[^"]*"|[^\s;&|]+)\s+`)
	cliffhangerHeadRE = regexp.MustCompile(`(?i)^(?:why the earlier\b|what the logs showed\b|final status\b|summary(?:\s+of\b|$)|conclusion$|(?:full\s+)?verification$|changes made$|root cause$|статус и проверка\b|итог(?:и)?\s+проверки\b)`)
	smokePromptEchoRE = regexp.MustCompile(`(?i)^(?:reply with\b|вот теперь ты попал\b|готово,\s*брат)`)
	inlineHorizRuleRE = regexp.MustCompile(`(?:^|\s)---+(?:\s|$)`)
)

var dejaReadOnlySubcmds = map[string]bool{
	"search": true, "show": true, "sources": true, "last": true,
	"recall": true, "status": true, "statusline": true, "help": true, "version": true,
}

// rankDisplayCommands unwraps leading `cd <dir> &&`, drops navigation/inspection
// noise commands, ranks query-matching > remote/infra > build/test/VCS > other,
// deduplicates by (verb, target) signature, and caps to maxN display strings.
func rankDisplayCommands(rawCmds, terms, phrases []string, maxN int) []string {
	if len(rawCmds) == 0 || maxN <= 0 {
		return []string{}
	}
	type rankedCmd struct {
		text string
		sig  string
		tier int
		ord  int
	}
	bestBySig := make(map[string]rankedCmd, len(rawCmds))
	for ord, raw := range rawCmds {
		cleaned := unwrapLeadingCD(strings.TrimSpace(raw))
		if cleaned == "" {
			continue
		}
		verb, target := commandVerbAndTarget(cleaned)
		if verb == "" || noiseCommandVerbs[verb] {
			continue
		}
		hasQueryMatch := (len(terms) > 0 || len(phrases) > 0) && countTermMatches(raw, terms, phrases) > 0
		if verb == "deja" && dejaReadOnlySubcmds[target] && !hasQueryMatch {
			continue
		}
		tier := commandSignalTier(cleaned, verb, terms, phrases)
		if hasQueryMatch && tier < 10 {
			tier = 10
		}
		sig := verb + "\x00" + target
		cand := rankedCmd{
			text: clipRunes(cleaned, 90),
			sig:  sig,
			tier: tier,
			ord:  ord,
		}
		if prev, ok := bestBySig[sig]; !ok || cand.tier > prev.tier {
			bestBySig[sig] = cand
		}
	}
	if len(bestBySig) == 0 {
		return []string{}
	}
	ranked := make([]rankedCmd, 0, len(bestBySig))
	for _, rc := range bestBySig {
		ranked = append(ranked, rc)
	}
	slices.SortFunc(ranked, func(a, b rankedCmd) int {
		if c := cmp.Compare(b.tier, a.tier); c != 0 {
			return c
		}
		return cmp.Compare(a.ord, b.ord)
	})
	if len(ranked) > maxN {
		ranked = ranked[:maxN]
	}
	out := make([]string, 0, len(ranked))
	for _, rc := range ranked {
		out = append(out, rc.text)
	}
	return out
}

func unwrapLeadingCD(cmd string) string {
	cur := strings.TrimSpace(cmd)
	cur = strings.TrimPrefix(cur, "$ ")
	cur = strings.TrimSpace(cur)
	for range 4 {
		loc := leadingCDRE.FindStringIndex(cur)
		if loc == nil {
			break
		}
		cur = strings.TrimSpace(cur[loc[1]:])
	}
	if loc := leadingGitCRE.FindStringIndex(cur); loc != nil {
		cur = "git " + strings.TrimSpace(cur[loc[1]:])
	}
	return cur
}

func commandVerbAndTarget(cmd string) (verb, target string) {
	firstSeg := cmd
	if idx := strings.IndexAny(firstSeg, "\n;|&"); idx >= 0 {
		firstSeg = firstSeg[:idx]
	}
	fields := splitShellWords(firstSeg)
	if len(fields) == 0 {
		return "", ""
	}
	idx := skipShellWrappers(fields)
	if idx >= len(fields) {
		return "", ""
	}
	verb = strings.ToLower(path.Base(fields[idx]))
	for i := idx + 1; i < len(fields); i++ {
		arg := fields[i]
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		target = strings.ToLower(arg)
		break
	}
	return verb, target
}

func commandSignalTier(cmd, verb string, terms, phrases []string) int {
	if (len(terms) > 0 || len(phrases) > 0) && countTermMatches(cmd, terms, phrases) > 0 {
		return 10
	}
	if remoteInfraVerbs[verb] {
		return 8
	}
	if buildTestVCSVerbs[verb] {
		return 6
	}
	return 3
}

// cleanSnippetMarkdown strips raw Markdown noise (**, paired __, ~~, headings,
// blockquotes, list bullets, fenced code markers, file:/// prefixes, and link
// syntax) from already-redacted text while preserving paired inline `code` and
// snake_case identifiers so UTF-16 highlights align 1:1 with rendered DOM text.
func cleanSnippetMarkdown(safe string, terms, phrases []string) string {
	if strings.TrimSpace(safe) == "" {
		return ""
	}
	// 1. Rewrite [label](url) links before line collapsing.
	hasQuery := len(terms) > 0 || len(phrases) > 0
	s := mdLinkRE.ReplaceAllStringFunc(safe, func(match string) string {
		m := mdLinkRE.FindStringSubmatch(match)
		if len(m) < 3 {
			return match
		}
		label := strings.TrimSpace(m[1])
		urlStr := strings.TrimSpace(m[2])
		if label == "" {
			return cleanURLBasename(urlStr)
		}
		if hasQuery && countTermMatches(urlStr, terms, phrases) > 0 && countTermMatches(label, terms, phrases) == 0 {
			if base := cleanURLBasename(urlStr); base != "" && !strings.EqualFold(base, strings.Trim(label, "`")) {
				return label + " (" + base + ")"
			}
		}
		return label
	})

	// 2. Strip bare file:/// URI prefixes.
	s = strings.ReplaceAll(s, "file:///", "/")

	// 3. Process line-oriented Markdown syntax (fences, headings, quotes, bullets).
	var b strings.Builder
	b.Grow(len(s))
	for rawLine := range strings.SplitSeq(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "```") {
			continue
		}
		line = mdHeadingRE.ReplaceAllString(line, "")
		for {
			next := mdQuoteBulletRE.ReplaceAllString(line, "")
			if next == line {
				break
			}
			line = strings.TrimSpace(next)
		}
		if line == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(line)
	}
	cleaned := b.String()

	// 4. Strip bold/strikethrough markers (** and ~~) and paired __ emphasis
	// while keeping snake_case (apinet_tg, EGRESS_MODE) and inline `code` intact.
	cleaned = strings.ReplaceAll(cleaned, "**", "")
	cleaned = strings.ReplaceAll(cleaned, "~~", "")
	cleaned = stripPairedDoubleUnderscore(cleaned)
	return strings.Join(strings.Fields(cleaned), " ")
}

func cleanURLBasename(u string) string {
	u = strings.TrimSpace(u)
	if idx := strings.IndexAny(u, "?#"); idx >= 0 {
		u = u[:idx]
	}
	u = strings.TrimRight(u, "/")
	if u == "" {
		return ""
	}
	base := path.Base(u)
	if base == "." || base == "/" {
		return ""
	}
	return base
}

func stripPairedDoubleUnderscore(s string) string {
	if !strings.Contains(s, "__") {
		return s
	}
	runes := []rune(s)
	out := make([]rune, 0, len(runes))
	for i := 0; i < len(runes); {
		if i+1 < len(runes) && runes[i] == '_' && runes[i+1] == '_' &&
			(i == 0 || !isIdentRune(runes[i-1])) {
			// Look for a matching closing "__" bounded by a non-identifier rune.
			closeIdx := -1
			for j := i + 2; j+1 < len(runes); j++ {
				if runes[j] == '_' && runes[j+1] == '_' &&
					(j+2 == len(runes) || !isIdentRune(runes[j+2])) {
					closeIdx = j
					break
				}
			}
			if closeIdx > i+2 {
				inner := runes[i+2 : closeIdx]
				// Preserve Python dunders like __init__ / __main__ (pure identifier inside).
				if !isPureIdent(inner) {
					out = append(out, inner...)
					i = closeIdx + 2
					continue
				}
			}
		}
		out = append(out, runes[i])
		i++
	}
	return string(out)
}

func isIdentRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func isPureIdent(rs []rune) bool {
	if len(rs) == 0 {
		return false
	}
	for _, r := range rs {
		if !isIdentRune(r) {
			return false
		}
	}
	return true
}

// repeatsHeadline reports whether a snippet or conclusion essentially repeats
// the session's displayed title (matching cmd/deja/tui_cards.go:116).
func repeatsHeadline(title, text string) bool {
	nt := normalizeHeadlineCompare(title)
	nx := normalizeHeadlineCompare(text)
	if nt == "" || nx == "" {
		return false
	}
	rt := []rune(nt)
	rx := []rune(nx)
	n := min(len(rt), len(rx), 48)
	if n == 0 {
		return false
	}
	if string(rt[:n]) == string(rx[:n]) {
		return true
	}
	// Handle truncated titles ending in "…" (trimmed during normalize).
	prefixN := min(len(rt), len(rx), 32)
	return prefixN >= 16 && string(rt[:prefixN]) == string(rx[:prefixN])
}

func normalizeHeadlineCompare(s string) string {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "…"))
	s = cleanSnippetMarkdown(s, nil, nil)
	return foldString(strings.Join(strings.Fields(s), " "))
}

// extractConclusion derives one concise concluding line from meta.Settled or
// the last substantive non-echo assistant message, deduplicated against title.
func extractConclusion(settled string, msgs []model.Message, title string) string {
	if s := strings.TrimSpace(settled); s != "" {
		if cleaned := cleanConclusionText(s, title); cleaned != "" {
			return cleaned
		}
	}
	for _, m := range slices.Backward(msgs) {
		if m.Role != model.RoleAssistant || strings.TrimSpace(m.Text) == "" {
			continue
		}
		if isSelfRecallOrEcho(m.Role, m.Text) || digest.IsCelebratoryBoilerplate(m.Text) {
			continue
		}
		body := digest.StripAssistantBoilerplate(m.Text)
		if strings.TrimSpace(body) == "" {
			continue
		}
		if cleaned := cleanConclusionText(body, title); cleaned != "" {
			return cleaned
		}
	}
	return ""
}

func extractUserFallbackConclusion(msgs []model.Message, title string) string {
	for _, m := range msgs {
		if m.Role != model.RoleUser || strings.TrimSpace(m.Text) == "" || isSelfRecallOrEcho(m.Role, m.Text) {
			continue
		}
		if cleaned := cleanConclusionText(m.Text, title); utf8.RuneCountInString(cleaned) >= 16 {
			return cleaned
		}
	}
	return ""
}

func cleanConclusionText(raw, title string) string {
	safe := safeText(raw)
	if strings.TrimSpace(safe) == "" {
		return ""
	}
	var keptLines []string
	inFence := false
	for rawLine := range strings.SplitSeq(strings.ReplaceAll(safe, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if inFence || line == "" || line == "---" || line == "***" || line == "___" {
			continue
		}
		// Skip Markdown section headings when looking for an informative conclusion sentence.
		if mdHeadingRE.MatchString(line) {
			continue
		}
		line = strings.TrimSpace(inlineHorizRuleRE.ReplaceAllString(line, " "))
		line = stripRepeatedBranchPrefix(line)
		if line == "" {
			continue
		}
		plainLine := strings.Trim(cleanSnippetMarkdown(line, nil, nil), " ")
		if plainLine == "" {
			continue
		}
		if strings.HasSuffix(plainLine, ":") && utf8.RuneCountInString(plainLine) < 72 {
			continue
		}
		trimmedNoDot := strings.TrimRight(plainLine, ".:!? ")
		if cliffhangerHeadRE.MatchString(trimmedNoDot) || smokePromptEchoRE.MatchString(plainLine) {
			continue
		}
		keptLines = append(keptLines, line)
		if len(keptLines) >= 4 {
			break
		}
	}
	if len(keptLines) == 0 {
		return ""
	}
	cleaned := cleanSnippetMarkdown(strings.Join(keptLines, "\n"), nil, nil)
	cleaned = strings.TrimSpace(inlineHorizRuleRE.ReplaceAllString(cleaned, " "))
	cleaned = firstSentence(cleaned)
	cleaned = clipRunesCleanCode(cleaned, 140)
	trimmedCheck := strings.TrimRight(cleaned, ".:!?… ")
	if utf8.RuneCountInString(cleaned) < 12 || isWeakTitle(cleaned) ||
		cliffhangerHeadRE.MatchString(trimmedCheck) || smokePromptEchoRE.MatchString(cleaned) ||
		repeatsHeadline(title, cleaned) {
		return ""
	}
	return safeLine(cleaned)
}

func clipRunesCleanCode(s string, maxRunes int) string {
	out := clipRunes(s, maxRunes)
	if strings.Count(out, "`")%2 == 1 {
		if before, ok := strings.CutSuffix(out, "…"); ok {
			if idx := strings.LastIndexByte(before, '`'); idx >= 0 {
				out = strings.TrimSpace(before[:idx]+" "+before[idx+1:]) + "…"
			}
		} else {
			out = strings.ReplaceAll(out, "`", "")
		}
	}
	return out
}
