package embed

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/search"
)

// RerankMmap reorders lexical hits using zero-heap mmap-backed vector similarity.
func RerankMmap(ctx context.Context, hits []search.Hit, query string, m *MmapSidecar, client *Client) ([]search.Hit, error) {
	if len(hits) == 0 || m == nil || m.Count() == 0 {
		return hits, nil
	}
	q, err := client.embedQueryForMmap(ctx, m, query)
	if err != nil {
		return nil, err
	}
	return fuseHybridMmap(hits, nil, q, m), nil
}

// RerankAndFuseMmap reorders lexical candidates and fuses semantic-only rescues
// using zero-heap mmap-backed retrieval (Stage-1 RaBitQ + Stage-2 Centered LVQ8).
func RerankAndFuseMmap(ctx context.Context, dir string, hits []search.Hit, o search.Options, m *MmapSidecar, client *Client) ([]search.Hit, bool, error) {
	if len(hits) == 0 || m == nil || m.Count() == 0 {
		return hits, false, nil
	}
	if strongLexical(hits, o.Query) {
		out := search.ViewAsOf(hits, o.Query, o.Clock())
		search.LiftNotesAboveTheirSource(out)
		return out, false, nil
	}
	q, err := client.embedQueryForMmap(ctx, m, o.Query)
	if err != nil {
		return nil, false, err
	}
	var extra []search.Hit
	if dir != "" {
		semHits, _ := semanticHitsForQueryMmapWithMode(dir, o, m, q, false)
		lexKeys := make(map[string]bool, len(hits))
		for _, h := range hits {
			lexKeys[h.Session.Key()] = true
		}
		for _, h := range semHits {
			if !lexKeys[h.Session.Key()] {
				extra = append(extra, h)
			}
		}
	}
	fused := fuseHybridMmap(hits, extra, q, m)
	if o.DeferSnippets {
		search.RenderSnippets(fused, o, 50)
	}
	fused = search.ViewAsOf(fused, o.Query, o.Clock())
	search.LiftNotesAboveTheirSource(fused)
	return fused, len(extra) > 0, nil
}

func fuseHybridMmap(hits, extra []search.Hit, q []float32, m *MmapSidecar) []search.Hit {
	bg := m.queryBackground(q)
	allWanted := make(map[string]bool, len(hits)+len(extra))
	for _, h := range hits {
		allWanted[h.Session.Key()] = true
	}
	for _, h := range extra {
		allWanted[h.Session.Key()] = true
	}
	cosines := m.scoreWantedSessions(q, allWanted)
	uniqCounts := make(map[string]int, len(allWanted))
	for k := range allWanted {
		uniqCounts[k] = m.SessionUniqueCount(k)
	}
	return fuseHybridScored(hits, extra, bg, cosines, uniqCounts)
}

// SemanticSearchMmap searches covered records via zero-heap MmapSidecar and returns
// the best Sidak-debiased vector match per session.
func SemanticSearchMmap(ctx context.Context, dir string, o search.Options, m *MmapSidecar, client *Client) ([]search.Hit, error) {
	if m == nil {
		return nil, errors.New("nil mmap sidecar")
	}
	q, err := client.embedQueryForMmap(ctx, m, o.Query)
	if err != nil {
		return nil, err
	}
	return semanticHitsForQueryMmap(dir, o, m, q)
}

func semanticHitsForQueryMmap(dir string, o search.Options, m *MmapSidecar, query []float32) ([]search.Hit, error) {
	return semanticHitsForQueryMmapWithMode(dir, o, m, query, true)
}

func semanticHitsForQueryMmapWithMode(dir string, o search.Options, m *MmapSidecar, query []float32, zeroLex bool) ([]search.Hit, error) {
	if StaleMmap(dir, m) {
		return nil, nil
	}
	metaSessions, err := index.RecentMatching(dir, 0, o)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]model.Session, len(metaSessions))
	for _, s := range metaSessions {
		byKey[s.Key()] = s
	}
	gen, err := index.Generation(dir)
	if err != nil {
		return nil, err
	}
	if sameLayout(m.Generation(), gen) && o.Role == "" {
		if hits, ok, oerr := semanticHitsByOffsetMmap(dir, o, m, query, byKey, zeroLex); ok || oerr != nil {
			return hits, oerr
		}
	}
	return semanticHitsViaCatalogMmap(dir, gen, o, m, query, byKey, zeroLex)
}

func semanticHitsByOffsetMmap(dir string, o search.Options, m *MmapSidecar, query []float32, byKey map[string]model.Session, zeroLex bool) ([]search.Hit, bool, error) {
	matches := m.maxSessionMatches(query, func(k string) bool {
		_, ok := byKey[k]
		return ok
	})
	out, best, heldNotes, floor := rankMmapMatches(o, m, query, byKey, matches, zeroLex)
	if len(out) == 0 {
		return out, true, nil
	}
	offsets := make([]int64, 0, len(out))
	for _, hit := range out {
		bm := hitMmapMatch(hit, best, heldNotes, floor)
		offsets = append(offsets, bm.vector.Offset)
	}
	records, err := index.ReadRecordsAt(dir, offsets)
	if err != nil {
		return nil, false, err
	}
	lookup := newRecordLookup(records, true, identOf(m.Version()))
	for i, hit := range out {
		found, ok := lookup.find(hitMmapMatch(hit, best, heldNotes, floor).vector)
		if !ok {
			return nil, false, nil
		}
		q := o.Query
		if hit.Score < floor {
			q = ""
		}
		out[i].Snippets = []string{search.Snippet(found.Record.Text, q)}
	}
	return out, true, nil
}

func semanticHitsViaCatalogMmap(dir, gen string, o search.Options, m *MmapSidecar, query []float32, byKey map[string]model.Session, zeroLex bool) ([]search.Hit, error) {
	layout := sameLayout(m.Generation(), gen)
	if o.Role == "" {
		return semanticHitsByIdentMmap(dir, layout, o, m, query, byKey, zeroLex)
	}
	cat, err := loadIdentCatalog(dir, gen, m.Version())
	if err != nil {
		return nil, err
	}
	matches := m.maxSessionMatchesWithRole(query, byKey, cat, layout, o.Role)

	out, best, heldNotes, floor := rankMmapMatches(o, m, query, byKey, matches, zeroLex)
	if len(out) == 0 {
		return out, nil
	}
	// Resolve catalog offsets and verify role metadata for every winning hit.
	resolved := make([]search.Hit, 0, len(out))
	hitOffsets := make([]int64, 0, len(out))
	uniqueOffsets := make([]int64, 0, len(out))
	for _, hit := range out {
		bm := hitMmapMatch(hit, best, heldNotes, floor)
		off, role, ok := cat.findMeta(bm.vector, layout)
		if !ok || !model.RoleMatches(role, o.Role) {
			continue
		}
		resolved = append(resolved, hit)
		hitOffsets = append(hitOffsets, off)
		uniqueOffsets = append(uniqueOffsets, off)
	}
	if len(resolved) == 0 {
		return nil, nil
	}
	loaded, err := index.ReadRecordsAt(dir, uniqueOffsets)
	if err != nil {
		return nil, err
	}
	textByOff := make(map[int64]string, len(loaded))
	for _, r := range loaded {
		textByOff[r.Offset] = r.Record.Text
	}
	for i, hit := range resolved {
		q := o.Query
		if hit.Score < floor {
			q = ""
		}
		resolved[i].Snippets = []string{search.Snippet(textByOff[hitOffsets[i]], q)}
	}
	return resolved, nil
}

// semanticHitsByIdentMmap resolves snippets for top-K winning sessions after an
// index rewrite without scanning records.bin into a process-wide identCatalog.
func semanticHitsByIdentMmap(dir string, layout bool, o search.Options, m *MmapSidecar, query []float32, byKey map[string]model.Session, zeroLex bool) ([]search.Hit, error) {
	matches := m.maxSessionMatches(query, func(k string) bool {
		_, ok := byKey[k]
		return ok
	})
	out, best, heldNotes, floor := rankMmapMatches(o, m, query, byKey, matches, zeroLex)
	if len(out) == 0 {
		return out, nil
	}
	type keyIdent struct {
		key   string
		ident uint64
	}
	wantKeys := make(map[string]bool, len(out))
	wantIdents := make(map[keyIdent]bool, len(out))
	var layoutZeroOffsets []int64
	for _, hit := range out {
		v := hitMmapMatch(hit, best, heldNotes, floor).vector
		if v.Ident != 0 {
			wantKeys[v.Key] = true
			wantIdents[keyIdent{key: v.Key, ident: v.Ident}] = true
		} else if layout {
			layoutZeroOffsets = append(layoutZeroOffsets, v.Offset)
		}
	}
	var zeroByOff map[int64]index.Record
	if len(layoutZeroOffsets) > 0 {
		loaded, err := index.ReadRecordsAt(dir, layoutZeroOffsets)
		if err != nil {
			return nil, err
		}
		zeroByOff = make(map[int64]index.Record, len(loaded))
		for _, rec := range loaded {
			zeroByOff[rec.Offset] = rec.Record
		}
	}
	identFn := identOf(m.Version())
	var textByIdent map[keyIdent]string
	if len(wantKeys) > 0 {
		for attempt := range 2 {
			textByIdent = make(map[keyIdent]string, len(wantIdents))
			err := index.EachRecordForKeys(dir, wantKeys, func(r index.Record) {
				ki := keyIdent{key: r.Key, ident: identFn(r)}
				if !wantIdents[ki] {
					return
				}
				if _, seen := textByIdent[ki]; !seen {
					textByIdent[ki] = r.Text
				}
			})
			if err == nil {
				break
			}
			if attempt == 1 || !strings.Contains(err.Error(), "rebuilt while this read was in flight") {
				return nil, err
			}
		}
	}
	resolved := make([]search.Hit, 0, len(out))
	for _, hit := range out {
		v := hitMmapMatch(hit, best, heldNotes, floor).vector
		var text string
		var ok bool
		if v.Ident != 0 {
			text, ok = textByIdent[keyIdent{key: v.Key, ident: v.Ident}]
		} else if layout {
			if rec, found := zeroByOff[v.Offset]; found && rec.Key == v.Key {
				text, ok = rec.Text, true
			}
		}
		if !ok {
			continue
		}
		q := o.Query
		if hit.Score < floor {
			q = ""
		}
		hit.Snippets = []string{search.Snippet(text, q)}
		resolved = append(resolved, hit)
	}
	if len(resolved) == 0 {
		return nil, nil
	}
	return resolved, nil
}

func (m *MmapSidecar) maxSessionMatchesWithRole(query []float32, byKey map[string]model.Session, cat *identCatalog, layout bool, roleFilter string) map[string]mmapSessionBest {
	r := m.region
	defer r.scheduleAdviseCold()
	var qSum, qNormSq float64
	for _, x := range query {
		fx := float64(x)
		qSum += fx
		qNormSq += fx * fx
	}
	if qNormSq == 0 {
		return nil
	}
	var qHat []float32
	var qHatSum, qHatDotMu float32
	if r.format == "DJV3" {
		var ok bool
		qHat, qHatSum, ok = normalizeQuery(query)
		if !ok {
			return nil
		}
		qHatDotMu = dotFloat32Slice(qHat, r.djv3.muGlobal)
	}
	out := make(map[string]mmapSessionBest, 64)
	uScores := make(map[uint32]float64, 128)

	switch r.format {
	case "DJV3", "DJV2":
		if r.dim > 0 && r.uniqueVecs > 0 {
			for i := range r.count {
				if r.shadowed != nil && r.shadowed[i] {
					continue
				}
				key := r.keys[r.baseKidAt(i)]
				if _, ok := byKey[key]; !ok {
					continue
				}
				vec := Vector{Offset: r.baseOffsetAt(i), Ident: r.baseIdentAt(i), Key: key}
				_, role, ok := cat.findMeta(vec, layout)
				if !ok || (roleFilter != "" && !model.RoleMatches(role, roleFilter)) {
					continue
				}
				vid := r.baseVidAt(i)
				sc, computed := uScores[vid]
				if !computed {
					sc = r.exactScoreUnique(int(vid), query, qHat, qSum, qNormSq, qHatSum, qHatDotMu)
					uScores[vid] = sc
				}
				prev := out[key]
				if !prev.has || sc > prev.score {
					out[key] = mmapSessionBest{offset: vec.Offset, ident: vec.Ident, score: sc, has: true}
				}
			}
		}
	case "DJV1":
		for i, v := range r.djv1Vecs {
			if r.shadowed != nil && r.shadowed[i] {
				continue
			}
			if _, ok := byKey[v.Key]; !ok {
				continue
			}
			_, role, ok := cat.findMeta(v, layout)
			if !ok || (roleFilter != "" && !model.RoleMatches(role, roleFilter)) {
				continue
			}
			sc := Cosine(query, v.Values)
			prev := out[v.Key]
			if !prev.has || sc > prev.score {
				out[v.Key] = mmapSessionBest{offset: v.Offset, ident: v.Ident, score: sc, has: true}
			}
		}
	}
	for _, wv := range r.walVecs {
		if _, ok := byKey[wv.Key]; !ok {
			continue
		}
		_, role, ok := cat.findMeta(wv, layout)
		if !ok || (roleFilter != "" && !model.RoleMatches(role, roleFilter)) {
			continue
		}
		sc := Cosine(query, wv.Values)
		prev := out[wv.Key]
		if !prev.has || sc > prev.score {
			out[wv.Key] = mmapSessionBest{offset: wv.Offset, ident: wv.Ident, score: sc, has: true}
		}
	}
	return out
}

func rankMmapMatches(o search.Options, m *MmapSidecar, query []float32, byKey map[string]model.Session, matches map[string]mmapSessionBest, zeroLex bool) ([]search.Hit, map[string]match, map[string]match, float64) {
	candidates := make(map[string]match, len(matches))
	rawScores := make([]float64, 0, len(matches))
	for key, bm := range matches {
		sess, ok := byKey[key]
		if !ok || !bm.has {
			continue
		}
		candidates[key] = match{
			session: sess,
			vector:  Vector{Offset: bm.offset, Ident: bm.ident, Key: key},
			score:   bm.score,
		}
		rawScores = append(rawScores, bm.score)
	}
	floor := effectiveSemanticFloorFromScores(m.Model(), rawScores)
	useEB := m.Count() >= 32 && m.Dim() >= 16
	var bg background
	if useEB {
		bg = m.queryBackground(query)
		if bg.sigma > 0 && bg.tau > 0 {
			floor = bg.med + tailOnset*bg.tau*bg.sigma
		}
	}
	for key, cm := range candidates {
		if useEB && bg.sigma > 0 {
			cm.score, _ = bg.sidakCosine(cm.score, m.SessionUniqueCount(key))
			candidates[key] = cm
		}
	}
	codingFloor, webChatFloor, blockWebChat := semanticFloorsForQuery(o, floor, bg, useEB, zeroLex)
	return finalizeSemanticRankWithPolicy(o, candidates, codingFloor, webChatFloor, blockWebChat)
}

func hitMmapMatch(hit search.Hit, best, heldNotes map[string]match, floor float64) match {
	return hitMatch(hit, best, heldNotes, floor)
}

// VerifySidecarCanary verifies that the live embedding client matches the vector
// subspace stored in dir's sidecar (returning cosine, ok, err).
func VerifySidecarCanary(ctx context.Context, dir string, client *Client) (float64, bool, error) {
	if client == nil {
		return 0, false, errors.New("nil embedding client")
	}
	snap, err := index.OpenRecordSnapshot(dir)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = snap.Close() }()

	mm, err := OpenMmap(dir)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = mm.Close() }()

	r := mm.region
	if r.count == 0 || r.dim == 0 {
		return 1, true, nil
	}

	var targetIdent uint64
	var targetKey string
	var storedVec []float32
	if r.format == "DJV3" && r.djv3.hasCanary && len(r.djv3.canaryVec) == r.dim {
		targetIdent = r.djv3.canaryIdent
		storedVec = r.djv3.canaryVec
		for i := range r.count {
			if r.baseIdentAt(i) == targetIdent && targetIdent != 0 {
				targetKey = r.keys[r.baseKidAt(i)]
				break
			}
		}
	}
	if storedVec == nil || targetKey == "" {
		storedVec = nil
		targetKey = ""
		for i := r.count - 1; i >= 0; i-- {
			if r.shadowed != nil && r.shadowed[i] {
				continue
			}
			id := r.baseIdentAt(i)
			if id == 0 {
				continue
			}
			targetIdent = id
			if r.format == "DJV1" {
				targetKey = r.djv1Vecs[i].Key
				storedVec = r.djv1Vecs[i].Values
			} else if r.uniqueVecs > 0 {
				targetKey = r.keys[r.baseKidAt(i)]
				storedVec = make([]float32, r.dim)
				r.dequantizeUnique(int(r.baseVidAt(i)), storedVec)
			}
			break
		}
	}
	if len(storedVec) == 0 || targetIdent == 0 {
		return 1, true, nil
	}
	var normSq float64
	for _, x := range storedVec {
		normSq += float64(x) * float64(x)
	}
	if normSq == 0 {
		return 1, true, nil
	}

	errFound := errors.New("found canary")
	var canaryText string
	werr := snap.WalkRecords(func(rec index.OffsetRecord) error {
		if targetKey != "" && rec.Record.Key != targetKey {
			return nil
		}
		if RecordIdent(rec.Record) == targetIdent {
			if txt, ok := prepareEmbedText(rec.Record.Text); ok {
				canaryText = txt
				return errFound
			}
		}
		return nil
	})
	if werr != nil && !errors.Is(werr, errFound) {
		return 0, false, werr
	}
	if canaryText == "" {
		return 0, false, errors.New("canary record not found in index")
	}
	vecs, err := client.Embed(ctx, []string{client.PassagePrefix + canaryText})
	if err != nil {
		return 0, false, err
	}
	if len(vecs) != 1 || len(vecs[0]) != r.dim {
		return 0, false, fmt.Errorf("canary dimension mismatch: got %d, want %d", len(vecs[0]), r.dim)
	}
	cos := Cosine(vecs[0], storedVec)
	return cos, cos >= canaryMinCosine, nil
}
