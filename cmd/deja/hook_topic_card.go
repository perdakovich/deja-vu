package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
)

const wikiTopicLabelPrefix = " — in wiki/topics/"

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
	prefix := wikiTopicLabelPrefix + cardName + ": [C3] "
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
	if ext := filepath.Ext(segs[1]); ext != "" && segs[0] != "bridges" && segs[0] != "bin" {
		subPrefix = segs[0]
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
		score := scoreTopicC4Match(raw, rootSlash, subPrefix)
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

func scoreTopicC4Match(markdown, rootSlash, subPrefix string) int {
	inC4 := false
	best := 0
	absNeedle := rootSlash + "/" + subPrefix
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
		matched := false
		if rootSlash != "" && containsBoundedSubpath(trim, absNeedle) {
			matched = true
		} else if !strings.Contains(trim, "file:///") && containsBoundedSubpath(trim, subPrefix) {
			matched = true
		}
		if !matched {
			continue
		}
		low := strings.ToLower(trim)
		if strings.Contains(low, "subsystem root") || strings.Contains(low, "package root") {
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
