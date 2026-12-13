package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/app"
	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/nfcfold"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
	"github.com/vshulcz/deja-vu/internal/utf8cut"
)

// verbatimContextBudget caps two-step verbatim turn zoom replies at 8 KB.
const (
	verbatimContextBudget       = 8192
	verbatimContextDefaultLimit = 12
	verbatimContextMaxLimit     = 50
)

// contextLineageLine returns a concise 1-line subagent/parent lineage hint for
// s when visible children or a parent exist, enforcing harness exclusion,
// .dejaignore, activation trust policy, and #6071 client-project scope.
func contextLineageLine(dir string, s model.Session, activation string) string {
	return contextLineageLineFor(dir, s, activation, activeClientForPolicy())
}

func contextLineageLineFor(dir string, s model.Session, activation, clientName string) string {
	pol := policy.Load()
	var parts []string
	if s.Parent != "" && inspectParentAllowedForClient(dir, pol, activation, clientName, s.Parent) {
		rel := "Parent session"
		if s.Kind == "fork" {
			rel = "Forked from"
		}
		parts = append(parts, fmt.Sprintf("%s: %s", rel, digest.Short(s.Parent)))
	}
	if children, err := ChildrenOfSession(dir, s.ID); err == nil && len(children) > 0 {
		var visible []model.Session
		for _, c := range children {
			if !sources.HarnessExcluded(c.Harness) &&
				!pol.Ignored(c.Path, c.Project) &&
				policyAllowsProjectForClient(pol, activation, clientName, c.Project) &&
				clientAllowsProjectStrict(pol, clientName, c.Project) {
				visible = append(visible, c)
			}
		}
		if len(visible) > 0 {
			const named = 3
			ids := make([]string, 0, min(named, len(visible)))
			for _, c := range visible[:min(named, len(visible))] {
				label := digest.Short(c.ID)
				if c.Agent != "" {
					label += " (" + search.SafeLine(c.Agent) + ")"
				}
				ids = append(ids, label)
			}
			rest := ""
			if len(visible) > len(ids) {
				rest = fmt.Sprintf(" and %d more", len(visible)-len(ids))
			}
			parts = append(parts, fmt.Sprintf("Spawned subagents (%d): %s%s", len(visible), strings.Join(ids, ", "), rest))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

// withContextMapMeta inserts the 1-line subagent lineage hint (when present)
// and turn-coordinate zoom hint immediately beneath the digest's `# deja
// context:` header line so they survive digest tail-trimming and preserve
// PrintContext's trailing cut marker (`[X of Y turns shown — ...]\n`).
func withContextMapMeta(printed, dir string, s model.Session, activation string) string {
	return withContextMapMetaFor(printed, dir, s, activation, activeClientForPolicy())
}

func withContextMapMetaFor(printed, dir string, s model.Session, activation, clientName string) string {
	var meta strings.Builder
	if lineage := contextLineageLineFor(dir, s, activation, clientName); lineage != "" {
		meta.WriteString(lineage + "\n")
	}
	if n := len(s.Messages); n > 4 {
		fmt.Fprintf(&meta, "Turns: %d total — pass offset=K (with optional limit/filter) for unclipped verbatim turns.\n", n)
	}
	if meta.Len() == 0 {
		return printed
	}
	if head, rest, ok := strings.Cut(printed, "\n"); ok {
		return head + "\n" + meta.String() + rest
	}
	return printed + "\n" + meta.String()
}

// callMCPContextVerbatim implements step 2 of two-step context zoom on MCP:
// resolves the target session, enforces #6071 client-project scope, and returns
// an unclipped verbatim turn window strictly <= 8 KB framed.
func callMCPContextVerbatim(dir string, a mcpContextArgs, served *int) (string, error) {
	return callMCPContextVerbatimFor(dir, a, served, mcpActiveClientName(), mcpConnID())
}

func callMCPContextVerbatimFor(dir string, a mcpContextArgs, served *int, clientName, connID string) (string, error) {
	offset := 0
	if a.Offset != nil {
		offset = int(*a.Offset)
	}
	limit := int(a.Limit)
	if limit <= 0 {
		limit = verbatimContextDefaultLimit
	}
	if limit > verbatimContextMaxLimit {
		limit = verbatimContextMaxLimit
	}

	whole, effectiveQ, note, policyHidden, found, err := resolveContextSessionMCPFor(dir, a.Query, a.Harness, a.Project, clientName)
	if err != nil {
		return "", err
	}
	if !found {
		out := frameRecall(emptyRecallAnswerPolicy(dir, effectiveQ, policyHidden))
		usage.RecordServedFromInto(dir, usage.KindContext, out, connID, 0, 0, nil, nil, policy.Load().Describe(policy.ActivationMCP))
		return out, nil
	}

	// #6071: enforce AllowsClientProject explicitly on the resolved session's
	// project before emitting verbatim turns (even when opened by bare session ID).
	pol := policy.Load()
	if !clientAllowsProjectStrict(pol, clientName, whole.Project) {
		targetProj := whole.Project
		if targetProj == "" {
			targetProj = "*"
		}
		if err := checkMCPAccessAs(dir, clientName, "read", targetProj); err != nil {
			return "", err
		}
		return "", fmt.Errorf("client not permitted to read project %q", whole.Project)
	}
	if pol.Ignored(whole.Path, whole.Project) || !pol.Allows(policy.ActivationMCP, whole.Project) {
		out := frameRecall(emptyRecallAnswerPolicy(dir, effectiveQ, 1))
		usage.RecordServedFromInto(dir, usage.KindContext, out, connID, 0, 0, nil, nil, pol.Describe(policy.ActivationMCP))
		return out, nil
	}

	cwdScope, _ := resolveQueryScope(QueryScopeInput{CWD: howCwd(), Activation: policy.ActivationMCP})
	index.MarkUserRules(dir, &whole, cwdScope.Projects)
	search.ScrubMessages(&whole)

	lead := ""
	if note != "" {
		lead = "deja: " + note + "\n\n"
	}
	if line := manualIndexLine(dir); line != "" {
		lead = line + "\n\n" + lead
	}

	bodyBudget := verbatimContextBudget - recallPlainFrameOverhead - len(lead)
	body := renderVerbatimContextWindowFor(dir, whole, offset, limit, a.Filter, bodyBudget, policy.ActivationMCP, clientName)
	framed := lead + frameRecall(body)
	if recallFrameOverheadFor(body) > recallPlainFrameOverhead && len(framed) > verbatimContextBudget {
		bodyBudget = verbatimContextBudget - recallFrameOverhead - len(lead)
		body = renderVerbatimContextWindowFor(dir, whole, offset, limit, a.Filter, bodyBudget, policy.ActivationMCP, clientName)
		framed = lead + frameRecall(body)
	}

	if served != nil {
		*served = 1
	}
	usage.RecordServedFromInto(dir, usage.KindContext, framed, connID, 1, rawSize([]model.Session{whole}), []string{whole.ID}, projectsOf(whole), pol.Describe(policy.ActivationMCP))
	return framed, nil
}

// resolveContextSessionMCP resolves a session for MCP context zoom by ID or
// search + inline query operators, returning the unredacted session and
// forgotten note without blocking on index rebuilds.
func resolveContextSessionMCP(dir, q, harness, project string) (model.Session, string, string, int, bool, error) {
	return resolveContextSessionMCPFor(dir, q, harness, project, mcpActiveClientName())
}

func resolveContextSessionMCPFor(dir, q, harness, project, clientName string) (model.Session, string, string, int, bool, error) {
	ops := search.ParseQueryOps(q, search.Options{}.Clock())
	effectiveQ := q
	if ops.HasOps {
		effectiveQ = ops.Query
	}
	effectiveHarness := strings.TrimSpace(harness)
	if effectiveHarness == "" {
		effectiveHarness = ops.Harness
	}
	if err := checkHarness(&effectiveHarness); err != nil {
		return model.Session{}, effectiveQ, "", 0, false, asArgError(err)
	}
	effectiveProject := strings.TrimSpace(project)
	if effectiveProject == "" {
		if ops.AllProjects {
			effectiveProject = "*"
		} else if ops.Project != "" {
			effectiveProject = ops.Project
		}
	}
	if effectiveProject != "" && effectiveProject != strings.TrimSpace(project) {
		if err := checkMCPAccessAs(dir, clientName, "read", effectiveProject); err != nil {
			return model.Session{}, effectiveQ, "", 0, false, err
		}
	}

	lookupByID := func(sel string) (model.Session, string, bool) {
		if strings.ContainsAny(sel, " \t\n") {
			return model.Session{}, "", false
		}
		s, ok, err := index.FindByPrefixIn(dir, sel, effectiveHarness)
		if err != nil || !ok {
			return model.Session{}, "", false
		}
		return s, forgottenSourceNote(s, sel, true), true
	}

	if ops.HasOps && ops.Session != "" && strings.TrimSpace(effectiveQ) == "" {
		if s, note, ok := lookupByID(ops.Session); ok {
			return s, ops.Session, note, 0, true, nil
		}
		return model.Session{}, ops.Session, "", 0, false, nil
	}
	if ops.HasOps && strings.TrimSpace(effectiveQ) == "" {
		return model.Session{}, effectiveQ, "", 0, false, argErrorf("query required")
	}
	if !ops.HasOps && looksLikeSessionID(effectiveQ) {
		if s, note, ok := lookupByID(effectiveQ); ok {
			return s, effectiveQ, note, 0, true, nil
		}
	}

	o := search.Options{
		Query:         nfcfold.Compose(effectiveQ),
		Harness:       effectiveHarness,
		Role:          ops.Role,
		Since:         ops.Since,
		Regex:         ops.Regex,
		Session:       ops.Session,
		All:           true,
		RecallWorn:    usage.WornSessionsForRanking(dir),
		RecallUtility: usage.ACTRUtility(dir, time.Now()),
		Window:        1,
		Activation:    policy.ActivationMCP,
	}
	if !search.IsGlobalProject(effectiveProject) && effectiveProject != "" {
		o.Project = effectiveProject
	}
	if stale, err := index.EnsureForSearchStale(dir, o, mcpProgress()); err != nil {
		return model.Session{}, effectiveQ, "", 0, false, err
	} else if stale && !warmupRunning(dir) {
		requestWarmup(dir)
	}
	ctxScope, _ := resolveQueryScope(QueryScopeInput{
		IndexDir:           dir,
		Harness:            effectiveHarness,
		Project:            o.Project,
		AllProjects:        ops.AllProjects || o.Project == "",
		IncludeLiveLineage: true,
		Activation:         policy.ActivationMCP,
	})
	ctxScope.ApplyToSearch(&o)
	result, err := index.SearchWithRecoveryDetailed(dir, o, mcpProgress())
	if err != nil {
		return model.Session{}, effectiveQ, "", 0, false, err
	}
	ss := withoutExcludedSessions(result.Sessions, ctxScope.ExcludeIDs)
	o.Tier = result.Tier
	o.Unread = result.Unread
	if result.Stemmed {
		o.Stemmed = true
		o.FuzzyVariants = result.Variants
	} else if result.Fuzzy {
		o.FuzzyVariants = result.Variants
	}
	if o.Tier == search.TierClose && o.FuzzyVariants == nil {
		o.FuzzyVariants = result.Variants
	}
	var hits []search.Hit
	if result.Tier == search.TierError {
		hits = search.ErrorHits(ss, o.Query)
	} else if result.Tier == search.TierRelevance {
		hits = markStrictHits(search.RelevanceHitsWeighted(ss, relevanceMatchTermsFor(effectiveQ, result), result.TermIDF), result)
	} else if hits, err = search.Run(ss, o); err != nil {
		if o.Regex {
			return model.Session{}, effectiveQ, "", 0, false, asArgError(rePatternError(o.Query, err))
		}
		return model.Session{}, effectiveQ, "", 0, false, err
	}
	hits, policyHidden := policyFilterHitsCountedForClient(policy.ActivationMCP, clientName, hits)
	policyHidden += app.UnreadWithheld(result.Unread)
	var semantic bool
	hits, semantic = maybeSemantic(dir, hits, o, os.Stderr)
	if semantic {
		hits, _ = policyFilterHitsCountedForClient(policy.ActivationMCP, clientName, hits)
	}
	hits = dropCopiedHits(dir, hits)
	if clientName != "" {
		var clientHidden int
		hits, clientHidden = filterHitsForClient(hits, clientName)
		policyHidden += clientHidden
	}
	if len(hits) == 0 {
		if !ops.HasOps {
			if s, note, ok := lookupByID(effectiveQ); ok {
				return s, effectiveQ, note, 0, true, nil
			}
		}
		return model.Session{}, effectiveQ, "", policyHidden, false, nil
	}
	attachLifecycles(dir, hits)
	demoteRejected(hits)
	whole := hits[0].Session
	if full, ok, ferr := wholeSessionForMCP(dir, whole); ferr == nil && ok {
		whole = cutSession(full, o)
	}
	return whole, effectiveQ, forgottenSourceNote(whole, effectiveQ, false), 0, true, nil
}

// matchContextTurnFilter reports whether m matches a verbatim zoom filter
// (either a canonical role alias or a case-insensitive text substring).
func matchContextTurnFilter(m model.Message, filter string) bool {
	f := strings.ToLower(strings.TrimSpace(filter))
	if f == "" {
		return true
	}
	switch f {
	case "user", "assistant", "summary", "files", "command", "tool-output":
		return m.Role == f
	case "edit":
		return m.Role == "edit" || m.Role == "wrote"
	case "tool":
		return m.Role == "tool" || m.Role == "tool-output"
	}
	return strings.Contains(strings.ToLower(m.Text), f) || strings.Contains(strings.ToLower(m.Role), f)
}

// renderVerbatimContextWindow formats an unclipped verbatim turn window of s
// starting at 0-based turn index offset within budget bytes. It stops cleanly
// between turns rather than slicing mid-turn, and if a single turn exceeds the
// entire window budget it trims strictly on a line boundary so Markdown tables
// and tool outputs are never sliced mid-row.
func renderVerbatimContextWindow(dir string, s model.Session, offset, limit int, filter string, budget int, activation string) string {
	return renderVerbatimContextWindowFor(dir, s, offset, limit, filter, budget, activation, activeClientForPolicy())
}

func renderVerbatimContextWindowFor(dir string, s model.Session, offset, limit int, filter string, budget int, activation, clientName string) string {
	total := len(s.Messages)
	if budget < 256 {
		budget = 256
	}
	if limit <= 0 {
		limit = verbatimContextDefaultLimit
	}
	if limit > verbatimContextMaxLimit {
		limit = verbatimContextMaxLimit
	}
	if total == 0 {
		return fmt.Sprintf("# [%s] %s · %s — no turns recorded.\n",
			search.SafeLine(s.Harness), search.SafeLine(s.Project), search.SafeLine(s.ID))
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= total {
		return fmt.Sprintf("Turn offset %d is past end of session %s (%d turns total; valid offsets 0-%d).\n",
			offset, search.SafeLine(s.ID), total, total-1)
	}

	var head strings.Builder
	fmt.Fprintf(&head, "# [%s] %s · %s (verbatim turns, %d total",
		search.SafeLine(s.Harness), search.SafeLine(s.Project), search.SafeLine(s.ID), total)
	if !s.Updated.IsZero() {
		fmt.Fprintf(&head, ", %s", s.Updated.Local().Format("2006-01-02"))
	}
	if f := strings.TrimSpace(filter); f != "" {
		fmt.Fprintf(&head, ", filter=%q", search.SafeLine(f))
	}
	head.WriteString(")\n")
	if lineage := contextLineageLineFor(dir, s, activation, clientName); lineage != "" {
		head.WriteString(lineage + "\n")
	}

	const footerReserve = 110
	avail := budget - footerReserve
	if avail < head.Len()+80 {
		avail = budget
	}

	var body strings.Builder
	body.WriteString(head.String())

	included := 0
	nextOffset := total
	stoppedByBudget := false
	singleTurnTruncated := false
	matchedAny := false

	for idx := offset; idx < total; idx++ {
		m := s.Messages[idx]
		if !matchContextTurnFilter(m, filter) {
			continue
		}
		matchedAny = true
		if included >= limit {
			nextOffset = idx
			break
		}
		turnHead := formatVerbatimTurnHeader(idx, m)
		turnBody := strings.TrimRight(m.Text, "\n")
		block := "\n" + turnHead + turnBody + "\n"
		if body.Len()+len(block) <= avail {
			body.WriteString(block)
			included++
			continue
		}
		if included > 0 {
			// Stop cleanly before the next turn so every returned turn stays
			// 100% unclipped verbatim.
			nextOffset = idx
			stoppedByBudget = true
			break
		}
		// Extreme case: a single turn alone exceeds the 8 KB window. Trim
		// strictly on a newline/row boundary so Markdown tables and tool
		// outputs are never sliced mid-row.
		note := fmt.Sprintf("\n[turn T%d trimmed at line boundary to fit 8 KB window — pass offset=%d for next turn]\n", idx, idx+1)
		room := avail - body.Len() - len("\n") - len(turnHead) - len(note)
		trimmed := trimVerbatimAtRowBoundary(turnBody, room)
		body.WriteString("\n" + turnHead + trimmed + note)
		included++
		nextOffset = idx + 1
		singleTurnTruncated = true
		break
	}

	if !matchedAny {
		if f := strings.TrimSpace(filter); f != "" {
			fmt.Fprintf(&body, "\nNo turns matched filter %q from offset %d (%d turns total).\n", search.SafeLine(f), offset, total)
		} else {
			fmt.Fprintf(&body, "\nNo turns from offset %d (%d turns total).\n", offset, total)
		}
		return body.String()
	}

	// Build concise navigation footer inside budget.
	var foot string
	if singleTurnTruncated {
		if nextOffset < total {
			foot = fmt.Sprintf("\n--- next: offset=%d (%d turns remaining) ---\n", nextOffset, total-nextOffset)
		}
	} else if nextOffset < total {
		reason := ""
		if stoppedByBudget {
			reason = " (8 KB window full)"
		}
		foot = fmt.Sprintf("\n--- next: offset=%d (%d turns remaining%s) ---\n", nextOffset, total-nextOffset, reason)
	} else {
		foot = fmt.Sprintf("\n--- end of session (%d turns total) ---\n", total)
	}
	if body.Len()+len(foot) <= budget {
		body.WriteString(foot)
	}
	return body.String()
}

// renderRawContextTurns emits unclipped, headerless scrubbed turn text for
// shell piping (`deja ctx <id> --offset N --raw`). Unlike
// renderVerbatimContextWindowFor it imposes no 8 KB budget and prints no
// session/turn headers or footers; out-of-range offsets and zero filter
// matches return an error so pipes never receive diagnostic prose on stdout.
func renderRawContextTurns(s model.Session, offset, limit int, filter string) (string, error) {
	total := len(s.Messages)
	if total == 0 {
		return "", fmt.Errorf("session %s has no recorded turns", search.SafeLine(s.ID))
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= total {
		return "", fmt.Errorf("turn offset %d is past end of session %s (%d turns total; valid offsets 0-%d)",
			offset, search.SafeLine(s.ID), total, total-1)
	}
	if limit <= 0 {
		limit = 1
	}
	if limit > verbatimContextMaxLimit {
		limit = verbatimContextMaxLimit
	}
	var parts []string
	for idx := offset; idx < total; idx++ {
		m := s.Messages[idx]
		if !matchContextTurnFilter(m, filter) {
			continue
		}
		parts = append(parts, strings.TrimRight(m.Text, "\n"))
		if len(parts) >= limit {
			break
		}
	}
	if len(parts) == 0 {
		if f := strings.TrimSpace(filter); f != "" {
			return "", fmt.Errorf("no turns matched filter %q from offset %d (%d turns total)", search.SafeLine(f), offset, total)
		}
		return "", fmt.Errorf("no turns from offset %d (%d turns total)", offset, total)
	}
	return strings.Join(parts, "\n\n") + "\n", nil
}

func formatVerbatimTurnHeader(idx int, m model.Message) string {
	role := m.Role
	if role == "" {
		role = "turn"
	}
	if !m.Time.IsZero() {
		return fmt.Sprintf("--- [T%d] %s (%s) ---\n", idx, role, m.Time.Local().Format("15:04:05"))
	}
	return fmt.Sprintf("--- [T%d] %s ---\n", idx, role)
}

// trimVerbatimAtRowBoundary trims s to at most limit bytes strictly on a line
// boundary so Markdown tables and multi-line tool outputs are never cut mid-row.
func trimVerbatimAtRowBoundary(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	head := utf8cut.Bytes(s, limit)
	// Find the last complete line ending at or before head.
	if nl := strings.LastIndexByte(head, '\n'); nl >= 0 {
		return head[:nl]
	}
	// Single mega-line with no newlines at all: fall back to a clean space or
	// UTF-8 boundary without splitting a Markdown pipe cell mid-token if possible.
	cut := len(head)
	if pipe := strings.LastIndexByte(head, '|'); pipe > cut/2 {
		return strings.TrimRight(head[:pipe+1], " ")
	}
	if sp := strings.LastIndexByte(head, ' '); sp > cut/2 {
		return head[:sp]
	}
	return head
}

// _ prevents unused-import churn if sources stays referenced via metaVisible.
var _ = sources.HarnessExcluded
