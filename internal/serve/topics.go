package serve

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
)

type parsedTopic struct {
	slug         string
	title        string
	domain       string
	board        string
	updatedTime  time.Time
	updatedStr   string
	c1Summary    string
	c3Invariants []string
	c4Pointers   []string
	aliases      []string
	rawAliases   []string
	c4Repos      []string
	c4Hosts      []string
	c4Sessions   []string
}

var (
	topicHeadingRE    = regexp.MustCompile(`^##\s+(.*)$`)
	mdListPrefixRE    = regexp.MustCompile(`^(?:[-*+]|\d+[.)])\s+`)
	fileSchemeLinkRE  = regexp.MustCompile(`\[([^\]]+)\]\(file:///[^)]+\)`)
	c4RepoPathRE      = regexp.MustCompile(`(?i)/(?:projects|repos|workspaces)/([a-z0-9][a-z0-9._-]{1,40})(?:/|$)`)
	c4BeanpSrcRE      = regexp.MustCompile(`(?i)/beanp/src/([a-z0-9][a-z0-9._-]{1,40})(?:/|$)`)
	c4TmpAIPathRE     = regexp.MustCompile(`(?i)/tmp/ai/([a-z0-9][a-z0-9._-]{1,40})(?:/([a-z0-9][a-z0-9._-]{1,40}))?(?:/|$)`)
	c4SSHHostRE       = regexp.MustCompile(`(?i)\bssh\s+(?:-[a-z0-9]+\s+\S+\s+)*(?:[a-z0-9._-]+@)?([a-z0-9][a-z0-9._-]{1,40})\b`)
	c4SessionLinkRE   = regexp.MustCompile(`(?i)\b(?:conversation|session)://([a-z0-9][a-z0-9._-]{3,80})`)
	vaultTopicPathRE  = regexp.MustCompile(`(?:file://)?[^\s"'` + "`" + `()\[\]<>]*/wiki/topics/[^\s"'` + "`" + `()\[\]<>]*`)
	vaultGorgeVaultRE = regexp.MustCompile(`(?:file://)?[^\s"'` + "`" + `()\[\]<>]*(?:/documents/notes/gorge/|/gorge/(?:gemini|ai-mode)/)[^\s"'` + "`" + `()\[\]<>]*`)
	vaultAnyGorgeRE   = regexp.MustCompile(`(?:file://)?[^\s"'` + "`" + `()\[\]<>]*/gorge/[^\s"'` + "`" + `()\[\]<>]*`)
	vaultCrvPathRE    = regexp.MustCompile(`(?:file://)?[^\s"'` + "`" + `()\[\]<>]*\.crv\b`)
)

// builtInTopicAliases augments curated 5C cards with domain-specific bilingual
// and tool aliases so cards like raypeat/browser/ltg-desktop match real sessions
// without requiring manual edits to wiki/topics/*.md.
var builtInTopicAliases = map[string][]string{
	"raypeat":     {"ray peat", "рей пит", "рей питу", "рей пита", "рэй пит", "haidut", "raypeat.ru", "bioenergetic", "prometabolic", "cyproheptadine"},
	"browser":     {"gb", "gb-desktop", "camoufox", "marionette", "gorge.sock", "webextension"},
	"ltg-desktop": {"psi_tab_unloader", "psi-tab-unloader", "tab governor", "ltg"},
	"gorge":       {"gorge_app", "gorge.db"},
}

// webArchiverMarkers identify genuine archiver-engineering sessions when
// matching web-chat harnesses (gemini-web / ai-mode) against a curated topic
// sharing the harness name.
var webArchiverMarkers = []string{
	"hnvqhb", "batchexecute", "gorge/gemini", "gemini-web.md", ".crv", "carve",
}

// cleanTopicFileLinks rewrites local `[label](file:///...)` Markdown links into
// clean inline code “ `label` “ while preserving `**bold**`, “ `code` “,
// and `[label](https://...)` links for safe DOM rendering.
func cleanTopicFileLinks(s string) string {
	if !strings.Contains(s, "file:///") {
		return s
	}
	return fileSchemeLinkRE.ReplaceAllStringFunc(s, func(match string) string {
		m := fileSchemeLinkRE.FindStringSubmatch(match)
		if len(m) < 2 {
			return match
		}
		label := strings.TrimSpace(m[1])
		label = strings.Trim(label, "`")
		if label == "" {
			return ""
		}
		return "`" + label + "`"
	})
}

func isIgnoredTopicFile(name string) bool {
	low := strings.ToLower(name)
	return !strings.HasSuffix(low, ".md") ||
		strings.HasPrefix(low, "_") ||
		strings.HasPrefix(low, ".") ||
		low == "readme.md" ||
		low == "index.md"
}

func isDisabledTopicsDirEntry(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "off", "none", "0", "false":
		return true
	}
	return false
}

func isDuplicateFileInfo(seen []os.FileInfo, cand os.FileInfo) bool {
	for _, prev := range seen {
		if os.SameFile(prev, cand) {
			return true
		}
	}
	return false
}

func expandTopicsHome(p string) string {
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

func sameTopicsDirList(raw string, roots []string) bool {
	return slices.Equal(splitTopicsDirs(raw), splitTopicsDirs(strings.Join(roots, string(os.PathListSeparator))))
}

func splitTopicsDirs(raw string) []string {
	if isDisabledTopicsDirEntry(raw) {
		return nil
	}
	parts := filepath.SplitList(raw)
	out := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts)*2)
	var seenInfos []os.FileInfo
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if isDisabledTopicsDirEntry(part) {
			continue
		}
		clean := filepath.Clean(expandTopicsHome(part))
		if clean == "" || seen[clean] {
			continue
		}
		canon := clean
		if resolved, evalErr := filepath.EvalSymlinks(clean); evalErr == nil && resolved != "" {
			canon = filepath.Clean(resolved)
		}
		if seen[canon] {
			continue
		}
		if fi, statErr := os.Stat(clean); statErr == nil && fi.IsDir() {
			if isDuplicateFileInfo(seenInfos, fi) {
				continue
			}
			seenInfos = append(seenInfos, fi)
		}
		seen[clean] = true
		seen[canon] = true
		out = append(out, clean)
	}
	return out
}

func topicDirAllowedForServe(pol policy.Policy, d string, dirCache map[string]string) bool {
	root := sources.RepoRoot(d)
	proj := ""
	if root != "" {
		proj = sources.RepoMemoryProject(root)
	}
	if pol.IgnoredCached(d, "", proj, dirCache) {
		return false
	}
	if root != "" {
		if pol.IgnoredCached(root, "", proj, dirCache) || !pol.Allows(policy.ActivationSearch, proj) {
			return false
		}
	}
	if realDir, evalErr := filepath.EvalSymlinks(d); evalErr == nil && realDir != "" && realDir != d {
		realRoot := sources.RepoRoot(realDir)
		realProj := ""
		if realRoot != "" {
			realProj = sources.RepoMemoryProject(realRoot)
		}
		if pol.IgnoredCached(realDir, "", realProj, dirCache) {
			return false
		}
		if realRoot != "" && realRoot != root {
			if pol.IgnoredCached(realRoot, "", realProj, dirCache) || !pol.Allows(policy.ActivationSearch, realProj) {
				return false
			}
		}
	}
	return true
}

func loadTopics(dir string) []parsedTopic {
	dirs := splitTopicsDirs(dir)
	if len(dirs) == 0 {
		return nil
	}
	pol := policy.Load()
	dirCache := make(map[string]string, len(dirs)*2)
	var topics []parsedTopic
	seenSlugs := make(map[string]bool)
	anyReadable := false
	for _, d := range dirs {
		if !topicDirAllowedForServe(pol, d, dirCache) {
			continue
		}
		entries, readDirErr := os.ReadDir(d)
		if readDirErr != nil {
			continue
		}
		anyReadable = true
		for _, de := range entries {
			name := de.Name()
			if de.IsDir() || isIgnoredTopicFile(name) {
				continue
			}
			fi, infoErr := de.Info()
			if infoErr != nil {
				continue
			}
			b, readFileErr := os.ReadFile(filepath.Join(d, name))
			if readFileErr != nil {
				continue
			}
			pt := parseTopicMarkdown(strings.TrimSuffix(name, filepath.Ext(name)), string(b), fi.ModTime())
			if pt.slug == "" || seenSlugs[pt.slug] {
				continue
			}
			seenSlugs[pt.slug] = true
			topics = append(topics, pt)
		}
	}
	if !anyReadable {
		return nil
	}
	if topics == nil {
		return []parsedTopic{}
	}
	slices.SortFunc(topics, func(a, b parsedTopic) int {
		return strings.Compare(a.slug, b.slug)
	})
	return topics
}

func parseTopicMarkdown(fileSlug, body string, mtime time.Time) parsedTopic {
	t := parsedTopic{
		slug:         cleanSlug(fileSlug),
		title:        safeLine(fileSlug),
		updatedTime:  mtime,
		c3Invariants: []string{},
		c4Pointers:   []string{},
	}
	section := ""
	var c1Lines []string
	var rawC4Lines []string
	for rawLine := range strings.SplitSeq(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "# ") && section == "" {
			t.title = safeLine(strings.TrimSpace(strings.TrimPrefix(line, "# ")))
			continue
		}
		if m := topicHeadingRE.FindStringSubmatch(line); m != nil {
			section = classifyTopicSection(m[1])
			continue
		}
		if section == "" {
			parseTopicMetaLine(&t, line)
			continue
		}
		switch section {
		case "c1":
			if line == "" || line == "---" {
				continue
			}
			c1Lines = append(c1Lines, line)
		case "c3":
			if item := extractTopicBullet(line); item != "" && len(t.c3Invariants) < 10 {
				t.c3Invariants = append(t.c3Invariants, clipRunes(safeLine(cleanTopicFileLinks(item)), 220))
			}
		case "c4":
			if item := extractTopicBullet(line); item != "" {
				rawC4Lines = append(rawC4Lines, item)
				if len(t.c4Pointers) < 10 {
					t.c4Pointers = append(t.c4Pointers, clipRunes(safeLine(cleanTopicFileLinks(item)), 220))
				}
			}
		}
	}
	if len(c1Lines) > 0 {
		t.c1Summary = clipRunes(safeText(cleanTopicFileLinks(strings.Join(c1Lines, "\n"))), 650)
	}
	if !mtime.IsZero() && (t.updatedTime.IsZero() || mtime.After(t.updatedTime)) {
		t.updatedTime = mtime
	}
	if t.updatedStr == "" && !t.updatedTime.IsZero() {
		t.updatedStr = t.updatedTime.UTC().Format(time.RFC3339)
	}
	t.c4Repos, t.c4Hosts, t.c4Sessions = harvestC4Tokens(rawC4Lines, t.slug)
	t.aliases = buildTopicAliases(t.slug, fileSlug, t.rawAliases)
	return t
}

func parseTopicMetaLine(t *parsedTopic, line string) {
	k, v, ok := strings.Cut(line, ":")
	if !ok {
		return
	}
	key := strings.ToLower(strings.TrimSpace(k))
	val := strings.TrimSpace(v)
	if val == "" {
		return
	}
	switch key {
	case "topic":
		if slug := cleanSlug(val); slug != "" {
			t.slug = slug
		}
	case "domain":
		t.domain = safeLine(val)
	case "board":
		if b := normalizeTopicBoard(val); b != "" {
			t.board = b
		}
	case "updated":
		if parsed, ok := parseTopicTime(val); ok {
			t.updatedTime = parsed
			t.updatedStr = val
		}
	case "aliases":
		for raw := range strings.SplitSeq(val, ",") {
			if a := strings.ToLower(strings.TrimSpace(raw)); a != "" {
				t.rawAliases = append(t.rawAliases, a)
			}
		}
	}
}

func harvestC4Tokens(lines []string, topicSlug string) (repos, hosts, sessions []string) {
	if len(lines) == 0 {
		return nil, nil, nil
	}
	seenRepo := make(map[string]bool)
	seenHost := make(map[string]bool)
	seenSess := make(map[string]bool)
	addRepo := func(raw string, requireFamily bool) {
		slug := canonicalRepoAlias(cleanSlug(raw))
		if slug == "" || slug == "beanp" || isBlockedEmergentRepo(slug) || genericSubDirStems[slug] || langFromPath(raw) != "" || seenRepo[slug] {
			return
		}
		if requireFamily && slug != topicSlug && !strings.Contains(slug, topicSlug) && !strings.Contains(topicSlug, slug) {
			return
		}
		seenRepo[slug] = true
		repos = append(repos, slug)
	}
	for _, line := range lines {
		// Skip sibling-topic cross-references so one topic does not absorb another.
		if strings.Contains(strings.ToLower(line), "sibling topic") {
			continue
		}
		for _, m := range c4RepoPathRE.FindAllStringSubmatch(line, -1) {
			if len(m) >= 2 {
				addRepo(m[1], true)
			}
		}
		for _, m := range c4BeanpSrcRE.FindAllStringSubmatch(line, -1) {
			if len(m) >= 2 {
				addRepo(m[1], false)
			}
		}
		for _, m := range c4TmpAIPathRE.FindAllStringSubmatch(line, -1) {
			if len(m) < 2 {
				continue
			}
			seg1 := cleanSlug(m[1])
			if seg1 != "" && !genericSubDirStems[seg1] && !isBlockedEmergentRepo(seg1) && langFromPath(m[1]) == "" {
				addRepo(m[1], false)
			} else if len(m) >= 3 && m[2] != "" {
				addRepo(m[2], false)
			}
		}
		for _, m := range c4SSHHostRE.FindAllStringSubmatch(line, -1) {
			if len(m) < 2 {
				continue
			}
			h := cleanHostToken(m[1], FacetRules{})
			if h != "" && !seenHost[h] {
				seenHost[h] = true
				hosts = append(hosts, h)
			}
		}
		for _, m := range c4SessionLinkRE.FindAllStringSubmatch(line, -1) {
			if len(m) < 2 {
				continue
			}
			sid := strings.ToLower(strings.TrimSpace(m[1]))
			if sid != "" && !seenSess[sid] {
				seenSess[sid] = true
				sessions = append(sessions, sid)
			}
		}
	}
	slices.Sort(repos)
	slices.Sort(hosts)
	slices.Sort(sessions)
	return repos, hosts, sessions
}

func parseTopicTime(s string) (time.Time, bool) {
	for _, layout := range []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func classifyTopicSection(heading string) string {
	low := strings.ToLower(heading)
	switch {
	case strings.Contains(low, "(c1)") || strings.Contains(low, "context"):
		return "c1"
	case strings.Contains(low, "(c3)") || strings.Contains(low, "constraint") || strings.Contains(low, "invariant"):
		return "c3"
	case strings.Contains(low, "(c4)") || strings.Contains(low, "connection") || strings.Contains(low, "pointer"):
		return "c4"
	default:
		return "other"
	}
}

func extractTopicBullet(line string) string {
	if line == "" || line == "---" || strings.HasPrefix(line, "```") {
		return ""
	}
	if !mdListPrefixRE.MatchString(line) {
		return ""
	}
	return strings.TrimSpace(mdListPrefixRE.ReplaceAllString(line, ""))
}

func buildTopicAliases(slug, fileSlug string, extra []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	add(slug)
	add(cleanSlug(fileSlug))
	if compact := strings.ReplaceAll(slug, "-", ""); compact != slug {
		add(compact)
	}
	for _, a := range builtInTopicAliases[slug] {
		add(a)
	}
	for _, a := range extra {
		add(a)
	}
	return out
}

func (c *catalogSnapshot) matchTopic(pq ParsedQuery) *TopicCard {
	// 1. Direct match via active +topic:<slug> facet (supports both curated and emergent).
	for _, af := range pq.ActiveFacets {
		if af.Negated || af.Namespace != "topic" {
			continue
		}
		if c.autoTopics != nil {
			if ts, ok := c.autoTopics.bySlug[af.Value]; ok {
				if ts.Kind == "curated" {
					if pt := c.findTopicByToken(ts.Slug); pt != nil {
						return c.buildTopicCard(*pt)
					}
				}
				return topicCardFromSummary(ts)
			}
		}
		if pt := c.findTopicByToken(af.Value); pt != nil {
			return c.buildTopicCard(*pt)
		}
	}
	if len(c.topics) == 0 {
		return nil
	}
	var matched *parsedTopic
	// 2. Direct match via active repo: or host: facet.
	for _, af := range pq.ActiveFacets {
		if af.Negated || (af.Namespace != "repo" && af.Namespace != "host") {
			continue
		}
		if t := c.findTopicByToken(af.Value); t != nil {
			matched = t
			break
		}
	}
	// 3. Match via query terms (including adjacent bigrams like "ray peat").
	if matched == nil {
		for _, term := range pq.Terms {
			if t := c.findTopicByToken(term); t != nil {
				matched = t
				break
			}
		}
	}
	if matched == nil && len(pq.Terms) >= 2 {
		for i := range len(pq.Terms) - 1 {
			if t := c.findTopicByToken(pq.Terms[i] + " " + pq.Terms[i+1]); t != nil {
				matched = t
				break
			}
		}
	}
	if matched == nil {
		return nil
	}
	return c.buildTopicCard(*matched)
}

func topicCardFromSummary(ts TopicSummary) *TopicCard {
	pointers := make([]string, 0, len(ts.TopFiles)+len(ts.TopCommands))
	for _, f := range ts.TopFiles {
		pointers = append(pointers, "`"+f+"`")
	}
	for _, cmd := range ts.TopCommands {
		pointers = append(pointers, "`$ "+cmd+"`")
	}
	return &TopicCard{
		Slug:          ts.Slug,
		Title:         ts.Title,
		Kind:          ts.Kind,
		Domain:        ts.Domain,
		Board:         ts.Board,
		Updated:       ts.LastActive,
		EpisodeCount:  ts.EpisodeCount,
		SubsumedTags:  slices.Clone(ts.SubsumedTags),
		C1Summary:     ts.Summary,
		C3Invariants:  []string{},
		C4Pointers:    pointers,
		DriftCount:    ts.DriftCount,
		DriftEpisodes: slices.Clone(ts.DriftEpisodes),
	}
}

func (c *catalogSnapshot) findTopicByToken(tok string) *parsedTopic {
	low := strings.ToLower(strings.TrimSpace(tok))
	if low == "" {
		return nil
	}
	for i := range c.topics {
		if slices.Contains(c.topics[i].aliases, low) {
			return &c.topics[i]
		}
	}
	return nil
}

func (c *catalogSnapshot) buildTopicCard(t parsedTopic) *TopicCard {
	var drift []*catalogEntry
	episodeCount := 0
	for _, e := range c.entries {
		if e.isSpawned {
			continue
		}
		if !entryMatchesTopic(e, t) {
			continue
		}
		episodeCount++
		if isCuratedDriftEpisode(e, t) {
			drift = append(drift, e)
		}
	}
	const maxDriftShown = 8
	shown := min(len(drift), maxDriftShown)
	driftEps := make([]DriftEpisode, 0, shown)
	for _, e := range drift[:shown] {
		driftEps = append(driftEps, DriftEpisode{
			ID:      safeSessionID(e.meta.ID),
			ShortID: e.shortID,
			Harness: e.meta.Harness,
			Title:   e.title,
			Updated: formatRFC3339(e.meta.Updated),
		})
	}
	var subsumed []string
	if c.autoTopics != nil {
		if ts, ok := c.autoTopics.bySlug[t.slug]; ok {
			episodeCount = ts.EpisodeCount
			subsumed = slices.Clone(ts.SubsumedTags)
		}
	}
	return &TopicCard{
		Slug:          t.slug,
		Title:         t.title,
		Kind:          "curated",
		Domain:        t.domain,
		Board:         t.board,
		Updated:       t.updatedStr,
		EpisodeCount:  episodeCount,
		SubsumedTags:  subsumed,
		C1Summary:     t.c1Summary,
		C3Invariants:  slices.Clone(t.c3Invariants),
		C4Pointers:    slices.Clone(t.c4Pointers),
		DriftCount:    len(drift),
		DriftEpisodes: driftEps,
	}
}

func isCuratedDriftEpisode(e *catalogEntry, t parsedTopic) bool {
	if t.updatedTime.IsZero() || !e.meta.Updated.After(t.updatedTime) {
		return false
	}
	if strings.EqualFold(t.domain, "research") {
		return true
	}
	if IsWebHarness(e.meta.Harness) {
		return t.slug == e.meta.Harness
	}
	if e.hasFacet("repo:"+t.slug) || e.hasFacet("host:"+t.slug) || e.primaryRepo == t.slug || slices.Contains(t.c4Repos, e.primaryRepo) {
		return true
	}
	return e.hasFacet("kind:edits") || len(e.commands) > 0
}

func isVaultOrTopicCardPath(lowPath, topicSlug string) bool {
	if strings.Contains(lowPath, "/wiki/topics/") {
		return true
	}
	if topicSlug != "carve" && strings.HasSuffix(lowPath, ".crv") {
		return true
	}
	return strings.Contains(lowPath, "/gorge/gemini/") ||
		strings.Contains(lowPath, "/gorge/ai-mode/") ||
		strings.Contains(lowPath, "/documents/notes/gorge/")
}

func stripVaultPathsForTopicMatch(low, topicSlug string) string {
	if low == "" || (!strings.Contains(low, "/wiki/topics/") && !strings.Contains(low, ".crv") && !strings.Contains(low, "/gorge/")) {
		return low
	}
	s := low
	if strings.Contains(s, "/wiki/topics/") {
		s = vaultTopicPathRE.ReplaceAllString(s, " ")
	}
	if strings.Contains(s, "/gorge/") {
		if topicSlug == "gorge" {
			s = vaultGorgeVaultRE.ReplaceAllString(s, " ")
		} else {
			s = vaultAnyGorgeRE.ReplaceAllString(s, " ")
		}
	}
	if topicSlug != "carve" && strings.Contains(s, ".crv") {
		s = vaultCrvPathRE.ReplaceAllString(s, " ")
	}
	return s
}

func entryMatchesTopic(e *catalogEntry, t parsedTopic) bool {
	isWebChat := IsWebHarness(e.meta.Harness)
	// Prevent the 2,418-episode harness-repo false positive: imported Carve web
	// chats carry repo:gemini-web / repo:ai-mode solely from their harness name.
	if isWebChat && t.slug == e.meta.Harness {
		for _, m := range webArchiverMarkers {
			if strings.Contains(e.titleLow, m) || strings.Contains(e.settledLow, m) {
				return true
			}
		}
		return false
	}

	if len(t.c4Sessions) > 0 && e.meta.ID != "" {
		idLow := strings.ToLower(e.meta.ID)
		normLow := strings.ToLower(NormalizeAntigravityID(e.meta.ID))
		for _, sid := range t.c4Sessions {
			if idLow == sid || normLow == sid || (len(sid) >= 8 && (strings.HasPrefix(idLow, sid) || strings.HasPrefix(normLow, sid))) {
				return true
			}
		}
	}

	if e.hasFacet("repo:"+t.slug) || e.hasFacet("host:"+t.slug) {
		return true
	}
	for _, r := range t.c4Repos {
		if e.hasFacet("repo:" + r) {
			return true
		}
		needle := "/" + r + "/"
		for _, p := range e.touchedLow {
			if isVaultOrTopicCardPath(p, t.slug) {
				continue
			}
			if strings.Contains(p, needle) {
				return true
			}
		}
	}
	for _, h := range t.c4Hosts {
		if e.hasFacet("host:" + h) {
			return true
		}
	}

	aliases := t.aliases
	if len(aliases) == 0 && t.slug != "" {
		aliases = []string{t.slug}
	}
	foreignConcreteRepo := e.primaryRepo != "" &&
		!isBlockedEmergentRepo(e.primaryRepo) &&
		e.primaryRepo != "beanp" &&
		e.primaryRepo != t.slug &&
		!slices.Contains(t.c4Repos, e.primaryRepo)

	titleClean := stripVaultPathsForTopicMatch(e.titleLow, t.slug)
	settledClean := stripVaultPathsForTopicMatch(e.settledLow, t.slug)

	for _, alias := range aliases {
		if !isWebChat && matchTopicAlias(e.projectLow, alias) {
			return true
		}
		if matchTopicAlias(titleClean, alias) || matchTopicAlias(settledClean, alias) {
			return true
		}
		for _, p := range e.touchedLow {
			if isVaultOrTopicCardPath(p, t.slug) {
				continue
			}
			if matchTopicAlias(p, alias) {
				return true
			}
		}
		// Do not pull sessions owned by another concrete repository into a tooling
		// topic solely because they invoked a short helper CLI (e.g. `gb` during QA).
		if foreignConcreteRepo && utf8.RuneCountInString(alias) <= 4 {
			continue
		}
		for _, cmd := range e.commands {
			if matchTopicAlias(strings.ToLower(cmd), alias) {
				return true
			}
		}
	}
	return false
}

// matchTopicAlias matches alias inside already-lowercased text, enforcing word
// boundaries for single-word ASCII tokens (so "gb" never matches "rgb" and
// "effect" never matches "effectively") and left word boundaries for longer
// bilingual stems/phrases.
func matchTopicAlias(haystack, alias string) bool {
	if haystack == "" || alias == "" {
		return false
	}
	runeLen := utf8.RuneCountInString(alias)
	if runeLen < 5 || (isASCII(alias) && runeLen <= 14 && !strings.ContainsAny(alias, " /._-")) {
		return containsBoundedPhrase(haystack, alias, true)
	}
	return containsBoundedPhrase(haystack, alias, false)
}

func containsBoundedPhrase(haystack, alias string, requireRight bool) bool {
	if haystack == "" || alias == "" {
		return false
	}
	firstRune, _ := utf8.DecodeRuneInString(alias)
	lastRune, _ := utf8.DecodeLastRuneInString(alias)
	checkLeft := isAlphaNumRune(firstRune)
	checkRight := requireRight && isAlphaNumRune(lastRune)

	start := 0
	for {
		idx := strings.Index(haystack[start:], alias)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(alias)
		leftOK := !checkLeft || pos == 0
		if !leftOK {
			r, _ := utf8.DecodeLastRuneInString(haystack[:pos])
			leftOK = !isAlphaNumRune(r)
		}
		rightOK := !checkRight || end == len(haystack)
		if !rightOK {
			r, _ := utf8.DecodeRuneInString(haystack[end:])
			rightOK = !isAlphaNumRune(r)
		}
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
}

func isAlphaNumRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func normalizeTopicBoard(raw string) string {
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
	clean := safePath(s)
	if clean == "" {
		return ""
	}
	return "#" + clean
}
