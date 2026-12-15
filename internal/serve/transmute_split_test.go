package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

func TestPhaseBoundarySplitSeedStrictlyFourSectionsAndUnder4KB(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("DEJA_TRANSMUTE_DIR", filepath.Join(tmp, "transmute"))

	t0 := time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)
	var msgs []model.Message

	// Phase 1 (T1..T3): early user taste & anti-criteria that must survive 25 turns.
	msgs = append(msgs,
		model.Message{
			Role: model.RoleUser,
			Text: "Build the sidebar theme. Never use box-shadow or gradients, and keep zero external URLs.\nНикакого визуального мусора, делай проще и чище как в Sidebery.",
			Time: t0,
		},
		model.Message{
			Role: model.RoleAssistant,
			Text: "Settled: zero-dependency CSS using only :root tokens and clean Sidebery indentation.",
			Time: t0.Add(time.Minute),
		},
		model.Message{
			Role: model.RoleCommand,
			Text: "$ go test -count=1 ./internal/serve/ui",
			Time: t0.Add(2 * time.Minute),
		},
		model.Message{
			Role: model.RoleToolOutput,
			Text: "ok  \tgithub.com/vshulcz/deja-vu/internal/serve/ui\t1.201s\nCommand exited with code 0.",
			Time: t0.Add(2*time.Minute + 10*time.Second),
		},
		model.Message{
			Role: model.RoleToolOutput,
			Text: "[main 906b16e6] transmute,serve,ui: harden T3 flag validation and UI tokens",
			Time: t0.Add(3 * time.Minute),
		},
	)

	// Phase 2..3 (T4..T22): 19 bulky middle turns of noise that must NOT bloat the split seed.
	filler := strings.Repeat("BULKY_HISTORICAL_PHASE_NOISE_MUST_NOT_BLOAT_SEED ", 80)
	for turn := 4; turn <= 22; turn++ {
		ts := t0.Add(time.Duration(turn) * time.Minute)
		msgs = append(msgs,
			model.Message{Role: model.RoleUser, Text: fmt.Sprintf("Middle phase turn %d: %s", turn, filler), Time: ts},
			model.Message{Role: model.RoleAssistant, Text: fmt.Sprintf("Middle phase answer %d: %s", turn, filler), Time: ts.Add(15 * time.Second)},
		)
	}

	// Phase 4 (T23..T25): active phase goal, obfuscated secret, unresolved test failure, ticket T401, and trivial "ок го" tail ack.
	obfuscatedSecret := "ghp_0123456789\u200babcdefghij\rklmnopqrstuvwxyzAB"
	msgs = append(msgs,
		model.Message{
			Role: model.RoleUser,
			Text: "Now implement Phase-Boundary Thread Split with <=4 KB seed and preview dialog. Token check " + obfuscatedSecret,
			Time: t0.Add(23 * time.Minute),
		},
		model.Message{
			Role: model.RoleCommand,
			Text: "$ go test ./internal/serve -run TestSplitPreview",
			Time: t0.Add(24 * time.Minute),
		},
		model.Message{
			Role: model.RoleToolOutput,
			Text: "FAIL: TestSplitPreview: status 404 on /api/transmute/preview",
			Time: t0.Add(24*time.Minute + 5*time.Second),
		},
		model.Message{
			Role: model.RoleAssistant,
			Text: "Remaining next step: wire /api/transmute/preview and close ticket T401. Should we also expose a card button for turns >= 12?",
			Time: t0.Add(24*time.Minute + 20*time.Second),
		},
		model.Message{
			Role: model.RoleUser,
			Text: "ок го",
			Time: t0.Add(25 * time.Minute),
		},
		model.Message{
			Role: model.RoleAssistant,
			Text: "Starting implementation of /api/transmute/preview and modal.",
			Time: t0.Add(25*time.Minute + 10*time.Second),
		},
	)

	sess := model.Session{
		Harness: "antigravity",
		ID:      "8ad49591-1e7e-444a-a843-73d9d2b99301",
		Title:   "Long 25-turn multi-phase session",
		Project: "deja-vu",
		Started: t0,
		Updated: t0.Add(26 * time.Minute),
		Touched: []string{"internal/serve/transmute.go", "internal/serve/http.go"},
		Messages: msgs,
	}

	seed := BuildTransmuteSeed(sess, TransmuteOptions{
		Target: "t3",
		Mode:   "split",
	})

	if len(seed) > DefaultTransmuteSplitBudget {
		t.Fatalf("split seed exceeded 4 KiB cap: got %d bytes > %d:\n%s", len(seed), DefaultTransmuteSplitBudget, seed)
	}
	if !strings.HasPrefix(seed, "[deja-transmute: v2 op=handoff src=antigravity:8ad49591-1e7e-444a-a843-73d9d2b99301 to=t3]\n") {
		t.Fatalf("unexpected provenance line 1:\n%s", seed)
	}
	for _, want := range []string{
		"Phase-boundary split from antigravity",
		"Parent session: deja:8ad49591-1e7",
		"## Verified Invariants & Landed Commits",
		"906b16e6",
		"## User Anti-Criteria & Taste",
		"Never use box-shadow or gradients",
		"Никакого визуального мусора",
		"## Current Phase Goal",
		"Phase-Boundary Thread Split",
		"## Open Loops",
		"TestSplitPreview",
		"T401",
	} {
		if !strings.Contains(seed, want) {
			t.Errorf("split seed missing %q:\n%s", want, seed)
		}
	}
	for _, bad := range []string{
		"## Earlier Spine",
		"## Recent Turns",
		"BULKY_HISTORICAL_PHASE_NOISE_MUST_NOT_BLOAT_SEED",
		"ghp_0123456789abcdefghijklmnopqrstuvwxyzAB",
		"Active phase request [T25]: ок го", // trivial ack must be skipped in favor of substantive T23 request!
	} {
		if strings.Contains(seed, bad) {
			t.Errorf("split seed leaked %q:\n%s", bad, seed)
		}
	}
}

func TestHTTPTransmutePreviewAndSplitOpenNoSpineDuplication(t *testing.T) {
	srvTmp, idxDir, claudeRoot := hermeticServeEnv(t)
	transmuteDir := filepath.Join(srvTmp, "transmute")
	t.Setenv("DEJA_TRANSMUTE_DIR", transmuteDir)

	projDir := filepath.Join(srvTmp, "work", "deja-vu")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-30 * time.Minute).UTC()

	var lines []string
	lines = append(lines,
		mustJSON(t, map[string]any{"type": "user", "sessionId": "splitlong01", "cwd": projDir, "timestamp": now.Format(time.RFC3339), "message": map[string]any{"role": "user", "content": "Never duplicate raw transcripts in split mode."}}),
		mustJSON(t, map[string]any{"type": "assistant", "sessionId": "splitlong01", "cwd": projDir, "timestamp": now.Add(time.Minute).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": "Confirmed invariant: split mode caps seed to 4 KB without spine duplication."}}),
	)
	for i := 2; i <= 14; i++ {
		ts := now.Add(time.Duration(i) * time.Minute)
		lines = append(lines,
			mustJSON(t, map[string]any{"type": "user", "sessionId": "splitlong01", "cwd": projDir, "timestamp": ts.Format(time.RFC3339), "message": map[string]any{"role": "user", "content": fmt.Sprintf("Phase turn %d: refine preview endpoint.", i)}}),
			mustJSON(t, map[string]any{"type": "assistant", "sessionId": "splitlong01", "cwd": projDir, "timestamp": ts.Add(15 * time.Second).Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": fmt.Sprintf("Done turn %d.", i)}}),
		)
	}
	writeJSONLLines(t, filepath.Join(claudeRoot, "-work-deja-vu", "splitlong01.jsonl"), lines)

	if err := index.Ensure(idxDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	var capturedSeed string
	var capturedSpine string
	launcher := &DesktopLauncher{
		lookPath: func(bin string, _ []string) (string, error) {
			if bin == "t3" {
				return "/fake/bin/t3", nil
			}
			return "", os.ErrNotExist
		},
		environ: func() []string { return []string{"HOME=" + srvTmp, "PATH=/fake/bin"} },
		homeDir: func() string { return srvTmp },
		runT3: func(_ context.Context, _ string, _ []string, stdin string, _ []string) ([]byte, []byte, error) {
			capturedSeed = stdin
			return []byte(`{"threadId":"thr-split-1","projectId":"proj-deja"}`), nil, nil
		},
	}

	eng, err := NewEngine(Config{
		IndexDir: idxDir,
		Launcher: launcher,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	h := NewHandler(eng, "")

	// 1. GET /api/transmute/preview returns 4-section <=4 KB seed without creating any spine files.
	prevReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/transmute/preview?harness=claude&id=splitlong01&mode=split&to=t3&goal=Finish+modal", nil)
	prevReq.Host = "127.0.0.1:8071"
	prevReq.RemoteAddr = "127.0.0.1:54321"
	prevRec := httptest.NewRecorder()
	h.ServeHTTP(prevRec, prevReq)
	if prevRec.Code != http.StatusOK {
		t.Fatalf("GET /api/transmute/preview status = %d: %s", prevRec.Code, prevRec.Body.String())
	}
	var prevResp TransmutePreviewResponse
	if err := json.Unmarshal(prevRec.Body.Bytes(), &prevResp); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if !prevResp.OK || prevResp.Mode != "split" || prevResp.To != "t3" || prevResp.TotalTurns < 12 || prevResp.Bytes > DefaultTransmuteSplitBudget {
		t.Fatalf("unexpected preview response: %+v", prevResp)
	}
	for _, want := range []string{
		"## Verified Invariants & Landed Commits",
		"## User Anti-Criteria & Taste",
		"Never duplicate raw transcripts",
		"## Current Phase Goal",
		"Explicit directive: Finish modal",
		"## Open Loops",
	} {
		if !strings.Contains(prevResp.Seed, want) {
			t.Errorf("preview seed missing %q:\n%s", want, prevResp.Seed)
		}
	}

	// 2. POST /api/open with mode:"split", launcher:"t3" spawns T3 with <=4 KB seed and zero spine file written!
	openReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/open", bytes.NewBufferString(
		`{"harness":"claude","id":"splitlong01","target":"transmute","launcher":"t3","mode":"split","goal":"Ship split modal"}`,
	))
	openReq.Host = "127.0.0.1:8071"
	openReq.RemoteAddr = "127.0.0.1:54321"
	openReq.Header.Set("Content-Type", "application/json")
	openReq.Header.Set("X-Deja-Action", "open")
	openRec := httptest.NewRecorder()
	h.ServeHTTP(openRec, openReq)
	if openRec.Code != http.StatusOK {
		t.Fatalf("POST /api/open(split) status = %d: %s", openRec.Code, openRec.Body.String())
	}
	var openResp OpenResponse
	if err := json.Unmarshal(openRec.Body.Bytes(), &openResp); err != nil {
		t.Fatalf("decode open(split): %v", err)
	}
	capturedSpine = openResp.SpinePath
	if capturedSpine != "" {
		t.Errorf("split mode must not duplicate raw transcript into spine file, got SpinePath=%q", capturedSpine)
	}
	if _, statErr := os.Stat(transmuteDir); !os.IsNotExist(statErr) {
		t.Errorf("split mode created unexpected transmuteDir %s", transmuteDir)
	}
	if len(capturedSeed) == 0 || len(capturedSeed) > DefaultTransmuteSplitBudget || !strings.Contains(capturedSeed, "## User Anti-Criteria & Taste") {
		t.Errorf("unexpected split stdin seed (%d B):\n%s", len(capturedSeed), capturedSeed)
	}
}
