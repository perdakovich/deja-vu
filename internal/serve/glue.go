package serve

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/query"
	"github.com/vshulcz/deja-vu/internal/usage"
)

var (
	dejaCiteURIRE  = regexp.MustCompile(`(?i)deja://session/(?:([a-zA-Z0-9_-]+)/)?([A-Za-z0-9][A-Za-z0-9._-]{3,127})`)
	dejaCiteTagRE  = regexp.MustCompile(`(?i)\bdeja:(?:([a-zA-Z0-9_-]+):)?([A-Za-z0-9][A-Za-z0-9._-]{3,127})`)
	convCiteURIRE  = regexp.MustCompile(`(?i)conversation://([A-Za-z0-9][A-Za-z0-9._-]{5,127})`)
	dejaCLIShowRE  = regexp.MustCompile(`(?i)\bdeja\s+(?:show|inspect|ctx|context)\s+[` + "`" + `"']?(?:([a-zA-Z0-9_-]+):)?([A-Za-z0-9][A-Za-z0-9._-]{5,127})[` + "`" + `"']?`)
	recallBlockRE  = regexp.MustCompile(`(?is)(?:<deja-recall>.*?</deja-recall>|&lt;deja-recall&gt;.*?&lt;/deja-recall&gt;)`)
	noisyGlueFiles = map[string]bool{
		"readme.md":         true,
		"gemini.md":         true,
		"agents.md":         true,
		"claude.md":         true,
		"go.mod":            true,
		"go.sum":            true,
		"package.json":      true,
		"package-lock.json": true,
		"pnpm-lock.yaml":    true,
		"yarn.lock":         true,
		"cargo.toml":        true,
		"cargo.lock":        true,
		"makefile":          true,
		"dockerfile":        true,
		".gitignore":        true,
		"license":           true,
	}
	nonIDKeywords = map[string]bool{
		"session": true, "spine": true, "state": true, "effects": true,
		"lineage": true, "resources": true, "timeline": true, "compactions": true,
		"search": true, "recall": true, "orient": true, "blame": true,
		"stats": true, "serve": true, "help": true,
	}
)

type rawCitationRef struct {
	harnessHint string
	id          string
}

type coOpenPeer struct {
	entry  *catalogEntry
	count  int
	weight float32
}

type coOpenPair struct {
	from   *catalogEntry
	to     *catalogEntry
	count  int
	weight float32
}

type glueSnapshot struct {
	stamp        string
	byShortID    map[string][]*catalogEntry
	wornByID     map[string]int
	cites        map[string][]*catalogEntry
	citedBy      map[string][]*catalogEntry
	forkChildren map[string][]*catalogEntry
	coOpenByKey  map[string][]coOpenPeer
	coOpenPairs  []coOpenPair
}

func canonicalGlueFileKey(raw string) string {
	sp := safePath(raw)
	if sp == "" {
		return ""
	}
	norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(sp), `\`, "/"))
	norm = strings.TrimPrefix(norm, "./")
	norm = strings.Trim(norm, "/")
	if norm == "" || norm == "." || norm == ".." {
		return ""
	}
	if !strings.ContainsRune(norm, '/') && !strings.ContainsRune(norm, '.') {
		return ""
	}
	base := path.Base(norm)
	if noisyGlueFiles[base] {
		return ""
	}
	parts := strings.Split(norm, "/")
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" && p != "." && p != ".." {
			cleaned = append(cleaned, p)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	if len(cleaned) > 3 {
		cleaned = cleaned[len(cleaned)-3:]
	}
	return strings.Join(cleaned, "/")
}

func usageFileStamp(indexDir string) string {
	dir := strings.TrimSpace(indexDir)
	if dir == "" {
		return ""
	}
	var b strings.Builder
	for _, p := range []string{usage.Path(dir), usage.ACTRPath(dir)} {
		if fi, err := os.Stat(p); err == nil {
			b.WriteString(strconv.FormatInt(fi.ModTime().UnixNano(), 10))
			b.WriteByte(':')
			b.WriteString(strconv.FormatInt(fi.Size(), 10))
		}
		b.WriteByte(';')
	}
	return b.String()
}

func stripRecallBlocks(s string) string {
	if s == "" {
		return ""
	}
	if indexFoldASCII(s, "deja-recall", 0) < 0 {
		return s
	}
	return recallBlockRE.ReplaceAllString(s, " ")
}

func extractCitationRefsFromText(raw string) []rawCitationRef {
	s := stripRecallBlocks(raw)
	if s == "" {
		return nil
	}
	if indexFoldASCII(s, "deja", 0) < 0 && indexFoldASCII(s, "conversation://", 0) < 0 {
		return nil
	}
	var out []rawCitationRef
	seen := make(map[string]bool, 4)
	push := func(h, id string) {
		h = strings.ToLower(strings.TrimSpace(h))
		id = strings.TrimRight(strings.TrimSpace(id), ".,;:!?)`\"']")
		if len(id) < 4 || strings.HasPrefix(id, "-") {
			return
		}
		lowID := strings.ToLower(id)
		if nonIDKeywords[lowID] {
			return
		}
		k := h + "\x00" + lowID
		if !seen[k] {
			seen[k] = true
			out = append(out, rawCitationRef{harnessHint: h, id: id})
		}
	}
	for _, m := range dejaCiteURIRE.FindAllStringSubmatch(s, 32) {
		if len(m) >= 3 {
			push(m[1], m[2])
		}
	}
	for _, m := range dejaCiteTagRE.FindAllStringSubmatch(s, 32) {
		if len(m) >= 3 {
			// Guard against matching `deja://session/...` as `deja:` if any slipped through.
			if strings.EqualFold(m[1], "session") {
				continue
			}
			push(m[1], m[2])
		}
	}
	for _, m := range convCiteURIRE.FindAllStringSubmatch(s, 32) {
		if len(m) >= 2 {
			push("conversation", m[1])
		}
	}
	for _, m := range dejaCLIShowRE.FindAllStringSubmatch(s, 32) {
		if len(m) >= 3 {
			push(m[1], m[2])
		}
	}
	return out
}

func resolveCitationTarget(snap *catalogSnapshot, byShortID map[string][]*catalogEntry, ref rawCitationRef) *catalogEntry {
	if snap == nil || ref.id == "" {
		return nil
	}
	h := ref.harnessHint
	if h == "conversation" {
		if ent := findCatalogEntryWithShort(snap, byShortID, "antigravity", ref.id); ent != nil {
			return ent
		}
		return findCatalogEntryWithShort(snap, byShortID, "", ref.id)
	}
	return findCatalogEntryWithShort(snap, byShortID, h, ref.id)
}

func findCatalogEntryWithShort(snap *catalogSnapshot, byShortID map[string][]*catalogEntry, harness, id string) *catalogEntry {
	if snap == nil {
		return nil
	}
	harness = strings.ToLower(strings.TrimSpace(harness))
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	if harness != "" {
		if ent, ok := snap.byKey[model.SessionKey(harness, id)]; ok {
			return ent
		}
	} else if cands := snap.byID[id]; len(cands) > 0 {
		return cands[0]
	}
	if len(id) < 6 {
		return nil
	}
	low := strings.ToLower(id)
	if byShortID != nil {
		for _, ent := range byShortID[low] {
			if harness == "" || ent.meta.Harness == harness {
				return ent
			}
		}
	}
	var matched *catalogEntry
	for _, ent := range snap.entries {
		if harness != "" && ent.meta.Harness != harness {
			continue
		}
		if strings.EqualFold(ent.shortID, id) {
			return ent
		}
		if strings.HasPrefix(strings.ToLower(ent.meta.ID), low) {
			if matched == nil {
				matched = ent
			} else if matched.key != ent.key {
				// Ambiguous arbitrary prefix -> refuse unless exact shortID matched above.
				return nil
			}
		}
	}
	return matched
}

func (e *Engine) getGlueSnapshot(snap *catalogSnapshot) *glueSnapshot {
	if snap == nil {
		return &glueSnapshot{}
	}
	wantStamp := snap.stamp + "|" + snap.policyStamp + "|" + usageFileStamp(e.cfg.IndexDir)
	e.glueMu.Lock()
	if e.glueState != nil && e.glueStamp == wantStamp {
		gs := e.glueState
		e.glueMu.Unlock()
		return gs
	}
	e.glueMu.Unlock()

	built := buildGlueSnapshot(snap, e.cfg.IndexDir, e.now())
	built.stamp = wantStamp

	e.glueMu.Lock()
	e.glueStamp = wantStamp
	e.glueState = built
	e.glueMu.Unlock()
	return built
}

func buildGlueSnapshot(snap *catalogSnapshot, indexDir string, now time.Time) *glueSnapshot {
	gs := &glueSnapshot{
		byShortID:    make(map[string][]*catalogEntry, len(snap.entries)),
		wornByID:     make(map[string]int),
		cites:        make(map[string][]*catalogEntry),
		citedBy:      make(map[string][]*catalogEntry),
		forkChildren: make(map[string][]*catalogEntry),
		coOpenByKey:  make(map[string][]coOpenPeer),
	}
	for _, ent := range snap.entries {
		if ent.shortID != "" {
			low := strings.ToLower(ent.shortID)
			gs.byShortID[low] = append(gs.byShortID[low], ent)
		}
		if !ent.isSpawned && ent.parentKey != "" {
			gs.forkChildren[ent.parentKey] = append(gs.forkChildren[ent.parentKey], ent)
		}
	}

	if strings.TrimSpace(indexDir) != "" {
		for id, n := range usage.WornSessions(indexDir) {
			if n > gs.wornByID[id] {
				gs.wornByID[id] = n
			}
		}
		for id, n := range usage.WornSessionsForRanking(indexDir) {
			if n > gs.wornByID[id] {
				gs.wornByID[id] = n
			}
		}
		for _, ce := range usage.CoOpenEdges(indexDir, now) {
			aEnt := findCatalogEntryWithShort(snap, gs.byShortID, "", ce.A)
			bEnt := findCatalogEntryWithShort(snap, gs.byShortID, "", ce.B)
			if aEnt == nil || bEnt == nil || aEnt.key == bEnt.key {
				continue
			}
			gs.coOpenByKey[aEnt.key] = append(gs.coOpenByKey[aEnt.key], coOpenPeer{entry: bEnt, count: ce.Count, weight: ce.Weight})
			gs.coOpenByKey[bEnt.key] = append(gs.coOpenByKey[bEnt.key], coOpenPeer{entry: aEnt, count: ce.Count, weight: ce.Weight})
			from, to := aEnt, bEnt
			if !aEnt.meta.Updated.IsZero() && !bEnt.meta.Updated.IsZero() && bEnt.meta.Updated.Before(aEnt.meta.Updated) {
				from, to = bEnt, aEnt
			}
			gs.coOpenPairs = append(gs.coOpenPairs, coOpenPair{from: from, to: to, count: ce.Count, weight: ce.Weight})
		}
	}

	// Scan in-memory summary/title/note metadata for explicit cross-session citations (0 disk I/O).
	seenEdge := make(map[string]bool)
	addCiteEdge := func(src, dst *catalogEntry) {
		if src == nil || dst == nil || src.key == dst.key {
			return
		}
		ek := src.key + "\x00" + dst.key
		if seenEdge[ek] {
			return
		}
		seenEdge[ek] = true
		gs.cites[src.key] = append(gs.cites[src.key], dst)
		gs.citedBy[dst.key] = append(gs.citedBy[dst.key], src)
	}
	for _, ent := range snap.entries {
		for _, field := range []string{ent.meta.Settled, ent.meta.LifecycleNote, ent.meta.Title} {
			for _, ref := range extractCitationRefsFromText(field) {
				if dst := resolveCitationTarget(snap, gs.byShortID, ref); dst != nil {
					addCiteEdge(ent, dst)
				}
			}
		}
	}

	return gs
}

func (gs *glueSnapshot) wornCount(ent *catalogEntry) int {
	if gs == nil || ent == nil || len(gs.wornByID) == 0 {
		return 0
	}
	n := gs.wornByID[ent.meta.ID]
	if s := gs.wornByID[ent.shortID]; s > n {
		n = s
	}
	if k := gs.wornByID[ent.key]; k > n {
		n = k
	}
	return n
}

func isImportedTwinCandidate(m index.SessionMeta) bool {
	if strings.TrimSpace(m.OrigID) == "" || m.IsPromotedNote() {
		return false
	}
	return m.IsImported() || strings.TrimSpace(m.From) != "" || strings.HasPrefix(m.ID, "imported-")
}

func sharedTwinsForEntry(snap *catalogSnapshot, ent *catalogEntry) []*catalogEntry {
	if snap == nil || ent == nil {
		return nil
	}
	var out []*catalogEntry
	seen := map[string]bool{ent.key: true}
	add := func(peer *catalogEntry) {
		if peer == nil || seen[peer.key] {
			return
		}
		seen[peer.key] = true
		out = append(out, peer)
	}
	// Local session -> imported peers whose OrigID points here.
	for _, twin := range snap.byOrigID[ent.meta.ID] {
		if isImportedTwinCandidate(twin.meta) && twin.meta.Harness == ent.meta.Harness {
			add(twin)
		}
	}
	// Imported session -> original session and sibling imports sharing OrigID under the same harness.
	if isImportedTwinCandidate(ent.meta) {
		if orig := strings.TrimSpace(ent.meta.OrigID); orig != "" {
			for _, local := range snap.byID[orig] {
				if local.meta.Harness == ent.meta.Harness {
					add(local)
				}
			}
			for _, sib := range snap.byOrigID[orig] {
				if isImportedTwinCandidate(sib.meta) && sib.meta.Harness == ent.meta.Harness {
					add(sib)
				}
			}
		}
	}
	return out
}

func episodeGlueSummary(snap *catalogSnapshot, gs *glueSnapshot, ent *catalogEntry) (reusedCount, citedByCount, trailCount int) {
	if snap == nil || gs == nil || ent == nil {
		return 0, 0, 0
	}
	citedByCount = len(gs.citedBy[ent.key])
	reusedCount = max(gs.wornCount(ent), citedByCount)

	peers := make(map[string]bool, 8)
	addPeer := func(p *catalogEntry) {
		if p != nil && p.key != ent.key && !p.isSpawned {
			peers[p.key] = true
		}
	}
	for _, p := range gs.cites[ent.key] {
		addPeer(p)
	}
	for _, p := range gs.citedBy[ent.key] {
		addPeer(p)
	}
	for _, cp := range gs.coOpenByKey[ent.key] {
		addPeer(cp.entry)
	}
	if !ent.isSpawned && ent.parentKey != "" {
		addPeer(snap.byKey[ent.parentKey])
	}
	for _, fc := range gs.forkChildren[ent.key] {
		addPeer(fc)
	}
	if ent.meta.Opening != 0 {
		for _, op := range snap.byOpening[ent.meta.Opening] {
			addPeer(op)
		}
	}
	for _, tw := range sharedTwinsForEntry(snap, ent) {
		addPeer(tw)
	}
	for _, rawP := range ent.meta.Touched {
		fk := canonicalGlueFileKey(rawP)
		if fk == "" {
			continue
		}
		filePeers := snap.byFileLow[fk]
		if len(filePeers) > 1 && len(filePeers) <= 16 {
			for _, fp := range filePeers {
				addPeer(fp)
				if len(peers) >= 24 {
					break
				}
			}
		}
		if len(peers) >= 24 {
			break
		}
	}
	return reusedCount, citedByCount, len(peers)
}

func makeRelatedEpisode(peer *catalogEntry, kind, reason, note string, now time.Time) RelatedEpisode {
	return RelatedEpisode{
		Kind:         kind,
		ID:           safeSessionID(peer.meta.ID),
		ShortID:      peer.shortID,
		Harness:      peer.meta.Harness,
		HarnessColor: peer.harnessColor,
		Project:      peer.projectSafe,
		Title:        peer.title,
		Updated:      formatRFC3339(peer.meta.Updated),
		RelativeTime: formatRelativeTime(peer.meta.Updated, now),
		Reason:       safeLine(reason),
		Note:         safeLine(note),
	}
}

func (e *Engine) buildSessionGlue(snap *catalogSnapshot, gs *glueSnapshot, ent *catalogEntry, rawMsgs []model.Message, now time.Time) ([]RelatedEpisode, []CitationItem, int, int) {
	if snap == nil || ent == nil {
		return nil, nil, 0, 0
	}
	if gs == nil {
		gs = e.getGlueSnapshot(snap)
	}

	related := make([]RelatedEpisode, 0, 12)
	citations := make([]CitationItem, 0, 8)
	seenPeer := map[string]bool{ent.key: true}
	seenCite := make(map[string]bool, 8)

	addCitation := func(item CitationItem) {
		if len(citations) >= 32 {
			return
		}
		key := item.Direction + "\x00" + strings.ToLower(item.Target)
		if seenCite[key] {
			return
		}
		seenCite[key] = true
		citations = append(citations, item)
	}

	// 1. Outgoing citations in transcript turns (skipping RoleWrote and <deja-recall> blocks).
	for idx, m := range rawMsgs {
		if m.Role == model.RoleWrote || strings.TrimSpace(m.Text) == "" {
			continue
		}
		clean := safeText(stripRecallBlocks(m.Text))
		for _, ref := range extractCitationRefsFromText(clean) {
			dst := resolveCitationTarget(snap, gs.byShortID, ref)
			if dst != nil && dst.key == ent.key {
				continue
			}
			seqCopy := idx
			if dst != nil && !isLivePolicyBlocked(dst) {
				targetToken := dst.meta.Harness + ":" + safeSessionID(dst.meta.ID)
				addCitation(CitationItem{
					Target:    targetToken,
					ID:        safeSessionID(dst.meta.ID),
					ShortID:   dst.shortID,
					Harness:   dst.meta.Harness,
					Title:     dst.title,
					Direction: "cites",
					Seq:       &seqCopy,
				})
				if !seenPeer[dst.key] && len(related) < 24 {
					seenPeer[dst.key] = true
					rel := makeRelatedEpisode(dst, "cites", fmt.Sprintf("cited at #%d", idx), "", now)
					rel.TurnIndex = idx
					related = append(related, rel)
				}
			} else if dst == nil {
				// Unresolved external or pruned citation token (still useful in the Citations list).
				tok := safeSessionID(ref.id)
				if ref.harnessHint != "" && ref.harnessHint != "conversation" {
					tok = safeSessionID(ref.harnessHint) + ":" + tok
				}
				if tok != "" && !strings.EqualFold(tok, ent.meta.ID) && !strings.EqualFold(tok, ent.shortID) {
					addCitation(CitationItem{
						Target:    tok,
						Direction: "cites",
						Seq:       &seqCopy,
					})
				}
			}
		}
	}

	// Outgoing citations from metadata (Settled / LifecycleNote) not already captured.
	for _, metaText := range []string{ent.meta.Settled, ent.meta.LifecycleNote} {
		for _, ref := range extractCitationRefsFromText(safeText(metaText)) {
			dst := resolveCitationTarget(snap, gs.byShortID, ref)
			if dst == nil || dst.key == ent.key || isLivePolicyBlocked(dst) {
				continue
			}
			addCitation(CitationItem{
				Target:    dst.meta.Harness + ":" + safeSessionID(dst.meta.ID),
				ID:        safeSessionID(dst.meta.ID),
				ShortID:   dst.shortID,
				Harness:   dst.meta.Harness,
				Title:     dst.title,
				Direction: "cites",
			})
			if !seenPeer[dst.key] && len(related) < 24 {
				seenPeer[dst.key] = true
				related = append(related, makeRelatedEpisode(dst, "cites", "cited in summary", "", now))
			}
		}
	}

	// 2. Incoming citations (`cited_by`): warm metadata graph + bounded exact-token trigram lookup.
	citedByPeers := make([]*catalogEntry, 0, len(gs.citedBy[ent.key])+4)
	citedBySeen := map[string]bool{ent.key: true}
	for _, src := range gs.citedBy[ent.key] {
		if src != nil && !citedBySeen[src.key] && !isLivePolicyBlocked(src) {
			citedBySeen[src.key] = true
			citedByPeers = append(citedByPeers, src)
		}
	}
	if strings.TrimSpace(e.cfg.IndexDir) != "" {
		tokens := make([]string, 0, 2)
		if len(ent.shortID) >= 8 {
			tokens = append(tokens, ent.shortID)
		}
		if len(ent.meta.ID) >= 8 && !strings.EqualFold(ent.meta.ID, ent.shortID) {
			tokens = append(tokens, ent.meta.ID)
		}
		for _, tok := range tokens {
			if len(citedByPeers) >= 12 {
				break
			}
			hits, err := index.SearchDetailed(e.cfg.IndexDir, query.Options{
				Query:      tok,
				Window:     12,
				Activation: policy.ActivationSearch,
			})
			if err != nil {
				continue
			}
			for _, hs := range hits.Sessions {
				src := snap.byKey[hs.Key()]
				if src == nil || citedBySeen[src.key] || isLivePolicyBlocked(src) {
					continue
				}
				verified := false
				for _, m := range hs.Messages {
					if m.Role == model.RoleWrote {
						continue
					}
					for _, ref := range extractCitationRefsFromText(m.Text) {
						if resolved := resolveCitationTarget(snap, gs.byShortID, ref); resolved != nil && resolved.key == ent.key {
							verified = true
							break
						}
					}
					if verified {
						break
					}
				}
				if verified {
					citedBySeen[src.key] = true
					citedByPeers = append(citedByPeers, src)
				}
			}
		}
	}
	for _, src := range citedByPeers {
		addCitation(CitationItem{
			Target:    src.meta.Harness + ":" + safeSessionID(src.meta.ID),
			ID:        safeSessionID(src.meta.ID),
			ShortID:   src.shortID,
			Harness:   src.meta.Harness,
			Title:     src.title,
			Direction: "cited_by",
		})
		if !seenPeer[src.key] && len(related) < 24 {
			seenPeer[src.key] = true
			related = append(related, makeRelatedEpisode(src, "cited_by", "cited this", "", now))
		}
	}

	// 3. Shared-from imported twins (strictly guarded by IsImported()).
	for _, twin := range sharedTwinsForEntry(snap, ent) {
		if seenPeer[twin.key] || isLivePolicyBlocked(twin) || len(related) >= 24 {
			continue
		}
		seenPeer[twin.key] = true
		reason := "synced twin"
		if twin.sharedFrom != "" {
			reason = "shared from " + twin.sharedFrom
		} else if ent.sharedFrom != "" {
			reason = "origin for " + ent.sharedFrom
		}
		related = append(related, makeRelatedEpisode(twin, "shared_from", reason, "", now))
	}

	// 4. Fork / shared-opening peers.
	if !ent.isSpawned && ent.parentKey != "" {
		if p := snap.byKey[ent.parentKey]; p != nil && !seenPeer[p.key] && !isLivePolicyBlocked(p) && len(related) < 24 {
			seenPeer[p.key] = true
			related = append(related, makeRelatedEpisode(p, "fork", "branched from", "", now))
		}
	}
	for _, fc := range gs.forkChildren[ent.key] {
		if !seenPeer[fc.key] && !isLivePolicyBlocked(fc) && len(related) < 24 {
			seenPeer[fc.key] = true
			related = append(related, makeRelatedEpisode(fc, "fork", "branched into", "", now))
		}
	}
	if ent.meta.Opening != 0 {
		for _, op := range snap.byOpening[ent.meta.Opening] {
			if !seenPeer[op.key] && !isLivePolicyBlocked(op) && len(related) < 24 {
				seenPeer[op.key] = true
				related = append(related, makeRelatedEpisode(op, "fork", "shared opening", "", now))
			}
		}
	}

	// 5. Memex ACT-R co-opened associative trails.
	for _, cp := range gs.coOpenByKey[ent.key] {
		if cp.entry == nil || seenPeer[cp.entry.key] || isLivePolicyBlocked(cp.entry) || len(related) >= 24 {
			continue
		}
		seenPeer[cp.entry.key] = true
		reason := "co-opened"
		if cp.count > 1 {
			reason = fmt.Sprintf("co-opened %d×", cp.count)
		}
		rel := makeRelatedEpisode(cp.entry, "co_open", reason, "", now)
		rel.Count = cp.count
		related = append(related, rel)
	}

	// 6. Causal shared-file continuations (file_before / file_after).
	type fileCand struct {
		peer  *catalogEntry
		files []string
	}
	fileCandsByKey := make(map[string]*fileCand)
	for _, rawP := range ent.meta.Touched {
		fk := canonicalGlueFileKey(rawP)
		if fk == "" {
			continue
		}
		peers := snap.byFileLow[fk]
		if len(peers) <= 1 || len(peers) > 16 {
			continue
		}
		disp := path.Base(fk)
		for _, p := range peers {
			if seenPeer[p.key] || isLivePolicyBlocked(p) {
				continue
			}
			fc := fileCandsByKey[p.key]
			if fc == nil {
				fc = &fileCand{peer: p}
				fileCandsByKey[p.key] = fc
			}
			if !slices.Contains(fc.files, disp) && len(fc.files) < 4 {
				fc.files = append(fc.files, disp)
			}
		}
	}
	if len(fileCandsByKey) > 0 && len(related) < 24 {
		cands := make([]*fileCand, 0, len(fileCandsByKey))
		for _, fc := range fileCandsByKey {
			cands = append(cands, fc)
		}
		slices.SortFunc(cands, func(a, b *fileCand) int {
			if c := cmp.Compare(len(b.files), len(a.files)); c != 0 {
				return c
			}
			da := a.peer.meta.Updated.Sub(ent.meta.Updated).Abs()
			db := b.peer.meta.Updated.Sub(ent.meta.Updated).Abs()
			if c := cmp.Compare(da, db); c != 0 {
				return c
			}
			return strings.Compare(a.peer.key, b.peer.key)
		})
		addedFiles := 0
		for _, fc := range cands {
			if addedFiles >= 6 || len(related) >= 24 {
				break
			}
			seenPeer[fc.peer.key] = true
			kind := "file_before"
			prefix := "earlier: "
			if !ent.meta.Updated.IsZero() && fc.peer.meta.Updated.After(ent.meta.Updated) {
				kind = "file_after"
				prefix = "later: "
			}
			rel := makeRelatedEpisode(fc.peer, kind, prefix+strings.Join(fc.files, ", "), "", now)
			rel.SharedFiles = fc.files
			related = append(related, rel)
			addedFiles++
		}
	}

	citedByCount := len(citedByPeers)
	reusedCount := max(gs.wornCount(ent), citedByCount)
	return related, citations, reusedCount, citedByCount
}
