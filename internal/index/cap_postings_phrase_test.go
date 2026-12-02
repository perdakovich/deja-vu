package index

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/query"
)

func TestPooledPhraseSearchPreservesTurnZeroMatch(t *testing.T) {
	tmp := hermeticIndexEnv(t)
	dir := filepath.Join(tmp, "index.db")
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	ss := make([]model.Session, 0, 1005)
	for i := range 1004 {
		at := now.Add(-time.Duration(i+10) * time.Minute)
		txt := fmt.Sprintf("alpha filler %d beta", i)
		if i == 1003 {
			txt = "older session with alpha beta exact phrase"
		}
		ss = append(ss, model.Session{
			Harness: "claude",
			ID:      fmt.Sprintf("bg-%04d", i),
			Project: "app",
			Started: at,
			Updated: at,
			Messages: []model.Message{
				{Role: "user", Text: txt, Time: at},
			},
		})
	}

	msgs := make([]model.Message, 0, 20)
	msgs = append(msgs, model.Message{
		Role: "user",
		Text: "exact phrase alpha beta in opening prompt",
		Time: now,
	})
	for i := 1; i < 20; i++ {
		msgs = append(msgs, model.Message{
			Role: "user",
			Text: fmt.Sprintf("alpha separate words %d beta", i),
			Time: now.Add(time.Duration(i) * time.Second),
		})
	}
	ss = append(ss, model.Session{
		Harness:  "claude",
		ID:       "target-phrase",
		Project:  "app",
		Started:  now,
		Updated:  now.Add(20 * time.Second),
		Messages: msgs,
	})
	writeTestStore(t, dir, ss...)

	unpooled, err := SearchDetailed(dir, query.Options{Query: `"alpha beta"`, Window: 0})
	if err != nil || len(unpooled.Sessions) != 2 {
		t.Fatalf("unpooled SearchDetailed = (%d, %v), want 2 sessions", len(unpooled.Sessions), err)
	}

	pooledRes, err := SearchDetailed(dir, query.Options{Query: `"alpha beta"`, Window: 10})
	if err != nil {
		t.Fatal(err)
	}
	foundTarget := false
	for _, s := range pooledRes.Sessions {
		if s.ID == "target-phrase" {
			foundTarget = true
		}
	}
	if !foundTarget {
		t.Fatalf("pooled SearchDetailed dropped exact phrase match target-phrase: got %d sessions", len(pooledRes.Sessions))
	}
}
