package search

import (
	"regexp"
	"strings"
	"time"
)

// ViewAsOf is the ranking read as of now: within a subject cluster — same
// project, overlapping matches, the rule markEarlierAttempts already applies —
// the latest session leads and the pass it replaced sits directly beneath it.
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
	return demoteSuperseded(hits)
}

// demoteSuperseded moves each hit that names its superseder to just below that
// superseder when the superseder ranks lower, inside the window the marks were
// taken over. Bounded: every move places a hit after one that does not move
// again for it, so the passes end within the window size.
func demoteSuperseded(hits []Hit) []Hit {
	n := min(len(hits), earlierAttemptWindow)
	for range n {
		moved := false
		pos := make(map[string]int, n)
		for i := range n {
			pos[hits[i].Session.ID] = i
		}
		for i := range n {
			by := hits[i].SupersededBy
			if by == "" || hits[i].Session.Harness == notesHarness {
				continue
			}
			j, ok := pos[by]
			if !ok || j <= i {
				continue
			}
			stale := hits[i]
			// Ties fall to the newer session in every sort this package uses,
			// so a caller that re-sorts by score reads the same order back.
			stale.Score = hits[j].Score
			if stale.LexRaw > hits[j].LexRaw {
				stale.LexRaw = hits[j].LexRaw
			}
			copy(hits[i:j], hits[i+1:j+1])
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

// historicalWords are the words a question about the past is asked with.
var historicalWords = map[string]bool{
	"did": true, "was": true, "were": true, "had": true,
	"previous": true, "previously": true, "before": true, "originally": true,
	"original": true, "earlier": true, "earliest": true, "old": true,
	"older": true, "oldest": true, "formerly": true, "initially": true,
	"first": true, "ago": true, "history": true, "historical": true,
	"prior": true, "then": true,
}

// historicalPhrases are the multi-word forms of the same question.
var historicalPhrases = []string{"used to", "back then", "at first", "at the time", "in the past", "last time"}

// historicalDate matches an explicit year or calendar date: a question pinned
// to a moment wants that moment's answer, not today's.
var historicalDate = regexp.MustCompile(`\b(?:19|20)\d{2}(?:-\d{2}(?:-\d{2})?)?\b|\b\d{1,2}/\d{1,2}/\d{2,4}\b`)

// HistoricalQuery reports whether a query asks about the past rather than the
// current state. Words are split on whitespace and punctuation but not on the
// hyphen, so `old-config` or `new-api` is a name, never a temporal modifier.
func HistoricalQuery(q string) bool {
	low := lower(q)
	if historicalDate.MatchString(low) {
		return true
	}
	words := temporalWords(low)
	for _, w := range words {
		if historicalWords[w] {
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
