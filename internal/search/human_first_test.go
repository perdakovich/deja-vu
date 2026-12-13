package search

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

func TestHumanFirstRankSubagentParentRollupAndOrphanDemotion(t *testing.T) {
	now := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)

	t.Run("subagent collapses onto existing parent and promotes parent slot", func(t *testing.T) {
		hits := []Hit{
			{
				Session:  model.Session{ID: "sub-1", Harness: "antigravity", Kind: model.KindSubagent, Parent: "human-p", Updated: now},
				Count:    4,
				Score:    9.5,
				Snippets: []string{"subagent found pool leak"},
			},
			{
				Session:  model.Session{ID: "human-other", Harness: "antigravity", Title: "other work", Updated: now.Add(-time.Hour)},
				Count:    2,
				Score:    7.0,
				Snippets: []string{"other work"},
			},
			{
				Session:  model.Session{ID: "human-p", Harness: "antigravity", Title: "fix pool leak", Updated: now.Add(-10 * time.Minute)},
				Count:    1,
				Score:    5.0,
				Snippets: []string{"parent prompt"},
			},
		}
		got := HumanFirstRank(hits, nil)
		if len(got) != 2 {
			t.Fatalf("len(got) = %d, want 2: %+v", len(got), got)
		}
		if got[0].Session.ID != "human-p" || got[1].Session.ID != "human-other" {
			t.Fatalf("order = [%s, %s], want [human-p, human-other]", got[0].Session.ID, got[1].Session.ID)
		}
		if got[0].Count != 5 || got[0].Score != 9.5 || len(got[0].Snippets) != 2 {
			t.Fatalf("merged parent = %+v, want count=5 score=9.5 2 snippets", got[0])
		}
	})

	t.Run("grandchild walks intermediate hop via lookup onto matched parent", func(t *testing.T) {
		parents := map[string]model.Session{
			"antigravity:mid-sub": {ID: "mid-sub", Harness: "antigravity", Kind: model.KindSubagent, Parent: "parent-1", Updated: now},
		}
		lookup := func(harness, id string) (model.Session, bool) {
			s, ok := parents[harness+":"+id]
			return s, ok
		}
		hits := []Hit{
			{
				Session:  model.Session{ID: "leaf-sub", Harness: "antigravity", Kind: model.KindSubagent, Parent: "mid-sub", Updated: now},
				Count:    2,
				Score:    8.0,
				Snippets: []string{"leaf finding"},
			},
			{
				Session:  model.Session{ID: "sib-sub", Harness: "antigravity", AgentTitle: true, Parent: "parent-1", Updated: now},
				Count:    3,
				Score:    6.0,
				Snippets: []string{"sibling finding"},
			},
			{
				Session:  model.Session{ID: "parent-1", Harness: "antigravity", Title: "investigate pgbouncer", Updated: now},
				Count:    1,
				Score:    4.0,
				Snippets: []string{"parent finding"},
			},
		}
		got := HumanFirstRank(hits, lookup)
		if len(got) != 1 || got[0].Session.ID != "parent-1" || got[0].Count != 6 || len(got[0].Snippets) != 3 {
			t.Fatalf("coalesced hits = %+v, want single parent-1 with count=6 and 3 snippets", got)
		}
	})

	t.Run("unmatched parent keeps subagent identity and demotes below matched human hits", func(t *testing.T) {
		parents := map[string]model.Session{
			"antigravity:unmatched-parent": {ID: "unmatched-parent", Harness: "antigravity", Title: "unrelated parent", Updated: now},
		}
		lookup := func(harness, id string) (model.Session, bool) {
			s, ok := parents[harness+":"+id]
			return s, ok
		}
		hits := []Hit{
			{
				Session:  model.Session{ID: "sub-only", Harness: "antigravity", Kind: model.KindSubagent, Parent: "unmatched-parent", Updated: now},
				Count:    4,
				Score:    9.0,
				Snippets: []string{"subagent finding"},
			},
			{
				Session:  model.Session{ID: "human-match", Harness: "antigravity", Title: "matched human", Updated: now.Add(-time.Hour)},
				Count:    1,
				Score:    5.0,
				Snippets: []string{"human finding"},
			},
		}
		got := HumanFirstRank(hits, lookup)
		if len(got) != 2 {
			t.Fatalf("len(got) = %d, want 2: %+v", len(got), got)
		}
		if got[0].Session.ID != "human-match" || got[1].Session.ID != "sub-only" {
			t.Fatalf("order = [%s, %s], want [human-match, sub-only]", got[0].Session.ID, got[1].Session.ID)
		}
		if got[1].Count != 4 || got[1].Score > got[0].Score {
			t.Fatalf("demoted subagent = %+v, want count=4 and score <= human (%v)", got[1], got[0].Score)
		}
	})

	t.Run("orphan AgentTitle and synthetic artifacts demoted below human hits with monotone scores", func(t *testing.T) {
		hits := []Hit{
			{Session: model.Session{ID: "orphan-agent", Harness: "claude", AgentTitle: true, Updated: now}, Score: 12.0},
			{Session: model.Session{ID: "artifact-old-plan", Harness: "antigravity", Kind: "artifact", Updated: now.Add(-6 * 24 * time.Hour)}, Score: 11.0},
			{Session: model.Session{ID: "swarm-coord-1", Harness: "antigravity", Kind: "swarm", Updated: now.Add(-2 * 24 * time.Hour)}, Score: 10.0},
			{Session: model.Session{ID: "human-active", Harness: "claude", Title: "active work", Updated: now}, Score: 5.0},
			{Session: model.Session{ID: "deja-note-claude-human-active", Harness: model.NotesHarness, Title: "pinned decision", Updated: now}, Score: 4.5},
		}
		got := HumanFirstRank(hits, nil)
		wantOrder := []string{"human-active", "deja-note-claude-human-active", "artifact-old-plan", "swarm-coord-1", "orphan-agent"}
		if len(got) != len(wantOrder) {
			t.Fatalf("len(got) = %d, want %d", len(got), len(wantOrder))
		}
		for i, want := range wantOrder {
			if got[i].Session.ID != want {
				t.Fatalf("rank %d = %s, want %s (full order: %v)", i, got[i].Session.ID, want, got)
			}
			if i > 0 && got[i].Score > got[i-1].Score {
				t.Fatalf("non-monotone scores at %d: %.3f > %.3f", i, got[i].Score, got[i-1].Score)
			}
		}
	})
}

func TestSortBestSameDayHumanThreadBeatsOldToolMarathon(t *testing.T) {
	now := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)

	// Verify sameDayRecencyBoost boundaries while freshnessDecay stays exact.
	if got := sameDayRecencyBoost(now, now, 2); math.Abs(got-(1+sameDayRecencyMaxNav)) > 1e-9 {
		t.Fatalf("sameDayRecencyBoost(0h, nav) = %v, want %v", got, 1+sameDayRecencyMaxNav)
	}
	if got := sameDayRecencyBoost(now.Add(-12*time.Hour), now, 2); math.Abs(got-(1+sameDayRecencyMaxNav/2)) > 1e-9 {
		t.Fatalf("sameDayRecencyBoost(12h, nav) = %v, want %v", got, 1+sameDayRecencyMaxNav/2)
	}
	if got := sameDayRecencyBoost(now, now, 3); math.Abs(got-(1+sameDayRecencyMaxLong)) > 1e-9 {
		t.Fatalf("sameDayRecencyBoost(0h, long) = %v, want %v", got, 1+sameDayRecencyMaxLong)
	}
	if got := sameDayRecencyBoost(now.Add(-24*time.Hour), now, 2); got != 1 {
		t.Fatalf("sameDayRecencyBoost(24h) = %v, want 1", got)
	}
	if got := sameDayRecencyBoost(now, time.Time{}, 2); got != 1 {
		t.Fatalf("sameDayRecencyBoost(zero now) = %v, want 1", got)
	}
	if got := sameDayRecencyBoost(now, now, 0); got != 1 {
		t.Fatalf("sameDayRecencyBoost(zero tokens) = %v, want 1", got)
	}

	filler := func(id, text string) model.Session {
		return model.Session{
			ID: id, Harness: "claude", Project: "infra", Updated: now.Add(-10 * 24 * time.Hour),
			Messages: []model.Message{{Role: "user", Text: text, Time: now.Add(-10 * 24 * time.Hour)}},
		}
	}
	corpus := []model.Session{
		filler("f1", "deploy staging cluster metrics"),
		filler("f2", "review pull request lint rules"),
		filler("f3", "backup bucket retention policy"),
		filler("f4", "alertmanager routing tree"),
	}

	// 5-day-old tool-output marathon with heavy term repetition and a deciding assistant line.
	marathonWords := strings.Repeat("log line noise entry ", 350) + strings.Repeat("pgbouncer config ", 18)
	oldMarathon := model.Session{
		ID:      "old-marathon",
		Harness: "claude",
		Project: "infra",
		Title:   "audit all cluster configs",
		Updated: now.Add(-5 * 24 * time.Hour),
		Words:   9000,
		Messages: []model.Message{
			{Role: roleToolOutput, Text: marathonWords, Time: now.Add(-5 * 24 * time.Hour)},
			{Role: "assistant", Text: "Root cause was old config. We kept pgbouncer config defaults.", Time: now.Add(-5 * 24 * time.Hour)},
		},
	}

	// Same-day human thread asking a concise 2-term navigational query.
	todayHuman := model.Session{
		ID:      "today-human",
		Harness: "claude",
		Project: "infra",
		Title:   "pgbouncer config",
		Updated: now.Add(-2 * time.Hour),
		Words:   60,
		Messages: []model.Message{
			{Role: "user", Text: "where is our pgbouncer config stored?", Time: now.Add(-2 * time.Hour)},
			{Role: "assistant", Text: "It is in /etc/pgbouncer/pgbouncer.ini.", Time: now.Add(-2 * time.Hour)},
		},
	}

	hits, err := Run(append(corpus, oldMarathon, todayHuman), Options{
		Query: "pgbouncer config",
		Now:   now,
		All:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) < 2 || hits[0].Session.ID != "today-human" {
		t.Fatalf("same-day human thread lost to old marathon: got %+v", hits)
	}

	// Pool selection must also prefer the same-day human thread over the old marathon.
	cands := []PoolCandidate{
		{Session: oldMarathon, Records: 10},
		{Session: todayHuman, Records: 2},
	}
	keep, _ := Pool(cands, Options{Query: "pgbouncer config", Now: now}, 1, 0.05)
	if len(keep) != 2 || !keep[1] {
		t.Fatalf("Pool evicted same-day human thread: keep=%v", keep)
	}
}

func TestHumanFirstRollupPreservesUnrenderedSnipTextsPastWindow(t *testing.T) {
	now := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)

	// Build 55 filler sessions that score above the parent so the parent lands
	// at index >= earlierAttemptWindow (50) with unrendered snipTexts, while its
	// child sits at rank 0 (< 50) with rendered Snippets.
	t.Run("parent past window merged with top-ranked child", func(t *testing.T) {
		ss := make([]model.Session, 0, 58)
		for i := range 55 {
			ss = append(ss, model.Session{
				ID: "fill-" + strconv.Itoa(i), Harness: "antigravity", Project: "app",
				Title: "pgbouncer filler", Updated: now.Add(-time.Duration(i+1) * time.Minute),
				Messages: []model.Message{
					{Role: "user", Text: "pgbouncer pgbouncer pgbouncer filler " + strconv.Itoa(i), Time: now},
				},
			})
		}
		// High-scoring child (index < 50 -> rendered Snippets).
		ss = append(ss, model.Session{
			ID: "sub-top", Harness: "antigravity", Project: "app",
			Title: "pgbouncer subagent", Kind: model.KindSubagent, Parent: "parent-deep", Updated: now,
			Messages: []model.Message{
				{Role: "user", Text: strings.Repeat("pgbouncer ", 10) + "child finding alpha", Time: now},
			},
		})
		// Low-scoring parent (index >= 50 -> unrendered snipTexts only).
		ss = append(ss, model.Session{
			ID: "parent-deep", Harness: "antigravity", Project: "app",
			Title: "deep parent session", Updated: now.Add(-10 * 24 * time.Hour), Words: 20000,
			Messages: []model.Message{
				{Role: "assistant", Text: "pgbouncer parent context beta", Time: now.Add(-10 * 24 * time.Hour)},
			},
		})

		res, err := RunDetailedWithPostRank(ss, Options{Query: "pgbouncer", Now: now, Limit: 5}, func(hits []Hit) []Hit {
			return HumanFirstRank(hits, nil)
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) == 0 || res.Hits[0].Session.ID != "parent-deep" {
			t.Fatalf("top hit = %+v, want parent-deep promoted via sub-top", res.Hits)
		}
		got := res.Hits[0].Snippets
		if len(got) == 0 || len(got) > 3 {
			t.Fatalf("len(Snippets) = %d (%v), want 1..3", len(got), got)
		}
		joined := strings.Join(got, "\n")
		if !strings.Contains(joined, "parent context beta") || !strings.Contains(joined, "child finding alpha") {
			t.Fatalf("snippets lost parent or child text across window boundary: %v", got)
		}
	})

	// Conversely, parent at index < 50 (rendered Snippets) and child at index >= 50
	// (unrendered snipTexts) must carry the child's snippet through renderSnippets
	// without exceeding 3 snippets.
	t.Run("top-ranked parent absorbs child past window", func(t *testing.T) {
		ss := make([]model.Session, 0, 58)
		for i := range 55 {
			ss = append(ss, model.Session{
				ID: "fill-" + strconv.Itoa(i), Harness: "antigravity", Project: "app",
				Title: "pgbouncer filler", Updated: now.Add(-time.Duration(i+1) * time.Minute),
				Messages: []model.Message{
					{Role: "user", Text: "pgbouncer pgbouncer pgbouncer filler " + strconv.Itoa(i), Time: now},
				},
			})
		}
		ss = append(ss, model.Session{
			ID: "parent-top", Harness: "antigravity", Project: "app",
			Title: "pgbouncer parent", Updated: now,
			Messages: []model.Message{
				{Role: "user", Text: strings.Repeat("pgbouncer ", 10) + "parent lead line", Time: now},
			},
		})
		ss = append(ss, model.Session{
			ID: "sub-deep", Harness: "antigravity", Project: "app",
			Kind: model.KindSubagent, Parent: "parent-top", Updated: now.Add(-10 * 24 * time.Hour), Words: 20000,
			Messages: []model.Message{
				{Role: "assistant", Text: "pgbouncer deep child line", Time: now.Add(-10 * 24 * time.Hour)},
			},
		})

		res, err := RunDetailedWithPostRank(ss, Options{Query: "pgbouncer", Now: now, Limit: 5}, func(hits []Hit) []Hit {
			return HumanFirstRank(hits, nil)
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Hits) == 0 || res.Hits[0].Session.ID != "parent-top" {
			t.Fatalf("top hit = %+v, want parent-top", res.Hits)
		}
		got := res.Hits[0].Snippets
		if len(got) == 0 || len(got) > 3 {
			t.Fatalf("len(Snippets) = %d (%v), want 1..3", len(got), got)
		}
		joined := strings.Join(got, "\n")
		if !strings.Contains(joined, "parent lead line") || !strings.Contains(joined, "deep child line") {
			t.Fatalf("snippets lost deep child snipText: %v", got)
		}
	})
}
