package serve

import (
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

var weakSingleTitles = map[string]bool{
	"ye": true, "yes": true, "yep": true, "yeah": true, "ok": true, "okay": true,
	"hi": true, "hello": true, "hey": true, "yo": true, "sup": true,
	"go": true, "go on": true, "continue": true, "proceed": true, "do it": true,
	"run": true, "fix": true, "test": true, "thanks": true, "thx": true, "ty": true,
	"да": true, "ок": true, "привет": true, "го": true, "дальше": true, "продолжай": true,
}

// isSpawnedSession detects both harness-recorded subagents/sidechains and
// unparented worker shards (e.g. Antigravity /swarm workers or tool-output shards).
func isSpawnedSession(meta index.SessionMeta) bool {
	if meta.IsSpawned() {
		return true
	}
	if meta.Kind == model.KindFork {
		return false
	}
	if meta.Kind == "swarm" || meta.Kind == "artifact" {
		return true
	}
	if meta.Agent != "" {
		return true
	}
	if strings.EqualFold(meta.Harness, "antigravity") && !meta.IsPromotedNote() && meta.Lifecycle == "" {
		if antigravityUUIDPrefix.MatchString(meta.ID) || antigravitySwarmUUIDExact.MatchString(meta.ID) {
			return true
		}
	}
	raw := strings.TrimSpace(meta.Title)
	low := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(low, "tool output:"):
		return true
	case strings.HasPrefix(low, "harness output:"):
		return true
	case strings.HasPrefix(low, `agent: "@`), strings.HasPrefix(low, `agent: '@`):
		return true
	case strings.HasPrefix(low, "you have just started"):
		return true
	case strings.Contains(low, "[swarm]"):
		return true
	case strings.Contains(low, "your assignment (recorded on the board"):
		return true
	case strings.HasPrefix(low, "subagent:"), strings.HasPrefix(low, "subagent "), strings.HasPrefix(low, "[subagent"):
		return true
	case strings.Contains(low, "you are pupa"):
		return true
	case strings.Contains(low, "you are the **"):
		return true
	case strings.Contains(low, "[peer agent message"):
		return true
	}
	// Empty zero-content shard with no edits, commands, or note lifecycle.
	if raw == "" && meta.Words == 0 && len(meta.Touched) == 0 && !meta.RanCommand &&
		meta.Lifecycle == "" && !meta.IsPromotedNote() {
		return true
	}
	return false
}

// isSwarmWorkerOpener identifies unparented swarm worker openers eligible for
// safe time-window collapse onto an overlapping parent in the same harness+project.
func isSwarmWorkerOpener(meta index.SessionMeta) bool {
	low := strings.ToLower(strings.TrimSpace(meta.Title))
	return strings.HasPrefix(low, `agent: "@`) ||
		strings.HasPrefix(low, `agent: '@`) ||
		strings.HasPrefix(low, "you have just started") ||
		strings.Contains(low, "[swarm]") ||
		strings.Contains(low, "your assignment (recorded on the board") ||
		strings.Contains(low, "you are the **") ||
		strings.Contains(low, "[peer agent message")
}

// isWeakTitle reports whether a raw session title is empty, borrowed plumbing,
// a trivial greeting/ack, or a swarm/worker opener that warrants a cleaner title.
func isWeakTitle(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || index.TitleIsBorrowed(s) {
		return true
	}
	low := strings.ToLower(s)
	trimmed := strings.Trim(low, ".!?,:;\"' ")
	if weakSingleTitles[trimmed] {
		return true
	}
	if utf8.RuneCountInString(trimmed) <= 4 {
		return true
	}
	if strings.HasPrefix(low, "hi deja") || strings.HasPrefix(low, "hello deja") ||
		strings.HasPrefix(low, "hey deja") || strings.HasPrefix(low, "deja vu") {
		return true
	}
	if strings.HasPrefix(low, "tool output:") || strings.HasPrefix(low, "harness output:") ||
		strings.HasPrefix(low, `agent: "@`) || strings.HasPrefix(low, "you have just started") ||
		strings.HasPrefix(low, "<") {
		return true
	}
	return false
}

// stripRepeatedBranchPrefix removes repeated leading "Branch • ", "Ветвь • ",
// "Branched ", or "[artifact] " prefixes from web and artifact titles.
func stripRepeatedBranchPrefix(s string) string {
	cur := strings.TrimSpace(s)
	if cur == "" {
		return ""
	}
	next := branchPrefixRE.ReplaceAllString(cur, "")
	return strings.TrimSpace(next)
}

// synthesizeTitle produces a clean human-readable title from metadata without
// reading records.bin, falling back to Settled summary, Touched files, Commands,
// or project name when the raw title is weak.
func synthesizeTitle(meta index.SessionMeta, cmds []string) (title, rawTitle string) {
	rawTitle = safeLine(meta.Title)
	cleanedRaw := stripRepeatedBranchPrefix(rawTitle)
	if !isWeakTitle(meta.Title) && !isWeakTitle(cleanedRaw) && cleanedRaw != "" {
		return clipRunes(cleanedRaw, 110), rawTitle
	}
	if settled := cleanSettledTitle(meta.Settled); settled != "" {
		return settled, rawTitle
	}
	if len(meta.Touched) > 0 {
		return titleFromTouched(meta.Touched, meta.BareProject()), rawTitle
	}
	if len(cmds) > 0 {
		cmd := safeLine(index.BareCommand(cmds[0]))
		if cmd != "" {
			return clipRunes("Run "+cmd, 100), rawTitle
		}
	}
	proj := safePath(meta.BareProject())
	if meta.Agent != "" {
		agent := safeLine(meta.Agent)
		if proj != "" {
			return clipRunes("Subagent "+agent+" ("+proj+")", 100), rawTitle
		}
		return clipRunes("Subagent "+agent, 100), rawTitle
	}
	if proj != "" {
		return clipRunes("Session in "+proj, 100), rawTitle
	}
	return "Session " + digest.Short(safeSessionID(meta.ID)), rawTitle
}

// refineTitleFromMessages improves a weak fallback title using the first
// substantive user prompt once a session's messages are loaded.
func refineTitleFromMessages(currentTitle, rawTitle string, msgs []model.Message) string {
	if !isWeakTitle(rawTitle) {
		return currentTitle
	}
	for _, m := range msgs {
		if m.Role != model.RoleUser {
			continue
		}
		cleaned := cleanUserSentence(m.Text)
		if cleaned != "" && !isWeakTitle(cleaned) && utf8.RuneCountInString(cleaned) >= 12 {
			return clipRunes(cleaned, 100)
		}
	}
	return currentTitle
}

func cleanSettledTitle(settled string) string {
	s := safeLine(settled)
	if s == "" || isWeakTitle(s) {
		return ""
	}
	return clipRunes(firstSentence(s), 100)
}

func cleanUserSentence(text string) string {
	t := strings.TrimSpace(text)
	if t == "" || digest.IsAgentArtifact(t) {
		return ""
	}
	t = safeLine(t)
	if t == "" {
		return ""
	}
	return firstSentence(t)
}

func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	limit := min(len(s), 140)
	for i := 18; i < limit; i++ {
		c := s[i]
		if c == '\n' {
			return strings.TrimSpace(s[:i])
		}
		if (c == '!' || c == '?') && i+1 < len(s) && s[i+1] == ' ' {
			return strings.TrimSpace(s[:i+1])
		}
		if c == '.' && i+1 < len(s) && s[i+1] == ' ' && !isListOrAbbrevPeriod(s, i) {
			return strings.TrimSpace(s[:i+1])
		}
	}
	return s
}

func isListOrAbbrevPeriod(s string, dotIdx int) bool {
	if dotIdx <= 0 || dotIdx >= len(s) {
		return false
	}
	prev := s[dotIdx-1]
	// Never split right after numbered list markers ("1. ", "2. ") or version decimals.
	if prev >= '0' && prev <= '9' {
		return true
	}
	// Find start of word immediately before '.'.
	ws := dotIdx - 1
	for ws > 0 && ((s[ws-1] >= 'a' && s[ws-1] <= 'z') || (s[ws-1] >= 'A' && s[ws-1] <= 'Z') || s[ws-1] == '.') {
		ws--
	}
	word := strings.ToLower(s[ws:dotIdx])
	switch word {
	case "e.g", "i.e", "vs", "cf", "etc", "mr", "mrs", "dr", "st", "fig", "no", "vol":
		return true
	}
	return len(word) == 1 && word[0] >= 'a' && word[0] <= 'z'
}

func titleFromTouched(touched []string, bareProj string) string {
	bases := make([]string, 0, 2)
	seen := make(map[string]bool, 2)
	for _, p := range touched {
		b := safePath(path.Base(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")))
		if b == "" || b == "." || b == "/" || seen[b] {
			continue
		}
		seen[b] = true
		bases = append(bases, b)
		if len(bases) == 2 {
			break
		}
	}
	if len(bases) == 0 {
		return "Edited files"
	}
	extra := len(touched) - len(bases)
	label := "Edit " + strings.Join(bases, ", ")
	if extra > 0 {
		label += " +" + strconv.Itoa(extra) + " files"
	}
	if slug := repoSlugFromProject(bareProj); slug != "" && slug != "tmp-ai" {
		label += " (" + slug + ")"
	}
	return clipRunes(label, 100)
}

// buildLineage maps spawned descendants onto their root parent episode and
// populates ParentSummary / ChildSummary lists across the catalog entries.
func buildLineage(entries []*catalogEntry) {
	byHarnessID := make(map[string]*catalogEntry, len(entries))
	byID := make(map[string][]*catalogEntry, len(entries))
	for _, e := range entries {
		byHarnessID[e.meta.Key()] = e
		byID[e.meta.ID] = append(byID[e.meta.ID], e)
	}

	resolveParent := func(e *catalogEntry) *catalogEntry {
		if e.meta.Parent != "" {
			if p, ok := byHarnessID[e.meta.ParentKey()]; ok && p.key != e.key {
				return p
			}
			if cands := byID[e.meta.Parent]; len(cands) == 1 && cands[0].key != e.key {
				return cands[0]
			}
			return nil
		}
		if strings.EqualFold(e.meta.Harness, "antigravity") {
			normID := NormalizeAntigravityID(e.meta.ID)
			if normID != "" && normID != e.meta.ID {
				if p, ok := byHarnessID[model.SessionKey(e.meta.Harness, normID)]; ok && p.key != e.key {
					return p
				}
				if cands := byID[normID]; len(cands) == 1 && cands[0].key != e.key {
					return cands[0]
				}
			}
		}
		return nil
	}

	// Phase 1: explicit Parent links (multi-level walk up to root ancestor).
	for _, e := range entries {
		directParent := resolveParent(e)
		if directParent != nil {
			e.parentKey = directParent.key
		}
		if !e.isSpawned {
			continue
		}
		root := directParent
		if root != nil {
			seen := map[string]bool{e.key: true}
			for root != nil && root.isSpawned {
				if seen[root.key] {
					break
				}
				seen[root.key] = true
				next := resolveParent(root)
				if next == nil {
					break
				}
				root = next
			}
			if root != nil && root.key != e.key && !root.isSpawned {
				e.collapsedUnder = root.key
				root.childEntries = append(root.childEntries, e)
			}
		}
	}

	// Phase 2: collapse unparented swarm workers onto a strictly overlapping
	// non-spawned coordinator session in the same (harness, project).
	type hpKey struct{ harness, project string }
	rootsByHP := make(map[hpKey][]*catalogEntry)
	for _, e := range entries {
		if e.isSpawned || e.meta.Started.IsZero() || e.meta.Updated.IsZero() {
			continue
		}
		k := hpKey{e.meta.Harness, e.meta.Project}
		rootsByHP[k] = append(rootsByHP[k], e)
	}
	const swarmGrace = 5 * time.Minute
	for _, e := range entries {
		if !e.isSpawned || e.collapsedUnder != "" || !isSwarmWorkerOpener(e.meta) {
			continue
		}
		ts := e.meta.Started
		if ts.IsZero() {
			ts = e.meta.Updated
		}
		if ts.IsZero() {
			continue
		}
		cands := rootsByHP[hpKey{e.meta.Harness, e.meta.Project}]
		var best *catalogEntry
		for _, r := range cands {
			if ts.Before(r.meta.Started.Add(-swarmGrace)) || ts.After(r.meta.Updated.Add(swarmGrace)) {
				continue
			}
			if best == nil || r.meta.Updated.After(best.meta.Updated) {
				best = r
			}
		}
		if best != nil {
			e.parentKey = best.key
			e.collapsedUnder = best.key
			best.childEntries = append(best.childEntries, e)
		}
	}

	// Sort each parent's children newest-first for stable rendering.
	for _, e := range entries {
		if len(e.childEntries) > 1 {
			slices.SortFunc(e.childEntries, func(a, b *catalogEntry) int {
				if index.NewestFirstMeta(a.meta, b.meta) {
					return -1
				}
				if index.NewestFirstMeta(b.meta, a.meta) {
					return 1
				}
				return 0
			})
		}
	}
}

func makeChildSummaries(children []*catalogEntry, limit int) []ChildSummary {
	if len(children) == 0 {
		return []ChildSummary{}
	}
	n := len(children)
	if limit > 0 && n > limit {
		n = limit
	}
	out := make([]ChildSummary, 0, n)
	for _, c := range children[:n] {
		kind := c.meta.Kind
		if kind == "" {
			kind = model.KindSubagent
		}
		out = append(out, ChildSummary{
			ID:      safeSessionID(c.meta.ID),
			ShortID: digest.Short(safeSessionID(c.meta.ID)),
			Harness: c.meta.Harness,
			Agent:   safeLine(c.meta.Agent),
			Title:   c.title,
			Updated: formatRFC3339(c.meta.Updated),
			Kind:    kind,
		})
	}
	return out
}

func formatRelativeTime(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	if d < 0 {
		return "just now"
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + "m ago"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d.Hours())) + "h ago"
	case d < 7*24*time.Hour:
		return strconv.Itoa(int(d.Hours()/24)) + "d ago"
	case t.Year() == now.Year():
		return t.Local().Format("Jan 2")
	default:
		return t.Local().Format("Jan 2 2006")
	}
}
