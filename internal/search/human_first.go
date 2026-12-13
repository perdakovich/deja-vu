package search

import (
	"slices"
	"sort"
	"strings"

	"github.com/vshulcz/deja-vu/internal/model"
)

// ParentLookup resolves a parent session by (harness, id) when a subagent or
// agent-opened hit's parent is not already present in the ranked hit slice.
type ParentLookup func(harness, id string) (model.Session, bool)

func isSubagentSession(s model.Session) bool {
	switch s.Kind {
	case model.KindSubagent, model.KindSidechain, model.KindSubagentFork:
		return true
	}
	return false
}

func isSyntheticSession(s model.Session) bool {
	if s.Harness == model.NotesHarness {
		return false
	}
	switch s.Kind {
	case "artifact", "swarm":
		return true
	}
	return strings.HasPrefix(s.ID, "artifact-") || strings.HasPrefix(s.ID, "swarm-") ||
		strings.HasPrefix(s.OrigID, "artifact-") || strings.HasPrefix(s.OrigID, "swarm-")
}

func isHumanConversation(s model.Session) bool {
	if s.Harness == model.NotesHarness {
		return true
	}
	return !isSyntheticSession(s) && !isSubagentSession(s) && !s.AgentTitle
}

func humanFirstBucket(s model.Session) int {
	if s.Harness == model.NotesHarness {
		return 0
	}
	if isSyntheticSession(s) {
		return 1
	}
	if isSubagentSession(s) || s.AgentTitle {
		return 2
	}
	return 0
}

func sessionIdentityKey(harness, id string) string {
	return harness + "\x00" + id
}

func cloneHitForRollup(h Hit) Hit {
	cp := h
	if len(h.Snippets) > 0 {
		cp.Snippets = append([]string(nil), h.Snippets...)
	}
	if len(h.snipTexts) > 0 {
		cp.snipTexts = append([]string(nil), h.snipTexts...)
	}
	if len(h.quoted) > 0 {
		cp.quoted = append([]string(nil), h.quoted...)
	}
	if len(h.matched) > 0 {
		cp.matched = append([]int(nil), h.matched...)
	}
	return cp
}

func mergeChildHitIntoParent(dst *Hit, child Hit) {
	dst.Count += child.Count
	if child.Score > dst.Score {
		dst.Score = child.Score
	}
	if child.LexRaw > dst.LexRaw {
		dst.LexRaw = child.LexRaw
	}
	if child.LexCov > dst.LexCov {
		dst.LexCov = child.LexCov
	}
	if child.Strict {
		dst.Strict = true
	}
	for i, sn := range child.Snippets {
		if len(dst.Snippets)+len(dst.snipTexts) >= 3 {
			break
		}
		if sn == "" || slices.Contains(dst.Snippets, sn) {
			continue
		}
		dst.Snippets = append(dst.Snippets, sn)
		if i < len(child.quoted) {
			dst.quoted = append(dst.quoted, child.quoted[i])
		}
	}
	for _, raw := range child.snipTexts {
		if len(dst.Snippets)+len(dst.snipTexts) >= 3 {
			break
		}
		if raw == "" || slices.Contains(dst.snipTexts, raw) || slices.Contains(dst.quoted, raw) {
			continue
		}
		dst.snipTexts = append(dst.snipTexts, raw)
	}
}

// HumanFirstRank applies human-first post-ranking over hits:
//  1. Collapses subagent (KindSubagent/KindSidechain/KindSubagentFork) and
//     AgentTitle hits onto their matched Parent human conversation when that
//     ancestor is present in hits (climbing unmatched intermediate hops via
//     parentLookup). Subagents whose human parent did not match keep their own
//     identity and count rather than fabricating hits on a 0-match parent.
//  2. Demotes synthetic sessions (artifact-*/swarm-*) and remaining subagent
//     or orphan agent-opened sessions below human-prompted conversations while
//     preserving relative order inside each tier and keeping scores
//     monotonically non-increasing.
func HumanFirstRank(hits []Hit, parentLookup ParentLookup) []Hit {
	if len(hits) == 0 {
		return hits
	}
	byIdentity := make(map[string]int, len(hits)*2)
	for i, h := range hits {
		k := sessionIdentityKey(h.Session.Harness, h.Session.ID)
		if _, exists := byIdentity[k]; !exists {
			byIdentity[k] = i
		}
		if h.Session.OrigID != "" {
			okKey := sessionIdentityKey(h.Session.Harness, h.Session.OrigID)
			if _, exists := byIdentity[okKey]; !exists {
				byIdentity[okKey] = i
			}
		}
	}

	resolveMatchedHumanParent := func(s model.Session) (model.Session, int, bool) {
		curr := s
		visited := map[string]bool{sessionIdentityKey(curr.Harness, curr.ID): true}
		for range 4 {
			if curr.Parent == "" {
				return model.Session{}, -1, false
			}
			pKey := sessionIdentityKey(curr.Harness, curr.Parent)
			if visited[pKey] {
				return model.Session{}, -1, false
			}
			visited[pKey] = true
			if idx, ok := byIdentity[pKey]; ok {
				cand := hits[idx].Session
				if isHumanConversation(cand) {
					return cand, idx, true
				}
				curr = cand
				continue
			}
			if parentLookup != nil {
				cand, found := parentLookup(curr.Harness, curr.Parent)
				if !found {
					return model.Session{}, -1, false
				}
				if isHumanConversation(cand) {
					// Ancestor has 0 matches in hits: do not replace the
					// matching subagent with an unmatched parent.
					return model.Session{}, -1, false
				}
				curr = cand
				continue
			}
			return model.Session{}, -1, false
		}
		return model.Session{}, -1, false
	}

	out := make([]Hit, 0, len(hits))
	slotByKey := make(map[string]int, len(hits))
	consumed := make([]bool, len(hits))

	for i, h := range hits {
		if consumed[i] {
			continue
		}
		if (isSubagentSession(h.Session) || h.Session.AgentTitle) && !isSyntheticSession(h.Session) && h.Session.Parent != "" {
			if parent, existingIdx, ok := resolveMatchedHumanParent(h.Session); ok {
				pk := sessionIdentityKey(parent.Harness, parent.ID)
				if slot, exists := slotByKey[pk]; exists {
					mergeChildHitIntoParent(&out[slot], h)
					continue
				}
				merged := cloneHitForRollup(hits[existingIdx])
				mergeChildHitIntoParent(&merged, h)
				consumed[existingIdx] = true
				slotByKey[pk] = len(out)
				out = append(out, merged)
				continue
			}
		}
		hk := sessionIdentityKey(h.Session.Harness, h.Session.ID)
		if _, exists := slotByKey[hk]; exists {
			continue
		}
		slotByKey[hk] = len(out)
		out = append(out, cloneHitForRollup(h))
	}

	if len(out) <= 1 {
		return out
	}

	hasHuman := false
	hasDemoted := false
	for _, h := range out {
		if humanFirstBucket(h.Session) == 0 {
			hasHuman = true
		} else {
			hasDemoted = true
		}
	}
	if !hasHuman || !hasDemoted {
		return out
	}

	sort.SliceStable(out, func(i, j int) bool {
		return humanFirstBucket(out[i].Session) < humanFirstBucket(out[j].Session)
	})

	// Keep scores monotonically non-increasing after demotion so any caller
	// reading Score sees the same human-first order.
	for i := 1; i < len(out); i++ {
		if out[i-1].Score > 0 && out[i].Score > out[i-1].Score {
			out[i].Score = out[i-1].Score * 0.99
		}
	}
	return out
}
