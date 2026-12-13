package digest

import (
	"regexp"
	"strings"

	"github.com/vshulcz/deja-vu/internal/model"
)

var (
	// Deep Research exports wrap the thinking trace in a <details><summary> block,
	// either raw HTML or fenced as ```=html / ```html by markdown converters.
	deepResearchDetailsOpenRE  = regexp.MustCompile(`(?i)(?:` + "```" + `(?:=?html)?[ \t]*\r?\n)?[ \t]*<details\b[^>]*>\s*<summary\b[^>]*>`)
	deepResearchSummaryCloseRE = regexp.MustCompile(`(?i)</summary>(?:[ \t]*\r?\n` + "```" + `[ \t]*)?`)
	deepResearchDetailsCloseRE = regexp.MustCompile(`(?i)(?:` + "```" + `(?:=?html)?[ \t]*\r?\n)?[ \t]*</details>(?:[ \t]*\r?\n` + "```" + `[ \t]*)?`)

	// Google AI-mode / Gemini streaming wire artifacts observed in web transcripts:
	// - "b;placeholder1b;_5YIea-yQHML_7_UP3puR2Ao_170;571;"
	// - "b;placeholder1a;_oTYca4vEKseSwPAP-titWA_240;54b;"
	// - "18;write_to_target_document7;default0;6ab;"
	// - standalone chunk framing lines like "0;100;0;5e;".
	webChatPlaceholderRE   = regexp.MustCompile(`\bb;placeholder1[ab];[^\s;]+(?:;[0-9a-fA-F]+)*;?`)
	webChatWriteTargetRE   = regexp.MustCompile(`(?:[0-9a-fA-F]+;write_to_target_document[^\s]*|write_to_target_document[0-9a-fA-F]+;[^\s]*)`)
	webChatWireFrameLineRE = regexp.MustCompile(`^[ \t]*(?:[0-9a-fA-F]{1,6};){3,}[0-9a-fA-F]*[ \t]*$`)

	// Trailing "Sources" section headers at the end of web-chat answers.
	sourcesHeadingRE = regexp.MustCompile(`(?i)^(?:#{1,6}[ \t]+)?(?:\*{1,2}|_{1,2})?sources:?(?:\*{1,2}|_{1,2})?:?[ \t]*$`)
)

// isWebChatHarness reports whether harness is a browser web-chat transcript
// whose user prompts carry persona/style framing rather than coding-session
// standing rules.
func isWebChatHarness(harness string) bool {
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "gemini-web", "ai-mode":
		return true
	default:
		return false
	}
}

// sanitizeSessionForHandoff returns a copy of s with web-chat assistant
// artifacts stripped before conclusions and tail budgeting. Assistant messages
// consisting solely of stripped artifacts are dropped so they cannot occupy
// tail slots or displace the final substantive answer.
func sanitizeSessionForHandoff(s model.Session) model.Session {
	if !isWebChatHarness(s.Harness) {
		return s
	}
	out := s
	out.Messages = make([]model.Message, 0, len(s.Messages))
	for _, m := range s.Messages {
		if m.Role == "assistant" {
			cleaned := stripWebChatArtifacts(m.Text)
			if cleaned == "" {
				continue
			}
			m.Text = cleaned
		}
		out.Messages = append(out.Messages, m)
	}
	return out
}

// stripWebChatArtifacts removes Deep Research thinking blocks, Google streaming
// wire framing, and trailing Sources link dumps from assistant text.
func stripWebChatArtifacts(text string) string {
	text = stripDeepResearchThinking(text)
	text = stripGoogleWireArtifacts(text)
	text = stripTrailingSources(text)
	return strings.TrimSpace(text)
}

func stripDeepResearchThinking(text string) string {
	if !strings.Contains(strings.ToLower(text), "deep research thinking process") {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	pos := 0
	for pos < len(text) {
		rest := text[pos:]
		openLoc := deepResearchDetailsOpenRE.FindStringIndex(rest)
		if openLoc == nil {
			out.WriteString(rest)
			break
		}
		openStart := pos + openLoc[0]
		afterOpen := pos + openLoc[1]
		sumClose := deepResearchSummaryCloseRE.FindStringIndex(text[afterOpen:])
		if sumClose == nil {
			out.WriteString(rest)
			break
		}
		if sumClose[0] > 512 {
			out.WriteString(text[pos:afterOpen])
			pos = afterOpen
			continue
		}
		summaryBody := text[afterOpen : afterOpen+sumClose[0]]
		if !strings.Contains(strings.ToLower(summaryBody), "deep research thinking process") {
			next := afterOpen + sumClose[1]
			out.WriteString(text[pos:next])
			pos = next
			continue
		}
		afterSummary := afterOpen + sumClose[1]
		closeLoc := deepResearchDetailsCloseRE.FindStringIndex(text[afterSummary:])
		if closeLoc == nil {
			if idx := strings.Index(text[afterSummary:], "\n## Full Report"); idx >= 0 {
				out.WriteString(strings.TrimRight(text[pos:openStart], " \t\r\n"))
				if out.Len() > 0 {
					out.WriteString("\n\n")
				}
				pos = afterSummary + idx + 1
				continue
			}
			out.WriteString(rest)
			break
		}
		out.WriteString(strings.TrimRight(text[pos:openStart], " \t\r\n"))
		pos = afterSummary + closeLoc[1]
		for pos < len(text) && (text[pos] == '\r' || text[pos] == '\n' || text[pos] == ' ' || text[pos] == '\t') {
			pos++
		}
		if out.Len() > 0 && pos < len(text) {
			out.WriteString("\n\n")
		}
	}
	return strings.TrimSpace(out.String())
}

func stripGoogleWireArtifacts(text string) string {
	if !strings.Contains(text, ";") {
		return text
	}
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	removedAny := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			kept = append(kept, line)
			continue
		}
		if webChatWireFrameLineRE.MatchString(trimmed) {
			removedAny = true
			continue
		}
		cleaned := webChatPlaceholderRE.ReplaceAllString(line, "")
		cleaned = webChatWriteTargetRE.ReplaceAllString(cleaned, "")
		if cleaned != line {
			removedAny = true
			cleaned = strings.TrimSpace(cleaned)
			if cleaned == "" || webChatWireFrameLineRE.MatchString(cleaned) {
				continue
			}
			kept = append(kept, cleaned)
			continue
		}
		kept = append(kept, line)
	}
	if !removedAny {
		return text
	}
	return collapseBlankLines(kept)
}

func collapseBlankLines(lines []string) string {
	out := make([]string, 0, len(lines))
	blankRun := 0
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			if len(out) == 0 || blankRun > 0 {
				continue
			}
			blankRun++
			out = append(out, "")
			continue
		}
		blankRun = 0
		out = append(out, line)
	}
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func stripTrailingSources(text string) string {
	lines := strings.Split(text, "\n")
	linkLines := 0
	for i := len(lines) - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			continue
		}
		if sourcesHeadingRE.MatchString(trimmed) {
			if linkLines == 0 {
				return text
			}
			return strings.TrimRight(strings.Join(lines[:i], "\n"), " \t\r\n")
		}
		if trimmed == "---" || trimmed == "***" {
			continue
		}
		if strings.Contains(trimmed, "http://") || strings.Contains(trimmed, "https://") {
			linkLines++
			continue
		}
		return text
	}
	return text
}
