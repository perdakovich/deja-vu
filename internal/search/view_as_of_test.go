package search

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

func conflictPair(now time.Time) (Hit, Hit) {
	old := Hit{Session: model.Session{ID: "port-old", Harness: "claude", Project: "api", Updated: now.Add(-3 * time.Hour)},
		Snippets: []string{"postgres listens on port 5432 for the staging database cluster"}, Score: 0.9, Count: 2}
	fresh := Hit{Session: model.Session{ID: "port-new", Harness: "claude", Project: "api", Updated: now.Add(-1 * time.Minute)},
		Snippets: []string{"postgres listens on port 6433 for the staging database cluster now"}, Score: 0.7, Count: 1}
	return old, fresh
}

// The dense leg cannot tell 5432 from 6433 and leans to whichever its prior
// favours: fused, the replaced fact led. The view as of now puts the latest
// first and names it on the replaced hit.
func TestViewAsOfFlipsAConflictAfterFusion(t *testing.T) {
	now := time.Now()
	old, fresh := conflictPair(now)
	got := ViewAsOf([]Hit{old, fresh}, "what port does postgres listen on", now)
	if got[0].Session.ID != "port-new" || got[1].Session.ID != "port-old" {
		t.Fatalf("order = %s, %s", got[0].Session.ID, got[1].Session.ID)
	}
	if got[1].SupersededBy != "port-new" || got[1].Superseded == "" {
		t.Fatalf("replaced hit not labelled: %+v", got[1])
	}
	if got[1].Score > got[0].Score {
		t.Fatalf("a re-sort by score would undo the view: %.3f > %.3f", got[1].Score, got[0].Score)
	}
	var b bytes.Buffer
	Print(&b, got, Options{Query: "postgres port"})
	if !strings.Contains(b.String(), "superseded by port-new") {
		t.Fatalf("printout does not name the superseder:\n%s", b.String())
	}
}

// A question about the past is answered by the past: the ranking is left
// exactly as fused — zero movement, zero labels.
func TestViewAsOfLeavesHistoricalQuestionsAlone(t *testing.T) {
	now := time.Now()
	for _, q := range []string{
		"what port did postgres use before",
		"which port was postgres on originally",
		"what were we using earlier for the pool",
		"previous postgres port",
		"the port we used to have",
		"postgres port in 2025",
		"old postgres port",
	} {
		old, fresh := conflictPair(now)
		got := ViewAsOf([]Hit{old, fresh}, q, now)
		if got[0].Session.ID != "port-old" || got[0].Superseded != "" {
			t.Errorf("%q: historical query was rewritten: %s first, label %q", q, got[0].Session.ID, got[0].Superseded)
		}
	}
}

// A hyphen joins a name: new-api and old-config are projects, not tense.
// Bare past-tense auxiliaries ("was", "did") ask about current results of past
// actions and do NOT bypass ViewAsOf; explicit archival anchors do unless
// overridden by a later current-state pole.
func TestHistoricalQueryHyphenGuard(t *testing.T) {
	for q, want := range map[string]bool{
		"old-config loader":                                                   false,
		"deploy new-api to prod":                                              false,
		"was-it-cached flag":                                                  false,
		"was it cached":                                                       false,
		"old config loader":                                                   true,
		"what did the fix change":                                             false,
		"build v2026.1":                                                       false,
		"deploy api-2025":                                                     false,
		"internal/2025/config.go":                                             false,
		"build on 2026-11-20":                                                 true,
		"current postgres port":                                               false,
		"used_to_be variable name":                                            false,
		"first check current port":                                            false,
		"Where did Rachel move to after her recent relocation?":               false,
		"How many engineers did I lead initially? How many do I lead now?":    false,
		"How many Crash Course videos have I watched in the past few weeks?":  false,
		"какой порт был изначально":                                           true,
		"какой порт был изначально и какой сейчас":                            false,
		"какой вариант мы использовали раньше":                                true,
		"что настроено на данный момент":                                      false,
	} {
		if got := HistoricalQuery(q); got != want {
			t.Errorf("HistoricalQuery(%q) = %v, want %v", q, got, want)
		}
		if got := IsArchivalQuery(q); got != want {
			t.Errorf("IsArchivalQuery(%q) = %v, want %v", q, got, want)
		}
	}
}

// Same project, an hour apart: the correction marks the morning's answer.
// Under an hour is still the same pass.
func TestSupersedeGapIsOneHour(t *testing.T) {
	now := time.Now()
	mk := func(id string, at time.Time) Hit {
		return Hit{Session: model.Session{ID: id, Harness: "claude", Project: "api", Updated: at},
			Snippets: []string{"retry budget for the ingest worker is twelve attempts per batch"}}
	}
	hits := []Hit{mk("a", now.Add(-3*time.Hour)), mk("b", now.Add(-90*time.Minute))}
	markEarlierAttemptsAt(hits, now)
	if hits[0].SupersededBy != "b" {
		t.Fatalf("90 minutes apart not marked: %+v", hits[0])
	}
	hits = []Hit{mk("a", now.Add(-60*time.Minute)), mk("b", now.Add(-30*time.Minute))}
	markEarlierAttemptsAt(hits, now)
	if hits[0].Superseded != "" {
		t.Fatalf("30 minutes apart marked: %+v", hits[0])
	}
}

// Notes are not attempts, and a hit whose superseder already ranks above it
// is not moved.
func TestViewAsOfLeavesNotesAndSettledOrdersAlone(t *testing.T) {
	now := time.Now()
	old, fresh := conflictPair(now)
	got := ViewAsOf([]Hit{fresh, old}, "postgres port", now)
	if got[0].Session.ID != "port-new" || got[1].SupersededBy != "port-new" {
		t.Fatalf("settled order disturbed: %+v", got)
	}
	nOld, nNew := conflictPair(now)
	nOld.Session.Harness, nNew.Session.Harness = notesHarness, notesHarness
	got = ViewAsOf([]Hit{nOld, nNew}, "postgres port", now)
	if got[0].Session.ID != "port-old" || got[0].Superseded != "" {
		t.Fatalf("notes treated as attempts: %+v", got)
	}
}

// Even when a distractor sits between an older fact and its replacement, or
// when three versions form a chain v1 -> v2 -> v3, the latest version takes
// the cluster's lead slot and every earlier version points directly to v3.
func TestViewAsOfPromotesLatestAcrossDistractorsAndChains(t *testing.T) {
	now := time.Now()
	mk := func(id, port string, age time.Duration, score float64) Hit {
		return Hit{
			Session:  model.Session{ID: id, Harness: "claude", Project: "api", Updated: now.Add(-age)},
			Snippets: []string{"postgres listens on port " + port + " for the staging database cluster"},
			Score:    score, Count: 1,
		}
	}
	distractor := Hit{
		Session:  model.Session{ID: "backup", Harness: "claude", Project: "api", Updated: now.Add(-2 * time.Hour)},
		Snippets: []string{"nightly tar archive upload schedule for s3 buckets"},
		Score:    0.85, Count: 1,
	}
	v1 := mk("v1", "5432", 6*time.Hour, 0.95)
	v2 := mk("v2", "6432", 3*time.Hour, 0.80)
	v3 := mk("v3", "6433", 10*time.Minute, 0.70)
	got := ViewAsOf([]Hit{v1, distractor, v2, v3}, "what port does postgres listen on", now)
	if got[0].Session.ID != "v3" {
		t.Fatalf("latest version v3 did not take rank 0: %s first", got[0].Session.ID)
	}
	if got[1].Session.ID != "backup" {
		t.Fatalf("distractor displaced: %s at rank 1", got[1].Session.ID)
	}
	for _, h := range got {
		if (h.Session.ID == "v1" || h.Session.ID == "v2") && h.SupersededBy != "v3" {
			t.Errorf("%s superseded_by = %q, want v3", h.Session.ID, h.SupersededBy)
		}
	}
	for i := 1; i < len(got); i++ {
		if got[i].Score > got[i-1].Score {
			t.Fatalf("scores not monotone at %d: %.2f > %.2f", i, got[i].Score, got[i-1].Score)
		}
	}
}

// End-to-end lexical Run: even when embeddings are off (--no-embed or absent
// sidecar), ViewAsOf promotes the latest fact above an older higher-TF pass
// on present-tense queries while preserving the earlier pass on past-tense
// historical queries.
func TestRunLexicalViewAsOfPromotesLatestAndRespectsHistoricalBypass(t *testing.T) {
	now := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
	// Repeat the query words in the older session so raw BM25 ranks it #1
	// ahead of the concise newer correction.
	old := model.Session{
		ID:      "port-old",
		Harness: "claude",
		Project: "api",
		Updated: now.Add(-4 * time.Hour),
		Messages: []model.Message{{
			Role: "user",
			Text: "what port does postgres listen on? postgres listen on port 5432, what port does postgres listen on for staging database cluster",
			Time: now.Add(-4 * time.Hour),
		}},
	}
	fresh := model.Session{
		ID:      "port-new",
		Harness: "claude",
		Project: "api",
		Updated: now.Add(-10 * time.Minute),
		Messages: []model.Message{{
			Role: "user",
			Text: "what port does postgres listen on for staging database cluster: now 6433",
			Time: now.Add(-10 * time.Minute),
		}},
	}
	// Present-tense query: latest fact (6433) must win rank #1 even in lexical-only Run.
	present, err := Run([]model.Session{old, fresh}, Options{
		Query: "what port does postgres listen on",
		Now:   now,
		All:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(present) != 2 || present[0].Session.ID != "port-new" || present[1].Session.ID != "port-old" {
		t.Fatalf("present-tense lexical Run order = %v", present)
	}
	if present[1].SupersededBy != "port-new" || present[1].Superseded == "" {
		t.Fatalf("replaced hit missing superseder metadata: %+v", present[1])
	}
	// Past-tense historical query: ViewAsOf bypasses, so higher-BM25 old stays #1.
	oldPast := model.Session{
		ID:      "port-old",
		Harness: "claude",
		Project: "api",
		Updated: now.Add(-4 * time.Hour),
		Messages: []model.Message{{
			Role: "user",
			Text: "what port did postgres use before? postgres use port 5432 before, what port did postgres use before for staging database cluster",
			Time: now.Add(-4 * time.Hour),
		}},
	}
	freshPast := model.Session{
		ID:      "port-new",
		Harness: "claude",
		Project: "api",
		Updated: now.Add(-10 * time.Minute),
		Messages: []model.Message{{
			Role: "user",
			Text: "what port did postgres use before for staging database cluster: switched to 6433",
			Time: now.Add(-10 * time.Minute),
		}},
	}
	past, err := Run([]model.Session{oldPast, freshPast}, Options{
		Query: "what port did postgres use before",
		Now:   now,
		All:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(past) != 2 || past[0].Session.ID != "port-old" {
		t.Fatalf("historical lexical Run reordered: got %s first, want port-old", past[0].Session.ID)
	}
}

// LexRaw keeps the relevance tier's lexical evidence where its Score is a rank,
// weighted by the share of the query's worth the session holds.
func TestRelevanceHitsKeepLexRaw(t *testing.T) {
	full := model.Session{ID: "full", Harness: "claude", Updated: time.Now(), Messages: []model.Message{{Role: "user", Text: "pgbouncer pool exhausted"}}}
	half := model.Session{ID: "half", Harness: "claude", Updated: time.Now(), Messages: []model.Message{{Role: "user", Text: "pgbouncer restarted"}}}
	idf := map[string]float64{"pgbouncer": 2, "pool": 1, "exhausted": 1}
	hits := RelevanceHitsWeighted([]model.Session{full, half}, []string{"pgbouncer", "pool", "exhausted"}, idf)
	by := map[string]Hit{}
	for _, h := range hits {
		by[h.Session.ID] = h
	}
	if got := by["full"].LexRaw; got != 4 {
		t.Fatalf("full LexRaw = %v, want 4 (weight 4 x share 1)", got)
	}
	if got := by["half"].LexRaw; got != 1 {
		t.Fatalf("half LexRaw = %v, want 1 (weight 2 x share 0.5)", got)
	}
	exact, err := Run([]model.Session{full, half}, Options{Query: "pgbouncer pool", All: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range exact {
		if h.LexRaw <= 0 || h.LexRaw > h.Score {
			t.Fatalf("BM25 LexRaw %v outside (0, score %v]", h.LexRaw, h.Score)
		}
	}
}

// Unrelated newer sessions in the same project sharing generic boilerplate
// ("author", "python", "file") must NEVER teleport over a gold hit that holds
// the query's rare identifying subject ("figaro", "readonly").
func TestViewAsOfDoesNotTeleportUnrelatedBoilerplateSessions(t *testing.T) {
	now := time.Now()
	hits := []Hit{
		{
			Session:  model.Session{ID: "figaro-old", Harness: "claude", Project: "mab", Updated: now.Add(-10 * time.Hour)},
			Snippets: []string{"Record knowledge update: the author of The Marriage of Figaro is Beaumarchais"},
			Score:    1.0, LexRaw: 12.0, Count: 2,
		},
		{
			Session:  model.Session{ID: "gatsby-new", Harness: "claude", Project: "mab", Updated: now.Add(-1 * time.Hour)},
			Snippets: []string{"Record knowledge update: the author of The Great Gatsby is Fitzgerald"},
			Score:    0.75, LexRaw: 7.0, Count: 1,
		},
	}
	got := ViewAsOf(hits, "Who is the author of The Marriage of Figaro?", now)
	if got[0].Session.ID != "figaro-old" {
		t.Fatalf("unrelated boilerplate session teleported to #1: got %s, want figaro-old", got[0].Session.ID)
	}

	cosqa := []Hit{
		{
			Session:  model.Session{ID: "cosqa-readonly", Harness: "claude", Project: "cosqa", Updated: now.Add(-24 * time.Hour)},
			Snippets: []string{"python check file is readonly using os.access W_OK"},
			Score:    0.95, LexRaw: 10.0, Count: 2,
		},
		{
			Session:  model.Session{ID: "cosqa-exists-new", Harness: "claude", Project: "cosqa", Updated: now.Add(-1 * time.Hour)},
			Snippets: []string{"python check file exists using os.path.exists"},
			Score:    0.80, LexRaw: 8.0, Count: 2,
		},
	}
	got2 := ViewAsOf(cosqa, "python check file is readonly", now)
	if got2[0].Session.ID != "cosqa-readonly" {
		t.Fatalf("unrelated newer CoSQA session teleported to #1: got %s, want cosqa-readonly", got2[0].Session.ID)
	}
}
