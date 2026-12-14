package main

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestBenchReplayTemporalPurgeAndSelfExclusion(t *testing.T) {
	hermeticEnv(t)
	root := t.TempDir()
	claudeRoot := filepath.Join(root, "claude")
	indexDir := filepath.Join(root, "index.db")

	sessions := []model.Session{
		{
			ID:      "conv-self-9999",
			Project: "replaydemo",
			Messages: []model.Message{
				{Role: "user", Text: "zephyr-quorum wal checkpoint tuning timeout", Time: time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)},
				{Role: "assistant", Text: "zephyr-quorum wal checkpoint tuning timeout exact self hit", Time: time.Date(2026, 12, 10, 10, 1, 0, 0, time.UTC)},
			},
		},
		{
			ID:      "sess-future-8888",
			Project: "replaydemo",
			Messages: []model.Message{
				{Role: "user", Text: "zephyr-quorum wal checkpoint tuning timeout future follow-up", Time: time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)},
				{Role: "assistant", Text: "zephyr-quorum wal checkpoint tuning timeout future answer", Time: time.Date(2026, 12, 12, 9, 5, 0, 0, time.UTC)},
			},
		},
		{
			ID:      "sess-gold-1111",
			Project: "replaydemo",
			Messages: []model.Message{
				{Role: "user", Text: "how do we configure zephyr-quorum wal checkpoint tuning", Time: time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)},
				{Role: "assistant", Text: "Set zephyr-quorum wal checkpoint timeout to 45s in config.", Time: time.Date(2026, 12, 9, 14, 5, 0, 0, time.UTC)},
			},
		},
		{
			ID:      "sess-older-2222",
			Project: "replaydemo",
			Messages: []model.Message{
				{Role: "user", Text: "unrelated zephyr-quorum notes from earlier sprint", Time: time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)},
				{Role: "assistant", Text: "Discussed zephyr-quorum metrics briefly.", Time: time.Date(2026, 12, 8, 8, 2, 0, 0, time.UTC)},
			},
		},
	}
	if err := writeBenchCorpus(claudeRoot, sessions); err != nil {
		t.Fatalf("write corpus: %v", err)
	}

	t.Setenv("DEJA_CLAUDE_ROOT", claudeRoot)
	t.Setenv("DEJA_INDEX_DIR", indexDir)
	t.Setenv("DEJA_EMBED", "off")
	t.Setenv("DEJA_EMBED_URL", "")

	// Build the index explicitly, then enforce DEJA_NO_AUTO_INDEX=1 for replay.
	if err := index.Ensure(indexDir, "", true, io.Discard); err != nil {
		t.Fatalf("build index: %v", err)
	}
	t.Setenv("DEJA_NO_AUTO_INDEX", "1")

	manifestPath := filepath.Join(root, "manifest.json")
	manifestJSON := `{"gold_pairs":[{"ts":"2026-12-10T10:00:00Z","date":"2026-12-10","conv_id":"conv-self-9999","project":"replaydemo","query":"zephyr-quorum wal checkpoint tuning","gold_id":"sess-gold-1111"}]}`
	if err := os.WriteFile(manifestPath, []byte(manifestJSON), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	out, err := captureRun(t, "bench", "replay", "--manifest", manifestPath, "--json")
	if err != nil {
		t.Fatalf("bench replay failed: %v", err)
	}

	var report replayReport
	if err = json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("unmarshal replay JSON %q: %v", out, err)
	}
	if report.Queries != 1 || len(report.Results) != 1 {
		t.Fatalf("queries = %d (%d results), want 1", report.Queries, len(report.Results))
	}
	res := report.Results[0]
	if res.PurgedCount < 2 {
		t.Fatalf("purged_count = %d, want >= 2 (self + future)", res.PurgedCount)
	}
	if slices.Contains(res.Top3, "conv-self-9999") {
		t.Fatalf("self conversation leaked into top3: %v", res.Top3)
	}
	if slices.Contains(res.Top3, "sess-future-8888") {
		t.Fatalf("future session (Updated > query_date) leaked into top3: %v", res.Top3)
	}
	if len(res.Top3) == 0 || res.Top3[0] != "sess-gold-1111" {
		t.Fatalf("top3 = %v, want sess-gold-1111 at rank 1", res.Top3)
	}
	if report.R1 != 1.0 || report.R3 != 1.0 || report.MRR != 1.0 {
		t.Fatalf("expected R1=1 R3=1 MRR=1, got R1=%.4f R3=%.4f MRR=%.4f", report.R1, report.R3, report.MRR)
	}
	if report.RBP50 != 0.5 || report.RBP50Residual != 0.5 {
		t.Fatalf("expected RBP50=0.5 residual=0.5, got rbp50=%.4f res=%.4f", report.RBP50, report.RBP50Residual)
	}
	if report.RBP50Interval != [2]float64{0.5, 1.0} {
		t.Fatalf("rbp50_interval = %v, want [0.5 1.0]", report.RBP50Interval)
	}
}

func TestBenchReplayHonorsNoAutoIndexAndPolicyGate(t *testing.T) {
	hermeticEnv(t)
	root := t.TempDir()
	manifestPath := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(manifestPath, []byte(`[{"date":"2026-12-10","conv_id":"c1","project":"secretproj","query":"alpha-token","gold_id":"s1"}]`), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	// 1. Strict DEJA_NO_AUTO_INDEX=1: missing index must fail instead of building.
	emptyIdx := filepath.Join(root, "missing-index")
	t.Setenv("DEJA_INDEX_DIR", emptyIdx)
	t.Setenv("DEJA_NO_AUTO_INDEX", "1")
	t.Setenv("DEJA_EMBED", "off")
	if _, err := captureRun(t, "bench", "replay", "--manifest", manifestPath, "--json"); err == nil {
		t.Fatal("expected error under DEJA_NO_AUTO_INDEX=1 with missing index")
	}
	if _, statErr := os.Stat(filepath.Join(emptyIdx, "manifest.gob")); !os.IsNotExist(statErr) {
		t.Fatalf("bench replay built index despite DEJA_NO_AUTO_INDEX=1")
	}

	// 2. Policy gate: visible before deny rule, hidden after deny rule.
	claudeRoot := filepath.Join(root, "claude")
	indexDir := filepath.Join(root, "policy-index")
	sessions := []model.Session{
		{
			ID:      "s1",
			Project: "secretproj",
			Messages: []model.Message{
				{Role: "user", Text: "alpha-token confidential config", Time: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)},
				{Role: "assistant", Text: "alpha-token answer", Time: time.Date(2026, 12, 9, 10, 1, 0, 0, time.UTC)},
			},
		},
	}
	if err := writeBenchCorpus(claudeRoot, sessions); err != nil {
		t.Fatalf("write corpus: %v", err)
	}
	t.Setenv("DEJA_CLAUDE_ROOT", claudeRoot)
	t.Setenv("DEJA_INDEX_DIR", indexDir)
	t.Setenv("DEJA_NO_AUTO_INDEX", "")
	if err := index.Ensure(indexDir, "", true, io.Discard); err != nil {
		t.Fatalf("build index: %v", err)
	}
	t.Setenv("DEJA_NO_AUTO_INDEX", "1")

	beforeOut, err := captureRun(t, "bench", "replay", "--manifest", manifestPath, "--json")
	if err != nil {
		t.Fatalf("bench replay before policy failed: %v", err)
	}
	var beforeReport replayReport
	if err = json.Unmarshal([]byte(beforeOut), &beforeReport); err != nil {
		t.Fatalf("unmarshal before report: %v", err)
	}
	if len(beforeReport.Results) != 1 || !slices.Contains(beforeReport.Results[0].Top3, "s1") {
		t.Fatalf("expected s1 visible before policy deny, got %+v", beforeReport.Results)
	}

	policyDir := filepath.Join(root, "config", "deja")
	if err := os.MkdirAll(policyDir, 0o700); err != nil {
		t.Fatalf("mkdir policy: %v", err)
	}
	if err := os.WriteFile(filepath.Join(policyDir, "policy.json"), []byte(`{"clients":{"cli":{"read":true,"projects":["allowedproj"]}}}`+"\n"), 0o600); err != nil {
		t.Fatalf("write policy: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))

	out, err := captureRun(t, "bench", "replay", "--manifest", manifestPath, "--json")
	if err != nil {
		t.Fatalf("bench replay with policy failed: %v", err)
	}
	var report replayReport
	if err = json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if len(report.Results) != 1 || len(report.Results[0].Top3) != 0 {
		t.Fatalf("denied project session leaked through policy gate: %+v", report.Results)
	}
}

func TestBenchReplayRBP50AndResidualMath(t *testing.T) {
	day9 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	day11 := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	mkHit := func(id string, updated time.Time, superseded string) search.Hit {
		return search.Hit{
			Session:    model.Session{ID: id, Updated: updated},
			Superseded: superseded,
		}
	}

	cases := []struct {
		name          string
		hits          []search.Hit
		replay        replayCase
		wantR1        float64
		wantR3        float64
		wantRR        float64
		wantRBP       float64
		wantRes       float64
		wantRank      int
		wantPurged    int
		wantEarlierR1 bool
	}{
		{
			name: "gold rank 1 single hit",
			hits: []search.Hit{mkHit("gold", day9, "")},
			replay: replayCase{
				Date:   "2026-12-10",
				ConvID: "self",
				Query:  "q1",
				GoldID: "gold",
			},
			wantR1: 1.0, wantR3: 1.0, wantRR: 1.0,
			wantRBP: 0.5, wantRes: 0.5, wantRank: 1,
		},
		{
			name: "gold rank 2 with future and self purged",
			hits: []search.Hit{
				mkHit("self", day9, ""),
				mkHit("future", day11, ""),
				mkHit("other1", day9, "2026-12-09"),
				mkHit("gold", day9, ""),
				mkHit("other2", day9, ""),
			},
			replay: replayCase{
				Date:   "2026-12-10",
				ConvID: "self",
				Query:  "q2",
				GoldID: "gold",
			},
			wantR1: 0.0, wantR3: 1.0, wantRR: 0.5,
			wantRBP: 0.25, wantRes: 0.75, wantRank: 2,
			wantPurged: 2, wantEarlierR1: true,
		},
		{
			name: "gold rank 3 with 12 hits",
			hits: []search.Hit{
				mkHit("a", day9, ""), mkHit("b", day9, ""), mkHit("gold", day9, ""),
				mkHit("d", day9, ""), mkHit("e", day9, ""), mkHit("f", day9, ""),
				mkHit("g", day9, ""), mkHit("h", day9, ""), mkHit("i", day9, ""),
				mkHit("j", day9, ""), mkHit("k", day9, ""), mkHit("l", day9, ""),
			},
			replay: replayCase{
				Date:   "2026-12-10",
				Query:  "q3",
				GoldID: "gold",
			},
			wantR1: 0.0, wantR3: 1.0, wantRR: 1.0 / 3.0,
			wantRBP: 0.125, wantRes: 0.875, wantRank: 3,
		},
		{
			name: "gold rank 10",
			hits: []search.Hit{
				mkHit("1", day9, ""), mkHit("2", day9, ""), mkHit("3", day9, ""),
				mkHit("4", day9, ""), mkHit("5", day9, ""), mkHit("6", day9, ""),
				mkHit("7", day9, ""), mkHit("8", day9, ""), mkHit("9", day9, ""),
				mkHit("gold", day9, ""),
			},
			replay: replayCase{
				Date:   "2026-12-10",
				Query:  "q10",
				GoldID: "gold",
			},
			wantR1: 0.0, wantR3: 0.0, wantRR: 0.1,
			wantRBP: 0.5 * math.Pow(0.5, 9), wantRes: 1.0 - 0.5*math.Pow(0.5, 9), wantRank: 10,
		},
		{
			name: "miss empty hits",
			hits: nil,
			replay: replayCase{
				Date:   "2026-12-10",
				Query:  "qmiss",
				GoldID: "gold",
			},
			wantR1: 0.0, wantR3: 0.0, wantRR: 0.0,
			wantRBP: 0.0, wantRes: 1.0, wantRank: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := scoreReplayHits(tc.hits, tc.replay, replayPersistence, replayEvalDepth)
			if got.R1 != tc.wantR1 || got.R3 != tc.wantR3 || got.GoldRank != tc.wantRank {
				t.Fatalf("got R1=%.2f R3=%.2f rank=%d, want R1=%.2f R3=%.2f rank=%d",
					got.R1, got.R3, got.GoldRank, tc.wantR1, tc.wantR3, tc.wantRank)
			}
			if math.Abs(got.RR-tc.wantRR) > 1e-12 {
				t.Fatalf("RR = %.12f, want %.12f", got.RR, tc.wantRR)
			}
			if math.Abs(got.RBP50-tc.wantRBP) > 1e-12 {
				t.Fatalf("RBP50 = %.12f, want %.12f", got.RBP50, tc.wantRBP)
			}
			if math.Abs(got.RBP50Residual-tc.wantRes) > 1e-12 {
				t.Fatalf("RBP50Residual = %.12f, want %.12f", got.RBP50Residual, tc.wantRes)
			}
			sum := got.RBP50 + got.RBP50Residual
			if sum > 1.0+1e-12 || math.Abs(sum-1.0) > 1e-12 {
				t.Fatalf("RBP50 + residual = %.12f, want exactly 1.0 (single gold label)", sum)
			}
			if got.PurgedCount != tc.wantPurged {
				t.Fatalf("PurgedCount = %d, want %d", got.PurgedCount, tc.wantPurged)
			}
			if got.EarlierR1 != tc.wantEarlierR1 {
				t.Fatalf("EarlierR1 = %v, want %v", got.EarlierR1, tc.wantEarlierR1)
			}
		})
	}
}

func TestBenchReplayDiffCollapsesTiesAndShowsChanged(t *testing.T) {
	baseline := replayReport{
		Source: "manifest.json", Queries: 3,
		R1: 0.3333, R3: 1.0, MRR: 0.6111, RBP50: 0.2917, RBP50Residual: 0.7083,
		P50MS: 40.0, P95MS: 60.0,
		Results: []replayQueryResult{
			{Date: "2026-12-08", ConvID: "c1", Project: "p", Query: "tie query one", GoldID: "g1", Top3: []string{"g1", "a", "b"}, GoldRank: 1, RBP50: 0.5, LatencyMS: 30.0},
			{Date: "2026-12-09", ConvID: "c2", Project: "p", Query: "changed query", GoldID: "g2", Top3: []string{"x", "y", "g2"}, GoldRank: 3, RBP50: 0.125, LatencyMS: 60.0},
			{Date: "2026-12-10", ConvID: "c3", Project: "p", Query: "tie query two", GoldID: "g3", Top3: []string{"m", "g3", "n"}, GoldRank: 2, RBP50: 0.25, LatencyMS: 40.0},
		},
	}
	current := replayReport{
		Source: "manifest.json", Queries: 3,
		R1: 0.6667, R3: 1.0, MRR: 0.8333, RBP50: 0.4167, RBP50Residual: 0.5833,
		P50MS: 28.0, P95MS: 35.0,
		Results: []replayQueryResult{
			{Date: "2026-12-08", ConvID: "c1", Project: "p", Query: "tie query one", GoldID: "g1", Top3: []string{"g1", "a", "b"}, GoldRank: 1, RBP50: 0.5, LatencyMS: 28.0},
			{Date: "2026-12-09", ConvID: "c2", Project: "p", Query: "changed query", GoldID: "g2", Top3: []string{"g2", "x", "y"}, GoldRank: 1, RBP50: 0.5, LatencyMS: 35.0},
			{Date: "2026-12-10", ConvID: "c3", Project: "p", Query: "tie query two", GoldID: "g3", Top3: []string{"m", "g3", "n"}, GoldRank: 2, RBP50: 0.25, LatencyMS: 25.0},
		},
	}

	diff := diffReplayReports(baseline, current, "baseline.json")
	if diff.Compared != 3 || diff.TiesIgnored != 2 || diff.Changed != 1 {
		t.Fatalf("unexpected diff counts: %+v", diff)
	}
	if len(diff.Changes) != 1 {
		t.Fatalf("len(Changes) = %d, want 1", len(diff.Changes))
	}
	ch := diff.Changes[0]
	if ch.Query != "changed query" || ch.GoldRankDelta != "#3 -> #1" {
		t.Fatalf("unexpected changed entry: %+v", ch)
	}
	if math.Abs(ch.RBP50Delta-0.375) > 1e-6 {
		t.Fatalf("RBP50Delta = %.4f, want +0.3750", ch.RBP50Delta)
	}
	if math.Abs(ch.LatencyDeltaMS-(-25.0)) > 1e-6 {
		t.Fatalf("LatencyDeltaMS = %.2f, want -25.00", ch.LatencyDeltaMS)
	}

	var buf bytes.Buffer
	printReplayDiffReport(&buf, diff)
	rendered := buf.String()
	for _, want := range []string{
		"changed: 1  ties ignored: 2",
		`"changed query"`,
		"old top-3: [x, y, g2]",
		"new top-3: [g2, x, y]",
		"gold_rank: #3 -> #1",
		"rbp50: +0.3750",
		"latency: -25.00 ms",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("diff output missing %q:\n%s", want, rendered)
		}
	}
	for _, tied := range []string{"tie query one", "tie query two"} {
		if strings.Contains(rendered, tied) {
			t.Errorf("tied query %q should not appear in diff output:\n%s", tied, rendered)
		}
	}
}

func TestBenchReplayEndToEndDiffFlag(t *testing.T) {
	hermeticEnv(t)
	root := t.TempDir()
	claudeRoot := filepath.Join(root, "claude")
	indexDir := filepath.Join(root, "index.db")

	sessions := []model.Session{
		{
			ID:      "gold-diff-1",
			Project: "diffproj",
			Messages: []model.Message{
				{Role: "user", Text: "cobalt-raft snapshot compaction stall", Time: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)},
				{Role: "assistant", Text: "Fixed cobalt-raft snapshot compaction stall.", Time: time.Date(2026, 12, 9, 10, 2, 0, 0, time.UTC)},
			},
		},
	}
	if err := writeBenchCorpus(claudeRoot, sessions); err != nil {
		t.Fatalf("write corpus: %v", err)
	}
	t.Setenv("DEJA_CLAUDE_ROOT", claudeRoot)
	t.Setenv("DEJA_INDEX_DIR", indexDir)
	t.Setenv("DEJA_EMBED", "off")
	if err := index.Ensure(indexDir, "", true, io.Discard); err != nil {
		t.Fatalf("build index: %v", err)
	}
	t.Setenv("DEJA_NO_AUTO_INDEX", "1")

	manifestPath := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(manifestPath, []byte(`[{"date":"2026-12-10","conv_id":"c-diff","project":"diffproj","query":"cobalt-raft snapshot compaction","gold_id":"gold-diff-1"}]`), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	baselinePath := filepath.Join(root, "baseline.json")
	baseline := replayReport{
		Source: manifestPath, Queries: 1,
		R1: 0, R3: 0, MRR: 0, RBP50: 0, RBP50Residual: 1,
		P50MS: 50.0, P95MS: 50.0,
		Results: []replayQueryResult{
			{Date: "2026-12-10", ConvID: "c-diff", Project: "diffproj", Query: "cobalt-raft snapshot compaction", GoldID: "gold-diff-1", Top3: []string{"other-stale-id"}, GoldRank: 0, RBP50: 0, LatencyMS: 50.0},
		},
	}
	rawBase, err := json.Marshal(baseline)
	if err != nil {
		t.Fatalf("marshal baseline: %v", err)
	}
	if err = os.WriteFile(baselinePath, rawBase, 0o600); err != nil {
		t.Fatalf("write baseline: %v", err)
	}

	out, err := captureRun(t, "bench", "replay", "--manifest", manifestPath, "--diff", baselinePath)
	if err != nil {
		t.Fatalf("bench replay --diff failed: %v", err)
	}
	for _, want := range []string{
		"deja bench replay (purged walk-forward)",
		"differential top-3 vs",
		"changed: 1  ties ignored: 0",
		"old top-3: [other-stale-id]",
		"new top-3: [gold-diff-1]",
		"gold_rank: miss -> #1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("CLI --diff output missing %q:\n%s", want, out)
		}
	}
}

func TestBenchReplayAutoMineAntigravityTranscript(t *testing.T) {
	hermeticEnv(t)
	root := t.TempDir()
	convID := "11111111-2222-3333-4444-555555555555"
	goldSingle := "aaaaaaaa-1111-2222-3333-444444444444"
	goldBatch := "bbbbbbbb-1111-2222-3333-444444444444"

	txDir := filepath.Join(root, "state", "agy-acp", "gemini_home", "antigravity-cli", "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(txDir, 0o700); err != nil {
		t.Fatalf("mkdir transcript dir: %v", err)
	}
	lines := []string{
		`{"step_index":1,"created_at":"2026-12-08T10:00:00Z","tool_calls":[{"name":"mcp_deja_deja","args":{"mode":"\"recall\"","project":"\"*\"","q":"\"sqlite shm loop\""}}]}`,
		`{"step_index":2,"created_at":"2026-12-08T10:00:02Z","content":"<deja-recall>\n1. [antigravity] deja-vu · ` + goldSingle + ` · 4 matches · updated 2026-12-07\n</deja-recall>"}`,
		`{"step_index":3,"created_at":"2026-12-08T10:00:10Z","tool_calls":[{"name":"mcp_deja_deja","args":{"mode":"\"inspect\"","q":"\"aaaaaaaa\""}}]}`,
		`{"step_index":4,"created_at":"2026-12-11T15:00:00Z","tool_calls":[{"name":"mcp_deja_deja","args":{"mode":"\"recall\"","project":"\"deja-vu\"","qs":"[\"first miss\",\"batch target query\"]"}}]}`,
		`{"step_index":5,"created_at":"2026-12-11T15:00:03Z","content":"<deja-recall>\n### Q1: \"first miss\" (0 matches)\n### Q2: \"batch target query\" (1 matched)\n1. [antigravity] deja-vu · ` + goldBatch + ` · 2 matches · updated 2026-12-10\n</deja-recall>"}`,
		`{"step_index":6,"created_at":"2026-12-11T15:00:12Z","tool_calls":[{"name":"mcp_deja_deja","args":{"mode":"\"context\"","q":"\"` + goldBatch + `\""}}]}`,
		// Self inspect must never be mined as gold.
		`{"step_index":7,"created_at":"2026-12-11T15:00:15Z","tool_calls":[{"name":"mcp_deja_deja","args":{"mode":"\"inspect\"","q":"\"` + convID + `\""}}]}`,
	}
	txPath := filepath.Join(txDir, "transcript.jsonl")
	if err := os.WriteFile(txPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	roots := []string{filepath.Join(root, "state", "agy-acp", "gemini_home", "antigravity-cli", "brain")}
	all, err := mineReplayCases(roots, "", "", 0)
	if err != nil {
		t.Fatalf("mineReplayCases: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("mined %d cases, want 2: %+v", len(all), all)
	}
	if all[0].Query != "sqlite shm loop" || all[0].GoldID != goldSingle || all[0].Date != "2026-12-08" {
		t.Fatalf("unexpected first mined case: %+v", all[0])
	}
	if all[1].Query != "batch target query" || all[1].GoldID != goldBatch || all[1].Date != "2026-12-11" || all[1].Project != "deja-vu" {
		t.Fatalf("unexpected second mined case: %+v", all[1])
	}

	// Date window and limit filters.
	bounded, err := mineReplayCases(roots, "2026-12-10", "2026-12-01", 10)
	if err != nil {
		t.Fatalf("mineReplayCases bounded: %v", err)
	}
	if len(bounded) != 1 || bounded[0].GoldID != goldSingle {
		t.Fatalf("date-filtered cases = %+v, want only %s", bounded, goldSingle)
	}

	limited, err := mineReplayCases(roots, "", "", 1)
	if err != nil {
		t.Fatalf("mineReplayCases limited: %v", err)
	}
	if len(limited) != 1 || limited[0].GoldID != goldBatch {
		t.Fatalf("limit=1 should keep newest mined case %s, got %+v", goldBatch, limited)
	}
}

func TestBenchReplayArgsAndHelp(t *testing.T) {
	hermeticEnv(t)

	var helpBuf bytes.Buffer
	printBenchReplayHelp(&helpBuf)
	for _, flag := range []string{"--manifest", "--after", "--before", "--limit", "--diff", "--json"} {
		if !strings.Contains(helpBuf.String(), flag) {
			t.Errorf("help text missing %s:\n%s", flag, helpBuf.String())
		}
	}

	if err := runBench([]string{"replay", "--help"}); err != nil {
		t.Fatalf("runBench replay --help failed: %v", err)
	}
	if _, err := parseBenchReplayArgs([]string{"--bad"}); err == nil || !strings.Contains(err.Error(), "bench replay") {
		t.Fatalf("expected unknown flag error naming bench replay, got: %v", err)
	}
	if _, err := parseBenchReplayArgs([]string{"--before", "2026/12/10"}); err == nil {
		t.Fatal("expected error for invalid --before date")
	}
	if _, err := parseBenchReplayArgs([]string{"--after", "2026-12-12", "--before", "2026-12-10"}); err == nil {
		t.Fatal("expected error when --after > --before")
	}
	if _, err := parseBenchReplayArgs([]string{"--limit", "0"}); err == nil {
		t.Fatal("expected error for --limit 0")
	}
}
