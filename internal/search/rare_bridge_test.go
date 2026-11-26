package search

import (
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/model"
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
