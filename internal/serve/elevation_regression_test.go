package serve

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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

func TestSingleCharAndPrepositionNoScanCliff(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	// Session 1: touches gb daemon and runs gb tabs.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-huuh-Projects-beanp", "gb-fast.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "gb-fast", "cwd": "/home/huuh/Projects/beanp",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Fix gb tab wireframe focus"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "gb-fast", "cwd": "/home/huuh/Projects/beanp",
			"timestamp": now.Add(-118 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu-gb", "name": "Bash", "input": map[string]any{"command": "gb tabs"}},
				},
			},
		}),
	})

	// Session 2: Russian X11 window automation session.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "x11-ru.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "x11-ru", "cwd": "/tmp/ai",
			"timestamp": now.Add(-1 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Настрой управление окнами x11 и перехвата курсора мыши"},
		}),
	})

	// Session 3: Giant unrelated Russian essay filled with prepositions ("в", "с", "и", "без", "при").
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "essay-ru.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "essay-ru", "cwd": "/tmp/ai",
			"timestamp": now.Add(-10 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Анатомия текста в философии и без метафор с примерами при чтении из книги"},
		}),
	})

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	// 1. Prepositions are stripped when substantive tokens exist; CJK single runes survive.
	pqRU := ParseQuery("управление окнами x11 без перехвата курсора с мыши в и", now, FacetRules{})
	for _, bad := range []string{"без", "с", "в", "и"} {
		if slices.Contains(pqRU.Terms, bad) {
			t.Fatalf("ParseQuery leaked Russian preposition %q into Terms: %v", bad, pqRU.Terms)
		}
	}
	if lex := lexicalIndexQuery(pqRU); strings.Contains(" "+lex+" ", " с ") || strings.Contains(" "+lex+" ", " в ") {
		t.Fatalf("lexicalIndexQuery leaked <3-byte preposition: %q", lex)
	}
	if !isSubstantiveQueryTerm("語") || isSubstantiveQueryTerm("a") || isSubstantiveQueryTerm("in") {
		t.Fatal("isSubstantiveQueryTerm CJK / stopword classification failed")
	}

	// 2. Unrelated Russian preposition essay MUST NOT match X11 query!
	ruSearch := eng.Search(SearchRequest{Query: "управление окнами x11 без перехвата курсора мыши"})
	if ruSearch.Total != 1 || ruSearch.Episodes[0].ID != "x11-ru" {
		t.Fatalf("preposition query = total:%d eps:%#v, want only x11-ru", ruSearch.Total, ruSearch.Episodes)
	}

	// 3. <3-byte queries ("b", "gb") skip index.SearchDetailed (lexicalIndexQuery == "") and score warm catalog in <5ms.
	if got := lexicalIndexQuery(ParseQuery("gb", now, FacetRules{})); got != "" {
		t.Fatalf("lexicalIndexQuery('gb') = %q, want empty (warm catalog fast-path)", got)
	}
	gbRes := eng.Search(SearchRequest{Query: "gb"})
	if gbRes.Total == 0 || gbRes.Episodes[0].ID != "gb-fast" {
		t.Fatalf("2-char 'gb' warm catalog search = %#v, want gb-fast", gbRes.Episodes)
	}
	_ = eng.Search(SearchRequest{Query: "z"})
}

func TestBoundedSessionCacheAndBatchedPageHydration(t *testing.T) {
	_, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	for i := range 5 {
		id := fmt.Sprintf("batch-%d", i)
		writeJSONLLines(t, filepath.Join(claudeRoot, "-home-huuh-Projects-apinet", id+".jsonl"), []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": id, "cwd": "/home/huuh/Projects/apinet",
				"timestamp": now.Add(-time.Duration(i+1) * time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": fmt.Sprintf("ye")},
			}),
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": id, "cwd": "/home/huuh/Projects/apinet",
				"timestamp": now.Add(-time.Duration(i+1)*time.Minute + 10*time.Second).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": fmt.Sprintf("Hydrate batched episode title number %d cleanly", i)},
			}),
			mustJSON(t, map[string]any{
				"type": "assistant", "sessionId": id, "cwd": "/home/huuh/Projects/apinet",
				"timestamp": now.Add(-time.Duration(i+1)*time.Minute + 20*time.Second).Format(time.RFC3339),
				"message":   map[string]any{"role": "assistant", "content": fmt.Sprintf("Completed batched hydration verification step %d.", i)},
			}),
		})
	}
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	// Empty browse triggers batchHydratePageSessions via FindManyByIdentity across all 5 weak-title episodes.
	browse := eng.Search(SearchRequest{Query: "", Limit: 10})
	if browse.Total != 5 {
		t.Fatalf("browse.Total = %d, want 5", browse.Total)
	}
	for _, ep := range browse.Episodes {
		if !strings.Contains(ep.Title, "Hydrate batched episode title") || !strings.Contains(ep.Conclusion, "Completed batched hydration") {
			t.Fatalf("batched page hydration missed title/conclusion: %+v", ep)
		}
	}

	// Oversized (>2 MiB) session is rejected by putSessionCache so marathon transcripts never bloat RSS.
	huge := model.Session{
		ID:       "huge-1",
		Harness:  "claude",
		Messages: []model.Message{{Role: model.RoleAssistant, Text: strings.Repeat("x", maxCachedSessionBytes+1024)}},
	}
	eng.putSessionCache("huge-key", huge, true)
	if _, _, hit := eng.getSessionCache("huge-key"); hit {
		t.Fatal("expected >2 MiB session to be skipped by sessionCache")
	}

	// Byte-budget eviction under maxSessionCacheBytes / sessionCacheCap + update-in-place.
	med := model.Session{
		ID:       "med",
		Harness:  "claude",
		Messages: []model.Message{{Role: model.RoleAssistant, Text: strings.Repeat("m", 900<<10)}},
	}
	for i := range 70 {
		eng.putSessionCache(fmt.Sprintf("med-%02d", i), med, true)
	}
	eng.putSessionCache("med-69", model.Session{ID: "med-69", Messages: []model.Message{{Role: model.RoleUser, Text: "short"}}}, true)
	eng.cacheMu.Lock()
	curBytes := eng.sessionCacheBytes
	curLen := len(eng.sessionCache)
	eng.cacheMu.Unlock()
	if curBytes > maxSessionCacheBytes || curLen > sessionCacheCap {
		t.Fatalf("sessionCache exceeded bounds: bytes=%d len=%d", curBytes, curLen)
	}
}

func TestTopicExemplarDedupOverlapAndSoftAttachGuards(t *testing.T) {
	_, indexDir, claudeRoot, geminiWebRoot, aiModeRoot, _ := hermeticCarveDJV2Env(t)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	var entries []*catalogEntry

	// 1. Poly-topic marathon session touching beanp + agyctl + bridges + wiki with cliffhanger heading:
	// MUST NOT stamp identical Settled text onto all 4 topics or emit cliffhanger headings!
	marathonSettled := "### Final Status & Summary\nWhy the earlier workers were killed.\nShared workspace cleanup completed across multiple directories."
	entries = append(entries, makeTopicTestEntry(
		"marathon-1", "antigravity", "Projects/beanp",
		"Workspace rule sweep",
		marathonSettled,
		now.Add(-5*time.Minute),
		[]string{
			"/home/huuh/Projects/beanp/agyctl/pool.py",
			"/home/huuh/Projects/beanp/bridges/relay.py",
			"/home/huuh/Projects/beanp/sovereign-team/coord.py",
			"/home/huuh/Projects/deja-vu/internal/serve/search.go",
		},
		nil, FacetRules{},
	))

	for i := range 4 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("agy-%d", i), "antigravity", "Projects/beanp",
			fmt.Sprintf("Fix agyctl quota rotation #%d", i),
			fmt.Sprintf("Rotated agyctl Cloud Code accounts on 429 in pool #%d.", i),
			now.Add(-time.Duration(i+1)*time.Hour),
			[]string{"/home/huuh/Projects/beanp/agyctl/pool.py"}, nil, FacetRules{},
		))
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("br-%d", i), "antigravity", "Projects/beanp",
			fmt.Sprintf("Harden bridges telegram webhook #%d", i),
			fmt.Sprintf("Pinned bridges webhook retry backoff #%d.", i),
			now.Add(-time.Duration(i+2)*time.Hour),
			[]string{"/home/huuh/Projects/beanp/bridges/webhook.py"}, nil, FacetRules{},
		))
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("st-%d", i), "antigravity", "Projects/beanp",
			fmt.Sprintf("Update sovereign-team roster #%d", i),
			fmt.Sprintf("Tuned sovereign-team worker timeout #%d.", i),
			now.Add(-time.Duration(i+3)*time.Hour),
			[]string{"/home/huuh/Projects/beanp/sovereign-team/coord.py"}, nil, FacetRules{},
		))
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("dv-%d", i), "claude", "Projects/deja-vu",
			fmt.Sprintf("Optimize deja-vu trigram postings #%d", i),
			fmt.Sprintf("Reduced deja-vu posting decode allocations #%d.", i),
			now.Add(-time.Duration(i+1)*time.Hour),
			[]string{"/home/huuh/Projects/deja-vu/internal/index/retrieval.go"}, nil, FacetRules{},
		))
	}

	// 2. Specific bigram "caveman mode" (5 web docs) + 12 unrelated "copy mode" / "dark mode" docs:
	// Asymmetric overlapCoeff previously swallowed all "mode" docs into #caveman-mode!
	for i := range 5 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("cm-%d", i), "gemini-web", "gemini-web",
			fmt.Sprintf("Ветвь • Ветвь • [artifact] Caveman mode terse prompt compression #%d", i),
			fmt.Sprintf("Caveman mode cuts token usage by 65 percent in case #%d.", i),
			now.Add(-time.Duration(i+1)*3*time.Hour), nil, nil, FacetRules{},
		))
	}
	unrelatedModeTopics := []string{
		"FFmpeg stream copy mode remuxing", "PostgreSQL standby recovery mode",
		"Systemd user linger mode", "Wayland fractional scaling mode",
		"Vim visual block mode", "Btrfs raid1 balance mode",
		"SSH controlmaster multiplexing mode", "Sqlite wal journal mode",
		"Nginx proxy buffering mode", "Wireguard persistent keepalive mode",
	}
	for i, title := range unrelatedModeTopics {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("um-%d", i), "ai-mode", "ai-mode",
			title, "Configured "+title+" cleanly.",
			now.Add(-time.Duration(i+5)*4*time.Hour), nil, nil, FacetRules{},
		))
	}

	// 3. Filler / smoke unigrams ("word", "говорит", "англ", "effect") + CLI "effectively" substring trap!
	for i := range 8 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("smoke-%d", i), "gemini-web", "gemini-web",
			fmt.Sprintf("Reply with the single word OK #%d", i),
			"OK",
			now.Add(-time.Duration(i+1)*time.Hour), nil, nil, FacetRules{},
		))
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("gov-%d", i), "gemini-web", "gemini-web",
			fmt.Sprintf("Что говорит автор по англ в чате #%d", i),
			"Перевод фразы на русский.",
			now.Add(-time.Duration(i+1)*time.Hour), nil, nil, FacetRules{},
		))
	}
	entries = append(entries, makeTopicTestEntry(
		"dsh-effectively", "deepseek", "Projects/dsh",
		"Evaluate plugin usefulness",
		"For how you work, this plugin is effectively useless in daily sessions.",
		now.Add(-15*time.Minute),
		[]string{"/home/huuh/Projects/dsh/plugin.ts"}, nil, FacetRules{},
	))

	cat := buildAutoTopics(entries, nil, FacetRules{}, now)

	// Verify #caveman-mode exists with exact 5 episodes (did NOT swallow the 10 unrelated "mode" docs!).
	cmTS, ok := cat.bySlug["caveman-mode"]
	if !ok {
		t.Fatalf("expected emergent 'caveman-mode', got %v", topicSlugList(cat.topics))
	}
	if cmTS.EpisodeCount != 5 {
		t.Fatalf("caveman-mode EpisodeCount = %d, want 5 (snowball bug!)", cmTS.EpisodeCount)
	}
	if strings.Contains(strings.ToLower(cmTS.Summary), "ветвь") || strings.Contains(strings.ToLower(cmTS.Summary), "[artifact]") {
		t.Fatalf("caveman-mode leaked repeated branch/[artifact] prefix: %q", cmTS.Summary)
	}

	// Verify junk unigrams never minted topics.
	for _, banned := range []string{"mode", "word", "govorit", "angl", "effect"} {
		if _, exists := cat.bySlug[banned]; exists {
			t.Fatalf("junk unigram %q minted an emergent topic", banned)
		}
	}

	// Verify ZERO duplicate non-empty summaries across all topics and zero cliffhangers!
	seenSummaries := make(map[string]string)
	for _, ts := range cat.topics {
		if ts.Summary == "" {
			continue
		}
		if strings.Contains(ts.Summary, "Why the earlier workers") || strings.Contains(ts.Summary, "Final Status") {
			t.Fatalf("topic %q picked cliffhanger heading as summary: %q", ts.Slug, ts.Summary)
		}
		if prevSlug, dup := seenSummaries[ts.Summary]; dup {
			t.Fatalf("duplicate summary %q stamped onto both #%s and #%s", ts.Summary, prevSlug, ts.Slug)
		}
		seenSummaries[ts.Summary] = ts.Slug
	}

	// 4. Verify anisotropic positive-cone DJV2 centroids do NOT merge two same-script English topics!
	writeCrv := func(dir, id, prefix, title, body string) {
		p := filepath.Join(dir, id+".crv")
		raw := fmt.Sprintf("---yaml\nid: \"%s:%s\"\nchat_id: %q\ntitle: %q\ncreated_at: %q\n---\n\n{#turn-1 date=%q}\n::: turn [#1 id=\"1\"]\n::: user\n%s\n:::\n::: model\n%s\n:::\n:::\n",
			prefix, id, id, title, now.Format(time.RFC3339), now.Format(time.RFC3339), title, body)
		if err := os.WriteFile(p, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		writeCrv(aiModeRoot, fmt.Sprintf("cone-en1-%d", i), "ai-mode",
			fmt.Sprintf("Melatonin dosage timing #%d", i), "Melatonin circadian phase response.")
		writeCrv(aiModeRoot, fmt.Sprintf("cone-en2-%d", i), "ai-mode",
			fmt.Sprintf("Nvme fstrim discard #%d", i), "Filesystem discard queue depth.")
		writeCrv(geminiWebRoot, fmt.Sprintf("cone-ru1-%d", i), "gemini-web",
			fmt.Sprintf("Дозировка мелатонина вечером #%d", i), "Циркадный отклик мелатонина.")
	}
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	const dim = 32
	coneSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)
		vecs := make([][]float32, len(req.Input))
		for i, s := range req.Input {
			low := strings.ToLower(s)
			// Shared strong positive cone on dim 0 (simulating omni-small-retrieval anisotropy > 0.85 raw cosine!)
			v := make([]float32, dim)
			v[0] = 3.0
			switch {
			case strings.Contains(low, "melatonin") || strings.Contains(low, "мелатонин"):
				v[1] = 1.0
			case strings.Contains(low, "nvme") || strings.Contains(low, "fstrim"):
				v[2] = 1.0
			default:
				v[3] = 1.0
			}
			vecs[i] = v
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": vecs})
	}))
	coneClient := &embed.Client{URL: coneSrv.URL, Model: "omni-small-retrieval", QueryPrefix: "Query: ", PassagePrefix: "Document: "}
	if _, err := embed.EmbedIndex(indexDir, coneClient, nil); err != nil {
		coneSrv.Close()
		t.Fatal(err)
	}
	coneSrv.Close()
	t.Setenv("DEJA_EMBED_URL", "off")
	_ = claudeRoot

	coneEng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = coneEng.Close() }()

	coneTopics := coneEng.Topics(TopicsRequest{Kind: "emergent"})
	if coneTopics.Total != 2 {
		t.Fatalf("expected mean-centered cross-script merge to produce 2 topics (melatonin EN+RU, nvme separate), got %d: %v",
			coneTopics.Total, topicSlugList(coneTopics.Topics))
	}
}

func TestSemanticFacetScopingSortDateDilutionAndDiversity(t *testing.T) {
	tmp, indexDir, claudeRoot, geminiWebRoot, _, _ := hermeticCarveDJV2Env(t)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	// 22 gemini-web sleep sessions + 1 claude sleep session (tests facet-scoped semantic rescue!).
	for i := range 22 {
		p := filepath.Join(geminiWebRoot, fmt.Sprintf("gw-sleep-%02d.crv", i))
		body := fmt.Sprintf("---yaml\nid: \"gemini:gwsleep%02d\"\nchat_id: \"gwsleep%02d\"\ntitle: \"Ночной кортизол заметка %d\"\ncreated_at: %q\n---\n\n{#turn-1 date=%q}\n::: turn [#1 id=\"1\"]\n::: user\nПочему просыпаюсь ночью кейс %d?\n:::\n::: model\nКортизол и гликоген печени влияют на сон %d.\n:::\n:::\n",
			i, i, i, now.Add(-time.Duration(i+1)*time.Hour).Format(time.RFC3339), now.Add(-time.Duration(i+1)*time.Hour).Format(time.RFC3339), i, i)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "claude-sleep-ru.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "claude-sleep-ru", "cwd": "/tmp/ai",
			"timestamp": now.Add(-30 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Протокол глубокого сна и мелатонина без пробуждений"},
		}),
	})

	// Exact code symbol session ("EGRESS_MODE") + 1-of-4 dilution noise session ("architecture" only).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-huuh-Projects-apinet", "egress-1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "egress-1", "cwd": "/home/huuh/Projects/apinet",
			"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Set EGRESS_MODE=warp in apinet"},
		}),
	})
	for i := range 7 {
		id := fmt.Sprintf("arch-noise-%d", i)
		writeJSONLLines(t, filepath.Join(claudeRoot, "-home-huuh-Projects-deja-vu", id+".jsonl"), []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": id, "cwd": "/home/huuh/Projects/deja-vu",
				"timestamp": now.Add(-time.Duration(i+1) * time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": "Clean hexagonal architecture refactor in Go"},
			}),
		})
	}

	// 3 duplicate shards of one thread + 1 distinct thread matching "melatonin circadian".
	for i := range 3 {
		id := fmt.Sprintf("shard-%d", i)
		writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", id+".jsonl"), []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": id, "cwd": "/tmp/ai",
				"timestamp": now.Add(-time.Duration(i+1) * time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": fmt.Sprintf("Branch • Circadian melatonin sleep protocol (%d)", i+1)},
			}),
		})
	}
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "distinct-sleep.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "distinct-sleep", "cwd": "/tmp/ai",
			"timestamp": now.Add(-4 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Circadian melatonin sleep darkness schedule"},
		}),
	})

	// Background noise sessions for MAD calibration.
	for i := range 20 {
		id := fmt.Sprintf("noise-bg-%02d", i)
		writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", id+".jsonl"), []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": id, "cwd": "/tmp/ai",
				"timestamp": now.Add(-time.Duration(i+40) * time.Hour).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": fmt.Sprintf("Sourdough hydration starter #%d", i)},
			}),
		})
	}

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	const dim = 48
	var embedQueryCalls atomic.Int64
	var delayMs atomic.Int64
	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)
		if len(req.Input) == 1 && strings.HasPrefix(req.Input[0], "Query: ") {
			embedQueryCalls.Add(1)
			if d := delayMs.Load(); d > 0 {
				time.Sleep(time.Duration(d) * time.Millisecond)
			}
		}
		data := make([]map[string]any, len(req.Input))
		for i, s := range req.Input {
			low := strings.ToLower(s)
			var vec []float32
			if strings.Contains(low, "кортизол") || strings.Contains(low, "глубокого сна") || strings.Contains(low, "insomnia") {
				vec = makeBasisUnitVec(dim, 2, int64(i)+10)
			} else {
				vec = makeBasisUnitVec(dim, 8+(i%35), int64(i)+200)
			}
			data[i] = map[string]any{"embedding": vec}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embedSrv.Close()

	client := &embed.Client{URL: embedSrv.URL, Model: "omni-small-retrieval", QueryPrefix: "Query: ", PassagePrefix: "Document: "}
	if _, err := embed.EmbedIndex(indexDir, client, nil); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.toml")
	if err := os.WriteFile(cfgPath, fmt.Appendf(nil, "[embed]\nurl = %q\nmodel = \"omni-small-retrieval\"\nquery_prefix = \"Query: \"\n", embedSrv.URL), 0o600); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{IndexDir: indexDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Empty facet pre-filter ("EGRESS_MODE +harness:qwen") & single-token code symbol ("EGRESS_MODE") -> 0 embed calls!
	if emptyFacet := eng.Search(SearchRequest{Query: "EGRESS_MODE +harness:qwen"}); emptyFacet.Total != 0 {
		t.Fatalf("expected 0 hits on +harness:qwen, got %d", emptyFacet.Total)
	}
	if codeRes := eng.Search(SearchRequest{Query: "EGRESS_MODE"}); codeRes.Total != 1 || codeRes.Episodes[0].ID != "egress-1" {
		t.Fatalf("EGRESS_MODE = %#v", codeRes.Episodes)
	}
	if embedQueryCalls.Load() != 0 {
		t.Fatalf("expected 0 embed HTTP calls on empty-facet + code-symbol queries, got %d", embedQueryCalls.Load())
	}

	// 2. Facet-scoped semantic rescue: +harness:claude rescues claude-sleep-ru despite 22 gemini-web episodes!
	claudeSleep := eng.Search(SearchRequest{Query: "insomnia nocturnal awakening +harness:claude"})
	if claudeSleep.Total == 0 || claudeSleep.Episodes[0].ID != "claude-sleep-ru" {
		t.Fatalf("facet-scoped semantic rescue failed: total=%d eps=%#v", claudeSleep.Total, claudeSleep.Episodes)
	}
	callsBeforeRepeat := embedQueryCalls.Load()
	_ = eng.Search(SearchRequest{Query: "insomnia nocturnal awakening"})
	if embedQueryCalls.Load() != callsBeforeRepeat {
		t.Fatal("expected semCosineCache / queryVecCache hit on facet toggle")
	}

	// 3. 4-word query drops 1-of-4 "architecture" coding noise AND decays duplicate shards so distinct-sleep ranks #2!
	multi := eng.Search(SearchRequest{Query: "circadian melatonin sleep architecture"})
	for _, ep := range multi.Episodes {
		if strings.HasPrefix(ep.ID, "arch-noise-") {
			t.Fatalf("1-of-4 lexical noise %q leaked into multi-word results!", ep.ID)
		}
	}
	if len(multi.Episodes) < 2 || multi.Episodes[1].ID != "distinct-sleep" {
		t.Fatalf("expected thread diversity decay to promote distinct-sleep to #2 ahead of duplicate shards, got %#v", multi.Episodes)
	}

	// 4. Sort=date when lexical matches exist excludes zero-keyword pure semantic neighbors.
	dateSorted := eng.Search(SearchRequest{Query: "insomnia circadian melatonin sleep", Sort: "date"})
	for _, ep := range dateSorted.Episodes {
		if slices.Equal(ep.ScoreReasons, []string{"semantic"}) {
			t.Fatalf("Sort=date leaked pure zero-keyword semantic neighbor %q when lexical hits exist", ep.ID)
		}
	}

	// 5. Strong-lexical 150ms probe timeout triggers async background warmer without tripping breaker,
	// and Close() drains bgWG + blocks post-Close ReloadIfStale from leaking mmaps!
	delayMs.Store(220)
	_ = eng.Search(SearchRequest{Query: "hexagonal architecture refactor"})
	if eng.isBreakerOpen(embedSrv.URL) {
		t.Fatal("strong-lexical probe timeout should not trip circuit breaker")
	}
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatal(err)
	}
	if eng.snapshot().vec != nil {
		t.Fatal("ReloadIfStale after Close() must not re-open DJV2 mmap")
	}
}

func TestSessionFocusCarveClipGraphLanesAndOpenGBEdgeCases(t *testing.T) {
	tmp, indexDir, claudeRoot, geminiWebRoot, _, _ := hermeticCarveDJV2Env(t)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	// 1. 540-turn marathon session to verify ?focus=320 retains turn 320 (±1) under maxSessionMessages=500.
	lines := make([]string, 0, 540)
	for i := range 540 {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		lines = append(lines, mustJSON(t, map[string]any{
			"type": role, "sessionId": "marathon-focus", "cwd": "/tmp/ai",
			"timestamp": now.Add(-time.Duration(540-i) * time.Second).Format(time.RFC3339),
			"message":   map[string]any{"role": role, "content": fmt.Sprintf("Turn body #%d", i)},
		}))
	}
	writeJSONLLines(t, filepath.Join(claudeRoot, "-tmp-ai", "marathon-focus.jsonl"), lines)

	// 2. >16 KB Carve .crv turn with trailing Sources: section -> clipMessageBodyForHarness preserves Sources:!
	longProse := strings.Repeat("Detailed metabolic explanation paragraph. ", 450)
	bigCrv := filepath.Join(geminiWebRoot, "bigsources123456.crv")
	bigCrvBody := fmt.Sprintf("---yaml\nid: \"gemini:bigsources123456\"\nchat_id: \"bigsources123456\"\ntitle: \"Ray Peat bioenergetics overview\"\ncreated_at: %q\n---\n\n{#turn-1 date=%q}\n::: turn [#1 id=\"1\"]\n::: user\nExplain Ray Peat thyroid notes\n:::\n::: model\n%s\n:::\n::: sources\n- [PubMed Reference](https://pubmed.ncbi.nlm.nih.gov/999/) `(pubmed.ncbi.nlm.nih.gov)` — Key citation\n:::\n:::\n",
		now.Format(time.RFC3339), now.Format(time.RFC3339), longProse)
	if err := os.WriteFile(bigCrv, []byte(bigCrvBody), 0o644); err != nil {
		t.Fatal(err)
	}

	topicsDir := filepath.Join(tmp, "topics")
	if err := os.MkdirAll(topicsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicsDir, "raypeat.md"), []byte("# TOPIC: raypeat\nTopic: raypeat\nDomain: research\nUpdated: 2026-11-20T00:00:00Z\n## 1. Context (C1)\nBioenergetics.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicsDir, "browser.md"), []byte("# TOPIC: browser\nTopic: browser\nDomain: tooling\nUpdated: 2026-11-20T00:00:00Z\n## 1. Context (C1)\nFirefox gb.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	eng, err := NewEngine(Config{IndexDir: indexDir, TopicsDir: topicsDir, ReadOnly: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	// Verify HTTP /api/session?focus=320 retains turn 320 AND /api/* 401/403/405 emit JSON errors!
	ts := httptest.NewServer(NewHandler(eng, ""))
	defer ts.Close()

	respFocus, err := http.Get(ts.URL + "/api/session?harness=claude&id=marathon-focus&focus=320")
	if err != nil {
		t.Fatal(err)
	}
	var sessFocus SessionResponse
	_ = json.NewDecoder(respFocus.Body).Decode(&sessFocus)
	_ = respFocus.Body.Close()
	if !sessFocus.MessagesCapped || !slices.ContainsFunc(sessFocus.Messages, func(m SessionMessage) bool { return m.TurnIndex == 320 }) {
		t.Fatalf("expected focus=320 to retain turn 320 in capped marathon session (capped=%v)", sessFocus.MessagesCapped)
	}
	if parseOptionalTurnIndex("") != -1 || parseOptionalTurnIndex("-5") != -1 || parseOptionalTurnIndex("abc") != -1 || parseOptionalTurnIndex("42") != 42 {
		t.Fatal("parseOptionalTurnIndex edge cases failed")
	}

	// Verify >16 KB Carve turn preserves trailing Sources: section!
	crvSess, ok, err := eng.Session("gemini-web", "bigsources123456", "pubmed")
	if err != nil || !ok || len(crvSess.Messages) < 2 {
		t.Fatalf("bigsources Session = (%v, %v)", ok, err)
	}
	if !strings.Contains(crvSess.Messages[1].Text, "\n\nSources:\n") || !strings.Contains(crvSess.Messages[1].Text, "pubmed.ncbi.nlm.nih.gov") {
		t.Fatalf("clipMessageBodyForHarness sliced off trailing Carve Sources: block!")
	}

	// Verify gemini-web did NOT emit fake repo:gemini-web facet and mapped onto topic:raypeat graph lane!
	for _, f := range crvSess.Facets {
		if f == "repo:gemini-web" {
			t.Fatalf("gemini-web session leaked fake %q facet: %v", f, crvSess.Facets)
		}
	}
	gr := eng.Graph(GraphRequest{Days: 30})
	foundTopicLane := false
	for _, lane := range gr.Lanes {
		if lane.ID == "repo:gemini-web" || lane.ID == "repo:tmp-ai" {
			t.Fatalf("graph leaked catch-all noise lane %q", lane.ID)
		}
		if lane.ID == "topic:raypeat" && lane.TopicSlug == "raypeat" {
			foundTopicLane = true
		}
	}
	if !foundTopicLane {
		t.Fatalf("expected topic:raypeat lane in Graph, got %#v", gr.Lanes)
	}

	// Verify JSON error uniformity on /api/* 405 & 403.
	postReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/topics", nil)
	postResp, err := ts.Client().Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	postBody, _ := io.ReadAll(postResp.Body)
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed || !strings.Contains(postResp.Header.Get("Content-Type"), "application/json") || !strings.Contains(string(postBody), `"error"`) {
		t.Fatalf("POST /api/topics expected JSON 405, got %d %s (%s)", postResp.StatusCode, postResp.Header.Get("Content-Type"), string(postBody))
	}

	// Verify display.go / episodes.go / topics.go / engine.go helpers:
	// numbered list "1. " not severed, git -C unwrapped, deja search filtered, dangling backtick stripped,
	// vault paths & foreign-repo gb cmds ignored by curated browser card, .jsonl.zstd & deepseek live dir!
	conclList := extractConclusion("--- Статус и проверка:\n1. First verified sentence with full detail. Second sentence.", nil, "Other")
	if !strings.Contains(conclList, "1. First verified sentence with full detail.") {
		t.Fatalf("numbered list severed by firstSentence: %q", conclList)
	}
	conclAbbrev := firstSentence("Configured service e.g. nginx proxy_buffering off for streaming. Extra tail.")
	if !strings.Contains(conclAbbrev, "for streaming.") {
		t.Fatalf("abbreviation severed by firstSentence: %q", conclAbbrev)
	}
	if cleanedCode := clipRunesCleanCode("Check `unclosed_identifier_name_here", 20); strings.Contains(cleanedCode, "`") {
		t.Fatalf("clipRunesCleanCode left dangling backtick: %q", cleanedCode)
	}
	cmds := rankDisplayCommands([]string{
		"deja search apinet",
		"git -C /home/huuh/Projects/deja-vu status -sb",
	}, nil, nil, 3)
	if !slices.Equal(cmds, []string{"git status -sb"}) {
		t.Fatalf("rankDisplayCommands = %v, want ['git status -sb'] without deja search noise", cmds)
	}

	browserCard := parseTopicMarkdown("browser", "# TOPIC: browser\nTopic: browser\nDomain: tooling\nUpdated: 2026-11-20T00:00:00Z\n", now)
	foreignQASess := makeTopicTestEntry("qa-deja", "antigravity", "Projects/deja-vu",
		"Verify unified serve UI", "All checks passed.", now,
		[]string{"/home/huuh/Projects/beanp/wiki/topics/browser.md", "/home/huuh/Documents/Notes/gorge/gemini/chat.crv"},
		[]string{"gb snap"}, FacetRules{})
	if entryMatchesTopic(foreignQASess, browserCard) {
		t.Fatal("foreign concrete repo running `gb snap` or reading wiki/topics/browser.md falsely matched #browser")
	}

	dsLiveDir := filepath.Join(tmp, "session-ds-live")
	if err := os.MkdirAll(dsLiveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if isPreservedFile(index.SessionMeta{Harness: "deepseek", Path: filepath.Join(dsLiveDir, "session.jsonl")}) {
		t.Fatal("live deepseek session-<uuid> directory must not be marked preserved when generation file rotated")
	}
	if !isPreservedFile(index.SessionMeta{Harness: "deepseek", Path: filepath.Join(tmp, "gone-ds-dir", "session.v4.jsonl.zstd")}) {
		t.Fatal("missing .jsonl.zstd in deleted deepseek dir should be marked preserved")
	}

	// Verify gorge.sock omits "domain" on loopback and falls back to xdg-open when {"ok": false}!
	sockPath := filepath.Join(tmp, "gb-edge.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	var sawDomainKey atomic.Bool
	returnOKFalse := atomic.Bool{}
	gbSrv := &http.Server{
		ReadHeaderTimeout: time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if r.URL.Path == "/tabs" {
				if _, has := body["domain"]; has {
					sawDomainKey.Store(true)
				}
				if returnOKFalse.Load() {
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": false})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok":   true,
					"tabs": []gbTab{{ID: 55, URL: "http://localhost:3080/?session=ds-loop"}},
				})
				return
			}
			if returnOKFalse.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}),
	}
	go func() { _ = gbSrv.Serve(ln) }()
	defer func() { _ = gbSrv.Close() }()

	var spawnedFallback atomic.Bool
	launcher := &DesktopLauncher{
		lookPath: lookPathInEnv,
		startCmd: func(_ *exec.Cmd) (int, error) {
			spawnedFallback.Store(true)
			return 1234, nil
		},
		environ:  func() []string { return []string{"DISPLAY=:0"} },
		homeDir:  func() string { return tmp },
		gbSocket: func() string { return sockPath },
		goos:     "linux",
	}
	openResp, err := launcher.Launch(t.Context(), LaunchSpec{
		Harness: "deepseek", ID: "ds-loop", ShortID: "ds-loop", Target: "browser",
		WebURL: "http://127.0.0.1:3080/?session=ds-loop",
	})
	if err != nil || openResp.Action != "focused" || sawDomainKey.Load() {
		t.Fatalf("loopback gorge.sock focus = (%+v, %v), sawDomain=%v", openResp, err, sawDomainKey.Load())
	}

	returnOKFalse.Store(true)
	openFallback, err := launcher.Launch(t.Context(), LaunchSpec{
		Harness: "deepseek", ID: "ds-loop", ShortID: "ds-loop", Target: "browser",
		WebURL: "http://127.0.0.1:3080/?session=ds-loop",
	})
	if err != nil || openFallback.Label != "opened in browser" || !spawnedFallback.Load() {
		t.Fatalf("expected ok:false from gorge.sock to fall back to xdg-open, got (%+v, %v, spawned=%v)",
			openFallback, err, spawnedFallback.Load())
	}

	// Additional helper & cache eviction branches for >=92.5% package coverage:
	// 1. semCosineCache LRU eviction & update-in-place.
	for i := range semCosineCacheCap + 5 {
		eng.putSemCosineCache(semCosineCacheEntry{key: fmt.Sprintf("sc-%03d", i), tau: 2.5})
	}
	eng.putSemCosineCache(semCosineCacheEntry{key: "sc-010", tau: 3.1})
	if gotSC, hitSC := eng.getSemCosineCache("sc-010"); !hitSC || gotSC.tau != 3.1 {
		t.Fatalf("semCosineCache update-in-place = (%+v, %v)", gotSC, hitSC)
	}

	// 2. clipMessageBodyForHarness with >6KB Sources: tail + non-Carve fallback.
	hugeSources := strings.Repeat("- [Ref](https://example.org/r) — note\n", 220)
	clippedHugeCrv := clipMessageBodyForHarness("gemini-web", strings.Repeat("Prose word ", 1800)+"\n\nSources:\n"+hugeSources, 16000)
	if !strings.Contains(clippedHugeCrv, "\n\nSources:\n") || !strings.HasSuffix(clippedHugeCrv, "[truncated]") {
		t.Fatalf("clippedHugeCrv = len %d", len(clippedHugeCrv))
	}
	if nonCrv := clipMessageBodyForHarness("claude", strings.Repeat("z", 1000), 200); !strings.HasSuffix(nonCrv, "[truncated]") {
		t.Fatalf("non-Carve clipMessageBodyForHarness = %q", nonCrv)
	}

	// 3. extractUserFallbackConclusion when assistant has no usable prose.
	userFb := extractUserFallbackConclusion([]model.Message{
		{Role: model.RoleUser, Text: "<deja-recall>echo</deja-recall>"},
		{Role: model.RoleUser, Text: "Explain circadian melatonin phase response curve in detail"},
		{Role: model.RoleAssistant, Text: "ok"},
	}, "Unrelated title")
	if !strings.Contains(userFb, "Explain circadian melatonin") {
		t.Fatalf("extractUserFallbackConclusion = %q", userFb)
	}

	// 4. Non-/api/ 405 & 403 branches + countCatalogTermDF file/cmd branches + quoted-phrase catalog score.
	postRoot, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/", nil)
	rRoot, err := ts.Client().Do(postRoot)
	if err != nil {
		t.Fatal(err)
	}
	_ = rRoot.Body.Close()
	if rRoot.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST / status = %d, want 405", rRoot.StatusCode)
	}
	evilRoot, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/", nil)
	evilRoot.Host = "evil.example.com"
	rEvilRoot, err := ts.Client().Do(evilRoot)
	if err != nil {
		t.Fatal(err)
	}
	_ = rEvilRoot.Body.Close()
	if rEvilRoot.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Host GET / status = %d, want 403", rEvilRoot.StatusCode)
	}

	dfEntries := []*catalogEntry{
		{touchedLow: []string{"/a/unique_file_tok.go"}},
		{cmdsLow: []string{"systemctl restart unique_cmd_tok"}},
	}
	dfMap := countCatalogTermDF(dfEntries, []string{"unique_file_tok", "unique_cmd_tok"})
	if dfMap["unique_file_tok"] != 1 || dfMap["unique_cmd_tok"] != 1 {
		t.Fatalf("countCatalogTermDF = %v", dfMap)
	}
	pqShortPhrase := ParseQuery(`"go"`, now, FacetRules{})
	if sc, _ := scoreEntry(&catalogEntry{titleLow: "go concurrency", meta: index.SessionMeta{Updated: now}}, nil, pqShortPhrase, now); sc <= 0 {
		t.Fatalf("short quoted phrase catalog score = %v, want > 0", sc)
	}

	// 5. Exercise urlEffectivePort, laneIDForEntry curated-vs-emergent specificity,
	// topicSlugForLane, and isCuratedDriftEpisode / isVaultOrTopicCardPath branches.
	uHTTPS, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1/x", nil)
	uHTTP, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/x", nil)
	if urlEffectivePort(uHTTPS.URL) != "443" || urlEffectivePort(uHTTP.URL) != "80" {
		t.Fatal("urlEffectivePort default scheme ports failed")
	}
	uOther := *uHTTP.URL
	uOther.Scheme = "ws"
	if urlEffectivePort(&uOther) != "" {
		t.Fatal("urlEffectivePort unknown scheme should be empty")
	}

	autoSnap := &catalogSnapshot{
		topics: []parsedTopic{{slug: "browser", aliases: []string{"browser"}}},
		autoTopics: &autoTopicCatalog{
			bySlug: map[string]TopicSummary{
				"umbrella": {Slug: "umbrella", Kind: "emergent", EpisodeCount: 50},
				"tight":    {Slug: "tight", Kind: "emergent", EpisodeCount: 6},
				"browser":  {Slug: "browser", Kind: "curated", EpisodeCount: 20},
			},
		},
	}
	entEmergent := &catalogEntry{primaryRepo: "tmp-ai", facetSet: map[string]bool{"topic:umbrella": true, "topic:tight": true}}
	if got := laneIDForEntry(entEmergent, autoSnap); got != "topic:tight" {
		t.Fatalf("laneIDForEntry emergent specificity = %q, want topic:tight", got)
	}
	entCurated := &catalogEntry{primaryRepo: "tmp-ai", facetSet: map[string]bool{"topic:tight": true, "topic:browser": true}}
	if got := laneIDForEntry(entCurated, autoSnap); got != "topic:browser" {
		t.Fatalf("laneIDForEntry curated priority = %q, want topic:browser", got)
	}
	if topicSlugForLane("repo:browser", autoSnap) != "browser" ||
		topicSlugForLane("repo:unknown", autoSnap) != "" ||
		topicSlugForLane("other:x", autoSnap) != "" ||
		topicSlugForLane("repo:browser", nil) != "" {
		t.Fatal("topicSlugForLane edge branches failed")
	}

	gemArchCard := parsedTopic{slug: "gemini-web", domain: "knowledge", updatedTime: now.Add(-24 * time.Hour)}
	webDrift := &catalogEntry{meta: index.SessionMeta{Harness: "gemini-web", Updated: now}}
	otherWeb := &catalogEntry{meta: index.SessionMeta{Harness: "ai-mode", Updated: now}}
	readOnlyCLI := &catalogEntry{meta: index.SessionMeta{Harness: "claude", Updated: now}, facetSet: map[string]bool{}}
	if !isCuratedDriftEpisode(webDrift, gemArchCard) || isCuratedDriftEpisode(otherWeb, gemArchCard) || isCuratedDriftEpisode(readOnlyCLI, gemArchCard) {
		t.Fatal("isCuratedDriftEpisode web/read-only branches failed")
	}
	if !isVaultOrTopicCardPath("/home/huuh/documents/notes/gorge/x.md", "gorge") ||
		isVaultOrTopicCardPath("/home/huuh/projects/carve/spec.crv", "carve") {
		t.Fatal("isVaultOrTopicCardPath branches failed")
	}
}

func TestWave5VerbatimPasteAndAsyncReload(t *testing.T) {
	_, dir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 27, 22, 0, 0, 0, time.UTC)
	topicsDir := t.TempDir()

	// Build a 14-turn target session modeled on 2beb7cf5: early mention of "sessions"
	// in Turn #0/#1, filler turns, and the exact 12-word advice deep in Turn #13
	// alongside a prose mention of "deja recall" and a trailing "déjà vu:" credit.
	targetLines := []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "2beb7cf5-2212-481a-91af-8807a103e442", "cwd": "/home/huuh/Projects/beanp",
			"timestamp": now.Add(-3 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "show me all active sessions in beanp"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "2beb7cf5-2212-481a-91af-8807a103e442", "cwd": "/home/huuh/Projects/beanp",
			"timestamp": now.Add(-179 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "assistant", "content": "Here are all the sessions behind the uncommitted files in beanp, split into active terminals and older sessions. " + strings.Repeat("status report line for active workspace check. ", 10)},
		}),
	}
	for i := 2; i < 13; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		targetLines = append(targetLines, mustJSON(t, map[string]any{
			"type": role, "sessionId": "2beb7cf5-2212-481a-91af-8807a103e442", "cwd": "/home/huuh/Projects/beanp",
			"timestamp": now.Add(-time.Duration(175-i) * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": role, "content": "inspecting workspace branch state and git worktree metadata"},
		}))
	}
	targetLines = append(targetLines, mustJSON(t, map[string]any{
		"type": "assistant", "sessionId": "2beb7cf5-2212-481a-91af-8807a103e442", "cwd": "/home/huuh/Projects/beanp",
		"timestamp": now.Add(-2 * time.Hour).Format(time.RFC3339),
		"message": map[string]any{
			"role": "assistant",
			"content": "Here are all the sessions behind the uncommitted files in `beanp`, split into active and historical groups. " +
				strings.Repeat("Workspace status verification completed across active terminals and repository checkouts. ", 8) +
				"\n\n> **Note:** If you prefer starting a fresh clean session to finish any of the older ones with a compact briefing instead of loading a 100-turn transcript, run `deja handoff 2beb7cf5 --to antigravity --exec` (and `deja recall` stays warm).\n\ndéjà vu: [antigravity] prior handoff pattern — reusing it.",
		},
	}))
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-huuh-Projects-beanp", "2beb7cf5-2212-481a-91af-8807a103e442.jsonl"), targetLines)

	// Noisy newer marathon session scattering words across touched files, user, and assistant turns.
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-huuh-Projects-beanp", "3fe13cf8-0000-4000-8000-000000000001.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "3fe13cf8-0000-4000-8000-000000000001", "cwd": "/home/huuh/Projects/beanp",
			"timestamp": now.Add(-20 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "starting investigation on clean cache"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "3fe13cf8-0000-4000-8000-000000000001", "cwd": "/home/huuh/Projects/beanp",
			"timestamp": now.Add(-19 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": "fresh build output looks ok"},
					map[string]any{"type": "tool_use", "id": "tu-edit", "name": "Write", "input": map[string]any{"file_path": "/tmp/ai/.scratch/a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f/single-session-prefer-finish.go", "content": "package p"}},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "3fe13cf8-0000-4000-8000-000000000001", "cwd": "/home/huuh/Projects/beanp",
			"timestamp": now.Add(-17 * time.Minute).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "prefer to finish this later in another session"},
		}),
	})

	// Compiler error session whose exact match lives in tool_result (RoleToolOutput).
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-huuh-Projects-app", "019e3bd5-ea7c-7e11-8000-000000000002.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "019e3bd5-ea7c-7e11-8000-000000000002", "cwd": "/home/huuh/Projects/app",
			"timestamp": now.Add(-3 * time.Hour).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "why does cargo check fail"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "019e3bd5-ea7c-7e11-8000-000000000002", "cwd": "/home/huuh/Projects/app",
			"timestamp": now.Add(-179 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu-cargo", "name": "Bash", "input": map[string]any{"command": "cargo check"}},
				},
			},
		}),
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "019e3bd5-ea7c-7e11-8000-000000000002", "cwd": "/home/huuh/Projects/app",
			"timestamp": now.Add(-178 * time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "tu-cargo", "content": "Compiling app v0.1.0\nerror[E0433]: cannot find module or crate `ort` in this scope\n --> src/main.rs:4:5"},
				},
			},
		}),
	})

	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{
		IndexDir:  dir,
		TopicsDir: topicsDir,
		ReadOnly:  true,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	// 1. SessionWithFocus keeps final credited assistant answer as non-work dialogue.
	sess, ok, err := eng.SessionWithFocus("claude", "2beb7cf5-2212-481a-91af-8807a103e442", "If you prefer starting a fresh clean session to finish any of", -1)
	if err != nil || !ok || sess.MessagesTotal < 12 {
		t.Fatalf("SessionWithFocus err=%v ok=%v total=%d", err, ok, sess.MessagesTotal)
	}
	wantTurn := sess.MessagesTotal - 1
	if sess.BestMatchedTurn != wantTurn || !slices.Contains(sess.DialogueMatchedTurns, wantTurn) {
		t.Fatalf("BestMatchedTurn=%d DialogueMatchedTurns=%v, want %d", sess.BestMatchedTurn, sess.DialogueMatchedTurns, wantTurn)
	}
	for _, m := range sess.Messages {
		if m.TurnIndex == wantTurn && m.IsWork {
			t.Fatal("final credited assistant answer was falsely marked IsWork=true")
		}
	}

	// 2. Unquoted 12-word paste AND wrapped st "| " paste rank 2beb7cf5 #1 with exact final-turn KWIC + contiguous highlight.
	for _, q := range []string{
		"If you prefer starting a fresh clean session to finish any of",
		"| Note: If you prefer starting a fresh clean\n| session to finish any of the older ones",
	} {
		sr := eng.Search(SearchRequest{Query: q, Limit: 10})
		if len(sr.Episodes) == 0 || sr.Episodes[0].ID != "2beb7cf5-2212-481a-91af-8807a103e442" {
			t.Fatalf("query %q top1 = %+v, want 2beb7cf5", q, sr.Episodes)
		}
		top := sr.Episodes[0]
		if !slices.Contains(top.ScoreReasons, "exact") {
			t.Fatalf("query %q reasons = %v, want exact", q, top.ScoreReasons)
		}
		if len(top.Snippets) == 0 || top.Snippets[0].TurnIndex != wantTurn {
			t.Fatalf("query %q snippets = %+v, want TurnIndex %d first", q, top.Snippets, wantTurn)
		}
		if !strings.Contains(strings.ToLower(top.Snippets[0].Text), "prefer starting a fresh clean session") {
			t.Fatalf("query %q snippet text missed pasted line: %q", q, top.Snippets[0].Text)
		}
		if len(top.Snippets[0].Highlights) == 0 {
			t.Fatalf("query %q missing snippet highlights", q)
		}
	}

	// 3. Exact compiler error in tool-output ranks #1 and surfaces tool-output snippet.
	errSR := eng.Search(SearchRequest{Query: "error[E0433]: cannot find module or crate `ort` in this scope", Limit: 5})
	if len(errSR.Episodes) == 0 || errSR.Episodes[0].ID != "019e3bd5-ea7c-7e11-8000-000000000002" {
		t.Fatalf("compiler error top1 = %+v, want 019e3bd5", errSR.Episodes)
	}
	if len(errSR.Episodes[0].Snippets) == 0 || !strings.Contains(errSR.Episodes[0].Snippets[0].Text, "E0433") {
		t.Fatalf("compiler error snippet = %+v", errSR.Episodes[0].Snippets)
	}

	// 4. Trigram-safe lexicalIndexQuery drops zero-trigram dashes/gutters ("18–22", "—", "│"),
	// and preserves >= 3-byte quoted phrases while buildKWICSnippet / clipMessageBody handle long spans.
	pqDash := ParseQuery(`│ миф — зрелости 18–22 "fresh clean"`, now, FacetRules{})
	lexQ := lexicalIndexQuery(pqDash)
	if strings.ContainsAny(lexQ, "│—–") || strings.Contains(lexQ, "18") || !strings.Contains(lexQ, `"fresh clean"`) {
		t.Fatalf("lexicalIndexQuery unexpected output: %q", lexQ)
	}
	longProse := strings.Repeat("intro filler words before target cluster ", 8) +
		"alpha beta gamma delta " +
		strings.Repeat("trailing context words after target cluster ", 10)
	kwicLong, _ := buildKWICSnippet(longProse, []string{"alpha", "beta", "gamma"}, nil)
	if !strings.Contains(kwicLong, "alpha beta gamma") || !strings.HasPrefix(kwicLong, "… ") || !strings.HasSuffix(kwicLong, " …") {
		t.Fatalf("buildKWICSnippet long window = %q", kwicLong)
	}
	phraseOnly := bestClusterSpan(foldRunes([]rune("hello quoted world")), nil, foldTermRunes([]string{"quoted world"}), nil)
	if !phraseOnly.exact || phraseOnly.start != 6 {
		t.Fatalf("bestClusterSpan phrase-only = %+v", phraseOnly)
	}
	if clipped := clipMessageBody(strings.Repeat("а", 9000), 100); !strings.HasSuffix(clipped, "… [truncated]") {
		t.Fatalf("clipMessageBody UTF-8 boundary = %q", clipped)
	}
	// Catalog-field literal span match + 1-term density cluster + headline-duplicate guard.
	titleHitSR := eng.Search(SearchRequest{Query: "show me all active sessions in beanp", Limit: 5})
	if len(titleHitSR.Episodes) == 0 || !slices.Contains(titleHitSR.Episodes[0].ScoreReasons, "exact") {
		t.Fatalf("catalog title exact match = %+v", titleHitSR.Episodes)
	}
	denseOneTerm := bestClusterSpan(foldRunes([]rune("alpha once "+strings.Repeat("filler words ", 25)+"alpha alpha alpha")), foldTermRunes([]string{"alpha"}), nil, nil)
	if denseOneTerm.start < 100 {
		t.Fatalf("1-term dense cluster did not move to dense cluster: %+v", denseOneTerm)
	}
	if bareSess, bareOK, bareErr := eng.Session("", "019e3bd5-ea7c-7e11-8000-000000000002", ""); bareErr != nil || !bareOK || bareSess.ID == "" {
		t.Fatalf("bare Session lookup ok=%v err=%v", bareOK, bareErr)
	}
	coldEng := &Engine{cfg: Config{IndexDir: dir, TopicsDir: topicsDir, ReadOnly: true, Now: func() time.Time { return now }}}
	if cErr := coldEng.TriggerReloadIfStaleAsync(); cErr != nil || coldEng.SessionCount() == 0 {
		t.Fatalf("cold TriggerReloadIfStaleAsync err=%v count=%d", cErr, coldEng.SessionCount())
	}
	_ = coldEng.Close()
	emptyEng, err := NewEngine(Config{IndexDir: t.TempDir(), ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if mEmpty := emptyEng.Meta(); mEmpty.HarnessColors == nil || mEmpty.TopicsAvailable == nil {
		t.Fatalf("empty Meta nil fields: %+v", mEmpty)
	}
	_ = emptyEng.Close()
	if noOcc := bestClusterSpan(foldRunes([]rune("hello world")), foldTermRunes([]string{"missing"}), foldTermRunes([]string{"hello"}), nil); !noOcc.exact || noOcc.start != 0 {
		t.Fatalf("bestClusterSpan occs==0 fallback = %+v", noOcc)
	}
	if turnRoleWeight(model.RoleCommand, false) <= turnRoleWeight(model.RoleEdit, false) || turnRoleWeight(model.RoleUser, true) != 0.15 {
		t.Fatal("turnRoleWeight ordering broken")
	}

	// 5. Hyphenated 36-char UUIDs never leak into topics_rail, /api/topics, or repo: facets.
	if !isBlockedEmergentRepo("a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f") || !isBlockedEmergentRepo("artifact-a70dbb4b-5bb1") {
		t.Fatal("UUID or artifact- slug was not blocked")
	}
	meta := eng.Meta()
	for _, item := range meta.TopicsRail {
		if strings.Contains(item.Slug, "a70dbb4b") {
			t.Fatalf("UUID leaked into topics_rail: %+v", item)
		}
	}

	// 6. Non-blocking TriggerReloadIfStaleAsync over HTTP + Close() race safety.
	ts := httptest.NewServer(NewHandler(eng, ""))
	defer ts.Close()
	if wErr := os.WriteFile(filepath.Join(topicsDir, "beanp.md"), []byte("# Beanp\n\nDomain: code\nUpdated: 2026-11-27\n\n## C1 Summary\nBeanp workstream.\n"), 0o600); wErr != nil {
		t.Fatal(wErr)
	}
	// Fire two back-to-back calls to exercise single-flight CompareAndSwap guard cleanly.
	_ = eng.TriggerReloadIfStaleAsync()
	resp, err := ts.Client().Get(ts.URL + "/api/meta")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/meta status = %d", resp.StatusCode)
	}
	deadline := time.Now().Add(2 * time.Second)
	reloaded := false
	for time.Now().Before(deadline) {
		if slices.Contains(eng.Meta().TopicsAvailable, "beanp") {
			reloaded = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !reloaded {
		t.Fatalf("async reload did not pick up new topic card: %v", eng.Meta().TopicsAvailable)
	}
	_ = eng.Close()
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("post-Close ReloadIfStale err = %v", err)
	}
	if err := eng.TriggerReloadIfStaleAsync(); err != nil {
		t.Fatalf("post-Close TriggerReloadIfStaleAsync err = %v", err)
	}
	crvPath := filepath.Join(t.TempDir(), "fallback.crv")
	if wErr := os.WriteFile(crvPath, []byte(";;; gemini-web | Sample Carve | https://gemini.google.com/app/abc\n\n>>>\nHello carve\n<<<\n\nAnswer from carve.\n"), 0o600); wErr != nil {
		t.Fatal(wErr)
	}
	if crvSess, crvOK, crvErr := emptyEng.loadSessionCached("s", "gemini-web", "missing-crv", crvPath); crvErr != nil || !crvOK || len(crvSess.Messages) == 0 {
		t.Fatalf("loadSessionCached .crv fallback ok=%v err=%v", crvOK, crvErr)
	}
	if countTermMatches("Привет мир и солнце", []string{"солнце"}, []string{"привет мир"}) < 2 {
		t.Fatal("non-ASCII phrase countTermMatches failed")
	}
	manyHits := make([]TurnHit, 120)
	for i := range manyHits {
		manyHits[i] = TurnHit{TurnIndex: i, Score: float64(i)}
	}
	if ds := downsampleTurnHits(manyHits, 10); len(ds) != 10 || ds[9].Score < ds[0].Score {
		t.Fatalf("downsampleTurnHits = %+v", ds)
	}
	if kwEmpty, _ := buildKWICSnippet("   ", []string{"x"}, nil); kwEmpty != "" {
		t.Fatalf("empty buildKWICSnippet = %q", kwEmpty)
	}
	if isHeadlineDuplicateTurn("", "hello", []string{"hello"}, nil, nil) || canonicalThreadDedupKey(&catalogEntry{titleLow: "short"}) != "" || topicsDirStamp("/nonexistent-topics-dir-xyz") != "" {
		t.Fatal("empty guard branches failed")
	}
}
