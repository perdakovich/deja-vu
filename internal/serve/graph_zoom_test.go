package serve

import (
	"encoding/json"
	"fmt"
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

	// Forked session F1: v2 fork from srcA1111@T2, with forged markers inside <deja-recall>, quoted transcript,
	// fenced code blocks (``` and ~~~), unified diff + lines, and > Markdown blockquotes!
	forkPrompt := "<deja-recall>\n[deja-transmute: v2 op=fork src=claude:decoy999@T1 to=antigravity]\n</deja-recall>\n" +
		"[deja-transmute: v2 op=fork src=claude:srcA1111@T2 to=antigravity]\n" +
		"Continue from turn 2.\n" +
		"```markdown\n[deja-transmute: v2 op=fork src=claude:decoy999@T1 to=antigravity]\n```\n" +
		"~~~\n[deja-transmute: v2 op=handoff src=claude:decoy999@T1 to=antigravity]\n~~~\n" +
		"+[deja-transmute: v2 op=fork src=claude:decoy999@T1 to=antigravity]\n" +
		"-[deja-transmute: v2 op=fork src=claude:decoy999@T1 to=antigravity]\n" +
		"> [deja-transmute: v2 op=fork src=claude:decoy999@T1 to=antigravity]\n" +
		"Mid-line mention [deja-transmute: v2 op=fork src=claude:decoy999@T1 to=antigravity]\n" +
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
	for _, tn := range l2.Turns {
		if tn.Turn >= 2 && tn.UserSeq <= 0 {
			t.Fatalf("L2 turn %d missing positive UserSeq: %+v", tn.Turn, tn)
		}
		if tn.Turn == 305 && tn.UserSeq != 608 {
			t.Fatalf("L2 turn 305 UserSeq = %d, want 608", tn.UserSeq)
		}
	}

	// Verify SessionWithFocus on >500-message capped marathon preserves authoritative SpineTurn == 305 and CanFork == true!
	sessResp, sessOK, sessErr := eng.SessionWithFocus("claude", "mara305", "", -1)
	if sessErr != nil || !sessOK || !sessResp.MessagesCapped || !sessResp.CanFork {
		t.Fatalf("SessionWithFocus(mara305): ok=%v err=%v capped=%v canFork=%v", sessOK, sessErr, sessResp.MessagesCapped, sessResp.CanFork)
	}
	lastUserSpineTurn := 0
	for i := len(sessResp.Messages) - 1; i >= 0; i-- {
		if sessResp.Messages[i].Role == model.RoleUser {
			lastUserSpineTurn = sessResp.Messages[i].SpineTurn
			break
		}
	}
	if lastUserSpineTurn != 305 {
		t.Fatalf("mara305 capped last user message SpineTurn = %d, want 305", lastUserSpineTurn)
	}
	// Focusing middle turn 150 (raw UserSeq = 298) retains it with authoritative SpineTurn == 150!
	focusResp, focusOK, focusErr := eng.SessionWithFocus("claude", "mara305", "", 298)
	if focusErr != nil || !focusOK || !focusResp.MessagesCapped {
		t.Fatalf("SessionWithFocus(mara305, 298): ok=%v err=%v capped=%v", focusOK, focusErr, focusResp.MessagesCapped)
	}
	foundTurn150 := false
	for _, m := range focusResp.Messages {
		if m.TurnIndex == 298 && m.SpineTurn == 150 {
			foundTurn150 = true
			break
		}
	}
	if !foundTurn150 {
		t.Fatalf("expected focused message TurnIndex=298 to carry SpineTurn=150 in capped response")
	}

	rawWire, err := json.Marshal(l2)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawWire) >= 120*1024 {
		t.Fatalf("marathon L2 JSON wire size = %d bytes, must stay < 120 KiB", len(rawWire))
	}
}

func TestGraphFixRound1SanitizationGatesLine1EditsCyrillicBudgetAndUnscopedDomainCluster(t *testing.T) {
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)

	// 1. Session with <thinking>-interleaved and zero-width-split secrets on BOTH dialogue turns and compactions,
	// plus multiline Edit old_string containing fake filename "fake.secret.yaml" on line 2, plus an ignored file edit.
	secretTurnReply := "password: <thin\u200bking>let me check internal thought</thinking> MySuper\u200bSecretPassword99!"
	secretCompaction := "Summary before compaction. password: <thinking>compaction internal thought</thinking> Compact\u200bSecretValue88!"
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "secOrder1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "secOrder1", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Rotate token password: <thinking>prompt thought</thinking> UserPromptSecret77!"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "secOrder1", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-2 * time.Hour).Add(time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": secretTurnReply},
					map[string]any{"type": "tool_use", "id": "tu_e1", "name": "Edit", "input": map[string]any{
						"file_path":  "/home/dev/Projects/deja-vu/internal/serve/real_target.go",
						"old_string": "fake.line2.go should never be parsed as edited path\nanother.bogus.ts",
						"new_string": "clean replacement",
					}},
					map[string]any{"type": "tool_use", "id": "tu_e2", "name": "Edit", "input": map[string]any{
						"file_path":  "/home/dev/Projects/ignored-vault/secret_config.json",
						"old_string": "a",
						"new_string": "b",
					}},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "isCompactSummary": true, "sessionId": "secOrder1", "cwd": "/home/dev/Projects/deja-vu",
			"timestamp": now.Add(-90 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": secretCompaction},
		}),
	})

	// Unscoped session matching curated topic #deja by title/alias (baseLane == repo:unscoped, macroID == domain:#deja).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp", "unscopedDeja1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "unscopedDeja1", "cwd": "/tmp",
			"timestamp": now.Add(-45 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Investigate deja-vu semantic zoom breadcrumbs"},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	topicsDir := filepath.Join(tmp, "topics")
	if err := os.MkdirAll(topicsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicsDir, "deja.md"), []byte("# TOPIC: deja\nTopic: deja\nBoard: #deja\nDomain: memory\nAliases: deja-vu\nUpdated: 2026-12-01T00:00:00Z\n## 1. Context (C1)\nMemory engine.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	polPath := os.Getenv("DEJA_POLICY_FILE")
	polJSON := mustJSON(t, map[string]any{
		"ignore": []string{"*ignored-vault*"},
		"activations": map[string]any{
			"search":  map[string]any{"imported": true},
			"inspect": map[string]any{"imported": false},
		},
	})
	if err := os.WriteFile(polPath, []byte(polJSON), 0o600); err != nil {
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

	// Attach an ActivationInspect-denied imported fork child onto secOrder1: allowed by search, denied by inspect!
	snap := eng.snapshot()
	gs := eng.getGlueSnapshot(snap)
	secEnt := snap.byKey["claude:secOrder1"]
	if secEnt == nil {
		t.Fatal("missing claude:secOrder1")
	}
	impChild := buildCatalogEntry(index.SessionMeta{
		ID:      "imported-fork-secret",
		Harness: "claude",
		Project: "imported:team/secret",
		Title:   "Imported child denied by ActivationInspect",
		Parent:  "secOrder1",
		From:    "peer",
		Started: now.Add(-110 * time.Minute),
		Updated: now.Add(-100 * time.Minute),
	}, index.SessionFact{})
	impChild.parentKey = secEnt.key
	secEnt.childEntries = append(secEnt.childEntries, impChild)
	gs.transmuteOut[secEnt.key] = append(gs.transmuteOut[secEnt.key], causalTransmuteEdge{
		from:     secEnt,
		to:       impChild,
		fromTurn: 1,
		op:       "fork",
	})

	l2 := eng.Graph(GraphRequest{Zoom: "l2", FocusHarness: "claude", FocusID: "secOrder1"})
	l2RawBytes, err := json.Marshal(l2)
	if err != nil {
		t.Fatal(err)
	}
	l2RawStr := string(l2RawBytes)
	for _, forbidden := range []string{
		"MySuperSecretPassword99",
		"CompactSecretValue88",
		"UserPromptSecret77",
		"let me check internal thought",
		"compaction internal thought",
		"prompt thought",
		"<thinking>",
		"imported-fork-secret",
		"Imported child denied",
		"fake.line2.go",
		"another.bogus.ts",
		"secret_config.json",
	} {
		if strings.Contains(l2RawStr, forbidden) {
			t.Fatalf("L2 payload leaked forbidden substring %q in %s", forbidden, l2RawStr)
		}
	}
	if len(l2.Lanes) > 0 && l2.Lanes[0].ForkCount != 0 {
		t.Fatalf("L2 lane ForkCount leaked inspect-withheld child: ForkCount=%d", l2.Lanes[0].ForkCount)
	}
	foundRealEdit := false
	for _, tn := range l2.Turns {
		for _, ef := range tn.EditedFiles {
			if strings.Contains(ef, "real_target.go") {
				foundRealEdit = true
			}
		}
	}
	if !foundRealEdit {
		t.Fatalf("expected real_target.go in EditedFiles, got %#v", l2.Turns)
	}

	// Verify episodeGlueSummary enforces live search policy gate on peers & citations!
	unscopedEnt := snap.byKey["claude:unscopedDeja1"]
	if unscopedEnt == nil {
		t.Fatal("missing claude:unscopedDeja1")
	}
	blockedPeer := buildCatalogEntry(index.SessionMeta{
		ID:      "vault-blocked-peer",
		Harness: "claude",
		Project: "Projects/ignored-vault",
		Path:    "/home/dev/Projects/ignored-vault/v.jsonl",
		Title:   "Blocked peer",
		Updated: now,
	}, index.SessionFact{})
	gs.citedBy[unscopedEnt.key] = append(gs.citedBy[unscopedEnt.key], blockedPeer)
	gs.transmuteIn[unscopedEnt.key] = append(gs.transmuteIn[unscopedEnt.key], causalTransmuteEdge{from: blockedPeer, to: unscopedEnt, op: "fork"})
	gs.transmuteOut[unscopedEnt.key] = append(gs.transmuteOut[unscopedEnt.key], causalTransmuteEdge{from: unscopedEnt, to: blockedPeer, op: "fork"})
	_, citedByCnt, trailCnt := episodeGlueSummary(snap, gs, unscopedEnt)
	if citedByCnt != 0 || trailCnt != 0 {
		t.Fatalf("episodeGlueSummary leaked policy-ignored peer counts: citedBy=%d trails=%d", citedByCnt, trailCnt)
	}

	// Verify L0 unscoped sub-cluster inside domain:#deja uses ShortID="domain:#deja" (NOT repo:unscoped)!
	l0 := eng.buildMacroTopicGraph(
		snap,
		gs,
		[]*catalogEntry{unscopedEnt},
		map[string]string{unscopedEnt.key: unscopedLaneID},
		now.AddDate(0, 0, -30),
		now,
		12,
		360,
		newSearchLivePolicyGate(),
	)
	foundUnscopedDomainCluster := false
	for _, n := range l0.Nodes {
		if n.Lane == "domain:#deja" && n.ID == "cluster:domain:#deja" {
			foundUnscopedDomainCluster = true
			if n.ShortID != "domain:#deja" || strings.Contains(n.Title, "unscoped") {
				t.Fatalf("L0 unscoped cluster inside domain:#deja got ShortID=%q Title=%q, want domain:#deja", n.ShortID, n.Title)
			}
		}
	}
	if !foundUnscopedDomainCluster {
		t.Fatalf("missing cluster:domain:#deja in L0 nodes: %#v", l0.Nodes)
	}

	// Verify Cyrillic 200-turn + 150-subagent session stays <= 250 total L2 nodes AND < 120 KiB JSON!
	cyrLines := make([]string, 0, 400)
	cyrChunk := strings.Repeat("архитектура семантического зума графа сессий и компактизации ", 12)
	for i := 1; i <= 200; i++ {
		ts := now.Add(-6 * time.Hour).Add(time.Duration(i) * time.Minute)
		cyrLines = append(cyrLines,
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": "cyr200", "cwd": "/home/dev/Projects/deja-vu",
				"timestamp": ts.Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": cyrChunk},
			}),
			mustJSON(t, map[string]any{
				"type": "assistant", "sessionId": "cyr200", "cwd": "/home/dev/Projects/deja-vu",
				"timestamp": ts.Add(5 * time.Second).Format(time.RFC3339),
				"message": map[string]any{
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "text", "text": cyrChunk},
						map[string]any{"type": "tool_use", "id": "tu_c", "name": "Edit", "input": map[string]any{
							"file_path": "/home/dev/Projects/deja-vu/internal/serve/файл_кириллица.go", "old_string": "а", "new_string": "б",
						}},
					},
				},
			}),
		)
	}
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", "cyr200.jsonl"), cyrLines)
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure cyr200: %v", err)
	}
	engCyr, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engCyr.Close() })

	snapCyr := engCyr.snapshot()
	cyrEnt := snapCyr.byKey["claude:cyr200"]
	if cyrEnt == nil {
		t.Fatal("missing claude:cyr200")
	}
	for sIdx := 0; sIdx < 150; sIdx++ {
		sub := buildCatalogEntry(index.SessionMeta{
			ID:      filepath.Base(filepath.Join("x", "sub-cyr-"+time.Duration(sIdx).String())),
			Harness: "claude",
			Project: "Projects/deja-vu",
			Title:   "Субагент параллельной проверки " + cyrChunk[:120],
			Kind:    "subagent",
			Parent:  "cyr200",
			Started: now.Add(-5 * time.Hour).Add(time.Duration(sIdx) * time.Minute),
			Updated: now.Add(-5 * time.Hour).Add(time.Duration(sIdx)*time.Minute + 10*time.Second),
		}, index.SessionFact{})
		sub.isSpawned = true
		sub.parentKey = cyrEnt.key
		cyrEnt.childEntries = append(cyrEnt.childEntries, sub)
	}

	l2Cyr := engCyr.Graph(GraphRequest{Zoom: "l2", FocusHarness: "claude", FocusID: "cyr200"})
	totalForks := 0
	for _, tn := range l2Cyr.Turns {
		totalForks += len(tn.Forks)
	}
	if len(l2Cyr.Turns)+totalForks > 250 || len(l2Cyr.Nodes) > 250 {
		t.Fatalf("L2 total nodes exceeded 250: turns=%d forks=%d nodes=%d", len(l2Cyr.Turns), totalForks, len(l2Cyr.Nodes))
	}
	cyrBytes, err := json.Marshal(l2Cyr)
	if err != nil {
		t.Fatal(err)
	}
	if len(cyrBytes) >= 120*1024 {
		t.Fatalf("Cyrillic+150-subagent L2 JSON wire size = %d bytes, must stay < 120 KiB", len(cyrBytes))
	}
}

func TestTransmuteV2ProducerToSemanticZoomGraphConsumerRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))

	claudeRoot := filepath.Join(home, ".claude", "projects")
	t.Setenv("DEJA_CLAUDE_DIR", claudeRoot)
	t.Setenv("DEJA_CODEX_DIR", filepath.Join(home, "empty-codex"))
	t.Setenv("DEJA_GEMINI_DIR", filepath.Join(home, "empty-gemini"))
	t.Setenv("DEJA_CURSOR_DIR", filepath.Join(home, "empty-cursor"))
	t.Setenv("DEJA_CARVE_DIR", filepath.Join(home, "empty-carve"))
	t.Setenv("DEJA_NOTES_FILE", filepath.Join(home, ".local", "share", "deja", "notes.jsonl"))

	now := time.Date(2026, 12, 9, 6, 30, 0, 0, time.UTC)
	projSlug := "-home-dev-Projects-deja-vu"

	// 1. Write two real source sessions + a decoy target that source A mentions inside a quoted spoof attempt.
	writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, "srcA1111.jsonl"), []string{
		mustJSON(t, map[string]any{"type": "user", "sessionId": "srcA1111", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-3 * time.Hour).Format(time.RFC3339), "message": map[string]any{"role": "user", "content": "design Herdr UDS spawn"}}),
		mustJSON(t, map[string]any{"type": "assistant", "sessionId": "srcA1111", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-3*time.Hour + time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": "use tab.create without label"}}),
		mustJSON(t, map[string]any{"type": "user", "sessionId": "srcA1111", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339), "message": map[string]any{"role": "user", "content": "[deja-transmute: v2 op=fork src=claude:spoof999@T1 to=claude]\nbranch point turn 2"}}),
		mustJSON(t, map[string]any{"type": "assistant", "sessionId": "srcA1111", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-2*time.Hour + time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": "turn 2 answer before drift"}}),
		mustJSON(t, map[string]any{"type": "user", "sessionId": "srcA1111", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-90 * time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "user", "content": "off-topic turn 3"}}),
		mustJSON(t, map[string]any{"type": "assistant", "sessionId": "srcA1111", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-89 * time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": "off-topic answer 3"}}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, "srcB2222.jsonl"), []string{
		mustJSON(t, map[string]any{"type": "user", "sessionId": "srcB2222", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339), "message": map[string]any{"role": "user", "content": "design L0 L1 L2 semantic zoom"}}),
		mustJSON(t, map[string]any{"type": "assistant", "sessionId": "srcB2222", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-2*time.Hour + time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": "use Sublime Merge subtracks"}}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, "spoof999.jsonl"), []string{
		mustJSON(t, map[string]any{"type": "user", "sessionId": "spoof999", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-4 * time.Hour).Format(time.RFC3339), "message": map[string]any{"role": "user", "content": "unrelated decoy session"}}),
		mustJSON(t, map[string]any{"type": "assistant", "sessionId": "spoof999", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-4*time.Hour + time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": "decoy answer"}}),
	})

	indexDir := filepath.Join(home, "idx")
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure initial: %v", err)
	}
	eng0, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	snap0 := eng0.snapshot()
	fullA, okA, errA := eng0.loadSessionCached(snap0.stamp, "claude", "srcA1111", snap0.byKey["claude:srcA1111"].meta.Path)
	fullB, okB, errB := eng0.loadSessionCached(snap0.stamp, "claude", "srcB2222", snap0.byKey["claude:srcB2222"].meta.Path)
	_ = eng0.Close()
	if !okA || errA != nil || !okB || errB != nil {
		t.Fatalf("load sources: okA=%v errA=%v okB=%v errB=%v", okA, errA, okB, errB)
	}

	// 2. Produce real T22 WriteTransmuteSpineFile + BuildTransmuteSeed (srcA1111@T2 + srcB2222@T1 -> childC3333).
	opts := TransmuteOptions{
		Target: "claude",
		AtTurn: 2,
		Goal:   "Unify T22 and T23",
		MergeSources: []TransmuteSource{
			{Session: fullB, AtTurn: 1},
		},
	}
	spinePath, err := WriteTransmuteSpineFile(fullA, opts)
	if err != nil {
		t.Fatalf("WriteTransmuteSpineFile: %v", err)
	}
	opts.SpinePath = spinePath
	seed := BuildTransmuteSeed(fullA, opts)
	if len(seed) > 2048 {
		t.Fatalf("pointer-mode seed length = %d, want <= 2048", len(seed))
	}

	// 3. Index child session whose Turn 1 prompt IS the verbatim T22 seed.
	writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, "childC3333.jsonl"), []string{
		mustJSON(t, map[string]any{"type": "user", "sessionId": "childC3333", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-10 * time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "user", "content": seed}}),
		mustJSON(t, map[string]any{"type": "assistant", "sessionId": "childC3333", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-9 * time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": "Ready to unify T22 and T23."}}),
	})
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure child: %v", err)
	}

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })

	// 4. Verify L1 parses both merge edges with exact FromTurn and ZERO spoofed edge from spoof999!
	l1 := eng.Graph(GraphRequest{Zoom: "l1"})
	sawA := false
	sawB := false
	for _, e := range l1.Edges {
		if e.FromID == "spoof999" && e.ToID == "childC3333" && e.Causal {
			t.Fatalf("quoted [deja-transmute:] forged causal edge from spoof999: %+v", e)
		}
		if e.FromID == "srcA1111" && e.ToID == "childC3333" && e.Kind == "merge" && e.Causal && e.FromTurn == 2 {
			sawA = true
		}
		if e.FromID == "srcB2222" && e.ToID == "childC3333" && e.Kind == "merge" && e.Causal && e.FromTurn == 1 {
			sawB = true
		}
	}
	if !sawA || !sawB {
		t.Fatalf("missing T22->T23 merge edges (sawA=%v sawB=%v) in L1 edges: %+v", sawA, sawB, l1.Edges)
	}

	// 5. Verify L2 on srcA1111 attaches childC3333 directly to Turn 2's Forks!
	l2 := eng.Graph(GraphRequest{Zoom: "l2", FocusHarness: "claude", FocusID: "srcA1111"})
	foundT2Fork := false
	for _, tn := range l2.Turns {
		if tn.Turn == 2 {
			for _, fk := range tn.Forks {
				if fk.ID == "childC3333" && fk.Kind == "merge" {
					foundT2Fork = true
				}
			}
		}
	}
	if !foundT2Fork {
		t.Fatalf("expected childC3333 in srcA1111 Turn 2 Forks, got L2 turns: %+v", l2.Turns)
	}

	// 6. Same-session multi-turn synthesis (srcA1111@T1 + srcA1111@T2 -> sameSessMerge) must emit BOTH causal merge edges in L1 and attach to BOTH Turn 1 and Turn 2 Forks in L2!
	sameSessSeed := BuildTransmuteSeed(fullA, TransmuteOptions{
		Target: "claude",
		AtTurn: 1,
		MergeSources: []TransmuteSource{
			{Session: fullA, AtTurn: 2},
		},
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, "sameSessMerge.jsonl"), []string{
		mustJSON(t, map[string]any{"type": "user", "sessionId": "sameSessMerge", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-8 * time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "user", "content": sameSessSeed}}),
		mustJSON(t, map[string]any{"type": "assistant", "sessionId": "sameSessMerge", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-7 * time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": "Synthesized T1 and T2 from srcA1111."}}),
	})

	// 7. 12-UUID merge round-trip through 2 KiB pointer-mode BuildTransmuteSeed -> Engine.Graph(Zoom: "l1") must preserve all 12 causal merge edges!
	uuidIDs := make([]string, 12)
	uuidSessions := make([]model.Session, 12)
	for i := 0; i < 12; i++ {
		uid := fmt.Sprintf("49093a2b-83bc-4462-a406-%012d", i+1)
		uuidIDs[i] = uid
		writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, uid+".jsonl"), []string{
			mustJSON(t, map[string]any{"type": "user", "sessionId": uid, "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-60*time.Minute + time.Duration(i)*time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "user", "content": fmt.Sprintf("UUID source %d prompt", i+1)}}),
			mustJSON(t, map[string]any{"type": "assistant", "sessionId": uid, "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-60*time.Minute + time.Duration(i)*time.Minute + 20*time.Second).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": fmt.Sprintf("UUID source %d answer", i+1)}}),
		})
		uuidSessions[i] = model.Session{
			Harness: "claude",
			ID:      uid,
			Project: "Projects/deja-vu",
			Updated: now.Add(-60*time.Minute + time.Duration(i)*time.Minute),
			Messages: []model.Message{
				{Role: model.RoleUser, Text: fmt.Sprintf("UUID source %d prompt", i+1)},
				{Role: model.RoleAssistant, Text: fmt.Sprintf("UUID source %d answer", i+1)},
			},
		}
	}
	uuidMerges := make([]TransmuteSource, 0, 11)
	for i := 1; i < 12; i++ {
		uuidMerges = append(uuidMerges, TransmuteSource{Session: uuidSessions[i], AtTurn: 1})
	}
	uuidOpts := TransmuteOptions{
		Target:       "claude",
		AtTurn:       1,
		Goal:         "Synthesize all 12 UUID branches",
		MergeSources: uuidMerges,
	}
	uuidSpine, err := WriteTransmuteSpineFile(uuidSessions[0], uuidOpts)
	if err != nil {
		t.Fatalf("WriteTransmuteSpineFile 12-UUID: %v", err)
	}
	uuidOpts.SpinePath = uuidSpine
	uuidSeed := BuildTransmuteSeed(uuidSessions[0], uuidOpts)
	writeJSONLLines(t, filepath.Join(claudeRoot, projSlug, "merge12UUID.jsonl"), []string{
		mustJSON(t, map[string]any{"type": "user", "sessionId": "merge12UUID", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-5 * time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "user", "content": uuidSeed}}),
		mustJSON(t, map[string]any{"type": "assistant", "sessionId": "merge12UUID", "cwd": "/home/dev/Projects/deja-vu", "timestamp": now.Add(-4 * time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": "All 12 UUID branches merged."}}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure multi-UUID & same-sess: %v", err)
	}
	eng2, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng2.Close() })

	// Warm snippet/session cache via Search and verify cachedTurnCount populates TurnCount > 0 on L1 nodes!
	sr := eng2.Search(SearchRequest{Query: "Herdr"})
	if len(sr.Episodes) == 0 || !sr.Episodes[0].CanFork {
		t.Fatalf("expected search hit with CanFork=true, got %+v", sr.Episodes)
	}

	l1After := eng2.Graph(GraphRequest{Zoom: "l1", MaxNodes: 200})
	sameSessT1 := false
	sameSessT2 := false
	uuidEdgesSeen := make(map[string]bool, 12)
	srcATurnCount := 0
	for _, n := range l1After.Nodes {
		if n.ID == "srcA1111" {
			srcATurnCount = n.TurnCount
		}
	}
	if srcATurnCount <= 0 {
		t.Fatalf("expected L1 srcA1111 TurnCount > 0 from cachedTurnCount/meta.Counted, got %d", srcATurnCount)
	}
	for _, e := range l1After.Edges {
		if e.FromID == "srcA1111" && e.ToID == "sameSessMerge" && e.Kind == "merge" && e.Causal {
			if e.FromTurn == 1 {
				sameSessT1 = true
			}
			if e.FromTurn == 2 {
				sameSessT2 = true
			}
		}
		if e.ToID == "merge12UUID" && e.Kind == "merge" && e.Causal && e.FromTurn == 1 {
			uuidEdgesSeen[e.FromID] = true
		}
	}
	if !sameSessT1 || !sameSessT2 {
		t.Fatalf("expected BOTH srcA1111@T1 and srcA1111@T2 -> sameSessMerge edges in L1 (T1=%v T2=%v), edges=%+v", sameSessT1, sameSessT2, l1After.Edges)
	}
	for _, uid := range uuidIDs {
		if !uuidEdgesSeen[uid] {
			t.Errorf("12-UUID merge dropped causal L1 merge edge from %s (got %d/12 edges)", uid, len(uuidEdgesSeen))
		}
	}

	l2Same := eng2.Graph(GraphRequest{Zoom: "l2", FocusHarness: "claude", FocusID: "srcA1111"})
	attachedT1 := false
	attachedT2 := false
	for _, tn := range l2Same.Turns {
		for _, fk := range tn.Forks {
			if fk.ID == "sameSessMerge" && fk.Kind == "merge" {
				if tn.Turn == 1 {
					attachedT1 = true
				}
				if tn.Turn == 2 {
					attachedT2 = true
				}
			}
		}
	}
	if !attachedT1 || !attachedT2 {
		t.Fatalf("expected sameSessMerge attached to BOTH Turn 1 and Turn 2 Forks in L2 (T1=%v T2=%v): %+v", attachedT1, attachedT2, l2Same.Turns)
	}
	seenNodeIDs := make(map[string]bool, len(l2Same.Nodes))
	for _, n := range l2Same.Nodes {
		if seenNodeIDs[n.ID] {
			t.Fatalf("duplicate L2 GraphNode.ID %q in mirror DAG", n.ID)
		}
		seenNodeIDs[n.ID] = true
	}

	// 8. Incremental ReloadIfStale on warm eng must pick up newly added transmute edges via rawTransmuteByVer cache.
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("eng.ReloadIfStale: %v", err)
	}
	l1Reloaded := eng.Graph(GraphRequest{Zoom: "l1", MaxNodes: 200})
	reloadUUIDSeen := 0
	reloadSameT1, reloadSameT2 := false, false
	for _, e := range l1Reloaded.Edges {
		if e.FromID == "srcA1111" && e.ToID == "sameSessMerge" && e.Kind == "merge" && e.Causal {
			if e.FromTurn == 1 {
				reloadSameT1 = true
			}
			if e.FromTurn == 2 {
				reloadSameT2 = true
			}
		}
		if e.ToID == "merge12UUID" && e.Kind == "merge" && e.Causal && e.FromTurn == 1 {
			reloadUUIDSeen++
		}
	}
	if !reloadSameT1 || !reloadSameT2 || reloadUUIDSeen != 12 {
		t.Fatalf("incremental reload missed causal transmute edges (T1=%v T2=%v uuid=%d/12)", reloadSameT1, reloadSameT2, reloadUUIDSeen)
	}
}
