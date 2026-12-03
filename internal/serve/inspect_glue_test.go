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
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/usage"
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

	// Error status checks on /api/turn.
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
	} {
		r, err := http.Get(ts.URL + "/api/turn" + tc.query)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != tc.wantStatus {
			t.Fatalf("GET /api/turn%s status = %d, want %d", tc.query, r.StatusCode, tc.wantStatus)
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
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	agRoot := filepath.Join(tmp, "antigravity")
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", agRoot)
	t.Setenv("DEJA_STORES", "claude,antigravity")
	now := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

	rootPath := filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "insp-root.jsonl")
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
			"type": "user", "sessionId": "insp-child", "parentUuid": "insp-root",
			"isSidechain": true, "agentId": "verifier", "cwd": "/home/dev/Projects/apinet",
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
		for _, forbidden := range []string{rootPath, claudeRoot, "sk-secret-token-123456", "\u202e"} {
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

	// Live Policy TOCTOU gate: deny insp-root via symlink parent dir in policy.json WITHOUT ReloadIfStale!
	writePolicy(fmt.Sprintf(`{"ignore":[%q]}`, rootPath))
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
			t.Fatalf("live policy TOCTOU check %s returned %d, want 404", checkURL, r.StatusCode)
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
		Harness: "claude", ID: "citer-meta", Settled: "Solved using deja:coord-uuid-1111", Updated: now,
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
