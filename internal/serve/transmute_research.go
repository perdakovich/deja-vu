package serve

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
)

const (
	// DefaultTransmuteT3Budget is the default starter prompt budget when
	// launching into T3 Code via stdin (`t3 thread start <project> -`), where
	// POSIX MAX_ARG_STRLEN does not apply yet prompts should stay crisp.
	DefaultTransmuteT3Budget = 6 * 1024

	maxCompactHeaderWebURLBytes = 180
)

// NormalizeTransmuteMode canonicalizes an optional transmute distillation mode
// ("", "auto", "research", "code", or "split").
func NormalizeTransmuteMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "", nil
	case "research", "crv", "web":
		return "research", nil
	case "code", "coding":
		return "code", nil
	case "split", "phase", "phase-split":
		return "split", nil
	default:
		return "", fmt.Errorf("invalid transmute mode %q (want auto, research, code, or split)", raw)
	}
}

func sessionHasCodingSignals(s model.Session) bool {
	if len(s.Touched) > 0 {
		return true
	}
	for _, m := range s.Messages {
		switch m.Role {
		case model.RoleEdit, model.RoleWrote, model.RoleCommand, model.RoleToolOutput, model.RoleFiles:
			return true
		}
	}
	return false
}

func isResearchTransmute(mode string, sources []resolvedTransmuteSource) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "research":
		return true
	case "code":
		return false
	}
	if len(sources) == 0 {
		return false
	}
	for _, src := range sources {
		if !IsWebHarness(src.raw.Harness) || sessionHasCodingSignals(src.raw) {
			return false
		}
	}
	return true
}

func isCompactHeaderWebURL(rawURL string) bool {
	u := strings.TrimSpace(rawURL)
	if !IsSafeHTTPURL(u) {
		return false
	}
	if len(u) > maxCompactHeaderWebURLBytes {
		return false
	}
	low := strings.ToLower(u)
	if strings.Contains(low, "mstk=") && strings.Contains(low, "udm=50") {
		return false
	}
	return true
}

// sanitizeWebChatSessionForTransmute strips Deep Research thinking traces,
// Google streaming wire artifacts, and trailing per-turn Sources link dumps
// from web-chat assistant turns while returning the structured external
// citations extracted before stripping.
func sanitizeWebChatSessionForTransmute(s model.Session) (model.Session, []digest.WebChatSource) {
	if !IsWebHarness(s.Harness) {
		return s, nil
	}
	out := s
	out.Messages = make([]model.Message, 0, len(s.Messages))
	var extracted []digest.WebChatSource

	for _, m := range s.Messages {
		if m.Role == model.RoleAssistant {
			// C3 #1 order: strip invisible/control/bidi runes BEFORE thinking/artifact stripping.
			noCtrl := stripTransmuteControls(m.Text)
			if refs := digest.ExtractWebChatSources(noCtrl); len(refs) > 0 {
				extracted = append(extracted, refs...)
			}
			cleaned := digest.StripWebChatArtifacts(inspect.StripThinkingNoise(noCtrl))
			if cleaned == "" {
				continue
			}
			m.Text = cleaned
		}
		out.Messages = append(out.Messages, m)
	}
	return out, extracted
}

type rankedWebSource struct {
	title    string
	url      string
	domain   string
	score    int
	lastSeen int
}

func collectDedupedWebSources(sources []resolvedTransmuteSource, maxCount int) []digest.WebChatSource {
	if maxCount <= 0 {
		maxCount = 8
	}
	byKey := make(map[string]*rankedWebSource, 32)
	order := 0

	for _, src := range sources {
		for _, ref := range src.webSources {
			order++
			rawURL := cleanHeaderPath(ref.URL)
			if !IsSafeHTTPURL(rawURL) || isNoisySearchRedirectURL(rawURL) {
				continue
			}
			key := canonicalSourceURLKey(rawURL)
			if key == "" {
				continue
			}
			title := clipRunes(cleanSingleLine(ref.Title), 96)
			domain := strings.ToLower(strings.TrimSpace(ref.Domain))
			if domain == "" {
				if parsed, err := url.Parse(rawURL); err == nil {
					domain = strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
				}
			}
			if existing, ok := byKey[key]; ok {
				existing.score += 2
				existing.lastSeen = order
				if existing.title == "" && title != "" {
					existing.title = title
				}
				continue
			}
			byKey[key] = &rankedWebSource{
				title:    title,
				url:      rawURL,
				domain:   domain,
				score:    webSourceDomainPriority(domain, rawURL),
				lastSeen: order,
			}
		}
	}
	if len(byKey) == 0 {
		return nil
	}
	ranked := make([]*rankedWebSource, 0, len(byKey))
	for _, r := range byKey {
		ranked = append(ranked, r)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if ranked[i].lastSeen != ranked[j].lastSeen {
			return ranked[i].lastSeen > ranked[j].lastSeen
		}
		return ranked[i].url < ranked[j].url
	})
	if len(ranked) > maxCount {
		ranked = ranked[:maxCount]
	}
	out := make([]digest.WebChatSource, 0, len(ranked))
	for _, r := range ranked {
		out = append(out, digest.WebChatSource{
			Title:  r.title,
			URL:    r.url,
			Domain: r.domain,
		})
	}
	return out
}

func isNoisySearchRedirectURL(rawURL string) bool {
	low := strings.ToLower(rawURL)
	if strings.Contains(low, "google.") && (strings.Contains(low, "udm=50") || strings.Contains(low, "/search?") || strings.Contains(low, "/url?")) {
		return true
	}
	if strings.Contains(low, "vertexaisearch.cloud.google.com/") {
		return true
	}
	return false
}

func canonicalSourceURLKey(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	u.Fragment = ""
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String()
}

func webSourceDomainPriority(domain, rawURL string) int {
	switch {
	case domain == "github.com" || domain == "gitlab.com" || domain == "codeberg.org":
		return 10
	case strings.HasPrefix(domain, "docs.") || strings.Contains(domain, ".readthedocs.") ||
		domain == "man7.org" || domain == "kernel.org" || domain == "rfc-editor.org" ||
		domain == "datatracker.ietf.org" || domain == "go.dev" || domain == "pkg.go.dev" ||
		domain == "arxiv.org" || domain == "pubmed.ncbi.nlm.nih.gov":
		return 9
	case domain == "news.ycombinator.com" || domain == "lobste.rs" || domain == "lwn.net":
		return 8
	case domain == "en.wikipedia.org" || strings.HasSuffix(domain, ".wikipedia.org"):
		return 6
	case domain == "reddit.com" || strings.HasSuffix(domain, ".reddit.com"):
		return 5
	case domain == "youtube.com" || domain == "youtu.be" || domain == "steamcommunity.com":
		return 2
	case strings.Contains(strings.ToLower(rawURL), "/docs/") || strings.Contains(strings.ToLower(rawURL), "/handbook/"):
		return 8
	default:
		return 6
	}
}

func extractResearchOpenQuestions(sources []resolvedTransmuteSource, maxItems int) []string {
	if maxItems <= 0 {
		maxItems = 3
	}
	seen := make(map[string]bool, maxItems*2)
	var out []string
	add := func(q string) {
		q = clipRunes(cleanSingleLine(q), 180)
		if q == "" || utf8.RuneCountInString(q) < 12 {
			return
		}
		key := strings.ToLower(q)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, q)
	}

	for _, src := range sources {
		turns := src.spine.Turns
		if len(turns) == 0 {
			continue
		}
		last := turns[len(turns)-1]
		u := cleanTransmuteText(last.UserPrompt)
		a := cleanTransmuteText(last.AssistantAnswer)
		if u != "" && a == "" {
			add("Unanswered question: " + u)
			if len(out) >= maxItems {
				return out
			}
			continue
		}
		// Inspect trailing lines of the final assistant turn for explicit open questions / forks.
		lines := strings.Split(a, "\n")
		for i := len(lines) - 1; i >= 0 && i >= len(lines)-6; i-- {
			trimmed := strings.TrimSpace(strings.TrimLeft(lines[i], "-*#>0123456789. \t"))
			if trimmed == "" || !strings.Contains(trimmed, "?") {
				continue
			}
			// Skip rhetorical mid-article headings ("### Why is X?").
			if strings.HasPrefix(strings.TrimSpace(lines[i]), "#") {
				continue
			}
			add(trimmed)
			if len(out) >= maxItems {
				return out
			}
		}
	}
	return out
}

func formatKeySourcesMarkdown(refs []digest.WebChatSource, budget int) string {
	if len(refs) == 0 || budget < 64 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## Key Sources\n")
	added := 0
	for _, ref := range refs {
		var line string
		if ref.Title != "" {
			line = fmt.Sprintf("- [%s](%s)\n", ref.Title, ref.URL)
		} else {
			line = fmt.Sprintf("- %s\n", ref.URL)
		}
		if sb.Len()+len(line)+1 > budget {
			break
		}
		sb.WriteString(line)
		added++
	}
	if added == 0 {
		return ""
	}
	sb.WriteByte('\n')
	return sb.String()
}

func writeResearchSingleSessionInner(inner *strings.Builder, pol policy.Policy, dirCache map[string]string, src resolvedTransmuteSource, innerBudget, tailTurns int, pointerMode bool) {
	// Reserve room at the bottom for deduplicated Key Sources and Open Questions so
	// verbose tail answers never crowd out citations or unresolved decisions.
	refs := collectDedupedWebSources([]resolvedTransmuteSource{src}, 8)
	openQs := extractResearchOpenQuestions([]resolvedTransmuteSource{src}, 3)

	sourcesBlock := ""
	if len(refs) > 0 && innerBudget >= 400 {
		srcCap := min(900, innerBudget/4)
		if pointerMode && innerBudget <= DefaultTransmutePointerBudget {
			srcCap = min(380, innerBudget/4)
		}
		sourcesBlock = formatKeySourcesMarkdown(refs, srcCap)
	}

	openBlock := ""
	if len(openQs) > 0 && innerBudget >= 360 {
		openCap := min(420, innerBudget/6)
		var ob strings.Builder
		ob.WriteString("## Open Questions & Decisions\n")
		added := 0
		for _, q := range openQs {
			line := "- " + q + "\n"
			if ob.Len()+len(line)+1 > openCap {
				break
			}
			ob.WriteString(line)
			added++
		}
		if added > 0 {
			ob.WriteByte('\n')
			openBlock = ob.String()
		}
	}

	reserved := len(openBlock) + len(sourcesBlock)
	bodyBudget := max(120, innerBudget-reserved)

	totalTurns := len(src.spine.Turns)
	tailStart := max(0, totalTurns-tailTurns)
	if tailStart > 0 {
		sampleCount := 8
		if pointerMode && bodyBudget <= DefaultTransmutePointerBudget {
			sampleCount = 3
		}
		earlier := sampleEarlierSpineTurns(src.spine.Turns[:tailStart], sampleCount)
		rem := bodyBudget - inner.Len()
		arcBudget := min(rem/2, bodyBudget/3)
		if pointerMode && bodyBudget <= DefaultTransmutePointerBudget {
			arcBudget = min(rem/3, 300)
		}
		if len(earlier) > 0 && arcBudget >= 96 {
			var sb strings.Builder
			hdrLine := fmt.Sprintf("## Earlier Spine (turns 1..%d of %d)\n", tailStart, totalTurns)
			if len(hdrLine)+16 <= arcBudget {
				sb.WriteString(hdrLine)
				for _, t := range earlier {
					line := formatSpineTurnOneLine(t)
					if line == "" {
						continue
					}
					if sb.Len()+len(line)+2 > arcBudget {
						break
					}
					sb.WriteString(line)
					sb.WriteByte('\n')
				}
				sb.WriteByte('\n')
				if inner.Len()+sb.Len() <= bodyBudget {
					inner.WriteString(sb.String())
				}
			}
		}
	}

	if totalTurns > 0 {
		tailSlice := src.spine.Turns[tailStart:]
		const recentHdr = "## Recent Turns\n\n"
		if inner.Len()+len(recentHdr)+32 <= bodyBudget {
			inner.WriteString(recentHdr)
			remBudget := bodyBudget - inner.Len()
			perTurnBudget := max(64, remBudget/max(1, len(tailSlice)))
			for i, t := range tailSlice {
				avail := bodyBudget - inner.Len()
				if avail <= 24 {
					break
				}
				turnBudget := min(perTurnBudget, avail)
				if i == len(tailSlice)-1 {
					turnBudget = avail
				}
				block := formatRecentSpineTurn(t, turnBudget)
				if block == "" {
					continue
				}
				if len(block)+1 > avail {
					clipped := clipUTF8Bytes(block, avail-1)
					if clipped != "" {
						inner.WriteString(clipped)
						inner.WriteByte('\n')
					}
					break
				}
				inner.WriteString(block)
				inner.WriteByte('\n')
			}
		}
	} else if len(src.sliced.Messages) > 0 {
		type cleanRawMsg struct {
			role string
			text string
		}
		filtered := make([]cleanRawMsg, 0, min(len(src.sliced.Messages), tailTurns*2+4))
		for _, m := range src.sliced.Messages {
			rawTxt, ok := sanitizeRawFallbackMessageText(pol, src.sliced.Project, src.workDir, dirCache, m)
			if !ok {
				continue
			}
			if txt := cleanTransmuteText(rawTxt); txt != "" {
				filtered = append(filtered, cleanRawMsg{role: m.Role, text: txt})
			}
		}
		const recentHdr = "## Recent Turns\n\n"
		if len(filtered) > 0 && inner.Len()+len(recentHdr)+24 <= bodyBudget {
			inner.WriteString(recentHdr)
			for idx := max(0, len(filtered)-tailTurns*2); idx < len(filtered); idx++ {
				avail := bodyBudget - inner.Len()
				if avail <= 16 {
					break
				}
				m := filtered[idx]
				roleTag := "[" + cleanSingleLine(m.role) + "] "
				bodyCap := min(600, avail-len(roleTag)-2)
				if bodyCap <= 8 {
					break
				}
				entry := roleTag + clipUTF8Bytes(m.text, bodyCap) + "\n\n"
				if inner.Len()+len(entry) > bodyBudget {
					break
				}
				inner.WriteString(entry)
			}
		}
	}

	if openBlock != "" && inner.Len()+len(openBlock) <= innerBudget {
		inner.WriteString(openBlock)
	}
	if sourcesBlock != "" && inner.Len()+len(sourcesBlock) <= innerBudget {
		inner.WriteString(sourcesBlock)
	}
}
