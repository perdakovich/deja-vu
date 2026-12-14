package main

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/query"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
)

// topicScopeSpec holds the cross-repo matching signals resolved for an inline
// topic:<slug> operator, either from a discovered wiki/topics/<slug>.md card
// or from the slug alone when no card exists.
type topicScopeSpec struct {
	Slug            string
	CardName        string
	CardPath        string
	Board           string
	Tokens          []string
	Repos           []string
	Paths           []string
	HeadingKeywords []string
	QueryFallback   string
}

var (
	topicRepoPathRE  = regexp.MustCompile(`(?i)/(?:projects|repos|workspaces|source)/([a-z0-9][a-z0-9._-]{1,48})(?:/|\.git\b|$)`)
	topicBacktickRE  = regexp.MustCompile("`([^`\r\n]{2,140})`")
	topicFileLinkRE  = regexp.MustCompile(`file://([^\s)"'` + "`" + `<>#]+)`)
	topicTildePathRE = regexp.MustCompile(`~/([^\s)"'` + "`" + `<>#]+)`)
)

var topicGenericWords = map[string]bool{
	"about": true, "after": true, "agent": true, "agents": true, "always": true,
	"before": true, "build": true, "canonical": true, "cards": true, "check": true,
	"cheatsheet": true, "client": true, "clients": true, "commands": true,
	"concepts": true, "config": true, "connections": true, "constraints": true,
	"context": true, "cross": true, "current": true, "default": true, "discipline": true,
	"domain": true, "entry": true, "explicit": true, "files": true, "first": true,
	"gates": true, "guard": true, "guards": true, "index": true, "install": true,
	"invariant": true, "invariants": true, "local": true, "mental": true, "model": true,
	"never": true, "non-negotiable": true, "order": true, "output": true, "paths": true,
	"platform": true, "pointers": true, "points": true, "policy": true, "project": true,
	"projects": true, "repository": true, "rules": true, "runtime": true, "scope": true,
	"search": true, "server": true, "session": true, "sessions": true, "shared": true,
	"sharing": true, "sibling": true, "single": true, "source": true, "state": true,
	"status": true, "subsystem": true, "surface": true, "system": true, "tests": true,
	"topic": true, "topics": true, "unified": true, "verification": true, "workflow": true,
}

func topicRecallHeaderPrefix(topic string) string {
	t := strings.TrimSpace(topic)
	if t == "" {
		return ""
	}
	return "[topic:" + t + "] "
}

// resolveTopicScope discovers wiki/topics/<slug>.md across the active repo and
// shared/sibling topic directories (honoring policy/client gates) and extracts
// cross-repo matching signals. When no card exists, it degrades cleanly to
// slug-based matching.
func resolveTopicScope(cwd, slug string, pol policy.Policy, activation, clientName string) topicScopeSpec {
	canon := strings.ToLower(strings.TrimSpace(slug))
	spec := topicScopeSpec{
		Slug:          canon,
		QueryFallback: canon,
	}
	if canon == "" {
		return spec
	}
	addTopicSlugVariants(&spec, canon)

	cardName, cardPath, rawCard := findTopicCardForSlug(cwd, canon, pol, activation, clientName)
	if rawCard != "" {
		spec.CardName = cardName
		spec.CardPath = cardPath
		fileSlug := strings.TrimSuffix(cardName, filepath.Ext(cardName))
		extractTopicCardSignals(&spec, fileSlug, cardName, cardPath, rawCard)
	}
	if spec.QueryFallback == "" {
		spec.QueryFallback = canon
	}
	return spec
}

func addTopicSlugVariants(spec *topicScopeSpec, raw string) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return
	}
	hyphen := strings.ReplaceAll(s, "_", "-")
	under := strings.ReplaceAll(s, "-", "_")
	for _, v := range []string{s, hyphen, under} {
		spec.Tokens = appendUniqueString(spec.Tokens, v)
		if !genericCrossRepoSlugs[v] && v != "beanp" {
			spec.Repos = appendUniqueString(spec.Repos, v)
		} else if v == spec.Slug {
			spec.Repos = appendUniqueString(spec.Repos, v)
		}
	}
	if spaced := strings.ReplaceAll(hyphen, "-", " "); spaced != hyphen && strings.Contains(spaced, " ") {
		spec.Tokens = appendUniqueString(spec.Tokens, spaced)
	}
}

func collectAllowedTopicDirs(cwd string, pol policy.Policy, activation, clientName string) []string {
	dirCache := make(map[string]string, 16)
	var activeRoot string
	if strings.TrimSpace(cwd) != "" {
		activeRoot = sources.RepoRoot(cwd)
	}
	col := newTopicDirCollector()
	if activeRoot != "" {
		inRepo := filepath.Join(activeRoot, "wiki", "topics")
		if existingDir(inRepo) != "" && wikiTopicDirAllowed(pol, activation, clientName, inRepo, dirCache) {
			col.addExisting(inRepo)
		}
	} else if strings.TrimSpace(cwd) != "" {
		localDir := filepath.Join(cwd, "wiki", "topics")
		if existingDir(localDir) != "" && wikiTopicDirAllowed(pol, activation, clientName, localDir, dirCache) {
			col.addExisting(localDir)
		}
	}
	for _, shared := range resolveSharedTopicCardsDirs(activeRoot) {
		if wikiTopicDirAllowed(pol, activation, clientName, shared, dirCache) {
			col.addExisting(shared)
		}
	}
	return col.dirs
}

func findTopicCardForSlug(cwd, slug string, pol policy.Policy, activation, clientName string) (cardName, cardPath, rawCard string) {
	dirs := collectAllowedTopicDirs(cwd, pol, activation, clientName)
	if len(dirs) == 0 {
		return "", "", ""
	}
	normSlug := strings.ReplaceAll(slug, "_", "-")
	candNames := []string{slug + ".md"}
	if normSlug != slug {
		candNames = appendUniqueString(candNames, normSlug+".md")
	}
	if under := strings.ReplaceAll(slug, "-", "_"); under != slug {
		candNames = appendUniqueString(candNames, under+".md")
	}
	for _, d := range dirs {
		for _, name := range candNames {
			p := filepath.Join(d, name)
			raw, readErr := readBoundedTopicFile(p)
			if readErr == nil && raw != "" {
				return name, p, raw
			}
		}
	}
	for _, d := range dirs {
		entries, dirErr := os.ReadDir(d)
		if dirErr != nil {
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
			p := filepath.Join(d, name)
			raw, readErr := readBoundedTopicFile(p)
			if readErr != nil || raw == "" {
				continue
			}
			fileSlug := strings.TrimSuffix(name, filepath.Ext(name))
			primary, aliases := parseWikiTopicSlugsAndAliases(fileSlug, raw)
			for _, key := range slices.Concat(primary, aliases) {
				nk := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "_", "-")
				if nk == normSlug || key == slug {
					return name, p, raw
				}
			}
		}
	}
	return "", "", ""
}

func extractTopicCardSignals(spec *topicScopeSpec, fileSlug, cardName, cardPath, rawCard string) {
	if board := parseWikiTopicBoard(rawCard); board != "" {
		spec.Board = strings.ToLower(board)
		bareBoard := strings.TrimPrefix(spec.Board, "#")
		if len(bareBoard) >= 2 && bareBoard != "beanp" && bareBoard != "infra" &&
			!genericCrossRepoSlugs[bareBoard] && !topicGenericWords[bareBoard] {
			addTopicSlugVariants(spec, bareBoard)
		}
	}
	primary, aliases := parseWikiTopicSlugsAndAliases(fileSlug, rawCard)
	for _, k := range slices.Concat(primary, aliases) {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" || topicGenericWords[k] {
			continue
		}
		if strings.Contains(k, " ") {
			spec.Tokens = appendUniqueString(spec.Tokens, k)
		} else {
			addTopicSlugVariants(spec, k)
		}
	}
	lowCardName := strings.ToLower(cardName)
	if lowCardName != "" {
		spec.Paths = appendUniqueString(spec.Paths, "wiki/topics/"+lowCardName)
		if cardRoot := sources.RepoRoot(filepath.Dir(cardPath)); cardRoot != "" {
			if cardRepo := strings.ToLower(filepath.Base(filepath.Clean(cardRoot))); cardRepo != "" && cardRepo != "." && cardRepo != "/" && cardRepo != string(filepath.Separator) {
				spec.Paths = appendUniqueString(spec.Paths, cardRepo+"/wiki/topics/"+lowCardName)
			}
		}
	}

	homeSlash := ""
	if h := strings.TrimSpace(sources.Home()); h != "" {
		homeSlash = filepath.ToSlash(filepath.Clean(h))
	}
	inC5 := false
	for rawLine := range strings.SplitSeq(strings.ReplaceAll(rawCard, "\r\n", "\n"), "\n") {
		trim := strings.TrimSpace(rawLine)
		if trim == "" || trim == "---" {
			continue
		}
		if strings.HasPrefix(trim, "# ") {
			extractTopicTitleTokens(spec, strings.TrimSpace(strings.TrimPrefix(trim, "# ")))
			continue
		}
		if strings.HasPrefix(trim, "## ") {
			lowH := strings.ToLower(trim)
			inC5 = strings.HasPrefix(lowH, "## 5.") || strings.Contains(lowH, "(c5)") || strings.Contains(lowH, "cheatsheet")
			continue
		}
		if inC5 {
			continue
		}
		lowTrim := strings.ToLower(trim)
		if strings.Contains(lowTrim, "sibling topic") {
			continue
		}
		if bold, _ := splitMarkdownBoldLead(stripMarkdownListPrefix(trim)); bold != "" {
			extractTopicHeadingKeywords(spec, bold)
		}
		norm := expandWikiTilde(trim, homeSlash)
		extractTopicPathsAndReposFromLine(spec, norm, lowCardName)
	}
}

func extractTopicTitleTokens(spec *topicScopeSpec, title string) {
	cleaned := strings.TrimSpace(title)
	if after, ok := strings.CutPrefix(strings.ToLower(cleaned), "topic:"); ok {
		cleaned = strings.TrimSpace(after)
	}
	toks := query.Tokens(cleaned)
	for _, tok := range toks {
		if len(tok) < 3 || query.IsStopWord(tok) || topicGenericWords[tok] || genericCrossRepoSlugs[tok] {
			continue
		}
		if len(toks) == 1 {
			addTopicSlugVariants(spec, tok)
		} else if utf8.RuneCountInString(tok) >= 5 {
			spec.HeadingKeywords = appendUniqueString(spec.HeadingKeywords, tok)
		}
	}
}

func extractTopicHeadingKeywords(spec *topicScopeSpec, heading string) {
	clean := cleanWikiC3Text(heading)
	for _, tok := range query.Tokens(clean) {
		if utf8.RuneCountInString(tok) < 5 || topicGenericWords[tok] || genericCrossRepoSlugs[tok] {
			continue
		}
		if strings.Contains(tok, "/") || strings.Contains(tok, ".") {
			continue
		}
		spec.HeadingKeywords = appendUniqueString(spec.HeadingKeywords, tok)
	}
}

func extractTopicPathsAndReposFromLine(spec *topicScopeSpec, line, ownCardName string) {
	addRepo := func(raw string) {
		r := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(raw, ".git")))
		if r == "" || genericCrossRepoSlugs[r] || topicGenericWords[r] {
			return
		}
		if r == "beanp" && spec.Slug != "beanp" {
			return
		}
		spec.Repos = appendUniqueString(spec.Repos, r)
		spec.Tokens = appendUniqueString(spec.Tokens, r)
	}
	addPath := func(raw string) {
		p := normalizeTopicAnchorPath(raw, ownCardName)
		if p == "" {
			return
		}
		spec.Paths = appendUniqueString(spec.Paths, p)
		// Also extract directory anchor (e.g. "cmd/deja/daemon.go" -> "cmd/deja/")
		// when there are at least 3 segments or a known code directory prefix.
		if !strings.HasSuffix(p, "/") {
			if idx := strings.LastIndexByte(p, '/'); idx > 0 {
				dirPart := p[:idx+1]
				segs := strings.Split(strings.TrimRight(dirPart, "/"), "/")
				if len(segs) >= 2 && !strings.HasPrefix(dirPart, "wiki/topics/") {
					spec.Paths = appendUniqueString(spec.Paths, dirPart)
				}
			}
		}
	}

	for _, m := range topicRepoPathRE.FindAllStringSubmatch(line, -1) {
		if len(m) >= 2 {
			addRepo(m[1])
		}
	}
	for _, m := range topicFileLinkRE.FindAllStringSubmatch(line, -1) {
		if len(m) < 2 {
			continue
		}
		rawPath := m[1]
		for _, rm := range topicRepoPathRE.FindAllStringSubmatch(rawPath, -1) {
			if len(rm) >= 2 {
				addRepo(rm[1])
			}
		}
		if rel := extractRepoRelAnchor(rawPath); rel != "" {
			addPath(rel)
		}
	}
	for _, m := range topicTildePathRE.FindAllStringSubmatch(line, -1) {
		if len(m) < 2 {
			continue
		}
		rawPath := "/" + m[1]
		for _, rm := range topicRepoPathRE.FindAllStringSubmatch(rawPath, -1) {
			if len(rm) >= 2 {
				addRepo(rm[1])
			}
		}
		if rel := extractRepoRelAnchor(rawPath); rel != "" {
			addPath(rel)
		}
	}
	for _, m := range topicBacktickRE.FindAllStringSubmatch(line, -1) {
		if len(m) < 2 {
			continue
		}
		cand := strings.TrimSpace(m[1])
		if strings.ContainsAny(cand, " \t*?") || strings.HasPrefix(cand, "http://") || strings.HasPrefix(cand, "https://") {
			continue
		}
		if strings.HasPrefix(cand, "/") {
			for _, rm := range topicRepoPathRE.FindAllStringSubmatch(cand, -1) {
				if len(rm) >= 2 {
					addRepo(rm[1])
				}
			}
			if rel := extractRepoRelAnchor(cand); rel != "" {
				addPath(rel)
			}
			continue
		}
		if strings.Contains(cand, "/") {
			addPath(cand)
		}
	}
}

func extractRepoRelAnchor(absPath string) string {
	slash := strings.ToLower(strings.TrimRight(filepath.ToSlash(absPath), "/"))
	for _, marker := range []string{"/projects/", "/repos/", "/workspaces/", "/source/"} {
		idx := strings.Index(slash, marker)
		if idx < 0 {
			continue
		}
		rest := slash[idx+len(marker):]
		slashIdx := strings.IndexByte(rest, '/')
		if slashIdx < 0 {
			return ""
		}
		rel := rest[slashIdx+1:]
		if rel == "" {
			return ""
		}
		return rel
	}
	return ""
}

func normalizeTopicAnchorPath(raw, ownCardName string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.Trim(s, "`\"'()[]{}<>,;:")
	s = strings.TrimPrefix(s, "./")
	if s == "" || strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".") || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "~") {
		return ""
	}
	if strings.ContainsAny(s, " \t\r\n*?") || strings.Contains(s, "://") {
		return ""
	}
	if strings.Contains(s, "wiki/topics/") {
		if ownCardName == "" || (!strings.HasSuffix(s, "/"+ownCardName) && s != "wiki/topics/"+ownCardName) {
			return ""
		}
		return s
	}
	trimmed := strings.TrimRight(s, "/")
	segs := strings.Split(trimmed, "/")
	if len(segs) < 2 {
		return ""
	}
	// Reject purely generic 2-segment paths where neither segment is distinctive.
	if len(segs) == 2 && genericCrossRepoSlugs[segs[0]] && genericCrossRepoSlugs[segs[1]] {
		return ""
	}
	return s
}

// filterHitsByTopic filters hits strictly to sessions matching spec, preserving
// original ranking order.
func filterHitsByTopic(hits []search.Hit, spec topicScopeSpec) []search.Hit {
	if spec.Slug == "" || len(hits) == 0 {
		return hits
	}
	kept := make([]search.Hit, 0, len(hits))
	for _, h := range hits {
		if scoreHitForTopic(h, nil, spec) > 0 {
			kept = append(kept, h)
		}
	}
	return kept
}

func filterHitsByTopicWithMeta(dir string, hits []search.Hit, spec topicScopeSpec) []search.Hit {
	if spec.Slug == "" || len(hits) == 0 {
		return hits
	}
	var metaByKey map[string]index.SessionMeta
	if dir != "" {
		if metas, err := index.AllMetaShared(dir); err == nil && len(metas) > 0 {
			metaByKey = make(map[string]index.SessionMeta, len(metas))
			for _, m := range metas {
				metaByKey[m.Key()] = m
			}
		}
	}
	kept := make([]search.Hit, 0, len(hits))
	for _, h := range hits {
		var mp *index.SessionMeta
		if m, ok := metaByKey[h.Session.Key()]; ok {
			mp = &m
		}
		if scoreHitForTopic(h, mp, spec) > 0 {
			kept = append(kept, h)
		}
	}
	return kept
}

// applyTopicScopeToSearch resolves o.Topic and filters hits to topic-matching
// sessions across repos while honoring policy/client access gates.
func applyTopicScopeToSearch(dir, cwd string, o search.Options, hits []search.Hit, activation, clientName string) ([]search.Hit, topicScopeSpec) {
	if strings.TrimSpace(o.Topic) == "" {
		return hits, topicScopeSpec{}
	}
	spec := resolveTopicScope(cwd, o.Topic, policy.Load(), activation, clientName)
	return filterHitsByTopicWithMeta(dir, hits, spec), spec
}

func scoreHitForTopic(h search.Hit, meta *index.SessionMeta, spec topicScopeSpec) int {
	touched := h.Session.Touched
	settled := ""
	title := h.Session.Title
	if meta != nil {
		if len(touched) == 0 {
			touched = meta.Touched
		} else if len(meta.Touched) > 0 {
			touched = slices.Concat(touched, meta.Touched)
		}
		settled = meta.Settled
		if title == "" {
			title = meta.Title
		}
	}
	return scoreSessionForTopic(h.Session.Project, title, settled, touched, h.Snippets, h.Session.Messages, spec)
}

func scoreMetaForTopic(m index.SessionMeta, spec topicScopeSpec) int {
	return scoreSessionForTopic(m.Project, m.Title, m.Settled, m.Touched, nil, nil, spec)
}

func scoreSessionForTopic(project, title, settled string, touched, snippets []string, msgs []model.Message, spec topicScopeSpec) int {
	score := 0
	if projectMatchesTopic(project, spec) {
		score += 100
	}
	if ts := touchedMatchesTopic(touched, spec); ts > 0 {
		score += ts
	}
	if title != "" {
		if s := textMatchesTopic(strings.ToLower(title), spec, 80, 75, 70); s > 0 {
			score += s
		}
	}
	if settled != "" {
		if s := textMatchesTopic(strings.ToLower(settled), spec, 75, 70, 60); s > 0 {
			score += s
		}
	}
	if score == 0 && len(snippets) > 0 {
		for _, sn := range snippets {
			if s := textMatchesTopic(strings.ToLower(sn), spec, 75, 70, 50); s > 0 {
				score += s
				break
			}
		}
	}
	if score == 0 && len(msgs) > 0 {
		const maxScanBytes = 32 * 1024
		scanned := 0
		for _, msg := range msgs {
			text := msg.Text
			if text == "" {
				continue
			}
			if scanned+len(text) > maxScanBytes {
				remain := maxScanBytes - scanned
				if remain <= 0 {
					break
				}
				text = text[:remain]
			}
			scanned += len(text)
			if s := textMatchesTopic(strings.ToLower(text), spec, 75, 70, 50); s > 0 {
				score += s
				break
			}
		}
	}
	if score == 0 && len(spec.HeadingKeywords) >= 2 {
		if countTopicHeadingHits(title, settled, snippets, msgs, spec.HeadingKeywords) >= 2 {
			score += 40
		}
	}
	return score
}

func projectMatchesTopic(project string, spec topicScopeSpec) bool {
	bare := strings.ToLower(filepath.ToSlash(strings.TrimSpace(model.BareProject(project))))
	if bare == "" {
		return false
	}
	for _, repo := range spec.Repos {
		if bare == repo || topicHasPathSegment(bare, repo) {
			return true
		}
	}
	for _, tok := range spec.Tokens {
		if strings.Contains(tok, " ") || genericCrossRepoSlugs[tok] || (tok == "beanp" && spec.Slug != "beanp") {
			continue
		}
		if bare == tok || topicHasPathSegment(bare, tok) || containsBoundedTopicToken(bare, tok) {
			return true
		}
	}
	return false
}

func touchedMatchesTopic(touched []string, spec topicScopeSpec) int {
	best := 0
	ownCard := strings.ToLower(spec.CardName)
	for _, raw := range touched {
		p := strings.ToLower(filepath.ToSlash(strings.TrimSpace(raw)))
		if p == "" {
			continue
		}
		isOtherTopicCard := strings.Contains(p, "/wiki/topics/") || strings.HasPrefix(p, "wiki/topics/")
		if isOtherTopicCard {
			if ownCard != "" && (strings.HasSuffix(p, "/"+ownCard) || p == "wiki/topics/"+ownCard) {
				if best < 95 {
					best = 95
				}
			}
			continue
		}
		for _, anchor := range spec.Paths {
			if topicPathContainsAnchor(p, anchor) {
				if best < 90 {
					best = 90
				}
				break
			}
		}
		if best >= 90 {
			continue
		}
		for _, repo := range spec.Repos {
			if topicHasPathSegment(p, repo) {
				if best < 80 {
					best = 80
				}
				break
			}
		}
		if best >= 80 {
			continue
		}
		for _, tok := range spec.Tokens {
			if strings.Contains(tok, " ") || len(tok) < 3 || genericCrossRepoSlugs[tok] || (tok == "beanp" && spec.Slug != "beanp") {
				continue
			}
			if topicHasPathSegment(p, tok) || strings.HasSuffix(p, "/"+tok+".md") {
				if best < 65 {
					best = 65
				}
				break
			}
		}
	}
	return best
}

func textMatchesTopic(low string, spec topicScopeSpec, boardWeight, pathWeight, tokenWeight int) int {
	if low == "" {
		return 0
	}
	if spec.Board != "" && containsBoundedTopicToken(low, spec.Board) {
		return boardWeight
	}
	for _, anchor := range spec.Paths {
		if topicPathContainsAnchor(low, anchor) {
			return pathWeight
		}
	}
	for _, tok := range spec.Tokens {
		if containsBoundedTopicToken(low, tok) {
			return tokenWeight
		}
	}
	return 0
}

func countTopicHeadingHits(title, settled string, snippets []string, msgs []model.Message, keywords []string) int {
	var b strings.Builder
	b.WriteString(strings.ToLower(title))
	b.WriteByte(' ')
	b.WriteString(strings.ToLower(settled))
	for _, sn := range snippets {
		b.WriteByte(' ')
		b.WriteString(strings.ToLower(sn))
	}
	const maxMsgBytes = 8 * 1024
	used := 0
	for _, msg := range msgs {
		if used >= maxMsgBytes {
			break
		}
		t := msg.Text
		if used+len(t) > maxMsgBytes {
			t = t[:maxMsgBytes-used]
		}
		used += len(t)
		b.WriteByte(' ')
		b.WriteString(strings.ToLower(t))
	}
	hay := b.String()
	hits := 0
	for _, kw := range keywords {
		if containsBoundedTopicToken(hay, kw) {
			hits++
			if hits >= 2 {
				return hits
			}
		}
	}
	return hits
}

func topicHasPathSegment(path, seg string) bool {
	if path == "" || seg == "" {
		return false
	}
	if path == seg {
		return true
	}
	if strings.HasPrefix(path, seg+"/") || strings.HasSuffix(path, "/"+seg) {
		return true
	}
	return strings.Contains(path, "/"+seg+"/")
}

func topicPathContainsAnchor(haystack, anchor string) bool {
	if haystack == "" || anchor == "" {
		return false
	}
	needle := strings.TrimRight(anchor, "/")
	if needle == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(haystack[offset:], needle)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		end := pos + len(needle)
		leftOK := pos == 0 || isTopicPathLeftBoundary(haystack[pos-1])
		rightOK := end == len(haystack) || isTopicPathRightBoundary(haystack[end])
		if leftOK && rightOK {
			return true
		}
		offset = pos + len(needle)
	}
}

func isTopicPathLeftBoundary(b byte) bool {
	switch b {
	case '/', '`', '"', '\'', '(', '[', '{', ' ', '\t', '\n', '\r', ':', ',', ';', '=':
		return true
	}
	return false
}

func isTopicPathRightBoundary(b byte) bool {
	switch b {
	case '/', '`', '"', '\'', ')', ']', '}', ' ', '\t', '\n', '\r', ':', ',', ';', '#', '?':
		return true
	}
	return false
}

func containsBoundedTopicToken(haystack, token string) bool {
	if haystack == "" || token == "" {
		return false
	}
	firstRune, _ := utf8.DecodeRuneInString(token)
	lastRune, _ := utf8.DecodeLastRuneInString(token)
	checkLeft := unicode.IsLetter(firstRune) || unicode.IsDigit(firstRune)
	checkRight := unicode.IsLetter(lastRune) || unicode.IsDigit(lastRune)

	start := 0
	for {
		idx := strings.Index(haystack[start:], token)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(token)
		leftOK := !checkLeft || pos == 0
		if !leftOK {
			r, _ := utf8.DecodeLastRuneInString(haystack[:pos])
			leftOK = !(unicode.IsLetter(r) || unicode.IsDigit(r))
		}
		rightOK := !checkRight || end == len(haystack)
		if !rightOK {
			r, _ := utf8.DecodeRuneInString(haystack[end:])
			rightOK = !(unicode.IsLetter(r) || unicode.IsDigit(r))
		}
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
}

// rankBareTopicRecall answers bare `topic:<slug>` queries (with no extra query
// text) by combining manifest-level cross-repo topic matching (catching repo
// sessions that never spell the slug in prose) with lexical fallback hits for
// spec.QueryFallback (catching umbrella/wiki sessions whose title/touched lack
// the slug), strictly enforcing policy and client access gates.
func rankBareTopicRecall(dir string, o search.Options, spec topicScopeSpec, live map[string]bool, activation, clientName string, window int, progress io.Writer) (index.SearchResult, search.Options, []search.Hit, int, error) {
	if activation == "" {
		activation = policy.ActivationMCP
	}
	pol := policy.Load()
	metas, metaErr := index.AllMetaShared(dir)
	if metaErr != nil {
		metas = nil
	}

	type scoredMeta struct {
		meta  index.SessionMeta
		score int
	}
	var matchedMetas []scoredMeta
	metaByKey := make(map[string]index.SessionMeta, len(metas))
	hiddenKeys := make(map[string]bool)
	for _, m := range metas {
		metaByKey[m.Key()] = m
		if sources.HarnessExcluded(m.Harness) || pol.Ignored(m.Path, m.Project) {
			continue
		}
		if !metaMatchesTopicFilters(m, o, live) {
			continue
		}
		sc := scoreMetaForTopic(m, spec)
		if sc <= 0 {
			continue
		}
		if !metaVisible(pol, activation, m, clientName) {
			hiddenKeys[m.Key()] = true
			continue
		}
		matchedMetas = append(matchedMetas, scoredMeta{meta: m, score: sc})
	}
	sort.SliceStable(matchedMetas, func(i, j int) bool {
		if o.Sort == search.SortDate {
			return matchedMetas[i].meta.Updated.After(matchedMetas[j].meta.Updated)
		}
		if matchedMetas[i].score != matchedMetas[j].score {
			return matchedMetas[i].score > matchedMetas[j].score
		}
		return matchedMetas[i].meta.Updated.After(matchedMetas[j].meta.Updated)
	})

	// Run lexical fallback search using spec.QueryFallback so umbrella sessions
	// discussing the topic only in conversation turns are also discovered.
	lexOpt := o
	lexOpt.Query = spec.QueryFallback
	lexOpt.DeferSnippets = false
	lexOpt.Activation = activation
	if window > 0 {
		lexOpt.Window = max(window*4, 80)
	}
	var lexHits []search.Hit
	if lexOpt.Query != "" {
		if lexRes, lerr := index.SearchWithRecoveryDetailed(dir, lexOpt, progress); lerr == nil {
			ss := withoutExcludedSessions(search.WithoutIgnored(lexRes.Sessions), live)
			var rawHits []search.Hit
			if lexRes.Tier == search.TierRelevance {
				rawHits = search.RelevanceHitsWeighted(ss, relevanceMatchTermsFor(lexOpt.Query, lexRes), lexRes.TermIDF)
			} else if lexRes.Tier != search.TierError {
				rawHits, _ = search.Run(ss, lexOpt)
			}
			var topicMatched []search.Hit
			for _, h := range rawHits {
				var mp *index.SessionMeta
				if m, ok := metaByKey[h.Session.Key()]; ok {
					mp = &m
				}
				if sc := scoreHitForTopic(h, mp, spec); sc > 0 {
					h.Tier = search.TierExact
					if float64(sc) > h.Score {
						h.Score = float64(sc)
					}
					topicMatched = append(topicMatched, h)
				}
			}
			allowedLex, _ := policyFilterHitsCountedForClient(activation, clientName, topicMatched)
			allowedKeys := make(map[string]bool, len(allowedLex))
			for _, h := range allowedLex {
				allowedKeys[h.Session.Key()] = true
			}
			for _, h := range topicMatched {
				if !allowedKeys[h.Session.Key()] {
					hiddenKeys[h.Session.Key()] = true
				}
			}
			lexHits = allowedLex
		}
	}

	byKey := make(map[string]search.Hit, len(lexHits)+len(matchedMetas))
	scoreByKey := make(map[string]int, len(lexHits)+len(matchedMetas))
	for _, h := range lexHits {
		k := h.Session.Key()
		byKey[k] = h
		var mp *index.SessionMeta
		if m, ok := metaByKey[k]; ok {
			mp = &m
		}
		scoreByKey[k] = max(scoreByKey[k], scoreHitForTopic(h, mp, spec))
	}

	maxLoad := max(window*3, 60)
	if window <= 0 {
		maxLoad = max(len(matchedMetas), 60)
		if maxLoad > 200 {
			maxLoad = 200
		}
	}
	var toLoad []index.Identity
	toLoadMeta := make(map[string]scoredMeta, maxLoad)
	for _, sm := range matchedMetas {
		k := sm.meta.Key()
		if _, exists := byKey[k]; exists {
			if sm.score > scoreByKey[k] {
				scoreByKey[k] = sm.score
			}
			continue
		}
		if len(toLoad) >= maxLoad {
			break
		}
		toLoad = append(toLoad, index.Identity{Harness: sm.meta.Harness, ID: sm.meta.ID})
		toLoadMeta[k] = sm
	}
	if len(toLoad) > 0 {
		roles := bareTopicLoadRoles(o.Role)
		loaded, loadErr := index.FindManyByIdentityInRoles(dir, toLoad, roles)
		if loadErr == nil {
			for _, s := range loaded {
				k := s.Key()
				sm, ok := toLoadMeta[k]
				if !ok {
					continue
				}
				if hit, keep := buildBareTopicHit(s, sm.meta, o, spec, sm.score); keep {
					byKey[k] = hit
					scoreByKey[k] = sm.score
				}
			}
		}
	}

	merged := make([]search.Hit, 0, len(byKey))
	for _, h := range byKey {
		merged = append(merged, h)
	}
	sort.SliceStable(merged, func(i, j int) bool {
		if o.Sort == search.SortDate {
			return merged[i].Session.Updated.After(merged[j].Session.Updated)
		}
		si := scoreByKey[merged[i].Session.Key()]
		sj := scoreByKey[merged[j].Session.Key()]
		if si != sj {
			return si > sj
		}
		if !merged[i].Session.Updated.Equal(merged[j].Session.Updated) {
			return merged[i].Session.Updated.After(merged[j].Session.Updated)
		}
		return merged[i].Session.Key() < merged[j].Session.Key()
	})

	merged = dropCopiedHits(dir, merged)
	policyHidden := len(hiddenKeys)
	var extraHidden int
	merged, extraHidden = policyFilterHitsCountedForClient(activation, clientName, merged)
	policyHidden += extraHidden
	if clientName != "" {
		var clientHidden int
		merged, clientHidden = filterHitsForClient(merged, clientName)
		policyHidden += clientHidden
	}

	res := index.SearchResult{
		Tier:  search.TierExact,
		Total: len(merged),
	}
	o.Tier = search.TierExact
	o.Query = spec.QueryFallback
	return res, o, merged, policyHidden, nil
}

func metaMatchesTopicFilters(m index.SessionMeta, o search.Options, live map[string]bool) bool {
	if live[m.ID] || o.ExcludeSessions[m.ID] {
		return false
	}
	if o.Harness != "" && !strings.EqualFold(m.Harness, o.Harness) {
		return false
	}
	if o.Session != "" && !strings.HasPrefix(strings.ToLower(m.ID), strings.ToLower(o.Session)) {
		return false
	}
	if wants := o.ProjectWants(); len(wants) > 0 && !query.ProjectAnyMatches(m.Project, "", wants) {
		return false
	}
	if !o.TimeMatches(m.Updated) {
		return false
	}
	return true
}

func bareTopicLoadRoles(role string) map[string]bool {
	roles := map[string]bool{
		"user":               true,
		"assistant":          true,
		"edit":               true,
		"wrote":              true,
		"command":            true,
		index.RoleStubOthers: true,
	}
	if role != "" {
		roles[role] = true
		if role == "tool" {
			roles["tool-output"] = true
		}
	}
	return roles
}

func buildBareTopicHit(s model.Session, m index.SessionMeta, o search.Options, spec topicScopeSpec, score int) (search.Hit, bool) {
	if _, hasCut := o.ExcludeUpTo[s.ID]; hasCut {
		s = cutSession(s, o)
		if len(s.Messages) == 0 {
			return search.Hit{}, false
		}
	}
	if o.Role != "" {
		filtered := make([]model.Message, 0, len(s.Messages))
		for _, msg := range s.Messages {
			if model.RoleMatches(msg.Role, o.Role) {
				filtered = append(filtered, msg)
			}
		}
		if len(filtered) == 0 {
			return search.Hit{}, false
		}
		s.Messages = filtered
	}
	if len(s.Touched) == 0 {
		s.Touched = slices.Clone(m.Touched)
	}
	if s.Title == "" {
		s.Title = m.Title
	}
	if s.Updated.IsZero() {
		s.Updated = m.Updated
	}
	if s.Started.IsZero() {
		s.Started = m.Started
	}
	snippets := make([]string, 0, 2)
	if o.Role == "" && strings.TrimSpace(m.Settled) != "" {
		snippets = append(snippets, clipTopicSnippet(m.Settled, 220))
	}
	bestMsg := pickTopicMessageSnippet(s.Messages, o.Role, spec)
	if bestMsg != "" {
		clipped := clipTopicSnippet(bestMsg, 220)
		if !slices.Contains(snippets, clipped) {
			snippets = append(snippets, clipped)
		}
	}
	if len(snippets) == 0 && strings.TrimSpace(s.Title) != "" {
		snippets = append(snippets, clipTopicSnippet(s.Title, 220))
	}
	return search.Hit{
		Session:  s,
		Count:    max(1, len(snippets)),
		Snippets: snippets,
		Score:    float64(score),
		Tier:     search.TierExact,
	}, true
}

func pickTopicMessageSnippet(msgs []model.Message, role string, spec topicScopeSpec) string {
	var fallback string
	for _, msg := range msgs {
		t := strings.TrimSpace(msg.Text)
		if t == "" {
			continue
		}
		if role == "" && msg.Role != "user" && msg.Role != "assistant" {
			continue
		}
		if fallback == "" {
			fallback = t
		}
		if textMatchesTopic(strings.ToLower(t), spec, 1, 1, 1) > 0 {
			return t
		}
	}
	return fallback
}

func clipTopicSnippet(s string, maxBytes int) string {
	clean := strings.Join(strings.Fields(search.SafeLine(s)), " ")
	if len(clean) <= maxBytes {
		return clean
	}
	return strings.TrimSpace(trimUTF8(clean, maxBytes-len("…"))) + "…"
}
