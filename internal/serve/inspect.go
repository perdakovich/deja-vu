package serve

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
)

const (
	maxTurnWireBytes        = 4 << 20   // 4 MiB ceiling on GET /api/turn
	maxDialogueTurnBytes    = 32 << 10  // 32 KiB inline dialogue turn cap on GET /api/session & /api/inspect
	maxWorkTurnBytes        = 16000     // 16 KB inline work/tool turn cap on GET /api/session & /api/inspect
	maxSessionWireTurnBytes = 512 << 10 // 512 KiB total wire text budget on GET /api/session & /api/inspect
	minBudgetTurnPreview    = 2048      // 2 KiB minimum preview when 512 KiB budget is exhausted
	defaultInspectLimit     = 100       // default page size on GET /api/inspect
	maxInspectLimit         = 500       // hard ceiling on GET /api/inspect limit
)

// InspectRequest holds query parameters for Engine.Inspect (GET /api/inspect).
type InspectRequest struct {
	Target  string
	Harness string
	ID      string
	View    string
	Cursor  string
	Limit   int
	Filter  string
	Role    string
	Tool    string
	Fields  string
}

func clampInspectLimit(limit int) int {
	if limit <= 0 {
		return defaultInspectLimit
	}
	return min(limit, maxInspectLimit)
}

// livePolicyGate memoizes live policy evaluation and directory symlink resolution
// across all candidate peers and children evaluated within a single HTTP request.
type livePolicyGate struct {
	pol          policy.Policy
	activation   string
	blockedByKey map[string]bool
	realDirCache map[string]string
}

func newSearchLivePolicyGate() *livePolicyGate {
	return newLivePolicyGate(policy.Load(), policy.ActivationSearch)
}

func newLivePolicyGate(pol policy.Policy, activation string) *livePolicyGate {
	if activation == "" {
		activation = policy.ActivationSearch
	}
	return &livePolicyGate{
		pol:          pol,
		activation:   activation,
		blockedByKey: make(map[string]bool, 16),
		realDirCache: make(map[string]string, 8),
	}
}

func (g *livePolicyGate) blocked(ent *catalogEntry) bool {
	if ent == nil {
		return true
	}
	if g == nil {
		return isEntryBlocked(policy.Load(), ent, policy.ActivationSearch)
	}
	if v, ok := g.blockedByKey[ent.key]; ok {
		return v
	}
	v := isEntryBlockedCached(g.pol, ent, g.activation, g.realDirCache)
	g.blockedByKey[ent.key] = v
	return v
}

func (g *livePolicyGate) blockedWithResolvedPath(ent *catalogEntry, rawPath, resolvedPath string) bool {
	if g.blocked(ent) {
		return true
	}
	pol := policy.Load()
	var dirCache map[string]string
	if g != nil {
		pol = g.pol
		dirCache = g.realDirCache
	}
	return isPathIgnoredCached(pol, rawPath, resolvedPath, ent.meta.Project, dirCache)
}

func isPathIgnoredCached(pol policy.Policy, rawPath, resolvedPath, project string, dirCache map[string]string) bool {
	p := strings.TrimSpace(rawPath)
	if pol.Ignored(p, project) {
		return true
	}
	if p != "" && resolvedPath == "" {
		resolvedPath = resolveSymlinkPathCached(p, dirCache)
	}
	return resolvedPath != "" && resolvedPath != p && pol.Ignored(resolvedPath, project)
}

func resolveSymlinkPathCached(p string, dirCache map[string]string) string {
	if p == "" {
		return ""
	}
	if dirCache == nil {
		if rp, err := filepath.EvalSymlinks(p); err == nil && rp != "" {
			return rp
		}
		return p
	}
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	realDir, ok := dirCache[dir]
	if !ok {
		if rd, err := filepath.EvalSymlinks(dir); err == nil && rd != "" {
			realDir = rd
		} else {
			realDir = dir
		}
		dirCache[dir] = realDir
	}
	cand := filepath.Join(realDir, base)
	if fi, err := os.Lstat(cand); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if rp, err := filepath.EvalSymlinks(cand); err == nil && rp != "" {
			return rp
		}
	}
	return cand
}

func isEntryBlocked(pol policy.Policy, ent *catalogEntry, activation string) bool {
	return isEntryBlockedCached(pol, ent, activation, nil)
}

func isEntryBlockedCached(pol policy.Policy, ent *catalogEntry, activation string, dirCache map[string]string) bool {
	if ent == nil {
		return true
	}
	if sources.HarnessExcluded(ent.meta.Harness) {
		return true
	}
	if !pol.Allows(policy.ActivationSearch, ent.meta.Project) {
		return true
	}
	if activation != "" && activation != policy.ActivationSearch {
		if _, explicit := pol.Activations[activation]; explicit && !pol.Allows(activation, ent.meta.Project) {
			return true
		}
	}
	if isPathIgnoredCached(pol, ent.meta.Path, "", ent.meta.Project, dirCache) {
		return true
	}
	return false
}

func filterAllowedEntries(entries []*catalogEntry, gate *livePolicyGate) []*catalogEntry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]*catalogEntry, 0, len(entries))
	for _, ent := range entries {
		if ent != nil && !gate.blocked(ent) {
			out = append(out, ent)
		}
	}
	return out
}

func countAllowedPeers(peers []*catalogEntry, selfKey string, gate *livePolicyGate) int {
	if len(peers) == 0 {
		return 0
	}
	seen := make(map[string]bool, len(peers))
	for _, p := range peers {
		if p == nil || p.key == selfKey || seen[p.key] || gate.blocked(p) {
			continue
		}
		seen[p.key] = true
	}
	return len(seen)
}

// Turn returns a single unclipped (<= 4 MiB ceiling), redacted turn without
// any "\n… [truncated]" suffix for lossless 1-click copy on GET /api/turn.
func (e *Engine) Turn(harness, id string, turnIndex int) (TurnResponse, bool, error) {
	return e.TurnWithQuery(harness, id, turnIndex, "")
}

// TurnWithQuery is Turn plus optional UTF-16 query highlight spans computed
// directly over the returned unclipped text so UI mark spans never desync.
func (e *Engine) TurnWithQuery(harness, id string, turnIndex int, q string) (TurnResponse, bool, error) {
	if turnIndex < 0 {
		return TurnResponse{}, false, nil
	}
	snap := e.snapshot()
	gs := e.getGlueSnapshot(snap)
	ent := findCatalogEntryWithShort(snap, gs.byShortID, harness, id)
	gate := newLivePolicyGate(policy.Load(), policy.ActivationSearch)
	if ent == nil || gate.blocked(ent) {
		return TurnResponse{}, false, nil
	}
	full, ok, err := e.loadSessionCached(snap.stamp, ent.meta.Harness, ent.meta.ID, ent.meta.Path)
	if err != nil {
		return TurnResponse{}, false, err
	}
	if !ok || turnIndex >= len(full.Messages) {
		return TurnResponse{}, false, nil
	}
	m := full.Messages[turnIndex]
	if m.Role == model.RoleWrote {
		return TurnResponse{}, false, nil
	}
	redacted := safeText(m.Text)
	rawBytes := len(redacted)
	out := clipUTF8Prefix(redacted, maxTurnWireBytes)
	isWork := model.IsWorkRole(m.Role) || isSelfRecallOrEcho(m.Role, m.Text)
	var hl [][2]int
	if strings.TrimSpace(q) != "" {
		pq := ParseQuery(q, e.now(), snap.rules)
		if pq.FreeText != "" {
			hlPhrases := pq.Phrases
			if lit := literalQueryRunes(pq.FreeText); len(lit) > 0 {
				hlPhrases = append(slices.Clone(pq.Phrases), string(lit))
			}
			hl = utf16Highlights(out, pq.Terms, hlPhrases)
		}
	}
	return TurnResponse{
		ID:         safeSessionID(ent.meta.ID),
		Harness:    ent.meta.Harness,
		TurnIndex:  turnIndex,
		Role:       m.Role,
		Text:       out,
		Time:       formatRFC3339(m.Time),
		IsWork:     isWork,
		Truncated:  len(out) < rawBytes,
		RawBytes:   rawBytes,
		Highlights: hl,
	}, true, nil
}

func normalizeInspectView(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "session":
		return "session", true
	case "spine", "dialogue", "chat":
		return "spine", true
	case "state", "digest":
		return "state", true
	case "compactions", "summaries", "milestones":
		return "compactions", true
	case "timeline":
		return "timeline", true
	case "resources":
		return "resources", true
	case "effects":
		return "effects", true
	case "lineage", "trails", "glue", "memex":
		return "lineage", true
	default:
		return "", false
	}
}

func resolveInspectTarget(snap *catalogSnapshot, gs *glueSnapshot, targetRaw, harnessParam, idParam string) (*catalogEntry, bool) {
	t := strings.TrimSpace(targetRaw)
	h := strings.ToLower(strings.TrimSpace(harnessParam))
	id := strings.TrimSpace(idParam)
	if t == "" && id == "" {
		return nil, false
	}
	if t != "" {
		if h != "" {
			return findCatalogEntryWithShort(snap, gs.byShortID, h, t), true
		}
		if lhs, rhs, hasColon := strings.Cut(t, ":"); hasColon && lhs != "" && rhs != "" {
			if ent := findCatalogEntryWithShort(snap, gs.byShortID, lhs, rhs); ent != nil {
				return ent, true
			}
			if ent := findCatalogEntryWithShort(snap, gs.byShortID, "", t); ent != nil {
				return ent, true
			}
			return nil, true
		}
		return findCatalogEntryWithShort(snap, gs.byShortID, "", t), true
	}
	return findCatalogEntryWithShort(snap, gs.byShortID, h, id), true
}

// Inspect projects structured session lenses (session, spine, state, effects,
// resources, lineage/trails, timeline, compactions) from warm memory with
// scrubbed host paths, secret redaction, bounded wire budgets, and O(1) Memex/Glue trails.
func (e *Engine) Inspect(req InspectRequest) (InspectAPIResponse, int, error) {
	view, okView := normalizeInspectView(req.View)
	if !okView {
		return InspectAPIResponse{}, http.StatusBadRequest, errors.New("invalid view parameter")
	}
	snap := e.snapshot()
	gs := e.getGlueSnapshot(snap)
	ent, hasTarget := resolveInspectTarget(snap, gs, req.Target, req.Harness, req.ID)
	if !hasTarget {
		return InspectAPIResponse{}, http.StatusBadRequest, errors.New("missing target parameter")
	}
	gate := newLivePolicyGate(policy.Load(), policy.ActivationInspect)
	if ent == nil || gate.blocked(ent) {
		return InspectAPIResponse{}, http.StatusNotFound, errors.New("session not found")
	}

	full, ok, err := e.loadSessionCached(snap.stamp, ent.meta.Harness, ent.meta.ID, ent.meta.Path)
	if err != nil {
		return InspectAPIResponse{}, http.StatusInternalServerError, errors.New("session read failed")
	}
	var rawMsgs []model.Message
	if ok {
		rawMsgs = full.Messages
	}

	redactedMsgs := make([]model.Message, len(rawMsgs))
	for i, m := range rawMsgs {
		if m.Role == model.RoleWrote {
			redactedMsgs[i] = model.Message{Time: m.Time}
			continue
		}
		isWork := model.IsWorkRole(m.Role) || isSelfRecallOrEcho(m.Role, m.Text)
		perTurnCap := maxDialogueTurnBytes
		if isWork {
			perTurnCap = maxWorkTurnBytes
		}
		rawSafe := safeText(m.Text)
		if m.Role == model.RoleAssistant && len(rawSafe) > perTurnCap {
			if stripped := inspect.StripThinkingNoise(rawSafe); stripped != "" {
				rawSafe = stripped
			}
		}
		redactedMsgs[i] = model.Message{
			Role: m.Role,
			Text: clipMessageBodyForHarness(ent.meta.Harness, rawSafe, perTurnCap),
			Time: m.Time,
		}
	}

	safeID := safeSessionID(ent.meta.ID)
	title := refineTitleFromMessages(ent.title, ent.rawTitle, redactedMsgs)
	sanitized := model.Session{
		ID:         safeID,
		Harness:    ent.meta.Harness,
		Project:    ent.projectSafe,
		Title:      title,
		Started:    ent.meta.Started,
		Updated:    ent.meta.Updated,
		Path:       "", // strictly empty so local host paths never leak
		From:       ent.sharedFrom,
		OrigID:     safeSessionID(ent.meta.OrigID),
		Kind:       safeLine(ent.meta.Kind),
		Parent:     safeSessionID(ent.meta.Parent),
		Agent:      safeLine(ent.meta.Agent),
		Touched:    slices.Clone(ent.touchedSafe),
		Model:      full.Model.Clone(),
		Tokens:     full.Tokens.Clone(),
		ToolCalls:  ent.meta.ToolCalls,
		ToolErrors: ent.meta.ToolErrors,
		Messages:   redactedMsgs,
	}

	opts := inspect.Options{
		View:   view,
		Cursor: strings.TrimSpace(req.Cursor),
		Limit:  clampInspectLimit(req.Limit),
		Filter: strings.TrimSpace(req.Filter),
		Role:   strings.TrimSpace(req.Role),
		Tool:   strings.TrimSpace(req.Tool),
		Fields: strings.TrimSpace(req.Fields),
	}
	targetInfo := inspect.TargetInfo{
		Raw:     ent.meta.Harness + ":" + safeID,
		Harness: ent.meta.Harness,
		ID:      safeID,
		Project: ent.projectSafe,
	}

	var base inspect.Response
	if view == "lineage" {
		lv, next, comp := buildCatalogLineageView(snap, ent, opts, gate)
		base = inspect.Response{
			SchemaVersion: 2,
			Target:        targetInfo,
			View:          "lineage",
			Completeness:  comp,
			SourceCoverage: inspect.SourceCoverage{
				IndexFound:  true,
				LogFile:     "",
				TotalEvents: len(redactedMsgs),
			},
			Cursor:     opts.Cursor,
			NextCursor: next,
			Lineage:    lv,
		}
	} else {
		base = inspect.BuildSessionProjection(sanitized, targetInfo, opts)
	}

	// Hard scrub local filesystem coordinates.
	base.SourceCoverage.LogFile = ""
	if base.Session != nil {
		base.Session.CWD = ""
	}

	if view == "effects" {
		enrichEffectsWithExitCodes(base.Effects, ent.factCmds)
		resProj := inspect.BuildSessionProjection(sanitized, targetInfo, inspect.Options{
			View:   "resources",
			Filter: opts.Filter,
			Role:   opts.Role,
			Tool:   opts.Tool,
			Fields: opts.Fields,
		})
		base.Resources = resProj.Resources
	}

	enforceInspectWireBudget(&base, maxSessionWireTurnBytes)

	out := InspectAPIResponse{
		Response:   base,
		SharedFrom: ent.sharedFrom,
	}
	switch view {
	case "lineage":
		now := e.now()
		related, cites, reused, citedBy := e.buildSessionGlue(snap, gs, ent, rawMsgs, now, gate)
		out.ReusedCount = reused
		out.CitedByCount = citedBy
		out.RelatedEpisodes = related
		out.Glue = related
		out.Citations = cites
	case "session":
		citedBy := countAllowedPeers(gs.citedBy[ent.key], ent.key, gate)
		out.CitedByCount = citedBy
		out.ReusedCount = max(gs.wornCount(ent), citedBy)
	}
	return out, http.StatusOK, nil
}

func enforceInspectWireBudget(resp *inspect.Response, totalBudget int) {
	if resp == nil || totalBudget <= 0 {
		return
	}
	if resp.Session != nil && len(resp.Session.Touched) > 256 {
		resp.Session.Touched = resp.Session.Touched[:256]
	}
	if resp.Spine != nil {
		ptrs := make([]*string, 0, len(resp.Spine.Turns)*2)
		for i := range resp.Spine.Turns {
			ptrs = append(ptrs, &resp.Spine.Turns[i].UserPrompt, &resp.Spine.Turns[i].AssistantAnswer)
		}
		if capStringPtrsToBudget(ptrs, totalBudget) {
			resp.Completeness = inspect.CompletenessTruncated
		}
	}
	if resp.State != nil {
		if len(resp.State.Compactions) > maxInspectLimit {
			resp.State.Compactions = resp.State.Compactions[len(resp.State.Compactions)-maxInspectLimit:]
			resp.Completeness = inspect.CompletenessTruncated
		}
		if len(resp.State.LiveTail) > maxInspectLimit {
			resp.State.LiveTail = resp.State.LiveTail[len(resp.State.LiveTail)-maxInspectLimit:]
			resp.Completeness = inspect.CompletenessTruncated
		}
		ptrs := make([]*string, 0, len(resp.State.Compactions)+len(resp.State.LiveTail)*2)
		for i := range resp.State.Compactions {
			ptrs = append(ptrs, &resp.State.Compactions[i].SummaryText)
		}
		for i := range resp.State.LiveTail {
			ptrs = append(ptrs, &resp.State.LiveTail[i].UserPrompt, &resp.State.LiveTail[i].AssistantAnswer)
		}
		if capStringPtrsToBudget(ptrs, totalBudget) {
			resp.Completeness = inspect.CompletenessTruncated
		}
	}
	if resp.Compactions != nil {
		if len(resp.Compactions.Compactions) > maxInspectLimit {
			resp.Compactions.Compactions = resp.Compactions.Compactions[:maxInspectLimit]
			resp.Completeness = inspect.CompletenessTruncated
		}
		ptrs := make([]*string, 0, len(resp.Compactions.Compactions))
		for i := range resp.Compactions.Compactions {
			ptrs = append(ptrs, &resp.Compactions.Compactions[i].SummaryText)
		}
		if capStringPtrsToBudget(ptrs, totalBudget) {
			resp.Completeness = inspect.CompletenessTruncated
		}
	}
	if resp.Timeline != nil {
		ptrs := make([]*string, 0, len(resp.Timeline.Items))
		for i := range resp.Timeline.Items {
			ptrs = append(ptrs, &resp.Timeline.Items[i].Summary)
		}
		if capStringPtrsToBudget(ptrs, totalBudget) {
			resp.Completeness = inspect.CompletenessTruncated
		}
	}
	if resp.Resources != nil {
		if len(resp.Resources.Commands) > 200 {
			resp.Resources.Commands = resp.Resources.Commands[:200]
		}
		if len(resp.Resources.Files) > 300 {
			resp.Resources.Files = resp.Resources.Files[:300]
		}
		if len(resp.Resources.URLs) > 200 {
			resp.Resources.URLs = resp.Resources.URLs[:200]
		}
		if len(resp.Resources.Tools) > 100 {
			resp.Resources.Tools = resp.Resources.Tools[:100]
		}
		if len(resp.Resources.Errors) > 50 {
			resp.Resources.Errors = resp.Resources.Errors[:50]
		}
	}
	if resp.Effects != nil || resp.Resources != nil {
		var ptrs []*string
		if resp.Effects != nil {
			for i := range resp.Effects.Items {
				ptrs = append(ptrs, &resp.Effects.Items[i].Target, &resp.Effects.Items[i].Details)
			}
		}
		if resp.Resources != nil {
			for i := range resp.Resources.Commands {
				ptrs = append(ptrs, &resp.Resources.Commands[i])
			}
			for i := range resp.Resources.Files {
				ptrs = append(ptrs, &resp.Resources.Files[i])
			}
			for i := range resp.Resources.URLs {
				ptrs = append(ptrs, &resp.Resources.URLs[i])
			}
			for i := range resp.Resources.Errors {
				ptrs = append(ptrs, &resp.Resources.Errors[i].Message)
			}
		}
		if capStringPtrsToBudget(ptrs, totalBudget) {
			resp.Completeness = inspect.CompletenessTruncated
		}
	}
}

func capStringPtrsToBudget(ptrs []*string, budget int) bool {
	if len(ptrs) == 0 || budget <= 0 {
		return false
	}
	total := 0
	nonEmpty := make([]*string, 0, len(ptrs))
	for _, p := range ptrs {
		if p != nil && len(*p) > 0 {
			total += len(*p)
			nonEmpty = append(nonEmpty, p)
		}
	}
	if total <= budget {
		return false
	}
	order := make([]int, len(nonEmpty))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if c := cmp.Compare(len(*nonEmpty[a]), len(*nonEmpty[b])); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	const truncSuffix = "\n… [truncated]"
	remaining := budget
	clippedAny := false
	for k, idx := range order {
		remCount := len(order) - k
		fair := max(96, remaining/max(1, remCount))
		cur := *nonEmpty[idx]
		if len(cur) <= fair {
			remaining -= len(cur)
			continue
		}
		inner := max(64, fair-len(truncSuffix))
		*nonEmpty[idx] = clipUTF8Prefix(cur, inner) + truncSuffix
		remaining -= len(*nonEmpty[idx])
		clippedAny = true
	}
	return clippedAny
}

func enrichEffectsWithExitCodes(eff *inspect.EffectsView, factCmds []index.SessionCommand) {
	if eff == nil || len(eff.Items) == 0 || len(factCmds) == 0 {
		return
	}
	cmdIdx := 0
	for i := range eff.Items {
		it := &eff.Items[i]
		if it.Tool != "bash" {
			continue
		}
		firstLine, _, _ := strings.Cut(it.Details, "\n")
		bare := safeLine(index.BareCommand(strings.TrimPrefix(strings.TrimSpace(firstLine), "$ ")))
		if bare == "" {
			continue
		}
		matchedIdx := -1
		for j := cmdIdx; j < len(factCmds); j++ {
			if factCmds[j].Text == bare {
				matchedIdx = j
				break
			}
		}
		if matchedIdx < 0 {
			for j := range factCmds {
				if factCmds[j].Text == bare {
					matchedIdx = j
					break
				}
			}
		}
		if matchedIdx >= 0 {
			cmdIdx = matchedIdx + 1
			fc := factCmds[matchedIdx]
			if fc.Known {
				exitLabel := "exit " + strconv.Itoa(fc.Exit)
				it.Stage = exitLabel
				if !strings.Contains(it.Details, exitLabel) {
					it.Details = firstLine + "\n" + exitLabel
				}
			}
		}
	}
}

func splitLineageFilterTerms(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	toks := scanQueryTokens(raw)
	terms := make([]string, 0, len(toks))
	for _, tok := range toks {
		v := strings.ToLower(strings.TrimSpace(tok.value))
		if v == "" {
			continue
		}
		if !tok.quoted {
			if k, rest, ok := strings.Cut(v, ":"); ok {
				switch k {
				case "role", "tool", "fields", "field":
					if rest != "" {
						continue
					}
				case "agent", "kind", "id", "project":
					v = strings.TrimSpace(rest)
				}
			}
		}
		if v != "" {
			terms = append(terms, v)
		}
	}
	return terms
}

func childMatchesLineageTerms(ch *catalogEntry, terms []string) bool {
	if len(terms) == 0 {
		return true
	}
	agentLow := strings.ToLower(ch.meta.Agent)
	kindLow := strings.ToLower(ch.meta.Kind)
	idLow := strings.ToLower(ch.meta.ID)
	shortLow := strings.ToLower(ch.shortID)
	for _, term := range terms {
		if !strings.Contains(ch.titleLow, term) &&
			!strings.Contains(agentLow, term) &&
			!strings.Contains(kindLow, term) &&
			!strings.Contains(idLow, term) &&
			!strings.Contains(shortLow, term) &&
			!strings.Contains(ch.projectLow, term) {
			return false
		}
	}
	return true
}

func buildCatalogLineageView(snap *catalogSnapshot, ent *catalogEntry, opts inspect.Options, gate *livePolicyGate) (*inspect.LineageView, string, string) {
	if gate == nil {
		gate = newLivePolicyGate(policy.Load(), policy.ActivationInspect)
	}
	parentID := ""
	if ent.parentKey != "" {
		if p := snap.byKey[ent.parentKey]; p != nil && !gate.blocked(p) {
			parentID = safeSessionID(p.meta.ID)
		}
	}
	terms := splitLineageFilterTerms(opts.Filter)
	children := make([]inspect.ChildSession, 0, len(ent.childEntries))
	for _, ch := range ent.childEntries {
		if ch == nil || gate.blocked(ch) {
			continue
		}
		if !childMatchesLineageTerms(ch, terms) {
			continue
		}
		children = append(children, inspect.ChildSession{
			ID:      safeSessionID(ch.meta.ID),
			Harness: ch.meta.Harness,
			Project: ch.projectSafe,
			Title:   ch.title,
			Updated: ch.meta.Updated,
			Kind:    safeLine(ch.meta.Kind),
			Agent:   safeLine(ch.meta.Agent),
		})
	}
	total := len(children)
	startOff := 0
	if c := strings.TrimSpace(opts.Cursor); c != "" {
		c = strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(c, "seq:"), "offset:"), "offset=")
		if n, err := strconv.Atoi(c); err == nil && n > 0 {
			startOff = n
		}
	}
	if startOff > 0 {
		if startOff >= len(children) {
			children = nil
		} else {
			children = children[startOff:]
		}
	}
	limit := clampInspectLimit(opts.Limit)
	next := ""
	comp := inspect.CompletenessComplete
	if len(children) > limit {
		next = fmt.Sprintf("offset=%d", startOff+limit)
		comp = inspect.CompletenessTruncated
		children = children[:limit]
	}
	return &inspect.LineageView{
		SessionID:     safeSessionID(ent.meta.ID),
		ParentSession: parentID,
		Kind:          safeLine(ent.meta.Kind),
		AgentPreset:   safeLine(ent.meta.Agent),
		TotalChildren: total,
		Children:      children,
	}, next, comp
}
