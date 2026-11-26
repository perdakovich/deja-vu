package search

import (
	"sort"
	"strings"
	"unicode"

	"github.com/vshulcz/deja-vu/internal/model"
)

// Rare-bridge multi-hop, one step and nothing persisted.
//
// A two-part question — "which migration broke the pgbouncer pool, and what
// did the fix in vault-sync change" — is often answered by two sessions: the
// first holds half the words and a rare name (a ticket, a file, a function),
// the second holds that same rare name and the other half. Neither ranks on
// both halves, so the second sits below the page. When the leading hits leave
// query words uncovered, a deeper hit that shares a rare entity with them and
// covers what they miss is the second hop.
//
// The graph is the page itself, built per query and thrown away: no store, no
// edges kept. A bridge hit is only ever placed at slot #4 or #5 — the first
// three single-hop answers are never displaced — and at most two are placed.

const (
	// bridgeLead is how many leading hits form the first hop.
	bridgeLead = 3
	// bridgeFirstSlot is where an injected bridge hit lands (0-based: #4).
	bridgeFirstSlot = 3
	// bridgeMax is how many bridge hits may be injected.
	bridgeMax = 2
	// bridgeDepth bounds how deep the page is searched for a second hop.
	bridgeDepth = 50
	// bridgeScanMessages bounds how much of one session is read for entities.
	bridgeScanMessages = 400
	// bridgeScanBytes bounds the same in text.
	bridgeScanBytes = 256 << 10
	// bridgeMinEntityRunes keeps short tokens out: a bridge is a name.
	bridgeMinEntityRunes = 5
)

// RareBridge injects up to two second-hop hits at slots #4/#5 when the leading
// hits leave query terms uncovered and a deeper hit shares a rare entity with
// them while covering what they miss. terms are the query's relevance terms;
// idf, when known, weighs which uncovered terms matter more.
func RareBridge(hits []Hit, terms []string, idf map[string]float64) []Hit {
	if len(hits) <= bridgeFirstSlot+1 || len(terms) < 2 {
		return hits
	}
	terms = dedupe(terms)
	lead := hits[:bridgeLead]
	covered := map[string]bool{}
	for _, h := range lead {
		for _, t := range terms {
			if !covered[t] && sessionHolds(h.Session, t) {
				covered[t] = true
			}
		}
	}
	var missing []string
	for _, t := range terms {
		if !covered[t] {
			missing = append(missing, t)
		}
	}
	if len(missing) == 0 || len(missing) == len(terms) {
		return hits
	}
	depth := min(len(hits), bridgeDepth)
	isTerm := make(map[string]bool, len(terms))
	for _, t := range terms {
		isTerm[t] = true
	}
	ents := make([]map[string]bool, depth)
	df := map[string]int{}
	for i := range depth {
		ents[i] = sessionEntities(hits[i].Session, isTerm)
		for e := range ents[i] {
			df[e]++
		}
	}
	// Rare on this page: held by at most two of its sessions, or a tenth of
	// a long page. A word the whole page shares links everything to
	// everything and so bridges nothing.
	rareMax := max(2, depth/10)
	bridges := map[string]bool{}
	for i := range bridgeLead {
		for e := range ents[i] {
			if df[e] <= rareMax {
				bridges[e] = true
			}
		}
	}
	if len(bridges) == 0 {
		return hits
	}
	type cand struct {
		at     int
		weight float64
	}
	var cands []cand
	for k := bridgeFirstSlot; k < depth; k++ {
		shares := false
		for e := range ents[k] {
			if bridges[e] {
				shares = true
				break
			}
		}
		if !shares {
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
			cands = append(cands, cand{k, w})
		}
	}
	if len(cands) == 0 {
		return hits
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].weight > cands[j].weight })
	if len(cands) > bridgeMax {
		cands = cands[:bridgeMax]
	}
	// The picks in their ranked order, so the higher one takes #4.
	sort.Slice(cands, func(i, j int) bool { return cands[i].at < cands[j].at })
	picked := make(map[int]bool, len(cands))
	for _, c := range cands {
		picked[c.at] = true
	}
	out := make([]Hit, 0, len(hits))
	out = append(out, hits[:bridgeFirstSlot]...)
	for _, c := range cands {
		out = append(out, hits[c.at])
	}
	for k := bridgeFirstSlot; k < len(hits); k++ {
		if !picked[k] {
			out = append(out, hits[k])
		}
	}
	// Scores follow the new order inside the slots that moved, so a caller
	// that re-sorts reads it back.
	for i := bridgeFirstSlot; i < bridgeFirstSlot+len(cands) && i < len(out); i++ {
		if next := i + 1; next < len(out) && out[i].Score < out[next].Score {
			out[i].Score = out[next].Score
		}
		if prev := out[i-1].Score; out[i].Score > prev {
			out[i].Score = prev
		}
	}
	return out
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
