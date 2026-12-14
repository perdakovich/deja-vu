package main

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/gitread"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/userconfig"
)

const (
	wikiTopicLabelPrefix      = " — in wiki/topics/"
	wikiTopicPromptPrefix     = "topic wiki/topics/"
	envTopicCardsDir          = "DEJA_TOPIC_CARDS_DIR"
	envUmbrellaRoots          = "DEJA_UMBRELLA_ROOTS"
	wikiTopicStalePrefix      = " [stale: "
	wikiTopicGitStaleTimeout  = 500 * time.Millisecond
	wikiTopicMaxAnchoredFiles = 24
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
	rest := tail[len(wikiTopicLabelPrefix):]
	cut := len(rest)
	if j := strings.Index(rest, " — "); j >= 0 && j < cut {
		cut = j
	}
	if j := strings.Index(rest, wikiTopicStalePrefix); j >= 0 && j < cut {
		cut = j
	}
	return tail[:len(wikiTopicLabelPrefix)+cut]
}

func hasSameFileInfo(seen []os.FileInfo, cand os.FileInfo) bool {
	for _, prev := range seen {
		if os.SameFile(prev, cand) {
			return true
		}
	}
	return false
}

type topicDirCollector struct {
	dirs      []string
	seen      map[string]bool
	seenInfos []os.FileInfo
}

func newTopicDirCollector() *topicDirCollector {
	return &topicDirCollector{
		seen: make(map[string]bool, 8),
	}
}

func (c *topicDirCollector) exclude(p string) {
	p = strings.TrimSpace(p)
	if p == "" {
		return
	}
	clean := filepath.Clean(p)
	c.seen[clean] = true
	if resolved, evalErr := filepath.EvalSymlinks(clean); evalErr == nil && resolved != "" {
		c.seen[filepath.Clean(resolved)] = true
	}
	if fi, statErr := os.Stat(clean); statErr == nil && fi.IsDir() {
		c.seenInfos = append(c.seenInfos, fi)
	}
}

func (c *topicDirCollector) addExisting(p string) {
	dir := existingDir(strings.TrimSpace(p))
	if dir == "" {
		return
	}
	clean := filepath.Clean(dir)
	if c.seen[clean] {
		return
	}
	canon := clean
	if resolved, evalErr := filepath.EvalSymlinks(clean); evalErr == nil && resolved != "" {
		canon = filepath.Clean(resolved)
	}
	if c.seen[canon] {
		return
	}
	fi, statErr := os.Stat(clean)
	if statErr != nil || !fi.IsDir() {
		return
	}
	if hasSameFileInfo(c.seenInfos, fi) {
		return
	}
	c.seen[clean] = true
	c.seen[canon] = true
	c.seenInfos = append(c.seenInfos, fi)
	c.dirs = append(c.dirs, clean)
}

func addSiblingWikiTopicsDirs(col *topicDirCollector, parentDir string, preferBeanp bool) {
	if strings.TrimSpace(parentDir) == "" {
		return
	}
	if preferBeanp {
		col.addExisting(filepath.Join(parentDir, "beanp", "wiki", "topics"))
	}
	entries, readErr := os.ReadDir(parentDir)
	if readErr != nil {
		return
	}
	for _, wantRealDir := range []bool{true, false} {
		for i, de := range entries {
			if i >= 128 {
				break
			}
			name := de.Name()
			if strings.HasPrefix(name, ".") || de.IsDir() != wantRealDir {
				continue
			}
			if !wantRealDir && de.Type()&os.ModeSymlink == 0 {
				continue
			}
			col.addExisting(filepath.Join(parentDir, name, "wiki", "topics"))
		}
	}
}

func addGoSrcHostSiblingWikiTopicsDirs(col *topicDirCollector, srcDir string) {
	hostEntries, hostErr := os.ReadDir(srcDir)
	if hostErr != nil {
		return
	}
	var orgDirs []string
	for i, hostDE := range hostEntries {
		if i >= 32 {
			break
		}
		hostName := hostDE.Name()
		if strings.HasPrefix(hostName, ".") || !strings.Contains(hostName, ".") {
			continue
		}
		hostPath := filepath.Join(srcDir, hostName)
		orgEntries, orgErr := os.ReadDir(hostPath)
		if orgErr != nil {
			continue
		}
		for j, orgDE := range orgEntries {
			if j >= 32 {
				break
			}
			orgName := orgDE.Name()
			if strings.HasPrefix(orgName, ".") {
				continue
			}
			orgDirs = append(orgDirs, filepath.Join(hostPath, orgName))
		}
	}
	for _, orgDir := range orgDirs {
		col.addExisting(filepath.Join(orgDir, "beanp", "wiki", "topics"))
	}
	for _, orgDir := range orgDirs {
		addSiblingWikiTopicsDirs(col, orgDir, false)
	}
}

func expandTopicHomePath(p string) string {
	p = strings.TrimSpace(p)
	home := strings.TrimSpace(sources.Home())
	if home == "" || p == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(home, p[2:])
	}
	return p
}

func collectExistingTopicCardsDirs(parts []string, activeRepoRoot string) []string {
	col := newTopicDirCollector()
	if trimmedRoot := strings.TrimSpace(activeRepoRoot); trimmedRoot != "" {
		col.exclude(filepath.Join(filepath.Clean(trimmedRoot), "wiki", "topics"))
	}
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if isDisabledDirSetting(trimmed) {
			continue
		}
		col.addExisting(expandTopicHomePath(trimmed))
	}
	return col.dirs
}

func splitExistingTopicCardsDirs(raw, activeRepoRoot string) []string {
	if isDisabledDirSetting(raw) {
		return nil
	}
	return collectExistingTopicCardsDirs(filepath.SplitList(raw), activeRepoRoot)
}

func resolveConfiguredUmbrellaRoots() []string {
	if env, ok := os.LookupEnv(envUmbrellaRoots); ok {
		if isDisabledDirSetting(env) {
			return nil
		}
		var out []string
		for _, part := range filepath.SplitList(env) {
			trimmed := strings.TrimSpace(part)
			if isDisabledDirSetting(trimmed) {
				continue
			}
			out = append(out, expandTopicHomePath(trimmed))
		}
		return out
	}
	var out []string
	for _, part := range userconfig.Load().Workspace.UmbrellaRoots {
		trimmed := strings.TrimSpace(part)
		if isDisabledDirSetting(trimmed) {
			continue
		}
		out = append(out, expandTopicHomePath(trimmed))
	}
	return out
}

// resolveSharedTopicCardsDirs locates fallback shared and sibling 5C
// wiki/topics directories in priority order, deduplicated by canonical path
// and inode identity.
func resolveSharedTopicCardsDirs(activeRepoRoot string) []string {
	if env, ok := os.LookupEnv(envTopicCardsDir); ok {
		return splitExistingTopicCardsDirs(env, activeRepoRoot)
	}
	if env, ok := os.LookupEnv(envTopicsDir); ok {
		return splitExistingTopicCardsDirs(env, activeRepoRoot)
	}
	if cfg := userconfig.Load(); len(cfg.Topics.Roots) > 0 {
		return collectExistingTopicCardsDirs(cfg.Topics.Roots, activeRepoRoot)
	}
	col := newTopicDirCollector()
	home := strings.TrimSpace(sources.Home())
	cleanHome := ""
	if home != "" {
		cleanHome = filepath.Clean(home)
	}
	cleanTmp := filepath.Clean(os.TempDir())
	if trimmedRoot := strings.TrimSpace(activeRepoRoot); trimmedRoot != "" {
		cleanRoot := filepath.Clean(trimmedRoot)
		col.exclude(filepath.Join(cleanRoot, "wiki", "topics"))
		parent := filepath.Clean(filepath.Dir(cleanRoot))
		skipBroadParent := parent == "" || parent == "." || parent == cleanRoot ||
			parent == string(filepath.Separator) || parent == filepath.Dir(parent) ||
			parent == cleanTmp || (cleanHome != "" && (parent == cleanHome || parent == filepath.Dir(cleanHome)))
		if !skipBroadParent {
			addSiblingWikiTopicsDirs(col, parent, false)
		}
	}
	for _, umbrella := range resolveConfiguredUmbrellaRoots() {
		addSiblingWikiTopicsDirs(col, umbrella, false)
	}
	if home != "" {
		addSiblingWikiTopicsDirs(col, filepath.Join(home, "Projects"), true)
		addGoSrcHostSiblingWikiTopicsDirs(col, filepath.Join(home, "src"))
	}
	return col.dirs
}

// resolveSharedTopicCardsDir locates the highest-priority fallback shared 5C
// wiki/topics directory for repositories without a local wiki/topics/ folder.
func resolveSharedTopicCardsDir() string {
	dirs := resolveSharedTopicCardsDirs("")
	if len(dirs) == 0 {
		return ""
	}
	return dirs[0]
}

func isFileInsideDir(absFile, dir string) bool {
	if absFile == "" || dir == "" {
		return false
	}
	checkRel := func(f, d string) bool {
		r, relErr := filepath.Rel(d, f)
		return relErr == nil && r != "." && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator))
	}
	cleanFile := filepath.Clean(absFile)
	cleanDir := filepath.Clean(dir)
	if checkRel(cleanFile, cleanDir) {
		return true
	}
	realFile, fErr := filepath.EvalSymlinks(cleanFile)
	realDir, dErr := filepath.EvalSymlinks(cleanDir)
	if fErr == nil && dErr == nil && realFile != "" && realDir != "" {
		return checkRel(filepath.Clean(realFile), filepath.Clean(realDir))
	}
	return false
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
	} else if cwd != "" {
		candAbs := filepath.Clean(filepath.Join(cwd, path))
		if fi, statErr := os.Stat(candAbs); statErr == nil && !fi.IsDir() {
			if fileRoot := sources.RepoRoot(filepath.Dir(candAbs)); fileRoot != "" {
				root = fileRoot
				path = candAbs
			}
		}
	}
	clientName := activeClientForPolicy()
	dirCache := make(map[string]string, 16)
	if root == "" || pol.IgnoredCached(root, "", sources.RepoMemoryProject(root), dirCache) || !wikiTopicRepoAllowed(pol, policy.ActivationAuto, clientName, root) {
		return "", false
	}
	gitProbe := probe
	if filepath.IsAbs(path) {
		gitProbe = filepath.Dir(filepath.Clean(path))
	}
	gitRoot, _ := resolveCoordGitWorktree(gitProbe)
	if gitRoot == "" {
		gitRoot = root
	}
	rel := wikiRepoRelSlash(root, path)
	if rel == "" && gitRoot != "" && gitRoot != root {
		rel = wikiRepoRelSlash(gitRoot, path)
	}
	if rel == "" || strings.HasPrefix(rel, "wiki/topics/") || strings.HasPrefix(rel, ".deja/") || strings.HasPrefix(rel, ".git/") {
		return "", false
	}
	absFilePath := path
	if !filepath.IsAbs(absFilePath) {
		absFilePath = filepath.Join(root, filepath.FromSlash(rel))
	}
	absFilePath = filepath.Clean(absFilePath)

	var cardName, rawCard string
	inRepoTopicsDir := filepath.Join(root, "wiki", "topics")
	if existingDir(inRepoTopicsDir) != "" && wikiTopicDirAllowed(pol, policy.ActivationAuto, clientName, inRepoTopicsDir, dirCache) {
		if isFileInsideDir(absFilePath, inRepoTopicsDir) {
			return "", false
		}
		cardName, rawCard = resolveWikiTopicCard(root, inRepoTopicsDir, rel)
	}
	if cardName == "" || rawCard == "" {
		sharedDirs := resolveSharedTopicCardsDirs(root)
		allowedShared := make([]string, 0, len(sharedDirs))
		for _, candDir := range sharedDirs {
			if isFileInsideDir(absFilePath, candDir) {
				return "", false
			}
			if !wikiTopicDirAllowed(pol, policy.ActivationAuto, clientName, candDir, dirCache) {
				continue
			}
			allowedShared = append(allowedShared, candDir)
		}
		if len(allowedShared) > 0 {
			cardName, rawCard = resolveCrossRepoWikiTopicCardFromDirs(root, allowedShared, rel)
		}
	}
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
		if stale := wikiTopicStalenessTag(gitRoot, root, rawCard, rel); stale != "" {
			clause += stale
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
	if stale := wikiTopicStalenessTag(gitRoot, root, rawCard, rel); stale != "" {
		clause += stale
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

type resolvedTopicsDir struct {
	dir        string
	topicsRoot string
	inRepo     bool
}

func resolvePromptTopicsDirs(cwd string, pol policy.Policy, clientName string) ([]resolvedTopicsDir, string) {
	var cwdRoot string
	dirCache := make(map[string]string, 16)
	if strings.TrimSpace(cwd) != "" {
		cwdRoot = sources.RepoRoot(cwd)
		if cwdRoot != "" {
			cwdProj := sources.RepoMemoryProject(cwdRoot)
			if pol.IgnoredCached(cwdRoot, "", cwdProj, dirCache) || !wikiTopicRepoAllowed(pol, policy.ActivationAuto, clientName, cwdRoot) {
				return nil, cwdRoot
			}
		} else if pol.IgnoredCached(cwd, "", "", dirCache) {
			return nil, ""
		}
	}
	col := newTopicDirCollector()
	var out []resolvedTopicsDir
	if cwdRoot != "" {
		inRepoCand := filepath.Join(cwdRoot, "wiki", "topics")
		if existingDir(inRepoCand) != "" && wikiTopicDirAllowed(pol, policy.ActivationAuto, clientName, inRepoCand, dirCache) {
			col.addExisting(inRepoCand)
			if len(col.dirs) == 1 {
				out = append(out, resolvedTopicsDir{
					dir:        col.dirs[0],
					topicsRoot: cwdRoot,
					inRepo:     true,
				})
			}
		}
	}
	for _, shared := range resolveSharedTopicCardsDirs(cwdRoot) {
		if !wikiTopicDirAllowed(pol, policy.ActivationAuto, clientName, shared, dirCache) {
			continue
		}
		prevLen := len(col.dirs)
		col.addExisting(shared)
		if len(col.dirs) == prevLen {
			continue
		}
		out = append(out, resolvedTopicsDir{
			dir:        col.dirs[prevLen],
			topicsRoot: sources.RepoRoot(shared),
			inRepo:     false,
		})
	}
	return out, cwdRoot
}

func wikiTopicRepoAllowed(pol policy.Policy, activation, clientName, root string) bool {
	return wikiTopicRepoAllowedCached(pol, activation, clientName, root, nil)
}

func wikiTopicRepoAllowedCached(pol policy.Policy, activation, clientName, root string, dirCache map[string]string) bool {
	if strings.TrimSpace(root) == "" {
		return true
	}
	proj := sources.RepoMemoryProject(root)
	if pol.IgnoredCached(root, "", proj, dirCache) {
		return false
	}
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

func wikiTopicDirAllowed(pol policy.Policy, activation, clientName, topicsDir string, dirCache map[string]string) bool {
	if strings.TrimSpace(topicsDir) == "" {
		return false
	}
	topicsRoot := sources.RepoRoot(topicsDir)
	proj := ""
	if topicsRoot != "" {
		proj = sources.RepoMemoryProject(topicsRoot)
	}
	if pol.IgnoredCached(topicsDir, "", proj, dirCache) {
		return false
	}
	if topicsRoot != "" {
		if !wikiTopicRepoAllowedCached(pol, activation, clientName, topicsRoot, dirCache) {
			return false
		}
	}
	realRoot := ""
	if realDir, evalErr := filepath.EvalSymlinks(topicsDir); evalErr == nil && realDir != "" && realDir != topicsDir {
		realRoot = sources.RepoRoot(realDir)
		realProj := ""
		if realRoot != "" {
			realProj = sources.RepoMemoryProject(realRoot)
		}
		if pol.IgnoredCached(realDir, "", realProj, dirCache) {
			return false
		}
		if realRoot != "" && realRoot != topicsRoot {
			if !wikiTopicRepoAllowedCached(pol, activation, clientName, realRoot, dirCache) {
				return false
			}
		}
	}
	if topicsRoot == "" && realRoot == "" {
		if !pol.Allows(activation, "") || !clientAllowsProjectStrict(pol, clientName, "") {
			return false
		}
	}
	return true
}

func canonicalWikiTopicCardSlug(fileSlug, rawCard string) string {
	slug := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(fileSlug)), "_", "-")
	for line := range strings.SplitSeq(rawCard, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "## ") {
			break
		}
		k, v, ok := strings.Cut(trim, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "topic") {
			continue
		}
		val := strings.ToLower(strings.Trim(strings.TrimSpace(v), "`\"'"))
		if val != "" && !strings.ContainsAny(val, "<>/\\ ") {
			return strings.ReplaceAll(val, "_", "-")
		}
	}
	return slug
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
	if repoBase != "" {
		normRepo := strings.ReplaceAll(repoBase, "_", "-")
		primary, aliases := parseWikiTopicSlugsAndAliases(fileSlug, rawCard)
		for _, k := range append(primary, aliases...) {
			if strings.Contains(k, " ") {
				continue
			}
			nk := strings.ReplaceAll(k, "_", "-")
			if nk == normRepo ||
				(len(nk) >= 3 && !genericCrossRepoSlugs[nk] && strings.HasPrefix(normRepo, nk+"-")) ||
				(len(normRepo) >= 3 && !genericCrossRepoSlugs[normRepo] && strings.HasPrefix(nk, normRepo+"-")) {
				return true
			}
		}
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

type promptTopicMatch struct {
	cardName   string
	fileSlug   string
	rawCard    string
	topicsRoot string
	inRepo     bool
	dirOrder   int
	score      int
	pos        int
	keyLen     int
}

func promptTopicStalenessTag(cwd, cwdRoot string, m promptTopicMatch) string {
	checkRoot := func(probe, mainRoot string) string {
		if mainRoot == "" {
			return ""
		}
		gitRoot, _ := resolveCoordGitWorktree(probe)
		if gitRoot == "" {
			gitRoot = mainRoot
		}
		return wikiTopicStalenessTag(gitRoot, mainRoot, m.rawCard, "")
	}
	if m.inRepo {
		return checkRoot(cwd, cwdRoot)
	}
	if cwdRoot != "" && topicCardMatchesRepoRoot(m.rawCard, m.fileSlug, cwdRoot) {
		if tag := checkRoot(cwd, cwdRoot); tag != "" {
			return tag
		}
	}
	if m.topicsRoot != "" && m.topicsRoot != cwdRoot && topicCardMatchesRepoRoot(m.rawCard, m.fileSlug, m.topicsRoot) {
		return checkRoot(m.topicsRoot, m.topicsRoot)
	}
	return ""
}

func collectPromptTopicMatchesInDir(td resolvedTopicsDir, dirOrder int, cwdRoot, lowAsked string, toks []promptTopicToken, anyCue bool, seenCards map[string]bool) []promptTopicMatch {
	entries, readDirErr := os.ReadDir(td.dir)
	if readDirErr != nil {
		return nil
	}
	var out []promptTopicMatch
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
		fullCardPath := filepath.Join(td.dir, name)
		if strings.Contains(lowAsked, "wiki/topics/"+lowName) || strings.Contains(lowAsked, strings.ToLower(filepath.ToSlash(fullCardPath))) {
			continue
		}
		rawCard, readFileErr := readBoundedTopicFile(fullCardPath)
		if readFileErr != nil || rawCard == "" {
			continue
		}
		fileSlug := strings.TrimSuffix(name, filepath.Ext(name))
		canonSlug := canonicalWikiTopicCardSlug(fileSlug, rawCard)
		repoMatch := td.inRepo || cwdRoot == "" || topicCardMatchesRepoRoot(rawCard, fileSlug, cwdRoot)
		if !repoMatch && !anyCue {
			continue
		}
		if repoMatch {
			if seenCards["repo:"+lowName] || seenCards["repo-slug:"+canonSlug] {
				continue
			}
		} else {
			if seenCards[lowName] || seenCards["slug:"+canonSlug] {
				continue
			}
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
		if !td.inRepo && cwdRoot == "" && bestScore < 300 && !strings.ContainsAny(fileSlug, "-_") && !anyCue {
			continue
		}
		seenCards[lowName] = true
		seenCards["slug:"+canonSlug] = true
		if repoMatch {
			seenCards["repo:"+lowName] = true
			seenCards["repo-slug:"+canonSlug] = true
		}
		out = append(out, promptTopicMatch{
			cardName:   name,
			fileSlug:   fileSlug,
			rawCard:    rawCard,
			topicsRoot: td.topicsRoot,
			inRepo:     td.inRepo,
			dirOrder:   dirOrder,
			score:      bestScore,
			pos:        bestPos,
			keyLen:     bestKeyLen,
		})
	}
	return out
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
	candDirs, cwdRoot := resolvePromptTopicsDirs(cwd, pol, clientName)
	if len(candDirs) == 0 {
		return "", "", false
	}
	lowAsked := strings.ToLower(asked)
	seenCards := make(map[string]bool)
	var matches []promptTopicMatch
	for dirOrder, td := range candDirs {
		matches = append(matches, collectPromptTopicMatchesInDir(td, dirOrder, cwdRoot, lowAsked, toks, anyCue, seenCards)...)
	}
	if len(matches) == 0 {
		return "", "", false
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		if matches[i].inRepo != matches[j].inRepo {
			return matches[i].inRepo
		}
		if matches[i].pos != matches[j].pos {
			return matches[i].pos < matches[j].pos
		}
		if matches[i].keyLen != matches[j].keyLen {
			return matches[i].keyLen > matches[j].keyLen
		}
		if matches[i].dirOrder != matches[j].dirOrder {
			return matches[i].dirOrder < matches[j].dirOrder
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
		if stale := promptTopicStalenessTag(cwd, cwdRoot, m); stale != "" {
			line += stale
		}
		return line, m.cardName, true
	}
	return "", "", false
}

var genericCrossRepoSlugs = map[string]bool{
	"app": true, "api": true, "bin": true, "cli": true, "cmd": true,
	"dev": true, "docs": true, "home": true, "lib": true, "main": true,
	"ops": true, "pkg": true, "repo": true, "scripts": true, "src": true,
	"test": true, "tests": true, "tmp": true, "web": true, "work": true,
}

// resolveCrossRepoWikiTopicCardFromDirs matches a shared 5C topic card across
// candidate shared/sibling directories to the current repository root using C4
// pointers, repo/project slug prefixes, and file-path keywords, deduplicating
// duplicate card slugs by priority order and returning empty strings when no
// card belongs to this repository.
func resolveCrossRepoWikiTopicCardFromDirs(root string, topicsDirs []string, rel string) (string, string) {
	bestScore := 0
	bestDirIdx := len(topicsDirs)
	var bestName, bestRaw string
	seenCards := make(map[string]bool)
	for dirIdx, topicsDir := range topicsDirs {
		entries, readDirErr := os.ReadDir(topicsDir)
		if readDirErr != nil {
			continue
		}
		for i, de := range entries {
			if i >= 128 || de.IsDir() {
				continue
			}
			name := de.Name()
			lowName := strings.ToLower(name)
			if !strings.HasSuffix(lowName, ".md") || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") ||
				lowName == "readme.md" || lowName == "index.md" {
				continue
			}
			if seenCards[lowName] {
				continue
			}
			raw, readFileErr := readBoundedTopicFile(filepath.Join(topicsDir, name))
			if readFileErr != nil || raw == "" {
				continue
			}
			fileSlug := strings.TrimSuffix(name, filepath.Ext(name))
			canonSlug := canonicalWikiTopicCardSlug(fileSlug, raw)
			if seenCards["slug:"+canonSlug] {
				continue
			}
			score := scoreCrossRepoTopicCard(raw, fileSlug, root, rel)
			if score <= 0 {
				continue
			}
			seenCards[lowName] = true
			seenCards["slug:"+canonSlug] = true
			better := score > bestScore ||
				(score == bestScore && dirIdx < bestDirIdx) ||
				(score == bestScore && dirIdx == bestDirIdx && name < bestName)
			if better {
				bestScore = score
				bestDirIdx = dirIdx
				bestName = name
				bestRaw = raw
			}
		}
	}
	return bestName, bestRaw
}

func scoreCrossRepoTopicCard(rawCard, fileSlug, root, rel string) int {
	cleanRoot := filepath.Clean(root)
	repoBase := strings.ToLower(filepath.Base(cleanRoot))
	if repoBase == "" || repoBase == "." || repoBase == "/" {
		return 0
	}
	normRepo := strings.ReplaceAll(repoBase, "_", "-")
	c4Score := scoreCrossRepoC4Match(rawCard, cleanRoot, repoBase, normRepo, rel)
	slugScore := scoreCrossRepoSlugMatch(rawCard, fileSlug, normRepo)
	base := max(c4Score, slugScore)
	if c4Score > 0 && slugScore > 0 {
		base = c4Score + slugScore
	}
	if base == 0 {
		return 0
	}
	if rel != "" {
		if mentionsWikiRelPath(rel, rawCard) || repoEntryMentionsFile(cleanRoot, filepath.Join(cleanRoot, filepath.FromSlash(rel)), rawCard) {
			base += 25
		}
		if crossRepoRelMatchesSlugKeywords(rel, fileSlug) {
			base += 15
		}
	}
	return base
}

func scoreCrossRepoSlugMatch(rawCard, fileSlug, normRepo string) int {
	primary, aliases := parseWikiTopicSlugsAndAliases(fileSlug, rawCard)
	best := 0
	scoreKey := func(k string, exactScore, prefixScore, reverseScore int) {
		if strings.Contains(k, " ") {
			return
		}
		nk := strings.ReplaceAll(strings.ToLower(k), "_", "-")
		if nk == "" {
			return
		}
		sc := 0
		switch {
		case nk == normRepo:
			sc = exactScore
		case len(nk) >= 3 && !genericCrossRepoSlugs[nk] && strings.HasPrefix(normRepo, nk+"-"):
			sc = prefixScore + min(len(nk), 20)
		case len(normRepo) >= 3 && !genericCrossRepoSlugs[normRepo] && strings.HasPrefix(nk, normRepo+"-"):
			sc = reverseScore
		}
		if sc > best {
			best = sc
		}
	}
	for _, k := range primary {
		scoreKey(k, 80, 50, 35)
	}
	for _, k := range aliases {
		scoreKey(k, 70, 40, 30)
	}
	return best
}

func scoreCrossRepoC4Match(rawCard, cleanRoot, repoBase, normRepo, rel string) int {
	rootSlash := filepath.ToSlash(cleanRoot)
	homeSlash := ""
	if h := strings.TrimSpace(sources.Home()); h != "" {
		homeSlash = filepath.ToSlash(filepath.Clean(h))
	}
	inC4 := false
	best := 0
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
		if rel != "" && (containsBoundedSubpath(norm, rootSlash+"/"+rel) ||
			(strings.Contains(trim, "~/") && (containsBoundedSubpath(trim, "~/Projects/"+repoBase+"/"+rel) || containsBoundedSubpath(trim, "~/"+repoBase+"/"+rel)))) {
			return 100
		}
		if containsBoundedSubpath(norm, rootSlash) ||
			(strings.Contains(trim, "~/") && (containsBoundedSubpath(trim, "~/Projects/"+repoBase) || containsBoundedSubpath(trim, "~/"+repoBase))) {
			if best < 60 {
				best = 60
			}
			continue
		}
		if len(repoBase) >= 4 && !genericCrossRepoSlugs[normRepo] {
			lowNorm := strings.ToLower(norm)
			if strings.Contains(lowNorm, "/source/"+repoBase+".git") ||
				((strings.Contains(lowNorm, "file:///") || strings.Contains(trim, "~/")) && containsBoundedSubpath(lowNorm, "/"+repoBase)) {
				if best < 45 {
					best = 45
				}
			}
		}
	}
	return best
}

func crossRepoRelMatchesSlugKeywords(rel, fileSlug string) bool {
	slugParts := map[string]bool{}
	for p := range strings.SplitSeq(strings.ReplaceAll(strings.ToLower(fileSlug), "_", "-"), "-") {
		if len(p) >= 3 && !genericCrossRepoSlugs[p] {
			slugParts[p] = true
		}
	}
	if len(slugParts) == 0 {
		return false
	}
	for seg := range strings.SplitSeq(rel, "/") {
		base := strings.TrimSuffix(strings.ToLower(seg), strings.ToLower(filepath.Ext(seg)))
		for tok := range strings.SplitSeq(strings.ReplaceAll(base, "_", "-"), "-") {
			if slugParts[tok] {
				return true
			}
		}
	}
	return false
}

var wikiUpdatedLayouts = []string{
	time.RFC3339,
	time.RFC3339Nano,
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parseWikiTopicUpdated(rawCard string) (time.Time, string) {
	for line := range strings.SplitSeq(rawCard, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "## ") {
			break
		}
		k, v, ok := strings.Cut(trim, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "updated") {
			continue
		}
		rawVal := strings.Trim(strings.TrimSpace(v), "`\"'")
		if rawVal == "" {
			return time.Time{}, ""
		}
		for _, layout := range wikiUpdatedLayouts {
			if t, parseErr := time.Parse(layout, rawVal); parseErr == nil {
				return t, rawVal
			}
		}
		return time.Time{}, ""
	}
	return time.Time{}, ""
}

func isUsableGitRepo(gitRoot string) bool {
	if strings.TrimSpace(gitRoot) == "" {
		return false
	}
	dotGit := filepath.Join(gitRoot, ".git")
	fi, err := os.Stat(dotGit)
	if err != nil {
		return false
	}
	if fi.IsDir() {
		_, headErr := os.Stat(filepath.Join(dotGit, "HEAD"))
		return headErr == nil
	}
	return fi.Mode().IsRegular()
}

func extractWikiTopicAnchoredFiles(gitRoot, mainRoot, rawCard, curRel string) []string {
	var out []string
	seen := map[string]bool{}
	gitSlash := filepath.ToSlash(filepath.Clean(gitRoot))
	mainSlash := ""
	if mainRoot != "" {
		mainSlash = filepath.ToSlash(filepath.Clean(mainRoot))
	}
	repoBase := strings.ToLower(filepath.Base(filepath.Clean(gitRoot)))
	if mainRoot != "" {
		if mb := strings.ToLower(filepath.Base(filepath.Clean(mainRoot))); mb != "" && mb != "." && mb != "/" {
			repoBase = mb
		}
	}
	homeSlash := ""
	if h := strings.TrimSpace(sources.Home()); h != "" {
		homeSlash = filepath.ToSlash(filepath.Clean(h))
	}

	addRel := func(cand string) {
		if len(out) >= wikiTopicMaxAnchoredFiles {
			return
		}
		cand = strings.TrimSpace(cand)
		cand = strings.Trim(cand, "`\"'()[]{}<>,;:")
		if cand == "" || strings.HasPrefix(cand, "#") || strings.ContainsAny(cand, " \t\r\n*?") {
			return
		}
		if strings.HasPrefix(cand, "http://") || strings.HasPrefix(cand, "https://") {
			return
		}
		if after, ok := strings.CutPrefix(cand, "file://"); ok {
			cand = after
		}
		cand = expandWikiTilde(cand, homeSlash)
		if idx := strings.IndexByte(cand, '#'); idx >= 0 {
			cand = cand[:idx]
		}
		var rel string
		if strings.HasPrefix(cand, "/") {
			cleanAbs := filepath.ToSlash(filepath.Clean(cand))
			switch {
			case gitSlash != "" && strings.HasPrefix(cleanAbs, gitSlash+"/"):
				rel = strings.TrimPrefix(cleanAbs, gitSlash+"/")
			case mainSlash != "" && strings.HasPrefix(cleanAbs, mainSlash+"/"):
				rel = strings.TrimPrefix(cleanAbs, mainSlash+"/")
			case repoBase != "" && len(repoBase) >= 3:
				lowAbs := strings.ToLower(cleanAbs)
				marker := "/" + repoBase + "/"
				if pos := strings.LastIndex(lowAbs, marker); pos >= 0 {
					rel = cleanAbs[pos+len(marker):]
				}
			}
		} else {
			if strings.HasPrefix(cand, "-") || strings.HasPrefix(cand, "$") || strings.HasPrefix(cand, "~") {
				return
			}
			rel = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(cand)), "./")
		}
		rel = strings.TrimRight(rel, "/")
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") ||
			strings.HasPrefix(rel, "wiki/topics/") || strings.HasPrefix(rel, ".git/") || strings.HasPrefix(rel, ".deja/") {
			return
		}
		if seen[rel] {
			return
		}
		if _, statErr := os.Stat(filepath.Join(gitRoot, filepath.FromSlash(rel))); statErr != nil {
			return
		}
		seen[rel] = true
		out = append(out, rel)
	}

	if curRel != "" && mentionsWikiRelPath(curRel, rawCard) {
		addRel(curRel)
	}

	for line := range strings.SplitSeq(rawCard, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "## ") {
			low := strings.ToLower(trim)
			if strings.HasPrefix(low, "## 5.") || strings.Contains(low, "(c5)") || strings.Contains(low, "cheatsheet") {
				break
			}
			continue
		}
		if trim == "" || strings.Contains(strings.ToLower(trim), "sibling topic") {
			continue
		}
		extractFileURLCandidates(trim, addRel)
		extractBacktickCandidates(trim, addRel)
	}
	return out
}

func extractFileURLCandidates(line string, emit func(string)) {
	rest := line
	for {
		idx := strings.Index(rest, "file://")
		if idx < 0 {
			return
		}
		rest = rest[idx:]
		end := strings.IndexAny(rest, " \t)\"'<>`")
		if end < 0 {
			emit(rest)
			return
		}
		emit(rest[:end])
		rest = rest[end:]
	}
}

func extractBacktickCandidates(line string, emit func(string)) {
	rest := line
	for {
		start := strings.IndexByte(rest, '`')
		if start < 0 {
			return
		}
		rest = rest[start+1:]
		end := strings.IndexByte(rest, '`')
		if end < 0 {
			return
		}
		span := strings.TrimSpace(rest[:end])
		if strings.Contains(span, "/") || (strings.Contains(span, ".") && !strings.ContainsAny(span, " \t")) {
			emit(span)
		}
		rest = rest[end+1:]
	}
}

func wikiTopicStalenessTag(gitRoot, mainRoot, rawCard, curRel string) string {
	if strings.TrimSpace(gitRoot) == "" {
		return ""
	}
	updatedAt, updatedLabel := parseWikiTopicUpdated(rawCard)
	if updatedAt.IsZero() || updatedLabel == "" {
		return ""
	}
	if !isUsableGitRepo(gitRoot) {
		return ""
	}
	anchored := extractWikiTopicAnchoredFiles(gitRoot, mainRoot, rawCard, curRel)
	if len(anchored) == 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), wikiTopicGitStaleTimeout)
	defer cancel()
	args := make([]string, 0, 9+len(anchored))
	args = append(args,
		"-C", gitRoot,
		"log", "-n", "1",
		"--format=%ct",
		"--name-only",
		"--after="+updatedAt.UTC().Format(time.RFC3339),
		"--",
	)
	args = append(args, anchored...)
	rawOut, err := gitread.Command(ctx, args...).Output()
	if err != nil || len(rawOut) == 0 {
		return ""
	}
	var commitUnix int64
	parsedTime := false
	staleFile := ""
	for line := range strings.SplitSeq(string(rawOut), "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" {
			continue
		}
		if !parsedTime {
			ts, parseErr := strconv.ParseInt(trim, 10, 64)
			if parseErr != nil {
				return ""
			}
			commitUnix = ts
			parsedTime = true
			continue
		}
		rel := filepath.ToSlash(trim)
		if staleFile == "" || (curRel != "" && rel == curRel) {
			staleFile = rel
		}
	}
	if !parsedTime || commitUnix <= updatedAt.Unix() || staleFile == "" {
		return ""
	}
	safeFile := search.SafePath(staleFile)
	safeUpdated := search.SafeText(updatedLabel)
	if safeFile == "" || safeUpdated == "" {
		return ""
	}
	return wikiTopicStalePrefix + safeFile + " changed since " + safeUpdated + "]"
}
