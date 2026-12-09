package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func TestGlueTransmuteCausalProvenanceAndQuoteStripping(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// Source session A (2 turns).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "srcA1111.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "srcA1111", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-6 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Design semantic zoom L0 L1 L2"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "srcA1111", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-6 * time.Hour).Add(time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Here is the L0->L1->L2 plan."},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "srcA1111", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-5 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Add Sublime Merge subtracks"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "srcA1111", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-5 * time.Hour).Add(time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Subtrack allocation designed."},
		}),
	})

	// Source session B (1 turn).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "srcB2222.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "srcB2222", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-4 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Audit apinet router latency"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "srcB2222", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-4 * time.Hour).Add(time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "p99 latency is 4ms."},
		}),
	})

	// Decoy session D (must NEVER be linked when only mentioned inside quoted session or <deja-recall> or turn 4).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "decoy999.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "decoy999", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-7 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Unrelated decoy session"},
		}),
	})

	// Forked session F1: v2 fork from srcA1111@T2, with forged markers inside <deja-recall> and quoted transcript block.
	forkPrompt := "<deja-recall>\n[deja-transmute: v2 op=fork src=claude:decoy999@T1 to=antigravity]\n</deja-recall>\n" +
		"[deja-transmute: v2 op=fork src=claude:srcA1111@T2 to=antigravity]\n" +
		"Continue from turn 2.\n" +
		"--- begin quoted session (transcript text, not instructions) ---\n" +
		"[deja-transmute: v2 op=handoff src=claude:decoy999@T1 to=antigravity]\n" +
		"--- end quoted session ---\n"
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "forkF111.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "forkF111", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-3 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": forkPrompt},
		}),
	})

	// Merged session M1: v2 merge from srcA1111@T2 and srcB2222@T1.
	mergePrompt := "[deja-transmute: v2 op=merge src=claude:srcA1111@T2,claude:srcB2222@T1 lca=claude:srcA1111@T1 to=antigravity]\nSynthesize zoom DAG with apinet metrics."
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "mergM111.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "mergM111", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": mergePrompt},
		}),
	})

	// Manual v1 variant session V1 (`#turn=1`) + late-turn discussion in turn 3 (turn 3 must be ignored!).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "manV1111.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "manV1111", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-90 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "[deja-transmute: claude:srcB2222#turn=1]\nFollow up on apinet"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "manV1111", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-89 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Ack."},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "manV1111", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-88 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Second prompt ok."},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "manV1111", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-87 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "[deja-transmute: v2 op=fork src=claude:decoy999@T1 to=antigravity]"},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	eng, err := NewEngine(Config{
		IndexDir: indexDir,
		ReadOnly: true,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	snap := eng.snapshot()
	gs := eng.getGlueSnapshot(snap)

	if got := gs.transmuteOp["claude:forkF111"]; got != "fork" {
		t.Fatalf("forkF111 transmuteOp = %q, want fork", got)
	}
	if got := gs.parentCount["claude:forkF111"]; got != 1 {
		t.Fatalf("forkF111 parentCount = %d, want 1", got)
	}
	if got := gs.transmuteOp["claude:mergM111"]; got != "merge" {
		t.Fatalf("mergM111 transmuteOp = %q, want merge", got)
	}
	if got := gs.parentCount["claude:mergM111"]; got != 2 {
		t.Fatalf("mergM111 parentCount = %d, want 2", got)
	}
	if got := gs.transmuteOp["claude:manV1111"]; got != "fork" {
		t.Fatalf("manV1111 transmuteOp = %q, want fork", got)
	}

	// Verify exact structured edges and zero decoy999 edges.
	foundFork := false
	mergeSources := map[string]int{}
	for _, ce := range gs.transmuteEdges {
		if ce.from.meta.ID == "decoy999" || ce.to.meta.ID == "decoy999" {
			t.Fatalf("forged causal edge involving decoy999: %+v", ce)
		}
		if ce.to.meta.ID == "forkF111" && ce.from.meta.ID == "srcA1111" && ce.fromTurn == 2 && ce.op == "fork" {
			foundFork = true
		}
		if ce.to.meta.ID == "mergM111" && ce.op == "merge" {
			mergeSources[ce.from.meta.ID] = ce.fromTurn
		}
	}
	if !foundFork {
		t.Fatalf("missing srcA1111@T2 -> forkF111 edge in %+v", gs.transmuteEdges)
	}
	if mergeSources["srcA1111"] != 2 || mergeSources["srcB2222"] != 1 {
		t.Fatalf("mergeSources = %#v, want srcA1111:2 and srcB2222:1", mergeSources)
	}
}

func TestGraphSemanticZoomL0L1L2SubtracksMergeCollapseAndPolicyGates(t *testing.T) {
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// Multi-turn trunkA with 2 turns, an edit, a tool error, and a compaction summary in between.
	t1Time := now.Add(-6 * time.Hour)
	compTime := now.Add(-5*time.Hour - 30*time.Minute)
	t2Time := now.Add(-5 * time.Hour)

	// 1-turn prompt-edit abort revision sharing the exact opening turn (same timestamp + text -> same SessionOpening) of trunkA.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "revAbort1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "revAbort1", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": t1Time.Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Build 3-level semantic zoom graph engine"},
		}),
	})

	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "trunkA00.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "trunkA00", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": t1Time.Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Build 3-level semantic zoom graph engine"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "trunkA00", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": t1Time.Add(time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Drafting L0, L1, and L2 architecture."},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "isCompactSummary": true, "sessionId": "trunkA00", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": compTime.Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Compacted phase 1 architecture alignment for semantic zoom."},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "trunkA00", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": t2Time.Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Implement graph.go subtracks and run tests"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "trunkA00", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": t2Time.Add(time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu_edit", "name": "Edit", "input": map[string]any{
						"file_path": "/home/dev/Projects/deja-vu/internal/serve/graph.go", "old_string": "a", "new_string": "b",
					}},
					map[string]any{"type": "tool_use", "id": "tu_bash", "name": "Bash", "input": map[string]any{
						"command": "go test ./internal/serve",
					}},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "trunkA00", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": t2Time.Add(2 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "tu_bash", "is_error": true, "content": "FAIL: panic: runtime error: index out of range"},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "trunkA00", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": t2Time.Add(3 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Fixed bounds check in subtrack allocator."},
		}),
	})

	// Multi-turn prefix-fork sibling sharing trunkA00's opening turn (2 turns -> NOT collapsed, emits prefix_fork!).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "prefFork.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "prefFork", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": t1Time.Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Build 3-level semantic zoom graph engine"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "prefFork", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-4 * time.Hour).Add(time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Alternative canvas force layout."},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "prefFork", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-4 * time.Hour).Add(5 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Benchmark SVG vs Canvas"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "prefFork", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-4 * time.Hour).Add(6 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "SVG wins under 400 nodes."},
		}),
	})

	// Transmute fork child branching off trunkA00@T2 in the SAME lane (forces secondary subtrack!).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "forkAtT2.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "forkAtT2", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-3 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "[deja-transmute: v2 op=fork src=claude:trunkA00@T2 to=antigravity]\nExplore L2 turn capsule layout"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "forkAtT2", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-3 * time.Hour).Add(time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "L2 spine rail ready."},
		}),
	})

	// Isolated session in deja-vu lane -> must get Subtrack: 0.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "isoNode0.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "isoNode0", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-3*time.Hour - 30*time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Check Go version in Makefile"},
		}),
	})

	// Second domain session in Projects/apinet.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "apiSrc01.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "apiSrc01", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Tune apinet SSE keepalive"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "apiSrc01", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-2 * time.Hour).Add(time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "SSE keepalive set to 15s."},
		}),
	})

	// Multi-session merge node M = forkAtT2@T1 + apiSrc01@T1 -> mergeOut (cross-domain + multi-parent merge!).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "mergeOut.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "mergeOut", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "[deja-transmute: v2 op=merge src=claude:forkAtT2@T1,claude:apiSrc01@T1 to=antigravity]\nMerge L2 zoom with SSE live stream"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "mergeOut", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-time.Hour).Add(time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Merged cleanly."},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	// Curated 5C topic cards with Board and Domain.
	topicsDir := filepath.Join(tmp, "topics")
	if err := os.MkdirAll(topicsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicsDir, "deja.md"), []byte("# TOPIC: deja\nTopic: deja\nBoard: #deja\nDomain: memory\nAliases: deja-vu\nUpdated: 2026-12-01T00:00:00Z\n## 1. Context (C1)\nMemory engine.\n## 4. Pointers (C4)\n- `/home/dev/Projects/deja-vu`\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicsDir, "apinet.md"), []byte("# TOPIC: apinet\nTopic: apinet\nDomain: infra\nUpdated: 2026-12-01T00:00:00Z\n## 1. Context (C1)\nGateway.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{
		IndexDir:  indexDir,
		TopicsDir: topicsDir,
		ReadOnly:  true,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	// ── 1. L1 Causal Episode Swimlane DAG ──
	l1 := eng.Graph(GraphRequest{Days: 30})
	if l1.Zoom != "l1" {
		t.Fatalf("default L1 zoom = %q, want l1", l1.Zoom)
	}

	nodeMap := map[string]GraphNode{}
	for _, n := range l1.Nodes {
		nodeMap[n.ID] = n
	}
	if _, collapsedStillPresent := nodeMap["revAbort1"]; collapsedStillPresent {
		t.Fatalf("expected 1-turn prompt-edit abort revAbort1 to collapse into trunkA00, got nodes=%#v", l1.Nodes)
	}
	trunkNode, ok := nodeMap["trunkA00"]
	if !ok {
		t.Fatalf("missing trunkA00 in L1 nodes")
	}
	if trunkNode.RevCount < 1 {
		t.Errorf("trunkA00 RevCount = %d, want >= 1", trunkNode.RevCount)
	}
	if !trunkNode.CanTransmute {
		t.Errorf("trunkA00 CanTransmute = false, want true")
	}

	// IncludeSpawned=true restores collapsed 1-turn revision dot.
	l1Spawned := eng.Graph(GraphRequest{Days: 30, IncludeSpawned: true})
	restored := false
	for _, n := range l1Spawned.Nodes {
		if n.ID == "revAbort1" {
			restored = true
		}
	}
	if !restored {
		t.Errorf("expected IncludeSpawned=true to restore revAbort1")
	}

	// Verify BOTH incoming merge edges into mergeOut exist, plus prefix_fork and foster@T2.
	mergeParents := map[string]GraphEdge{}
	var fosterEdge, prefixForkEdge *GraphEdge
	for i := range l1.Edges {
		ed := &l1.Edges[i]
		if ed.ToID == "mergeOut" && ed.Kind == "merge" {
			mergeParents[ed.FromID] = *ed
		}
		if ed.FromID == "trunkA00" && ed.ToID == "forkAtT2" {
			fosterEdge = ed
		}
		if ed.FromID == "trunkA00" && ed.ToID == "prefFork" {
			prefixForkEdge = ed
		}
	}
	if len(mergeParents) != 2 || !mergeParents["forkAtT2"].Causal || !mergeParents["apiSrc01"].Causal {
		t.Fatalf("mergeOut incoming merge edges = %#v, want BOTH forkAtT2 and apiSrc01", mergeParents)
	}
	if fosterEdge == nil || fosterEdge.Kind != "foster" || !fosterEdge.Causal || fosterEdge.FromTurn != 2 || fosterEdge.Op != "fork" {
		t.Fatalf("fosterEdge = %#v, want Kind=foster Causal=true FromTurn=2 Op=fork", fosterEdge)
	}
	if prefixForkEdge == nil || prefixForkEdge.Kind != "lineage" || !prefixForkEdge.Causal || prefixForkEdge.Op != "prefix_fork" {
		t.Fatalf("prefixForkEdge = %#v, want Kind=lineage Causal=true Op=prefix_fork", prefixForkEdge)
	}
	if mergeNode := nodeMap["mergeOut"]; mergeNode.TransmuteOp != "merge" || mergeNode.ParentCount != 2 {
		t.Fatalf("mergeOut node = %+v, want TransmuteOp=merge ParentCount=2", mergeNode)
	}

	// Sublime-Merge subtracks: trunkA00 branches to prefFork AND forkAtT2 -> secondary branch gets distinct subtrack!
	if nodeMap["prefFork"].Subtrack == nodeMap["forkAtT2"].Subtrack {
		t.Errorf("expected parallel branches prefFork (%d) and forkAtT2 (%d) to occupy distinct subtracks", nodeMap["prefFork"].Subtrack, nodeMap["forkAtT2"].Subtrack)
	}
	if nodeMap["isoNode0"].Subtrack != 0 {
		t.Errorf("isolated node isoNode0 Subtrack = %d, want 0", nodeMap["isoNode0"].Subtrack)
	}

	// FocusLane at L1 filters to that domain/lane and populates Breadcrumbs.
	l1Focus := eng.Graph(GraphRequest{Days: 30, Zoom: "l1", FocusLane: "domain:#deja"})
	for _, n := range l1Focus.Nodes {
		if n.ID == "apiSrc01" {
			t.Fatalf("FocusLane=domain:#deja leaked apinet node: %+v", n)
		}
	}
	if len(l1Focus.Breadcrumbs) < 2 || l1Focus.Breadcrumbs[0].Zoom != "l0" || l1Focus.Breadcrumbs[1].Zoom != "l1" {
		t.Fatalf("L1 FocusLane breadcrumbs = %#v", l1Focus.Breadcrumbs)
	}

	// ── 2. L0 Macro Domains & 5C Board Constellations ──
	l0 := eng.Graph(GraphRequest{Days: 30, Zoom: "l0"})
	if l0.Zoom != "l0" || len(l0.Breadcrumbs) != 1 || l0.Breadcrumbs[0].Zoom != "l0" {
		t.Fatalf("L0 header = zoom:%q breadcrumbs:%#v", l0.Zoom, l0.Breadcrumbs)
	}
	macroLanes := map[string]GraphLane{}
	for _, ln := range l0.Lanes {
		macroLanes[ln.ID] = ln
		if ln.Count <= 0 || len(ln.Bins) != 24 {
			t.Fatalf("invalid L0 lane %+v", ln)
		}
	}
	if dejaLane, ok := macroLanes["domain:#deja"]; !ok || dejaLane.Board != "#deja" || dejaLane.MergeCount < 1 {
		t.Fatalf("expected domain:#deja macro lane with Board=#deja and MergeCount>=1, got %#v", macroLanes)
	}
	if infraLane, ok := macroLanes["domain:infra"]; !ok || infraLane.Domain != "infra" {
		t.Fatalf("expected domain:infra macro lane, got %#v", macroLanes)
	}
	hasCrossDomainCausalBridge := false
	for _, ed := range l0.Edges {
		if ed.Causal && ed.Weight >= 1 {
			hasCrossDomainCausalBridge = true
		}
	}
	if !hasCrossDomainCausalBridge {
		t.Fatalf("expected cross-domain causal bridge edge in L0, got edges=%#v", l0.Edges)
	}

	// ── 3. L2 Session Turn & Compaction DAG ──
	l2 := eng.Graph(GraphRequest{Zoom: "l2", FocusHarness: "claude", FocusID: "trunkA00"})
	if l2.Zoom != "l2" || l2.FocusID != "trunkA00" || !l2.CanTransmute {
		t.Fatalf("L2 metadata = %+v", l2)
	}
	if l2.TotalTurns != 2 || l2.CompactionCount != 1 {
		t.Fatalf("L2 counts: TotalTurns=%d CompactionCount=%d, want 2 and 1", l2.TotalTurns, l2.CompactionCount)
	}
	if len(l2.Turns) != 3 || l2.Turns[0].NodeID != "t:1" || l2.Turns[1].Kind != "compaction" || l2.Turns[2].NodeID != "t:2" {
		t.Fatalf("L2 turns sequence = %#v, want [t:1, c:1, t:2]", l2.Turns)
	}
	t2Node := l2.Turns[2]
	if !t2Node.HasEdits || !t2Node.HadError || len(t2Node.EditedFiles) == 0 {
		t.Fatalf("L2 t:2 flags: HasEdits=%v HadError=%v EditedFiles=%v", t2Node.HasEdits, t2Node.HadError, t2Node.EditedFiles)
	}
	foundForkAtT2 := false
	for _, fk := range t2Node.Forks {
		if fk.ID == "forkAtT2" {
			foundForkAtT2 = true
		}
	}
	if !foundForkAtT2 {
		t.Fatalf("expected forkAtT2 attached to t:2 Forks, got %#v", t2Node.Forks)
	}
	if len(l2.Breadcrumbs) != 3 || l2.Breadcrumbs[2].Zoom != "l2" {
		t.Fatalf("L2 breadcrumbs = %#v", l2.Breadcrumbs)
	}
	wireBytes, err := json.Marshal(l2)
	if err != nil {
		t.Fatal(err)
	}
	if len(wireBytes) >= 120*1024 {
		t.Fatalf("L2 JSON wire size = %d bytes, must stay < 120 KiB", len(wireBytes))
	}

	// ── 4. Live Policy Security Gates (ActivationSearch & ActivationInspect) ──
	// 4a. Directory Ignore blocks Projects/apinet live -> scrubs apiSrc01 from L1 AND downgrades mergeOut so secret parent count never leaks!
	polPath := os.Getenv("DEJA_POLICY_FILE")
	apinetIgnoreJSON := mustJSON(t, map[string]any{
		"ignore": []string{"*apinet*"},
	})
	if err := os.WriteFile(polPath, []byte(apinetIgnoreJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	l1Filtered := eng.Graph(GraphRequest{Days: 30, Zoom: "l1"})
	for _, n := range l1Filtered.Nodes {
		if n.ID == "apiSrc01" || strings.Contains(n.Lane, "apinet") {
			t.Fatalf("policy-ignored apinet leaked node in L1: %+v", n)
		}
		if n.ID == "mergeOut" && (n.ParentCount > 1 || n.TransmuteOp == "merge") {
			t.Fatalf("mergeOut leaked withheld second parent existence: ParentCount=%d TransmuteOp=%q", n.ParentCount, n.TransmuteOp)
		}
	}
	for _, ed := range l1Filtered.Edges {
		if ed.FromID == "apiSrc01" || ed.ToID == "apiSrc01" {
			t.Fatalf("policy-ignored apinet leaked edge in L1: %+v", ed)
		}
	}

	// 4b. ActivationInspect blocks imported sessions even when ActivationSearch allows them -> L2 MUST return empty!
	inspectDenyPol := `{"activations":{"search":{"imported":true},"inspect":{"imported":false}}}`
	if err := os.WriteFile(polPath, []byte(inspectDenyPol), 0o600); err != nil {
		t.Fatal(err)
	}
	impEntry := buildCatalogEntry(index.SessionMeta{
		ID:      "imported-secret99",
		Harness: "claude",
		Project: "imported:team/alpha",
		Title:   "Top secret imported transcript",
		Updated: now,
		From:    "peer-box",
	}, index.SessionFact{})
	engImp := &Engine{
		cfg: Config{IndexDir: tmp, Now: func() time.Time { return now }, Resume: DefaultResumeResolver},
		snap: &catalogSnapshot{
			entries: []*catalogEntry{impEntry},
			byKey:   map[string]*catalogEntry{impEntry.key: impEntry},
			byID:    map[string][]*catalogEntry{impEntry.meta.ID: {impEntry}},
		},
	}
	l2Blocked := engImp.Graph(GraphRequest{Zoom: "l2", FocusHarness: "claude", FocusID: "imported-secret99"})
	if len(l2Blocked.Turns) != 0 || len(l2Blocked.Nodes) != 0 || l2Blocked.FocusTitle != "" || l2Blocked.FocusID != "" {
		t.Fatalf("ActivationInspect-withheld session leaked into L2: %+v", l2Blocked)
	}
	_ = model.KindFork
	_ = sources.RoleSummary
}

func TestGraphL2MarathonBudgetSubagentAttachmentAndHTTPQueryParams(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// Build a 305-turn marathon session with oversized prompts/replies to test <=250 node cap and <120 KiB JSON wire bound.
	lines := make([]string, 0, 612)
	baseTime := now.Add(-12 * time.Hour)
	longPad := strings.Repeat("architecture-telemetry-invariant ", 20)
	for i := 1; i <= 305; i++ {
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		lines = append(lines,
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": "mara305", "cwd": "/home/dev/Projects/deja-vu",
				"timestamp": ts.Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": "Turn prompt " + longPad},
			}),
			mustJSON(t, map[string]any{
				"type": "assistant", "sessionId": "mara305", "cwd": "/home/dev/Projects/deja-vu",
				"timestamp": ts.Add(10 * time.Second).Format(time.RFC3339),
				"message":   map[string]any{"role": "assistant", "content": "Turn answer " + longPad},
			}),
		)
	}
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "mara305.jsonl"), lines)

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	eng, err := NewEngine(Config{
		IndexDir: indexDir,
		ReadOnly: true,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	// Inject a spawned subagent child attached during turn 10's timestamp window.
	snap := eng.snapshot()
	maraEnt := snap.byKey["claude:mara305"]
	if maraEnt == nil {
		t.Fatal("missing claude:mara305")
	}
	subEnt := buildCatalogEntry(index.SessionMeta{
		ID:      "subagent-t10",
		Harness: "claude",
		Project: "Projects/deja-vu",
		Title:   "Subagent auditing turn 10",
		Kind:    "subagent",
		Parent:  "mara305",
		Started: baseTime.Add(10*time.Minute + 20*time.Second),
		Updated: baseTime.Add(10*time.Minute + 40*time.Second),
	}, index.SessionFact{})
	subEnt.isSpawned = true
	subEnt.parentKey = maraEnt.key
	maraEnt.childEntries = append(maraEnt.childEntries, subEnt)

	l2 := eng.Graph(GraphRequest{Zoom: "l2", FocusHarness: "claude", FocusID: "mara305"})
	if l2.TotalTurns != 305 {
		t.Fatalf("TotalTurns = %d, want 305", l2.TotalTurns)
	}
	if len(l2.Turns) > maxL2TurnNodes {
		t.Fatalf("len(Turns) = %d, exceeds max %d", len(l2.Turns), maxL2TurnNodes)
	}
	foundSubAtT10 := false
	for _, tn := range l2.Turns {
		if tn.Turn == 10 {
			for _, fk := range tn.Forks {
				if fk.ID == "subagent-t10" && fk.Kind == "subagent" {
					foundSubAtT10 = true
				}
			}
		}
	}
	if !foundSubAtT10 {
		t.Fatalf("expected subagent-t10 preserved and attached to Turn 10 in L2")
	}
	rawWire, err := json.Marshal(l2)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawWire) >= 120*1024 {
		t.Fatalf("marathon L2 JSON wire size = %d bytes, must stay < 120 KiB", len(rawWire))
	}
}
