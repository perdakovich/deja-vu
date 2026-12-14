package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/usage"
)

func TestBatchRecallParallelExecutionOrderAndDeterminism(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-batchpar")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	tokens := []string{"paralpha1", "parbeta2", "pargamma3", "pardelta4", "pareps5", "parzeta6"}
	for i, tok := range tokens {
		sid := fmt.Sprintf("par-sess-%d", i)
		writeClaudeFixture(t, filepath.Join(proj, sid+".jsonl"), sid, []string{
			fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/batchpar","timestamp":"2026-10-%02dT10:00:00Z","message":{"role":"user","content":"Investigate %s worker latency"}}`, sid, i+1, tok),
			fmt.Sprintf(`{"type":"assistant","sessionId":%q,"cwd":"/work/batchpar","timestamp":"2026-10-%02dT10:01:00Z","message":{"role":"assistant","content":"Fixed %s by parallelizing independent sub-queries."}}`, sid, i+1, tok),
		})
	}
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	var inFlight atomic.Int32
	var peak atomic.Int32
	prev := recallSearch
	recallSearch = func(d string, o search.Options, progress io.Writer) (index.SearchResult, error) {
		cur := inFlight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		// Reverse-stagger delays so later sub-queries finish before earlier ones
		// if concurrent, proving output ordering is slot-deterministic.
		switch o.Query {
		case "paralpha1":
			time.Sleep(45 * time.Millisecond)
		case "parbeta2":
			time.Sleep(35 * time.Millisecond)
		case "pargamma3":
			time.Sleep(25 * time.Millisecond)
		case "pardelta4":
			time.Sleep(15 * time.Millisecond)
		default:
			time.Sleep(5 * time.Millisecond)
		}
		return prev(d, o, progress)
	}
	t.Cleanup(func() { recallSearch = prev })

	out1, err := callRecallBatchInFor(dir, "/work/batchpar", batchSurfaceCLI, policy.ActivationMCP, tokens, mcpRecallArgs{
		Project: "*",
		Limit:   2,
	}, nil, "", "")
	if err != nil {
		t.Fatalf("first parallel batch call failed: %v", err)
	}
	if p := peak.Load(); p < 2 {
		t.Fatalf("peak concurrent sub-queries = %d, want >= 2 (expected parallel execution)", p)
	}
	if p := peak.Load(); p > maxBatchSubqueryWorkers {
		t.Fatalf("peak concurrent sub-queries = %d > cap %d", p, maxBatchSubqueryWorkers)
	}

	// Verify Q1..Q6 appear in exact deterministic order.
	lastPos := -1
	for i, tok := range tokens {
		marker := fmt.Sprintf("### Q%d: %q", i+1, tok)
		pos := strings.Index(out1, marker)
		if pos < 0 {
			t.Fatalf("missing section %s in batch output:\n%s", marker, out1)
		}
		if pos <= lastPos {
			t.Fatalf("section %s out of order (pos=%d <= prev=%d):\n%s", marker, pos, lastPos, out1)
		}
		lastPos = pos
	}

	// Second call must produce byte-for-byte identical output.
	out2, err := callRecallBatchInFor(dir, "/work/batchpar", batchSurfaceCLI, policy.ActivationMCP, tokens, mcpRecallArgs{
		Project: "*",
		Limit:   2,
	}, nil, "", "")
	if err != nil {
		t.Fatalf("second parallel batch call failed: %v", err)
	}
	if out1 != out2 {
		t.Fatalf("parallel batch output is non-deterministic:\n--- run 1 ---\n%s\n--- run 2 ---\n%s", out1, out2)
	}
}

func TestBatchRecallRecordsQueryTags(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-qtags")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	writeClaudeFixture(t, filepath.Join(proj, "qt-1.jsonl"), "qt-1", []string{
		`{"type":"user","sessionId":"qt-1","cwd":"/work/qtags","timestamp":"2026-10-10T10:00:00Z","message":{"role":"user","content":"Tune ambercache eviction watermarks"}}`,
		`{"type":"assistant","sessionId":"qt-1","cwd":"/work/qtags","timestamp":"2026-10-10T10:01:00Z","message":{"role":"assistant","content":"We set ambercache high watermark to 80 percent."}}`,
	})
	writeClaudeFixture(t, filepath.Join(proj, "qt-2.jsonl"), "qt-2", []string{
		`{"type":"user","sessionId":"qt-2","cwd":"/work/qtags","timestamp":"2026-10-11T10:00:00Z","message":{"role":"user","content":"Inspect coralbroker partition rebalance"}}`,
		`{"type":"assistant","sessionId":"qt-2","cwd":"/work/qtags","timestamp":"2026-10-11T10:01:00Z","message":{"role":"assistant","content":"We pinned coralbroker rebalance timeout to 15s."}}`,
	})
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	var served int
	_, err := callMCPToolServed(dir, "deja", json.RawMessage(`{"mode":"recall","qs":["ambercache eviction","coralbroker rebalance"]}`), &served)
	if err != nil {
		t.Fatal(err)
	}
	if served < 2 {
		t.Fatalf("served = %d, want >= 2", served)
	}

	rawUsage, err := os.ReadFile(usage.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	var servedWithTags int
	for line := range strings.SplitSeq(strings.TrimSpace(string(rawUsage)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev usage.Event
		if uerr := json.Unmarshal([]byte(line), &ev); uerr != nil {
			t.Fatalf("unmarshal usage event: %v", uerr)
		}
		if ev.Sessions > 0 {
			if len(ev.QueryTags) == 0 {
				t.Errorf("served batch recall event missing qtags: %s", line)
			} else {
				servedWithTags++
			}
		}
	}
	if servedWithTags < 2 {
		t.Fatalf("expected >= 2 served batch events with qtags, got %d", servedWithTags)
	}

	worn := usage.WornSessionsForQuery(dir, "ambercache eviction")
	if worn["qt-1"] == 0 {
		t.Errorf("expected qt-1 to be worn for ambercache query via batch qtags, got %v", worn)
	}
	if worn["qt-2"] != 0 {
		t.Errorf("unrelated session qt-2 should not inherit ambercache qtags, got %v", worn)
	}
}

func TestBatchRecallLeadGateSuppressesUnrelatedSemanticAndNothingLeads(t *testing.T) {
	hermeticEnv(t)
	dir := t.TempDir()

	// Case 1: 0-lexical [semantic] noise on a concrete identifier query.
	semSub := batchSubQuery{
		raw:        "manifest-immich",
		effectiveQ: "manifest-immich",
		total:      3,
		ranked: rankedRecall{
			o: search.Options{Query: "manifest-immich", Semantic: true},
			hits: []search.Hit{
				{
					Session: model.Session{
						Harness: "gemini-web",
						Project: "-",
						ID:      "sem-noise-1",
						Messages: []model.Message{
							{Role: "user", Text: "is immanent related to philosophy"},
						},
					},
					Tier:     search.TierSemantic,
					Count:    0,
					Score:    0.42,
					Snippets: []string{"is immanent related to philosophy"},
				},
				{
					Session: model.Session{
						Harness: "gemini-web",
						Project: "-",
						ID:      "sem-noise-2",
						Messages: []model.Message{
							{Role: "user", Text: "etymology of Latin roots"},
						},
					},
					Tier:     search.TierSemantic,
					Count:    0,
					Score:    0.39,
					Snippets: []string{"etymology of Latin roots"},
				},
			},
		},
	}
	semOut, semRec := renderBatchSection(dir, 1, semSub, 3, 0, 1200, map[string]int{}, nil)
	if strings.Contains(semOut, "(3 matched)") {
		t.Errorf("0-lexical semantic noise should not claim matched:\n%s", semOut)
	}
	if !strings.Contains(semOut, "nearest by semantic similarity") {
		t.Errorf("0-lexical semantic noise should warn nearest by semantic similarity:\n%s", semOut)
	}
	if semRec.sessions != 1 {
		t.Errorf("filterNothingLeads should drop unrelated semantic filler rows (served=%d, want 1):\n%s", semRec.sessions, semOut)
	}
	if strings.Contains(semOut, "sem-noise-2") {
		t.Errorf("unrelated semantic filler row sem-noise-2 should be filtered:\n%s", semOut)
	}

	// Case 2: TierRelevance where nothing in the store is about the query.
	relSub := batchSubQuery{
		raw:        "zxqvbnm-nonexistent-symbol",
		effectiveQ: "zxqvbnm-nonexistent-symbol",
		total:      2,
		ranked: rankedRecall{
			result: index.SearchResult{
				Tier: search.TierRelevance,
				Variants: map[string][]string{
					"zxqvbnm": {""},
				},
			},
			o: search.Options{Query: "zxqvbnm-nonexistent-symbol"},
			hits: []search.Hit{
				{
					Session: model.Session{
						Harness: "claude",
						Project: "work/app",
						ID:      "rel-noise-1",
						Messages: []model.Message{
							{Role: "user", Text: "unrelated symbol discussion about buttons"},
						},
					},
					Tier:     search.TierRelevance,
					Count:    1,
					Snippets: []string{"unrelated symbol discussion about buttons"},
				},
				{
					Session: model.Session{
						Harness: "claude",
						Project: "work/app",
						ID:      "rel-noise-2",
						Messages: []model.Message{
							{Role: "user", Text: "another unrelated discussion about css"},
						},
					},
					Tier:     search.TierRelevance,
					Count:    1,
					Snippets: []string{"another unrelated discussion about css"},
				},
			},
		},
	}
	relOut, relRec := renderBatchSection(dir, 2, relSub, 3, 0, 1200, map[string]int{}, nil)
	if !strings.Contains(relOut, "none about it") {
		t.Errorf("nothing-lead relevance section should say none about it:\n%s", relOut)
	}
	if !strings.Contains(relOut, nothingIsAboutThis) {
		t.Errorf("nothing-lead relevance section should carry lead warning:\n%s", relOut)
	}
	if relRec.sessions != 1 || strings.Contains(relOut, "rel-noise-2") {
		t.Errorf("filterNothingLeads should drop unrelated relevance filler rows (served=%d):\n%s", relRec.sessions, relOut)
	}
}

func TestBatchRank1SnippetCapGivesRoomForAnswer(t *testing.T) {
	// Generous batch section room must not choke Rank #1 at 80 or 260 bytes.
	if got := batchRank1SnippetCap(900, 1); got < 400 || got > 520 {
		t.Errorf("batchRank1SnippetCap(900, 1) = %d, want [400..520]", got)
	}
	// Moderate room with 2 sibling hits should still give Rank #1 >= 240 bytes.
	if got := batchRank1SnippetCap(650, 2); got < 240 {
		t.Errorf("batchRank1SnippetCap(650, 2) = %d, want >= 240", got)
	}
	// Tight room should still stay bounded within remRoom and >= 80.
	if got := batchRank1SnippetCap(140, 2); got < 80 || got > 140 {
		t.Errorf("batchRank1SnippetCap(140, 2) = %d, want [80..140]", got)
	}
}
