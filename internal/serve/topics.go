package serve

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type parsedTopic struct {
	slug         string
	title        string
	domain       string
	updatedTime  time.Time
	updatedStr   string
	c1Summary    string
	c3Invariants []string
	c4Pointers   []string
	aliases      []string
}

var (
	topicHeadingRE   = regexp.MustCompile(`^##\s+(.*)$`)
	mdListPrefixRE   = regexp.MustCompile(`^(?:[-*+]|\d+[.)])\s+`)
	fileSchemeLinkRE = regexp.MustCompile(`\[([^\]]+)\]\(file:///[^)]+\)`)
)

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

func loadTopics(dir string) []parsedTopic {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	topics := make([]parsedTopic, 0, len(entries))
	for _, de := range entries {
		name := de.Name()
		if de.IsDir() || isIgnoredTopicFile(name) {
			continue
		}
		full := filepath.Join(dir, name)
		fi, err := de.Info()
		if err != nil {
			continue
		}
		b, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		t := parseTopicMarkdown(strings.TrimSuffix(name, filepath.Ext(name)), string(b), fi.ModTime())
		if t.slug != "" {
			topics = append(topics, t)
		}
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
			if item := extractTopicBullet(line); item != "" && len(t.c4Pointers) < 10 {
				t.c4Pointers = append(t.c4Pointers, clipRunes(safeLine(cleanTopicFileLinks(item)), 220))
			}
		}
	}
	if len(c1Lines) > 0 {
		t.c1Summary = clipRunes(safeText(cleanTopicFileLinks(strings.Join(c1Lines, "\n"))), 650)
	}
	if t.updatedStr == "" && !t.updatedTime.IsZero() {
		t.updatedStr = t.updatedTime.UTC().Format(time.RFC3339)
	}
	t.aliases = buildTopicAliases(t.slug, fileSlug)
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
	case "updated":
		if parsed, ok := parseTopicTime(val); ok {
			t.updatedTime = parsed
			t.updatedStr = val
		}
	}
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

func buildTopicAliases(slug, fileSlug string) []string {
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
	return out
}

func (c *catalogSnapshot) matchTopic(pq ParsedQuery) *TopicCard {
	if len(c.topics) == 0 {
		return nil
	}
	var matched *parsedTopic
	// 1. Direct match via active repo: or host: facet.
	for _, af := range pq.ActiveFacets {
		if af.Negated || (af.Namespace != "repo" && af.Namespace != "host") {
			continue
		}
		if t := c.findTopicByToken(af.Value); t != nil {
			matched = t
			break
		}
	}
	// 2. Match via query terms.
	if matched == nil {
		for _, term := range pq.Terms {
			if t := c.findTopicByToken(term); t != nil {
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
	for _, e := range c.entries {
		if e.isSpawned {
			continue
		}
		if !t.updatedTime.IsZero() && !e.meta.Updated.After(t.updatedTime) {
			continue
		}
		if entryMatchesTopic(e, t) {
			drift = append(drift, e)
		}
	}
	const maxDriftShown = 8
	shown := min(len(drift), maxDriftShown)
	driftEps := make([]DriftEpisode, 0, shown)
	for _, e := range drift[:shown] {
		driftEps = append(driftEps, DriftEpisode{
			ID:      safePath(e.meta.ID),
			ShortID: e.shortID,
			Harness: e.meta.Harness,
			Title:   e.title,
			Updated: formatRFC3339(e.meta.Updated),
		})
	}
	return &TopicCard{
		Slug:          t.slug,
		Title:         t.title,
		Domain:        t.domain,
		Updated:       t.updatedStr,
		C1Summary:     t.c1Summary,
		C3Invariants:  slices.Clone(t.c3Invariants),
		C4Pointers:    slices.Clone(t.c4Pointers),
		DriftCount:    len(drift),
		DriftEpisodes: driftEps,
	}
}

func entryMatchesTopic(e *catalogEntry, t parsedTopic) bool {
	if e.facetSet["repo:"+t.slug] || e.facetSet["host:"+t.slug] {
		return true
	}
	if strings.Contains(e.projectLow, t.slug) || strings.Contains(e.titleLow, t.slug) {
		return true
	}
	for _, p := range e.touchedLow {
		if strings.Contains(p, t.slug) {
			return true
		}
	}
	for _, cmd := range e.cmdsLow {
		if strings.Contains(cmd, t.slug) {
			return true
		}
	}
	return false
}
