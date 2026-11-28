package search

import (
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/vshulcz/deja-vu/internal/graphppr"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/usage"
)

// Rare-bridge multi-hop over a pointer-free per-page developer CSR graph.
//
// A two-part question — "which migration broke the pgbouncer pool, and what
// did the fix in vault-sync change" — is often answered by two sessions joined
// across 1 or 2 hops by a rare entity, a shared touched file, a shared error
// signature, spawn/fork lineage, or a Memex co-open trail. When the leading
// hits leave query words uncovered, a deeper hit reachable via ForwardPushPPR
// from #1..#3 that covers what they miss is lifted to slot #4 or #5.

const (
	// bridgeLead is how many leading hits form the seed set.
	bridgeLead = 3
	// bridgeFirstSlot is where an injected bridge hit lands (0-based: #4).
	bridgeFirstSlot = 3
	// bridgeMax is how many bridge hits may be injected.
	bridgeMax = 2
	// bridgeDepth bounds how deep the page is searched for multi-hop bridges.
	bridgeDepth = 50
	// bridgeScanMessages bounds how much of one session is read for entities/errors.
	bridgeScanMessages = 400
	// bridgeScanBytes bounds the same in text.
	bridgeScanBytes = 256 << 10
	// bridgeMinEntityRunes keeps short tokens out: a bridge is a name.
	bridgeMinEntityRunes = 5

	bridgeRareEntityMaxDF = 3
	bridgeFileMaxDF       = 5
	bridgeErrorMaxDF      = 4
	bridgeLineageMaxDF    = 8
	bridgeOpeningBytes    = 512
	bridgeMaxErrPerSess   = 16
)

var genericBridgeBasenames = map[string]bool{
	"readme.md": true, "readme": true, "readme.txt": true,
	"go.mod": true, "go.sum": true,
	"package.json": true, "package-lock.json": true, "yarn.lock": true, "pnpm-lock.yaml": true, "bun.lockb": true,
	"cargo.toml": true, "cargo.lock": true,
	"pyproject.toml": true, "requirements.txt": true, "poetry.lock": true,
	"makefile": true, "cmakelists.txt": true,
	"dockerfile": true, "docker-compose.yml": true, "docker-compose.yaml": true,
	".gitignore": true, ".env": true, "license": true, "license.md": true,
	"changelog.md": true, "claude.md": true, "agents.md": true, "gemini.md": true,
}

// RareBridge injects up to two 1-hop or 2-hop associative bridge hits at
// slots #4/#5 using ForwardPushPPR over rare entities, shared touched files,
// shared error signatures, and session lineage.
func RareBridge(hits []Hit, terms []string, idf map[string]float64) []Hit {
	return RareBridgeWithCoOpen(hits, terms, idf, nil)
}

// RareBridgeWithCoOpen extends RareBridge with Memex co-open trail edges from
// usage.CoOpenEdges when scoring associative reachability from #1..#3.
func RareBridgeWithCoOpen(hits []Hit, terms []string, idf map[string]float64, coOpens []usage.CoOpenEdge) []Hit {
	if len(hits) <= bridgeFirstSlot+1 || len(terms) < 2 {
		return hits
	}
	terms = dedupe(terms)
	// Check which query terms are already covered across top-5; never evict
	// strong #4/#5 hits that already cover query terms or score near #3.
	topCheck := min(len(hits), bridgeFirstSlot+bridgeMax)
	covered := map[string]bool{}
	for _, h := range hits[:topCheck] {
		for _, t := range terms {
			if !covered[t] && sessionHolds(h.Session, t) {
				covered[t] = true
			}
		}
	}
	var missing []string
	for _, t := range terms {
		if !covered[t] && !viewAsOfStopwords[lower(t)] && len([]rune(t)) >= 4 {
			missing = append(missing, t)
		}
	}
	if len(missing) == 0 || len(missing) == len(terms) {
		return hits
	}
	// Protect real #4/#5 hits that actually match query terms from eviction;
	// only replace low-relevance/zero-overlap filler slots.
	insertAt := bridgeFirstSlot
	ceilScore := hits[bridgeFirstSlot-1].Score
	for insertAt < topCheck {
		matchedHere := 0
		for _, t := range terms {
			if sessionHolds(hits[insertAt].Session, t) {
				matchedHere++
			}
		}
		if matchedHere >= 2 || (matchedHere >= 1 && ceilScore > 0 && hits[insertAt].Score >= 0.45*ceilScore) {
			insertAt++
			continue
		}
		break
	}
	if insertAt >= topCheck {
		return hits
	}
	slotsAvail := topCheck - insertAt
	depth := min(len(hits), bridgeDepth)
	isTerm := make(map[string]bool, len(terms))
	for _, t := range terms {
		isTerm[t] = true
	}

	eligible := make([]bool, depth)
	for i := range depth {
		if i < insertAt || (hits[i].Lifecycle != model.LifecycleRejected && hits[i].Session.Lifecycle != model.LifecycleRejected) {
			eligible[i] = true
		}
	}

	entityNodes := make(map[string][]uint32)
	fileNodes := make(map[string][]uint32)
	errNodes := make(map[uint64][]uint32)
	openingNodes := make(map[uint64][]uint32)
	parentSiblings := make(map[string][]uint32)
	byKey := make(map[string][]uint32, depth)
	byID := make(map[string][]uint32, depth)

	for i := range depth {
		if !eligible[i] {
			continue
		}
		u := uint32(i)
		s := hits[i].Session
		if k := s.Key(); k != ":" && k != "" {
			byKey[k] = append(byKey[k], u)
		}
		if s.ID != "" {
			byID[s.ID] = append(byID[s.ID], u)
		}

		for e := range sessionEntities(s, isTerm) {
			entityNodes[e] = append(entityNodes[e], u)
		}

		seenFiles := make(map[string]bool, len(s.Touched))
		for _, rawPath := range s.Touched {
			if norm, ok := canonicalBridgeFile(rawPath); ok && !seenFiles[norm] {
				seenFiles[norm] = true
				fileNodes[norm] = append(fileNodes[norm], u)
			}
		}

		for _, eh := range sessionErrorHashes(s) {
			errNodes[eh] = append(errNodes[eh], u)
		}

		if oh := sessionOpeningHash(s); oh != 0 {
			openingNodes[oh] = append(openingNodes[oh], u)
		}

		if pk := s.ParentKey(); pk != "" {
			parentSiblings[pk] = append(parentSiblings[pk], u)
		}
	}

	builder := graphppr.NewBuilder(uint32(depth))
	hasEdges := false

	for _, nodes := range entityNodes {
		if len(nodes) >= 2 && len(nodes) <= bridgeRareEntityMaxDF {
			builder.AddFeatureGroup(nodes, nil, depth, bridgeRareEntityMaxDF, graphppr.EdgeRareEntity)
			hasEdges = true
		}
	}
	for _, nodes := range fileNodes {
		if len(nodes) >= 2 && len(nodes) <= bridgeFileMaxDF {
			builder.AddFeatureGroup(nodes, nil, depth, bridgeFileMaxDF, graphppr.EdgeSameFile)
			hasEdges = true
		}
	}
	for _, nodes := range errNodes {
		if len(nodes) >= 2 && len(nodes) <= bridgeErrorMaxDF {
			builder.AddFeatureGroup(nodes, nil, depth, bridgeErrorMaxDF, graphppr.EdgeErrorFix)
			hasEdges = true
		}
	}
	for _, nodes := range openingNodes {
		if len(nodes) >= 2 && len(nodes) <= bridgeLineageMaxDF {
			builder.AddFeatureGroup(nodes, nil, depth, bridgeLineageMaxDF, graphppr.EdgeLineage)
			hasEdges = true
		}
	}
	for pk, sibs := range parentSiblings {
		if parents := byKey[pk]; len(parents) > 0 {
			for _, p := range parents {
				for _, child := range sibs {
					if p != child {
						builder.AddUndirected(p, child, 1.0, graphppr.EdgeLineage)
						hasEdges = true
					}
				}
			}
		}
		if len(sibs) >= 2 && len(sibs) <= bridgeLineageMaxDF {
			builder.AddFeatureGroup(sibs, nil, depth, bridgeLineageMaxDF, graphppr.EdgeLineage)
			hasEdges = true
		}
	}

	resolveNodes := func(ref string) []uint32 {
		if ref == "" {
			return nil
		}
		if nodes := byKey[ref]; len(nodes) > 0 {
			return nodes
		}
		return byID[ref]
	}

	for i := range depth {
		if !eligible[i] {
			continue
		}
		u := uint32(i)
		s := hits[i].Session
		if orig := s.OrigKey(); orig != "" {
			for _, v := range resolveNodes(orig) {
				if u != v {
					builder.AddUndirected(u, v, 1.0, graphppr.EdgeTwin)
					hasEdges = true
				}
			}
		}
		if former := s.FormerKey(); former != "" {
			for _, v := range resolveNodes(former) {
				if u != v {
					builder.AddUndirected(u, v, 1.0, graphppr.EdgeTwin)
					hasEdges = true
				}
			}
		}
	}

	for _, edge := range coOpens {
		if edge.Weight <= 0 || edge.A == "" || edge.B == "" || edge.A == edge.B {
			continue
		}
		nodesA := resolveNodes(edge.A)
		nodesB := resolveNodes(edge.B)
		if len(nodesA) == 0 || len(nodesB) == 0 {
			continue
		}
		for _, u := range nodesA {
			for _, v := range nodesB {
				if u != v {
					builder.AddUndirected(u, v, edge.Weight, graphppr.EdgeCoOpen)
					hasEdges = true
				}
			}
		}
	}

	if !hasEdges {
		return hits
	}

	g := builder.Build()
	seeds := make([]uint32, 0, bridgeLead)
	for i := range min(bridgeLead, depth) {
		if eligible[i] {
			seeds = append(seeds, uint32(i))
		}
	}
	if len(seeds) == 0 {
		return hits
	}

	pprScores := g.ForwardPushPPR(seeds, nil, graphppr.PushOptions{
		Alpha:     0.15,
		Epsilon:   1e-4,
		MaxPushes: 65536,
	})
	if len(pprScores) == 0 {
		return hits
	}

	reach := make(map[uint32]float64, len(pprScores))
	for _, ns := range pprScores {
		if ns.Score > 0 {
			reach[ns.Node] = float64(ns.Score)
		}
	}

	type cand struct {
		at     int
		weight float64
	}
	var cands []cand
	for k := insertAt; k < depth; k++ {
		if !eligible[k] {
			continue
		}
		ppr := reach[uint32(k)]
		if ppr <= 0 {
			continue
		}
		w := 0.0
		for _, t := range missing {
			if sessionHolds(hits[k].Session, t) {
				if v := idf[t]; v > 0 {
					w += v
				} else {
					w++
				}
			}
		}
		if w > 0 {
			cands = append(cands, cand{k, w * (1.0 + ppr)})
		}
	}
	if len(cands) == 0 {
		return hits
	}
	// Highest uncovered weight * (1 + PPR) first (ties keep original rank).
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].weight > cands[j].weight })
	if len(cands) > slotsAvail {
		cands = cands[:slotsAvail]
	}
	picked := make(map[int]bool, len(cands))
	for _, c := range cands {
		picked[c.at] = true
	}
	out := make([]Hit, 0, len(hits))
	out = append(out, hits[:insertAt]...)
	for _, c := range cands {
		out = append(out, hits[c.at])
	}
	for k := insertAt; k < len(hits); k++ {
		if !picked[k] {
			out = append(out, hits[k])
		}
	}
	end := min(insertAt+len(cands), len(out))
	ceil := out[insertAt-1].Score
	for i := end - 1; i >= insertAt; i-- {
		if next := i + 1; next < len(out) && out[i].Score < out[next].Score {
			out[i].Score = out[next].Score
		}
		if out[i].Score > ceil {
			out[i].Score = ceil
		}
	}
	return out
}

func canonicalBridgeFile(raw string) (string, bool) {
	p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	p = strings.TrimRight(p, "/")
	if p == "" || p == "." {
		return "", false
	}
	var base, dir string
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		base = p[i+1:]
		rest := strings.TrimRight(p[:i], "/")
		if j := strings.LastIndexByte(rest, '/'); j >= 0 {
			dir = rest[j+1:]
		} else {
			dir = rest
		}
	} else {
		base = p
	}
	baseLow := strings.ToLower(base)
	if baseLow == "" || baseLow == "." || genericBridgeBasenames[baseLow] {
		return "", false
	}
	if dir != "" && dir != "." {
		return strings.ToLower(dir) + "/" + baseLow, true
	}
	return baseLow, true
}

func sessionOpeningHash(s model.Session) uint64 {
	for _, msg := range s.Messages {
		if (msg.Role != model.RoleUser && msg.Role != model.RoleSummary) || msg.Time.IsZero() {
			continue
		}
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			continue
		}
		if len(text) > bridgeOpeningBytes {
			text = text[:bridgeOpeningBytes]
		}
		h := fnv.New64a()
		_, _ = h.Write([]byte(s.Harness))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(strconv.FormatInt(msg.Time.UnixMilli(), 10)))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(text))
		if sum := h.Sum64(); sum != 0 {
			return sum
		}
		return 1
	}
	return 0
}

func sessionErrorHashes(s model.Session) []uint64 {
	var out []uint64
	seen := make(map[uint64]bool)
	readBytes := 0
	for i, m := range s.Messages {
		if i >= bridgeScanMessages || readBytes >= bridgeScanBytes {
			break
		}
		if m.Role != model.RoleToolOutput {
			continue
		}
		text := m.Text
		if room := bridgeScanBytes - readBytes; len(text) > room {
			text = text[:room]
		}
		readBytes += len(text)
		for rawLine := range strings.SplitSeq(text, "\n") {
			norm, ok := normalizeBridgeErrorLine(rawLine)
			if !ok {
				continue
			}
			h := fnv.New64a()
			_, _ = h.Write([]byte(norm))
			sum := h.Sum64()
			if sum == 0 {
				sum = 1
			}
			if seen[sum] {
				continue
			}
			seen[sum] = true
			out = append(out, sum)
			if len(out) >= bridgeMaxErrPerSess {
				return out
			}
		}
	}
	return out
}

func normalizeBridgeErrorLine(raw string) (string, bool) {
	t := strings.TrimSpace(raw)
	if len(t) < 12 || len(t) > 240 {
		return "", false
	}
	if strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		return "", false
	}
	low := lower(t)
	if !hasErrorMarker(low) {
		return "", false
	}
	// Mask volatile digits (ports, pids, hex addresses, line numbers) so two
	// occurrences of the same underlying error hash identically.
	var b strings.Builder
	b.Grow(len(low))
	inDigit := false
	for _, r := range low {
		if r >= '0' && r <= '9' {
			if !inDigit {
				b.WriteByte('#')
				inDigit = true
			}
			continue
		}
		inDigit = false
		b.WriteRune(r)
	}
	return b.String(), true
}

func hasErrorMarker(low string) bool {
	for _, marker := range []string{
		"panic:", "fatal:", "error:", "err!", "traceback", "exception:",
		"modulenotfounderror", "importerror", "syntaxerror", "typeerror",
		"undefined:", "cannot find", "no such file", "permission denied",
		"connection refused", "eaddrinuse", "address already in use",
		"timed out", "exit code ", "exit status ", "segmentation fault",
		"enoent", "eacces", "failed:",
	} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

// sessionEntities are the name-shaped tokens a session says: identifiers,
// paths, ticket numbers, capitalised names. Query terms are not bridges — they
// are what the hop is meant to cover.
func sessionEntities(s model.Session, isTerm map[string]bool) map[string]bool {
	out := map[string]bool{}
	read := 0
	add := func(text string) {
		for _, tok := range strings.FieldsFunc(text, entityBreak) {
			tok = strings.Trim(tok, ".-/_")
			if len([]rune(tok)) < bridgeMinEntityRunes {
				continue
			}
			if !entityShaped(tok) {
				continue
			}
			low := lower(tok)
			if isTerm[low] {
				continue
			}
			out[low] = true
		}
	}
	add(s.Title)
	for i, m := range s.Messages {
		if i >= bridgeScanMessages || read >= bridgeScanBytes {
			break
		}
		if m.Role == "wrote" {
			continue
		}
		text := m.Text
		if room := bridgeScanBytes - read; len(text) > room {
			text = text[:room]
		}
		read += len(text)
		add(text)
	}
	return out
}

func entityBreak(r rune) bool {
	return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.' || r == '/' || r == '#')
}

// entityShaped is a token that names one thing: it carries a digit, an
// underscore, a path or a dotted name, an inner capital (camelCase), or is a
// capitalised word that is not the start of a sentence's ordinary prose.
func entityShaped(tok string) bool {
	if !strings.ContainsFunc(tok, unicode.IsLetter) {
		return false
	}
	if SymbolShaped(tok) || strings.HasPrefix(tok, "#") {
		return true
	}
	rs := []rune(tok)
	for _, r := range rs[1:] {
		if unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

func dedupe(terms []string) []string {
	seen := make(map[string]bool, len(terms))
	out := make([]string, 0, len(terms))
	for _, t := range terms {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}
