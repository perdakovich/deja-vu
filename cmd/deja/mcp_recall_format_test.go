package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestRecallRankFormatORDisjunctionAndRank1Promotion(t *testing.T) {
	hermeticEnv(t)

	now := time.Now().UTC().Truncate(time.Second)
	claudeDir := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-deja")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSess := func(file, id, text string, ts time.Time) {
		t.Helper()
		p := filepath.Join(claudeDir, file)
		line := `{"type":"user","message":{"role":"user","content":"` + text + `"},"timestamp":"` + ts.Format(time.RFC3339) + `","sessionId":"` + id + `","cwd":"/work/deja"}` + "\n"
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeSess("s1.jsonl", "sess-storeread", "audited StoreRead lock behavior in snapshot", now.Add(-4*time.Hour))
	writeSess("s2.jsonl", "sess-excluded", "respecting ExcludedHarnesses in index manifest", now.Add(-2*time.Hour))
	writeSess("s3.jsonl", "sess-both", "StoreRead respects ExcludedHarnesses policy", now.Add(-3*time.Hour))
	// Older & newer sessions in the same project for ViewAsOf Rank #1 promotion.
	writeSess("old.jsonl", "port-old", "postgres listens on port 5432 for staging cluster, postgres listens on port 5432 for staging cluster", now.Add(-6*time.Hour))
	writeSess("new.jsonl", "port-new", "postgres listens on port 6433 for staging cluster now", now.Add(-10*time.Minute))

	dir := os.Getenv("DEJA_INDEX_DIR")
	if err := index.Ensure(dir, "", false, nil); err != nil {
		t.Fatal(err)
	}

	// 1. Explicit uppercase OR disjunction across quoted phrases returns all 3 sessions at TierExact.
	res, _, hits, _, err := recallRankWithLiveForClient(dir, `"StoreRead" OR "ExcludedHarnesses"`, search.Options{
		Query: `"StoreRead" OR "ExcludedHarnesses"`,
		Now:   now,
		All:   true,
	}, nil, true, "")
	if err != nil {
		t.Fatalf("recallRankWithLiveForClient OR: %v", err)
	}
	if res.Tier != search.TierExact {
		t.Fatalf("OR Tier = %q, want %q", res.Tier, search.TierExact)
	}
	if len(hits) != 3 {
		t.Fatalf("OR hits len = %d, want 3: %+v", len(hits), hits)
	}
	if hits[0].Session.ID != "sess-both" {
		t.Fatalf("OR Rank #1 = %s, want sess-both", hits[0].Session.ID)
	}

	// 2. Lowercase "or" stays conjunctive (only sess-both holds both terms).
	_, _, proseHits, _, err := recallRankWithLiveForClient(dir, `StoreRead or ExcludedHarnesses`, search.Options{
		Query: `StoreRead or ExcludedHarnesses`,
		Now:   now,
		All:   true,
	}, nil, true, "")
	if err != nil {
		t.Fatalf("recallRankWithLiveForClient prose or: %v", err)
	}
	if len(proseHits) != 1 || proseHits[0].Session.ID != "sess-both" {
		t.Fatalf("lowercase 'or' hits = %+v, want only sess-both", proseHits)
	}

	// 3. Rank #1 promotes port-new above higher-TF port-old and carries no [earlier attempt] badge.
	_, _, portHits, _, err := recallRankWithLiveForClient(dir, `postgres port staging`, search.Options{
		Query: `postgres port staging`,
		Now:   now,
		All:   true,
	}, nil, true, "")
	if err != nil {
		t.Fatalf("recallRankWithLiveForClient port: %v", err)
	}
	if len(portHits) < 2 || portHits[0].Session.ID != "port-new" {
		t.Fatalf("port hits = %+v, want port-new at Rank #1", portHits)
	}
	if portHits[0].Superseded != "" {
		t.Fatalf("Rank #1 port-new carries Superseded=%q", portHits[0].Superseded)
	}
	if portHits[1].Session.ID != "port-old" || portHits[1].SupersededBy != "port-new" {
		t.Fatalf("port-old not marked superseded by port-new: %+v", portHits[1])
	}
}
