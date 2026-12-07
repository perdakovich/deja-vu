package serve

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
)

const (
	defaultGraphDays  = 90
	maxGraphDays      = 3650
	defaultGraphLanes = 10
	maxGraphLanes     = 30
	defaultGraphNodes = 360
	maxGraphNodes     = 800
	graphLaneBinCount = 24
	unscopedLaneID    = "repo:unscoped"
)

// Graph builds chronological swimlane lanes (strictly repo:/topic: with zero
// empty ghost lanes and 24-bin activity spark-histograms), weighted episode
// nodes, and lineage/continuation edges for GET /api/graph.
func (e *Engine) Graph(req GraphRequest) GraphResponse {
	snap := e.snapshot()
	now := e.now()

	days := clampGraphParam(req.Days, defaultGraphDays, maxGraphDays)
	maxLanes := clampGraphParam(req.MaxLanes, defaultGraphLanes, maxGraphLanes)
	maxNodes := clampGraphParam(req.MaxNodes, defaultGraphNodes, maxGraphNodes)

	cutoff := now.AddDate(0, 0, -days)
	pq := ParseQuery(req.Query, now, snap.rules)
	if !pq.SinceTime.IsZero() && pq.SinceTime.After(cutoff) {
		cutoff = pq.SinceTime
	}
	includeSpawned := req.IncludeSpawned || hasExplicitSpawnedFacet(pq.ActiveFacets)

	var textHits map[string]bool
	if pq.FreeText != "" {
		_, mh := e.lookupTextHits(snap.stamp, pq)
		textHits = make(map[string]bool, len(mh))
		for k := range mh {
			textHits[k] = true
		}
	}

	// Filter catalog episodes into per-lane candidate lists.
	candidates := make([]*catalogEntry, 0, len(snap.entries))
	laneCandidates := make(map[string][]*catalogEntry)
	entryLane := make(map[string]string, len(snap.entries))
	for _, ent := range snap.entries {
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
		laneID := laneIDForEntry(ent, snap)
		entryLane[ent.key] = laneID
		laneCandidates[laneID] = append(laneCandidates[laneID], ent)
		candidates = append(candidates, ent)
	}

	// Unify duplicate "topic:<slug>" swimlanes into "repo:<slug>" whenever both
	// exist so identical projects (e.g. apinet, phasma) never split across lanes.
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

	// Rank top lanes by activity count; keep repo:unscoped strictly last.
	laneIDs := make([]string, 0, len(laneCandidates))
	for id := range laneCandidates {
		laneIDs = append(laneIDs, id)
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

	allowedLanes := make(map[string]bool, len(laneIDs))
	for _, id := range laneIDs {
		allowedLanes[id] = true
	}

	// Keep candidates in top lanes; if truncating to maxNodes, guarantee each
	// chosen lane keeps its top episode before filling remaining slots by weight
	// + recency, and drop any lane that ends up with zero plotted nodes.
	inLanes := make([]*catalogEntry, 0, len(candidates))
	for _, ent := range candidates {
		if allowedLanes[entryLane[ent.key]] {
			inLanes = append(inLanes, ent)
		}
	}
	if len(inLanes) > maxNodes {
		inLanes = selectGraphNodes(inLanes, laneIDs, entryLane, maxNodes)
	}

	// Sort selected nodes chronologically oldest-first for clean left-to-right SVG layout.
	slices.SortFunc(inLanes, func(a, b *catalogEntry) int {
		if !a.meta.Updated.Equal(b.meta.Updated) {
			if a.meta.Updated.Before(b.meta.Updated) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.key, b.key)
	})

	spanStart, spanEnd := cutoff, now
	if len(inLanes) > 0 {
		if !inLanes[0].meta.Updated.IsZero() {
			spanStart = inLanes[0].meta.Updated
		}
		if last := inLanes[len(inLanes)-1].meta.Updated; !last.IsZero() {
			spanEnd = last
		}
	}

	// Build nodes and count plotted nodes per lane so zero empty ghost lanes ship.
	nodes := make([]GraphNode, 0, len(inLanes))
	nodeByKey := make(map[string]*catalogEntry, len(inLanes))
	nodeIDByKey := make(map[string]string, len(inLanes))
	plottedInLane := make(map[string]int, len(laneIDs))
	for _, ent := range inLanes {
		lane := entryLane[ent.key]
		id := safeSessionID(ent.meta.ID)
		nodeByKey[ent.key] = ent
		nodeIDByKey[ent.key] = id
		plottedInLane[lane]++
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
			ChildCount:   len(ent.childEntries),
			TouchedCount: len(ent.touchedSafe),
			HasEdits:     ent.facetSet["kind:edits"],
		})
	}

	lanes := make([]GraphLane, 0, len(laneIDs))
	for _, id := range laneIDs {
		if plottedInLane[id] == 0 {
			continue
		}
		topicSlug := topicSlugForLane(id, snap)
		allInLane := laneCandidates[id]
		lanes = append(lanes, GraphLane{
			ID:        id,
			Label:     id,
			Count:     len(allInLane),
			TopicSlug: topicSlug,
			Bins:      computeLaneBins(allInLane, spanStart, spanEnd),
		})
	}

	gs := e.getGlueSnapshot(snap)
	edges := buildGraphEdgesWithGlue(inLanes, entryLane, nodeByKey, nodeIDByKey, snap, gs)
	return GraphResponse{
		DateStart: formatDay(spanStart),
		DateEnd:   formatDay(spanEnd),
		Lanes:     lanes,
		Nodes:     nodes,
		Edges:     edges,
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
	// Seed one highest-signal node per chosen lane when budget permits.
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
	return buildGraphEdgesWithGlue(ordered, entryLane, nodeByKey, nodeIDByKey, nil, nil)
}

func buildGraphEdgesWithGlue(ordered []*catalogEntry, entryLane map[string]string, nodeByKey map[string]*catalogEntry, nodeIDByKey map[string]string, snap *catalogSnapshot, gs *glueSnapshot) []GraphEdge {
	edges := make([]GraphEdge, 0, len(ordered))
	seen := make(map[string]bool)
	seenUndirectedPair := make(map[string]bool)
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
	addEdge := func(fromID, toID, kind string) {
		if fromID == "" || toID == "" || fromID == toID {
			return
		}
		k := fromID + "\x00" + toID + "\x00" + kind
		if !seen[k] {
			seen[k] = true
			markPair(fromID, toID)
			edges = append(edges, GraphEdge{FromID: fromID, ToID: toID, Kind: kind})
		}
	}

	// 1. Explicit lineage (parent -> child / fork) and shared Opening fingerprint.
	byOpening := make(map[uint64]*catalogEntry)
	for _, ent := range ordered {
		if ent.parentKey != "" {
			if _, ok := nodeByKey[ent.parentKey]; ok {
				addEdge(nodeIDByKey[ent.parentKey], nodeIDByKey[ent.key], "lineage")
			}
		}
		if ent.meta.Opening != 0 {
			if prev, ok := byOpening[ent.meta.Opening]; ok && prev.meta.Harness == ent.meta.Harness {
				addEdge(nodeIDByKey[prev.key], nodeIDByKey[ent.key], "lineage")
			}
			byOpening[ent.meta.Opening] = ent
		}
	}

	// 2. Explicit cross-session citations (cited origin -> citing session).
	if gs != nil {
		for _, ent := range ordered {
			for _, dst := range gs.cites[ent.key] {
				if _, ok := nodeByKey[dst.key]; ok {
					addEdge(nodeIDByKey[dst.key], nodeIDByKey[ent.key], "citation")
				}
			}
		}
	}

	// 3. Same-lane file-overlap continuations within 7 days.
	const continuationWindow = 7 * 24 * time.Hour
	byLane := make(map[string][]*catalogEntry)
	for _, ent := range ordered {
		lane := entryLane[ent.key]
		prevs := byLane[lane]
		if len(ent.touchedLow) > 0 {
			for _, prev := range slices.Backward(prevs) {
				if !ent.meta.Updated.IsZero() && !prev.meta.Updated.IsZero() &&
					ent.meta.Updated.Sub(prev.meta.Updated) > continuationWindow {
					break
				}
				if shareTouchedFile(prev.touchedLow, ent.touchedLow) {
					addEdge(nodeIDByKey[prev.key], nodeIDByKey[ent.key], "continuation")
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
			if _, okA := nodeByKey[cp.from.key]; !okA {
				continue
			}
			if _, okB := nodeByKey[cp.to.key]; !okB {
				continue
			}
			fromID, toID := nodeIDByKey[cp.from.key], nodeIDByKey[cp.to.key]
			if !hasPair(fromID, toID) {
				addEdge(fromID, toID, "glue")
				glueAdded++
			}
		}
	}
	if snap != nil {
		for _, ent := range ordered {
			if glueAdded >= maxGlueGraphEdges {
				break
			}
			for _, twin := range sharedTwinsForEntry(snap, ent) {
				if _, ok := nodeByKey[twin.key]; !ok {
					continue
				}
				from, to := twin, ent
				if !twin.meta.Updated.IsZero() && !ent.meta.Updated.IsZero() && ent.meta.Updated.Before(twin.meta.Updated) {
					from, to = ent, twin
				}
				fromID, toID := nodeIDByKey[from.key], nodeIDByKey[to.key]
				if !hasPair(fromID, toID) {
					addEdge(fromID, toID, "glue")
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
			for _, rawP := range ent.meta.Touched {
				fk := canonicalGlueFileKey(rawP)
				if fk == "" || len(snap.byFileLow[fk]) > 6 {
					continue
				}
				if prev := lastByRareFile[fk]; prev != nil && entryLane[prev.key] != entryLane[ent.key] {
					if ent.meta.Updated.IsZero() || prev.meta.Updated.IsZero() || ent.meta.Updated.Sub(prev.meta.Updated) <= crossLaneWindow {
						fromID, toID := nodeIDByKey[prev.key], nodeIDByKey[ent.key]
						if !hasPair(fromID, toID) {
							addEdge(fromID, toID, "glue")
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
