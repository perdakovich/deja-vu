package serve

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
)

const (
	// DefaultTransmuteSplitBudget enforces the strict <= 4 KiB cap for
	// phase-boundary split seeds so fresh T3 threads start lean without
	// dragging 150k words of prior phases.
	DefaultTransmuteSplitBudget = 4 * 1024

	// SplitRecommendedMinTurns is the turn threshold at which :8071 surfaces
	// the "Split -> Fresh T3" phase-boundary action.
	SplitRecommendedMinTurns = 12
)

var (
	splitCommitLineRE   = regexp.MustCompile(`(?m)^\[[^\]]+\s+([0-9a-f]{7,12})\]\s+(.+)$`)
	splitCommitMentionRE = regexp.MustCompile(`(?i)\b(?:commit(?:ted)?|merged|landed|shipped|cherry-pick(?:ed)?|вмердж|влит|закоммич|коммит)\b[^\n]{0,80}\b([0-9a-f]{7,12})\b|\b([0-9a-f]{7,12})\b[^\n]{0,40}\b(?:merged|landed|shipped|committed|вмердж|влит)`)
	splitVerifyCmdRE    = regexp.MustCompile(`(?i)\b(?:go\s+test|go\s+vet|go\s+build|pytest|unittest|node\s+--test|npm\s+test|cargo\s+test|make\s+test|check-[a-z0-9._-]+\.sh|systemctl\s+--user\s+is-active|curl\b)\b`)
	splitVerifyPassRE   = regexp.MustCompile(`(?i)\b(?:ok\s+\t|\d+\s+passed|pass\s+\d+|exit(?:ed)?\s+(?:status|with code)\s+0|active$|77/77|86/86|all\s+tests?\s+pass|tests?\s+green|зелён|пройдены)\b`)
	splitInvariantCueRE = regexp.MustCompile(`(?i)\b(?:invariant|verified|confirmed|settled|enforced|never\s+(?:overwrites?|mutates?|leaks?)|зафиксировано|подтверждено|проверено вживую|работает)\b`)
	splitTicketIDRE     = regexp.MustCompile(`\bT[1-9][0-9]{1,5}\b`)
	splitTodoCueRE      = regexp.MustCompile(`(?i)\b(?:todo|fixme|remaining|next\s+step|pending|blocked|waiting\s+(?:on|for)|open\s+question|осталось|следующий\s+шаг|ждёт|не\s+сделано|открыт(?:ый|ые)\s+вопрос)\b`)
	splitUserAntiCueRE  = regexp.MustCompile(`(?i)(?:^|\s)(?:don'?t|do not|never|avoid|stop|no,|must not|instead of|without|zero |ban |forbid|keep it|always|prefer|rule:|anti-criter|не надо|не делай|не трогай|нельзя|никогда|никакого|никаких|вместо |без лишн|убери |анти-критер|не уверен что мне нравится|засран|слишком |проще|чище|всегда |предпочитаю|обязательно)`)
	splitTrivialAckRE   = regexp.MustCompile(`(?i)^(?:ok|okay|k|yes|yep|yeah|sure|go|ahead|continue|proceed|lgtm|approved|looks\s+good|ship\s+it|do\s+it|да|ок|окей|го|давай|продолжай|делай|супер|норм|ага|погнали)(?:[\s,!.-]+(?:ok|okay|k|yes|yep|yeah|sure|go|ahead|continue|proceed|lgtm|approved|looks\s+good|ship\s+it|do\s+it|да|ок|окей|го|давай|продолжай|делай|супер|норм|ага|погнали)){0,3}[\s.!?,]*$`)
)

func isSplitTransmute(mode string) bool {
	return strings.EqualFold(strings.TrimSpace(mode), "split")
}

func isSyntheticUserWrapper(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return true
	}
	if digest.IsCompactionSummary(trimmed) || digest.IsHookStatusLine(trimmed) {
		return true
	}
	low := strings.ToLower(trimmed)
	for _, prefix := range []string{
		"[t3 code: the agent in t3 thread",
		"delegated task node:delegated-task:",
		"<deja-recall>",
		"<t3_code_instructions>",
		"<system_message>",
		"[deja-transmute:",
	} {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}

func extractSplitVerifiedInvariants(pol policy.Policy, dirCache map[string]string, sources []resolvedTransmuteSource, maxItems int) []string {
	if maxItems <= 0 {
		maxItems = 6
	}
	seen := make(map[string]bool, maxItems*2)
	var commits []string
	var checks []string
	var invariants []string

	addUnique := func(dst *[]string, line string) {
		line = clipRunes(cleanSingleLine(line), 170)
		if line == "" || utf8.RuneCountInString(line) < 10 {
			return
		}
		key := strings.ToLower(line)
		if seen[key] {
			return
		}
		seen[key] = true
		*dst = append(*dst, line)
	}

	for _, src := range sources {
		msgs := src.sliced.Messages
		for i, m := range msgs {
			switch m.Role {
			case model.RoleCommand:
				cmdText := cleanSingleLine(strings.TrimPrefix(strings.TrimSpace(m.Text), "$ "))
				if cmdText == "" || !splitVerifyCmdRE.MatchString(cmdText) {
					continue
				}
				if i+1 < len(msgs) && msgs[i+1].Role == model.RoleToolOutput {
					outTxt := cleanTransmuteText(msgs[i+1].Text)
					if outTxt != "" && findFailureSnippet(outTxt) == "" && (splitVerifyPassRE.MatchString(outTxt) || strings.Contains(outTxt, "Command exited with code 0")) {
						addUnique(&checks, "verified `"+clipRunes(cmdText, 90)+"` -> ok")
					}
				}
			case model.RoleToolOutput:
				cleaned := cleanTransmuteText(m.Text)
				for _, match := range splitCommitLineRE.FindAllStringSubmatch(cleaned, 3) {
					if len(match) == 3 {
						addUnique(&commits, fmt.Sprintf("commit %s: %s", match[1], clipRunes(match[2], 120)))
					}
				}
			case model.RoleSummary:
				cleaned := cleanTransmuteText(m.Text)
				for line := range strings.SplitSeq(cleaned, "\n") {
					trimmed := strings.TrimSpace(strings.TrimLeft(line, "-*#>0123456789. \t"))
					if trimmed != "" && splitInvariantCueRE.MatchString(trimmed) {
						addUnique(&invariants, trimmed)
					}
				}
			case model.RoleAssistant:
				cleaned := cleanTransmuteText(m.Text)
				if cleaned == "" {
					continue
				}
				for line := range strings.SplitSeq(cleaned, "\n") {
					trimmed := strings.TrimSpace(strings.TrimLeft(line, "-*#> \t"))
					if trimmed == "" || strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "|") {
						continue
					}
					if splitCommitMentionRE.MatchString(trimmed) {
						addUnique(&commits, trimmed)
						continue
					}
					if splitInvariantCueRE.MatchString(trimmed) && utf8.RuneCountInString(trimmed) >= 20 && utf8.RuneCountInString(trimmed) <= 220 {
						addUnique(&invariants, trimmed)
					}
				}
			}
		}
		// Keep touched-file count hint out unless no explicit invariants were found.
		_ = pol
		_ = dirCache
	}

	out := make([]string, 0, maxItems)
	// Prioritize landed commits -> verified checks -> settled invariants (newest first within each tier).
	for i := len(commits) - 1; i >= 0 && len(out) < maxItems && len(out) < 3; i-- {
		out = append(out, commits[i])
	}
	for i := len(checks) - 1; i >= 0 && len(out) < maxItems && len(out) < 5; i-- {
		out = append(out, checks[i])
	}
	for i := len(invariants) - 1; i >= 0 && len(out) < maxItems; i-- {
		out = append(out, invariants[i])
	}
	for i := len(commits) - 1; i >= 0 && len(out) < maxItems; i-- {
		if !containsFold(out, commits[i]) {
			out = append(out, commits[i])
		}
	}
	return out
}

func containsFold(slice []string, item string) bool {
	low := strings.ToLower(item)
	for _, s := range slice {
		if strings.ToLower(s) == low {
			return true
		}
	}
	return false
}

type splitAntiCriterion struct {
	turn int
	tier int // 3 = explicit prohibition/correction, 2 = taste/preference/rule
	text string
}

func extractSplitUserAntiCriteria(sources []resolvedTransmuteSource, maxItems int) []string {
	if maxItems <= 0 {
		maxItems = 7
	}
	var cands []splitAntiCriterion
	seen := make(map[string]bool, maxItems*3)

	for _, src := range sources {
		turns := src.spine.Turns
		if len(turns) > 0 {
			for _, t := range turns {
				if isSyntheticUserWrapper(t.UserPrompt) {
					continue
				}
				cleaned := cleanTransmuteText(t.UserPrompt)
				if cleaned == "" {
					continue
				}
				for _, sent := range splitUserSentences(cleaned) {
					if utf8.RuneCountInString(sent) < 10 {
						continue
					}
					tier := classifyUserAntiCriterion(sent)
					if tier == 0 {
						continue
					}
					key := strings.ToLower(sent)
					if seen[key] {
						continue
					}
					seen[key] = true
					cands = append(cands, splitAntiCriterion{
						turn: t.Turn,
						tier: tier,
						text: sent,
					})
				}
			}
			continue
		}
		turnNum := 0
		for _, m := range src.sliced.Messages {
			if m.Role != model.RoleUser || isSyntheticUserWrapper(m.Text) {
				continue
			}
			turnNum++
			cleaned := cleanTransmuteText(m.Text)
			for _, sent := range splitUserSentences(cleaned) {
				if utf8.RuneCountInString(sent) < 10 {
					continue
				}
				tier := classifyUserAntiCriterion(sent)
				if tier == 0 {
					continue
				}
				key := strings.ToLower(sent)
				if seen[key] {
					continue
				}
				seen[key] = true
				cands = append(cands, splitAntiCriterion{
					turn: turnNum,
					tier: tier,
					text: sent,
				})
			}
		}
	}

	if len(cands) == 0 {
		return nil
	}
	// Preserve chronological order of early taste/anti-criteria first, promoting Tier 3 prohibitions.
	var tier3, tier2 []splitAntiCriterion
	for _, c := range cands {
		if c.tier >= 3 {
			tier3 = append(tier3, c)
		} else {
			tier2 = append(tier2, c)
		}
	}
	picked := make([]splitAntiCriterion, 0, maxItems)
	for _, c := range tier3 {
		if len(picked) >= maxItems {
			break
		}
		picked = append(picked, c)
	}
	for _, c := range tier2 {
		if len(picked) >= maxItems {
			break
		}
		picked = append(picked, c)
	}
	out := make([]string, 0, len(picked))
	for _, c := range picked {
		line := clipRunes(c.text, 175)
		if c.turn > 0 {
			out = append(out, fmt.Sprintf("[T%d] %s", c.turn, line))
		} else {
			out = append(out, line)
		}
	}
	return out
}

func splitUserSentences(text string) []string {
	var out []string
	for rawLine := range strings.SplitSeq(text, "\n") {
		line := strings.TrimSpace(strings.TrimLeft(rawLine, "-*#> \t"))
		if line == "" || strings.HasPrefix(line, "```") {
			continue
		}
		if utf8.RuneCountInString(line) <= 190 {
			out = append(out, cleanSingleLine(line))
			continue
		}
		for seg := range strings.SplitSeq(line, ". ") {
			s := cleanSingleLine(seg)
			if s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func classifyUserAntiCriterion(sent string) int {
	if strings.HasSuffix(strings.TrimSpace(sent), "?") && !strings.Contains(strings.ToLower(sent), "не надо") && !strings.Contains(strings.ToLower(sent), "don't") {
		return 0
	}
	if isTransmuteConstraintLine(sent) {
		return 3
	}
	low := strings.ToLower(sent)
	for _, strong := range []string{
		"не надо", "не делай", "не трогай", "никакого", "никаких", "убери ", "анти-критер",
		"do not ", "don't ", "never ", "must not ", "forbid", "avoid ", "instead of ", "without ",
	} {
		if strings.Contains(low, strong) {
			return 3
		}
	}
	if splitUserAntiCueRE.MatchString(sent) {
		return 2
	}
	return 0
}

func extractSplitCurrentPhaseGoal(opts TransmuteOptions, sources []resolvedTransmuteSource) []string {
	var out []string
	if g := clipRunes(cleanSingleLine(opts.Goal), 240); g != "" {
		out = append(out, "Explicit directive: "+g)
	}
	if len(sources) == 0 {
		return out
	}
	lastSrc := sources[len(sources)-1]
	turns := lastSrc.spine.Turns

	// Walk backward to find the latest substantive human turn (skipping bare "ok"/"го" acks and agent envelopes).
	var latestAsk string
	var latestTurn int
	var latestOutcome string
	for i := len(turns) - 1; i >= 0; i-- {
		t := turns[i]
		if latestOutcome == "" {
			if a := cleanTransmuteText(t.AssistantAnswer); a != "" {
				latestOutcome = firstSubstantiveLine(a, 180)
			}
		}
		if isSyntheticUserWrapper(t.UserPrompt) {
			continue
		}
		u := cleanSingleLine(t.UserPrompt)
		if u == "" || splitTrivialAckRE.MatchString(u) {
			continue
		}
		latestAsk = clipRunes(u, 220)
		latestTurn = t.Turn
		break
	}
	if latestAsk == "" && len(lastSrc.sliced.Messages) > 0 {
		for i := len(lastSrc.sliced.Messages) - 1; i >= 0; i-- {
			m := lastSrc.sliced.Messages[i]
			if m.Role != model.RoleUser || isSyntheticUserWrapper(m.Text) {
				continue
			}
			u := cleanSingleLine(m.Text)
			if u != "" && !splitTrivialAckRE.MatchString(u) {
				latestAsk = clipRunes(u, 220)
				break
			}
		}
	}
	if latestAsk != "" {
		if latestTurn > 0 {
			out = append(out, fmt.Sprintf("Active phase request [T%d]: %s", latestTurn, latestAsk))
		} else {
			out = append(out, "Active phase request: "+latestAsk)
		}
	}
	if latestOutcome != "" {
		out = append(out, "Latest checkpoint: "+latestOutcome)
	}
	return out
}

func firstSubstantiveLine(text string, maxRunes int) string {
	for raw := range strings.SplitSeq(text, "\n") {
		line := strings.TrimSpace(strings.TrimLeft(raw, "#-*>` \t"))
		if line == "" || strings.HasPrefix(line, "```") || strings.HasPrefix(line, "|") {
			continue
		}
		if utf8.RuneCountInString(line) < 12 {
			continue
		}
		return clipRunes(cleanSingleLine(line), maxRunes)
	}
	return clipRunes(cleanSingleLine(text), maxRunes)
}

func extractSplitOpenLoops(pol policy.Policy, dirCache map[string]string, sources []resolvedTransmuteSource, maxItems int) []string {
	if maxItems <= 0 {
		maxItems = 6
	}
	seen := make(map[string]bool, maxItems*2)
	var out []string
	add := func(item string) {
		item = clipRunes(cleanSingleLine(item), 180)
		if item == "" || utf8.RuneCountInString(item) < 8 {
			return
		}
		key := strings.ToLower(item)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, item)
	}

	// 1. Open questions / unanswered trailing prompt.
	for _, q := range extractResearchOpenQuestions(sources, 2) {
		add(q)
		if len(out) >= maxItems {
			return out
		}
	}

	// 2. Unresolved failing commands or explicit TODO/pending lines near the tail of each source.
	for _, src := range sources {
		msgs := src.sliced.Messages
		passedCmds := map[string]bool{}
		for i := len(msgs) - 1; i >= 0; i-- {
			m := msgs[i]
			if m.Role == model.RoleCommand {
				cmdKey := digest.NormalizeCommandKey(m.Text)
				if i+1 < len(msgs) && msgs[i+1].Role == model.RoleToolOutput {
					errSnip := findFailureSnippet(msgs[i+1].Text)
					if errSnip == "" {
						if cmdKey != "" {
							passedCmds[cmdKey] = true
						}
						continue
					}
					if cmdKey != "" && passedCmds[cmdKey] {
						continue
					}
					if !digest.IsTrivialCLIError(errSnip) {
						add("Unresolved failure: " + clipRunes(errSnip, 140))
						if len(out) >= maxItems {
							return out
						}
					}
				}
			}
		}

		// Scan final 2 turns for explicit TODO / remaining / pending / ticket references.
		turns := src.spine.Turns
		start := max(0, len(turns)-2)
		var tickets []string
		ticketSeen := map[string]bool{}
		for _, t := range turns[start:] {
			for _, block := range []string{cleanTransmuteText(t.UserPrompt), cleanTransmuteText(t.AssistantAnswer)} {
				for _, tid := range splitTicketIDRE.FindAllString(block, 4) {
					if !ticketSeen[tid] {
						ticketSeen[tid] = true
						tickets = append(tickets, tid)
					}
				}
				for raw := range strings.SplitSeq(block, "\n") {
					line := strings.TrimSpace(strings.TrimLeft(raw, "-*#> \t"))
					if line == "" || strings.HasPrefix(line, "```") {
						continue
					}
					if splitTodoCueRE.MatchString(line) && utf8.RuneCountInString(line) >= 14 {
						add(line)
						if len(out) >= maxItems {
							return out
						}
					}
				}
			}
		}
		if len(tickets) > 0 && len(out) < maxItems {
			add("Referenced tickets: " + strings.Join(tickets, ", "))
		}
	}

	// 3. Drifted or recently touched files (policy-filtered).
	if drifted := detectWorkingTreeDrift(pol, dirCache, sources, 4); len(drifted) > 0 && len(out) < maxItems {
		add("Modified on disk since turn (re-read first): " + strings.Join(drifted, ", "))
	} else if len(sources) == 1 && len(sources[0].sliced.Touched) > 0 && len(out) < maxItems {
		files := make([]string, 0, min(5, len(sources[0].sliced.Touched)))
		for _, p := range sources[0].sliced.Touched {
			if cp := clipRunes(cleanSingleLine(p), 72); cp != "" {
				files = append(files, cp)
			}
			if len(files) == 5 {
				break
			}
		}
		if len(files) > 0 {
			more := ""
			if len(sources[0].sliced.Touched) > len(files) {
				more = fmt.Sprintf(" (+%d more)", len(sources[0].sliced.Touched)-len(files))
			}
			add("Active files: " + strings.Join(files, ", ") + more)
		}
	}

	return out
}

func writeSplitSection(b *strings.Builder, heading string, items []string, fallback string, sectionCap int) {
	if sectionCap < len(heading)+24 {
		return
	}
	var sb strings.Builder
	sb.WriteString(heading)
	sb.WriteByte('\n')
	if len(items) == 0 {
		line := "- " + fallback + "\n\n"
		if sb.Len()+len(line) <= sectionCap {
			sb.WriteString(line)
			b.WriteString(sb.String())
		}
		return
	}
	added := 0
	for _, it := range items {
		line := "- " + it + "\n"
		if sb.Len()+len(line)+1 > sectionCap {
			avail := sectionCap - sb.Len() - 4
			if added == 0 && avail >= 20 {
				sb.WriteString("- " + clipUTF8Bytes(it, avail) + "\n")
				added++
			}
			break
		}
		sb.WriteString(line)
		added++
	}
	if added == 0 {
		sb.WriteString("- " + fallback + "\n")
	}
	sb.WriteByte('\n')
	b.WriteString(sb.String())
}

func writeSplitSeedInner(inner *strings.Builder, pol policy.Policy, dirCache map[string]string, opts TransmuteOptions, sources []resolvedTransmuteSource, innerBudget int) {
	verified := extractSplitVerifiedInvariants(pol, dirCache, sources, 6)
	antiCriteria := extractSplitUserAntiCriteria(sources, 7)
	phaseGoal := extractSplitCurrentPhaseGoal(opts, sources)
	openLoops := extractSplitOpenLoops(pol, dirCache, sources, 6)

	// Allocate deterministic per-section budgets across the strictly 4 sections
	// so no single section can starve User Anti-Criteria or Current Phase Goal.
	capVerified := max(160, innerBudget*26/100)
	capAnti := max(180, innerBudget*30/100)
	capGoal := max(160, innerBudget*22/100)
	capOpen := max(140, innerBudget-capVerified-capAnti-capGoal)

	writeSplitSection(inner, "## Verified Invariants & Landed Commits", verified,
		"none explicitly logged in parent session (verify git log / tests before assuming)", capVerified)
	writeSplitSection(inner, "## User Anti-Criteria & Taste", antiCriteria,
		"no explicit prohibitions extracted from user turns (respect repo invariants)", capAnti)
	writeSplitSection(inner, "## Current Phase Goal", phaseGoal,
		"continue from the latest user goal (inspect parent deja session if ambiguous)", capGoal)
	// Give Open Loops whatever budget remains after the first 3 sections.
	remOpen := max(capOpen, innerBudget-inner.Len())
	writeSplitSection(inner, "## Open Loops", openLoops,
		"none recorded; verify working tree and proceed with Current Phase Goal", remOpen)
}

// TransmutePreviewRequest specifies parameters for read-only seed previewing
// over GET /api/transmute/preview.
type TransmutePreviewRequest struct {
	Harness string
	ID      string
	To      string
	Mode    string
	AtTurn  int
	Goal    string
}

// TransmutePreviewResponse is the wire payload for GET /api/transmute/preview.
type TransmutePreviewResponse struct {
	OK               bool   `json:"ok"`
	Harness          string `json:"harness"`
	ID               string `json:"id"`
	ShortID          string `json:"short_id"`
	Title            string `json:"title"`
	Mode             string `json:"mode"`
	To               string `json:"to"`
	TotalTurns       int    `json:"total_turns"`
	AtTurn           int    `json:"at_turn,omitempty"`
	Bytes            int    `json:"bytes"`
	DefaultProjectID string `json:"default_project_id,omitempty"`
	Seed             string `json:"seed"`
}

// PreviewTransmute builds a policy-gated, read-only transmute or split seed
// without writing any files to disk or launching any external process.
func (e *Engine) PreviewTransmute(req TransmutePreviewRequest) (TransmutePreviewResponse, int, error) {
	defaultHarness := strings.TrimSpace(req.Harness)
	if defaultHarness != "" && !safeIDPattern.MatchString(defaultHarness) {
		return TransmutePreviewResponse{}, 400, fmt.Errorf("invalid harness")
	}
	if req.AtTurn < 0 {
		return TransmutePreviewResponse{}, 400, fmt.Errorf("invalid at_turn")
	}
	normMode, err := NormalizeTransmuteMode(req.Mode)
	if err != nil {
		return TransmutePreviewResponse{}, 400, err
	}
	rawTo := strings.TrimSpace(req.To)
	if rawTo == "" {
		rawTo = "t3"
	}
	canonTarget := NormalizeTransmuteTarget(rawTo)
	if canonTarget != "t3" {
		if _, _, _, ok := TransmuteTargetArgv(rawTo, "seed"); !ok {
			return TransmutePreviewResponse{}, 400, fmt.Errorf("unsupported transmute target %q", req.To)
		}
	}

	item, err := parseOpenTransmuteSelector(defaultHarness, strings.TrimSpace(req.ID), req.AtTurn)
	if err != nil {
		return TransmutePreviewResponse{}, 400, err
	}

	snap := e.snapshot()
	gate := newSearchLivePolicyGate()
	ent := findCatalogEntry(snap, item.harness, item.id)
	if ent == nil || gate.blocked(ent) || isTransmutePreviewPathBlocked(gate, ent) {
		return TransmutePreviewResponse{}, 404, fmt.Errorf("session not found")
	}
	if ent.isNote {
		return TransmutePreviewResponse{}, 422, fmt.Errorf("promoted notes cannot be transmuted")
	}

	full, ok, loadErr := e.loadSessionCached(snap.stamp, ent.meta.Harness, ent.meta.ID, ent.meta.Path)
	if loadErr != nil {
		return TransmutePreviewResponse{}, 422, fmt.Errorf("unable to load session transcript: %w", loadErr)
	}
	if !ok || len(full.Messages) == 0 {
		return TransmutePreviewResponse{}, 422, fmt.Errorf("session has no transcript messages to transmute")
	}
	if full.Harness == "" {
		full.Harness = ent.meta.Harness
	}
	if full.ID == "" {
		full.ID = ent.meta.ID
	}
	if full.Title == "" {
		full.Title = ent.title
	}
	if full.Project == "" {
		full.Project = ent.meta.Project
	}
	if full.Path == "" {
		full.Path = ent.meta.Path
	}
	if full.Updated.IsZero() {
		full.Updated = ent.meta.Updated
	}
	if len(full.Touched) == 0 && len(ent.meta.Touched) > 0 {
		full.Touched = ent.meta.Touched
	}

	totalTurns := 0
	if sp := inspect.BuildSpine(full); sp != nil {
		totalTurns = len(sp.Turns)
	}
	if item.atTurn > 0 {
		if _, _, serr := SliceSessionAtTurn(full, item.atTurn); serr != nil {
			return TransmutePreviewResponse{}, 422, serr
		}
	}

	info := e.resolveOpenInfo(ent)
	opts := TransmuteOptions{
		Target: canonTarget,
		WebURL: info.WebURL,
		AtTurn: item.atTurn,
		Goal:   strings.TrimSpace(req.Goal),
		Mode:   normMode,
	}
	seed := BuildTransmuteSeed(full, opts)

	defaultProjID := ""
	if canonTarget == "t3" {
		t3Meta := ListT3Projects()
		if t3Meta.Available {
			workDir := info.WorkDir
			if workDir == "" {
				workDir = ResolveSessionWorkDir(full.Path, full.Project)
			}
			if projArg, matched, rerr := resolveT3ProjectArg(t3Meta.Projects, "", workDir, full.Project, "", "", false); rerr == nil {
				if matched.ID != "" {
					defaultProjID = matched.ID
				} else {
					defaultProjID = projArg
				}
			}
		}
	}

	effectiveMode := normMode
	if effectiveMode == "" {
		effectiveMode = "auto"
	}
	return TransmutePreviewResponse{
		OK:               true,
		Harness:          full.Harness,
		ID:               full.ID,
		ShortID:          ent.shortID,
		Title:            cleanSingleLine(full.Title),
		Mode:             effectiveMode,
		To:               canonTarget,
		TotalTurns:       totalTurns,
		AtTurn:           item.atTurn,
		Bytes:            len(seed),
		DefaultProjectID: defaultProjID,
		Seed:             seed,
	}, 200, nil
}

func isTransmutePreviewPathBlocked(gate *livePolicyGate, ent *catalogEntry) bool {
	if ent == nil {
		return true
	}
	if cleanPath, resolvedPath, verr := ValidateBucketTranscriptPath(ent.meta.Project, ent.meta.Path); verr == nil {
		return gate.blockedWithResolvedPath(ent, cleanPath, resolvedPath)
	}
	return false
}
