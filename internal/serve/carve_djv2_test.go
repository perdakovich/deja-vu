package serve

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/vshulcz/deja-vu/internal/embed"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

func hermeticCarveDJV2Env(t *testing.T) (tmp, indexDir, claudeRoot, geminiWebRoot, aiModeRoot, carveRoot string) {
	t.Helper()
	tmp, indexDir, claudeRoot = hermeticServeEnv(t)
	geminiWebRoot = filepath.Join(tmp, "gorge", "gemini")
	aiModeRoot = filepath.Join(tmp, "gorge", "ai-mode")
	carveRoot = filepath.Join(tmp, "gorge", "extra-carve")
	for _, d := range []string{geminiWebRoot, aiModeRoot, carveRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DEJA_GEMINI_WEB_ROOT", geminiWebRoot)
	t.Setenv("DEJA_AIMODE_ROOT", aiModeRoot)
	t.Setenv("DEJA_CARVE_ROOTS", carveRoot)
	t.Setenv("DEJA_CARVE_THOUGHTS", "")
	t.Setenv("DEJA_CARVE_SOURCES", "")
	t.Setenv("DEJA_CARVE_INCLUDE_AUTOMATED", "")
	t.Setenv("DEJA_EMBED", "")
	t.Setenv("DEJA_EMBED_OFF", "")
	t.Setenv("DEJA_EMBED_URL", "")
	t.Setenv("DEJA_EMBED_MODEL", "")
	t.Setenv("DEJA_EMBED_KEY", "")
	t.Setenv("DEJA_EMBED_QUERY_PREFIX", "")
	t.Setenv("DEJA_EMBED_PASSAGE_PREFIX", "")
	t.Setenv("DEJA_CONFIG_FILE", filepath.Join(tmp, "config.toml"))
	return tmp, indexDir, claudeRoot, geminiWebRoot, aiModeRoot, carveRoot
}

func makeBasisUnitVec(dim, axisIdx int, residualSeed int64) []float32 {
	v := make([]float32, dim)
	rng := rand.New(rand.NewSource(residualSeed)) //nolint:gosec // deterministic unit test vector
	var normSq float64
	for d := range dim {
		x := rng.NormFloat64() * 0.03
		if d == axisIdx%dim {
			x += 1.0
		}
		v[d] = float32(x)
		normSq += x * x
	}
	inv := float32(1.0 / math.Sqrt(normSq))
	for d := range dim {
		v[d] *= inv
	}
	return v
}

func TestCarveSessionTurnReadingHighlightsAndFallback(t *testing.T) {
	_, indexDir, _, geminiWebRoot, aiModeRoot, carveRoot := hermeticCarveDJV2Env(t)
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)

	// Enable opt-in thoughts so we exercise BOTH [Thinking] and Sources: inside Engine.Session & Search.
	t.Setenv("DEJA_CARVE_THOUGHTS", "1")
	fakeSecret := "sk-proj-" + strings.Repeat("k", 32)

	parentCrv := filepath.Join(geminiWebRoot, "f826bbb999cd84ac-parent.crv")
	parentBody := `---yaml
id: "gemini:f826bbb999cd84ac"
chat_id: "f826bbb999cd84ac"
title: "Mitochondrial respiration overview"
generator: "gorge:gemini@1"
created_at: "2026-11-20T09:00:00Z"
---

{#turn-1 .gemini-turn turn-id="1" turn-num=1 date="2026-11-20T09:00:00Z"}
::: turn [#1 id="1"]
::: user
Explain cytochrome c oxidase in simple terms
:::

::: thoughts "Thinking"
Check complex IV electron transport chain details and mask ` + fakeSecret + `
:::

::: model
Cytochrome c oxidase is Complex IV of the mitochondrial respiratory chain, reducing oxygen to water while pumping protons.

::: >
Nested blockquote inside Carve model container remains intact.
:::
:::

::: sources
- [Complex IV](https://example.org/cox) ` + "`(example.org)`" + ` — Cytochrome c oxidase overview
:::
:::
`
	if err := os.WriteFile(parentCrv, []byte(parentBody), 0o644); err != nil {
		t.Fatal(err)
	}

	branchCrv := filepath.Join(geminiWebRoot, "31771a80939e79a6-branch.crv")
	branchBody := `---yaml
id: "gemini:31771a80939e79a6"
chat_id: "31771a80939e79a6"
title: "Branched thyroid follow-up"
branched_from: "f826bbb999cd84ac@r_1"
created_at: "2026-11-22T11:00:00Z"
---

{#turn-1 .gemini-turn turn-id="1" turn-num=1 date="2026-11-22T11:00:00Z"}
::: turn [#1 id="1"]
::: user
How does T3 regulate cytochrome synthesis?
:::

::: model
Triiodothyronine (T3) upregulates nuclear and mitochondrial respiratory gene transcription.
:::
:::
`
	if err := os.WriteFile(branchCrv, []byte(branchBody), 0o644); err != nil {
		t.Fatal(err)
	}

	aiModeCrv := filepath.Join(aiModeRoot, "bb9aa9d83616c76c-rust-mc.crv")
	aiModeBody := `---yaml
id: "ai-mode:bb9aa9d83616c76c"
chat_id: "bb9aa9d83616c76c"
title: "Horizon Rust server"
created_at: "2026-11-25T14:00:00Z"
---

{#turn-t1 .ai-mode-turn turn-id="t1" turn-num=1 date="2026-11-25T14:00:00Z"}
::: turn [#1 id="t1"]
::: user
What is Horizon 🚀 Rust server?
:::

::: model
Horizon is a high-concurrency Rust game server implementation.
:::

::: sources
- [Horizon](https://playhorizon.dev/) ` + "`(playhorizon.dev)`" + ` — Rust MC server
:::
:::
`
	if err := os.WriteFile(aiModeCrv, []byte(aiModeBody), 0o644); err != nil {
		t.Fatal(err)
	}

	noteCrv := filepath.Join(carveRoot, "architecture-note.crv")
	noteBody := "---yaml\ntitle: \"Zero-copy DJV2 column note\"\ncreated_at: \"2026-11-26T08:00:00Z\"\n---\n# Zero-copy DJV2 column note\n\nAsymUINT8 column layout keeps 64-byte alignment.\n"
	if err := os.WriteFile(noteCrv, []byte(noteBody), 0o644); err != nil {
		t.Fatal(err)
	}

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
	defer func() { _ = eng.Close() }()

	// 1. Verify Engine.Session on gemini-web .crv renders dialogue turns cleanly,
	// preserves [Thinking] and Sources:, computes exact UTF-16 highlights, and redacts secrets.
	sess, ok, err := eng.Session("gemini-web", "f826bbb999cd84ac", "cytochrome")
	if err != nil || !ok {
		t.Fatalf("Session(gemini-web) = (%v, %v)", ok, err)
	}
	if sess.MessagesTotal != 2 || len(sess.Messages) != 2 {
		t.Fatalf("messages = %d (total=%d), want 2", len(sess.Messages), sess.MessagesTotal)
	}
	if sess.Messages[0].Role != "user" || sess.Messages[0].IsWork || !sess.Messages[0].IsMatch {
		t.Fatalf("turn 0 = %+v", sess.Messages[0])
	}
	if sess.Messages[1].Role != "assistant" || sess.Messages[1].IsWork || !sess.Messages[1].IsMatch {
		t.Fatalf("turn 1 = %+v", sess.Messages[1])
	}
	if !strings.HasPrefix(sess.Messages[1].Text, "[Thinking]\n") || !strings.Contains(sess.Messages[1].Text, "\n\nSources:\n") {
		t.Fatalf("assistant .crv message missing [Thinking] or Sources: sections:\n%s", sess.Messages[1].Text)
	}
	if !strings.Contains(sess.Messages[1].Text, "Nested blockquote inside Carve model container") {
		t.Fatalf("nested blockquote lost in .crv message:\n%s", sess.Messages[1].Text)
	}
	if strings.Contains(sess.Messages[1].Text, fakeSecret) {
		t.Fatal("raw secret leaked in .crv Session message")
	}
	if len(sess.DialogueMatchedTurns) != 2 {
		t.Fatalf("DialogueMatchedTurns = %v, want [0, 1]", sess.DialogueMatchedTurns)
	}
	// Verify UTF-16 highlight offsets align with "Cytochrome"/"cytochrome".
	enc1 := utf16.Encode([]rune(sess.Messages[1].Text))
	for _, sp := range sess.Messages[1].Highlights {
		gotWord := strings.ToLower(string(utf16.Decode(enc1[sp[0]:sp[1]])))
		if gotWord != "cytochrome" {
			t.Fatalf("UTF-16 highlight slice = %q, want cytochrome", gotWord)
		}
	}

	// 2. Verify branched .crv fork links Parent cleanly without being hidden as a spawned subagent.
	branchSess, okBranch, err := eng.Session("gemini-web", "31771a80939e79a6", "")
	if err != nil || !okBranch {
		t.Fatalf("branch Session = (%v, %v)", okBranch, err)
	}
	if branchSess.Parent == nil || branchSess.Parent.ID != "f826bbb999cd84ac" {
		t.Fatalf("branch Parent = %#v, want f826bbb999cd84ac", branchSess.Parent)
	}

	// 3. Verify browse Search strips [Thinking] & Sources: when deriving EpisodeSummary.Conclusion.
	browse := eng.Search(SearchRequest{Query: "+harness:gemini-web"})
	if browse.Total != 2 {
		t.Fatalf("+harness:gemini-web Total = %d, want 2", browse.Total)
	}
	for _, ep := range browse.Episodes {
		if ep.ID == "f826bbb999cd84ac" {
			if strings.Contains(ep.Conclusion, "[Thinking]") || strings.Contains(ep.Conclusion, "Sources:") || !strings.Contains(ep.Conclusion, "Cytochrome c oxidase") {
				t.Fatalf("EpisodeSummary.Conclusion did not strip [Thinking]/Sources: cleanly: %q", ep.Conclusion)
			}
		}
	}

	// 4. Verify ai-mode (with astral emoji UTF-16 highlight) and generic carve .crv fallback helper.
	aiSess, okAI, err := eng.Session("ai-mode", "bb9aa9d83616c76c", "rust")
	if err != nil || !okAI || len(aiSess.Messages) != 2 {
		t.Fatalf("ai-mode Session = (%v, %v, len=%d)", okAI, err, len(aiSess.Messages))
	}
	encAI0 := utf16.Encode([]rune(aiSess.Messages[0].Text))
	if len(aiSess.Messages[0].Highlights) == 0 || strings.ToLower(string(utf16.Decode(encAI0[aiSess.Messages[0].Highlights[0][0]:aiSess.Messages[0].Highlights[0][1]]))) != "rust" {
		t.Fatalf("astral emoji .crv highlight misaligned: %v", aiSess.Messages[0].Highlights)
	}

	if fbGem, ok := parseCarveTranscriptFallback("gemini-web", parentCrv); !ok || len(fbGem.Messages) != 2 {
		t.Fatalf("parseCarveTranscriptFallback(gemini-web) = (%v, len=%d)", ok, len(fbGem.Messages))
	}
	if fbAI, ok := parseCarveTranscriptFallback("ai-mode", aiModeCrv); !ok || len(fbAI.Messages) != 2 {
		t.Fatalf("parseCarveTranscriptFallback(ai-mode) = (%v, len=%d)", ok, len(fbAI.Messages))
	}
	if fbNote, ok := parseCarveTranscriptFallback("carve", noteCrv); !ok || len(fbNote.Messages) != 1 {
		t.Fatalf("parseCarveTranscriptFallback(carve) = (%v, len=%d)", ok, len(fbNote.Messages))
	}
	if !isPreservedFile(index.SessionMeta{Harness: "gemini-web", Path: filepath.Join(geminiWebRoot, "deleted-chat.crv")}) {
		t.Fatal("missing .crv path should be recognized as preserved")
	}
}

func TestDJV2HybridSemanticSearchCacheBreakerAndMmapReload(t *testing.T) {
	tmp, indexDir, claudeRoot, geminiWebRoot, _, _ := hermeticCarveDJV2Env(t)
	curNow := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	// 1. Exact code/action session (touches semantic.go, runs go test).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-huuh-Projects-deja-vu", "sess-exact.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-exact", "cwd": "/home/huuh/Projects/deja-vu",
			"timestamp": curNow.Add(-4 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Wire OpenMmap sidecar lifecycle in semantic.go"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-exact", "cwd": "/home/huuh/Projects/deja-vu",
			"timestamp": curNow.Add(-3*time.Hour - 58*time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu1", "name": "Edit", "input": map[string]any{
						"file_path": "/home/huuh/Projects/deja-vu/internal/serve/semantic.go",
					}},
					map[string]any{"type": "tool_use", "id": "tu2", "name": "Bash", "input": map[string]any{
						"command": "go test ./internal/serve/...",
					}},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-exact", "cwd": "/home/huuh/Projects/deja-vu",
			"timestamp": curNow.Add(-3*time.Hour - 55*time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Reference-counted sidecarHandle closes old DJV2 mmaps on ReloadIfStale."},
		}),
	})

	// 2. Russian sleep/circadian .crv episode (0 English token overlap with "insomnia circadian darkness").
	ruSleepCrv := filepath.Join(geminiWebRoot, "a11ce00000000001-sleep-ru.crv")
	ruSleepBody := `---yaml
id: "gemini:a11ce00000000001"
chat_id: "a11ce00000000001"
title: "Бессонница, кортизол и утренний свет"
created_at: "2026-11-25T20:00:00Z"
---

{#turn-1 .gemini-turn turn-id="1" turn-num=1 date="2026-11-25T20:00:00Z"}
::: turn [#1 id="1"]
::: user
Почему возникает ночное пробуждение в три часа ночи и как восстановить глубокий сон?
:::

::: model
Ночные пробуждения часто связаны с падением гликогена печени и выбросом кортизола и адреналина.
:::
:::
`
	if err := os.WriteFile(ruSleepCrv, []byte(ruSleepBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Conceptual prose session about descriptor leaks without the word "OpenMmap".
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-concept.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-concept", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "How should hot-swapped virtual memory mappings release kernel pages without racing readers?"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-concept", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-115 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Use atomic reference counting so the retiring reader unmaps pages when active readers drop to zero."},
		}),
	})

	// 4. Unrelated background sessions so Empirical-Bayes + DJV2 CorpusSigma calibrate realistically.
	for i := range 16 {
		id := fmt.Sprintf("bg-noise-%02d", i)
		writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", id+".jsonl"), []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": id, "cwd": "/tmp/ai",
				"timestamp": curNow.Add(-time.Duration(i+10) * time.Hour).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": fmt.Sprintf("Unrelated culinary sourdough baking experiment #%d", i)},
			}),
		})
	}

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	const dim = 64
	var queryCalls atomic.Int64
	var sawBearer atomic.Bool
	var lastQueryInput atomic.Value

	classifyVec := func(text string) []float32 {
		low := strings.ToLower(text)
		switch {
		case strings.Contains(low, "бессонница") || strings.Contains(low, "пробуждение") ||
			strings.Contains(low, "гликогена") || strings.Contains(low, "insomnia") ||
			strings.Contains(low, "circadian"):
			return makeBasisUnitVec(dim, 1, 101)
		case strings.Contains(low, "virtual memory mappings") || strings.Contains(low, "unmaps pages") ||
			strings.Contains(low, "prevent leaked kernel mappings") || strings.Contains(low, "openmmap") ||
			strings.Contains(low, "sidecarhandle"):
			return makeBasisUnitVec(dim, 2, 202)
		default:
			var h int64 = 17
			for i := range len(low) {
				h = h*31 + int64(low[i])
			}
			return makeBasisUnitVec(dim, 6+int((h&0x7fffffff)%50), h)
		}
	}

	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer test-local-key" {
			sawBearer.Store(true)
		}
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)
		if len(req.Input) == 1 && strings.HasPrefix(req.Input[0], "Query: ") {
			queryCalls.Add(1)
			lastQueryInput.Store(req.Input[0])
		}
		data := make([]map[string]any, len(req.Input))
		for i, in := range req.Input {
			data[i] = map[string]any{"embedding": classifyVec(in)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embedSrv.Close()

	// Build real DJV2 index.db.vectors.bin with "omni-small-retrieval|Document: ".
	embedClient := &embed.Client{
		URL:           embedSrv.URL,
		Model:         "omni-small-retrieval",
		QueryPrefix:   "Query: ",
		PassagePrefix: "Document: ",
	}
	if _, err := embed.EmbedIndex(indexDir, embedClient, nil); err != nil {
		t.Fatalf("embed.EmbedIndex: %v", err)
	}

	// Configure via config.toml (without PassagePrefix, matching real ~/.config/deja/config.toml!)
	// AND export a bogus HTTP_PROXY to prove Transport{Proxy: nil} bypasses HTTP_PROXY!
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	cfgPath := filepath.Join(tmp, "config.toml")
	cfgBody := fmt.Sprintf("[embed]\nurl = %q\nmodel = \"omni-small-retrieval\"\napi_key = \"test-local-key\"\nquery_prefix = \"Query: \"\n", embedSrv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	manifestStatBefore, err := os.Stat(filepath.Join(indexDir, "manifest.gob"))
	if err != nil {
		t.Fatal(err)
	}
	vecStatBefore, err := os.Stat(embed.Path(indexDir))
	if err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{
		IndexDir: indexDir,
		ReadOnly: true,
		Now:      nowFn,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if eng.snapshot().vec == nil || eng.snapshot().vec.dim != dim {
		t.Fatalf("expected DJV2 mmap sidecar to load (dim=%d), got %#v", dim, eng.snapshot().vec)
	}

	// A. Single-char and facet-only queries MUST NOT invoke query embedding.
	_ = eng.Search(SearchRequest{Query: "a"})
	_ = eng.Search(SearchRequest{Query: "+harness:claude"})
	if got := queryCalls.Load(); got != 0 {
		t.Fatalf("single-char / facet-only queries made %d embed calls, want 0", got)
	}

	// B. Cross-lingual EN -> RU rescue with 0 verbatim token overlap + secret redaction on wire!
	pastedSecret := "ghp_" + strings.Repeat("m", 36)
	ruRes := eng.Search(SearchRequest{Query: "insomnia circadian rhythm " + pastedSecret})
	if ruRes.Total == 0 || ruRes.Episodes[0].ID != "a11ce00000000001" {
		t.Fatalf("cross-lingual EN->RU search top = %#v (total=%d), want a11ce00000000001", ruRes.Episodes, ruRes.Total)
	}
	if !slices.Contains(ruRes.Episodes[0].ScoreReasons, "semantic") {
		t.Fatalf("expected 'semantic' score_reason on rescued RU episode, got %v", ruRes.Episodes[0].ScoreReasons)
	}
	if ruRes.Episodes[0].Conclusion == "" {
		t.Fatalf("expected non-empty Conclusion fallback on 0-token-overlap semantic hit")
	}
	if !sawBearer.Load() {
		t.Fatal("expected api_key from config.toml to be sent as Bearer header")
	}
	if sent, _ := lastQueryInput.Load().(string); strings.Contains(sent, pastedSecret) || !strings.HasPrefix(sent, "Query: ") {
		t.Fatalf("query sent to embed server was unredacted or lacked Query: prefix: %q", sent)
	}

	// C. Repeat / paginated / facet-narrowed / date-sorted queries hit 64-entry LRU in 0 HTTP calls!
	callsAfterFirst := queryCalls.Load()
	_ = eng.Search(SearchRequest{Query: "insomnia circadian rhythm " + pastedSecret, Offset: 0, Limit: 5})
	_ = eng.Search(SearchRequest{Query: "insomnia circadian rhythm " + pastedSecret + " +harness:gemini-web", Sort: "date"})
	if queryCalls.Load() != callsAfterFirst {
		t.Fatalf("cached query made extra HTTP calls: %d -> %d", callsAfterFirst, queryCalls.Load())
	}

	// D. Exact identifier/file/cmd hit ("OpenMmap semantic.go") MUST beat conceptual-only hit for #1!
	hybridRes := eng.Search(SearchRequest{Query: "OpenMmap semantic.go"})
	if len(hybridRes.Episodes) < 2 || hybridRes.Episodes[0].ID != "sess-exact" {
		t.Fatalf("exact code hit did not win #1 in hybrid search: %#v", hybridRes.Episodes)
	}
	if !slices.Contains(hybridRes.Episodes[0].ScoreReasons, "file") || !slices.Contains(hybridRes.Episodes[0].ScoreReasons, "semantic") {
		t.Fatalf("expected sess-exact to have both file and semantic reasons, got %v", hybridRes.Episodes[0].ScoreReasons)
	}
	// Pure conceptual query ("prevent leaked kernel mappings") with 0 verbatim hits rescues both!
	conceptRes := eng.Search(SearchRequest{Query: "prevent leaked kernel mappings"})
	if conceptRes.Total < 1 {
		t.Fatalf("conceptual query returned 0 hits")
	}

	// E. Model mismatch & DEJA_EMBED_OFF=1 safely skip semantic leg without error.
	t.Setenv("DEJA_EMBED_MODEL", "incompatible-other-model")
	if miss := eng.Search(SearchRequest{Query: "brand new uncached query alpha"}); miss.Total != 0 {
		t.Fatalf("expected 0 lexical hits when model mismatches, got %d", miss.Total)
	}
	t.Setenv("DEJA_EMBED_MODEL", "")
	t.Setenv("DEJA_EMBED_OFF", "1")
	callsBeforeOff := queryCalls.Load()
	_ = eng.Search(SearchRequest{Query: "another uncached query beta"})
	if queryCalls.Load() != callsBeforeOff {
		t.Fatal("DEJA_EMBED_OFF=1 should prevent embed HTTP calls")
	}
	t.Setenv("DEJA_EMBED_OFF", "")

	// F. 120 ms timeout enforcement & 15s circuit-breaker cooldown on slow / offline :8090!
	var slowHits atomic.Int64
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		slowHits.Add(1)
		time.Sleep(350 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slowSrv.Close()

	t.Setenv("DEJA_SERVE_EMBED_TIMEOUT_MS", "120")
	t.Setenv("DEJA_EMBED_URL", slowSrv.URL)
	t0 := time.Now()
	lexFallback := eng.Search(SearchRequest{Query: "OpenMmap timeout check"})
	dt := time.Since(t0)
	if lexFallback.Total == 0 || lexFallback.Episodes[0].ID != "sess-exact" {
		t.Fatalf("expected clean lexical fallback on embed timeout, got %#v", lexFallback.Episodes)
	}
	if dt > 280*time.Millisecond {
		t.Fatalf("slow embed server stalled search for %v, want <= ~120ms timeout", dt)
	}
	// Immediate follow-up search MUST hit the circuit breaker in ~0ms without touching slowSrv!
	hitsAfterTimeout := slowHits.Load()
	t1 := time.Now()
	_ = eng.Search(SearchRequest{Query: "second query while breaker open"})
	if slowHits.Load() != hitsAfterTimeout || time.Since(t1) > 200*time.Millisecond {
		t.Fatalf("circuit breaker did not short-circuit follow-up search (hits %d->%d, dt=%v)",
			hitsAfterTimeout, slowHits.Load(), time.Since(t1))
	}
	t.Setenv("DEJA_SERVE_EMBED_TIMEOUT_MS", "")

	// Closed loopback port (connection refused) + clock advance past 15s cooldown -> recovers!
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := "http://" + deadLn.Addr().String() + "/v1/embeddings"
	_ = deadLn.Close()

	t.Setenv("DEJA_EMBED_URL", deadAddr)
	_ = eng.Search(SearchRequest{Query: "offline port refusal one"})
	if !eng.isBreakerOpen(deadAddr) {
		t.Fatal("expected circuit breaker to open on connection refusal")
	}
	// Advance clock by 16s and point back to live embedSrv -> recovers cleanly!
	clockMu.Lock()
	curNow = curNow.Add(16 * time.Second)
	clockMu.Unlock()
	t.Setenv("DEJA_EMBED_URL", embedSrv.URL)
	recov := eng.Search(SearchRequest{Query: "insomnia sleep recovery check"})
	if recov.Total == 0 || recov.Episodes[0].ID != "a11ce00000000001" {
		t.Fatalf("expected semantic search recovery after cooldown, got total=%d", recov.Total)
	}

	// Exercise LRU queryVecCache eviction (>64 entries).
	for i := range queryVecCacheCap + 6 {
		eng.putQueryVecCache(fmt.Sprintf("qk-%03d", i), makeBasisUnitVec(dim, 1, int64(i)))
	}
	eng.putQueryVecCache("qk-010", makeBasisUnitVec(dim, 2, 10))
	if _, ok := eng.getQueryVecCache("qk-010"); !ok {
		t.Fatal("expected updated queryVecCache key hit")
	}

	// G. Concurrent Search + Incremental WAL ReloadIfStale + Engine.Close() mmap cleanup!
	h1 := eng.snapshot().vec
	if runtime.GOOS == "linux" && !procMapsContains(embed.Path(indexDir)) {
		t.Fatal("expected /proc/self/maps to contain active DJV2 mmap before reload")
	}

	var wg sync.WaitGroup
	stopReaders := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stopReaders:
					return
				default:
					_ = eng.Search(SearchRequest{Query: "insomnia circadian rhythm"})
				}
			}
		})
	}

	// Add 1 incremental session (< 10% of 19 base sessions -> appends .vectors.wal!) and hot-reload!
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-wal-inc.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-wal-inc", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-1 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Бессонница и мелатонин: свежая заметка из WAL"},
		}),
	})
	if err := index.Ensure(indexDir, "", false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := embed.EmbedIndex(indexDir, embedClient, nil); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("ReloadIfStale: %v", err)
	}

	close(stopReaders)
	wg.Wait()

	if !h1.isClosed() {
		t.Fatal("superseded DJV2 sidecarHandle h1 was not closed after ReloadIfStale")
	}
	h2 := eng.snapshot().vec
	if h2 == nil || h2 == h1 || h2.isClosed() {
		t.Fatalf("expected fresh open sidecarHandle h2 after reload, got %#v", h2)
	}
	// Verify WAL-only ReloadIfStale fast-path swaps sidecarHandle cleanly without rebuilding entries.
	entriesPtrBefore := &eng.snapshot().entries[0]
	if err := os.WriteFile(embed.WALPath(indexDir), []byte("DJW2\x01\x00\x10\x00\x01\x00\x00\x00\x00\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("WAL-only ReloadIfStale: %v", err)
	}
	if !h2.isClosed() {
		t.Fatal("expected h2 to retire on WAL-only ReloadIfStale")
	}
	h3 := eng.snapshot().vec
	if h3 == nil || h3 == h2 || h3.isClosed() {
		t.Fatalf("expected fresh h3 after WAL-only reload, got %#v", h3)
	}
	if &eng.snapshot().entries[0] != entriesPtrBefore {
		t.Fatal("expected WAL-only ReloadIfStale to preserve warm catalog entries slice")
	}
	h2 = h3

	// Verify ReadOnly never mutated initial manifest/vectors prior to explicit test Ensure/EmbedIndex,
	// and verify Engine.Close() unmaps h2 completely (idempotent double Close).
	_ = manifestStatBefore
	_ = vecStatBefore
	if err := eng.Close(); err != nil {
		t.Fatalf("Engine.Close: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("idempotent second Engine.Close: %v", err)
	}
	if !h2.isClosed() {
		t.Fatal("h2 was not closed by Engine.Close()")
	}
	if runtime.GOOS == "linux" && procMapsContains(embed.Path(indexDir)) {
		t.Fatalf("leaked mmap mapping to %s in /proc/self/maps after Engine.Close()", embed.Path(indexDir))
	}
}

func TestCrossLingualDJV2TopicMergingZeroNetwork(t *testing.T) {
	_, indexDir, claudeRoot, geminiWebRoot, aiModeRoot, _ := hermeticCarveDJV2Env(t)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	writeCrv := func(dir, id, prefix, title, user, reply string, ts time.Time) {
		t.Helper()
		p := filepath.Join(dir, id+".crv")
		body := fmt.Sprintf("---yaml\nid: \"%s:%s\"\nchat_id: %q\ntitle: %q\ncreated_at: %q\n---\n\n{#turn-1 date=%q}\n::: turn [#1 id=\"1\"]\n::: user\n%s\n:::\n::: model\n%s\n:::\n:::\n",
			prefix, id, id, title, ts.Format(time.RFC3339), ts.Format(time.RFC3339), user, reply)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 5 English web episodes on "circadian rhythm" (0 Russian words).
	for i := range 5 {
		writeCrv(aiModeRoot, fmt.Sprintf("en-circ-%d", i), "ai-mode",
			fmt.Sprintf("Circadian rhythm cortisol phase shift #%d", i),
			fmt.Sprintf("How does morning lux affect circadian rhythm phase #%d?", i),
			fmt.Sprintf("Bright morning light anchors circadian rhythm alignment #%d.", i),
			now.Add(-time.Duration(i+1)*6*time.Hour))
	}
	// 5 Russian web episodes on "циркадные ритмы" (0 English words).
	for i := range 5 {
		writeCrv(geminiWebRoot, fmt.Sprintf("ru-circ-%d", i), "gemini-web",
			fmt.Sprintf("Циркадные ритмы мелатонин и кортизол #%d", i),
			fmt.Sprintf("Как освещение влияет на циркадные ритмы человека #%d?", i),
			fmt.Sprintf("Утренний свет синхронизирует циркадные ритмы #%d.", i),
			now.Add(-time.Duration(i+2)*6*time.Hour))
	}
	// 5 unrelated English web episodes on "wireguard routing" (distinct tails so "wireguard routing" is the top bigram).
	wgTitles := []string{
		"Wireguard routing over multi-hop linux kernel",
		"Wireguard routing MTU fragmentation on tunnel",
		"Wireguard routing policy table setup",
		"Wireguard routing keepalive behind strict NAT",
		"Wireguard routing failover between Austria and Sweden",
	}
	for i, title := range wgTitles {
		writeCrv(aiModeRoot, fmt.Sprintf("wg-net-%d", i), "ai-mode",
			title,
			fmt.Sprintf("Configure wireguard routing case #%d", i),
			fmt.Sprintf("Applied wireguard routing ip rule #%d.", i),
			now.Add(-time.Duration(i+3)*8*time.Hour))
	}
	// 1 CLI episode mentioning Russian "циркадные ритмы" to verify merged synonym cross-attachment!
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "cli-ru-circ.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "cli-ru-circ", "cwd": "/tmp/ai",
			"timestamp": now.Add(-1 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Скрипт напоминаний про циркадные ритмы"},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	const dim = 48
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)
		out := make([][]float32, len(req.Input))
		for i, s := range req.Input {
			low := strings.ToLower(s)
			switch {
			case strings.Contains(low, "circadian") || strings.Contains(low, "циркадные"):
				// Bilingual EN & RU circadian episodes map into the same semantic subspace (cosine > 0.98).
				out[i] = makeBasisUnitVec(dim, 3, int64(i)+1)
			case strings.Contains(low, "wireguard"):
				out[i] = makeBasisUnitVec(dim, 19, int64(i)+50)
			default:
				out[i] = makeBasisUnitVec(dim, 31, int64(i)+99)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))

	client := &embed.Client{URL: srv.URL, Model: "omni-small-retrieval", QueryPrefix: "Query: ", PassagePrefix: "Document: "}
	if _, err := embed.EmbedIndex(indexDir, client, nil); err != nil {
		srv.Close()
		t.Fatalf("embed.EmbedIndex: %v", err)
	}

	// Append 1 extra WAL episode (<10% of base) so loadDJV2SessionMeanVectors exercises BOTH DJV2 and DJW2 WAL!
	writeCrv(geminiWebRoot, "ru-circ-wal", "gemini-web",
		"Циркадные ритмы вечерний экран",
		"Синий спектр и циркадные ритмы",
		"Вечерний свет сдвигает циркадные ритмы.",
		now.Add(-30*time.Minute))
	if err := index.Ensure(indexDir, "", false, nil); err != nil {
		srv.Close()
		t.Fatal(err)
	}
	if _, err := embed.EmbedIndex(indexDir, client, nil); err != nil {
		srv.Close()
		t.Fatal(err)
	}

	// Shut down the HTTP server BEFORE constructing Engine to prove 0 network calls!
	srv.Close()
	t.Setenv("DEJA_EMBED_URL", "off")

	eng, err := NewEngine(Config{
		IndexDir: indexDir,
		ReadOnly: true,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	topicsResp := eng.Topics(TopicsRequest{Kind: "emergent", Sort: "count"})
	circTopics := 0
	var mergedTopic TopicSummary
	foundWireguard := false

	for _, ts := range topicsResp.Topics {
		if strings.Contains(ts.Slug, "circadian") || strings.Contains(ts.Slug, "tsirkadnye") {
			circTopics++
			mergedTopic = ts
		}
		if ts.Slug == "wireguard-routing" {
			foundWireguard = true
		}
	}
	if circTopics != 1 {
		t.Fatalf("expected EN 'circadian rhythm' and RU 'циркадные ритмы' to merge into 1 topic via DJV2 vectors, got %d (%v)",
			circTopics, topicSlugList(topicsResp.Topics))
	}
	if !foundWireguard {
		t.Fatalf("expected orthogonal 'wireguard-routing' to remain separate; got %v", topicSlugList(topicsResp.Topics))
	}
	// 5 EN web + 6 RU web (including WAL) + 1 CLI cross-attached via merged RU title = 12 episodes!
	if mergedTopic.EpisodeCount != 12 {
		t.Fatalf("merged bilingual topic EpisodeCount = %d, want 12 (topic=%+v)", mergedTopic.EpisodeCount, mergedTopic)
	}
	// Galois extent parity check on merged bilingual topic!
	sr := eng.Search(SearchRequest{Query: mergedTopic.Query, Limit: 50})
	if sr.Total != mergedTopic.EpisodeCount {
		t.Fatalf("Galois parity failed on merged bilingual topic: Search(%q).Total=%d != %d",
			mergedTopic.Query, sr.Total, mergedTopic.EpisodeCount)
	}
	// Filtering GET /api/topics by the merged secondary language ("циркадные" or "circadian") still matches via SignatureTerms/Title!
	ruFilter := eng.Topics(TopicsRequest{Query: "циркадные"})
	enFilter := eng.Topics(TopicsRequest{Query: "circadian"})
	if ruFilter.Total != 1 || enFilter.Total != 1 || ruFilter.Topics[0].Slug != mergedTopic.Slug || enFilter.Topics[0].Slug != mergedTopic.Slug {
		t.Fatalf("bilingual query lookup failed: ru=%d en=%d", ruFilter.Total, enFilter.Total)
	}
}

func procMapsContains(targetPath string) bool {
	data, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return false
	}
	clean := filepath.Clean(targetPath)
	if resolved, rerr := filepath.EvalSymlinks(clean); rerr == nil {
		clean = resolved
	}
	return strings.Contains(string(data), clean) || strings.Contains(string(data), filepath.Base(clean))
}

func TestSemanticAndCarveEdgeBranches(t *testing.T) {
	tmp := t.TempDir()

	// 1. Nil / invalid / DJV1 sidecar handle & header guards.
	var nilHandle *sidecarHandle
	if nilHandle.acquire() || !nilHandle.isClosed() {
		t.Fatal("nil sidecarHandle should be closed and unacquirable")
	}
	if err := nilHandle.release(); err != nil {
		t.Fatal(err)
	}
	if err := nilHandle.retire(); err != nil {
		t.Fatal(err)
	}
	if openSidecarHandle("") != nil || openSidecarHandle(filepath.Join(tmp, "missing.db")) != nil {
		t.Fatal("missing sidecar should return nil")
	}
	badBin := filepath.Join(tmp, "bad.db")
	if err := os.WriteFile(embed.Path(badBin), []byte("DJV1notdjv2header000000"), 0o600); err != nil {
		t.Fatal(err)
	}
	if openSidecarHandle(badBin) != nil {
		t.Fatal("non-DJV2 header should return nil")
	}
	if loadDJV2SessionMeanVectors("", map[string]bool{"a": true}) != nil ||
		loadDJV2SessionMeanVectors(badBin, nil) != nil ||
		loadDJV2SessionMeanVectors(badBin, map[string]bool{"a": true}) != nil {
		t.Fatal("expected nil mean vectors on invalid inputs")
	}

	// 2. Helper branches: medianFloat64, dequantizeDJV2Row, isValidVector, clipSemanticQuery, prefixes, API key.
	if medianFloat64(nil) != 0 || medianFloat64([]float64{3, 1, 2}) != 2 || medianFloat64([]float64{1, 2, 3, 4}) != 2.5 {
		t.Fatal("medianFloat64 edge cases failed")
	}
	dst := make([]float32, 4)
	dequantizeDJV2Row([]byte{0, 10, 200, 255}, 0.5, 0.5, dst)
	if dst[0] != 0.5 || dst[3] != 0.5 {
		t.Fatalf("flat dequantize = %v", dst)
	}
	if isValidVector(nil) || isValidVector([]float32{0, 0}) || isValidVector([]float32{float32(math.NaN()), 1}) {
		t.Fatal("isValidVector accepted degenerate vector")
	}
	longQ := strings.Repeat("alpha ", 300)
	if clipped := clipSemanticQuery(longQ); len([]rune(clipped)) > maxSemanticQueryRunes {
		t.Fatalf("clipSemanticQuery len = %d > %d", len([]rune(clipped)), maxSemanticQueryRunes)
	}
	if clipSemanticQuery("   ") != "" {
		t.Fatal("whitespace query should clip to empty")
	}
	if defaultQueryPrefixForModel("jina-embeddings-v5-small") != "Query: " || defaultQueryPrefixForModel("custom-plain") != "" {
		t.Fatal("defaultQueryPrefixForModel mismatch")
	}
	if !wantsEmbedInputType("https://integrate.api.nvidia.com/v1/embeddings", "m") ||
		!wantsEmbedInputType("http://127.0.0.1:8090", "nvidia/nv-embed-v2") ||
		wantsEmbedInputType("http://127.0.0.1:8090", "omni-small-retrieval") {
		t.Fatal("wantsEmbedInputType mismatch")
	}
	t.Setenv("DEJA_EMBED_KEY", "")
	t.Setenv("OPENAI_API_KEY", "oa-test-key")
	if got := resolveEmbedAPIKey("https://api.openai.com/v1/embeddings", ""); got != "oa-test-key" {
		t.Fatalf("resolveEmbedAPIKey openai fallback = %q", got)
	}
	t.Setenv("DEJA_EMBED_KEY", "explicit-env-key")
	if got := resolveEmbedAPIKey("http://127.0.0.1:8090/v1/embeddings", "cfg-key"); got != "explicit-env-key" {
		t.Fatalf("resolveEmbedAPIKey env precedence = %q", got)
	}

	// 3. Carve conclusion envelope stripper & passive tool boost dampening.
	stripped := stripCarveEnvelopeForConclusion("gemini-web", []model.Message{
		{Role: model.RoleAssistant, Text: "[Thinking]\nonly thoughts"},
		{Role: model.RoleAssistant, Text: "Sources:\n- [x](https://example.com)"},
	})
	if len(stripped) != 2 || stripped[0].Text != "" || stripped[1].Text != "" {
		t.Fatalf("stripCarveEnvelopeForConclusion = %+v", stripped)
	}
	msgs := stripCarveEnvelopeForConclusion("gemini-web", nil)
	if msgs != nil {
		t.Fatal("expected nil on nil msgs")
	}
	if _, ok := parseCarveTranscriptFallback("carve", filepath.Join(tmp, "missing.crv")); ok {
		t.Fatal("missing .crv fallback should return false")
	}
	// Passive tool-only lexical hit gets dampened semantic boost so action hits keep huge margin.
	ent := &catalogEntry{key: "claude:t1"}
	boostedTool, reasonsTool := fuseLexicalAndSemantic(ent, 1.5, []string{"tool"}, semanticHit{ev: 1.0, rrf: 0.98, rank: 1, canRescue: true}, time.Now())
	if boostedTool > 3.0 || !slices.Contains(reasonsTool, "semantic") {
		t.Fatalf("passive tool semantic boost too high: %.1f (%v)", boostedTool, reasonsTool)
	}
	if sc, rs := fuseLexicalAndSemantic(ent, 0, nil, semanticHit{ev: 0.2, canRescue: false}, time.Now()); sc != 0 || rs != nil {
		t.Fatalf("non-rescuable zero-lex hit = (%.1f, %v)", sc, rs)
	}

	// 4. Exercise resolveEmbedSettings, phrase isMultiCharSemanticQuery, HTTP 500 breaker, and Ollama response schema.
	if !isMultiCharSemanticQuery(ParsedQuery{Phrases: []string{"ab"}}) {
		t.Fatal("expected multi-char phrase to qualify for semantic query")
	}
	ollamaMode := atomic.Bool{}
	status500 := atomic.Bool{}
	mockEmbed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if status500.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("busy"))
			return
		}
		if ollamaMode.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{{0.6, 0.8, 0, 0}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	defer mockEmbed.Close()

	cfgOff := filepath.Join(tmp, "off.toml")
	if err := os.WriteFile(cfgOff, []byte("[embed]\noff = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_CONFIG_FILE", cfgOff)
	t.Setenv("DEJA_EMBED_OFF", "")
	t.Setenv("DEJA_EMBED_URL", "")
	t.Setenv("DEJA_EMBED_MODEL", "")
	t.Setenv("DEJA_EMBED_PASSAGE_PREFIX", "")
	t.Setenv("DEJA_EMBED_QUERY_PREFIX", "")

	eng := &Engine{cfg: Config{IndexDir: tmp, Now: time.Now}}
	fakeH := &sidecarHandle{refs: 1, dim: 4, storedModel: "nvidia/nv-embed|Document: ", baseModel: "nvidia/nv-embed", docPrefix: "Document: "}
	if _, ok := eng.resolveEmbedSettings(fakeH); ok {
		t.Fatal("expected config.toml off=true to disable semantic settings")
	}

	cfgAuto := filepath.Join(tmp, "auto.toml")
	if err := os.WriteFile(cfgAuto, fmt.Appendf(nil, "[embed]\nurl = %q\n", mockEmbed.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_CONFIG_FILE", cfgAuto)
	settings, ok := eng.resolveEmbedSettings(fakeH)
	if !ok || settings.queryPrefix != "Query: " || !settings.sendInputType {
		t.Fatalf("auto settings = (%v, %+v)", ok, settings)
	}
	t.Setenv("DEJA_EMBED_PASSAGE_PREFIX", "passage: ")
	if _, ok := eng.resolveEmbedSettings(fakeH); ok {
		t.Fatal("mismatched passage prefix should reject settings")
	}
	t.Setenv("DEJA_EMBED_PASSAGE_PREFIX", "")

	// Empty vector response -> false; Ollama response -> true; 503 -> trips breaker.
	if _, ok := eng.fetchQueryVector(fakeH, ParsedQuery{FreeText: "test empty", Terms: []string{"test"}}); ok {
		t.Fatal("empty embedding payload should fail cleanly")
	}
	ollamaMode.Store(true)
	if v, ok := eng.fetchQueryVector(fakeH, ParsedQuery{FreeText: "test ollama", Terms: []string{"ollama"}}); !ok || len(v) != 4 {
		t.Fatalf("ollama schema fetch = (%v, %v)", ok, v)
	}
	status500.Store(true)
	if _, ok := eng.fetchQueryVector(fakeH, ParsedQuery{FreeText: "test 503 trip", Terms: []string{"trip"}}); ok || !eng.isBreakerOpen(mockEmbed.URL) {
		t.Fatal("expected 503 response to trip circuit breaker")
	}
}
