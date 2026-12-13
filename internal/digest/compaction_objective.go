package digest

import (
	"regexp"
	"strings"

	"github.com/vshulcz/deja-vu/internal/cjkfold"
)

// notARequest reports a user turn that cannot be the task being resumed, so the
// objective goes on to the request before it. Read off the objectives of 39 real
// packets across Claude Code, opencode and Hermes:
//
//   - a status poll: "ну что?" became the objective of a session whose last
//     request was a research task four turns up;
//   - a bare slash command: "/compact" is an instruction to the harness;
//   - a notice the harness writes into the user role: Hermes' "[ASYNC
//     DELEGATION BATCH COMPLETE — …]", "[IMPORTANT: You are running as a
//     scheduled cron job …]" and "[Your active task list was preserved across
//     context compression]". The user's own bracketed turns ("[выполни: …]",
//     "[29.06.2026 17:45] Vlad: …") do not open with a capitalised notice.
//   - a synthetic orchestrator/hook prompt: T3 Code peer/delegation wrappers
//     ("[T3 Code: …]", "Delegated task node: …"), "<SYSTEM_MESSAGE>" injections,
//     and "<deja-recall>" blocks.
func notARequest(text string) bool {
	t := strings.TrimSpace(text)
	if objectiveSlashRE.MatchString(t) || objectiveNoticeRE.MatchString(t) ||
		strings.HasPrefix(t, "[Your active task list was preserved") ||
		isSyntheticPrompt(t) {
		return true
	}
	return onlyPolls(t)
}

var (
	objectiveSlashRE       = regexp.MustCompile(`^/[a-z][\w:-]*$`)
	objectiveNoticeRE      = regexp.MustCompile(`^\[[A-Z]{3,}(?:[ _-][A-Z]{2,})*\s*(?:[:\]—–-]|$)`)
	t3InstructionsBlockRE  = regexp.MustCompile(`(?is)<t3_code_instructions(?:\s[^>]*)?>.*?</\s*t3_code_instructions\s*>`)
	syntheticSystemBlockRE = regexp.MustCompile(`(?is)<(?:system_message|deja-recall)(?:\s[^>]*)?>.*?</\s*(?:system_message|deja-recall)\s*>`)
)

// isSyntheticPrompt reports whether text is a synthetic harness/orchestrator
// notification rather than a direct human prompt.
func isSyntheticPrompt(text string) bool {
	return isSyntheticDelegatedPrompt(text) || isSyntheticSystemPrompt(text)
}

// isSyntheticDelegatedPrompt reports whether text opens with a peer/delegation
// wrapper such as "[T3 Code: ...]" or "Delegated task node: ...". These are
// skipped whenever a real human turn exists, but remain eligible as a graceful
// fallback when every turn in a delegated worker session is synthetic.
func isSyntheticDelegatedPrompt(text string) bool {
	inner := unwrapSyntheticOuterEnvelope(text)
	low := strings.ToLower(inner)
	return strings.HasPrefix(low, "[t3 code:") ||
		strings.HasPrefix(low, "delegated task node:") ||
		strings.HasPrefix(low, "[delegated task node:")
}

// isSyntheticSystemPrompt reports whether text is a synthetic <SYSTEM_MESSAGE>
// or <deja-recall> injection rather than human prose.
func isSyntheticSystemPrompt(text string) bool {
	inner := unwrapSyntheticOuterEnvelope(text)
	low := strings.ToLower(inner)
	if hasOpeningXMLTag(low, "system_message") ||
		hasOpeningXMLTag(low, "deja-recall") ||
		strings.HasPrefix(low, "the following is a <system_message>") {
		return true
	}
	if strings.Contains(low, "<system_message") || strings.Contains(low, "<deja-recall") {
		stripped := strings.TrimSpace(syntheticSystemBlockRE.ReplaceAllString(inner, ""))
		if stripped == "" {
			return true
		}
	}
	return false
}

func unwrapSyntheticOuterEnvelope(text string) string {
	t := strings.TrimSpace(text)
	if strings.Contains(strings.ToLower(t), "<t3_code_instructions") {
		t = strings.TrimSpace(t3InstructionsBlockRE.ReplaceAllString(t, ""))
	}
	low := strings.ToLower(t)
	if strings.HasPrefix(low, "<user_request>") {
		t = strings.TrimSpace(t[len("<user_request>"):])
		low = strings.ToLower(t)
		if idx := strings.LastIndex(low, "</user_request>"); idx >= 0 {
			t = strings.TrimSpace(t[:idx])
		}
	}
	return t
}

func hasOpeningXMLTag(low, tag string) bool {
	prefix := "<" + tag
	if !strings.HasPrefix(low, prefix) {
		return false
	}
	if len(low) == len(prefix) {
		return true
	}
	switch low[len(prefix)] {
	case '>', ' ', '\t', '\n', '\r', '/':
		return true
	default:
		return false
	}
}

// pollWords ask how the work is going and nothing else. They carry no task, so
// the request they follow is still the one being worked on.
var pollWords = []string{
	"ну что", "ну что там", "что там", "как там", "ну как", "как дела", "и что",
	"ну", "что", "status", "any update", "any updates", "update", "how's it going",
	"how is it going", "where are we", "what's the status",
	"怎么样了", "进展如何", "有进展吗", "现在怎么样了", "现在怎么样", "状态如何", "弄好了吗", "跑完了吗", "好了吗",
}

func onlyPolls(text string) bool {
	low := cjkfold.String(strings.ToLower(strings.TrimSpace(text)))
	low = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch r {
		case ',', ';', '.', '!', '?', ':', '…', '。', '，', '！', '？', '：', '；', '、':
			return ' '
		}
		return r
	}, low)), " ")
	if low == "" {
		return false
	}
	for low != "" {
		best := ""
		for _, w := range pollWords {
			if len(w) > len(best) && (low == w || strings.HasPrefix(low, w+" ") ||
				(cjkfold.HasCJK(w) && strings.HasPrefix(low, w))) {
				best = w
			}
		}
		if best == "" {
			return false
		}
		low = strings.TrimSpace(strings.TrimPrefix(low, best))
	}
	return true
}
