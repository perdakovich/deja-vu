package search

import (
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/usage"
)

func bridgeSession(id string, texts ...string) model.Session {
	s := model.Session{ID: id, Harness: "claude", Project: "p"}
	for _, t := range texts {
		s.Messages = append(s.Messages, model.Message{Role: "user", Text: t})
	}
	return s
}

// Two halves of one question in two sessions joined by a rare name: the
// second hop is lifted to slot #4 and the three single-hop answers stay put.
func TestRareBridgeInjectsSecondHopAtSlotFour(t *testing.T) {
	hits := []Hit{
		{Session: bridgeSession("h1", "the pgbouncer pool broke after migration MIG_4471 landed")},
		{Session: bridgeSession("h2", "pgbouncer pool sizing discussion")},
		{Session: bridgeSession("h3", "pgbouncer restart notes")},
		{Session: bridgeSession("n1", "unrelated filler about logging")},
		{Session: bridgeSession("n2", "more filler about dashboards")},
		{Session: bridgeSession("hop", "MIG_4471 was reverted by the vaultsync rollback")},
		{Session: bridgeSession("n3", "filler")},
	}
	for i := range hits {
		hits[i].Score = float64(len(hits) - i)
	}
	got := RareBridge(hits, []string{"pgbouncer", "pool", "vaultsync"}, nil)
	ids := make([]string, len(got))
	for i, h := range got {
		ids[i] = h.Session.ID
	}
	want := []string{"h1", "h2", "h3", "hop", "n1", "n2", "n3"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", ids, want)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Score > got[i-1].Score {
			t.Fatalf("scores out of order after injection at %d: %v > %v", i, got[i].Score, got[i-1].Score)
		}
	}
}

// No bridge, no move: a deeper hit that covers the missing words but shares
// no rare name with the lead is a different subject. A covered query is left
// alone, and a short page is never reordered.
func TestRareBridgeNeedsASharedRareEntity(t *testing.T) {
	base := []Hit{
		{Session: bridgeSession("h1", "pgbouncer pool broke after migration MIG_4471")},
		{Session: bridgeSession("h2", "pgbouncer pool sizing")},
		{Session: bridgeSession("h3", "pgbouncer restart")},
		{Session: bridgeSession("n1", "filler")},
		{Session: bridgeSession("stranger", "vaultsync rollback in another system")},
	}
	got := RareBridge(append([]Hit(nil), base...), []string{"pgbouncer", "pool", "vaultsync"}, nil)
	for i := range base {
		if got[i].Session.ID != base[i].Session.ID {
			t.Fatalf("unbridged hit moved: %s at %d", got[i].Session.ID, i)
		}
	}
	got = RareBridge(append([]Hit(nil), base...), []string{"pgbouncer", "pool"}, nil)
	if got[3].Session.ID != "n1" {
		t.Fatal("covered query reordered")
	}
	short := base[:4]
	if got := RareBridge(short, []string{"pgbouncer", "vaultsync"}, nil); len(got) != 4 || got[3].Session.ID != "n1" {
		t.Fatal("short page reordered")
	}
}

// Up to two bridges may land at slots #4/#5 in descending complementary weight,
// skipping rejected sessions and keeping scores non-increasing.
func TestRareBridgeCapsTwoMonotoneAndSkipsRejected(t *testing.T) {
	hits := []Hit{
		{Session: bridgeSession("h1", "pgbouncer pool broke after MIG_4471")},
		{Session: bridgeSession("h2", "pgbouncer pool sizing in KUBE_8812")},
		{Session: bridgeSession("h3", "pgbouncer restart")},
		{Session: bridgeSession("n1", "filler one")},
		{Session: bridgeSession("n2", "filler two")},
		{Session: bridgeSession("rej", "MIG_4471 vaultsync rollback canary"), Lifecycle: model.LifecycleRejected},
		{Session: bridgeSession("hopWeak", "KUBE_8812 canary check")},
		{Session: bridgeSession("hopStrong", "MIG_4471 vaultsync rollback canary")},
		{Session: bridgeSession("hopThird", "KUBE_8812 canary notes")},
	}
	for i := range hits {
		hits[i].Score = float64(len(hits) - i)
	}
	idf := map[string]float64{"pgbouncer": 2, "vaultsync": 5, "canary": 2}
	got := RareBridge(hits, []string{"pgbouncer", "vaultsync", "canary"}, idf)
	if got[0].Session.ID != "h1" || got[1].Session.ID != "h2" || got[2].Session.ID != "h3" {
		t.Fatalf("single-hop lead displaced: %s, %s, %s", got[0].Session.ID, got[1].Session.ID, got[2].Session.ID)
	}
	if got[3].Session.ID != "hopStrong" || got[4].Session.ID != "hopWeak" {
		t.Fatalf("slots #4/#5 = %s, %s; want hopStrong, hopWeak (skipping rejected & capping at 2)", got[3].Session.ID, got[4].Session.ID)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Score > got[i-1].Score {
			t.Fatalf("scores non-monotone at %d: %v > %v", i, got[i].Score, got[i-1].Score)
		}
	}
}

func TestRareBridgeTwoHopAssociativeAndTypedChannels(t *testing.T) {
	t.Run("2-hop h1->mid->hop2 via touched file and error signature", func(t *testing.T) {
		h1 := bridgeSession("h1", "pgbouncer pool timeout diagnostics")
		h1.Touched = []string{"/repo/internal/pool/retry.go", "/repo/go.mod"}
		h2 := bridgeSession("h2", "pgbouncer pool metrics")
		h2.Touched = []string{"/repo/go.mod"} // generic go.mod must NOT bridge!
		h3 := bridgeSession("h3", "pgbouncer systemd config")
		n1 := bridgeSession("n1", "filler one")
		n2 := bridgeSession("n2", "filler two")

		// mid does NOT mention uncovered term "vaultsync", but shares retry.go with h1
		// and shares an error signature with hop2!
		mid := model.Session{
			ID:      "mid",
			Harness: "claude",
			Project: "p",
			Touched: []string{`C:\src\internal\pool\retry.go`},
			Messages: []model.Message{
				{Role: "user", Text: "investigating socket stall"},
				{Role: model.RoleToolOutput, Text: "listen tcp 127.0.0.1:8080: bind: address already in use"},
			},
		}
		// hop2 shares error signature with mid (different port masked!) and holds uncovered "vaultsync".
		hop2 := model.Session{
			ID:      "hop2",
			Harness: "claude",
			Project: "p",
			Messages: []model.Message{
				{Role: model.RoleToolOutput, Text: "listen tcp 127.0.0.1:9090: bind: address already in use"},
				{Role: "assistant", Text: "reverted vaultsync listener clash"},
			},
		}
		// genericStranger only shares generic go.mod with h1/h2 -> must NOT bridge!
		genericStranger := bridgeSession("gen", "vaultsync unrelated cleanup")
		genericStranger.Touched = []string{"/other/go.mod", "/other/README.md"}

		hits := []Hit{
			{Session: h1, Score: 8},
			{Session: h2, Score: 7},
			{Session: h3, Score: 6},
			{Session: n1, Score: 5},
			{Session: n2, Score: 4},
			{Session: genericStranger, Score: 3},
			{Session: mid, Score: 2},
			{Session: hop2, Score: 1},
		}
		got := RareBridge(hits, []string{"pgbouncer", "pool", "vaultsync"}, nil)
		if got[3].Session.ID != "hop2" {
			t.Fatalf("slot #4 = %s, want 2-hop bridged hop2 (order: %v)", got[3].Session.ID, hitIDs(got))
		}
		for i := range 5 {
			if got[i].Session.ID == "gen" {
				t.Fatalf("generic go.mod/README.md stranger leaked into top-5: %v", hitIDs(got))
			}
		}
	})

	t.Run("CoOpenEdges and Parent lineage bridge deeper hit", func(t *testing.T) {
		now := time.Now().UTC()
		h1 := bridgeSession("h1", "pgbouncer pool tuning")
		h2 := bridgeSession("h2", "pgbouncer metrics")
		h3 := bridgeSession("h3", "pgbouncer limits")
		n1 := bridgeSession("n1", "filler")
		n2 := bridgeSession("n2", "filler")

		child := model.Session{
			ID:      "child",
			Harness: "claude",
			Project: "p",
			Parent:  "h1",
			Messages: []model.Message{
				{Role: "user", Text: "subagent found vaultsync rollback fix", Time: now},
			},
		}
		coHop := bridgeSession("cohop", "vaultsync daemon restart details")

		hits := []Hit{
			{Session: h1, Score: 7},
			{Session: h2, Score: 6},
			{Session: h3, Score: 5},
			{Session: n1, Score: 4},
			{Session: n2, Score: 3},
			{Session: child, Score: 2},
			{Session: coHop, Score: 1},
		}
		coOpens := []usage.CoOpenEdge{
			{A: "h2", B: "cohop", Weight: 0.9, Count: 2},
		}
		got := RareBridgeWithCoOpen(hits, []string{"pgbouncer", "pool", "vaultsync"}, nil, coOpens)
		if (got[3].Session.ID != "child" && got[3].Session.ID != "cohop") ||
			(got[4].Session.ID != "child" && got[4].Session.ID != "cohop") {
			t.Fatalf("expected child and cohop at slots #4/#5, got %v", hitIDs(got))
		}
	})

	t.Run("Twin OrigKey and Opening hash bridge while rejected midpoint is blocked", func(t *testing.T) {
		openAt := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
		h1 := model.Session{
			ID:      "h1",
			Harness: "claude",
			Project: "p",
			Messages: []model.Message{
				{Role: model.RoleUser, Text: "pgbouncer pool saturated during deploy", Time: openAt},
			},
		}
		h2 := bridgeSession("h2", "pgbouncer pool metrics")
		h3 := bridgeSession("h3", "pgbouncer limits")
		n1 := bridgeSession("n1", "filler")
		n2 := bridgeSession("n2", "filler")

		// Rejected midpoint bridges h2 (MID_1111) -> rejMid (MID_1111, MID_2222) -> hopRej (MID_2222):
		// because rejMid is rejected, it must NOT act as a 2-hop stepping stone!
		rejMid := model.Session{
			ID:        "rejMid",
			Harness:   "claude",
			Project:   "p",
			Lifecycle: model.LifecycleRejected,
			Messages: []model.Message{
				{Role: "user", Text: "MID_1111 bridged to MID_2222"},
			},
		}
		h2.Messages = append(h2.Messages, model.Message{Role: "user", Text: "MID_1111 check"})
		hopViaRejected := bridgeSession("hopRej", "MID_2222 vaultsync fix")

		// Forked session shares Opening (same harness + exact first user turn + timestamp) with h1.
		forked := model.Session{
			ID:      "forked",
			Harness: "claude",
			Project: "p",
			Messages: []model.Message{
				{Role: model.RoleUser, Text: "pgbouncer pool saturated during deploy", Time: openAt},
				{Role: "assistant", Text: "vaultsync fix applied"},
			},
		}
		// Twin session via OrigKey bridges to h3.
		h3.Harness = "codex"
		h3.ID = "h3-orig"
		twinHop := model.Session{
			ID:      "twin",
			Harness: "codex",
			Project: "p",
			OrigID:  "h3-orig",
			Messages: []model.Message{
				{Role: "assistant", Text: "vaultsync twin notes"},
			},
		}
		hits := []Hit{
			{Session: h1, Score: 9},
			{Session: h2, Score: 8},
			{Session: h3, Score: 7},
			{Session: n1, Score: 6},
			{Session: n2, Score: 5},
			{Session: rejMid, Score: 4, Lifecycle: model.LifecycleRejected},
			{Session: hopViaRejected, Score: 3},
			{Session: forked, Score: 2},
			{Session: twinHop, Score: 1},
		}
		got := RareBridge(hits, []string{"pgbouncer", "pool", "vaultsync"}, nil)
		if (got[3].Session.ID != "forked" && got[3].Session.ID != "twin") ||
			(got[4].Session.ID != "forked" && got[4].Session.ID != "twin") {
			t.Fatalf("slots #4/#5 = %v, want forked and twin (and NEVER hopRej)", hitIDs(got))
		}
		for i := range 5 {
			if got[i].Session.ID == "hopRej" {
				t.Fatalf("hopRej bridged through rejected midpoint: %v", hitIDs(got))
			}
		}
	})
}

func hitIDs(hits []Hit) []string {
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.Session.ID
	}
	return ids
}
