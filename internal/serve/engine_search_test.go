package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

func hermeticServeEnv(t *testing.T) (tmp, indexDir, claudeRoot string) {
	t.Helper()
	tmp = t.TempDir()
	home := filepath.Join(tmp, "home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	t.Setenv("HERMES_HOME", "")
	t.Setenv("COPILOT_HOME", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	t.Setenv("CLINE_DIR", "")
	t.Setenv("CLINE_DATA_DIR", "")
	t.Setenv("CLINE_SESSION_DATA_DIR", "")
	t.Setenv("DEJA_CLINE_ROOT", "")
	t.Setenv("DEJA_REASONIX_ROOT", "")
	t.Setenv("DEJA_MUSE_ROOTS", "")
	t.Setenv("DEJA_JUNIE_ROOT", "")
	t.Setenv("DEJA_JETBRAINS_ROOT", "")
	t.Setenv("DEJA_WINDSURF_ROOT", "")
	t.Setenv("DEJA_GOOSE_ROOT", filepath.Join(tmp, "goose"))
	t.Setenv("DEJA_CODEX_ROOT", filepath.Join(tmp, "codex"))
	t.Setenv("DEJA_XCODE_CODEX_ROOT", filepath.Join(tmp, "xcode-codex"))
	t.Setenv("DEJA_TRAE_ROOT", filepath.Join(tmp, "trae"))
	t.Setenv("DEJA_OPENCODE_DB", filepath.Join(tmp, "opencode.db"))
	t.Setenv("DEJA_NOTES_FILE", filepath.Join(tmp, "notes.jsonl"))
	t.Setenv("DEJA_POLICY_FILE", filepath.Join(tmp, "policy.json"))
	t.Setenv("DEJA_AUTORECALL_LOCAL_ONLY", "")
	t.Setenv("DEJA_MANUAL_INDEX", "")

	claudeRoot = filepath.Join(tmp, "claude")
	indexDir = filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_CLAUDE_ROOT", claudeRoot)
	t.Setenv("DEJA_INDEX_DIR", indexDir)
	return tmp, indexDir, claudeRoot
}

func writeJSONLLines(t *testing.T, p string, lines []string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUTF16HighlightsUnicodeAndEmoji(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		terms   []string
		phrases []string
		wantSub []string
	}{
		{
			name:    "ascii case-insensitive",
			text:    "Fix APINET relay streaming in apinet gateway",
			terms:   []string{"apinet"},
			wantSub: []string{"APINET", "apinet"},
		},
		{
			name:    "cyrillic yo folding",
			text:    "Привет! Ещё раз проверим еще один кейс",
			terms:   []string{"еще"},
			wantSub: []string{"Ещё", "еще"},
		},
		{
			name:    "astral emoji shifts utf16 code units by 2",
			text:    "🚀🔥 Check apinet status on 日本語サーバ apinet",
			terms:   []string{"apinet"},
			wantSub: []string{"apinet", "apinet"},
		},
		{
			name:    "overlapping phrase and term merge cleanly",
			text:    "Check streaming bug fix",
			terms:   []string{"streaming", "bug"},
			phrases: []string{"streaming bug"},
			wantSub: []string{"streaming bug"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spans := utf16Highlights(tc.text, tc.terms, tc.phrases)
			if len(spans) != len(tc.wantSub) {
				t.Fatalf("spans = %v (len %d), want %d", spans, len(spans), len(tc.wantSub))
			}
			encoded := utf16.Encode([]rune(tc.text))
			for i, sp := range spans {
				if sp[0] < 0 || sp[1] > len(encoded) || sp[0] >= sp[1] {
					t.Fatalf("invalid UTF-16 span %v for len %d", sp, len(encoded))
				}
				sliced := string(utf16.Decode(encoded[sp[0]:sp[1]]))
				if sliced != tc.wantSub[i] {
					t.Errorf("span[%d] = %q, want %q", i, sliced, tc.wantSub[i])
				}
			}
		})
	}
}

func TestActionAuthorityRankingOutranksPassiveToolEchoes(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	// Session A (older, 20 days ago): genuinely edited Projects/apinet/main.go and ran ssh apinet.
	sessAPath := filepath.Join(claudeRoot, "-home-huuh-Projects-apinet", "sess-action.jsonl")
	writeJSONLLines(t, sessAPath, []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-action", "cwd": "/home/huuh/Projects/apinet",
			"timestamp": now.AddDate(0, 0, -20).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Fix the streaming quota bug in apinet main.go"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-action", "cwd": "/home/huuh/Projects/apinet",
			"timestamp": now.AddDate(0, 0, -20).Add(time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu1", "name": "Edit", "input": map[string]any{
						"file_path": "/home/huuh/Projects/apinet/main.go", "old_string": "a > b", "new_string": "a >= b",
					}},
					map[string]any{"type": "tool_use", "id": "tu2", "name": "Bash", "input": map[string]any{
						"command": "ssh apinet systemctl restart new-api",
					}},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-action", "cwd": "/home/huuh/Projects/apinet",
			"timestamp": now.AddDate(0, 0, -20).Add(2 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Patched main.go and restarted apinet cleanly."},
		}),
	})

	// Session B (brand new, 1 hour ago): mentions "apinet" 12 times in noisy tool_result watchlist JSON.
	watchlist := strings.Repeat(`{"service":"apinet","status":"ok","target":"apinet.cloud"} `, 12)
	sessBPath := filepath.Join(claudeRoot, "-tmp-ai", "sess-echo.jsonl")
	writeJSONLLines(t, sessBPath, []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-echo", "cwd": "/tmp/ai",
			"timestamp": now.Add(-time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Check my daily watchlist status"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-echo", "cwd": "/tmp/ai",
			"timestamp": now.Add(-59 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu3", "name": "Bash", "input": map[string]any{"command": "cat /tmp/watchlist.json"}},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-echo", "cwd": "/tmp/ai",
			"timestamp": now.Add(-58 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "tu3", "content": watchlist},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-echo", "cwd": "/tmp/ai",
			"timestamp": now.Add(-57 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "All services in the watchlist look green."},
		}),
	})

	// Session C: spawned subagent under sess-action (real Claude Code subagents/ layout).
	sessCPath := filepath.Join(claudeRoot, "-home-huuh-Projects-apinet", "sess-action", "subagents", "agent-logs1.jsonl")
	writeJSONLLines(t, sessCPath, []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-action", "agentId": "logs1", "isSidechain": true,
			"cwd":       "/home/huuh/Projects/apinet",
			"timestamp": now.AddDate(0, 0, -20).Add(30 * time.Second).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Subagent: check apinet nginx journalctl diagnostics"},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	// Record manifest mtime to assert ReadOnly mode never mutates it.
	fiBefore, err := os.Stat(filepath.Join(indexDir, "manifest.gob"))
	if err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{
		IndexDir: indexDir,
		ReadOnly: true,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if eng.SessionCount() < 2 {
		t.Fatalf("SessionCount = %d", eng.SessionCount())
	}

	resp := eng.Search(SearchRequest{Query: "apinet"})
	if len(resp.Episodes) < 2 {
		t.Fatalf("expected >= 2 episodes, got %d (%#v)", len(resp.Episodes), resp.Episodes)
	}
	if resp.Episodes[0].ID != "sess-action" {
		t.Fatalf("top episode = %q (score=%.1f reasons=%v), want sess-action above passive tool echo %q (score=%.1f)",
			resp.Episodes[0].ID, resp.Episodes[0].Score, resp.Episodes[0].ScoreReasons,
			resp.Episodes[1].ID, resp.Episodes[1].Score)
	}
	if !slices.Contains(resp.Episodes[0].ScoreReasons, "file") || !slices.Contains(resp.Episodes[0].ScoreReasons, "cmd") {
		t.Fatalf("sess-action score_reasons = %v, want file & cmd", resp.Episodes[0].ScoreReasons)
	}
	if resp.Episodes[0].Score <= resp.Episodes[1].Score*3 {
		t.Fatalf("action score %.1f should decisively outrank echo score %.1f", resp.Episodes[0].Score, resp.Episodes[1].Score)
	}
	if resp.Episodes[1].ToolMatchCount == 0 {
		t.Errorf("passive echo session should report ToolMatchCount > 0, got 0")
	}
	if len(resp.Episodes[0].Snippets) == 0 || len(resp.Episodes[0].TurnHits) == 0 {
		t.Errorf("expected snippets & turn_hits on top result: snippets=%d turn_hits=%d", len(resp.Episodes[0].Snippets), len(resp.Episodes[0].TurnHits))
	}
	if !slices.Contains(resp.Episodes[0].Facets, "host:apinet") || !slices.Contains(resp.Episodes[0].Facets, "repo:apinet") {
		t.Errorf("expected host:apinet & repo:apinet facets, got %v", resp.Episodes[0].Facets)
	}

	// Second query hits search cache & verifies facet filter narrowing.
	filtered := eng.Search(SearchRequest{Query: "apinet host:apinet -harness:codex", Sort: "date"})
	if filtered.Total != 1 || filtered.Episodes[0].ID != "sess-action" {
		t.Fatalf("filtered = %d (%#v)", filtered.Total, filtered.Episodes)
	}
	if filtered.Sort != "date" {
		t.Fatalf("Sort = %q, want date", filtered.Sort)
	}

	// Verify include_spawned reveals subagent shard.
	withSpawned := eng.Search(SearchRequest{Query: "apinet", IncludeSpawned: true})
	if withSpawned.Total < resp.Total {
		t.Fatalf("withSpawned.Total = %d < %d", withSpawned.Total, resp.Total)
	}
	// Verify substantive collapsed subagent match propagates bounded boost to parent.
	subOnly := eng.Search(SearchRequest{Query: "journalctl"})
	if subOnly.Total != 1 || subOnly.Episodes[0].ID != "sess-action" || !slices.Contains(subOnly.Episodes[0].ScoreReasons, "swarm") {
		t.Fatalf("subagent parent propagation = total:%d eps:%#v", subOnly.Total, subOnly.Episodes)
	}
	// Also verify parent-already-matched branch got "swarm" reason on q=apinet.
	if !slices.Contains(resp.Episodes[0].ScoreReasons, "swarm") || resp.Episodes[0].ChildCount != 1 {
		t.Fatalf("expected sess-action child_count=1 and swarm boost on q=apinet, got child_count=%d reasons=%v", resp.Episodes[0].ChildCount, resp.Episodes[0].ScoreReasons)
	}

	// Verify /api/session returns full turns + matched_turns + highlights.
	sessResp, ok, err := eng.Session("claude", "sess-action", "apinet")
	if err != nil || !ok {
		t.Fatalf("Session = (%v, %v)", ok, err)
	}
	if len(sessResp.MatchedTurns) == 0 || len(sessResp.Messages) == 0 {
		t.Fatalf("expected matched turns and messages: matched=%v msgs=%d", sessResp.MatchedTurns, len(sessResp.Messages))
	}
	// Verify /api/session on child returns Parent summary too!
	if len(resp.Episodes[0].Children) > 0 {
		childID := resp.Episodes[0].Children[0].ID
		childSess, okChild, errChild := eng.Session("claude", childID, "journalctl")
		if errChild != nil || !okChild || childSess.Parent == nil || childSess.Parent.ID != "sess-action" {
			t.Fatalf("child Session parent = (%v, %v, %#v)", okChild, errChild, childSess.Parent)
		}
	}
	// Fallback lookup without harness & missing without harness.
	if _, okNoHarness, err := eng.Session("", "sess-action", ""); err != nil || !okNoHarness {
		t.Fatalf("Session without harness = (%v, %v)", okNoHarness, err)
	}
	if _, okMissNoHarness, err := eng.Session("", "no-such-id", ""); err != nil || okMissNoHarness {
		t.Fatalf("missing without harness = (%v, %v)", okMissNoHarness, err)
	}
	if _, okMissing, missErr := eng.Session("claude", "nonexistent", ""); missErr != nil || okMissing {
		t.Fatalf("missing session = (%v, %v), want (false, nil)", okMissing, missErr)
	}

	// Empty query browsing, limit clamping, offset pagination, since: filter, kind:spawned.
	browse := eng.Search(SearchRequest{Query: "", Limit: 500, Offset: 0})
	if browse.Total < 2 || len(browse.Episodes) < 2 {
		t.Fatalf("browse = %d", browse.Total)
	}
	paged := eng.Search(SearchRequest{Query: "", Limit: 1, Offset: 1})
	if len(paged.Episodes) != 1 {
		t.Fatalf("paged len = %d, want 1", len(paged.Episodes))
	}
	recentOnly := eng.Search(SearchRequest{Query: "apinet since:5d"})
	if recentOnly.Total != 1 || recentOnly.Episodes[0].ID != "sess-echo" {
		t.Fatalf("since:5d = %d (%#v)", recentOnly.Total, recentOnly.Episodes)
	}
	spawnedOnly := eng.Search(SearchRequest{Query: "kind:spawned"})
	if !spawnedOnly.IncludeSpawned || spawnedOnly.Total != 1 {
		t.Fatalf("kind:spawned = (inc=%v total=%d)", spawnedOnly.IncludeSpawned, spawnedOnly.Total)
	}

	// Assert manifest untouched in ReadOnly mode.
	fiAfter, err := os.Stat(filepath.Join(indexDir, "manifest.gob"))
	if err != nil {
		t.Fatal(err)
	}
	if !fiBefore.ModTime().Equal(fiAfter.ModTime()) || fiBefore.Size() != fiAfter.Size() {
		t.Fatal("ReadOnly engine mutated manifest.gob")
	}
}

func TestPolicyFilteringRedactionAndHotReload(t *testing.T) {
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	fakeKey := "sk-proj-" + strings.Repeat("b", 32)
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-huuh-Projects-secretapp", "sec1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sec1", "cwd": "/home/huuh/Projects/secretapp",
			"timestamp": now.Add(-time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Rotate key " + fakeKey + " in production"},
		}),
	})
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{
		IndexDir: indexDir,
		ReadOnly: true,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Secret must be masked across search and session endpoints.
	sr := eng.Search(SearchRequest{Query: "Rotate"})
	if sr.Total != 1 {
		t.Fatalf("Total = %d, want 1", sr.Total)
	}
	if strings.Contains(sr.Episodes[0].Title, fakeKey) {
		t.Fatalf("search title leaked secret: %q", sr.Episodes[0].Title)
	}
	// Unredacted secret query must NOT act as a match oracle in Session().
	secretProbe, okSecret, err := eng.Session("claude", "sec1", fakeKey)
	if err != nil || !okSecret {
		t.Fatalf("Session secret probe = (%v, %v)", okSecret, err)
	}
	if len(secretProbe.MatchedTurns) != 0 {
		t.Fatalf("raw secret matched turns (privacy oracle!): %v", secretProbe.MatchedTurns)
	}
	for _, m := range secretProbe.Messages {
		if m.IsMatch || strings.Contains(m.Text, fakeKey) {
			t.Fatalf("session message leaked secret or matched raw secret: isMatch=%v", m.IsMatch)
		}
	}

	// Tighten policy to deny local sessions under search activation and reload!
	policyPath := filepath.Join(tmp, "policy.json")
	if err := os.WriteFile(policyPath, []byte(`{"activations":{"search":{"local":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("ReloadIfStale: %v", err)
	}
	meta := eng.Meta()
	if meta.TotalSessions != 0 || meta.PolicyWithheld != 1 {
		t.Fatalf("meta after policy deny = total:%d withheld:%d", meta.TotalSessions, meta.PolicyWithheld)
	}
	if _, ok, _ := eng.Session("claude", "sec1", ""); ok {
		t.Fatal("withheld session must not be served by Session()")
	}

	// Missing index directory degrades cleanly to empty catalog.
	emptyEng, err := NewEngine(Config{IndexDir: filepath.Join(tmp, "does-not-exist"), ReadOnly: true})
	if err != nil {
		t.Fatalf("NewEngine missing dir: %v", err)
	}
	if emptyEng.SessionCount() != 0 {
		t.Fatalf("emptyEng.SessionCount = %d", emptyEng.SessionCount())
	}

	// Hot-reload when a new session is indexed into the store clears caches cleanly.
	t.Setenv("DEJA_POLICY_FILE", filepath.Join(tmp, "missing-policy.json"))
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("ReloadIfStale restore policy: %v", err)
	}
	_ = eng.Search(SearchRequest{Query: "Rotate"})
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-huuh-Projects-secretapp", "sec2.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sec2", "cwd": "/home/huuh/Projects/secretapp",
			"timestamp": now.Add(-10 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Fresh session added after initial engine load"},
		}),
	})
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("ReloadIfStale after index update: %v", err)
	}
	if eng.SessionCount() != 2 {
		t.Fatalf("SessionCount after hot reload = %d, want 2", eng.SessionCount())
	}
}

func TestCacheEvictionPreservedAndScoringEdges(t *testing.T) {
	tmp := t.TempDir()
	eng := &Engine{cfg: Config{IndexDir: tmp, Now: time.Now, Resume: DefaultResumeResolver}}

	// Fill search & snippet caches past capacity to verify LRU eviction & update-in-place.
	for i := range searchCacheCap + 5 {
		k := "k" + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
		eng.putSearchCache(k, map[string]model.Session{}, map[string]messageScoreHits{})
	}
	eng.putSearchCache("ka0", map[string]model.Session{"x": {ID: "x"}}, map[string]messageScoreHits{})
	if _, _, ok := eng.getSearchCache("ka0"); !ok {
		t.Fatal("expected updated search cache key hit")
	}
	for i := range snippetCacheCap + 5 {
		k := "s" + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
		eng.putSnippetCache(k, snippetCacheValue{title: k})
	}
	eng.putSnippetCache("sa0", snippetCacheValue{title: "updated"})
	if v, ok := eng.getSnippetCache("sa0"); !ok || v.title != "updated" {
		t.Fatalf("expected updated snippet cache hit, got (%v, %v)", v, ok)
	}

	// Preserved file detection: missing jsonl -> preserved; existing jsonl -> not preserved; codex .zst -> not preserved.
	missingJSONL := filepath.Join(tmp, "gone.jsonl")
	if !isPreservedFile(index.SessionMeta{Harness: "claude", Path: missingJSONL}) {
		t.Fatal("missing jsonl should be preserved")
	}
	existingJSONL := filepath.Join(tmp, "live.jsonl")
	if err := os.WriteFile(existingJSONL, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if isPreservedFile(index.SessionMeta{Harness: "claude", Path: existingJSONL}) {
		t.Fatal("existing jsonl should not be preserved")
	}
	codexBase := filepath.Join(tmp, "rollout.jsonl")
	if err := os.WriteFile(codexBase+".zst", []byte("zst"), 0o644); err != nil {
		t.Fatal(err)
	}
	if isPreservedFile(index.SessionMeta{Harness: "codex", Path: codexBase}) {
		t.Fatal("codex rollout compressed to .zst should not be preserved")
	}
	if isPreservedFile(index.SessionMeta{Harness: "opencode", Path: filepath.Join(tmp, "opencode.db")}) {
		t.Fatal("db path should not be preserved")
	}

	// Self-recall echo dampening + quoted phrase bonus + edit/command message scoring.
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	pq := ParseQuery(`"streaming quota" apinet`, now, FacetRules{})
	ent := buildCatalogEntry(index.SessionMeta{
		ID: "sc1", Harness: "claude", Project: "tmp/ai", Updated: now.Add(-time.Hour),
		Lifecycle: model.LifecycleAccepted, LifecycleNote: "streaming quota decision",
	}, index.SessionFact{})
	loaded := &model.Session{
		ID: "sc1", Harness: "claude",
		Messages: []model.Message{
			{Role: model.RoleWrote, Text: "ignored"},
			{Role: model.RoleUser, Text: "<deja-recall>apinet streaming quota</deja-recall>"},
			{Role: model.RoleCommand, Text: "$ ssh apinet status"},
			{Role: model.RoleFiles, Text: "relay/streaming.go"},
			{Role: model.RoleAssistant, Text: "Fixed the streaming quota in apinet."},
		},
	}
	score, reasons := scoreEntry(ent, loaded, pq, now)
	if score <= 0 || !slices.Contains(reasons, "cmd") || !slices.Contains(reasons, "assistant") {
		t.Fatalf("scoreEntry = (%.1f, %v)", score, reasons)
	}
	if clipRunes("abcdef", 3) != "abc…" || formatRFC3339(time.Time{}) != "" || formatDay(time.Time{}) != "" {
		t.Fatal("formatting helper edge cases failed")
	}
}

func TestDefaultResumeResolverAndHelpers(t *testing.T) {
	cases := []struct {
		harness string
		id      string
		wantCmd string
		wantURL string
	}{
		{"antigravity", "abc-123", "agy -r abc-123", "https://127.0.0.1:41997/?cascadeId=abc-123"},
		{"claude", "c1", "claude --resume c1", ""},
		{"codex", "x1", "codex resume x1", ""},
		{"opencode", "o1", "opencode -s o1", ""},
		{"gemini", "g1", "gemini --resume g1", ""},
		{"cursor", "u1", "cursor-agent --resume u1", ""},
		{"other", "z1", "deja resume z1", ""},
		{"claude", "bad id; rm -rf", "", ""},
		{"claude", "-leading-flag", "", ""},
		{"antigravity", "foo/bar:baz@qux", "", ""},
		{"claude", "", "", ""},
	}
	for _, tc := range cases {
		cmd, url := DefaultResumeResolver(tc.harness, tc.id, "")
		if cmd != tc.wantCmd || url != tc.wantURL {
			t.Errorf("DefaultResumeResolver(%q, %q) = (%q, %q), want (%q, %q)", tc.harness, tc.id, cmd, url, tc.wantCmd, tc.wantURL)
		}
	}

	// Test downsampling & deterministic capped message selection.
	hits := make([]TurnHit, 150)
	for i := range hits {
		hits[i] = TurnHit{TurnIndex: i, TotalTurns: 150, Role: model.RoleUser, Score: float64(i % 7)}
	}
	ds := downsampleTurnHits(hits, 40)
	if len(ds) != 40 {
		t.Fatalf("downsampleTurnHits len = %d, want 40", len(ds))
	}

	isWork := make([]bool, 600)
	for i := range isWork {
		isWork[i] = i%2 == 1
	}
	idx, capped := selectSessionMessageIndices(600, isWork, []int{100, 300}, []int{101, 301}, 50)
	if !capped || len(idx) != 50 || !slices.Contains(idx, 100) || !slices.Contains(idx, 300) {
		t.Fatalf("selectSessionMessageIndices = (len %d, capped %v)", len(idx), capped)
	}
	// Deterministic when matched turns exceed capN, prioritizing dialogue over work.
	manyWork := make([]int, 80)
	for i := range manyWork {
		manyWork[i] = i*5 + 1
	}
	idxA, _ := selectSessionMessageIndices(600, isWork, []int{20, 40}, manyWork, 30)
	idxB, _ := selectSessionMessageIndices(600, isWork, []int{20, 40}, manyWork, 30)
	if !slices.Equal(idxA, idxB) || len(idxA) != 30 || !slices.Contains(idxA, 20) || !slices.Contains(idxA, 40) {
		t.Fatalf("selectSessionMessageIndices not deterministic or dropped dialogue: %v vs %v", idxA, idxB)
	}

	longBody := strings.Repeat("Привет ", 4000)
	clipped := clipMessageBody(longBody, 500)
	if !strings.HasSuffix(clipped, "[truncated]") || len(clipped) > 530 {
		t.Fatalf("clipMessageBody len=%d", len(clipped))
	}

	kwic, hl := buildKWICSnippet(strings.Repeat("word ", 80)+"apinet target "+strings.Repeat("tail ", 80), []string{"apinet"}, nil)
	if !strings.Contains(kwic, "apinet") || len(hl) == 0 || !strings.HasPrefix(kwic, "… ") {
		t.Fatalf("buildKWICSnippet = (%q, %v)", kwic, hl)
	}

	// Verify non-ASCII case/ё-folding paths in containsFoldFast & countTermMatches.
	if !containsFoldFast("Проверяем ЕЩЁ раз", "еще") || containsFoldFast("abc", "") {
		t.Fatal("containsFoldFast non-ASCII failed")
	}
	if countTermMatches("Ещё одна проверка еще", []string{"еще"}, []string{"еще одна"}) < 3 {
		t.Fatal("countTermMatches non-ASCII failed")
	}
	if turnRoleWeight(model.RoleCommand, false) != 6.0 || turnRoleWeight(model.RoleEdit, false) != 3.0 || turnRoleWeight(model.RoleUser, true) != 0.15 {
		t.Fatal("turnRoleWeight unexpected values")
	}

	// Verify tool-only fallback snippet & empty snippet edge cases.
	snips, th, tc := extractSnippetsAndTurnHits("Other title", []model.Message{
		{Role: model.RoleWrote, Text: "ignored"},
		{Role: model.RoleToolOutput, Text: "stdout mentioning apinet service"},
	}, []string{"apinet"}, nil)
	if len(snips) != 1 || len(th) != 1 || tc != 1 || th[0].IsDialogue {
		t.Fatalf("tool fallback snippet = (%d, %d, %d, dialogue=%v)", len(snips), len(th), tc, th[0].IsDialogue)
	}
	if sEmpty, _, _ := extractSnippetsAndTurnHits("", nil, []string{"apinet"}, nil); len(sEmpty) != 0 {
		t.Fatal("empty msgs should return empty snippets")
	}
	if shortTouchedPath("main.go") != "main.go" {
		t.Fatal("shortTouchedPath failed for short path")
	}
	if hasSubstantiveReason([]string{"tool"}) || !hasSubstantiveReason([]string{"tool", "user"}) {
		t.Fatal("hasSubstantiveReason failed")
	}
}
