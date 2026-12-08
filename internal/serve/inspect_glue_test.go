package serve

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/embed"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
	"github.com/vshulcz/deja-vu/internal/vault"
)

func assertValidUTF16Highlights(t *testing.T, label, text string, spans [][2]int, wantLowerSub string) {
	t.Helper()
	units := utf16.Encode([]rune(text))
	for i, sp := range spans {
		if sp[0] < 0 || sp[1] <= sp[0] || sp[1] > len(units) {
			t.Fatalf("%s highlight[%d] = %v out of UTF-16 bounds (len=%d)", label, i, sp, len(units))
		}
		// Ensure neither boundary splits a UTF-16 surrogate pair!
		if sp[0] > 0 && units[sp[0]-1] >= 0xD800 && units[sp[0]-1] <= 0xDBFF && units[sp[0]] >= 0xDC00 && units[sp[0]] <= 0xDFFF {
			t.Fatalf("%s highlight[%d] start=%d splits surrogate pair", label, i, sp[0])
		}
		if sp[1] < len(units) && units[sp[1]-1] >= 0xD800 && units[sp[1]-1] <= 0xDBFF && units[sp[1]] >= 0xDC00 && units[sp[1]] <= 0xDFFF {
			t.Fatalf("%s highlight[%d] end=%d splits surrogate pair", label, i, sp[1])
		}
		decoded := string(utf16.Decode(units[sp[0]:sp[1]]))
		for _, r := range decoded {
			if r == 0xFFFD {
				t.Fatalf("%s highlight[%d] produced replacement char (lone surrogate): %q", label, i, decoded)
			}
		}
		if wantLowerSub != "" && !strings.Contains(strings.ToLower(decoded), wantLowerSub) {
			t.Fatalf("%s highlight[%d] = %q, want %q", label, i, decoded, wantLowerSub)
		}
	}
}

func TestTurnUnclippedCopyUTF16SurrogateHighlightsAndSessionBudget(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_STORES", "claude")
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// Build a >72 KB assistant turn packed with surrogate-pair emojis (🚀🔥🧪),
	// embedded credentials, Unicode Bidi RLO (\u202e), and "targetword" both early
	// (~512 B) and beyond the 32 KiB inline session clip (~62 KB).
	var bigB strings.Builder
	bigB.WriteString("Opening 🚀🔥🧪 analysis for targetword with api_key=sk-live-9876543210abcdef and пароль: SuperSecretPass99 and \u202eRLO.\n")
	chunk := "🚀🔥🧪 Detailed cache admission metrics line with surrogate pairs to shift UTF-16 offsets cleanly.\n"
	for bigB.Len() < 62000 {
		bigB.WriteString(chunk)
	}
	bigB.WriteString("\nFinal tail section after 62KB: 🚀 targetword verified with postgres://admin:Hunter2Pass@db.local/app end.")
	bigTurnRaw := bigB.String()

	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "big-turn.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "big-turn", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-10 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Investigate targetword latency"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "big-turn", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-9 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": bigTurnRaw},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "big-turn", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-8 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu-write", "name": "Write", "input": map[string]any{
						"file_path": "/home/dev/Projects/apinet/secret_wrote.txt", "content": "RAW_WROTE_CONTENT_NEVER_SERVE",
					}},
				},
			},
		}),
	})

	// Build a second session with 24 turns × 30 KB (~720 KB) to verify the <= 512 KiB
	// total messages wire budget on GET /api/session.
	var budgetLines []string
	pad30K := strings.Repeat("🚀 budget padding block for marathon wire cap verification. ", 520)
	for i := range 24 {
		role := "user"
		body := fmt.Sprintf("Turn %d prompt %s", i, pad30K)
		if i%2 == 1 {
			role = "assistant"
			if i == 21 {
				body = fmt.Sprintf("Turn %d needlefocus match %s", i, pad30K)
			} else {
				body = fmt.Sprintf("Turn %d response %s", i, pad30K)
			}
		}
		budgetLines = append(budgetLines, mustJSON(t, map[string]any{
			"type": role, "sessionId": "wire-budget", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(time.Duration(i-30) * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": role, "content": body},
		}))
	}
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "wire-budget.jsonl"), budgetLines)

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ts := httptest.NewServer(NewHandler(eng, ""))
	defer ts.Close()

	// 1. GET /api/session clips >32 KiB turn, marks truncated=true + raw_bytes, and emits exact UTF-16 highlights.
	res, err := http.Get(ts.URL + "/api/session?harness=claude&id=big-turn&q=targetword")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/session status = %d", res.StatusCode)
	}
	var sessResp SessionResponse
	if err := json.NewDecoder(res.Body).Decode(&sessResp); err != nil {
		t.Fatal(err)
	}
	if len(sessResp.Messages) < 2 {
		t.Fatalf("messages len = %d, want >= 2", len(sessResp.Messages))
	}
	for _, msg := range sessResp.Messages {
		if msg.Role == model.RoleWrote || strings.Contains(msg.Text, "RAW_WROTE_CONTENT_NEVER_SERVE") {
			t.Fatalf("/api/session exposed RoleWrote message: %+v", msg)
		}
	}
	m1 := sessResp.Messages[1]
	if !m1.Truncated || m1.RawBytes < 62000 || len(m1.Text) > maxDialogueTurnBytes+64 {
		t.Fatalf("turn 1 clip mismatch: truncated=%v raw_bytes=%d len=%d", m1.Truncated, m1.RawBytes, len(m1.Text))
	}
	for _, secret := range []string{"sk-live-9876543210abcdef", "SuperSecretPass99", "Hunter2Pass", "\u202e"} {
		if strings.Contains(m1.Text, secret) {
			t.Fatalf("/api/session leaked %q", secret)
		}
	}
	if len(m1.Highlights) == 0 {
		t.Fatal("expected highlights on clipped turn 1")
	}
	assertValidUTF16Highlights(t, "session.turn1", m1.Text, m1.Highlights, "targetword")

	// 2. GET /api/turn returns 100% unclipped redacted text without "\n… [truncated]" and fresh UTF-16 highlights!
	for _, ep := range []string{"/api/turn", "/api/session/turn"} {
		tRes, err := http.Get(ts.URL + ep + "?harness=claude&id=big-turn&turn=1&q=targetword")
		if err != nil {
			t.Fatal(err)
		}
		rawBody, _ := io.ReadAll(tRes.Body)
		_ = tRes.Body.Close()
		if tRes.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", ep, tRes.StatusCode, string(rawBody))
		}
		var tr TurnResponse
		if err := json.Unmarshal(rawBody, &tr); err != nil {
			t.Fatal(err)
		}
		if tr.Truncated || len(tr.Text) != tr.RawBytes || len(tr.Text) < 62000 {
			t.Fatalf("%s turn truncated=%v len=%d raw_bytes=%d", ep, tr.Truncated, len(tr.Text), tr.RawBytes)
		}
		if strings.Contains(tr.Text, "[truncated]") {
			t.Fatalf("%s unexpectedly contains [truncated] suffix", ep)
		}
		if !strings.Contains(tr.Text, "Final tail section after 62KB:") {
			t.Fatalf("%s missing >62KB tail section", ep)
		}
		for _, secret := range []string{"sk-live-9876543210abcdef", "SuperSecretPass99", "Hunter2Pass", "\u202e"} {
			if strings.Contains(tr.Text, secret) {
				t.Fatalf("%s leaked %q", ep, secret)
			}
		}
		if len(tr.Highlights) < 2 {
			t.Fatalf("%s expected >= 2 highlights (both head and >62KB tail), got %v", ep, tr.Highlights)
		}
		assertValidUTF16Highlights(t, ep+".turn1", tr.Text, tr.Highlights, "targetword")
	}

	// Error status checks on /api/turn (including RoleWrote turn index -> 404).
	wroteIdx := -1
	if snap := eng.snapshot(); snap != nil {
		if ent := findCatalogEntry(snap, "claude", "big-turn"); ent != nil {
			if full, ok, err := eng.loadSessionCached(snap.stamp, ent.meta.Harness, ent.meta.ID, ent.meta.Path); err == nil && ok {
				for idx, m := range full.Messages {
					if m.Role == model.RoleWrote {
						wroteIdx = idx
						break
					}
				}
			}
		}
	}
	if wroteIdx < 0 {
		t.Fatal("expected big-turn fixture to contain a RoleWrote message")
	}
	for _, tc := range []struct {
		query      string
		wantStatus int
	}{
		{"", http.StatusBadRequest},
		{"?id=big-turn", http.StatusBadRequest},
		{"?id=big-turn&turn=-1", http.StatusBadRequest},
		{"?id=big-turn&turn=abc", http.StatusBadRequest},
		{"?id=big-turn&turn=99", http.StatusNotFound},
		{"?id=nonexistent&turn=0", http.StatusNotFound},
		{fmt.Sprintf("?harness=claude&id=big-turn&turn=%d", wroteIdx), http.StatusNotFound},
	} {
		r, err := http.Get(ts.URL + "/api/turn" + tc.query)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != tc.wantStatus {
			t.Fatalf("GET /api/turn%s status = %d, want %d (body=%s)", tc.query, r.StatusCode, tc.wantStatus, string(b))
		}
		if strings.Contains(string(b), "RAW_WROTE_CONTENT_NEVER_SERVE") {
			t.Fatalf("GET /api/turn%s leaked RoleWrote body", tc.query)
		}
	}

	// 3. Verify 512 KiB total messages wire budget on marathon session.
	wbRes, err := http.Get(ts.URL + "/api/session?harness=claude&id=wire-budget&q=needlefocus")
	if err != nil {
		t.Fatal(err)
	}
	defer wbRes.Body.Close()
	var wbSess SessionResponse
	if err := json.NewDecoder(wbRes.Body).Decode(&wbSess); err != nil {
		t.Fatal(err)
	}
	totalWireTextBytes := 0
	sawTruncated := false
	for _, m := range wbSess.Messages {
		totalWireTextBytes += len(m.Text)
		if m.Truncated {
			sawTruncated = true
			if m.RawBytes <= len(m.Text) {
				t.Fatalf("turn %d marked truncated but raw_bytes=%d <= len=%d", m.TurnIndex, m.RawBytes, len(m.Text))
			}
			if !strings.HasSuffix(m.Text, "\n… [truncated]") {
				t.Fatalf("turn %d budget-clipped text missing '\\n… [truncated]' suffix (tail=%q)", m.TurnIndex, m.Text[max(0, len(m.Text)-32):])
			}
		}
		if len(m.Highlights) > 0 {
			assertValidUTF16Highlights(t, fmt.Sprintf("wire-budget.turn%d", m.TurnIndex), m.Text, m.Highlights, "needlefocus")
		}
	}
	if totalWireTextBytes > maxSessionWireTurnBytes+4096 {
		t.Fatalf("total wire text bytes = %d, exceeded 512 KiB budget (%d)", totalWireTextBytes, maxSessionWireTurnBytes)
	}
	if !sawTruncated {
		t.Fatal("expected budget-clipped turns on 720 KB session to mark truncated=true")
	}
}

func TestInspectEndpointViewsRedactionAndLivePolicyGate(t *testing.T) {
	tmp, indexDir, _ := hermeticServeEnv(t)
	realParentDir := filepath.Join(tmp, "real-claude-parent")
	symlinkParentDir := filepath.Join(tmp, "symlink-claude-parent")
	if err := os.MkdirAll(realParentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realParentDir, symlinkParentDir); err != nil {
		t.Fatal(err)
	}
	claudeRoot := filepath.Join(symlinkParentDir, "claude")
	t.Setenv("DEJA_CLAUDE_ROOT", claudeRoot)
	agRoot := filepath.Join(tmp, "antigravity")
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", agRoot)
	t.Setenv("DEJA_STORES", "claude,antigravity")
	now := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

	rootPath := filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "insp-root.jsonl")
	realRootDir := filepath.Join(realParentDir, "claude", "-home-dev-Projects-apinet")
	writeJSONLLines(t, rootPath, []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "insp-root", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-30 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Audit cache with api_key=sk-secret-token-123456"},
		}),
		mustJSON(t, map[string]any{
			"type": "summary", "sessionId": "insp-root", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-25 * time.Minute).Format(time.RFC3339),
			"summary":   "Checkpoint milestone: validated layout \u202eRLO",
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "insp-root", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-20 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Run unit suite and edit cache.go"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "insp-root", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-19 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu-edit", "name": "Edit", "input": map[string]any{
						"file_path": "/home/dev/Projects/apinet/internal/cache/cache.go", "old_string": "a", "new_string": "b",
					}},
					map[string]any{"type": "tool_use", "id": "tu-cmd1", "name": "Bash", "input": map[string]any{
						"command": "go build ./broken",
					}},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "insp-root", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-18 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type": "tool_result", "tool_use_id": "tu-cmd1", "is_error": true,
						"content": "Error: undefined: BrokenSymbol\nexit status 2",
					},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "insp-root", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-17 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu-cmd2", "name": "Bash", "input": map[string]any{
						"command": "go test ./internal/cache/...",
					}},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "insp-root", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-16 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type": "tool_result", "tool_use_id": "tu-cmd2", "is_error": false,
						"content": "ok  \tgithub.com/example/apinet/internal/cache\t0.012s",
					},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "insp-root", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-15 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role":    "assistant",
				"content": "[Thinking]\n**Checking Results**\n\nSECRET_COT_DO_NOT_LEAK\n\nAll cache tests green after fixing BrokenSymbol.",
			},
		}),
	})

	// Spawned child subagent linked to insp-root.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "insp-child.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "insp-root",
			"isSidechain": true, "agentId": "insp-child", "attributionAgent": "verifier", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-14 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Verify race freedom on cache.go"},
		}),
	})

	// Policy-restricted session in private/vault.
	vaultPath := filepath.Join(claudeRoot, "-home-dev-private-vault", "vault-sess.jsonl")
	writeJSONLLines(t, vaultPath, []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "vault-sess", "cwd": "/home/dev/private/vault",
			"timestamp": now.Add(-5 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Top secret vault master plan"},
		}),
	})

	policyPath := os.Getenv("DEJA_POLICY_FILE")
	writePolicy := func(raw string) {
		if err := os.MkdirAll(filepath.Dir(policyPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(policyPath, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePolicy(`{"ignore":["**/private/vault/**"]}`)

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ts := httptest.NewServer(NewHandler(eng, ""))
	defer ts.Close()

	shortRoot := digest.Short("insp-root")
	for _, view := range []string{"session", "spine", "state", "compactions", "timeline", "resources", "effects", "lineage", "trails"} {
		u := fmt.Sprintf("%s/api/inspect?target=claude:%s&view=%s", ts.URL, "insp-root", view)
		if view == "session" {
			// Also exercise short-ID target resolution!
			u = fmt.Sprintf("%s/api/inspect?target=%s&view=%s", ts.URL, shortRoot, view)
		}
		r, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		rawBytes, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", u, r.StatusCode, string(rawBytes))
		}
		rawStr := string(rawBytes)
		// Zero host filesystem path, secret, CoT, or RLO leak across ALL views!
		for _, forbidden := range []string{rootPath, claudeRoot, realParentDir, "sk-secret-token-123456", "\u202e"} {
			if forbidden != "" && strings.Contains(rawStr, forbidden) {
				t.Fatalf("view=%s leaked forbidden substring %q in %s", view, forbidden, rawStr)
			}
		}
		if (view == "spine" || view == "state") && strings.Contains(rawStr, "SECRET_COT_DO_NOT_LEAK") {
			t.Fatalf("view=%s leaked multi-paragraph CoT: %s", view, rawStr)
		}

		var ir InspectAPIResponse
		if err := json.Unmarshal(rawBytes, &ir); err != nil {
			t.Fatal(err)
		}
		if ir.SourceCoverage.LogFile != "" {
			t.Fatalf("view=%s SourceCoverage.LogFile = %q, want empty", view, ir.SourceCoverage.LogFile)
		}
		if ir.Session != nil && ir.Session.CWD != "" {
			t.Fatalf("view=%s Session.CWD = %q, want empty", view, ir.Session.CWD)
		}
		if view == "effects" {
			if ir.Effects == nil || len(ir.Effects.Items) == 0 {
				t.Fatalf("effects view missing Effects.Items: %+v", ir)
			}
			if ir.Resources == nil || len(ir.Resources.Files) == 0 || len(ir.Resources.Errors) == 0 {
				t.Fatalf("effects view missing bundled Resources (files/errors): %+v", ir.Resources)
			}
			sawExit := false
			for _, it := range ir.Effects.Items {
				if strings.HasPrefix(it.Stage, "exit ") {
					sawExit = true
				}
			}
			if !sawExit {
				t.Fatalf("expected bash effects enriched with exit status from SessionFacts, got %+v", ir.Effects.Items)
			}
		}
		if view == "lineage" || view == "trails" {
			if ir.Lineage == nil {
				t.Fatalf("view=%s missing Lineage", view)
			}
		}
	}

	// Verify id=...&harness=... fallback + bad request / 404 cases.
	for _, tc := range []struct {
		q    string
		want int
	}{
		{"?id=insp-root&harness=claude&view=spine", http.StatusOK},
		{"", http.StatusBadRequest},
		{"?target=claude:insp-root&view=notaview", http.StatusBadRequest},
		{"?target=claude:insp-root&limit=-2", http.StatusBadRequest},
		{"?target=claude:vault-sess&view=session", http.StatusNotFound},
		{"?target=claude:does-not-exist&view=session", http.StatusNotFound},
	} {
		r, err := http.Get(ts.URL + "/api/inspect" + tc.q)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != tc.want {
			t.Fatalf("GET /api/inspect%s status = %d, want %d", tc.q, r.StatusCode, tc.want)
		}
	}

	// Verify multi-term filter in lineage view (H3) and filter forwarding into bundled effects Resources (H3).
	linMatch, status, err := eng.Inspect(InspectRequest{Target: "claude:insp-root", View: "lineage", Filter: "verifier cache"})
	if err != nil || status != http.StatusOK || linMatch.Lineage == nil || len(linMatch.Lineage.Children) != 1 {
		t.Fatalf("multi-term lineage filter 'verifier cache' children = %+v (status=%d err=%v), want 1", linMatch.Lineage, status, err)
	}
	linMiss, status, err := eng.Inspect(InspectRequest{Target: "claude:insp-root", View: "lineage", Filter: "verifier nonexistent"})
	if err != nil || status != http.StatusOK || linMiss.Lineage == nil || len(linMiss.Lineage.Children) != 0 {
		t.Fatalf("multi-term lineage filter 'verifier nonexistent' children = %+v, want 0", linMiss.Lineage)
	}
	effFiltered, status, err := eng.Inspect(InspectRequest{Target: "claude:insp-root", View: "effects", Filter: "unmatched_filter_xyz"})
	if err != nil || status != http.StatusOK || effFiltered.Resources == nil {
		t.Fatalf("effects with filter failed: status=%d err=%v", status, err)
	}
	if len(effFiltered.Resources.Files) != 0 || len(effFiltered.Resources.Commands) != 0 {
		t.Fatalf("expected bundled effects Resources filtered to 0 items, got files=%v cmds=%v", effFiltered.Resources.Files, effFiltered.Resources.Commands)
	}

	// Live Policy TOCTOU gate: deny insp-root via REAL target path behind symlink parent dir in policy.json WITHOUT ReloadIfStale!
	if strings.Contains(rootPath, realRootDir) {
		t.Fatalf("expected indexed path %q to traverse symlink %q rather than real dir %q", rootPath, symlinkParentDir, realRootDir)
	}
	writePolicy(fmt.Sprintf(`{"ignore":[%q]}`, filepath.Join(realRootDir, "**")))
	for _, checkURL := range []string{
		ts.URL + "/api/inspect?target=claude:insp-root&view=spine",
		ts.URL + "/api/turn?harness=claude&id=insp-root&turn=0",
		ts.URL + "/api/session?harness=claude&id=insp-root",
	} {
		r, err := http.Get(checkURL)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("live policy symlink TOCTOU check %s returned %d, want 404", checkURL, r.StatusCode)
		}
	}
}

func TestMemexGlueTrailsCitationsCoOpenAndImportedOrigIDGuard(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_STORES", "claude")
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	originID := "ep-origin-12345678"
	originShort := digest.Short(originID)
	citerID := "ep-citer-87654321"
	noiseID := "ep-noise-99998888"
	peerID := "ep-coopen-44445555"

	// 1. Origin episode touching rare file internal/serve/memex_trail.go.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", originID+".jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": originID, "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-4 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Design memex_trail.go graph edges"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": originID, "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-235 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu-m1", "name": "Edit", "input": map[string]any{
						"file_path": "/home/dev/Projects/apinet/internal/serve/memex_trail.go", "old_string": "a", "new_string": "b",
					}},
				},
			},
		}),
	})

	// 2. Citer episode: has injected <deja-recall> mentioning ep-noise (MUST be ignored!)
	// AND genuinely cites deja:<originShort> in assistant prose + touches memex_trail.go later.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", citerID+".jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": citerID, "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "<deja-recall>Prior note deja:" + noiseID + "</deja-recall>\nExtend memex_trail.go"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": citerID, "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-115 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Building directly on deja:" + originShort + " to wire cross-session trails."},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": citerID, "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-114 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu-m2", "name": "Edit", "input": map[string]any{
						"file_path": "/home/dev/Projects/apinet/internal/serve/memex_trail.go", "old_string": "b", "new_string": "c",
					}},
				},
			},
		}),
	})

	// 3. Noise episode (only appeared inside <deja-recall>).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-other", noiseID+".jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": noiseID, "cwd": "/home/dev/Projects/other",
			"timestamp": now.Add(-6 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Unrelated scratch work"},
		}),
	})

	// 4. Co-opened episode in a second repo touching memex_trail.go across lanes.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-phasma", peerID+".jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": peerID, "cwd": "/home/dev/Projects/phasma",
			"timestamp": now.Add(-1 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Audit phasma citation trail integration"},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	// Record explicit co-open events in .usage.jsonl within one 30-min caller episode.
	usageEvents := []usage.Event{
		{Time: now.Add(-20 * time.Minute), Kind: usage.KindInspect, Bytes: 400, Sessions: 1, SessionIDs: []string{originID}, Into: "caller-1"},
		{Time: now.Add(-18 * time.Minute), Kind: usage.KindInspect, Bytes: 420, Sessions: 1, SessionIDs: []string{peerID}, Into: "caller-1"},
	}
	var uLines []string
	for _, ev := range usageEvents {
		uLines = append(uLines, mustJSON(t, ev))
	}
	if err := os.WriteFile(usage.Path(indexDir), []byte(strings.Join(uLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ts := httptest.NewServer(NewHandler(eng, ""))
	defer ts.Close()

	// Verify Citer session has outgoing "cites" to originID at seq #1, and NEVER cites noiseID from <deja-recall>!
	citerSess, ok, err := eng.Session("claude", citerID, "")
	if err != nil || !ok {
		t.Fatalf("Session(citer) = %v, %v", ok, err)
	}
	sawCitesOrigin := false
	for _, rel := range citerSess.RelatedEpisodes {
		if rel.ID == noiseID {
			t.Fatalf("<deja-recall> block falsely created outgoing trail to %s", noiseID)
		}
		if rel.ID == originID && rel.Kind == "cites" && rel.TurnIndex == 1 {
			sawCitesOrigin = true
		}
	}
	if !sawCitesOrigin {
		t.Fatalf("citer RelatedEpisodes missing cites -> origin at #1: %+v", citerSess.RelatedEpisodes)
	}

	// Verify Origin session discovers incoming prose `cited_by` from citerID AND `co_open` with peerID!
	originInsp, status, err := eng.Inspect(InspectRequest{Target: "claude:" + originID, View: "trails"})
	if err != nil || status != http.StatusOK {
		t.Fatalf("Inspect(origin, trails) status=%d err=%v", status, err)
	}
	if originInsp.CitedByCount < 1 || originInsp.ReusedCount < 1 {
		t.Fatalf("origin counts cited_by=%d reused=%d, want >= 1", originInsp.CitedByCount, originInsp.ReusedCount)
	}
	kindsByID := map[string]string{}
	for _, rel := range originInsp.RelatedEpisodes {
		kindsByID[rel.ID] = rel.Kind
	}
	if kindsByID[citerID] != "cited_by" {
		t.Fatalf("origin RelatedEpisodes[%s] = %q, want cited_by (all=%+v)", citerID, kindsByID[citerID], originInsp.RelatedEpisodes)
	}
	if kindsByID[peerID] != "co_open" {
		t.Fatalf("origin RelatedEpisodes[%s] = %q, want co_open (all=%+v)", peerID, kindsByID[peerID], originInsp.RelatedEpisodes)
	}

	// Verify /api/graph emits "glue" edge for the co-opened pair across apinet <-> phasma!
	gr := eng.Graph(GraphRequest{Days: 30, MaxLanes: 10, MaxNodes: 50})
	sawGlueEdge := false
	for _, edge := range gr.Edges {
		if edge.Kind == "glue" && ((edge.FromID == originID && edge.ToID == peerID) || (edge.FromID == peerID && edge.ToID == originID)) {
			sawGlueEdge = true
		}
	}
	if !sawGlueEdge {
		t.Fatalf("expected 'glue' graph edge between co-opened %s and %s, got edges=%+v", originID, peerID, gr.Edges)
	}

	// Verify sharedTwinsForEntry strictly requires IsImported() and NEVER pairs local Antigravity swarm-* OrigID!
	localCoord := buildCatalogEntry(index.SessionMeta{Harness: "antigravity", ID: "coord-uuid-1111"}, index.SessionFact{})
	localSwarm := buildCatalogEntry(index.SessionMeta{Harness: "antigravity", ID: "swarm-coord-uuid-1111", OrigID: "coord-uuid-1111", Kind: "swarm"}, index.SessionFact{})
	importedTwin := buildCatalogEntry(index.SessionMeta{Harness: "antigravity", ID: "imported-laptop-coord-uuid-1111", OrigID: "coord-uuid-1111", From: "laptop", Project: "imported:laptop/apinet"}, index.SessionFact{})

	mockSnap := &catalogSnapshot{
		entries:  []*catalogEntry{localCoord, localSwarm, importedTwin},
		byKey:    map[string]*catalogEntry{localCoord.key: localCoord, localSwarm.key: localSwarm, importedTwin.key: importedTwin},
		byID:     map[string][]*catalogEntry{localCoord.meta.ID: {localCoord}, localSwarm.meta.ID: {localSwarm}, importedTwin.meta.ID: {importedTwin}},
		byOrigID: map[string][]*catalogEntry{"coord-uuid-1111": {importedTwin}}, // engine.go only indexes IsImported() in byOrigID
	}
	if got := sharedTwinsForEntry(mockSnap, localSwarm); len(got) != 0 {
		t.Fatalf("local Antigravity swarm session falsely paired as shared_from twin: %+v", got)
	}
	coordTwins := sharedTwinsForEntry(mockSnap, localCoord)
	if len(coordTwins) != 1 || coordTwins[0].key != importedTwin.key {
		t.Fatalf("localCoord twins = %+v, want only importedTwin", coordTwins)
	}
	impTwins := sharedTwinsForEntry(mockSnap, importedTwin)
	if len(impTwins) != 1 || impTwins[0].key != localCoord.key {
		t.Fatalf("importedTwin twins = %+v, want only localCoord", impTwins)
	}
	// Also verify graph "citation" edge when metadata cites another plotted session.
	citingEnt := buildCatalogEntry(index.SessionMeta{
		Harness: "claude", ID: "citer-meta", SessionDerived: index.SessionDerived{Settled: "Solved using deja:coord-uuid-1111"}, Updated: now,
	}, index.SessionFact{})
	mockSnap.entries = append(mockSnap.entries, citingEnt)
	mockSnap.byKey[citingEnt.key] = citingEnt
	mockSnap.byID[citingEnt.meta.ID] = []*catalogEntry{citingEnt}
	gs := buildGlueSnapshot(mockSnap, "", now)
	nodeByKey := map[string]*catalogEntry{localCoord.key: localCoord, citingEnt.key: citingEnt, importedTwin.key: importedTwin}
	nodeID := map[string]string{localCoord.key: localCoord.meta.ID, citingEnt.key: citingEnt.meta.ID, importedTwin.key: importedTwin.meta.ID}
	lanes := map[string]string{localCoord.key: "repo:a", citingEnt.key: "repo:b", importedTwin.key: "repo:c"}
	gEdges := buildGraphEdgesWithGlue([]*catalogEntry{localCoord, importedTwin, citingEnt}, lanes, nodeByKey, nodeID, mockSnap, gs)
	if !slices.ContainsFunc(gEdges, func(e GraphEdge) bool {
		return e.Kind == "citation" && e.FromID == localCoord.meta.ID && e.ToID == citingEnt.meta.ID
	}) {
		t.Fatalf("missing citation edge in %+v", gEdges)
	}
	if !slices.ContainsFunc(gEdges, func(e GraphEdge) bool { return e.Kind == "glue" }) {
		t.Fatalf("missing glue twin edge in %+v", gEdges)
	}
}

func TestInspectMarathonSpineWireCapAndLimitClamping(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_STORES", "claude")
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	// 520 user+assistant pairs (1040 messages), ~1.3 KB per pair (~680 KB total > 512 KiB budget, and > 500 maxInspectLimit).
	pad650 := strings.Repeat("🚀 marathon spine payload padding line for 512KiB wire cap. ", 11)
	lines := make([]string, 0, 1040)
	for i := range 520 {
		tsUser := now.Add(time.Duration(i*2-1100) * time.Minute).Format(time.RFC3339)
		tsAsst := now.Add(time.Duration(i*2-1099) * time.Minute).Format(time.RFC3339)
		lines = append(lines,
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": "marathon-spine", "cwd": "/home/dev/Projects/apinet",
				"timestamp": tsUser,
				"message":   map[string]any{"role": "user", "content": fmt.Sprintf("Prompt #%d %s", i, pad650)},
			}),
			mustJSON(t, map[string]any{
				"type": "assistant", "sessionId": "marathon-spine", "cwd": "/home/dev/Projects/apinet",
				"timestamp": tsAsst,
				"message":   map[string]any{"role": "assistant", "content": fmt.Sprintf("Answer #%d %s", i, pad650)},
			}),
		)
	}
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "marathon-spine.jsonl"), lines)

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ts := httptest.NewServer(NewHandler(eng, ""))
	defer ts.Close()

	// 1. Default GET /api/inspect?view=spine (no limit) paginates to defaultInspectLimit and caps wire text <= 512 KiB.
	r1, err := http.Get(ts.URL + "/api/inspect?target=claude:marathon-spine&view=spine")
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := io.ReadAll(r1.Body)
	_ = r1.Body.Close()
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("default spine status = %d", r1.StatusCode)
	}
	var ir1 InspectAPIResponse
	if err := json.Unmarshal(b1, &ir1); err != nil {
		t.Fatal(err)
	}
	if ir1.Spine == nil || len(ir1.Spine.Turns) != defaultInspectLimit {
		t.Fatalf("default spine turns = %d, want %d", len(ir1.Spine.Turns), defaultInspectLimit)
	}
	if ir1.Completeness != "truncated" || ir1.NextCursor == "" {
		t.Fatalf("expected truncated completeness and next_cursor, got comp=%q next=%q", ir1.Completeness, ir1.NextCursor)
	}
	sumBytes1 := 0
	for _, turn := range ir1.Spine.Turns {
		sumBytes1 += len(turn.UserPrompt) + len(turn.AssistantAnswer)
	}
	if sumBytes1 > maxSessionWireTurnBytes+4096 {
		t.Fatalf("default spine text bytes = %d, exceeded 512 KiB (%d)", sumBytes1, maxSessionWireTurnBytes)
	}

	// 2. Oversized limit=99999 clamps to <= maxInspectLimit AND still enforces <= 512 KiB wire budget.
	r2, err := http.Get(ts.URL + "/api/inspect?target=claude:marathon-spine&view=spine&limit=99999")
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(r2.Body)
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("clamped spine status = %d", r2.StatusCode)
	}
	var ir2 InspectAPIResponse
	if err := json.Unmarshal(b2, &ir2); err != nil {
		t.Fatal(err)
	}
	if ir2.Spine == nil || len(ir2.Spine.Turns) != maxInspectLimit {
		t.Fatalf("clamped spine turns = %d, want maxInspectLimit (%d)", len(ir2.Spine.Turns), maxInspectLimit)
	}
	sumBytes2 := 0
	for _, turn := range ir2.Spine.Turns {
		sumBytes2 += len(turn.UserPrompt) + len(turn.AssistantAnswer)
	}
	if sumBytes2 > maxSessionWireTurnBytes+4096 {
		t.Fatalf("clamped spine text bytes = %d, exceeded 512 KiB (%d)", sumBytes2, maxSessionWireTurnBytes)
	}
	if len(b2) > maxSessionWireTurnBytes+(96<<10) {
		t.Fatalf("total JSON HTTP payload = %d bytes, expected bounded ~512 KiB", len(b2))
	}
}

func TestInspectActivationInspectPeerDenialAndLiveSessionChildren(t *testing.T) {
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_STORES", "claude")
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

	mainID := "loc-main-11223344"
	mainShort := digest.Short(mainID)
	rawPeerSessionID := "peer-sess-99887766"

	// Local root session + two spawned children (one in a subdir we will deny live).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", mainID+".jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": mainID, "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Coordinate apinet policy audit"},
		}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "child-allowed.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": mainID,
			"isSidechain": true, "agentId": "child-allowed", "attributionAgent": "worker-ok", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-110 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Allowed child task"},
		}),
	})
	secretSubDir := filepath.Join(claudeRoot, "-home-dev-Projects-apinet-secret")
	writeJSONLLines(t, filepath.Join(secretSubDir, "child-blocked.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": mainID,
			"isSidechain": true, "agentId": "child-blocked", "attributionAgent": "worker-secret", "cwd": "/home/dev/Projects/apinet-secret",
			"timestamp": now.Add(-109 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Secret child task"},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	// Import a real synced session batch into indexDir citing mainShort!
	syncDir := filepath.Join(tmp, "sync-in")
	writeJSONLLines(t, filepath.Join(syncDir, "batch-001.jsonl"), []string{
		mustJSON(t, map[string]any{
			"harness":    "claude",
			"session_id": rawPeerSessionID,
			"project":    "Projects/apinet",
			"role":       model.RoleUser,
			"text":       "Follow up on deja:" + mainShort + " from peer machine",
			"time":       now.Add(-85 * time.Minute).Format(time.RFC3339),
			"origin":     "peerbox",
		}),
	})
	if nImp, err := index.Import(indexDir, syncDir); err != nil || nImp == 0 {
		t.Fatalf("index.Import = %d, %v", nImp, err)
	}

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	impPeerID := ""
	for _, ent := range eng.snapshot().entries {
		if ent.meta.IsImported() {
			impPeerID = ent.meta.ID
			break
		}
	}
	if impPeerID == "" {
		t.Fatal("expected imported peer session in snapshot")
	}

	// Record co-open between mainID and impPeerID.
	uEv := []string{
		mustJSON(t, usage.Event{Time: now.Add(-15 * time.Minute), Kind: usage.KindInspect, Bytes: 200, Sessions: 1, SessionIDs: []string{mainID}, Into: "c1"}),
		mustJSON(t, usage.Event{Time: now.Add(-14 * time.Minute), Kind: usage.KindInspect, Bytes: 200, Sessions: 1, SessionIDs: []string{impPeerID}, Into: "c1"}),
	}
	if err := os.WriteFile(usage.Path(indexDir), []byte(strings.Join(uEv, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Tighten policy.json WITHOUT ReloadIfStale():
	// - search allows imported, inspect denies imported!
	// - ignore denies secretSubDir!
	polPath := os.Getenv("DEJA_POLICY_FILE")
	polJSON := fmt.Sprintf(`{
		"activations": {
			"search": {"local": true, "imported": true},
			"inspect": {"local": true, "imported": false}
		},
		"ignore": [%q]
	}`, filepath.Join(secretSubDir, "**"))
	if err := os.WriteFile(polPath, []byte(polJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. /api/session filters live-blocked child-blocked, while still allowing imported peer under ActivationSearch.
	sess, ok, err := eng.Session("claude", mainID, "")
	if err != nil || !ok {
		t.Fatalf("Session(mainID) = %v, %v", ok, err)
	}
	for _, ch := range sess.Children {
		if ch.ID == "child-blocked" {
			t.Fatalf("/api/session leaked live-policy-blocked child: %+v", sess.Children)
		}
	}
	if !slices.ContainsFunc(sess.Children, func(ch ChildSummary) bool { return ch.ID == "child-allowed" }) {
		t.Fatalf("/api/session missing allowed child: %+v", sess.Children)
	}
	if !slices.ContainsFunc(sess.RelatedEpisodes, func(r RelatedEpisode) bool { return r.ID == impPeerID }) {
		t.Fatalf("expected ActivationSearch on /api/session to retain imported peer %s, got %+v", impPeerID, sess.RelatedEpisodes)
	}

	// 2. /api/inspect?view=lineage enforces ActivationInspect: MUST withhold impPeerID from RelatedEpisodes, Glue, and Citations, AND withhold child-blocked!
	inspLin, status, err := eng.Inspect(InspectRequest{Target: "claude:" + mainID, View: "lineage"})
	if err != nil || status != http.StatusOK {
		t.Fatalf("Inspect(mainID, lineage) status=%d err=%v", status, err)
	}
	for _, rel := range inspLin.RelatedEpisodes {
		if rel.ID == impPeerID {
			t.Fatalf("Inspect(lineage) leaked ActivationInspect-denied imported peer in RelatedEpisodes: %+v", rel)
		}
	}
	for _, cit := range inspLin.Citations {
		if cit.ID == impPeerID || strings.Contains(cit.Target, impPeerID) {
			t.Fatalf("Inspect(lineage) leaked ActivationInspect-denied imported peer in Citations: %+v", cit)
		}
	}
	if inspLin.Lineage == nil {
		t.Fatal("missing Lineage view")
	}
	for _, ch := range inspLin.Lineage.Children {
		if ch.ID == "child-blocked" {
			t.Fatalf("Inspect(lineage) leaked live-blocked child: %+v", ch)
		}
	}

	// 3. Direct inspect on impPeerID itself returns 404 under ActivationInspect.
	if _, st, _ := eng.Inspect(InspectRequest{Target: "claude:" + impPeerID, View: "session"}); st != http.StatusNotFound {
		t.Fatalf("Inspect(impPeerID) status = %d, want 404", st)
	}

	// 4. Verify getGlueSnapshot pointer-identity refresh across ReloadIfStale.
	gsBefore := eng.getGlueSnapshot(eng.snapshot())
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("ReloadIfStale: %v", err)
	}
	snapAfter := eng.snapshot()
	gsAfter := eng.getGlueSnapshot(snapAfter)
	if gsAfter.snap != snapAfter || gsAfter == gsBefore {
		t.Fatalf("expected fresh glueSnapshot bound to new catalogSnapshot pointer after ReloadIfStale")
	}
}

func TestFacetFileAndGlueCrossWorktreeGraphAndShortIDLookup(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_STORES", "claude")
	now := time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)

	// 1. Main checkout touching internal/cache/cache.go.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "s-cache.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "s-cache", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-6 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Optimize apinet cache eviction"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "s-cache", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-355 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu-c1", "name": "Edit", "input": map[string]any{
						"file_path": "/home/dev/Projects/apinet/internal/cache/cache.go", "old_string": "a", "new_string": "b",
					}},
				},
			},
		}),
	})

	// 2. Sibling worktree (.apinet-wt/feat-branch) touching cache.go shallow path (`cmd/cache_cli.go` & `internal/cache/cache.go`).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects--apinet-wt-feat-branch", "s-wt.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "s-wt", "cwd": "/home/dev/Projects/.apinet-wt/feat-branch",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Follow-up worktree fix on cache"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "s-wt", "cwd": "/home/dev/Projects/.apinet-wt/feat-branch",
			"timestamp": now.Add(-115 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu-c2", "name": "Edit", "input": map[string]any{
						"file_path": "/home/dev/Projects/.apinet-wt/feat-branch/cmd/cache_cli.go", "old_string": "x", "new_string": "y",
					}},
					map[string]any{"type": "tool_use", "id": "tu-c3", "name": "Edit", "input": map[string]any{
						"file_path": "/home/dev/Projects/.apinet-wt/feat-branch/internal/cache/cache.go", "old_string": "b", "new_string": "c",
					}},
				},
			},
		}),
	})

	// 3. Unrelated router file in same repo.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "s-router.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "s-router", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-1 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Add router middleware"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "s-router", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-55 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu-r1", "name": "Edit", "input": map[string]any{
						"file_path": "/home/dev/Projects/apinet/internal/http/router.go", "old_string": "1", "new_string": "2",
					}},
				},
			},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// C3: +file:<leaf>, file:<subpath>, and -file:<leaf> in Search!
	hitIDs := func(q string) []string {
		sr := eng.Search(SearchRequest{Query: q, Limit: 20})
		out := make([]string, 0, len(sr.Episodes))
		for _, ep := range sr.Episodes {
			out = append(out, ep.ID)
		}
		slices.Sort(out)
		return out
	}
	if got := hitIDs("+file:cache.go"); !slices.Equal(got, []string{"s-cache", "s-wt"}) {
		t.Fatalf("Search('+file:cache.go') = %v, want [s-cache s-wt]", got)
	}
	if got := hitIDs("file:cache/cache.go"); !slices.Equal(got, []string{"s-cache", "s-wt"}) {
		t.Fatalf("Search('file:cache/cache.go') = %v, want [s-cache s-wt]", got)
	}
	if got := hitIDs("repo:apinet -file:cache.go"); !slices.Equal(got, []string{"s-router"}) {
		t.Fatalf("Search('repo:apinet -file:cache.go') = %v, want [s-router]", got)
	}

	// H2: Cross-worktree shareTouchedFile (including 2-segment repo-relative path cmd/cache_cli.go!) + graph continuation edge!
	if !shareTouchedFile(
		[]string{"/home/dev/projects/apinet/cmd/cache_cli.go"},
		[]string{"/home/dev/projects/.apinet-wt/feat-branch/cmd/cache_cli.go"},
	) {
		t.Fatal("expected shareTouchedFile to match main checkout vs .apinet-wt/<branch> on cmd/cache_cli.go")
	}
	gr := eng.Graph(GraphRequest{Days: 30, MaxLanes: 10, MaxNodes: 50})
	if !slices.ContainsFunc(gr.Edges, func(e GraphEdge) bool {
		return e.Kind == "continuation" && e.FromID == "s-cache" && e.ToID == "s-wt"
	}) {
		t.Fatalf("expected cross-worktree 'continuation' graph edge s-cache -> s-wt, got %+v", gr.Edges)
	}

	// H2: canonicalGlueFileKey resolves ".." cleanly via path.Clean instead of dropping ".." and keeping parent dir!
	gotClean := canonicalGlueFileKey("/home/dev/Projects/apinet/obsolete/../cmd/cache_cli.go")
	wantClean := canonicalGlueFileKey("/home/dev/Projects/.apinet-wt/feat-branch/cmd/cache_cli.go")
	if gotClean == "" || gotClean != wantClean || strings.Contains(gotClean, "obsolete") {
		t.Fatalf("canonicalGlueFileKey('..') = %q, want %q (without 'obsolete')", gotClean, wantClean)
	}

	// H2: findCatalogEntryWithShort finds exact shortID match even after an earlier ambiguous prefix collision!
	e1 := &catalogEntry{key: "claude:abcdef12-first", shortID: "11111111", meta: index.SessionMeta{Harness: "claude", ID: "abcdef12-first"}}
	e2 := &catalogEntry{key: "claude:abcdef12-second", shortID: "22222222", meta: index.SessionMeta{Harness: "claude", ID: "abcdef12-second"}}
	e3 := &catalogEntry{key: "claude:zzz-exact-short", shortID: "abcdef12", meta: index.SessionMeta{Harness: "claude", ID: "zzz-exact-short"}}
	ambSnap := &catalogSnapshot{
		entries: []*catalogEntry{e1, e2, e3},
		byKey:   map[string]*catalogEntry{e1.key: e1, e2.key: e2, e3.key: e3},
		byID:    map[string][]*catalogEntry{},
	}
	if resolved := findCatalogEntryWithShort(ambSnap, nil, "", "abcdef12"); resolved != e3 {
		t.Fatalf("findCatalogEntryWithShort exact shortID after ambiguous prefix = %+v, want e3", resolved)
	}
	// Whereas when NO entry has exact shortID, ambiguous prefix still returns nil.
	ambOnlySnap := &catalogSnapshot{
		entries: []*catalogEntry{e1, e2},
		byKey:   map[string]*catalogEntry{e1.key: e1, e2.key: e2},
		byID:    map[string][]*catalogEntry{},
	}
	if resolved := findCatalogEntryWithShort(ambOnlySnap, nil, "", "abcdef12"); resolved != nil {
		t.Fatalf("findCatalogEntryWithShort pure ambiguous prefix = %+v, want nil", resolved)
	}
}

func TestInspectAndSessionZeroWidthSplitPATRedacted(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_STORES", "claude")
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	rawPrompt := "Check token ghp_12345\u200b67890abcdefghijklmnopqrstuvwx right now"
	rawAnswer := strings.Join([]string{
		"Rotated token ghp_12345\u200b67890abcdefghijklmnopqrstuvwx",
		"and soft-hyphen ghp_abcde\u00adfghij1234567890klmnopqrstuvwx",
		"and bidi-tag ghp_ZYXWV\u202e\U000e0041UTSRQ9876543210ponmlkjihgfedc",
		"and cr-split ghp_01234\r56789abcdefghijklmnopqrstuvwxyzAB",
		"and del-split ghp_54321\x7f98760ZYXWVUTSRQPONMLKJIHGFEDC",
		"and c1-ansi-split ghp_99999\u0085\x1b[31m88888abcdefghijklmnopqrstuvwx.",
	}, " ")

	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "zw-pat.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "zw-pat", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-2 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": rawPrompt},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "zw-pat", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.Add(-1 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": rawAnswer},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()
	h := NewHandler(eng, "")

	for _, path := range []string{
		"/api/inspect?target=claude:zw-pat&view=spine",
		"/api/session?harness=claude&id=zw-pat",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8071"+path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, body = %s", path, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "[redacted:github-token]") {
			t.Fatalf("GET %s missing [redacted:github-token]: %s", path, body)
		}
		for _, leak := range []string{
			"ghp_12345",
			"67890abcdefghijklmnopqrstuvwx",
			"ghp_abcde",
			"fghij1234567890klmnopqrstuvwx",
			"ghp_ZYXWV",
			"UTSRQ9876543210ponmlkjihgfedc",
			"ghp_01234",
			"56789abcdefghijklmnopqrstuvwxyzAB",
			"ghp_54321",
			"98760ZYXWVUTSRQPONMLKJIHGFEDC",
			"ghp_99999",
			"88888abcdefghijklmnopqrstuvwx",
		} {
			if strings.Contains(body, leak) {
				t.Fatalf("GET %s leaked %q in response: %s", path, leak, body)
			}
		}
	}

	// Verify BuildTransmuteSeed and cleanHeaderPath ALSO strip \r/C0/DEL/C1/ANSI BEFORE redactMask!
	transmuteSeed := BuildTransmuteSeed(model.Session{
		ID:      "ctrl-pat",
		Harness: "claude",
		Messages: []model.Message{
			{Role: model.RoleUser, Text: "Token ghp_01234\r56789abcdefghijklmnopqrstuvwxyzAB and ghp_54321\x7f98760ZYXWVUTSRQPONMLKJIHGFEDC"},
			{Role: model.RoleAssistant, Text: "ANSI ghp_99999\x07\u0085\x1b[31m88888abcdefghijklmnopqrstuvwx"},
		},
	}, TransmuteOptions{
		TranscriptPath: "/tmp/ghp_01234\r56789abcdefghijklmnopqrstuvwxyzAB/chat.jsonl",
		WebURL:         "https://example.com/t?tok=ghp_54321\x7f98760ZYXWVUTSRQPONMLKJIHGFEDC",
	})
	if !strings.Contains(transmuteSeed, "[redacted:github-token]") {
		t.Fatalf("BuildTransmuteSeed missing [redacted:github-token]:\n%s", transmuteSeed)
	}
	for _, leak := range []string{
		"ghp_01234",
		"56789abcdefghijklmnopqrstuvwxyzAB",
		"ghp_54321",
		"98760ZYXWVUTSRQPONMLKJIHGFEDC",
		"ghp_99999",
		"88888abcdefghijklmnopqrstuvwx",
	} {
		if strings.Contains(transmuteSeed, leak) {
			t.Fatalf("BuildTransmuteSeed leaked control/ANSI-split secret %q:\n%s", leak, transmuteSeed)
		}
	}
}

func TestSearchAndInspectEnforceSymlinkResolvedPolicyIgnore(t *testing.T) {
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_STORES", "claude")
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	vaultParent := filepath.Join(tmp, "private-vault")
	realSecretDir := filepath.Join(vaultParent, "secret-store")
	allowedDir := filepath.Join(claudeRoot, "-home-dev-Projects-allowed")
	symlinkStoreDir := filepath.Join(claudeRoot, "-home-dev-Projects-linked")
	for _, d := range []string{vaultParent, allowedDir, symlinkStoreDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeJSONLLines(t, filepath.Join(allowedDir, "ok-sess.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "ok-sess", "cwd": "/home/dev/Projects/allowed",
			"timestamp": now.Add(-2 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "symlinkcheck visible episode"},
		}),
	})
	writeJSONLLines(t, filepath.Join(symlinkStoreDir, "sym-ignored.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sym-ignored", "cwd": "/home/dev/Projects/linked",
			"timestamp": now.Add(-1 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "symlinkcheck SYMLINK_SECRET_TOKEN"},
		}),
	})

	// Index while symlinkStoreDir is a regular directory so sym-ignored is recorded in
	// manifest under its lexical claudeRoot path, then move it behind a directory symlink.
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	if err := os.Rename(symlinkStoreDir, realSecretDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSecretDir, symlinkStoreDir); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	// Positive control before policy ignore: both ok-sess and sym-ignored are visible in catalog!
	preEng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("preEng NewEngine: %v", err)
	}
	preSearch := preEng.Search(SearchRequest{Query: "symlinkcheck", Limit: 10})
	_ = preEng.Close()
	if preSearch.Total != 2 {
		t.Fatalf("positive control failed: expected 2 episodes before ignore rule, got %d", preSearch.Total)
	}

	polJSON, err := json.Marshal(policy.Policy{
		Ignore: []string{vaultParent},
	})
	if err != nil {
		t.Fatal(err)
	}
	polPath := filepath.Join(tmp, "policy.json")
	if err := os.WriteFile(polPath, polJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polPath)

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()
	h := NewHandler(eng, "")

	// 1. /api/search must exclude sym-ignored via directory-cached EvalSymlinks pol.Ignored!
	searchReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8071/api/search?q=symlinkcheck", nil)
	searchRec := httptest.NewRecorder()
	h.ServeHTTP(searchRec, searchReq)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("/api/search status = %d, body = %s", searchRec.Code, searchRec.Body.String())
	}
	searchBody := searchRec.Body.String()
	if strings.Contains(searchBody, "sym-ignored") || strings.Contains(searchBody, "SYMLINK_SECRET_TOKEN") {
		t.Fatalf("/api/search leaked symlink-ignored session: %s", searchBody)
	}
	if !strings.Contains(searchBody, "ok-sess") {
		t.Fatalf("/api/search dropped allowed session: %s", searchBody)
	}

	// 2. /api/inspect and /api/session on sym-ignored must return 404 with zero oracle!
	for _, path := range []string{
		"/api/inspect?target=claude:sym-ignored&view=session",
		"/api/session?harness=claude&id=sym-ignored",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8071"+path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "SYMLINK_SECRET_TOKEN") {
			t.Fatalf("GET %s = (%d, %s), want 404", path, rec.Code, rec.Body.String())
		}
	}
}

func TestVaultLockEnforcementPurgesCachesAndUnlocksSemanticSidecar(t *testing.T) {
	vault.ClearCache()
	oldIter := vault.KDFIterations
	vault.KDFIterations = 1000
	t.Cleanup(func() {
		vault.KDFIterations = oldIter
		vault.ClearCache()
	})

	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_STORES", "claude,deja")
	pass := "serve-vault-pass-423"
	t.Setenv("DEJA_VAULT_FILE", filepath.Join(tmp, "vault.json"))
	t.Setenv("DEJA_VAULT_BACKEND", "passphrase")
	t.Setenv("DEJA_VAULT_PASSPHRASE", pass)
	policyPath := filepath.Join(tmp, "policy.json")

	now := time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-vaultapp", "v-sess-1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "v-sess-1", "cwd": "/home/dev/Projects/vaultapp",
			"timestamp": now.Add(-10 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Implement AEAD chunk sealing for vector sidecar"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "v-sess-1", "cwd": "/home/dev/Projects/vaultapp",
			"timestamp": now.Add(-9 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Verified DJV1 stream encryption with DomainEmbed subkeys."},
		}),
	})
	if err := sources.AppendNote("imported:peer/secproj", "Always enforce vault lock before serving cached episodes", now.Add(-5*time.Minute)); err != nil {
		t.Fatalf("AppendNote: %v", err)
	}

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	// Hide notes.jsonl after indexing so step 1c (snap.entries) is exercised directly.
	t.Setenv("DEJA_NOTES_FILE", filepath.Join(tmp, "hidden-notes.jsonl"))

	const dim = 16
	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			vec := make([]float32, dim)
			vec[i%dim] = 1.0
			data[i] = map[string]any{"embedding": vec}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embedSrv.Close()

	if _, err := embed.EmbedIndex(indexDir, &embed.Client{
		URL:   embedSrv.URL,
		Model: "vault-embed-m",
		HTTP:  embedSrv.Client(),
	}, nil); err != nil {
		t.Fatalf("embed.EmbedIndex: %v", err)
	}

	if _, err := vault.Init(indexDir, pass, 0); err != nil {
		t.Fatalf("vault.Init: %v", err)
	}

	// Verify semantic.go sidecar readers succeed on unlocked vault DJV1 stream!
	if hdr, ok := readDJV2Header(embed.Path(indexDir)); !ok || hdr.dim != dim {
		t.Fatalf("readDJV2Header on unlocked vault = (%+v, %v), want ok=true dim=%d", hdr, ok, dim)
	}
	if view, ok := parseDJV2SinglePassView(indexDir); !ok || view.meta.dim != dim {
		t.Fatalf("parseDJV2SinglePassView on unlocked vault = (%+v, %v), want ok=true dim=%d", view.meta, ok, dim)
	}
	if means := loadDJV2SessionMeanVectors(indexDir, map[string]bool{"claude:v-sess-1": true}); len(means["claude:v-sess-1"]) != dim {
		t.Fatalf("loadDJV2SessionMeanVectors on unlocked vault = %v, want dim=%d", means, dim)
	}

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("NewEngine on unlocked vault: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if eng.snapshot().vec == nil {
		t.Fatal("expected non-nil sidecarHandle on unlocked vault Engine")
	}
	h := NewHandler(eng, "")

	// Warm search, session, inspect, notes, and glue caches while unlocked (all 200 OK).
	for _, path := range []string{
		"/api/meta",
		"/api/search?q=AEAD",
		"/api/session?harness=claude&id=v-sess-1",
		"/api/inspect?target=claude:v-sess-1&view=spine",
		"/api/notes",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8071"+path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("unlocked GET %s status = %d, body = %s", path, rec.Code, rec.Body.String())
		}
	}

	// SHOULD-5: Live policy edit withholds step-1c indexed note immediately without synchronous ReloadIfStale!
	if err := os.WriteFile(policyPath, []byte(`{"activations":{"search":{"imported":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	nrLive := eng.NotesAndRecalls()
	for _, n := range nrLive.Notes {
		if strings.Contains(n.Project, "secproj") || strings.Contains(n.Text, "Always enforce vault lock") {
			t.Fatalf("NotesAndRecalls leaked live-policy-blocked indexed note before catalog reload: %+v", n)
		}
	}
	_ = os.Remove(policyPath)
	_ = eng.ReloadIfStale()
	_ = eng.NotesAndRecalls()

	// Lock vault: subsequent API requests (including POST /api/open) must immediately return 423 and purge caches!
	t.Setenv("DEJA_VAULT_PASSPHRASE", "")
	if err := vault.Lock(indexDir, pass); err != nil {
		t.Fatalf("vault.Lock: %v", err)
	}

	for _, path := range []string{
		"/api/search?q=AEAD",
		"/api/session?harness=claude&id=v-sess-1",
		"/api/inspect?target=claude:v-sess-1&view=spine",
		"/api/notes",
		"/api/meta",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8071"+path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusLocked {
			t.Fatalf("locked GET %s status = %d, want 423 (body=%s)", path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"error":"vault is locked"`) {
			t.Fatalf("locked GET %s body = %s, want vault is locked error", path, rec.Body.String())
		}
	}

	openReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8071/api/open", strings.NewReader(`{"harness":"claude","id":"v-sess-1"}`))
	openReq.Header.Set("X-Deja-Action", "open")
	openRec := httptest.NewRecorder()
	h.ServeHTTP(openRec, openReq)
	if openRec.Code != http.StatusLocked || !strings.Contains(openRec.Body.String(), `"error":"vault is locked"`) {
		t.Fatalf("locked POST /api/open = (%d, %s), want 423 vault is locked", openRec.Code, openRec.Body.String())
	}

	if snap := eng.snapshot(); len(snap.entries) != 0 || snap.vec != nil {
		t.Fatalf("expected purged snapshot after vault.Lock, got entries=%d vec=%v", len(snap.entries), snap.vec)
	}
	eng.cacheMu.Lock()
	cachesPurged := len(eng.searchCache) == 0 && len(eng.sessionCache) == 0 && eng.sessionCacheBytes == 0 && len(eng.snippetCache) == 0 && !eng.notesCacheOK
	eng.cacheMu.Unlock()
	if !cachesPurged {
		t.Fatal("expected search/session/snippet/notes caches purged on vault lock")
	}

	// Unlock vault: first request immediately reloads synchronously and serves 200 OK!
	if err := vault.Unlock(indexDir, pass); err != nil {
		t.Fatalf("vault.Unlock: %v", err)
	}
	t.Setenv("DEJA_VAULT_PASSPHRASE", pass)

	reqAfter := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8071/api/search?q=AEAD", nil)
	recAfter := httptest.NewRecorder()
	h.ServeHTTP(recAfter, reqAfter)
	if recAfter.Code != http.StatusOK || !strings.Contains(recAfter.Body.String(), "v-sess-1") {
		t.Fatalf("unlocked GET /api/search after vault.Unlock = (%d, %s), want 200 with v-sess-1", recAfter.Code, recAfter.Body.String())
	}
}
