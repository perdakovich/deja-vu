package embed

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/search"
)

// semanticFloor avoids turning unrelated vectors into search results on
// high-baseline models (e.g. nomic-embed-text).
const semanticFloor = 0.55

// lowCosineFloor is the floor for embedding models whose cosine distribution
// separates relevant and unrelated passages around 0.40 rather than 0.55
// (e.g. voyage-4-large, text-embedding-3-* — #5970).
const lowCosineFloor = 0.40

// match is one vector's session, the record it came from and how close it
// scored — the unit both the served set and the held notes are kept in.
type match struct {
	session model.Session
	vector  Vector
	record  index.Record
	score   float64
}

// SemanticSearch searches every covered record and returns the best vector
// match per session. The caller is responsible for checking generation and
// endpoint availability before calling it.
func SemanticSearch(ctx context.Context, dir string, o search.Options, sidecar Sidecar, client *Client) ([]search.Hit, error) {
	query, err := client.embedQueryFor(ctx, sidecar, o.Query)
	if err != nil {
		return nil, err
	}
	return semanticHitsForQuery(dir, o, sidecar, query)
}

func semanticHitsForQuery(dir string, o search.Options, sidecar Sidecar, query []float32) ([]search.Hit, error) {
	return semanticHitsForQueryWithMode(dir, o, sidecar, query, true)
}

func semanticHitsForQueryWithMode(dir string, o search.Options, sidecar Sidecar, query []float32, zeroLex bool) ([]search.Hit, error) {
	if Stale(dir, sidecar) {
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
	if sameLayout(sidecar.Generation, gen) && o.Role == "" {
		if hits, ok, oerr := semanticHitsByOffset(dir, o, sidecar, query, byKey, zeroLex); ok || oerr != nil {
			return hits, oerr
		}
	}
	return semanticHitsViaCatalog(dir, gen, o, sidecar, query, byKey, zeroLex)
}

// identEntry is a 24-byte pointer-free (GC noscan) record locator streamed via
// index.WalkRecords so semantic search after an index rewrite or with --role
// never calls index.ReadRecords (~7 GiB Go heap per query on 1 GB stores).
type identEntry struct {
	offset int64
	ident  uint64
	keyID  uint32
	roleID uint16
}

type identCatalog struct {
	keys    []string
	roles   []string
	entries []identEntry // ascending by offset
	byIdent []uint32     // indices into entries, ascending by entries[i].ident (first seen kept)
}

var (
	identCatalogBuildMu sync.Mutex
	identCatalogMemo    struct {
		sync.Mutex
		dir   string
		gen   string
		ver   uint16
		cat   *identCatalog
		timer *time.Timer
	}
)

// TrimIdleCaches drops transient heap-backed sidecar and record-identity
// catalogs so a long-running unified daemon retains only cold-advised mmaps
// across idle periods.
func TrimIdleCaches() {
	identCatalogMemo.Lock()
	if identCatalogMemo.timer != nil {
		identCatalogMemo.timer.Stop()
		identCatalogMemo.timer = nil
	}
	identCatalogMemo.dir, identCatalogMemo.gen, identCatalogMemo.ver, identCatalogMemo.cat = "", "", 0, nil
	identCatalogMemo.Unlock()

	readMemo.Lock()
	clearMemoLocked()
	readMemo.Unlock()

	adviseColdMmapMemo()
}

func identKeyVersion(sidecarVer uint16) uint16 {
	if sidecarVer == 2 {
		return 2
	}
	return 3
}

func loadIdentCatalog(dir, gen string, sidecarVer uint16) (*identCatalog, error) {
	ver := identKeyVersion(sidecarVer)
	check := func() *identCatalog {
		identCatalogMemo.Lock()
		defer identCatalogMemo.Unlock()
		if identCatalogMemo.cat != nil &&
			identCatalogMemo.dir == dir &&
			identCatalogMemo.gen == gen &&
			identCatalogMemo.ver == ver {
			if identCatalogMemo.timer != nil {
				identCatalogMemo.timer.Stop()
			}
			identCatalogMemo.timer = time.AfterFunc(memoIdle, func() {
				identCatalogMemo.Lock()
				identCatalogMemo.dir, identCatalogMemo.gen, identCatalogMemo.cat = "", "", nil
				identCatalogMemo.Unlock()
			})
			return identCatalogMemo.cat
		}
		return nil
	}
	if cat := check(); cat != nil {
		return cat, nil
	}

	identCatalogBuildMu.Lock()
	defer identCatalogBuildMu.Unlock()
	if cat := check(); cat != nil {
		return cat, nil
	}

	identFn := identOf(sidecarVer)
	keyIdx := make(map[string]uint32, 1024)
	keys := make([]string, 0, 1024)
	roleIdx := make(map[string]uint16, 16)
	roles := make([]string, 0, 16)
	var entries []identEntry

	err := index.WalkRecords(dir, func(r index.OffsetRecord) error {
		kid, ok := keyIdx[r.Record.Key]
		if !ok {
			kid = uint32(len(keys)) //nolint:gosec // bounded session count
			kCopy := strings.Clone(r.Record.Key)
			keyIdx[kCopy] = kid
			keys = append(keys, kCopy)
		}
		rid, ok := roleIdx[r.Record.Role]
		if !ok {
			rid = uint16(len(roles)) //nolint:gosec // handful of roles
			rCopy := strings.Clone(r.Record.Role)
			roleIdx[rCopy] = rid
			roles = append(roles, rCopy)
		}
		entries = append(entries, identEntry{
			offset: r.Offset,
			ident:  identFn(r.Record),
			keyID:  kid,
			roleID: rid,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	order := make([]uint32, 0, len(entries))
	for i, e := range entries {
		if e.ident != 0 {
			order = append(order, uint32(i)) //nolint:gosec // bounded record count
		}
	}
	slices.SortFunc(order, func(a, b uint32) int {
		ia, ib := entries[a].ident, entries[b].ident
		if ia < ib {
			return -1
		}
		if ia > ib {
			return 1
		}
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	})
	// Keep only the first occurrence per Ident (matching newRecordLookup).
	byIdent := order[:0]
	var prevIdent uint64
	for i, idx := range order {
		id := entries[idx].ident
		if i > 0 && id == prevIdent {
			continue
		}
		prevIdent = id
		byIdent = append(byIdent, idx)
	}

	cat := &identCatalog{
		keys:    keys,
		roles:   roles,
		entries: entries,
		byIdent: byIdent,
	}
	identCatalogMemo.Lock()
	identCatalogMemo.dir, identCatalogMemo.gen, identCatalogMemo.ver, identCatalogMemo.cat = dir, gen, ver, cat
	if identCatalogMemo.timer != nil {
		identCatalogMemo.timer.Stop()
	}
	identCatalogMemo.timer = time.AfterFunc(memoIdle, func() {
		identCatalogMemo.Lock()
		identCatalogMemo.dir, identCatalogMemo.gen, identCatalogMemo.cat = "", "", nil
		identCatalogMemo.Unlock()
	})
	identCatalogMemo.Unlock()
	return cat, nil
}

func (c *identCatalog) findMeta(v Vector, layout bool) (offset int64, role string, ok bool) {
	// 1. Check direct byte offset first.
	pos, found := slices.BinarySearchFunc(c.entries, v.Offset, func(e identEntry, target int64) int {
		if e.offset < target {
			return -1
		}
		if e.offset > target {
			return 1
		}
		return 0
	})
	if found {
		e := c.entries[pos]
		if c.keys[e.keyID] == v.Key {
			if (v.Ident == 0 && layout) || (v.Ident != 0 && e.ident == v.Ident) {
				return e.offset, c.roles[e.roleID], true
			}
		}
	}
	if v.Ident == 0 {
		return 0, "", false
	}
	// 2. Fallback to RecordIdent lookup when offsets shifted after compaction.
	ipos, ifound := slices.BinarySearchFunc(c.byIdent, v.Ident, func(idx uint32, target uint64) int {
		id := c.entries[idx].ident
		if id < target {
			return -1
		}
		if id > target {
			return 1
		}
		return 0
	})
	if !ifound {
		return 0, "", false
	}
	e := c.entries[c.byIdent[ipos]]
	if c.keys[e.keyID] != v.Key {
		return 0, "", false
	}
	return e.offset, c.roles[e.roleID], true
}

func semanticHitsViaCatalog(dir, gen string, o search.Options, sidecar Sidecar, query []float32, byKey map[string]model.Session, zeroLex bool) ([]search.Hit, error) {
	cat, err := loadIdentCatalog(dir, gen, sidecar.Version)
	if err != nil {
		return nil, err
	}
	layout := sameLayout(sidecar.Generation, gen)
	out, best, heldNotes, floor := rankVectors(o, sidecar, query, byKey, zeroLex, func(v Vector) (index.Record, bool) {
		_, role, ok := cat.findMeta(v, layout)
		if !ok {
			return index.Record{}, false
		}
		return index.Record{Key: v.Key, Role: role}, true
	})
	if len(out) == 0 {
		return out, nil
	}
	hitOffsets := make([]int64, len(out))
	uniqueOffsets := make([]int64, 0, len(out))
	for i, hit := range out {
		m := hitMatch(hit, best, heldNotes, floor)
		off, _, ok := cat.findMeta(m.vector, layout)
		if !ok {
			hitOffsets[i] = -1
			continue
		}
		hitOffsets[i] = off
		uniqueOffsets = append(uniqueOffsets, off)
	}
	loaded, err := index.ReadRecordsAt(dir, uniqueOffsets)
	if err != nil {
		return nil, err
	}
	textByOff := make(map[int64]string, len(loaded))
	for _, r := range loaded {
		textByOff[r.Offset] = r.Record.Text
	}
	for i, hit := range out {
		q := o.Query
		if hit.Score < floor {
			q = ""
		}
		out[i].Snippets = []string{search.Snippet(textByOff[hitOffsets[i]], q)}
	}
	return out, nil
}

func semanticHitsByOffset(dir string, o search.Options, sidecar Sidecar, query []float32, byKey map[string]model.Session, zeroLex bool) ([]search.Hit, bool, error) {
	out, best, heldNotes, floor := rankVectors(o, sidecar, query, byKey, zeroLex, nil)
	offsets := make([]int64, 0, len(out))
	for _, hit := range out {
		offsets = append(offsets, hitMatch(hit, best, heldNotes, floor).vector.Offset)
	}
	records, err := index.ReadRecordsAt(dir, offsets)
	if err != nil {
		return nil, false, err
	}
	lookup := newRecordLookup(records, true, identOf(sidecar.Version))
	for i, hit := range out {
		found, ok := lookup.find(hitMatch(hit, best, heldNotes, floor).vector)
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

func hitMatch(hit search.Hit, best, heldNotes map[string]match, floor float64) match {
	if hit.Score < floor {
		return heldNotes[model.SessionKey(notesHarness, hit.Session.PromotedNoteID())]
	}
	return best[hit.Session.Key()]
}

func effectiveSemanticFloorFromScores(modelName string, scores []float64) float64 {
	low := strings.ToLower(modelName)
	for _, family := range []string{"voyage", "text-embedding-3", "embed-english", "embed-multilingual", "embed-v", "jina-embeddings"} {
		if strings.Contains(low, family) {
			return lowCosineFloor
		}
	}
	if len(scores) >= 8 {
		cp := slices.Clone(scores)
		sort.Float64s(cp)
		if p50 := cp[len(cp)/2]; p50 < 0.35 {
			return max(lowCosineFloor, p50+0.20)
		}
	}
	return semanticFloor
}

func effectiveSemanticFloor(modelName string, candidates map[string]match) float64 {
	scores := make([]float64, 0, len(candidates))
	for _, c := range candidates {
		scores = append(scores, c.score)
	}
	return effectiveSemanticFloorFromScores(modelName, scores)
}

func rankVectors(o search.Options, sidecar Sidecar, query []float32, byKey map[string]model.Session, zeroLex bool, find func(Vector) (index.Record, bool)) ([]search.Hit, map[string]match, map[string]match, float64) {
	candidates := make(map[string]match)
	var zeroHash [16]byte
	seenByKey := make(map[string]map[[16]byte]struct{})
	uniqCounts := make(map[string]int)
	for _, vector := range sidecar.Vectors {
		if len(vector.Values) > 0 {
			if vector.textHash != zeroHash {
				hm := seenByKey[vector.Key]
				if hm == nil {
					hm = make(map[[16]byte]struct{})
					seenByKey[vector.Key] = hm
				}
				if _, dup := hm[vector.textHash]; !dup {
					hm[vector.textHash] = struct{}{}
					uniqCounts[vector.Key]++
				}
			} else {
				uniqCounts[vector.Key]++
			}
		}
		session, ok := byKey[vector.Key]
		if !ok {
			continue
		}
		var record index.Record
		if find != nil {
			record, ok = find(vector)
			if !ok || (o.Role != "" && !model.RoleMatches(record.Role, o.Role)) {
				continue
			}
		}
		score := Cosine(query, vector.Values)
		if old, ok := candidates[vector.Key]; !ok || score > old.score {
			candidates[vector.Key] = match{session: session, vector: vector, record: record, score: score}
		}
	}
	floor := effectiveSemanticFloor(sidecar.Model, candidates)
	useEB := len(sidecar.Vectors) >= 32 && sidecar.Dim >= 16
	var bg background
	if useEB {
		bg = queryBackground(query, sidecar)
		if bg.sigma > 0 && bg.tau > 0 {
			floor = bg.med + tailOnset*bg.tau*bg.sigma
		}
	}
	if useEB && bg.sigma > 0 {
		for key, m := range candidates {
			m.score, _ = bg.sidakCosine(m.score, uniqCounts[key])
			candidates[key] = m
		}
	}
	codingFloor, webChatFloor, blockWebChat := semanticFloorsForQuery(o, floor, bg, useEB, zeroLex)
	return finalizeSemanticRankWithPolicy(o, candidates, codingFloor, webChatFloor, blockWebChat)
}

func finalizeSemanticRank(o search.Options, candidates map[string]match, floor float64) ([]search.Hit, map[string]match, map[string]match, float64) {
	return finalizeSemanticRankWithPolicy(o, candidates, floor, floor, false)
}

func finalizeSemanticRankWithPolicy(o search.Options, candidates map[string]match, floor, webChatFloor float64, blockWebChat bool) ([]search.Hit, map[string]match, map[string]match, float64) {
	best := make(map[string]match)
	heldNotes := make(map[string]match)
	for key, m := range candidates {
		candFloor := floor
		if isWebChatHarness(m.session.Harness) && o.Harness == "" {
			if blockWebChat {
				continue
			}
			candFloor = webChatFloor
		}
		if m.score < candFloor {
			// A promoted note is held rather than dropped. It is one distilled
			// line where its transcript is a whole session, so it is often
			// worded further from the query than the source it was made from —
			// and then the floor cut the note while serving the source, which
			// is the answer `promote` says it just put in front (#2803). It is
			// only ever served beside that source, below.
			if noteID := m.session.PromotedNoteID(); noteID != "" {
				nkey := model.SessionKey(notesHarness, noteID)
				if old, ok := heldNotes[nkey]; !ok || m.score > old.score {
					heldNotes[nkey] = m
				}
			}
			continue
		}
		best[key] = m
	}
	out := make([]search.Hit, 0, len(best))
	for _, found := range best {
		out = append(out, search.Hit{
			Session:    found.session,
			Count:      0,
			Snippets:   []string{search.Snippet(found.record.Text, o.Query)},
			Score:      found.score,
			Tier:       search.TierSemantic,
			TierDetail: fmt.Sprintf("%.2f", found.score),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if !out[i].Session.Updated.Equal(out[j].Session.Updated) {
			return out[i].Session.Updated.After(out[j].Session.Updated)
		}
		return out[i].Session.ID < out[j].Session.ID
	})
	out = withHeldNotes(out, heldNotes)
	search.LiftNotesAboveTheirSource(out)
	if len(out) > 10 {
		out = out[:10]
	}
	return out, best, heldNotes, floor
}

// notesHarness is the pseudo-harness deja files its own notes under.
const notesHarness = model.NotesHarness

// withHeldNotes puts back the notes the floor cut, but only those whose own
// source is being served — a note nobody asked about stays out, and one that
// distils an answer already in the answer travels with it.
//
// Before the lift below, so the pair is ordered by the same rule every other
// tier uses, and before the cut to ten, so a note cannot be the element the
// truncation takes.
func withHeldNotes(out []search.Hit, held map[string]match) []search.Hit {
	if len(held) == 0 {
		return out
	}
	for _, hit := range out {
		if hit.Session.Harness == notesHarness {
			continue
		}
		for _, noteID := range hit.Session.CandidatePromotedNoteIDs() {
			found, ok := held[model.SessionKey(notesHarness, noteID)]
			if !ok {
				continue
			}
			out = append(out, search.Hit{
				Session:    found.session,
				Snippets:   []string{search.Snippet(found.record.Text, "")},
				Score:      found.score,
				Tier:       search.TierSemantic,
				TierDetail: fmt.Sprintf("%.2f", found.score),
			})
		}
	}
	return out
}
