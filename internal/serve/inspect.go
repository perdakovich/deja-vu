package serve

import (
	"errors"
	"fmt"
	"net/http"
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
	maxDialogueTurnBytes    = 32 << 10  // 32 KiB inline dialogue turn cap on GET /api/session
	maxWorkTurnBytes        = 16000     // 16 KB inline work/tool turn cap on GET /api/session
	maxSessionWireTurnBytes = 512 << 10 // 512 KiB total messages wire budget on GET /api/session
	minBudgetTurnPreview    = 2048      // 2 KiB minimum preview when 512 KiB budget is exhausted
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

func isLivePolicyBlocked(ent *catalogEntry) bool {
	if ent == nil {
		return true
	}
	if sources.HarnessExcluded(ent.meta.Harness) {
		return true
	}
	pol := policy.Load()
	if !pol.Allows(policy.ActivationSearch, ent.meta.Project) {
		return true
	}
	if pol.Ignored(ent.meta.Path, ent.meta.Project) {
		return true
	}
	if p := strings.TrimSpace(ent.meta.Path); p != "" {
		if realPath, err := filepath.EvalSymlinks(p); err == nil && realPath != "" && realPath != p {
			if pol.Ignored(realPath, ent.meta.Project) {
				return true
			}
		}
	}
	return false
}

func isLiveInspectBlocked(ent *catalogEntry) bool {
	if isLivePolicyBlocked(ent) {
		return true
	}
	pol := policy.Load()
	if _, explicit := pol.Activations[policy.ActivationInspect]; explicit {
		if !pol.Allows(policy.ActivationInspect, ent.meta.Project) {
			return true
		}
	}
	return false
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
	if ent == nil || isLivePolicyBlocked(ent) {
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
// scrubbed host paths, secret redaction, and O(1) Memex/Glue trails.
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
	if ent == nil || isLiveInspectBlocked(ent) {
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
		redactedMsgs[i] = model.Message{
			Role: m.Role,
			Text: safeText(m.Text),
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
		Limit:  req.Limit,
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
		lv, next, comp := buildCatalogLineageView(snap, ent, opts)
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
			Fields: opts.Fields,
		})
		base.Resources = resProj.Resources
	}

	out := InspectAPIResponse{
		Response:   base,
		SharedFrom: ent.sharedFrom,
	}
	if view == "lineage" || view == "session" {
		now := e.now()
		related, cites, reused, citedBy := e.buildSessionGlue(snap, gs, ent, rawMsgs, now)
		out.ReusedCount = reused
		out.CitedByCount = citedBy
		if view == "lineage" {
			out.RelatedEpisodes = related
			out.Glue = related
			out.Citations = cites
		}
	}
	return out, http.StatusOK, nil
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

func buildCatalogLineageView(snap *catalogSnapshot, ent *catalogEntry, opts inspect.Options) (*inspect.LineageView, string, string) {
	parentID := ""
	if ent.parentKey != "" {
		if p := snap.byKey[ent.parentKey]; p != nil && !isLiveInspectBlocked(p) {
			parentID = safeSessionID(p.meta.ID)
		}
	}
	filterLow := strings.ToLower(strings.TrimSpace(opts.Filter))
	children := make([]inspect.ChildSession, 0, len(ent.childEntries))
	for _, ch := range ent.childEntries {
		if ch == nil || isLiveInspectBlocked(ch) {
			continue
		}
		if filterLow != "" &&
			!strings.Contains(ch.titleLow, filterLow) &&
			!strings.Contains(strings.ToLower(ch.meta.Agent), filterLow) &&
			!strings.Contains(strings.ToLower(ch.meta.Kind), filterLow) &&
			!strings.Contains(strings.ToLower(ch.meta.ID), filterLow) {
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
	next := ""
	comp := inspect.CompletenessComplete
	if opts.Limit > 0 && len(children) > opts.Limit {
		next = fmt.Sprintf("offset=%d", startOff+opts.Limit)
		comp = inspect.CompletenessTruncated
		children = children[:opts.Limit]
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
