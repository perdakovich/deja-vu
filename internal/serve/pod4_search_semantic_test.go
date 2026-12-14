package serve

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/embed"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

func TestPod4RussianWordBoundaryInflectionsAndHighlights(t *testing.T) {
	// Unit-level boundary, inflection, camelCase, and CJK checks.
	if containsWordTermFold("Он очень любит монитор", "бит") {
		t.Fatal("substring bug: 'бит' must NOT match inside 'любит'")
	}
	if !containsWordTermFold("монитор 8 бит цвета", "бит") {
		t.Fatal("'бит' must match delimited token '8 бит'")
	}
	if containsWordTermFold("это буквально сломалось в zsh", "буква") {
		t.Fatal("inflection bug: 'буква' must NOT match derivational 'буквально'")
	}
	if containsWordTermFold("вывод буквален", "буква") {
		t.Fatal("inflection bug: 'буква' must NOT match 'буквален'")
	}
	for _, inflected := range []string{"первая буква", "первые буквы", "найти букву", "в первой букве", "с заглавной буквой"} {
		if !containsWordTermFold(inflected, "буква") {
			t.Fatalf("'буква' must match Russian case inflection %q", inflected)
		}
	}
	if !containsWordTermFold("результаты щитовидной железы и щитовидную", "щитовидная") {
		t.Fatal("'щитовидная' must match Russian case inflections")
	}
	if !containsWordTermFold("рост температуры при температуре ниже", "температура") {
		t.Fatal("'температура' must match Russian case inflections")
	}
	if !containsWordTermFold("Проверяем Ещё раз и еще потом", "еще") {
		t.Fatal("'еще' must match 'Ещё' and 'еще'")
	}
	if !containsWordTermFold("call openMmap helper", "mmap") {
		t.Fatal("camelCase right half 'mmap' must match inside 'openMmap'")
	}
	if !containsWordTermFold("日本語サーバで障害", "日本語") {
		t.Fatal("unspaced CJK '日本語' must still match inside '日本語サーバで障害'")
	}

	// UTF-16 highlights with surrogate-pair emoji and inflections (skipping 'буквально').
	txt := "🚀 Ещё одна буква и буквы, но не буквально"
	hl := utf16Highlights(txt, []string{"еще", "буква"}, nil)
	if len(hl) != 3 {
		t.Fatalf("expected 3 highlight spans (Ещё, буква, буквы), got %v", hl)
	}
	// '🚀' = 2 UTF-16 code units, ' ' = 1 -> 'Ещё' starts at 3, ends at 6.
	if hl[0] != [2]int{3, 6} {
		t.Fatalf("expected first UTF-16 span [3,6] after astral emoji, got %v", hl[0])
	}

	// End-to-end Search ranking check: "монитор 8 бит цвета" vs "любит", and "zsh первая буква".
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_EMBED_OFF", "1")
	curNow := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-bit-match.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-bit-match", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Настраиваем монитор 8 бит цвета и профиль матрицы"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-bit-match", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-1 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Включен монитор 8 бит глубины цвета без дизеринга."},
		}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-lyubit-noise.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-lyubit-noise", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-30 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Кот очень любит монитор и яркие цвета"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-lyubit-noise", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-20 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "любит любит любит цвета"},
		}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-zsh-bukvy.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-zsh-bukvy", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-3 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "В zsh пропадают первые буквы в промпте"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-zsh-bukvy", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-2*time.Hour - 50*time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Проверьте PROMPT и экранную ширину первой буквы."},
		}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-zsh-bukvalno.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-zsh-bukvalno", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-10 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "В zsh это буквально все зависло буквально сразу"},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return curNow }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	bitRes := eng.Search(SearchRequest{Query: "монитор 8 бит цвета"})
	if bitRes.Total == 0 || bitRes.Episodes[0].ID != "sess-bit-match" {
		t.Fatalf("expected sess-bit-match #1 for 'монитор 8 бит цвета', got %#v", bitRes.Episodes)
	}
	// Also ensure 'sess-lyubit-noise' has zero highlight matches on 'бит' inside 'любит'.
	sessNoise, ok, err := eng.Session("claude", "sess-lyubit-noise", "бит")
	if err != nil || !ok {
		t.Fatalf("Session(sess-lyubit-noise): ok=%v err=%v", ok, err)
	}
	if len(sessNoise.MatchedTurns) != 0 {
		t.Fatalf("expected 0 matched turns for 'бит' on 'любит', got %v", sessNoise.MatchedTurns)
	}

	zshRes := eng.Search(SearchRequest{Query: "zsh первая буква"})
	if zshRes.Total == 0 || zshRes.Episodes[0].ID != "sess-zsh-bukvy" {
		t.Fatalf("expected sess-zsh-bukvy #1 for 'zsh первая буква', got %#v", zshRes.Episodes)
	}
	if len(zshRes.Episodes[0].Snippets) == 0 || len(zshRes.Episodes[0].Snippets[0].Highlights) == 0 {
		t.Fatalf("expected highlighted snippet on inflected match 'буквы', got %#v", zshRes.Episodes[0].Snippets)
	}
}

func TestPod4GlobalIDFAndBM25FSaturation(t *testing.T) {
	wSingle := computeQueryTermWeights(20, []string{"pgbouncer"}, map[string]int{"pgbouncer": 2}, nil)
	if wSingle["pgbouncer"] != 1.0 {
		t.Fatalf("single-term weight = %v, want 1.0", wSingle["pgbouncer"])
	}
	wMulti := computeQueryTermWeights(50, []string{"pgbouncer", "error"}, map[string]int{"pgbouncer": 1, "error": 45}, nil)
	if !(wMulti["pgbouncer"] >= 1.5*wMulti["error"] && wMulti["pgbouncer"] <= 2.80 && wMulti["error"] >= 0.30) {
		t.Fatalf("unexpected IDF weights for (pgbouncer, error): %#v", wMulti)
	}

	_, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_EMBED_OFF", "1")
	curNow := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	// Rare target session discussing pgbouncer + error.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-pgbouncer.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-pgbouncer", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Diagnose pgbouncer pool exhaustion error in transaction mode"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-pgbouncer", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-110 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Increase max_client_conn in pgbouncer config."},
		}),
	})

	// 8 sessions talking only about generic "error", with one spamming "error" 20+ times!
	for i := range 8 {
		id := fmt.Sprintf("sess-error-flood-%02d", i)
		body := "Handling generic HTTP error code and retry logic."
		if i == 0 {
			body = strings.Repeat("critical fatal error timeout error failure error exception ", 6)
		}
		writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", id+".jsonl"), []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": id, "cwd": "/tmp/ai",
				"timestamp": curNow.Add(-time.Duration(i+1) * time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": body},
			}),
			mustJSON(t, map[string]any{
				"type": "assistant", "sessionId": id, "cwd": "/tmp/ai",
				"timestamp": curNow.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "assistant", "content": body},
			}),
		})
	}

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return curNow }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	res := eng.Search(SearchRequest{Query: "pgbouncer error"})
	if res.Total == 0 || res.Episodes[0].ID != "sess-pgbouncer" {
		t.Fatalf("expected sess-pgbouncer #1 for 'pgbouncer error', got %#v", res.Episodes)
	}
}

func TestPod4CamelCaseSymbolGateCollapsedChildAndHygiene(t *testing.T) {
	// 1. hasInnerCamelCase + isCodeSymbolQuery
	for _, sym := range []string{"OpenMmap", "fooBar", "HTTPServer", "DJV2Reader"} {
		if !hasInnerCamelCase(sym) {
			t.Fatalf("hasInnerCamelCase(%q) = false, want true", sym)
		}
		if !isCodeSymbolQuery(strings.ToLower(sym), sym) {
			t.Fatalf("isCodeSymbolQuery(%q) = false, want true", sym)
		}
	}
	for _, prose := range []string{"Semantic", "Hello", "проверка", "a"} {
		if hasInnerCamelCase(prose) {
			t.Fatalf("hasInnerCamelCase(%q) = true, want false", prose)
		}
	}

	// 2. Hyphenated stop words vs compounds, screenshot numeric/resolution fanout drop, 8-token cap.
	rules := FacetRules{}
	pqStop := ParseQuery("из-за по-моему какой-то почему-то что-то кто-то pgbouncer", time.Now(), rules)
	filtered := filterSubstantiveTerms(pqStop.Terms)
	for _, sw := range []string{"из-за", "по-моему", "какой-то", "почему-то", "что-то", "кто-то"} {
		if slices.Contains(filtered, sw) {
			t.Fatalf("filterSubstantiveTerms kept hyphenated stop word %q in %v", sw, filtered)
		}
	}
	if !slices.Contains(filtered, "pgbouncer") {
		t.Fatalf("expected 'pgbouncer' preserved in %v", filtered)
	}
	lexStop := lexicalIndexQuery(pqStop)
	if lexStop != "pgbouncer" {
		t.Fatalf("lexicalIndexQuery(hyphenated stops) = %q, want \"pgbouncer\"", lexStop)
	}

	pqCompound := ParseQuery("8-bit psi-tab-unloader deja-vu", time.Now(), rules)
	lexCompound := lexicalIndexQuery(pqCompound)
	for _, wantTok := range []string{"bit", "psi", "tab", "unloader", "deja"} {
		if !strings.Contains(lexCompound, wantTok) {
			t.Fatalf("lexicalIndexQuery(%q) dropped compound token %q -> %q", pqCompound.Raw, wantTok, lexCompound)
		}
	}

	pqScreen := ParseQuery("Screenshot 2026 0401 1920x1080 1280x720 error panic traceback kernel memory handler watchdog latency timeout", time.Now(), rules)
	lexScreen := lexicalIndexQuery(pqScreen)
	if strings.Contains(lexScreen, "1920x1080") || strings.Contains(lexScreen, "2026") || strings.Contains(lexScreen, "1280x720") {
		t.Fatalf("lexicalIndexQuery leaked numeric/resolution screenshot tokens: %q", lexScreen)
	}
	if gotTokens := strings.Fields(lexScreen); len(gotTokens) > 8 {
		t.Fatalf("lexicalIndexQuery exceeded 8-token cap (%d): %q", len(gotTokens), lexScreen)
	}
	pqNumOnly := ParseQuery("1920x1080 2026", time.Now(), rules)
	if lexNum := lexicalIndexQuery(pqNumOnly); !strings.Contains(lexNum, "1920x1080") {
		t.Fatalf("pure numeric/resolution query must keep resolution token, got %q", lexNum)
	}

	// 3. lookupTextHits must NOT poison searchCache on error + Conclusion populated with Snippets > 0 + Collapsed child gate (0 embed calls).
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	curNow := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	parentID := "parent00-0000-0000-0000-000000000001"
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", parentID+".jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": parentID, "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Coordinate memory audit and summarize conclusions"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": parentID, "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-1*time.Hour - 50*time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Final coordinator report: delegated sidecar inspection and fixed the bug cleanly."},
		}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", parentID, "subagents", "agent-child1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": parentID, "agentId": "child1", "isSidechain": true, "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-1*time.Hour - 55*time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Inspect OpenMmap locking path inside the subagent"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": parentID, "agentId": "child1", "isSidechain": true, "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-1*time.Hour - 52*time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Found OpenMmap race condition and verified atomic reference counter."},
		}),
	})
	// Standalone session containing "OpenMmap" + snippets + conclusion check.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-with-conc.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-with-conc", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-3 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Check monitor calibration script"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "sess-with-conc", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-2*time.Hour - 50*time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Calibration check completed. Monitor gamma curve saved to ICC profile."},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	const dim = 64
	var queryCalls atomic.Int64
	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Input) == 1 && strings.HasPrefix(req.Input[0], "Query: ") {
			queryCalls.Add(1)
		}
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"embedding": makeBasisUnitVec(dim, i+1, int64(i+11))}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embedSrv.Close()

	if _, err := embed.EmbedIndex(indexDir, &embed.Client{
		URL:           embedSrv.URL,
		Model:         "omni-small-retrieval",
		QueryPrefix:   "Query: ",
		PassagePrefix: "Document: ",
	}, nil); err != nil {
		t.Fatalf("embed.EmbedIndex: %v", err)
	}
	t.Setenv("DEJA_EMBED_URL", embedSrv.URL)
	t.Setenv("DEJA_EMBED_MODEL", "omni-small-retrieval")
	_ = tmp

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return curNow }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Verify Conclusion IS populated even when Snippets > 0!
	concRes := eng.Search(SearchRequest{Query: "calibration"})
	if concRes.Total == 0 || len(concRes.Episodes[0].Snippets) == 0 || concRes.Episodes[0].Conclusion == "" {
		t.Fatalf("expected both Snippets > 0 and non-empty Conclusion, got %#v", concRes.Episodes)
	}

	// Verify collapsed child match counts for substantiveLexCount & cacheOnly on camelCase 'OpenMmap' (0 query embed HTTP calls!).
	snap := eng.snapshot()
	parentKey := model.SessionKey("claude", parentID)
	var childEnt *catalogEntry
	for _, ent := range snap.entries {
		if ent.isSpawned && ent.collapsedUnder == parentKey {
			childEnt = ent
			break
		}
	}
	if childEnt == nil {
		t.Fatalf("expected spawned child collapsed under %s; entries=%d", parentKey, len(snap.entries))
	}
	callsBefore := queryCalls.Load()
	symRes := eng.Search(SearchRequest{Query: "OpenMmap"})
	if symRes.Total == 0 || symRes.Episodes[0].ID != parentID {
		t.Fatalf("expected collapsed child's parent %s ranked #1 for 'OpenMmap', got %#v", parentID, symRes.Episodes)
	}
	if queryCalls.Load() != callsBefore {
		t.Fatalf("camelCase OpenMmap with collapsed child hit should trigger cacheOnly (0 HTTP calls), got %d->%d", callsBefore, queryCalls.Load())
	}
	if len(symRes.Episodes[0].Snippets) == 0 || !strings.Contains(symRes.Episodes[0].Snippets[0].Text, "OpenMmap") {
		t.Fatalf("expected child snippet fallback on parent card, got %#v", symRes.Episodes[0].Snippets)
	}

	// Verify lookupTextHits does NOT cache failed IndexDir lookups!
	badEng := &Engine{cfg: Config{IndexDir: filepath.Join(t.TempDir(), "nonexistent-index")}}
	pqErrTest := ParseQuery("OpenMmap", curNow, rules)
	_, badMH := badEng.lookupTextHits("stamp-err", pqErrTest)
	if len(badMH) != 0 {
		t.Fatalf("expected nil/empty hits on nonexistent index, got %d", len(badMH))
	}
	lexQ := lexicalIndexQuery(pqErrTest)
	errCacheKey := "stamp-err\x00" + lexQ + "\x00" + foldString(pqErrTest.FreeText) + "\x00" + strings.Join(pqErrTest.Terms, "\x1f") + "\x00" + strings.Join(pqErrTest.Phrases, "\x1f")
	if _, poisoned := badEng.getSearchCache(errCacheKey); poisoned {
		t.Fatal("lookupTextHits poisoned searchCache on index error")
	}
}

func TestPod4SemanticPassageNullSidakAndZeroSyscallMeanVectors(t *testing.T) {
	// 1. Empirical-Bayes passage-null + Šidák multiplicity debiasing:
	// Marathon (M=200) slightly higher raw max cosine must lose to clean short session (M=1).
	const nSample = 128
	passageSample := make([]float64, nSample)
	for i := range nSample {
		// Deterministic background symmetric around med=0.14, sigmaQ ~ 0.08
		passageSample[i] = 0.14 + float64((i%9)-4)*0.02
	}
	rawCos := map[string]float64{
		"claude:marathon": 0.46,
		"claude:clean":    0.44,
	}
	uniqVecs := map[string]int{
		"claude:marathon": 200,
		"claude:clean":    1,
	}
	for i := range 60 {
		k := fmt.Sprintf("claude:bg-%02d", i)
		rawCos[k] = 0.14
		uniqVecs[k] = 1
	}
	entry, ok := buildSemCosineCacheEntry("k1", rawCos, passageSample, 0.05, uniqVecs, false, nil)
	if !ok {
		t.Fatal("buildSemCosineCacheEntry returned !ok")
	}
	if len(entry.cands) == 0 || entry.cands[0].key != "claude:clean" {
		t.Fatalf("expected clean short session #1 after Šidák multiplicity debiasing, got %#v", entry.cands)
	}
	for _, c := range entry.cands {
		if c.key == "claude:marathon" && c.excess >= entry.cands[0].excess {
			t.Fatalf("marathon M=200 noise was not sufficiently penalized: %#v", entry.cands)
		}
	}

	// 2. Bruch [0,1] CC bounds: passive tool <= 3.0; zero-lex rescue bounded < file (10.0) when substantiveLex exists.
	now := time.Now()
	ent := &catalogEntry{meta: index.SessionMeta{Updated: now}}
	toolScore, toolReasons := fuseLexicalAndSemanticWithContext(ent, 1.8, []string{"tool"}, semanticHit{ev: 1.0, rrf: 0.99, rank: 1, canRescue: true}, now, true)
	if toolScore > 3.0 || !slices.Contains(toolReasons, "semantic") {
		t.Fatalf("passive tool+semantic score = %.2f (reasons=%v), want <= 3.0 with semantic", toolScore, toolReasons)
	}
	rescueBounded, _ := fuseLexicalAndSemanticWithContext(ent, 0, nil, semanticHit{ev: 1.0, rrf: 0.99, rank: 1, z: 5.0, canRescue: true}, now, true)
	if rescueBounded >= 10.0 || rescueBounded <= 0 {
		t.Fatalf("zero-lex rescue with substantiveLex = %.2f, want in (0, 10.0)", rescueBounded)
	}
	rescueConcept, _ := fuseLexicalAndSemanticWithContext(ent, 0, nil, semanticHit{ev: 1.0, rrf: 0.99, rank: 1, z: 5.0, canRescue: true}, now, false)
	if rescueConcept <= rescueBounded {
		t.Fatalf("conceptual rescue (no lex) %.2f should exceed lex-present rescue %.2f", rescueConcept, rescueBounded)
	}

	// 3. DJV1 rejection + DJV3 header compatibility.
	badDir := t.TempDir()
	if err := os.WriteFile(embed.Path(badDir), []byte("DJV1\x01\x00\x40\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if h := openSidecarHandle(badDir); h != nil {
		_ = h.release()
		t.Fatal("openSidecarHandle must reject DJV1 magic")
	}

	djv3Dir := t.TempDir()
	var djv3Hdr [18]byte
	copy(djv3Hdr[:4], "DJV3")
	binary.LittleEndian.PutUint16(djv3Hdr[4:6], 1)
	binary.LittleEndian.PutUint16(djv3Hdr[6:8], 64)
	if err := os.WriteFile(embed.Path(djv3Dir), djv3Hdr[:], 0o600); err != nil {
		t.Fatal(err)
	}
	meta, ok := readDJV2Header(embed.Path(djv3Dir))
	if !ok || !meta.isDJV3 || meta.dim != 64 {
		t.Fatalf("readDJV2Header(DJV3) = (%#v, %v), want isDJV3=true dim=64", meta, ok)
	}
	viewDJV3, ok := parseDJV2SinglePassView(djv3Dir)
	if !ok || !viewDJV3.meta.isDJV3 || viewDJV3.meta.dim != 64 {
		t.Fatalf("parseDJV2SinglePassView(DJV3) = (%#v, %v), want isDJV3=true dim=64", viewDJV3.meta, ok)
	}

	// 4. Zero-syscall sessionMeanVectors on pre-parsed view (survives sidecar rename!) & single-pass loadDJV2SessionMeanVectors.
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	curNow := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-mean-a.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-mean-a", "cwd": "/tmp/ai",
			"timestamp": curNow.Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Analyze kernel memory page table allocation"},
		}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-mean-b.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-mean-b", "cwd": "/tmp/ai",
			"timestamp": curNow.Add(-time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Tune pgbouncer transaction pool max_client_conn"},
		}),
	})
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	const dim = 64
	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, len(req.Input))
		for i, in := range req.Input {
			axis := 1
			if strings.Contains(strings.ToLower(in), "pgbouncer") {
				axis = 3
			}
			data[i] = map[string]any{"embedding": makeBasisUnitVec(dim, axis, int64(axis+5))}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embedSrv.Close()
	if _, err := embed.EmbedIndex(indexDir, &embed.Client{
		URL:           embedSrv.URL,
		Model:         "omni-small-retrieval",
		QueryPrefix:   "Query: ",
		PassagePrefix: "Document: ",
	}, nil); err != nil {
		t.Fatalf("embed.EmbedIndex: %v", err)
	}

	h := openSidecarHandle(indexDir)
	if h == nil {
		t.Fatal("openSidecarHandle returned nil")
	}
	defer func() { _ = h.release() }()

	if h.isDJV3 {
		if h.mmap == nil || h.uniqueCount < 2 || len(h.sessionUniqueVecs) < 2 {
			t.Fatalf("DJV3 mmap sidecar handle missing unique counts: unique=%d sessUniq=%d", h.uniqueCount, len(h.sessionUniqueVecs))
		}
	} else if len(h.passageSample) == 0 || len(h.sessionMeans) < 2 {
		t.Fatalf("single-pass view missing sample/means: passage=%d means=%d", len(h.passageSample), len(h.sessionMeans))
	}

	wanted := map[string]bool{
		model.SessionKey("claude", "sess-mean-a"): true,
		model.SessionKey("claude", "sess-mean-b"): true,
	}
	// Rename vectors.bin away while handle stays open: proves zero os.Open/ReadAt in sessionMeanVectors!
	vecPath := embed.Path(indexDir)
	hiddenPath := vecPath + ".moved"
	if err := os.Rename(vecPath, hiddenPath); err != nil {
		t.Fatal(err)
	}
	means := h.sessionMeanVectors(indexDir, wanted)
	if err := os.Rename(hiddenPath, vecPath); err != nil {
		t.Fatal(err)
	}
	if len(means) != 2 {
		t.Fatalf("expected 2 pre-parsed session mean vectors with file hidden, got %d", len(means))
	}
	for k, v := range means {
		var normSq float64
		for _, x := range v {
			normSq += float64(x) * float64(x)
		}
		if math.Abs(math.Sqrt(normSq)-1.0) > 0.05 {
			t.Fatalf("sessionMeanVectors(%s) not normalized: norm=%v", k, math.Sqrt(normSq))
		}
	}

	// Verify standalone loadDJV2SessionMeanVectors matches on the restored file.
	standalone := loadDJV2SessionMeanVectors(indexDir, wanted)
	if len(standalone) != 2 {
		t.Fatalf("loadDJV2SessionMeanVectors got %d entries, want 2", len(standalone))
	}
}

func TestPod4AsOfTemporalCutoffAndViewAsOfSupersession(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	t.Setenv("DEJA_EMBED_OFF", "1")

	tOld := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	curNow := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-asof-old.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-asof-old", "cwd": "/tmp/ai",
			"timestamp": tOld.Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Configure gateway auth routing baseline"},
		}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "sess-asof-new.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "sess-asof-new", "cwd": "/tmp/ai",
			"timestamp": tNew.Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Configure gateway auth routing update"},
		}),
	})
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return curNow }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// HTTP GET /api/search?q=gateway&as_of=2026-11-15 filters out Nov 20 session!
	handler := NewHandler(eng, "")
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8071/api/search?q=gateway&as_of=2026-11-15", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP /api/search?as_of=... status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp SearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.AsOf != "2026-11-15" || resp.Total != 1 || resp.Episodes[0].ID != "sess-asof-old" {
		t.Fatalf("expected only sess-asof-old with AsOf=2026-11-15, got total=%d as_of=%q eps=%#v", resp.Total, resp.AsOf, resp.Episodes)
	}

	// Relative as_of ("7d" before Nov 25 = Nov 18) also excludes Nov 20 session.
	relRes := eng.Search(SearchRequest{Query: "gateway", AsOf: "7d"})
	if relRes.Total != 1 || relRes.Episodes[0].ID != "sess-asof-old" {
		t.Fatalf("expected only sess-asof-old under relative AsOf='7d', got %#v", relRes.Episodes)
	}

	// ViewAsOf supersession demotion & archival bypass.
	supEnt := &catalogEntry{
		key:        "claude:old-sup",
		projectLow: "/home/dev/Projects/auth",
		meta:       index.SessionMeta{Updated: tOld, Lifecycle: model.LifecycleSuperseded},
	}
	accEnt := &catalogEntry{
		key:        "claude:new-acc",
		projectLow: "/home/dev/Projects/auth",
		noteLow:    "use ed25519 token verification",
		meta:       index.SessionMeta{Updated: tNew, Lifecycle: model.LifecycleAccepted},
	}
	staleEnt := &catalogEntry{
		key:        "claude:old-stale",
		projectLow: "/home/dev/Projects/auth",
		meta:       index.SessionMeta{Updated: tOld, Lifecycle: model.LifecycleStale},
	}

	// Relevance query: superseded & stale demoted (*0.25) and capped below newer accepted authority.
	eps := []scoredEpisode{
		{entry: supEnt, score: 40.0},
		{entry: staleEnt, score: 20.0},
		{entry: accEnt, score: 12.0},
	}
	applyServeViewAsOf(eps, ParsedQuery{FreeText: "auth token verification"})
	if eps[0].entry.key != "claude:new-acc" {
		t.Fatalf("expected accepted newer same-repo decision #1 after ViewAsOf, got %s (scores: %.2f, %.2f, %.2f)",
			eps[0].entry.key, eps[0].score, eps[1].score, eps[2].score)
	}
	if eps[1].score >= eps[0].score {
		t.Fatalf("demoted contradicted source must score strictly below authority: %.2f vs %.2f", eps[1].score, eps[0].score)
	}

	// Archival queries bypass supersession demotion.
	for _, archivalQ := range []string{"what did auth use originally", "как раньше работал auth", "изначально auth конфиг"} {
		if !isArchivalServeQuery(archivalQ) {
			t.Fatalf("isArchivalServeQuery(%q) = false, want true", archivalQ)
		}
		archEps := []scoredEpisode{
			{entry: supEnt, score: 40.0},
			{entry: accEnt, score: 12.0},
		}
		applyServeViewAsOf(archEps, ParsedQuery{FreeText: archivalQ})
		if archEps[0].entry.key != "claude:old-sup" || archEps[0].score != 40.0 {
			t.Fatalf("archival query %q unexpectedly demoted superseded episode: %#v", archivalQ, archEps)
		}
	}
}

func TestPod4RoleSummaryScoringAndSnippetFallback(t *testing.T) {
	if isSelfRecallOrEcho(model.RoleSummary, "Compacted summary mentioning pgbouncer configuration.") {
		t.Fatal("RoleSummary must NOT be blocked by isSelfRecallOrEcho unless <deja-recall> present")
	}
	if !isSelfRecallOrEcho(model.RoleSummary, "<deja-recall>echo text</deja-recall>") {
		t.Fatal("RoleSummary containing <deja-recall> must still be treated as self-recall echo")
	}
	if w := turnRoleWeight(model.RoleSummary, false); w != 2.0 {
		t.Fatalf("turnRoleWeight(RoleSummary, false) = %v, want 2.0", w)
	}

	msgs := []model.Message{
		{Role: model.RoleUser, Text: "Investigate Postgres connectivity"},
		{Role: model.RoleSummary, Text: "Handoff summary: resolved pgbouncer pooling limit on primary host."},
		{Role: model.RoleAssistant, Text: "Restarted service cleanly."},
	}
	terms := []string{"pgbouncer", "pooling"}
	mt := make(map[string]bool)
	mh := scoreLoadedMessages(msgs, terms, nil, nil, mt)
	if mh.summaryHits == 0 || mh.toolHits != 0 {
		t.Fatalf("expected RoleSummary scored in summaryHits (>0) with toolHits=0, got summary=%d tool=%d", mh.summaryHits, mh.toolHits)
	}
	det := scoreEntryDetailedWithIDF(&catalogEntry{meta: index.SessionMeta{Updated: time.Now()}}, &mh, ParsedQuery{Terms: terms}, nil, time.Now())
	if !slices.Contains(det.reasons, "summary") || det.score <= 0 {
		t.Fatalf("expected 'summary' score reason and positive score, got reasons=%v score=%v", det.reasons, det.score)
	}

	snips, _, toolMatchCount := extractSnippetsAndTurnHitsForQuery("Postgres", msgs, "pgbouncer pooling", terms, nil)
	if toolMatchCount != 0 {
		t.Fatalf("RoleSummary must NOT increment ToolMatchCount, got %d", toolMatchCount)
	}
	if len(snips) != 1 || snips[0].Role != model.RoleSummary || len(snips[0].Highlights) == 0 {
		t.Fatalf("expected RoleSummary fallback snippet with highlights when user/assistant lacked terms, got %#v", snips)
	}
}

func TestBroadStrongLexicalFastPathSkipsBlockingEmbedAndWarmsAsync(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	curNow := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	// Seed 24 sessions matching "broadtok160" in title/user/assistant turns so
	// strongLexical && substantiveLexCount >= 20 holds without exact identifier shortcut.
	for i := range 24 {
		sid := fmt.Sprintf("sess-broad-%02d", i)
		writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", sid+".jsonl"), []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": sid, "cwd": "/tmp/ai",
				"timestamp": curNow.Add(-time.Duration(i+1) * time.Hour).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": fmt.Sprintf("Investigate broadtok160 tuning pass %d", i)},
			}),
			mustJSON(t, map[string]any{
				"type": "assistant", "sessionId": sid, "cwd": "/tmp/ai",
				"timestamp": curNow.Add(-time.Duration(i+1)*time.Hour + time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "assistant", "content": fmt.Sprintf("Confirmed broadtok160 latency improvement in pass %d.", i)},
			}),
		})
	}
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	const dim = 64
	var delayEmbed atomic.Bool
	var queryCalls atomic.Int64
	warmDone := make(chan struct{}, 4)
	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		isQuery := len(req.Input) == 1 && strings.HasPrefix(req.Input[0], "Query: ")
		if isQuery {
			queryCalls.Add(1)
			if delayEmbed.Load() {
				time.Sleep(250 * time.Millisecond)
			}
		}
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"embedding": makeBasisUnitVec(dim, (i%8)+1, int64(i+13))}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		if isQuery {
			select {
			case warmDone <- struct{}{}:
			default:
			}
		}
	}))
	defer embedSrv.Close()

	if _, err := embed.EmbedIndex(indexDir, &embed.Client{
		URL:           embedSrv.URL,
		Model:         "omni-small-retrieval",
		QueryPrefix:   "Query: ",
		PassagePrefix: "Document: ",
	}, nil); err != nil {
		t.Fatalf("embed.EmbedIndex: %v", err)
	}

	t.Setenv("DEJA_EMBED_URL", embedSrv.URL)
	t.Setenv("DEJA_EMBED_MODEL", "omni-small-retrieval")
	t.Setenv("DEJA_SERVE_EMBED_TIMEOUT_MS", "")

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return curNow }})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	delayEmbed.Store(true)
	t0 := time.Now()
	res := eng.Search(SearchRequest{Query: "broadtok160", Limit: 3})
	elapsed := time.Since(t0)
	if res.Total < 20 || len(res.Episodes) != 3 {
		t.Fatalf("broad strong lexical search got total=%d len=%d, want >=20 and limit 3", res.Total, len(res.Episodes))
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("broad strong lexical search blocked on slow embedder for %v, want <200ms", elapsed)
	}

	// Verify background query-vector warm ran asynchronously and populated queryVecCache.
	select {
	case <-warmDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async query vector warm")
	}
	if queryCalls.Load() < 1 {
		t.Fatalf("expected async warm to hit mock embedder, got %d calls", queryCalls.Load())
	}
}
