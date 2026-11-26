package search

import (
	"regexp"
	"strings"
	"time"
)

// ViewAsOf is the ranking read as of now: within a subject cluster — same
// project, overlapping matches, the rule markEarlierAttempts already applies —
// the latest session takes the cluster's lead slot and the superseded pass
// moves below it.
//
// It runs strictly after fusion. The dense leg carries a prior of its own: an
// embedding scores "the limit is 5432" and "the limit is 6433" nearly alike,
// and whichever the model's parametric memory leans toward wins the cosine.
// Applied before fusion, the order it set was re-sorted by that cosine and a
// superseded fact came back to the top; applied after, nothing re-sorts it.
//
// Nothing is hidden: the earlier pass stays on the page with its label and
// the id of the session that replaced it. A query asking about the past is
// left exactly as ranked — "what did we use before pgx" is answered by the
// earlier pass, and moving it would be the regression.
func ViewAsOf(hits []Hit, query string, now time.Time) []Hit {
	if len(hits) < 2 || HistoricalQuery(query) {
		return hits
	}
	markEarlierAttemptsAt(hits, now)
	return promoteLatestInCluster(hits)
}

// promoteLatestInCluster promotes the latest superseder into the leading slot
// held by any earlier pass it replaces, swapping the superseded pass down to
// the superseder's old slot. That preserves unrelated distractors in place
// while letting the latest authoritative fact inherit the subject cluster's
// top rank.
func promoteLatestInCluster(hits []Hit) []Hit {
	n := min(len(hits), earlierAttemptWindow)
	for range n {
		moved := false
		pos := make(map[string]int, n)
		for i := range n {
			k := clusterID(hits[i].Session.Project, hits[i].Session.ID)
			if _, exists := pos[k]; !exists {
				pos[k] = i
			}
		}
		for i := range n {
			by := hits[i].SupersededBy
			if by == "" || hits[i].Session.Harness == notesHarness {
				continue
			}
			j, ok := pos[clusterID(hits[i].Session.Project, by)]
			if !ok || j <= i {
				continue
			}
			stale := hits[i]
			latest := hits[j]
			// Inherit the cluster's top score on the promoted latest hit and
			// stamp the demoted pass with the lower slot's score so scores
			// remain non-increasing if a caller re-sorts.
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
			hits[j] = stale
			moved = true
			break
		}
		if !moved {
			break
		}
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
