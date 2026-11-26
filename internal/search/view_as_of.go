package search

import (
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/cjkfold"
	"github.com/vshulcz/deja-vu/internal/model"
)

// ViewAsOf is the ranking read as of now: within a tight subject cluster — same
// project, matching the same rare query subject terms, high score parity, and
// overlapping content — the latest authoritative session takes the cluster's
// lead slot and the superseded pass moves below it.
//
// It runs strictly after fusion (and also on lexical searches). Dense vectors
// carry parametric priors of their own: an embedding scores standard defaults
// ("port 5432") close to or above newer project-specific overrides ("port 6433").
// Running post-fusion prevents the dense prior from resurrecting stale facts,
// while strict rare-subject + score-parity gating ensures unrelated newer
// sessions sharing generic boilerplate ("python", "file", "author") never
// teleport into rank #1.
//
// Nothing is hidden: the earlier pass stays on the page with its label and
// the id of the session that replaced it. A query asking about the past is
// left exactly as ranked.
func ViewAsOf(hits []Hit, query string, now time.Time) []Hit {
	if len(hits) < 2 || HistoricalQuery(query) {
		return hits
	}
	markEarlierAttemptsAt(hits, now)
	return promoteLatestInCluster(hits, query, now)
}

// viewAsOfStopwords are generic question/function words that never identify a
// specific subject cluster on their own.
var viewAsOfStopwords = map[string]bool{
	"what": true, "who": true, "where": true, "when": true, "which": true,
	"why": true, "how": true, "does": true, "did": true, "the": true,
	"and": true, "for": true, "with": true, "from": true, "that": true,
	"this": true, "have": true, "has": true, "are": true, "was": true,
	"were": true, "been": true, "into": true, "about": true, "your": true,
	"their": true, "they": true, "them": true, "some": true, "more": true,
	"than": true, "then": true, "will": true, "would": true, "could": true,
	"should": true, "can": true, "not": true, "but": true, "all": true,
	"any": true, "one": true, "two": true, "currently": true, "current": true,
	"now": true, "latest": true, "new": true, "still": true, "currently's": true,
	"tell": true, "show": true, "find": true, "give": true, "use": true,
	"using": true, "used": true, "make": true, "get": true, "set": true,
}

func viewAsOfQueryTerms(q string) []string {
	raw := temporalWords(lower(q))
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, w := range raw {
		w = strings.Trim(w, "'\".,/\\-_")
		if len([]rune(w)) < 3 || viewAsOfStopwords[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

func snippetWordSet(h Hit) map[string]bool {
	set := map[string]bool{}
	for _, sn := range h.Snippets {
		for w := range strings.FieldsSeq(lower(sn)) {
			if len(w) > 3 {
				set[w] = true
			}
		}
		for _, b := range cjkfold.Bigrams(sn) {
			set[b] = true
		}
	}
	return set
}

func hitHolds(h Hit, term string) bool {
	if sessionHolds(h.Session, term) {
		return true
	}
	for _, sn := range h.Snippets {
		if strings.Contains(lower(sn), term) {
			return true
		}
	}
	return false
}

// promoteLatestInCluster promotes the newest authoritative superseder into the
// leading slot held by an earlier pass it directly supersedes.
//
// Unlike markEarlierAttemptsAt (which is a passive UI hint using loose snippet
// overlap), promotion requires ALL of:
//  1. Same non-empty project, >= supersedeGap (1h) newer, not ahead of now,
//     neither notesHarness nor rejected.
//  2. Score parity: latest.Score >= 0.45 * stale.Score (accommodating worst-case
//     orthogonal dense priors where (1+0)/2 = 0.50 vs (1+1)/2 = 1.0, while still
//     blocking distant rank-30 low-score distractors).
//  3. Rare query-subject subset: when the query has content terms, latest must
//     hold ALL of the rarest min(2, len(staleMatched)) query terms held by
//     stale, >= 80% of all staleMatched terms, and at least one shared term
//     must be specific to the subject (page DF <= max(3, n/3), excluding
//     ubiquitous words like "python", "file", or "author").
//  4. Direct snippet overlap (>= 0.45) or shared touched file target.
func promoteLatestInCluster(hits []Hit, query string, now time.Time) []Hit {
	n := min(len(hits), earlierAttemptWindow)
	qTerms := viewAsOfQueryTerms(query)

	// Precompute per-hit query term membership and page-local DF.
	df := make(map[string]int, len(qTerms))
	holds := make([]map[string]bool, n)
	snips := make([]map[string]bool, n)
	for i := range n {
		snips[i] = snippetWordSet(hits[i])
		if len(qTerms) > 0 {
			m := make(map[string]bool, len(qTerms))
			for _, t := range qTerms {
				if hitHolds(hits[i], t) {
					m[t] = true
					df[t]++
				}
			}
			holds[i] = m
		}
	}

	// Sort qTerms rarest-first so index 0..1 name the query's identifying entity.
	if len(qTerms) > 1 {
		sort.SliceStable(qTerms, func(a, b int) bool {
			if df[qTerms[a]] != df[qTerms[b]] {
				return df[qTerms[a]] < df[qTerms[b]]
			}
			return len(qTerms[a]) > len(qTerms[b])
		})
	}
	specificDFCap := max(3, n/3)

	// Track sessions already promoted so we never oscillate.
	promoted := make(map[string]bool, n)
	for i := range n {
		stale := hits[i]
		if stale.Session.Harness == notesHarness || stale.Session.Project == "" {
			continue
		}
		if promoted[clusterID(stale.Session.Project, stale.Session.ID)] {
			continue
		}

		// Collect query terms held by stale (already ordered rarest-first).
		var staleMatched []string
		for _, t := range qTerms {
			if holds[i][t] {
				staleMatched = append(staleMatched, t)
			}
		}

		bestIdx := -1
		for j := i + 1; j < n; j++ {
			cand := hits[j]
			if cand.Session.Harness == notesHarness {
				continue
			}
			if cand.Lifecycle == model.LifecycleRejected || cand.Session.Lifecycle == model.LifecycleRejected {
				continue
			}
			if cand.Session.Project != stale.Session.Project {
				continue
			}
			if !cand.Session.Updated.After(stale.Session.Updated.Add(supersedeGap)) {
				continue
			}
			if cand.Session.Updated.After(now) {
				continue
			}
			// Score parity gate: competing fact updates score close to the old
			// fact (even under worst-case orthogonal dense priors: 0.50 vs 1.0);
			// distant unrelated hits never teleport into rank #1.
			if stale.Score > 0 && cand.Score < 0.45*stale.Score {
				continue
			}
			if stale.LexRaw > 0 && cand.LexRaw > 0 && cand.LexRaw < 0.55*stale.LexRaw {
				continue
			}
			// Direct content overlap or shared touched target.
			ov := snippetOverlap(snips[i], snips[j])
			if ov < 0.45 && !(ov > 0 && sharedTouchedTarget(stale.Session, cand.Session)) {
				continue
			}
			// Rare query-subject parity gate.
			if len(qTerms) > 0 {
				if len(staleMatched) == 0 {
					continue
				}
				rareNeed := min(2, len(staleMatched))
				rareOK := true
				hasSpecific := false
				sharedCount := 0
				for k, t := range staleMatched {
					if holds[j][t] {
						sharedCount++
						if df[t] <= specificDFCap {
							hasSpecific = true
						}
					} else if k < rareNeed {
						rareOK = false
						break
					}
				}
				if !rareOK || !hasSpecific {
					continue
				}
				if len(staleMatched) >= 2 && float64(sharedCount)/float64(len(staleMatched)) < 0.80 {
					continue
				}
			}
			if bestIdx < 0 || cand.Session.Updated.After(hits[bestIdx].Session.Updated) {
				bestIdx = j
			}
		}
		if bestIdx < 0 {
			continue
		}
		latest := hits[bestIdx]
		stale.Superseded = latest.Session.Updated.Local().Format("2006-01-02")
		stale.SupersededBy = latest.Session.ID
		hiScore, loScore := stale.Score, latest.Score
		if latest.Score > hiScore {
			hiScore, loScore = latest.Score, stale.Score
		}
		hiLex, loLex := stale.LexRaw, latest.LexRaw
		if latest.LexRaw > hiLex {
			hiLex, loLex = latest.LexRaw, stale.LexRaw
		}
		latest.Score, latest.LexRaw = hiScore, hiLex
		stale.Score, stale.LexRaw = loScore, loLex
		hits[i] = latest
		hits[bestIdx] = stale
		holds[i], holds[bestIdx] = holds[bestIdx], holds[i]
		snips[i], snips[bestIdx] = snips[bestIdx], snips[i]
		promoted[clusterID(latest.Session.Project, latest.Session.ID)] = true
	}
	return hits
}

func clusterID(project, id string) string { return project + "\x00" + id }

// historicalWords are the words a question about the past is asked with.
var historicalWords = map[string]bool{
	"did": true, "was": true, "were": true, "had": true,
	"previous": true, "previously": true, "before": true, "originally": true,
	"original": true, "earlier": true, "earliest": true, "old": true,
	"older": true, "oldest": true, "formerly": true, "initially": true,
	"ago": true, "history": true, "historical": true, "prior": true,
}

// historicalPhrases are the multi-word forms of the same question.
var historicalPhrases = []string{"used to", "back then", "at first", "at the time", "in the past", "last time"}

// historicalDateToken matches a standalone year or calendar date token.
// Checked per temporalWord so hyphenated names like `api-2025` or paths like
// `internal/2025/config.go` are never misread as historical dates.
var historicalDateToken = regexp.MustCompile(`^(?:(?:19|20)\d{2}(?:-\d{2}(?:-\d{2})?)?|\d{1,2}/\d{1,2}/\d{2,4})$`)

// HistoricalQuery reports whether a query asks about the past rather than the
// current state. Words are split on whitespace and punctuation but not on the
// hyphen, so `old-config`, `new-api`, or `api-2025` is a name, never a
// temporal modifier.
func HistoricalQuery(q string) bool {
	low := lower(q)
	words := temporalWords(low)
	for _, w := range words {
		if historicalWords[w] || historicalDateToken.MatchString(w) {
			return true
		}
	}
	joined := " " + strings.Join(words, " ") + " "
	for _, p := range historicalPhrases {
		if strings.Contains(joined, " "+p+" ") {
			return true
		}
	}
	return false
}

// temporalWords splits a lowered query into words, keeping hyphens, dots,
// slashes and underscores inside a word: those join names, not clauses.
func temporalWords(low string) []string {
	return strings.FieldsFunc(low, func(r rune) bool {
		switch {
		case r == '-' || r == '_' || r == '.' || r == '/' || r == '\'':
			return false
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r > 0x7f:
			return false
		}
		return true
	})
}
