package search

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

func TestSearchAfterBeforeFiltering(t *testing.T) {
	mk := func(id, ts string) model.Session {
		tm, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			t.Fatal(err)
		}
		return model.Session{
			ID:      id,
			Harness: "claude",
			Project: "app",
			Started: tm,
			Updated: tm,
			Messages: []model.Message{
				{Role: "user", Text: "quorum lease token drift", Time: tm},
			},
		}
	}
	sessions := []model.Session{
		mk("s-oct04", "2026-10-04T23:59:59Z"),
		mk("s-oct05-am", "2026-10-05T00:00:00Z"),
		mk("s-oct05-pm", "2026-10-05T23:59:59.500000000Z"),
		mk("s-oct06", "2026-10-06T00:00:00Z"),
	}

	after := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	before := time.Date(2026, 10, 5, 23, 59, 59, int(time.Second-time.Nanosecond), time.UTC)

	res, err := RunDetailed(sessions, Options{
		Query:  "quorum",
		After:  after,
		Before: before,
		Sort:   SortDate,
	})
	if err != nil {
		t.Fatalf("RunDetailed: %v", err)
	}
	if res.Total != 2 || len(res.Hits) != 2 {
		t.Fatalf("Total=%d len(Hits)=%d, want 2 hits on 2026-10-05", res.Total, len(res.Hits))
	}
	if res.Hits[0].Session.ID != "s-oct05-pm" || res.Hits[1].Session.ID != "s-oct05-am" {
		t.Errorf("got IDs [%s, %s], want [s-oct05-pm, s-oct05-am]", res.Hits[0].Session.ID, res.Hits[1].Session.ID)
	}
}

func TestSearchOffsetAndSliceHits(t *testing.T) {
	sessions := make([]model.Session, 0, 5)
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	for i := range 5 {
		tm := base.Add(time.Duration(i) * time.Hour)
		id := "s" + string(rune('0'+i))
		sessions = append(sessions, model.Session{
			ID:      id,
			Harness: "claude",
			Project: "app",
			Started: tm,
			Updated: tm,
			Messages: []model.Message{
				{Role: "user", Text: "backpressure retry budget", Time: tm},
			},
		})
	}

	p1, err := RunDetailed(sessions, Options{Query: "backpressure", Limit: 2, Offset: 0, Sort: SortDate})
	if err != nil {
		t.Fatal(err)
	}
	if p1.Total != 5 || !p1.Capped || len(p1.Hits) != 2 || p1.Hits[0].Session.ID != "s4" || p1.Hits[1].Session.ID != "s3" {
		t.Fatalf("page 1: total=%d capped=%v len=%d hits=%+v", p1.Total, p1.Capped, len(p1.Hits), p1.Hits)
	}

	p2, err := RunDetailed(sessions, Options{Query: "backpressure", Limit: 2, Offset: 2, Sort: SortDate})
	if err != nil {
		t.Fatal(err)
	}
	if p2.Total != 5 || !p2.Capped || len(p2.Hits) != 2 || p2.Hits[0].Session.ID != "s2" || p2.Hits[1].Session.ID != "s1" {
		t.Fatalf("page 2: total=%d capped=%v len=%d hits=%+v", p2.Total, p2.Capped, len(p2.Hits), p2.Hits)
	}

	p3, err := RunDetailed(sessions, Options{Query: "backpressure", Limit: 2, Offset: 4, Sort: SortDate})
	if err != nil {
		t.Fatal(err)
	}
	if p3.Total != 5 || !p3.Capped || len(p3.Hits) != 1 || p3.Hits[0].Session.ID != "s0" {
		t.Fatalf("page 3: total=%d capped=%v len=%d hits=%+v", p3.Total, p3.Capped, len(p3.Hits), p3.Hits)
	}

	p4, err := RunDetailed(sessions, Options{Query: "backpressure", Limit: 2, Offset: 5, Sort: SortDate})
	if err != nil {
		t.Fatal(err)
	}
	if p4.Total != 5 || !p4.Capped || len(p4.Hits) != 0 {
		t.Fatalf("past-end page: total=%d capped=%v len=%d", p4.Total, p4.Capped, len(p4.Hits))
	}

	full, err := RunDetailed(sessions, Options{Query: "backpressure", Limit: 5, Offset: 0, Sort: SortDate})
	if err != nil {
		t.Fatal(err)
	}
	if full.Total != 5 || full.Capped || len(full.Hits) != 5 {
		t.Fatalf("full page: total=%d capped=%v len=%d", full.Total, full.Capped, len(full.Hits))
	}
}

func TestSearchJSONStaleEnvelopeAndEmptyHitsArray(t *testing.T) {
	var buf bytes.Buffer
	Print(&buf, nil, Options{JSON: true, Tier: TierExact, Total: 3, Stale: true})
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, buf.String())
	}
	if stale, _ := got["stale"].(bool); !stale {
		t.Errorf("stale = %v, want true in %s", got["stale"], buf.String())
	}
	hits, ok := got["hits"].([]any)
	if !ok || len(hits) != 0 {
		t.Errorf("hits = %T (%v), want empty JSON array []", got["hits"], got["hits"])
	}

	buf.Reset()
	Print(&buf, nil, Options{JSON: true, Tier: TierExact, Total: 0, Stale: false})
	got = nil
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if _, present := got["stale"]; present {
		t.Errorf("stale should be omitted when false: %s", buf.String())
	}
}
