package serve

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/harnesscolor"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
)

const (
	defaultGraphDays     = 90
	maxGraphDays         = 3650
	defaultGraphLanes    = 10
	defaultMacroL0Lanes  = 12
	maxGraphLanes        = 30
	defaultGraphNodes    = 360
	maxGraphNodes        = 800
	graphLaneBinCount    = 24
	unscopedLaneID       = "repo:unscoped"
	maxL2TotalGraphNodes = 250
	maxL2TurnNodes       = 180
	maxL2ForkNodes       = 64
	maxL2WireStringBytes = 16 * 1024
	maxL2JSONWireBytes   = 118 * 1024
	maxSubtrackCount     = 5
)

func normalizeGraphZoom(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "l0", "0", "domains", "macro":
		return "l0"
	case "l2", "2", "turns", "micro":
		return "l2"
	default:
		return "l1"
	}
}

func canTransmuteGraphEntry(ent *catalogEntry) bool {
	return ent != nil && !ent.meta.IsImported() && !ent.isNote
}

// Graph builds semantic-zoom conversational DAG projections for GET /api/graph:
//   - L0 ("l0"): macro 5C boards/domains, 24-bin histograms, cluster pills, and weighted cross-domain bridges
//   - L1 (""|"l1"): causal episode swimlane DAG with 1-turn edit-fork collapse and Sublime-Merge subtracks
//   - L2 ("l2"): micro session turn & compaction DAG with exact turn-anchored fork/subagent branches
func (e *Engine) Graph(req GraphRequest) GraphResponse {
	snap := e.snapshot()
	now := e.now()
	zoom := normalizeGraphZoom(req.Zoom)
	pol := policy.Load()
	searchGate := newLivePolicyGate(pol, policy.ActivationSearch)

	if zoom == "l2" {
		inspectGate := newLivePolicyGate(pol, policy.ActivationInspect)
		return e.buildSessionTurnDAG(snap, req, searchGate, inspectGate)
	}

	days := clampGraphParam(req.Days, defaultGraphDays, maxGraphDays)
	defLanes := defaultGraphLanes
	if zoom == "l0" {
		defLanes = defaultMacroL0Lanes
	}
	maxLanes := clampGraphParam(req.MaxLanes, defLanes, maxGraphLanes)
	maxNodes := clampGraphParam(req.MaxNodes, defaultGraphNodes, maxGraphNodes)

	cutoff := now.AddDate(0, 0, -days)
	pq := ParseQuery(req.Query, now, snap.rules)
	if !pq.SinceTime.IsZero() && pq.SinceTime.After(cutoff) {
		cutoff = pq.SinceTime
	}
	includeSpawned := req.IncludeSpawned || hasExplicitSpawnedFacet(pq.ActiveFacets)
	focusLane := strings.TrimSpace(req.FocusLane)

	var textHits map[string]bool
	if pq.FreeText != "" {
		_, mh := e.lookupTextHits(snap.stamp, pq)
		textHits = make(map[string]bool, len(mh))
		for k := range mh {
			textHits[k] = true
		}
	}

	gs := e.getGlueSnapshot(snap)

	// Filter catalog episodes through cheap in-memory predicates before live policy syscalls.
	rawCandidates := make([]*catalogEntry, 0, len(snap.entries))
	entryLane := make(map[string]string, len(snap.entries))
	for _, ent := range snap.entries {
		if ent == nil {
			continue
		}
		if !includeSpawned && ent.isSpawned {
			continue
		}
		if !ent.meta.Updated.IsZero() && ent.meta.Updated.Before(cutoff) {
			continue
		}
		if !pq.AsOfTime.IsZero() && !ent.meta.Updated.IsZero() && ent.meta.Updated.After(pq.AsOfTime) {
			continue
		}
		if !matchesFacetAndTimeFilters(ent, pq) {
			continue
		}
		if pq.FreeText != "" && !textHits[ent.key] {
			if sc, _ := scoreEntry(ent, nil, pq, now); sc <= 0 {
				continue
			}
		}
		if searchGate.blocked(ent) {
			continue
		}
		laneID := laneIDForEntry(ent, snap)
		if focusLane != "" && zoom == "l1" && !entryMatchesFocusLane(ent, laneID, focusLane, snap) {
			continue
		}
		entryLane[ent.key] = laneID
		rawCandidates = append(rawCandidates, ent)
	}

	if zoom == "l0" {
		return e.buildMacroTopicGraph(snap, gs, rawCandidates, entryLane, cutoff, now, maxLanes, maxNodes, searchGate)
	}

	// Collapse 1-turn prompt-edit abort revisions sharing Opening & Harness into surviving sibling's RevCount.
	candidates, revCountByKey := e.collapsePromptEditRevisions(snap, gs, rawCandidates, includeSpawned || pq.FreeText != "", searchGate)

	laneCandidates := make(map[string][]*catalogEntry)
	for _, ent := range candidates {
		laneID := entryLane[ent.key]
		laneCandidates[laneID] = append(laneCandidates[laneID], ent)
	}

	// Unify duplicate "topic:<slug>" swimlanes into "repo:<slug>" whenever both exist.
	unifyTopicAndRepoLanes(laneCandidates, entryLane)

	laneIDs := rankGraphLaneIDs(laneCandidates, maxLanes)
	allowedLanes := make(map[string]bool, len(laneIDs))
	for _, id := range laneIDs {
		allowedLanes[id] = true
	}

	inLanes := make([]*catalogEntry, 0, len(candidates))
	for _, ent := range candidates {
		if allowedLanes[entryLane[ent.key]] {
			inLanes = append(inLanes, ent)
		}
	}
	if len(inLanes) > maxNodes {
		inLanes = selectGraphNodes(inLanes, laneIDs, entryLane, maxNodes)
	}

	sortEntriesChronological(inLanes)

	spanStart, spanEnd := cutoff, now
	if len(inLanes) > 0 {
		if !inLanes[0].meta.Updated.IsZero() {
			spanStart = inLanes[0].meta.Updated
		}
		if last := inLanes[len(inLanes)-1].meta.Updated; !last.IsZero() {
			spanEnd = last
		}
	}

	nodes := make([]GraphNode, 0, len(inLanes))
	nodeByKey := make(map[string]*catalogEntry, len(inLanes))
	nodeIDByKey := make(map[string]string, len(inLanes))
	nodeIdxByID := make(map[string]int, len(inLanes))
	plottedInLane := make(map[string]int, len(laneIDs))
	for _, ent := range inLanes {
		lane := entryLane[ent.key]
		id := safeSessionID(ent.meta.ID)
		nodeByKey[ent.key] = ent
		nodeIDByKey[ent.key] = id
		plottedInLane[lane]++

		transOp, parentCnt := allowedCausalProvenance(ent, snap, gs, searchGate)
		childCnt := countAllowedEntries(ent.childEntries, searchGate)
		turnCnt := e.cachedTurnCount(snap, ent)

		nodeIdxByID[id] = len(nodes)
		nodes = append(nodes, GraphNode{
			ID:           id,
			ShortID:      ent.shortID,
			Harness:      ent.meta.Harness,
			HarnessColor: ent.harnessColor,
			Lane:         lane,
			Title:        ent.title,
			Updated:      formatRFC3339(ent.meta.Updated),
			Day:          formatDay(ent.meta.Updated),
			Weight:       episodeWeight(ent),
			ChildCount:   childCnt,
			TouchedCount: len(ent.touchedSafe),
			HasEdits:     ent.facetSet["kind:edits"],
			TurnCount:    turnCnt,
			TransmuteOp:  transOp,
			ParentCount:  parentCnt,
			RevCount:     revCountByKey[ent.key],
			CanTransmute: canTransmuteGraphEntry(ent),
		})
	}

	edges := buildGraphEdgesWithGlueAndGate(inLanes, entryLane, nodeByKey, nodeIDByKey, snap, gs, searchGate)

	// Reconcile ParentCount & Subtrack after shared-Opening prefix_fork edges are emitted.
	causalParentsOf := make(map[string]map[string]bool)
	laneForkCount := make(map[string]int, len(laneIDs))
	laneMergeNodes := make(map[string]map[string]bool, len(laneIDs))
	for _, ed := range edges {
		if !ed.Causal {
			continue
		}
		if causalParentsOf[ed.ToID] == nil {
			causalParentsOf[ed.ToID] = make(map[string]bool, 2)
		}
		causalParentsOf[ed.ToID][ed.FromID] = true
		if dstIdx, ok := nodeIdxByID[ed.ToID]; ok {
			dstLane := nodes[dstIdx].Lane
			if ed.Kind == "merge" {
				if laneMergeNodes[dstLane] == nil {
					laneMergeNodes[dstLane] = make(map[string]bool)
				}
				laneMergeNodes[dstLane][ed.ToID] = true
			} else {
				laneForkCount[dstLane]++
			}
		}
	}
	for id, pset := range causalParentsOf {
		if idx, ok := nodeIdxByID[id]; ok && len(pset) > nodes[idx].ParentCount {
			nodes[idx].ParentCount = len(pset)
		}
	}
	for i := range nodes {
		if nodes[i].TransmuteOp == "merge" {
			if laneMergeNodes[nodes[i].Lane] == nil {
				laneMergeNodes[nodes[i].Lane] = make(map[string]bool)
			}
			laneMergeNodes[nodes[i].Lane][nodes[i].ID] = true
		}
	}

	assignLaneSubtracks(nodes, edges)

	lanes := make([]GraphLane, 0, len(laneIDs))
	for _, id := range laneIDs {
		if plottedInLane[id] == 0 {
			continue
		}
		topicSlug := topicSlugForLane(id, snap)
		var domain, board string
		if pt := curatedTopicForLaneOrEntry(id, nil, snap); pt != nil {
			domain = pt.domain
			board = pt.board
			if topicSlug == "" {
				topicSlug = pt.slug
			}
		}
		allInLane := laneCandidates[id]
		lanes = append(lanes, GraphLane{
			ID:         id,
			Label:      id,
			Count:      len(allInLane),
			TopicSlug:  topicSlug,
			Domain:     domain,
			Board:      board,
			ForkCount:  laneForkCount[id],
			MergeCount: len(laneMergeNodes[id]),
			Bins:       computeLaneBins(allInLane, spanStart, spanEnd),
		})
	}

	breadcrumbs := []GraphBreadcrumb{
		{Zoom: "l0", Label: "Domains"},
		{Zoom: "l1", Label: "Episodes"},
	}
	if focusLane != "" {
		breadcrumbs[1] = GraphBreadcrumb{
			Zoom:      "l1",
			Label:     cleanFocusLaneLabel(focusLane),
			FocusLane: focusLane,
		}
	}

	return GraphResponse{
		Zoom:        "l1",
		FocusLane:   focusLane,
		Breadcrumbs: breadcrumbs,
		DateStart:   formatDay(spanStart),
		DateEnd:     formatDay(spanEnd),
		Lanes:       lanes,
		Nodes:       nodes,
		Edges:       edges,
	}
}

func countAllowedEntries(entries []*catalogEntry, gate *livePolicyGate) int {
	n := 0
	for _, ent := range entries {
		if ent != nil && !gate.blocked(ent) {
			n++
		}
	}
	return n
}

func allowedCausalProvenance(ent *catalogEntry, snap *catalogSnapshot, gs *glueSnapshot, gate *livePolicyGate) (op string, parentCount int) {
	if ent == nil {
		return "", 0
	}
	parents := make(map[string]bool, 2)
	if ent.parentKey != "" && ent.parentKey != ent.key && snap != nil {
		if p := snap.byKey[ent.parentKey]; p != nil && !gate.blocked(p) {
			parents[p.key] = true
		}
	}
	var allowedTransmute []causalTransmuteEdge
	if gs != nil {
		for _, ce := range gs.transmuteIn[ent.key] {
			if ce.from != nil && ce.from.key != ent.key && !gate.blocked(ce.from) {
				parents[ce.from.key] = true
				allowedTransmute = append(allowedTransmute, ce)
			}
		}
	}
	if len(allowedTransmute) > 1 {
		op = "merge"
	} else if len(allowedTransmute) == 1 {
		single := allowedTransmute[0]
		if single.op == "merge" {
			// A second merge parent was policy-withheld or pruned -> never leak merge existence!
			if single.fromTurn > 0 {
				op = "fork"
			} else {
				op = "handoff"
			}
		} else {
			op = single.op
		}
	}
	return op, len(parents)
}

func (e *Engine) cachedTurnCount(snap *catalogSnapshot, ent *catalogEntry) int {
	if ent == nil {
		return 0
	}
	if e != nil && snap != nil {
		verKey := entryVersionKey(ent)
		snipPrefix := verKey + "\x00"
		fullKey := "full\x00" + verKey
		e.cacheMu.Lock()
		for i := range e.snippetCache {
			if strings.HasPrefix(e.snippetCache[i].key, snipPrefix) && e.snippetCache[i].val.totalTurns > 0 {
				n := e.snippetCache[i].val.totalTurns
				e.cacheMu.Unlock()
				return n
			}
		}
		for i := range e.sessionCache {
			if e.sessionCache[i].key == fullKey && e.sessionCache[i].ok {
				cnt := 0
				for _, m := range e.sessionCache[i].session.Messages {
					if m.Role == model.RoleUser {
						cnt++
					}
				}
				if cnt > 0 {
					e.cacheMu.Unlock()
					return cnt
				}
			}
		}
		e.cacheMu.Unlock()
	}
	if ent.meta.Counted > 0 {
		return ent.meta.Counted
	}
	return 0
}

func (e *Engine) collapsePromptEditRevisions(
	snap *catalogSnapshot,
	gs *glueSnapshot,
	raw []*catalogEntry,
	disableCollapse bool,
	gate *livePolicyGate,
) ([]*catalogEntry, map[string]int) {
	revCount := make(map[string]int)
	if disableCollapse || len(raw) < 2 {
		return raw, revCount
	}

	hasChild := make(map[string]bool)
	for _, ent := range raw {
		if ent.parentKey != "" {
			hasChild[ent.parentKey] = true
		}
		if countAllowedEntries(ent.childEntries, gate) > 0 {
			hasChild[ent.key] = true
		}
		if gs != nil {
			for _, fc := range gs.forkChildren[ent.key] {
				if fc != nil && !gate.blocked(fc) {
					hasChild[ent.key] = true
					break
				}
			}
			for _, ce := range gs.transmuteOut[ent.key] {
				if ce.to != nil && !gate.blocked(ce.to) {
					hasChild[ent.key] = true
					break
				}
			}
		}
	}

	type openKey struct {
		harness string
		opening uint64
	}
	groups := make(map[openKey][]*catalogEntry)
	for _, ent := range raw {
		if ent.meta.Opening != 0 {
			k := openKey{harness: ent.meta.Harness, opening: ent.meta.Opening}
			groups[k] = append(groups[k], ent)
		}
	}
	if len(groups) == 0 {
		return raw, revCount
	}

	collapsed := make(map[string]bool)
	for _, grp := range groups {
		if len(grp) < 2 {
			continue
		}
		sortEntriesChronological(grp)
		for i := 0; i < len(grp)-1; i++ {
			prev := grp[i]
			next := grp[i+1]
			if hasChild[prev.key] {
				continue
			}
			if e.isPromptEditRevision(snap, prev, next) {
				collapsed[prev.key] = true
				revCount[next.key] += 1 + revCount[prev.key]
			}
		}
	}
	if len(collapsed) == 0 {
		return raw, revCount
	}
	kept := make([]*catalogEntry, 0, len(raw)-len(collapsed))
	for _, ent := range raw {
		if !collapsed[ent.key] {
			kept = append(kept, ent)
		}
	}
	return kept, revCount
}

func (e *Engine) isPromptEditRevision(snap *catalogSnapshot, prev, next *catalogEntry) bool {
	if prev == nil || next == nil {
		return false
	}
	if next.meta.Words > 0 && prev.meta.Words > next.meta.Words {
		return false
	}
	if prev.meta.Words > 0 && prev.meta.Words < 120 &&
		!prev.meta.Updated.IsZero() && !next.meta.Updated.IsZero() {
		if gap := next.meta.Updated.Sub(prev.meta.Updated); gap >= 0 && gap <= 15*time.Minute {
			return true
		}
	}
	if !prev.facetSet["kind:edits"] && !prev.meta.RanCommand && prev.meta.Counted > 0 && prev.meta.Counted <= 2 {
		return true
	}
	if e != nil && snap != nil && prev.meta.Path != "" && (prev.meta.Counted <= 6 || prev.meta.Words < 400) {
		if full, ok, err := e.loadSessionCached(snap.stamp, prev.meta.Harness, prev.meta.ID, prev.meta.Path); err == nil && ok {
			if sp := inspect.BuildSpine(full); sp != nil && len(sp.Turns) <= 1 {
				return true
			}
		}
	}
	return false
}

func unifyTopicAndRepoLanes(laneCandidates map[string][]*catalogEntry, entryLane map[string]string) {
	for id, ents := range laneCandidates {
		slug, ok := strings.CutPrefix(id, "topic:")
		if !ok || slug == "" {
			continue
		}
		repoLane := "repo:" + slug
		if len(laneCandidates[repoLane]) > 0 {
			laneCandidates[repoLane] = append(laneCandidates[repoLane], ents...)
			for _, ent := range ents {
				entryLane[ent.key] = repoLane
			}
			delete(laneCandidates, id)
		}
	}
}

func rankGraphLaneIDs(laneCandidates map[string][]*catalogEntry, maxLanes int) []string {
	laneIDs := make([]string, 0, len(laneCandidates))
	for id, ents := range laneCandidates {
		if len(ents) > 0 {
			laneIDs = append(laneIDs, id)
		}
	}
	slices.SortFunc(laneIDs, func(a, b string) int {
		if (a == unscopedLaneID) != (b == unscopedLaneID) {
			if a == unscopedLaneID {
				return 1
			}
			return -1
		}
		if c := cmp.Compare(len(laneCandidates[b]), len(laneCandidates[a])); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	if len(laneIDs) > maxLanes {
		laneIDs = laneIDs[:maxLanes]
	}
	return laneIDs
}

func sortEntriesChronological(entries []*catalogEntry) {
	slices.SortFunc(entries, func(a, b *catalogEntry) int {
		if !a.meta.Updated.Equal(b.meta.Updated) {
			if a.meta.Updated.Before(b.meta.Updated) {
				return -1
			}
			return 1
		}
		if !a.meta.Started.Equal(b.meta.Started) {
			if a.meta.Started.Before(b.meta.Started) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.key, b.key)
	})
}

func curatedTopicForLaneOrEntry(laneID string, ent *catalogEntry, snap *catalogSnapshot) *parsedTopic {
	if snap == nil || len(snap.topics) == 0 {
		return nil
	}
	if repo, ok := strings.CutPrefix(laneID, "repo:"); ok && repo != "" && repo != "unscoped" {
		if t := snap.findTopicByToken(repo); t != nil {
			return t
		}
		for i := range snap.topics {
			if slices.Contains(snap.topics[i].c4Repos, repo) {
				return &snap.topics[i]
			}
		}
	}
	if slug, ok := strings.CutPrefix(laneID, "topic:"); ok && slug != "" {
		for i := range snap.topics {
			if snap.topics[i].slug == slug {
				return &snap.topics[i]
			}
		}
		if t := snap.findTopicByToken(slug); t != nil {
			return t
		}
	}
	if ent != nil {
		for i := range snap.topics {
			if entryMatchesTopic(ent, snap.topics[i]) {
				return &snap.topics[i]
			}
		}
	}
	return nil
}

func macroDomainLaneForEntry(ent *catalogEntry, baseLane string, snap *catalogSnapshot) (macroID, label, board, domain, topicSlug string) {
	if pt := curatedTopicForLaneOrEntry(baseLane, ent, snap); pt != nil {
		topicSlug = pt.slug
		domain = pt.domain
		board = pt.board
		if pt.board != "" {
			return "domain:" + pt.board, pt.board, board, domain, topicSlug
		}
		if pt.domain != "" {
			domSlug := cleanSlug(pt.domain)
			if domSlug == "" {
				domSlug = pt.slug
			}
			return "domain:" + domSlug, pt.domain, board, domain, topicSlug
		}
		return "topic:" + pt.slug, "#" + pt.slug, board, domain, topicSlug
	}
	return baseLane, baseLane, "", "", topicSlugForLane(baseLane, snap)
}

func cleanFocusLaneLabel(focusLane string) string {
	s := strings.TrimSpace(focusLane)
	if ns, val, ok := strings.Cut(s, ":"); ok && ns != "" && val != "" {
		switch ns {
		case "domain", "board":
			return val
		case "topic":
			if strings.HasPrefix(val, "#") {
				return val
			}
			return "#" + val
		case "repo":
			return val
		}
	}
	return s
}

func entryMatchesFocusLane(ent *catalogEntry, baseLane, focusLane string, snap *catalogSnapshot) bool {
	fl := strings.TrimSpace(focusLane)
	if fl == "" {
		return true
	}
	fl = strings.TrimPrefix(fl, "cluster:")
	if strings.EqualFold(baseLane, fl) {
		return true
	}
	macroID, _, board, domain, topicSlug := macroDomainLaneForEntry(ent, baseLane, snap)
	if strings.EqualFold(macroID, fl) {
		return true
	}
	ns, val, hasColon := strings.Cut(fl, ":")
	if !hasColon {
		return strings.EqualFold(ent.primaryRepo, fl) || strings.EqualFold(topicSlug, fl)
	}
	switch strings.ToLower(ns) {
	case "repo":
		return strings.EqualFold(baseLane, "repo:"+val) || ent.facetSet["repo:"+strings.ToLower(val)] || strings.EqualFold(baseLane, "topic:"+val)
	case "topic":
		cleanVal := strings.TrimPrefix(strings.ToLower(val), "#")
		return strings.EqualFold(topicSlug, cleanVal) || strings.EqualFold(baseLane, "topic:"+cleanVal) || ent.facetSet["topic:"+cleanVal] || strings.EqualFold(baseLane, "repo:"+cleanVal)
	case "domain", "board":
		if strings.HasPrefix(val, "#") {
			return strings.EqualFold(board, val)
		}
		return strings.EqualFold(cleanSlug(domain), cleanSlug(val)) || strings.EqualFold(strings.TrimPrefix(board, "#"), val) || strings.EqualFold(topicSlug, val)
	default:
		return false
	}
}

func (e *Engine) buildMacroTopicGraph(
	snap *catalogSnapshot,
	gs *glueSnapshot,
	candidates []*catalogEntry,
	entryLane map[string]string,
	cutoff, now time.Time,
	maxLanes, maxNodes int,
	gate *livePolicyGate,
) GraphResponse {
	// Unify repo/topic base lanes first so sub-clusters never split a repo in two.
	baseGroups := make(map[string][]*catalogEntry)
	for _, ent := range candidates {
		l := entryLane[ent.key]
		baseGroups[l] = append(baseGroups[l], ent)
	}
	unifyTopicAndRepoLanes(baseGroups, entryLane)

	type macroMeta struct {
		label     string
		board     string
		domain    string
		topicSlug string
	}
	macroCandidates := make(map[string][]*catalogEntry)
	macroInfo := make(map[string]macroMeta)
	entryMacro := make(map[string]string, len(candidates))

	for _, ent := range candidates {
		base := entryLane[ent.key]
		mID, lbl, board, dom, tSlug := macroDomainLaneForEntry(ent, base, snap)
		entryMacro[ent.key] = mID
		macroCandidates[mID] = append(macroCandidates[mID], ent)
		if _, exists := macroInfo[mID]; !exists {
			macroInfo[mID] = macroMeta{label: lbl, board: board, domain: dom, topicSlug: tSlug}
		}
	}

	macroIDs := rankGraphLaneIDs(macroCandidates, maxLanes)
	allowedMacro := make(map[string]bool, len(macroIDs))
	for _, id := range macroIDs {
		allowedMacro[id] = true
	}

	kept := make([]*catalogEntry, 0, len(candidates))
	for _, ent := range candidates {
		if allowedMacro[entryMacro[ent.key]] {
			kept = append(kept, ent)
		}
	}
	sortEntriesChronological(kept)

	spanStart, spanEnd := cutoff, now
	if len(kept) > 0 {
		if !kept[0].meta.Updated.IsZero() {
			spanStart = kept[0].meta.Updated
		}
		if last := kept[len(kept)-1].meta.Updated; !last.IsZero() {
			spanEnd = last
		}
	}

	// Build sub-clusters per (macroLane, baseLane) so each repo/topic inside a domain/board
	// renders as a clickable constellation pill drilling directly into L1.
	type clusterBucket struct {
		id       string
		macroID  string
		baseLane string
		entries  []*catalogEntry
	}
	var clusters []*clusterBucket
	clusterByKey := make(map[string]*clusterBucket)
	entryClusterID := make(map[string]string, len(kept))

	for _, ent := range kept {
		mID := entryMacro[ent.key]
		bLane := entryLane[ent.key]
		ck := mID + "\x00" + bLane
		cb := clusterByKey[ck]
		if cb == nil {
			cid := "cluster:" + bLane
			if bLane == unscopedLaneID {
				cid = "cluster:" + mID
			}
			// Ensure unique cluster ID if two macro lanes ever reference same fallback.
			for _, existing := range clusters {
				if existing.id == cid {
					cid = "cluster:" + mID + "/" + bLane
					break
				}
			}
			cb = &clusterBucket{
				id:       cid,
				macroID:  mID,
				baseLane: bLane,
			}
			clusterByKey[ck] = cb
			clusters = append(clusters, cb)
		}
		cb.entries = append(cb.entries, ent)
		entryClusterID[ent.key] = cb.id
	}

	if len(clusters) > maxNodes {
		slices.SortFunc(clusters, func(a, b *clusterBucket) int {
			return cmp.Compare(len(b.entries), len(a.entries))
		})
		clusters = clusters[:maxNodes]
	}

	activeClusterID := make(map[string]bool, len(clusters))
	nodes := make([]GraphNode, 0, len(clusters))
	plottedInMacro := make(map[string]int, len(macroIDs))
	macroForks := make(map[string]int, len(macroIDs))
	macroMerges := make(map[string]int, len(macroIDs))

	for _, cb := range clusters {
		if len(cb.entries) == 0 {
			continue
		}
		activeClusterID[cb.id] = true
		plottedInMacro[cb.macroID]++

		latest := cb.entries[len(cb.entries)-1].meta.Updated
		harnessCounts := make(map[string]int, 4)
		topHarness := cb.entries[len(cb.entries)-1].meta.Harness
		topHarnessColor := cb.entries[len(cb.entries)-1].harnessColor
		touchedSet := make(map[string]bool, 16)
		hasEdits := false
		weightSum := 0
		forkCnt := 0
		mergeCnt := 0

		for _, ent := range cb.entries {
			harnessCounts[ent.meta.Harness]++
			if harnessCounts[ent.meta.Harness] > harnessCounts[topHarness] {
				topHarness = ent.meta.Harness
				topHarnessColor = ent.harnessColor
			}
			for _, tf := range ent.touchedSafe {
				touchedSet[tf] = true
			}
			if ent.facetSet["kind:edits"] {
				hasEdits = true
			}
			weightSum += episodeWeight(ent)
			op, pCnt := allowedCausalProvenance(ent, snap, gs, gate)
			if op == "merge" || pCnt > 1 {
				mergeCnt++
			} else if op == "fork" || op == "handoff" || pCnt == 1 {
				forkCnt++
			}
		}
		macroForks[cb.macroID] += forkCnt
		macroMerges[cb.macroID] += mergeCnt

		drillTarget := cb.baseLane
		if cb.baseLane == unscopedLaneID && cb.macroID != unscopedLaneID {
			drillTarget = cb.macroID
		}
		cleanName := cleanFocusLaneLabel(drillTarget)
		weight := min(100, max(4, len(cb.entries)*8+weightSum/max(1, len(cb.entries))/2))
		nodes = append(nodes, GraphNode{
			ID:           cb.id,
			ShortID:      drillTarget,
			Harness:      topHarness,
			HarnessColor: topHarnessColor,
			Lane:         cb.macroID,
			Title:        fmt.Sprintf("%s · %d sessions", cleanName, len(cb.entries)),
			Updated:      formatRFC3339(latest),
			Day:          formatDay(latest),
			Weight:       weight,
			ChildCount:   len(cb.entries),
			TouchedCount: len(touchedSet),
			HasEdits:     hasEdits,
			ParentCount:  forkCnt + mergeCnt,
		})
	}

	// Aggregate episode-level edges across distinct clusters into weighted domain bridges.
	epNodeByKey := make(map[string]*catalogEntry, len(kept))
	epIDByKey := make(map[string]string, len(kept))
	keyByEpID := make(map[string]string, len(kept))
	for _, ent := range kept {
		if activeClusterID[entryClusterID[ent.key]] {
			id := safeSessionID(ent.meta.ID)
			epNodeByKey[ent.key] = ent
			epIDByKey[ent.key] = id
			keyByEpID[id] = ent.key
		}
	}
	rawEdges := buildGraphEdgesWithGlueAndGate(kept, entryLane, epNodeByKey, epIDByKey, snap, gs, gate)

	type bridgeAgg struct {
		fromID string
		toID   string
		kind   string
		causal bool
		weight int
	}
	edgePriority := func(kind string) int {
		switch kind {
		case "merge":
			return 6
		case "foster":
			return 5
		case "lineage":
			return 4
		case "citation":
			return 3
		case "glue":
			return 2
		default:
			return 1
		}
	}
	bridges := make(map[string]*bridgeAgg)
	var bridgeOrder []string
	for _, ed := range rawEdges {
		cFrom := entryClusterID[keyByEpID[ed.FromID]]
		cTo := entryClusterID[keyByEpID[ed.ToID]]
		if cFrom == "" || cTo == "" || cFrom == cTo {
			continue
		}
		bk := cFrom + "\x00" + cTo
		agg := bridges[bk]
		if agg == nil {
			agg = &bridgeAgg{fromID: cFrom, toID: cTo, kind: ed.Kind, causal: ed.Causal}
			bridges[bk] = agg
			bridgeOrder = append(bridgeOrder, bk)
		}
		agg.weight++
		if ed.Causal {
			agg.causal = true
		}
		if edgePriority(ed.Kind) > edgePriority(agg.kind) {
			agg.kind = ed.Kind
		}
	}

	edges := make([]GraphEdge, 0, len(bridgeOrder))
	for _, bk := range bridgeOrder {
		agg := bridges[bk]
		edges = append(edges, GraphEdge{
			FromID: agg.fromID,
			ToID:   agg.toID,
			Kind:   agg.kind,
			Causal: agg.causal,
			Weight: agg.weight,
		})
	}

	lanes := make([]GraphLane, 0, len(macroIDs))
	for _, mID := range macroIDs {
		if plottedInMacro[mID] == 0 {
			continue
		}
		info := macroInfo[mID]
		ents := macroCandidates[mID]
		lanes = append(lanes, GraphLane{
			ID:         mID,
			Label:      info.label,
			Count:      len(ents),
			TopicSlug:  info.topicSlug,
			Domain:     info.domain,
			Board:      info.board,
			ForkCount:  macroForks[mID],
			MergeCount: macroMerges[mID],
			Bins:       computeLaneBins(ents, spanStart, spanEnd),
		})
	}

	return GraphResponse{
		Zoom:        "l0",
		Breadcrumbs: []GraphBreadcrumb{{Zoom: "l0", Label: "Domains"}},
		DateStart:   formatDay(spanStart),
		DateEnd:     formatDay(spanEnd),
		Lanes:       lanes,
		Nodes:       nodes,
		Edges:       edges,
	}
}

func (e *Engine) buildSessionTurnDAG(
	snap *catalogSnapshot,
	req GraphRequest,
	searchGate, inspectGate *livePolicyGate,
) GraphResponse {
	empty := GraphResponse{
		Zoom:  "l2",
		Lanes: []GraphLane{},
		Nodes: []GraphNode{},
		Edges: []GraphEdge{},
	}
	focusID := strings.TrimSpace(req.FocusID)
	if focusID == "" || snap == nil {
		return empty
	}
	gs := e.getGlueSnapshot(snap)
	ent, hasTarget := resolveInspectTarget(snap, gs, focusID, req.FocusHarness, focusID)
	if !hasTarget || ent == nil || searchGate.blocked(ent) || inspectGate.blocked(ent) {
		return empty
	}

	isL2Blocked := func(cand *catalogEntry) bool {
		return cand == nil || searchGate.blocked(cand) || inspectGate.blocked(cand)
	}

	var rawMsgs []model.Message
	if full, ok, err := e.loadSessionCached(snap.stamp, ent.meta.Harness, ent.meta.ID, ent.meta.Path); err == nil && ok {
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
			Text: sanitizeL2MessageText(m.Text),
			Time: m.Time,
		}
	}

	safeID := safeSessionID(ent.meta.ID)
	focusTitle := sanitizeL2Title(ent.rawTitle)
	if focusTitle == "" {
		focusTitle = sanitizeL2Title(ent.title)
	}
	if focusTitle == "" {
		focusTitle = ent.shortID
	}

	sanitized := model.Session{
		ID:       safeID,
		Harness:  ent.meta.Harness,
		Project:  ent.projectSafe,
		Title:    focusTitle,
		Started:  ent.meta.Started,
		Updated:  ent.meta.Updated,
		Messages: redactedMsgs,
	}

	spine := inspect.BuildSpine(sanitized)
	state := inspect.BuildState(sanitized)
	var spineTurns []inspect.SpineTurn
	if spine != nil {
		spineTurns = spine.Turns
	}
	var compactions []inspect.CompactionEntry
	if state != nil {
		compactions = state.Compactions
	}

	totalTurns := len(spineTurns)
	compactionCount := len(compactions)

	// Map policy-allowed fork/transmute/subagent children (allowed by BOTH search and inspect) to exact 1-based spine turn T_k.
	forksByTurn := make(map[int][]GraphTurnChild)
	seenForkAtTurn := make(map[string]bool)
	seenAnyForkChild := make(map[string]bool)
	attachFork := func(turnNum int, ch *catalogEntry, kind string, allowMultiTurn bool) {
		if ch == nil || ch.key == ent.key || isL2Blocked(ch) {
			return
		}
		if !allowMultiTurn && seenAnyForkChild[ch.key] {
			return
		}
		if turnNum < 1 {
			turnNum = max(1, totalTurns)
		} else if totalTurns > 0 && turnNum > totalTurns {
			turnNum = totalTurns
		}
		turnKey := ch.key + "@" + strconv.Itoa(turnNum)
		if seenForkAtTurn[turnKey] {
			return
		}
		seenForkAtTurn[turnKey] = true
		seenAnyForkChild[ch.key] = true
		childTitle := sanitizeL2Title(ch.rawTitle)
		if childTitle == "" {
			childTitle = sanitizeL2Title(ch.title)
		}
		forksByTurn[turnNum] = append(forksByTurn[turnNum], GraphTurnChild{
			ID:      safeSessionID(ch.meta.ID),
			ShortID: ch.shortID,
			Harness: ch.meta.Harness,
			Title:   clipUTF8GraphPreview(childTitle, 110),
			Kind:    kind,
		})
	}

	matchTurnForChild := func(ch *catalogEntry) int {
		if totalTurns == 0 {
			return 1
		}
		// 1. Exact ID / shortID mention inside turn message span (e.g. invoke_subagent result).
		for idx, st := range spineTurns {
			endSeq := len(redactedMsgs)
			if idx+1 < len(spineTurns) {
				endSeq = spineTurns[idx+1].UserSeq
			}
			for seq := max(0, st.UserSeq); seq < min(endSeq, len(redactedMsgs)); seq++ {
				txt := redactedMsgs[seq].Text
				if txt == "" {
					continue
				}
				if (len(ch.meta.ID) >= 6 && strings.Contains(txt, ch.meta.ID)) ||
					(len(ch.shortID) >= 6 && strings.Contains(txt, ch.shortID)) {
					return st.Turn
				}
			}
		}
		// 2. Timestamp window [turnStart_k, nextTurnStart).
		chTime := ch.meta.Started
		if chTime.IsZero() {
			chTime = ch.meta.Updated
		}
		if !chTime.IsZero() {
			bestTurn := 0
			for _, st := range spineTurns {
				if st.Time != nil && !st.Time.IsZero() && !st.Time.After(chTime) {
					bestTurn = st.Turn
				}
			}
			if bestTurn > 0 {
				return bestTurn
			}
		}
		return totalTurns
	}

	if gs != nil {
		for _, ce := range gs.transmuteOut[ent.key] {
			if isL2Blocked(ce.to) {
				continue
			}
			turnAnchor := ce.fromTurn
			if turnAnchor <= 0 {
				turnAnchor = matchTurnForChild(ce.to)
			}
			kind := "transmute"
			allowedCoParents := 0
			for _, inEdge := range gs.transmuteIn[ce.to.key] {
				if !isL2Blocked(inEdge.from) {
					allowedCoParents++
				}
			}
			if allowedCoParents > 1 {
				kind = "merge"
			} else if ce.op == "fork" && ce.to.meta.Harness == ent.meta.Harness {
				kind = "fork"
			}
			attachFork(turnAnchor, ce.to, kind, true)
		}
		for _, fc := range gs.forkChildren[ent.key] {
			attachFork(matchTurnForChild(fc), fc, "fork", false)
		}
	}
	for _, ch := range ent.childEntries {
		kind := "subagent"
		if !ch.isSpawned {
			kind = "fork"
		}
		attachFork(matchTurnForChild(ch), ch, kind, false)
	}

	pol := searchGate.pol
	dirCache := searchGate.realDirCache

	items := make([]rawL2SeqItem, 0, totalTurns+compactionCount)
	for i, c := range compactions {
		items = append(items, rawL2SeqItem{
			seq: c.Seq,
			node: GraphTurnNode{
				Turn:    0,
				NodeID:  fmt.Sprintf("c:%d", i+1),
				Kind:    "compaction",
				Time:    formatRFC3339(c.Time),
				Summary: clipCleanGraphPreview(c.SummaryText, 220),
			},
		})
	}
	for idx, st := range spineTurns {
		endSeq := len(rawMsgs)
		if idx+1 < len(spineTurns) {
			endSeq = spineTurns[idx+1].UserSeq
		}
		hasEdits, hadError, editedFiles := summarizeTurnSpanEffects(ent, pol, dirCache, rawMsgs, redactedMsgs, max(0, st.UserSeq), min(endSeq, len(rawMsgs)))
		if totalTurns == 1 && !hasEdits && ent.facetSet["kind:edits"] {
			for _, tf := range ent.touchedSafe {
				if len(editedFiles) >= 4 {
					break
				}
				if !pol.IgnoredCached(tf, "", ent.meta.Project, dirCache) {
					editedFiles = append(editedFiles, clipUTF8GraphPreview(tf, 96))
					hasEdits = true
				}
			}
		}
		var ts string
		if st.Time != nil && !st.Time.IsZero() {
			ts = formatRFC3339(*st.Time)
		}
		items = append(items, rawL2SeqItem{
			seq: st.UserSeq,
			node: GraphTurnNode{
				Turn:        st.Turn,
				UserSeq:     st.UserSeq,
				NodeID:      fmt.Sprintf("t:%d", st.Turn),
				Kind:        "turn",
				Time:        ts,
				UserText:    clipCleanGraphPreview(st.UserPrompt, 180),
				AssistText:  clipCleanGraphPreview(st.AssistantAnswer, 220),
				ToolCalls:   st.ToolCallCount,
				HasEdits:    hasEdits,
				HadError:    hadError,
				EditedFiles: editedFiles,
				Forks:       forksByTurn[st.Turn],
			},
		})
	}

	// If session had zero parsed turns/compactions but had attached forks, emit synthetic T1 anchor.
	if len(items) == 0 && len(forksByTurn[1]) > 0 {
		items = append(items, rawL2SeqItem{
			seq: 0,
			node: GraphTurnNode{
				Turn:     1,
				NodeID:   "t:1",
				Kind:     "turn",
				Time:     formatRFC3339(ent.meta.Updated),
				UserText: clipCleanGraphPreview(focusTitle, 180),
				Forks:    forksByTurn[1],
			},
		})
		totalTurns = 1
	}

	slices.SortStableFunc(items, func(a, b rawL2SeqItem) int {
		return cmp.Compare(a.seq, b.seq)
	})

	turns := boundL2TurnNodes(items)

	laneID := strings.TrimSpace(req.FocusLane)
	if laneID == "" {
		laneID = laneIDForEntry(ent, snap)
	}
	canTransmute := canTransmuteGraphEntry(ent)

	nodes, edges, emittedForkCount := buildL2MirrorDAG(ent, laneID, canTransmute, turns)

	lanes := []GraphLane{}
	if len(turns) > 0 {
		lanes = append(lanes, GraphLane{
			ID:        laneID,
			Label:     focusTitle,
			Count:     totalTurns,
			TopicSlug: topicSlugForLane(laneID, snap),
			ForkCount: emittedForkCount,
			Bins:      make([]int, graphLaneBinCount),
		})
	}

	startDay := formatDay(ent.meta.Started)
	endDay := formatDay(ent.meta.Updated)
	if startDay == "" {
		startDay = endDay
	}

	resp := GraphResponse{
		Zoom:         "l2",
		FocusLane:    laneID,
		FocusHarness: ent.meta.Harness,
		FocusID:      safeID,
		FocusShortID: ent.shortID,
		FocusTitle:   focusTitle,
		FocusProject: ent.projectSafe,
		CanTransmute: canTransmute,
		Breadcrumbs: []GraphBreadcrumb{
			{Zoom: "l0", Label: "Domains"},
			{Zoom: "l1", Label: cleanFocusLaneLabel(laneID), FocusLane: laneID},
			{Zoom: "l2", Label: ent.shortID, FocusLane: laneID, FocusHarness: ent.meta.Harness, FocusID: safeID},
		},
		DateStart:       startDay,
		DateEnd:         endDay,
		Lanes:           lanes,
		Nodes:           nodes,
		Edges:           edges,
		Turns:           turns,
		TotalTurns:      totalTurns,
		CompactionCount: compactionCount,
	}
	enforceL2JSONWireCap(&resp, ent, laneID, canTransmute)
	return resp
}

func sanitizeL2MessageText(raw string) string {
	if raw == "" {
		return ""
	}
	s := stripInvisibleRedactRunes(raw)
	s = stripRecallBlocks(s)
	s = stripQuotedSessionBlocks(s)
	s = inspect.StripThinkingNoise(s)
	if s == "" {
		return ""
	}
	return search.SafeText(redactMask(s))
}

func sanitizeL2Title(raw string) string {
	s := sanitizeL2MessageText(raw)
	if s == "" {
		return ""
	}
	return clipUTF8GraphPreview(search.SafeLine(s), 160)
}

func clipUTF8GraphPreview(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ell = "…"
	if maxBytes <= len(ell) {
		return clipUTF8Prefix(s, maxBytes)
	}
	prefix := strings.TrimSpace(clipUTF8Prefix(s, maxBytes-len(ell)))
	if prefix == "" {
		return clipUTF8Prefix(s, maxBytes)
	}
	return prefix + ell
}

func clipCleanGraphPreview(raw string, maxBytes int) string {
	s := sanitizeL2MessageText(raw)
	if s == "" {
		return ""
	}
	return clipUTF8GraphPreview(search.SafeLine(s), maxBytes)
}

func summarizeTurnSpanEffects(
	ent *catalogEntry,
	pol policy.Policy,
	dirCache map[string]string,
	rawMsgs, redactedMsgs []model.Message,
	startSeq, endSeq int,
) (hasEdits, hadError bool, editedFiles []string) {
	seenFile := make(map[string]bool, 4)
	proj := ""
	if ent != nil {
		proj = ent.meta.Project
	}
	addFile := func(token string) bool {
		rawClean := strings.Trim(strings.TrimSpace(token), "`\"',;:()[]")
		if rawClean == "" || pol.IgnoredCached(rawClean, "", proj, dirCache) {
			return false
		}
		sp := safePath(rawClean)
		if sp == "" || (!strings.ContainsRune(sp, '.') && !strings.ContainsRune(sp, '/')) {
			return false
		}
		if pol.IgnoredCached(sp, "", proj, dirCache) {
			return false
		}
		if len(editedFiles) < 4 && !seenFile[sp] {
			seenFile[sp] = true
			editedFiles = append(editedFiles, clipUTF8GraphPreview(sp, 96))
		}
		return true
	}
	for seq := startSeq; seq < endSeq; seq++ {
		rm := rawMsgs[seq]
		switch rm.Role {
		case sources.RoleEdit, sources.RoleWrote:
			firstLine, _, _ := strings.Cut(rm.Text, "\n")
			if addFile(firstLine) {
				hasEdits = true
			}
		case sources.RoleFiles:
			if hasEdits && len(editedFiles) < 4 {
				for line := range strings.SplitSeq(rm.Text, "\n") {
					for tok := range strings.FieldsSeq(line) {
						addFile(tok)
					}
				}
			}
		case sources.RoleToolOutput, model.RoleTool:
			txt := redactedMsgs[seq].Text
			for line := range strings.SplitSeq(txt, "\n") {
				tr := strings.TrimSpace(line)
				if tr == "" {
					continue
				}
				if _, ok := index.FrictionLine(tr); ok || isTurnToolErrorLine(tr) {
					hadError = true
					break
				}
			}
		}
	}
	return hasEdits, hadError, editedFiles
}

func isTurnToolErrorLine(line string) bool {
	low := strings.ToLower(line)
	return strings.HasPrefix(low, "fail:") ||
		strings.HasPrefix(low, "error:") ||
		strings.HasPrefix(low, "fatal:") ||
		strings.HasPrefix(low, "panic:") ||
		strings.Contains(low, "panic: runtime error") ||
		strings.HasPrefix(low, "exit status ")
}

type rawL2SeqItem struct {
	seq  int
	node GraphTurnNode
}

func buildL2MirrorDAG(ent *catalogEntry, laneID string, canTransmute bool, turns []GraphTurnNode) ([]GraphNode, []GraphEdge, int) {
	forkCnt := 0
	for i := range turns {
		forkCnt += len(turns[i].Forks)
	}
	nodes := make([]GraphNode, 0, len(turns)+forkCnt)
	edges := make([]GraphEdge, 0, len(turns)+forkCnt)
	seenForkNode := make(map[string]bool, forkCnt)
	prevNodeID := ""
	for _, tn := range turns {
		title := tn.UserText
		if tn.Kind == "compaction" {
			title = tn.Summary
		} else if title == "" {
			title = tn.AssistText
		}
		nodes = append(nodes, GraphNode{
			ID:           tn.NodeID,
			ShortID:      tn.NodeID,
			Harness:      ent.meta.Harness,
			HarnessColor: ent.harnessColor,
			Lane:         laneID,
			Title:        clipUTF8GraphPreview(title, 64),
			Updated:      tn.Time,
			Weight:       max(1, tn.ToolCalls*4+10),
			ChildCount:   len(tn.Forks),
			TouchedCount: len(tn.EditedFiles),
			HasEdits:     tn.HasEdits,
			CanTransmute: canTransmute && tn.Kind == "turn",
			Subtrack:     0,
		})
		if prevNodeID != "" {
			edges = append(edges, GraphEdge{
				FromID: prevNodeID,
				ToID:   tn.NodeID,
				Kind:   "lineage",
				Causal: true,
				Op:     tn.Kind,
			})
		}
		prevNodeID = tn.NodeID

		for _, fk := range tn.Forks {
			fkNodeID := "fork:" + fk.ID
			if !seenForkNode[fkNodeID] {
				seenForkNode[fkNodeID] = true
				nodes = append(nodes, GraphNode{
					ID:           fkNodeID,
					ShortID:      fk.ShortID,
					Harness:      fk.Harness,
					HarnessColor: harnesscolor.Hex(fk.Harness),
					Lane:         laneID,
					Title:        clipUTF8GraphPreview(fk.Title, 80),
					Updated:      tn.Time,
					Weight:       18,
					Subtrack:     1,
				})
			}
			edgeKind := "lineage"
			switch fk.Kind {
			case "transmute":
				edgeKind = "foster"
			case "merge":
				edgeKind = "merge"
			}
			edges = append(edges, GraphEdge{
				FromID:   tn.NodeID,
				ToID:     fkNodeID,
				Kind:     edgeKind,
				FromTurn: tn.Turn,
				Causal:   true,
				Op:       fk.Kind,
			})
		}
	}
	return nodes, edges, forkCnt
}

func enforceL2JSONWireCap(resp *GraphResponse, ent *catalogEntry, laneID string, canTransmute bool) {
	if resp == nil {
		return
	}
	for pass := 0; pass < 4; pass++ {
		b, err := json.Marshal(resp)
		if err == nil && len(b) <= maxL2JSONWireBytes {
			return
		}
		// Progressively tighten UTF-8 byte caps on previews, filenames, and fork titles,
		// and drop excess middle turns if structural JSON keys alone approach the ceiling.
		strCap := max(16, 48>>(pass))
		for i := range resp.Turns {
			resp.Turns[i].UserText = clipUTF8GraphPreview(resp.Turns[i].UserText, strCap)
			resp.Turns[i].AssistText = clipUTF8GraphPreview(resp.Turns[i].AssistText, strCap)
			resp.Turns[i].Summary = clipUTF8GraphPreview(resp.Turns[i].Summary, strCap)
			if len(resp.Turns[i].EditedFiles) > 2 {
				resp.Turns[i].EditedFiles = resp.Turns[i].EditedFiles[:2]
			}
			for j := range resp.Turns[i].EditedFiles {
				resp.Turns[i].EditedFiles[j] = clipUTF8GraphPreview(resp.Turns[i].EditedFiles[j], max(24, strCap))
			}
			for j := range resp.Turns[i].Forks {
				resp.Turns[i].Forks[j].Title = clipUTF8GraphPreview(resp.Turns[i].Forks[j].Title, max(20, strCap))
			}
		}
		if pass >= 1 && len(resp.Turns) > 90 {
			head := slices.Clone(resp.Turns[:20])
			tail := resp.Turns[len(resp.Turns)-70:]
			resp.Turns = append(head, tail...)
		}
		var forkCnt int
		resp.Nodes, resp.Edges, forkCnt = buildL2MirrorDAG(ent, laneID, canTransmute, resp.Turns)
		if len(resp.Lanes) > 0 {
			resp.Lanes[0].Count = len(resp.Turns)
			resp.Lanes[0].ForkCount = forkCnt
		}
	}
}

func boundL2TurnNodes(items []rawL2SeqItem) []GraphTurnNode {
	n := len(items)
	if n == 0 {
		return nil
	}
	// First bound total fork child nodes across all candidate items to maxL2ForkNodes,
	// prioritizing causal transmute/merge/fork branches before subagents so len(turns)+forks <= 250.
	totalForks := 0
	for i := range items {
		if len(items[i].node.Forks) > 8 {
			slices.SortStableFunc(items[i].node.Forks, func(a, b GraphTurnChild) int {
				pa := 0
				if a.Kind == "subagent" {
					pa = 1
				}
				pb := 0
				if b.Kind == "subagent" {
					pb = 1
				}
				return cmp.Compare(pa, pb)
			})
			items[i].node.Forks = slices.Clone(items[i].node.Forks[:8])
		}
		totalForks += len(items[i].node.Forks)
	}
	if totalForks > maxL2ForkNodes {
		budget := maxL2ForkNodes
		// Keep newest/transmute forks within budget.
		for i := len(items) - 1; i >= 0; i-- {
			fk := items[i].node.Forks
			if len(fk) == 0 {
				continue
			}
			if budget <= 0 {
				items[i].node.Forks = nil
				continue
			}
			if len(fk) > budget {
				items[i].node.Forks = slices.Clone(fk[:budget])
				budget = 0
			} else {
				budget -= len(fk)
			}
		}
		totalForks = maxL2ForkNodes - max(0, budget)
	}

	turnLimit := min(maxL2TurnNodes, max(1, maxL2TotalGraphNodes-totalForks))

	var selected []GraphTurnNode
	if n <= turnLimit {
		selected = make([]GraphTurnNode, n)
		for i := range items {
			selected[i] = items[i].node
		}
	} else {
		keep := make([]bool, n)
		kept := 0
		mark := func(i int) {
			if i >= 0 && i < n && !keep[i] && kept < turnLimit {
				keep[i] = true
				kept++
			}
		}
		// Priority 1: compaction milestones and turns with branching forks.
		for i := range items {
			if items[i].node.Kind == "compaction" || len(items[i].node.Forks) > 0 {
				mark(i)
			}
		}
		// Priority 2: opening 16 landmarks and trailing 64 live turns.
		for i := 0; i < min(16, n); i++ {
			mark(i)
		}
		for i := max(0, n-64); i < n; i++ {
			mark(i)
		}
		// Priority 3: turns with edits or errors, newest-first.
		for i := n - 1; i >= 0 && kept < turnLimit; i-- {
			if items[i].node.HasEdits || items[i].node.HadError {
				mark(i)
			}
		}
		// Fill remaining slots from newest turns.
		for i := n - 1; i >= 0 && kept < turnLimit; i-- {
			mark(i)
		}
		selected = make([]GraphTurnNode, 0, kept)
		for i := range items {
			if keep[i] {
				selected = append(selected, items[i].node)
			}
		}
	}

	// Enforce strict UTF-8 byte budget across single-line previews so total L2 JSON stays < 120 KiB.
	ptrs := make([]*string, 0, len(selected)*3)
	totalBytes := 0
	for i := range selected {
		for _, p := range []*string{&selected[i].UserText, &selected[i].AssistText, &selected[i].Summary} {
			if len(*p) > 0 {
				ptrs = append(ptrs, p)
				totalBytes += len(*p)
			}
		}
	}
	if totalBytes > maxL2WireStringBytes && len(ptrs) > 0 {
		perFieldMaxBytes := max(24, maxL2WireStringBytes/len(ptrs))
		for _, p := range ptrs {
			if len(*p) > perFieldMaxBytes {
				*p = clipUTF8GraphPreview(*p, perFieldMaxBytes)
			}
		}
	}
	return selected
}

func assignLaneSubtracks(nodes []GraphNode, edges []GraphEdge) {
	if len(nodes) == 0 {
		return
	}
	laneNodeIndices := make(map[string][]int)
	nodeLane := make(map[string]string, len(nodes))
	for i := range nodes {
		laneNodeIndices[nodes[i].Lane] = append(laneNodeIndices[nodes[i].Lane], i)
		nodeLane[nodes[i].ID] = nodes[i].Lane
	}

	hasAnyCausal := make(map[string]bool)
	sameLaneChildren := make(map[string][]string)
	sameLaneParents := make(map[string][]string)
	for _, ed := range edges {
		if !ed.Causal {
			continue
		}
		hasAnyCausal[ed.FromID] = true
		hasAnyCausal[ed.ToID] = true
		if nodeLane[ed.FromID] != "" && nodeLane[ed.FromID] == nodeLane[ed.ToID] {
			if !slices.Contains(sameLaneChildren[ed.FromID], ed.ToID) {
				sameLaneChildren[ed.FromID] = append(sameLaneChildren[ed.FromID], ed.ToID)
			}
			if !slices.Contains(sameLaneParents[ed.ToID], ed.FromID) {
				sameLaneParents[ed.ToID] = append(sameLaneParents[ed.ToID], ed.FromID)
			}
		}
	}

	for _, indices := range laneNodeIndices {
		posInLane := make(map[string]int, len(indices))
		for localPos, globalIdx := range indices {
			posInLane[nodes[globalIdx].ID] = localPos
		}

		reservedUntil := [maxSubtrackCount]int{-1, -1, -1, -1, -1}
		assignedTrack := make(map[string]int, len(indices))
		hasAssigned := make(map[string]bool, len(indices))

		for localPos, globalIdx := range indices {
			nid := nodes[globalIdx].ID
			for s := 0; s < maxSubtrackCount; s++ {
				if reservedUntil[s] < localPos {
					reservedUntil[s] = -1
				}
			}
			if !hasAnyCausal[nid] {
				nodes[globalIdx].Subtrack = 0
				continue
			}

			var earlierParents []string
			for _, pid := range sameLaneParents[nid] {
				if pPos, ok := posInLane[pid]; ok && pPos < localPos {
					earlierParents = append(earlierParents, pid)
				}
			}

			myTrack := 0
			if len(earlierParents) >= 2 {
				// Merge node collapses onto lowest incoming parent track and releases higher tracks.
				minTrack := maxSubtrackCount - 1
				for _, pid := range earlierParents {
					pTrack := nodes[indices[posInLane[pid]]].Subtrack
					if pTrack < minTrack {
						minTrack = pTrack
					}
				}
				myTrack = minTrack
				for _, pid := range earlierParents {
					pTrack := nodes[indices[posInLane[pid]]].Subtrack
					if pTrack > myTrack && reservedUntil[pTrack] <= localPos {
						reservedUntil[pTrack] = -1
					}
				}
			} else if hasAssigned[nid] {
				myTrack = assignedTrack[nid]
			} else {
				picked := -1
				for s := 0; s < maxSubtrackCount; s++ {
					if reservedUntil[s] < localPos {
						picked = s
						break
					}
				}
				if picked < 0 {
					picked = localPos % maxSubtrackCount
				}
				myTrack = picked
			}

			nodes[globalIdx].Subtrack = myTrack
			if reservedUntil[myTrack] <= localPos {
				reservedUntil[myTrack] = -1
			}

			var laterChildren []string
			for _, cid := range sameLaneChildren[nid] {
				if cPos, ok := posInLane[cid]; ok && cPos > localPos {
					laterChildren = append(laterChildren, cid)
				}
			}
			slices.SortFunc(laterChildren, func(a, b string) int {
				return cmp.Compare(posInLane[a], posInLane[b])
			})

			for childOrd, cid := range laterChildren {
				cPos := posInLane[cid]
				if childOrd == 0 {
					if !hasAssigned[cid] || myTrack < assignedTrack[cid] {
						assignedTrack[cid] = myTrack
						hasAssigned[cid] = true
					}
					if cPos > reservedUntil[myTrack] {
						reservedUntil[myTrack] = cPos
					}
					continue
				}
				// Secondary fork takes lowest free subtrack s' != myTrack.
				secTrack := -1
				for s := 0; s < maxSubtrackCount; s++ {
					if s != myTrack && reservedUntil[s] <= localPos {
						secTrack = s
						break
					}
				}
				if secTrack < 0 {
					secTrack = (myTrack + childOrd) % maxSubtrackCount
				}
				if !hasAssigned[cid] {
					assignedTrack[cid] = secTrack
					hasAssigned[cid] = true
				}
				t := assignedTrack[cid]
				if cPos > reservedUntil[t] {
					reservedUntil[t] = cPos
				}
			}
		}
	}
}

func clampGraphParam(val, def, maxVal int) int {
	if val <= 0 {
		return def
	}
	if val > maxVal {
		return maxVal
	}
	return val
}

func selectGraphNodes(inLanes []*catalogEntry, laneIDs []string, entryLane map[string]string, maxNodes int) []*catalogEntry {
	slices.SortFunc(inLanes, func(a, b *catalogEntry) int {
		if c := cmp.Compare(episodeWeight(b), episodeWeight(a)); c != 0 {
			return c
		}
		if index.NewestFirstMeta(a.meta, b.meta) {
			return -1
		}
		if index.NewestFirstMeta(b.meta, a.meta) {
			return 1
		}
		return 0
	})
	picked := make([]*catalogEntry, 0, maxNodes)
	pickedKey := make(map[string]bool, maxNodes)
	laneSeeded := make(map[string]bool, len(laneIDs))
	for _, ent := range inLanes {
		if len(picked) >= maxNodes {
			break
		}
		lane := entryLane[ent.key]
		if !laneSeeded[lane] {
			laneSeeded[lane] = true
			pickedKey[ent.key] = true
			picked = append(picked, ent)
		}
	}
	for _, ent := range inLanes {
		if len(picked) >= maxNodes {
			break
		}
		if !pickedKey[ent.key] {
			pickedKey[ent.key] = true
			picked = append(picked, ent)
		}
	}
	return picked
}

// laneIDForEntry resolves strictly repo:<primaryRepo> -> topic:<slug> ->
// repo:unscoped and never emits harness:* or catch-all scratch lanes.
func laneIDForEntry(ent *catalogEntry, snap *catalogSnapshot) string {
	if ent.primaryRepo != "" && !isBlockedEmergentRepo(ent.primaryRepo) {
		return "repo:" + ent.primaryRepo
	}
	if snap != nil {
		if snap.autoTopics != nil && len(ent.facetSet) > 0 {
			bestSlug := ""
			bestCurated := false
			bestCount := int(^uint(0) >> 1)
			for f := range ent.facetSet {
				slug, ok := strings.CutPrefix(f, "topic:")
				if !ok || slug == "" {
					continue
				}
				ts, exists := snap.autoTopics.bySlug[slug]
				if !exists {
					continue
				}
				isCur := ts.Kind == "curated"
				if bestSlug == "" || (isCur && !bestCurated) || (isCur == bestCurated && (ts.EpisodeCount < bestCount || (ts.EpisodeCount == bestCount && slug < bestSlug))) {
					bestSlug = slug
					bestCurated = isCur
					bestCount = ts.EpisodeCount
				}
			}
			if bestSlug != "" {
				return "topic:" + bestSlug
			}
		}
		for i := range snap.topics {
			if entryMatchesTopic(ent, snap.topics[i]) {
				return "topic:" + snap.topics[i].slug
			}
		}
	}
	return unscopedLaneID
}

func topicSlugForLane(laneID string, snap *catalogSnapshot) string {
	if snap == nil {
		return ""
	}
	if repo, ok := strings.CutPrefix(laneID, "repo:"); ok {
		if t := snap.findTopicByToken(repo); t != nil {
			return t.slug
		}
		for i := range snap.topics {
			if slices.Contains(snap.topics[i].c4Repos, repo) {
				return snap.topics[i].slug
			}
		}
		return ""
	}
	if slug, ok := strings.CutPrefix(laneID, "topic:"); ok {
		return slug
	}
	return ""
}

func computeLaneBins(entries []*catalogEntry, start, end time.Time) []int {
	bins := make([]int, graphLaneBinCount)
	span := end.Sub(start)
	for _, ent := range entries {
		ts := ent.meta.Updated
		if ts.IsZero() {
			continue
		}
		var b int
		if span <= 0 {
			b = graphLaneBinCount - 1
		} else {
			ratio := float64(ts.Sub(start)) / float64(span)
			b = min(max(int(ratio*graphLaneBinCount), 0), graphLaneBinCount-1)
		}
		bins[b]++
	}
	return bins
}

func episodeWeight(ent *catalogEntry) int {
	w := ent.meta.Words/150 + len(ent.touchedSafe)*5 + len(ent.childEntries)*4 + len(ent.commands)*2
	if w < 1 {
		return 1
	}
	if w > 100 {
		return 100
	}
	return w
}

func buildGraphEdges(ordered []*catalogEntry, entryLane map[string]string, nodeByKey map[string]*catalogEntry, nodeIDByKey map[string]string) []GraphEdge {
	return buildGraphEdgesWithGlueAndGate(ordered, entryLane, nodeByKey, nodeIDByKey, nil, nil, nil)
}

func buildGraphEdgesWithGlue(ordered []*catalogEntry, entryLane map[string]string, nodeByKey map[string]*catalogEntry, nodeIDByKey map[string]string, snap *catalogSnapshot, gs *glueSnapshot) []GraphEdge {
	return buildGraphEdgesWithGlueAndGate(ordered, entryLane, nodeByKey, nodeIDByKey, snap, gs, nil)
}

func buildGraphEdgesWithGlueAndGate(
	ordered []*catalogEntry,
	entryLane map[string]string,
	nodeByKey map[string]*catalogEntry,
	nodeIDByKey map[string]string,
	snap *catalogSnapshot,
	gs *glueSnapshot,
	gate *livePolicyGate,
) []GraphEdge {
	edges := make([]GraphEdge, 0, len(ordered))
	seen := make(map[string]bool)
	seenUndirectedPair := make(map[string]bool)
	isBlocked := func(ent *catalogEntry) bool {
		if ent == nil {
			return true
		}
		return gate != nil && gate.blocked(ent)
	}
	markPair := func(a, b string) {
		if a > b {
			a, b = b, a
		}
		seenUndirectedPair[a+"\x00"+b] = true
	}
	hasPair := func(a, b string) bool {
		if a > b {
			a, b = b, a
		}
		return seenUndirectedPair[a+"\x00"+b]
	}
	addStructuredEdge := func(ed GraphEdge) {
		if ed.FromID == "" || ed.ToID == "" || ed.FromID == ed.ToID {
			return
		}
		k := ed.FromID + "\x00" + ed.ToID + "\x00" + ed.Kind + "\x00" + strconv.Itoa(ed.FromTurn)
		if !seen[k] {
			seen[k] = true
			markPair(ed.FromID, ed.ToID)
			edges = append(edges, ed)
		}
	}

	// 1a. Explicit [deja-transmute] causal foster & multi-parent merge edges (never drop 2nd merge parent!).
	if gs != nil {
		for _, ent := range ordered {
			if isBlocked(ent) {
				continue
			}
			inEdges := gs.transmuteIn[ent.key]
			if len(inEdges) == 0 {
				continue
			}
			allowedIn := make([]causalTransmuteEdge, 0, len(inEdges))
			for _, ce := range inEdges {
				if ce.from != nil && !isBlocked(ce.from) {
					allowedIn = append(allowedIn, ce)
				}
			}
			if len(allowedIn) == 0 {
				continue
			}
			isMerge := len(allowedIn) > 1
			for _, ce := range allowedIn {
				if _, ok := nodeByKey[ce.from.key]; !ok {
					continue
				}
				kind := "foster"
				op := ce.op
				if isMerge {
					kind = "merge"
					op = "merge"
				} else if op == "merge" {
					if ce.fromTurn > 0 {
						op = "fork"
					} else {
						op = "handoff"
					}
				}
				addStructuredEdge(GraphEdge{
					FromID:   nodeIDByKey[ce.from.key],
					ToID:     nodeIDByKey[ent.key],
					Kind:     kind,
					FromTurn: ce.fromTurn,
					Causal:   true,
					Op:       op,
				})
			}
		}
	}

	// 1b. Explicit lineage (parent -> child / fork) and shared Opening prefix-fork reconstruction.
	byOpening := make(map[uint64]*catalogEntry)
	for _, ent := range ordered {
		if isBlocked(ent) {
			continue
		}
		if ent.parentKey != "" {
			if pEnt, ok := nodeByKey[ent.parentKey]; ok && !isBlocked(pEnt) {
				fromID, toID := nodeIDByKey[ent.parentKey], nodeIDByKey[ent.key]
				if !hasPair(fromID, toID) {
					op := "fork"
					if ent.isSpawned || strings.EqualFold(ent.meta.Kind, "subagent") {
						op = "subagent"
					}
					addStructuredEdge(GraphEdge{
						FromID: fromID,
						ToID:   toID,
						Kind:   "lineage",
						Causal: true,
						Op:     op,
					})
				}
			}
		}
		if ent.meta.Opening != 0 {
			if prev, ok := byOpening[ent.meta.Opening]; ok && prev.meta.Harness == ent.meta.Harness && !isBlocked(prev) {
				fromID, toID := nodeIDByKey[prev.key], nodeIDByKey[ent.key]
				if !hasPair(fromID, toID) {
					addStructuredEdge(GraphEdge{
						FromID:   fromID,
						ToID:     toID,
						Kind:     "lineage",
						FromTurn: 1,
						Causal:   true,
						Op:       "prefix_fork",
					})
				}
			}
			byOpening[ent.meta.Opening] = ent
		}
	}

	// 2. Explicit cross-session citations (soft associative; skip if causal edge already connects pair).
	if gs != nil {
		for _, ent := range ordered {
			if isBlocked(ent) {
				continue
			}
			for _, dst := range gs.cites[ent.key] {
				if pDst, ok := nodeByKey[dst.key]; ok && !isBlocked(pDst) {
					fromID, toID := nodeIDByKey[dst.key], nodeIDByKey[ent.key]
					if !hasPair(fromID, toID) {
						addStructuredEdge(GraphEdge{FromID: fromID, ToID: toID, Kind: "citation", Causal: false})
					}
				}
			}
		}
	}

	// 3. Same-lane file-overlap continuations within 7 days (soft associative).
	const continuationWindow = 7 * 24 * time.Hour
	byLane := make(map[string][]*catalogEntry)
	for _, ent := range ordered {
		if isBlocked(ent) {
			continue
		}
		lane := entryLane[ent.key]
		prevs := byLane[lane]
		entGlue := entryGlueFiles(ent)
		if len(entGlue) > 0 {
			for _, prev := range slices.Backward(prevs) {
				if !ent.meta.Updated.IsZero() && !prev.meta.Updated.IsZero() &&
					ent.meta.Updated.Sub(prev.meta.Updated) > continuationWindow {
					break
				}
				if shareCanonicalGlueFiles(entryGlueFiles(prev), entGlue) {
					fromID, toID := nodeIDByKey[prev.key], nodeIDByKey[ent.key]
					if !hasPair(fromID, toID) {
						addStructuredEdge(GraphEdge{FromID: fromID, ToID: toID, Kind: "continuation", Causal: false})
					}
					break
				}
			}
		}
		byLane[lane] = append(prevs, ent)
	}

	// 4. Memex Glue trails: co-open ACT-R pairs, synced imported twins, and rare cross-lane file trails.
	glueAdded := 0
	const maxGlueGraphEdges = 64
	if gs != nil {
		for _, cp := range gs.coOpenPairs {
			if glueAdded >= maxGlueGraphEdges {
				break
			}
			if isBlocked(cp.from) || isBlocked(cp.to) {
				continue
			}
			if _, okA := nodeByKey[cp.from.key]; !okA {
				continue
			}
			if _, okB := nodeByKey[cp.to.key]; !okB {
				continue
			}
			fromID, toID := nodeIDByKey[cp.from.key], nodeIDByKey[cp.to.key]
			if !hasPair(fromID, toID) {
				addStructuredEdge(GraphEdge{FromID: fromID, ToID: toID, Kind: "glue", Causal: false})
				glueAdded++
			}
		}
	}
	if snap != nil {
		for _, ent := range ordered {
			if glueAdded >= maxGlueGraphEdges {
				break
			}
			if isBlocked(ent) {
				continue
			}
			for _, twin := range sharedTwinsForEntry(snap, ent) {
				if isBlocked(twin) {
					continue
				}
				if _, ok := nodeByKey[twin.key]; !ok {
					continue
				}
				from, to := twin, ent
				if !twin.meta.Updated.IsZero() && !ent.meta.Updated.IsZero() && ent.meta.Updated.Before(twin.meta.Updated) {
					from, to = ent, twin
				}
				fromID, toID := nodeIDByKey[from.key], nodeIDByKey[to.key]
				if !hasPair(fromID, toID) {
					addStructuredEdge(GraphEdge{FromID: fromID, ToID: toID, Kind: "glue", Causal: false})
					glueAdded++
				}
			}
		}
		const crossLaneWindow = 14 * 24 * time.Hour
		lastByRareFile := make(map[string]*catalogEntry)
		for _, ent := range ordered {
			if glueAdded >= maxGlueGraphEdges {
				break
			}
			if isBlocked(ent) {
				continue
			}
			for _, fk := range entryGlueFiles(ent) {
				if fk == "" || len(snap.byFileLow[fk]) > 6 {
					continue
				}
				if prev := lastByRareFile[fk]; prev != nil && !isBlocked(prev) && entryLane[prev.key] != entryLane[ent.key] {
					if ent.meta.Updated.IsZero() || prev.meta.Updated.IsZero() || ent.meta.Updated.Sub(prev.meta.Updated) <= crossLaneWindow {
						fromID, toID := nodeIDByKey[prev.key], nodeIDByKey[ent.key]
						if !hasPair(fromID, toID) {
							addStructuredEdge(GraphEdge{FromID: fromID, ToID: toID, Kind: "glue", Causal: false})
							glueAdded++
						}
					}
				}
				lastByRareFile[fk] = ent
			}
		}
	}

	return edges
}

func entryGlueFiles(ent *catalogEntry) []string {
	if ent == nil {
		return nil
	}
	if ent.glueFilesReady {
		return ent.glueFiles
	}
	src := ent.touchedLow
	if len(src) == 0 {
		src = ent.meta.Touched
	}
	if len(src) == 0 {
		return nil
	}
	out := make([]string, 0, len(src))
	seen := make(map[string]bool, len(src))
	for _, rawP := range src {
		if fk := canonicalGlueFileKey(rawP); fk != "" && !seen[fk] {
			seen[fk] = true
			out = append(out, fk)
		}
	}
	return out
}

func shareCanonicalGlueFiles(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if len(a)*len(b) <= 24 {
		for _, ka := range a {
			for _, kb := range b {
				if ka == kb {
					return true
				}
			}
		}
		return false
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	set := make(map[string]bool, len(a))
	for _, k := range a {
		set[k] = true
	}
	for _, k := range b {
		if set[k] {
			return true
		}
	}
	return false
}

func shareTouchedFile(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	set := make(map[string]bool, len(a))
	for _, p := range a {
		if k := canonicalGlueFileKey(p); k != "" {
			set[k] = true
		}
	}
	if len(set) == 0 {
		return false
	}
	for _, p := range b {
		if k := canonicalGlueFileKey(p); k != "" && set[k] {
			return true
		}
	}
	return false
}
