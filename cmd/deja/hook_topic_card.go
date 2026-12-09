package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
)

const (
	wikiTopicLabelPrefix  = " — in wiki/topics/"
	wikiTopicPromptPrefix = "topic wiki/topics/"
)

type wikiC3Item struct {
	title string
	raw   string
	clean string
}

func stripTopicFactSuffix(tail string) string {
	if !strings.HasPrefix(tail, wikiTopicLabelPrefix) {
		return tail
	}
	if j := strings.Index(tail[len(wikiTopicLabelPrefix):], " — "); j >= 0 {
		return tail[:len(wikiTopicLabelPrefix)+j]
	}
	return tail
}

// wikiTopicDecisionForFile resolves <repo>/wiki/topics/<slug>.md for path and
// extracts either a file/symbol-targeted C3 invariant or a once-per-session
// subsystem C3 invariant summary, paying zero tokens when path is untouched.
func wikiTopicDecisionForFile(cwd, path string, allSymbols []string, pol policy.Policy, used func(string) bool) (string, bool) {
	if path == "" {
		return "", false
	}
	probe := cwd
	if probe == "" && filepath.IsAbs(path) {
		probe = filepath.Dir(path)
	}
	root := sources.RepoRoot(probe)
	if filepath.IsAbs(path) {
		if fileRoot := sources.RepoRoot(filepath.Dir(filepath.Clean(path))); fileRoot != "" {
			root = fileRoot
		}
	}
	if root == "" || !pol.Allows(policy.ActivationAuto, sources.RepoMemoryProject(root)) {
		return "", false
	}
	rel := wikiRepoRelSlash(root, path)
	if rel == "" || strings.HasPrefix(rel, "wiki/topics/") || strings.HasPrefix(rel, ".deja/") || strings.HasPrefix(rel, ".git/") {
		return "", false
	}
	topicsDir := filepath.Join(root, "wiki", "topics")
	if st, err := os.Stat(topicsDir); err != nil || !st.IsDir() {
		return "", false
	}
	cardName, rawCard := resolveWikiTopicCard(root, topicsDir, rel)
	if cardName == "" || rawCard == "" {
		return "", false
	}
	items := parseWikiTopicC3(rawCard)
	if len(items) == 0 {
		return "", false
	}
	boardTag := ""
	if b := parseWikiTopicBoard(rawCard); b != "" {
		boardTag = " [Board: " + b + "]"
	}
	prefix := wikiTopicLabelPrefix + cardName + boardTag + ": [C3] "
	isTest := isTestFilePath(path)
	for _, item := range items {
		isGate := strings.Contains(strings.ToLower(item.title), "verification gate")
		if isGate && !isTest {
			continue
		}
		matched := repoEntryMentionsFile(root, path, item.raw) ||
			mentionsWikiRelPath(rel, item.raw) ||
			mentionsSpecificSymbol(allSymbols, item.raw)
		if !matched {
			continue
		}
		body := trimTrailingFragment(search.SafeText(clipDecision(item.clean, toolHookDecisionBudget)))
		if body == "" {
			continue
		}
		clause := prefix + body
		if used != nil && used(clause) {
			continue
		}
		return clause, true
	}
	if isTest {
		return "", false
	}
	overview := formatWikiTopicC3Overview(items, toolHookDecisionBudget)
	if overview == "" {
		return "", false
	}
	clause := prefix + overview
	if used != nil && used(clause) {
		return "", false
	}
	return clause, false
}

func wikiRepoRelSlash(root, path string) string {
	if filepath.IsAbs(path) {
		rel, err := filepath.Rel(root, filepath.Clean(path))
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return ""
		}
		return filepath.ToSlash(rel)
	}
	rel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(path)), "./")
	if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	return rel
}

func resolveWikiTopicCard(root, topicsDir, rel string) (string, string) {
	segs := strings.Split(rel, "/")
	var cands []string
	addSlug := func(s string) {
		s = strings.TrimSpace(s)
		if ext := filepath.Ext(s); ext != "" {
			s = strings.TrimSuffix(s, ext)
		}
		if s == "" || strings.HasPrefix(s, "_") || strings.HasPrefix(s, ".") {
			return
		}
		for _, v := range []string{
			s,
			strings.ReplaceAll(s, "_", "-"),
			strings.ReplaceAll(s, "-", "_"),
			strings.TrimSuffix(s, "_app"),
			strings.TrimSuffix(strings.ReplaceAll(s, "_", "-"), "-app"),
		} {
			if v != "" {
				cands = appendUniqueString(cands, v)
			}
		}
	}
	if len(segs) >= 2 {
		switch segs[0] {
		case "src", "pkg", "internal", "cmd", "crates", "packages", "apps", "services", "skills", "mcp", "bridges", "bin":
			addSlug(segs[1])
		default:
			addSlug(segs[0])
		}
	}
	for _, slug := range cands {
		name := slug + ".md"
		raw, err := readBoundedTopicFile(filepath.Join(topicsDir, name))
		if err == nil && raw != "" {
			return name, raw
		}
	}
	if len(segs) < 2 {
		return "", ""
	}
	subPrefix := segs[0] + "/" + segs[1]
	switch segs[0] {
	case "bridges", "bin", "systemd", "scripts", "tests", "docs":
	default:
		if filepath.Ext(segs[1]) != "" {
			subPrefix = segs[0]
		}
	}
	if subPrefix == "src" || subPrefix == "pkg" || subPrefix == "internal" || subPrefix == "cmd" {
		return "", ""
	}
	entries, err := os.ReadDir(topicsDir)
	if err != nil {
		return "", ""
	}
	bestScore := 0
	var bestName, bestRaw string
	rootSlash := filepath.ToSlash(filepath.Clean(root))
	for i, de := range entries {
		if i >= 64 || de.IsDir() {
			continue
		}
		name := de.Name()
		if !strings.HasSuffix(name, ".md") || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
			continue
		}
		raw, err := readBoundedTopicFile(filepath.Join(topicsDir, name))
		if err != nil || raw == "" {
			continue
		}
		score := scoreTopicC4Match(raw, rootSlash, subPrefix, rel)
		if score > bestScore {
			bestScore = score
			bestName = name
			bestRaw = raw
		}
	}
	return bestName, bestRaw
}

func readBoundedTopicFile(p string) (string, error) {
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() || fi.Size() <= 0 || fi.Size() > 64<<10 {
		if err != nil {
			return "", err
		}
		return "", os.ErrInvalid
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func parseWikiTopicBoard(rawCard string) string {
	for line := range strings.SplitSeq(rawCard, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "## ") {
			break
		}
		k, v, ok := strings.Cut(trim, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "board") {
			continue
		}
		if b := normalizeWikiBoardSlug(v); b != "" {
			return b
		}
	}
	return ""
}

func normalizeWikiBoardSlug(raw string) string {
	s := strings.Trim(strings.TrimSpace(raw), "`\"'")
	if fields := strings.Fields(s); len(fields) > 0 {
		s = strings.Trim(fields[0], "`\"',;()[]{}")
	}
	s = strings.TrimSpace(strings.TrimLeft(s, "#"))
	if s == "" || strings.ContainsAny(s, "<>/\\") {
		return ""
	}
	switch strings.ToLower(s) {
	case "none", "n/a", "-", "off", "false":
		return ""
	}
	clean := search.SafePath(s)
	if clean == "" {
		return ""
	}
	return "#" + clean
}

func expandWikiTilde(line, homeSlash string) string {
	if homeSlash == "" || !strings.Contains(line, "~/") {
		return line
	}
	homeSlash = strings.TrimRight(homeSlash, "/")
	var b strings.Builder
	b.Grow(len(line) + len(homeSlash))
	for i := 0; i < len(line); i++ {
		if line[i] == '~' && i+1 < len(line) && line[i+1] == '/' && (i == 0 || isSubpathBoundary(line[i-1], true) || line[i-1] == '=') {
			b.WriteString(homeSlash)
			continue
		}
		b.WriteByte(line[i])
	}
	return b.String()
}

func scoreTopicC4Match(markdown, rootSlash, subPrefix, rel string) int {
	inC4 := false
	best := 0
	matchNeedle := func(norm, trim, needle, rootBase string) bool {
		if needle == "" {
			return false
		}
		if rootSlash != "" && containsBoundedSubpath(norm, rootSlash+"/"+needle) {
			return true
		}
		if rootBase != "" && strings.Contains(trim, "~/") &&
			(containsBoundedSubpath(trim, "~/Projects/"+rootBase+"/"+needle) || containsBoundedSubpath(trim, "~/"+rootBase+"/"+needle)) {
			return true
		}
		return !strings.Contains(norm, "file:///") && containsBoundedSubpath(norm, needle)
	}
	rootBase := ""
	if rootSlash != "" {
		rootBase = filepath.Base(filepath.FromSlash(rootSlash))
		if rootBase == "." || rootBase == "/" {
			rootBase = ""
		}
	}
	homeSlash := ""
	if h := strings.TrimSpace(sources.Home()); h != "" {
		homeSlash = filepath.ToSlash(filepath.Clean(h))
	}
	for line := range strings.SplitSeq(markdown, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "## ") {
			low := strings.ToLower(trim)
			inC4 = strings.HasPrefix(low, "## 4.") || strings.Contains(low, "(c4)") || strings.Contains(low, "connections")
			continue
		}
		if !inC4 || trim == "" || trim == "---" {
			continue
		}
		norm := expandWikiTilde(trim, homeSlash)
		if rel != "" && rel != subPrefix && matchNeedle(norm, trim, rel, rootBase) {
			if best < 3 {
				best = 3
			}
			continue
		}
		if !matchNeedle(norm, trim, subPrefix, rootBase) {
			continue
		}
		low := strings.ToLower(trim)
		if strings.Contains(low, "subsystem root") || strings.Contains(low, "package root") || strings.Contains(low, "source root") || strings.Contains(low, "repository root") {
			if best < 2 {
				best = 2
			}
		} else if best < 1 {
			best = 1
		}
	}
	return best
}

func containsBoundedSubpath(haystack, sub string) bool {
	offset := 0
	for {
		idx := strings.Index(haystack[offset:], sub)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		end := pos + len(sub)
		leftOK := pos == 0 || (pos >= 7 && haystack[pos-7:pos] == "file://") || isSubpathBoundary(haystack[pos-1], true)
		rightOK := end == len(haystack) || isSubpathBoundary(haystack[end], false)
		if leftOK && rightOK {
			return true
		}
		offset = pos + len(sub)
	}
}

func isSubpathBoundary(b byte, left bool) bool {
	switch b {
	case '/', '`', '"', '\'', '(', ')', '[', ']', ' ', '\t', ',', ';', ':':
		if left && b == '/' {
			return false
		}
		return true
	}
	return false
}

func parseWikiTopicC3(markdown string) []wikiC3Item {
	inC3 := false
	var items []wikiC3Item
	for line := range strings.SplitSeq(markdown, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "## ") {
			low := strings.ToLower(trim)
			if strings.HasPrefix(low, "## 3.") || strings.Contains(low, "(c3)") {
				inC3 = true
				continue
			}
			if inC3 {
				break
			}
			continue
		}
		if !inC3 {
			continue
		}
		if trim == "---" {
			break
		}
		body := stripMarkdownListPrefix(trim)
		if body == "" {
			continue
		}
		title, rest := splitMarkdownBoldLead(body)
		clean := cleanWikiC3Text(body)
		if clean == "" {
			continue
		}
		if title == "" {
			title = cleanWikiC3Text(rest)
		} else {
			title = cleanWikiC3Text(title)
		}
		items = append(items, wikiC3Item{
			title: title,
			raw:   body,
			clean: clean,
		})
	}
	return items
}

func stripMarkdownListPrefix(s string) string {
	if strings.HasPrefix(s, "- ") || strings.HasPrefix(s, "* ") {
		return strings.TrimSpace(s[2:])
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i+1 < len(s) && (s[i] == '.' || s[i] == ')') && s[i+1] == ' ' {
		return strings.TrimSpace(s[i+2:])
	}
	return ""
}

func splitMarkdownBoldLead(s string) (string, string) {
	if !strings.HasPrefix(s, "**") {
		return "", s
	}
	end := strings.Index(s[2:], "**")
	if end < 0 {
		return "", s
	}
	title := s[2 : 2+end]
	rest := strings.TrimSpace(s[4+end:])
	rest = strings.TrimSpace(strings.TrimPrefix(rest, ":"))
	return title, rest
}

func cleanWikiC3Text(s string) string {
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, " — ", " - ")
	return strings.Join(strings.Fields(s), " ")
}

func mentionsWikiRelPath(rel, raw string) bool {
	if rel == "" || raw == "" {
		return false
	}
	segs := strings.Split(rel, "/")
	if len(segs) >= 2 {
		tail2 := segs[len(segs)-2] + "/" + segs[len(segs)-1]
		if strings.Contains(raw, tail2) {
			return true
		}
	}
	return strings.Contains(raw, rel)
}

func formatWikiTopicC3Overview(items []wikiC3Item, budget int) string {
	if len(items) == 0 {
		return ""
	}
	if len(items) == 1 {
		return trimTrailingFragment(search.SafeText(clipDecision(items[0].clean, budget)))
	}
	var parts []string
	total := 0
	for _, item := range items {
		low := strings.ToLower(item.title)
		if strings.Contains(low, "verification gate") && len(parts) >= 2 {
			continue
		}
		part := item.title
		if part == "" {
			part = item.clean
		}
		sep := 0
		if len(parts) > 0 {
			sep = 2
		}
		if total+sep+len(part) > budget {
			if len(parts) == 0 {
				return trimTrailingFragment(search.SafeText(clipDecision(part, budget)))
			}
			break
		}
		parts = append(parts, part)
		total += sep + len(part)
	}
	return trimTrailingFragment(search.SafeText(strings.Join(parts, "; ")))
}

func appendUniqueString(list []string, s string) []string {
	for _, existing := range list {
		if existing == s {
			return list
		}
	}
	return append(list, s)
}

var promptTopicCueWords = map[string]bool{
	"topic": true, "topics": true,
	"топик": true, "топика": true, "топику": true, "топиком": true, "топике": true, "топики": true,
}

var genericPromptTopicWords = map[string]bool{
	"audio": true, "browser": true, "bridge": true, "client": true,
	"comprehension": true, "config": true, "daemon": true, "desktop": true,
	"doctor": true, "go": true, "guard": true, "health": true, "memory": true,
	"plugin": true, "proxy": true, "router": true, "search": true,
	"server": true, "status": true, "system": true, "ui": true, "window": true,
}

type promptTopicToken struct {
	low  string
	cued bool
}

func extractPromptTopicTokens(asked string) ([]promptTopicToken, bool) {
	var out []promptTopicToken
	anyCue := false
	prevCue := false
	for _, raw := range promptPathTokens(asked) {
		lowRaw := strings.ToLower(strings.Trim(raw, "\"'`(),;!?[]{}<>"))
		if lowRaw == "" {
			continue
		}
		for _, pfx := range []string{"+topic:", "topic:"} {
			if after, ok := strings.CutPrefix(lowRaw, pfx); ok {
				val := strings.Trim(after, "\"'`(),:;!?[]{}<>.~#")
				anyCue = true
				if val != "" && !strings.Contains(val, "/") {
					out = append(out, promptTopicToken{low: val, cued: true})
					prevCue = false
				} else {
					prevCue = true
				}
				lowRaw = ""
				break
			}
		}
		if lowRaw == "" {
			continue
		}
		if strings.HasPrefix(lowRaw, "http://") || strings.HasPrefix(lowRaw, "https://") || strings.HasPrefix(lowRaw, "file://") {
			prevCue = false
			continue
		}
		if strings.Contains(lowRaw, "/") {
			prevCue = false
			continue
		}
		clean := strings.Trim(lowRaw, "\"'`(),:;!?[]{}<>.~")
		if strings.HasPrefix(clean, "#") && len(clean) > 1 {
			trimmedHash := strings.TrimLeft(clean, "#")
			r, _ := utf8.DecodeRuneInString(trimmedHash)
			if r != utf8.RuneError && (r < '0' || r > '9') {
				clean = trimmedHash
			}
		}
		if clean == "" {
			prevCue = false
			continue
		}
		if promptTopicCueWords[clean] {
			anyCue = true
			prevCue = true
			continue
		}
		out = append(out, promptTopicToken{low: clean, cued: prevCue})
		prevCue = false
	}
	return out, anyCue
}

func resolvePromptTopicsDir(cwd string, pol policy.Policy, clientName string) (topicsDir, cwdRoot string, inRepo bool) {
	if strings.TrimSpace(cwd) != "" {
		cwdRoot = sources.RepoRoot(cwd)
		if cwdRoot != "" && !wikiTopicRepoAllowed(pol, policy.ActivationAuto, clientName, cwdRoot) {
			return "", cwdRoot, false
		}
		if cwdRoot != "" {
			cand := filepath.Join(cwdRoot, "wiki", "topics")
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				return cand, cwdRoot, true
			}
		}
	}
	var fallback string
	if env, ok := os.LookupEnv(envTopicsDir); ok {
		if isDisabledDirSetting(env) {
			return "", cwdRoot, false
		}
		fallback = existingDir(strings.TrimSpace(env))
	} else if home := strings.TrimSpace(sources.Home()); home != "" {
		fallback = existingDir(filepath.Join(home, "Projects", "beanp", "wiki", "topics"))
	}
	if fallback == "" {
		return "", cwdRoot, false
	}
	if topicsRoot := sources.RepoRoot(fallback); topicsRoot != "" && !wikiTopicRepoAllowed(pol, policy.ActivationAuto, clientName, topicsRoot) {
		return "", cwdRoot, false
	}
	return fallback, cwdRoot, false
}

func wikiTopicRepoAllowed(pol policy.Policy, activation, clientName, root string) bool {
	proj := sources.RepoMemoryProject(root)
	if !pol.Allows(activation, proj) {
		return false
	}
	if !clientAllowsProjectStrict(pol, clientName, proj) {
		rs, _ := resolveQueryScope(QueryScopeInput{CWD: root, Activation: activation})
		if !clientAllowsProjectStrict(pol, clientName, rs.Name()) {
			return false
		}
	}
	return true
}

func parseWikiTopicSlugsAndAliases(fileSlug, rawCard string) (primary []string, aliases []string) {
	addKey := func(dst []string, raw string) []string {
		s := strings.ToLower(strings.Trim(strings.TrimSpace(raw), "`\"'"))
		if s == "" || strings.ContainsAny(s, "<>/\\") {
			return dst
		}
		dst = appendUniqueString(dst, s)
		if !strings.Contains(s, " ") {
			dst = appendUniqueString(dst, strings.ReplaceAll(s, "_", "-"))
			dst = appendUniqueString(dst, strings.ReplaceAll(s, "-", "_"))
		}
		return dst
	}
	primary = addKey(primary, fileSlug)
	for line := range strings.SplitSeq(rawCard, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "## ") {
			break
		}
		k, v, ok := strings.Cut(trim, ":")
		if !ok {
			continue
		}
		val := strings.TrimSpace(v)
		if val == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "topic":
			primary = addKey(primary, val)
		case "aliases":
			for item := range strings.SplitSeq(val, ",") {
				aliases = addKey(aliases, item)
			}
		}
	}
	return primary, aliases
}

func topicCardMatchesRepoRoot(rawCard, fileSlug, cwdRoot string) bool {
	if cwdRoot == "" {
		return false
	}
	rootSlash := filepath.ToSlash(filepath.Clean(cwdRoot))
	repoBase := strings.ToLower(filepath.Base(cwdRoot))
	slugLow := strings.ToLower(fileSlug)
	if repoBase != "" && (slugLow == repoBase ||
		(len(slugLow) >= 3 && (strings.HasPrefix(repoBase, slugLow+"-") || strings.HasPrefix(slugLow, repoBase+"-")))) {
		return true
	}
	homeSlash := ""
	if h := strings.TrimSpace(sources.Home()); h != "" {
		homeSlash = filepath.ToSlash(filepath.Clean(h))
	}
	inC4 := false
	for line := range strings.SplitSeq(rawCard, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "## ") {
			low := strings.ToLower(trim)
			inC4 = strings.HasPrefix(low, "## 4.") || strings.Contains(low, "(c4)") || strings.Contains(low, "connections")
			continue
		}
		if !inC4 || trim == "" || trim == "---" {
			continue
		}
		if strings.Contains(strings.ToLower(trim), "sibling topic") {
			continue
		}
		norm := expandWikiTilde(trim, homeSlash)
		if containsBoundedSubpath(norm, rootSlash) {
			return true
		}
	}
	return false
}

func scorePromptTopicKey(toks []promptTopicToken, key string, baseScore int) (score, pos int) {
	if key == "" || utf8.RuneCountInString(key) < 2 {
		return 0, 0
	}
	if strings.Contains(key, " ") {
		parts := strings.Fields(key)
		if len(parts) < 2 || len(toks) < len(parts) {
			return 0, 0
		}
		for i := 0; i <= len(toks)-len(parts); i++ {
			ok := true
			for j, p := range parts {
				if toks[i+j].low != p {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
			sc := baseScore + 20
			if toks[i].cued {
				sc = 310
			}
			return sc, i
		}
		return 0, 0
	}
	if promptTopicCueWords[key] {
		return 0, 0
	}
	for i, pt := range toks {
		if pt.low != key {
			continue
		}
		if genericPromptTopicWords[key] && !pt.cued {
			continue
		}
		sc := baseScore
		if strings.ContainsAny(key, "-_") {
			sc += 15
		}
		if pt.cued {
			sc = 300 + (baseScore / 10)
		}
		return sc, i
	}
	return 0, 0
}

func wikiTopicDecisionForPrompt(cwd, asked string, pol policy.Policy, used func(string) bool) (string, string, bool) {
	if strings.TrimSpace(asked) == "" {
		return "", "", false
	}
	toks, anyCue := extractPromptTopicTokens(asked)
	if len(toks) == 0 {
		return "", "", false
	}
	clientName := activeClientForPolicy()
	topicsDir, cwdRoot, inRepo := resolvePromptTopicsDir(cwd, pol, clientName)
	if topicsDir == "" {
		return "", "", false
	}
	entries, err := os.ReadDir(topicsDir)
	if err != nil {
		return "", "", false
	}
	type topicMatch struct {
		cardName string
		rawCard  string
		score    int
		pos      int
		keyLen   int
	}
	lowAsked := strings.ToLower(asked)
	var matches []topicMatch
	for i, de := range entries {
		if i >= 64 || de.IsDir() {
			continue
		}
		name := de.Name()
		lowName := strings.ToLower(name)
		if !strings.HasSuffix(lowName, ".md") || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") ||
			lowName == "readme.md" || lowName == "index.md" {
			continue
		}
		if strings.Contains(lowAsked, "wiki/topics/"+lowName) {
			continue
		}
		rawCard, err := readBoundedTopicFile(filepath.Join(topicsDir, name))
		if err != nil || rawCard == "" {
			continue
		}
		fileSlug := strings.TrimSuffix(name, filepath.Ext(name))
		if !inRepo && cwdRoot != "" && !anyCue && !topicCardMatchesRepoRoot(rawCard, fileSlug, cwdRoot) {
			continue
		}
		primary, aliases := parseWikiTopicSlugsAndAliases(fileSlug, rawCard)
		bestScore, bestPos, bestKeyLen := 0, len(toks), 0
		for _, k := range primary {
			if sc, pos := scorePromptTopicKey(toks, k, 200); sc > bestScore || (sc > 0 && sc == bestScore && (pos < bestPos || (pos == bestPos && len(k) > bestKeyLen))) {
				bestScore, bestPos, bestKeyLen = sc, pos, len(k)
			}
		}
		for _, k := range aliases {
			if sc, pos := scorePromptTopicKey(toks, k, 100); sc > bestScore || (sc > 0 && sc == bestScore && (pos < bestPos || (pos == bestPos && len(k) > bestKeyLen))) {
				bestScore, bestPos, bestKeyLen = sc, pos, len(k)
			}
		}
		if bestScore == 0 {
			continue
		}
		if !inRepo && cwdRoot == "" && bestScore < 300 && !strings.ContainsAny(fileSlug, "-_") && !anyCue {
			continue
		}
		matches = append(matches, topicMatch{
			cardName: name,
			rawCard:  rawCard,
			score:    bestScore,
			pos:      bestPos,
			keyLen:   bestKeyLen,
		})
	}
	if len(matches) == 0 {
		return "", "", false
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		if matches[i].pos != matches[j].pos {
			return matches[i].pos < matches[j].pos
		}
		if matches[i].keyLen != matches[j].keyLen {
			return matches[i].keyLen > matches[j].keyLen
		}
		return matches[i].cardName < matches[j].cardName
	})
	for _, m := range matches {
		items := parseWikiTopicC3(m.rawCard)
		if len(items) == 0 {
			continue
		}
		overview := formatWikiTopicC3Overview(items, toolHookDecisionBudget)
		if overview == "" {
			continue
		}
		boardTag := ""
		if b := parseWikiTopicBoard(m.rawCard); b != "" {
			boardTag = " [Board: " + b + "]"
		}
		line := wikiTopicPromptPrefix + m.cardName + boardTag + ": [C3] " + overview
		if used != nil && used(line) {
			continue
		}
		return line, m.cardName, true
	}
	return "", "", false
}
