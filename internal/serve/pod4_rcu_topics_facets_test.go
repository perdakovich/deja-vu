package serve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/embed"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func TestPod4RCUConcurrentReloadSidecarReuseAndWarmSessionCache(t *testing.T) {
	tmp, indexDir, claudeRoot, _, _, _ := hermeticCarveDJV2Env(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	topicsDir := filepath.Join(tmp, "topics")
	if err := os.MkdirAll(topicsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeSess := func(id, text string, ts time.Time) {
		writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-deja-vu", id+".jsonl"), []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": id, "cwd": "/home/dev/Projects/deja-vu",
				"timestamp": ts.Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": text},
			}),
			mustJSON(t, map[string]any{
				"type": "assistant", "sessionId": id, "cwd": "/home/dev/Projects/deja-vu",
				"timestamp": ts.Add(time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "assistant", "content": "Completed " + text},
			}),
		})
	}
	for i := range 4 {
		writeSess(fmt.Sprintf("rcu-%d", i), fmt.Sprintf("Lockless RCU snapshot swap test #%d", i), now.Add(-time.Duration(i+2)*time.Hour))
	}
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	// Build a real DJV2 sidecar so we can verify prev.vec reuse across non-vector reloads.
	const dim = 32
	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"embedding": makeBasisUnitVec(dim, (i%dim)+1, int64(i+1))}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embedSrv.Close()

	embedClient := &embed.Client{URL: embedSrv.URL, Model: "omni-small-retrieval", QueryPrefix: "Query: ", PassagePrefix: "Document: "}
	if _, err := embed.EmbedIndex(indexDir, embedClient, nil); err != nil {
		t.Fatalf("embed.EmbedIndex: %v", err)
	}
	t.Setenv("DEJA_EMBED_URL", "off")

	eng, err := NewEngine(Config{
		IndexDir:  indexDir,
		TopicsDir: topicsDir,
		ReadOnly:  true,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	hBefore := eng.snapshot().vec
	if hBefore == nil || hBefore.isClosed() {
		t.Fatalf("expected open sidecarHandle before reload, got %#v", hBefore)
	}

	// Warm sessionCache with an unchanged session before reload.
	if sess, ok, err := eng.Session("claude", "rcu-0", ""); err != nil || !ok || len(sess.Messages) == 0 {
		t.Fatalf("initial Session(rcu-0) = (ok=%v, err=%v)", ok, err)
	}
	eng.cacheMu.Lock()
	cachedBefore := len(eng.sessionCache)
	eng.cacheMu.Unlock()
	if cachedBefore == 0 {
		t.Fatal("expected rcu-0 to populate sessionCache")
	}

	// Launch concurrent Search/Meta/Topics/Graph readers while reloading repeatedly under -race.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = eng.Search(SearchRequest{Query: "RCU snapshot", Limit: 10})
					_ = eng.Meta()
					_ = eng.Topics(TopicsRequest{Kind: "all", Sort: "activity"})
					_ = eng.Graph(GraphRequest{Days: 30, MaxLanes: 5, MaxNodes: 50})
				}
			}
		})
	}

	// Add a new session & topic card WITHOUT touching vectors.bin -> ReloadIfStale must:
	// (1) swap snapshot locklessly, (2) REUSE prev.vec, (3) preserve warm sessionCache for rcu-0!
	writeSess("rcu-added", "Added session during concurrent RCU reload", now.Add(-10*time.Minute))
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	cardPath := filepath.Join(topicsDir, "deja-vu.md")
	if err := os.WriteFile(cardPath, []byte("# TOPIC: deja-vu\nTopic: deja-vu\nDomain: code\nUpdated: 2026-11-27T00:00:00Z\n## 1. Context (C1)\nSession recall engine.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("ReloadIfStale: %v", err)
	}
	close(stop)
	wg.Wait()

	if eng.SessionCount() != 5 {
		t.Fatalf("SessionCount after reload = %d, want 5", eng.SessionCount())
	}
	hAfter := eng.snapshot().vec
	if hAfter != hBefore || hBefore.isClosed() {
		t.Fatalf("expected sidecarHandle to be reused when vecStamp unchanged (before=%p after=%p closed=%v)", hBefore, hAfter, hBefore.isClosed())
	}
	eng.cacheMu.Lock()
	cachedAfterIdx := len(eng.sessionCache)
	eng.cacheMu.Unlock()
	if cachedAfterIdx < cachedBefore {
		t.Fatalf("index-only ReloadIfStale wiped warm sessionCache: %d -> %d", cachedBefore, cachedAfterIdx)
	}

	// Policy change MUST clear sessionCache so withheld transcripts never linger in RAM.
	polPath := filepath.Join(tmp, "policy.json")
	if err := os.WriteFile(polPath, []byte(`{"activations":{"search":{"local":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := eng.ReloadIfStale(); err != nil {
		t.Fatalf("ReloadIfStale after policy change: %v", err)
	}
	eng.cacheMu.Lock()
	cachedAfterPol := len(eng.sessionCache)
	eng.cacheMu.Unlock()
	if cachedAfterPol != 0 {
		t.Fatalf("policy change did not clear sessionCache: len=%d", cachedAfterPol)
	}

	// Struct-literal Engine fallback (snap set, snapPtr nil) must continue working cleanly.
	literalEng := &Engine{snap: &catalogSnapshot{stamp: "lit"}}
	if got := literalEng.snapshot(); got == nil || got.stamp != "lit" {
		t.Fatalf("struct-literal Engine.snapshot() = %#v, want stamp=lit", got)
	}
}

func TestPod4AntigravityLineageWorkerCollapseAndGraphLaneUnification(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	uuid := "a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f"

	// 1. NormalizeAntigravityID + DefaultResumeResolver on swarm- and artifact- IDs.
	if got := NormalizeAntigravityID("swarm-" + uuid); got != uuid {
		t.Fatalf("NormalizeAntigravityID(swarm-uuid) = %q, want %q", got, uuid)
	}
	if got := NormalizeAntigravityID("artifact-" + uuid + "-audit-report"); got != uuid {
		t.Fatalf("NormalizeAntigravityID(artifact-uuid-slug) = %q, want %q", got, uuid)
	}
	if got := NormalizeAntigravityID("swarm-custom-worker"); got != "custom-worker" {
		t.Fatalf("NormalizeAntigravityID(swarm-custom-worker) = %q, want custom-worker", got)
	}
	cmd, webURL := DefaultResumeResolver("antigravity", "swarm-"+uuid, "")
	if cmd != "agy -r "+uuid || !strings.Contains(webURL, "cascadeId="+uuid) {
		t.Fatalf("DefaultResumeResolver(antigravity, swarm-uuid) = (%q, %q)", cmd, webURL)
	}

	// 2. isSpawnedSession detections: artifact-*, swarm-*, Kind swarm/artifact, PUPA, You are the **, [PEER AGENT MESSAGE.
	spawnedCases := []index.SessionMeta{
		{ID: "artifact-" + uuid + "-plan", Harness: "antigravity", Title: "Implementation Plan", SessionWatermark: index.SessionWatermark{Words: 200}},
		{ID: "swarm-" + uuid, Harness: "antigravity", Title: "Worker run", SessionWatermark: index.SessionWatermark{Words: 180}},
		{ID: "pod3-swarm", Harness: "antigravity", Kind: "swarm", Title: "Worker shard", SessionWatermark: index.SessionWatermark{Words: 100}},
		{ID: "pod3-art", Harness: "antigravity", Kind: "artifact", Title: "Plan artifact", SessionWatermark: index.SessionWatermark{Words: 100}},
		{ID: "senpi-1", Harness: "senpi", Title: "You are PUPA, the solver in a two-agent architecture", SessionWatermark: index.SessionWatermark{Words: 300}},
		{ID: "agy-role-1", Harness: "antigravity", Title: "You are the **Division I Lead** auditing serve", SessionWatermark: index.SessionWatermark{Words: 250}},
		{ID: "agy-peer-1", Harness: "antigravity", Title: "[PEER AGENT MESSAGE - NOT THE USER] status check", SessionWatermark: index.SessionWatermark{Words: 90}},
	}
	for _, m := range spawnedCases {
		if !isSpawnedSession(m) {
			t.Errorf("isSpawnedSession(%s / %q) = false, want true", m.ID, m.Title)
		}
	}
	// KindFork & promoted notes must NOT be collapsed as spawned.
	if isSpawnedSession(index.SessionMeta{ID: "artifact-" + uuid + "-fork", Harness: "antigravity", Kind: model.KindFork, Title: "User fork", SessionWatermark: index.SessionWatermark{Words: 120}}) {
		t.Fatal("KindFork should not be treated as spawned")
	}
	if isSpawnedSession(index.SessionMeta{ID: "swarm-" + uuid, Harness: "antigravity", Lifecycle: model.LifecycleAccepted, Title: "Promoted", SessionWatermark: index.SessionWatermark{Words: 120}}) {
		t.Fatal("lifecycle-promoted entry should not be treated as spawned")
	}

	// 3. buildLineage deterministically links artifact-* and swarm-* to coordinator <uuid> even with empty Parent.
	coord := buildCatalogEntry(index.SessionMeta{
		ID: uuid, Harness: "antigravity", Project: "tmp/ai",
		Title: "Coordinate deja-vu refactor", Started: now.Add(-2 * time.Hour), Updated: now.Add(-5 * time.Minute), SessionWatermark: index.SessionWatermark{Words: 900},
	}, index.SessionFact{})
	art := buildCatalogEntry(index.SessionMeta{
		ID: "artifact-" + uuid + "-plan", Harness: "antigravity", Project: "tmp/ai",
		Title: "Architecture plan", Started: now.Add(-90 * time.Minute), Updated: now.Add(-30 * time.Minute), SessionWatermark: index.SessionWatermark{Words: 400},
	}, index.SessionFact{})
	sw := buildCatalogEntry(index.SessionMeta{
		ID: "swarm-" + uuid, Harness: "antigravity", Project: "/tmp/ai/.scratch/" + uuid + "/wt/pod4-serve-rcu",
		Title: "Pod 4 worker", Started: now.Add(-80 * time.Minute), Updated: now.Add(-15 * time.Minute), SessionWatermark: index.SessionWatermark{Words: 500},
		SessionDerived: index.SessionDerived{Touched: []string{"/home/dev/Projects/.deja-wt/serve/internal/serve/engine.go"}},
	}, index.SessionFact{Commands: []index.SessionCommand{{Text: "ssh jenkem systemctl status deja"}}})

	entries := []*catalogEntry{coord, art, sw}
	buildLineage(entries)
	if art.parentKey != coord.key || art.collapsedUnder != coord.key {
		t.Fatalf("artifact lineage = (parent=%q, collapsed=%q), want %q", art.parentKey, art.collapsedUnder, coord.key)
	}
	if sw.parentKey != coord.key || sw.collapsedUnder != coord.key {
		t.Fatalf("swarm lineage = (parent=%q, collapsed=%q), want %q", sw.parentKey, sw.collapsedUnder, coord.key)
	}
	if len(coord.childEntries) != 2 {
		t.Fatalf("coord.childEntries = %d, want 2", len(coord.childEntries))
	}

	// 4. Child facet rollup onto parent coordinator (repo:deja-vu, host:jenkem, lang:go, kind:edits).
	effMeta, effCmds := rollupChildSignalsForFacets(coord)
	coordFacets, coordRepo := extractSessionFacets(effMeta, effCmds, coord.isSpawned, coord.isPreserved, len(coord.childEntries), FacetRules{})
	if coordRepo != "deja-vu" {
		t.Fatalf("rolled-up coordinator primaryRepo = %q, want deja-vu", coordRepo)
	}
	for _, want := range []string{"repo:deja-vu", "host:jenkem", "lang:go", "kind:edits", "kind:swarm"} {
		if !slices.Contains(coordFacets, want) {
			t.Errorf("rolled-up coordinator facets %v missing %q", coordFacets, want)
		}
	}
	if slices.Contains(coordFacets, "repo:tmp-ai") {
		t.Errorf("blocked repo:tmp-ai leaked into coordinator facets: %v", coordFacets)
	}

	// 5. Graph() duplicate lane unification (repo:apinet + topic:apinet -> single repo:apinet lane) + as_of: cutoff + artifact/swarm lineage edges.
	eRepo := makeTopicTestEntry("api-repo", "claude", "Projects/apinet",
		"Fix apinet relay", "Fixed relay", now.AddDate(0, 0, -5),
		[]string{"/home/dev/Projects/apinet/main.go"}, nil, FacetRules{})
	eTopicOnly := makeTopicTestEntry("api-topic", "ai-mode", "",
		"How does apinet gateway route streaming?", "Apinet routing overview", now.AddDate(0, 0, -4),
		nil, nil, FacetRules{})
	eTopicOnly.facetSet["topic:apinet"] = true
	eFuture := makeTopicTestEntry("api-future", "claude", "Projects/apinet",
		"Later apinet change", "Done", now.AddDate(0, 0, -1),
		[]string{"/home/dev/Projects/apinet/relay.go"}, nil, FacetRules{})

	// Assign facets on coord/art/sw for graph lineage test.
	coord.facets, coord.primaryRepo = coordFacets, coordRepo
	coord.facetSet = map[string]bool{}
	for _, f := range coordFacets {
		coord.facetSet[f] = true
	}

	snap := &catalogSnapshot{
		entries: []*catalogEntry{eFuture, coord, art, sw, eTopicOnly, eRepo},
		topics:  []parsedTopic{{slug: "apinet", aliases: []string{"apinet"}}},
		autoTopics: &autoTopicCatalog{
			bySlug: map[string]TopicSummary{
				"apinet": {Slug: "apinet", Kind: "curated", EpisodeCount: 3},
			},
		},
	}
	eng := &Engine{
		cfg:  Config{Now: func() time.Time { return now }},
		snap: snap,
	}

	// Without as_of, both eRepo and eTopicOnly land in ONE unified "repo:apinet" lane (never split into topic:apinet).
	gr := eng.Graph(GraphRequest{Days: 30, MaxLanes: 10, MaxNodes: 50, IncludeSpawned: true})
	apinetLanes := 0
	for _, lane := range gr.Lanes {
		if lane.ID == "topic:apinet" {
			t.Fatalf("duplicate topic:apinet swimlane was not unified into repo:apinet: %+v", gr.Lanes)
		}
		if lane.ID == "repo:apinet" {
			apinetLanes++
			if lane.Count != 3 {
				t.Fatalf("unified repo:apinet lane Count = %d, want 3 (2 repo + 1 topic)", lane.Count)
			}
		}
	}
	if apinetLanes != 1 {
		t.Fatalf("expected 1 unified repo:apinet lane, got %d (%+v)", apinetLanes, gr.Lanes)
	}
	// Verify lineage edges from coordinator -> artifact & swarm children exist when IncludeSpawned=true.
	lineageTargets := map[string]bool{}
	for _, edge := range gr.Edges {
		if edge.Kind == "lineage" && edge.FromID == uuid {
			lineageTargets[edge.ToID] = true
		}
	}
	if !lineageTargets["artifact-"+uuid+"-plan"] || !lineageTargets["swarm-"+uuid] {
		t.Fatalf("missing coordinator -> artifact/swarm lineage edges: %+v", gr.Edges)
	}

	// Graph honors as_of: cutoff (2026-11-25 excludes eFuture on 2026-11-27 and coord on 2026-11-28).
	grAsOf := eng.Graph(GraphRequest{Query: "as_of:2026-11-25", Days: 30, MaxLanes: 10, MaxNodes: 50})
	for _, node := range grAsOf.Nodes {
		if node.ID == "api-future" || node.ID == uuid {
			t.Fatalf("Graph(as_of:2026-11-25) leaked newer node %q (%s)", node.ID, node.Updated)
		}
	}
	if len(grAsOf.Nodes) != 2 {
		t.Fatalf("Graph(as_of:2026-11-25) nodes = %d, want 2 (api-repo, api-topic)", len(grAsOf.Nodes))
	}
}

func TestPod4WorktreeNormalizationWorkspaceFilterTopicFacetStampAndAsOf(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	// 1. Worktree & scratch-clone normalization.
	wtPaths := []string{
		"/home/dev/Projects/.deja-wt/serve/internal/serve/topics_auto.go",
		"/tmp/ai/.scratch/a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f/wt/pod4-serve-rcu/internal/serve/engine.go",
		"/tmp/ai/.scratch/xyz/wt/custom-branch/internal/embed/rerank.go",
		"/mnt/nfs/huuh/tmp/ai/deja-vu-inspect/cmd/deja/main.go",
		"/tmp/ai/logovo-deja/internal/index/store.go",
	}
	for _, p := range wtPaths {
		repos := extractReposFromPaths([]string{p})
		if !slices.Equal(repos, []string{"deja-vu"}) {
			t.Errorf("extractReposFromPaths(%q) = %v, want [deja-vu]", p, repos)
		}
	}
	if got := extractReposFromPaths([]string{"/home/dev/Projects/.apinet-wt/quota/main.go"}); !slices.Equal(got, []string{"apinet"}) {
		t.Fatalf("generic .<repo>-wt path = %v, want [apinet]", got)
	}
	for _, proj := range []string{
		"/home/dev/Projects/.deja-wt/serve",
		"Projects/.deja-wt/serve",
		"/tmp/ai/.scratch/abc/wt/pod1-djv3-mmap",
		"/tmp/ai/deja-vu-inspect",
		"/tmp/ai/logovo-deja",
	} {
		if got := repoSlugFromProject(proj); got != "deja-vu" {
			t.Errorf("repoSlugFromProject(%q) = %q, want deja-vu", proj, got)
		}
	}

	// 2. Umbrella workspace roots emit kind:workspace and NEVER emit blocked pseudo-repos.
	for _, proj := range []string{"tmp/ai", "/home/dev", "tmp"} {
		facets, primary := extractSessionFacets(index.SessionMeta{ID: "ws", Harness: "claude", Project: proj}, nil, false, false, 0, FacetRules{})
		if primary != "" {
			t.Errorf("workspace project %q set primaryRepo = %q, want empty", proj, primary)
		}
		if !slices.Contains(facets, "kind:workspace") {
			t.Errorf("workspace project %q missing kind:workspace in %v", proj, facets)
		}
		for _, f := range facets {
			if strings.HasPrefix(f, "repo:") {
				t.Errorf("workspace project %q leaked blocked repo facet %q", proj, f)
			}
		}
	}
	// Web harness with empty Project (Pod 3 contract) must NOT emit kind:workspace.
	webFacets, webRepo := extractSessionFacets(index.SessionMeta{ID: "w1", Harness: "gemini-web", Project: ""}, nil, false, false, 0, FacetRules{})
	if webRepo != "" || slices.Contains(webFacets, "kind:workspace") {
		t.Fatalf("web harness facets = (%q, %v), must not emit repo or kind:workspace", webRepo, webFacets)
	}

	// 3. ParseQuery as_of: and until: formats (YYYY-MM-DD sets end-of-day 23:59:59.999999999Z).
	pqDay := ParseQuery("deja as_of:2026-11-20 +repo:deja-vu", now, FacetRules{})
	wantEOD := time.Date(2026, 11, 20, 23, 59, 59, 999999999, time.UTC)
	if pqDay.AsOfRaw != "2026-11-20" || !pqDay.AsOfTime.Equal(wantEOD) || pqDay.FreeText != "deja" {
		t.Fatalf("as_of:YYYY-MM-DD = (%q, %v, free=%q), want EOD %v", pqDay.AsOfRaw, pqDay.AsOfTime, pqDay.FreeText, wantEOD)
	}
	pqRFC := ParseQuery("until:2026-11-20T15:30:00Z test", now, FacetRules{})
	wantRFC := time.Date(2026, 11, 20, 15, 30, 0, 0, time.UTC)
	if pqRFC.AsOfRaw != "2026-11-20T15:30:00Z" || !pqRFC.AsOfTime.Equal(wantRFC) {
		t.Fatalf("until:RFC3339 = (%q, %v), want %v", pqRFC.AsOfRaw, pqRFC.AsOfTime, wantRFC)
	}
	for _, tc := range []struct {
		raw  string
		want time.Time
	}{
		{"as_of:24h", now.Add(-24 * time.Hour)},
		{"until:7d", now.AddDate(0, 0, -7)},
		{"as_of:2w", now.AddDate(0, 0, -14)},
		{"until:1m", now.AddDate(0, -1, 0)},
	} {
		got := ParseQuery(tc.raw, now, FacetRules{})
		if !got.AsOfTime.Equal(tc.want) {
			t.Errorf("ParseQuery(%q).AsOfTime = %v, want %v", tc.raw, got.AsOfTime, tc.want)
		}
	}

	// 4. buildAutoTopics stamps "topic:<slug>" into BOTH ent.facetSet AND ent.facets slice!
	var entries []*catalogEntry
	for i := range 4 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("dv-%d", i), "antigravity", "/home/dev/Projects/.deja-wt/serve",
			fmt.Sprintf("Optimize deja-vu RCU #%d", i),
			fmt.Sprintf("Shipped RCU fix #%d.", i),
			now.Add(-time.Duration(i+1)*time.Hour),
			[]string{"/home/dev/Projects/.deja-wt/serve/internal/serve/engine.go"},
			[]string{"go test ./internal/serve/..."}, FacetRules{},
		))
	}
	cat := buildAutoTopics(entries, nil, FacetRules{}, now)
	if _, ok := cat.bySlug["deja-vu"]; !ok {
		t.Fatalf("expected emergent topic deja-vu from .deja-wt worktrees, got %v", topicSlugList(cat.topics))
	}
	if !slices.Contains(entries[0].facets, "topic:deja-vu") {
		t.Fatalf("ent.facets = %v missing stamped topic:deja-vu", entries[0].facets)
	}
}

func TestPod4CredentialScrubbingRussianStemmerAndTopicsGuards(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	// 1. SECURITY REGRESSION: knowledge_vault conversational RU/EN credentials must NEVER leak.
	secretPass := "SuperS3cretPass99!"
	secretUser := "will"
	var vaultEntries []*catalogEntry
	for i := range 4 {
		vaultEntries = append(vaultEntries, makeTopicTestEntry(
			fmt.Sprintf("kv-%d", i), "claude", "Projects/knowledge_vault",
			fmt.Sprintf("Настройка knowledge_vault #%d — **Вход по логину + паролю**: `%s` / `%s`", i, secretUser, secretPass),
			fmt.Sprintf("Что это даёт клиенту: - **Вход по логину + паролю**: `%s` / `%s` - **Вход по почте + паролю**: `admin@vault.local` / `EmailPass77!`, пароль: MyP@ss1234, password: S3cretVal99! Токен a70dbb4b9988aabb.", secretUser, secretPass),
			now.Add(-time.Duration(i+1)*time.Hour),
			[]string{"/home/dev/Projects/knowledge_vault/app.py"}, nil, FacetRules{},
		))
	}
	vaultCat := buildAutoTopics(vaultEntries, nil, FacetRules{}, now)
	kvTS, ok := vaultCat.bySlug["knowledge_vault"]
	if !ok {
		t.Fatalf("expected knowledge_vault topic, got %v", topicSlugList(vaultCat.topics))
	}
	for _, field := range []string{kvTS.Summary, kvTS.LatestConclusion, strings.Join(kvTS.SignatureTerms, " ")} {
		low := strings.ToLower(field)
		for _, leaked := range []string{"supers3cretpass99", "emailpass77", "admin@vault.local", "myp@ss1234", "s3cretval99", "a70dbb4b9988aabb", "will /", "`will`"} {
			if strings.Contains(low, leaked) {
				t.Fatalf("SECURITY LEAK: %q found in topic field %q", leaked, field)
			}
		}
	}
	for _, st := range kvTS.SignatureTerms {
		if strings.Contains(strings.ToLower(st), "redacted") {
			t.Fatalf("SignatureTerms leaked redacted marker: %v", kvTS.SignatureTerms)
		}
	}
	// Benign boolean/placeholder values after password:/secret: must stay intact.
	if got := redactMask("config password: false, secret: null"); !strings.Contains(got, "password: false") || !strings.Contains(got, "secret: null") {
		t.Fatalf("benign credential placeholders over-redacted: %q", got)
	}
	// Additional login/pass and URL user:pass@host shapes must be scrubbed.
	if got := redactMask("login: alice pass: TrickyPass99! url https://bob:MyUrlPass88@example.com/db"); strings.Contains(got, "TrickyPass99") || strings.Contains(got, "MyUrlPass88") {
		t.Fatalf("login/pass or URL credentials leaked: %q", got)
	}
	// High-entropy password token without label still blocked from tokenizeTopicText.
	if toks := tokenizeTopicText(strings.ToLower("Vault entry SuperS3cretPass99 deadbeef01 windows11")); slices.Contains(toks, "supers3cretpass99") || slices.Contains(toks, "deadbeef01") || !slices.Contains(toks, "windows11") {
		t.Fatalf("tokenizeTopicText secret/tech filter mismatch: %v", toks)
	}

	// 2. Russian stemmer inflections + English plural lemmatization.
	ruGroups := [][]string{
		{"щитовидная", "щитовидной", "щитовидную", "щитовидные"},
		{"железа", "железы", "железе", "железу", "железой"},
		{"температура", "температуры", "температуре", "температуру", "температурой"},
		{"гормон", "гормона", "гормоны", "гормонов", "гормонами"},
		{"память", "памяти", "памятью"},
		{"усталость", "усталости"},
		{"квантовая", "квантовой"},
		{"гравитация", "гравитации", "гравитацией"},
	}
	for _, grp := range ruGroups {
		want := foldClusterToken(grp[0])
		for _, w := range grp[1:] {
			if got := foldClusterToken(w); got != want {
				t.Errorf("Russian stem mismatch: foldClusterToken(%q)=%q != foldClusterToken(%q)=%q", w, got, grp[0], want)
			}
		}
	}
	// Inflected Cyrillic research corpus clusters into ONE topic even when every title uses a different Russian case!
	ruInflectedTitles := []string{
		"Щитовидная железа и базальный метаболизм",
		"Функция щитовидной железы при стрессе",
		"Как поддержать щитовидную железу питанием",
		"Анализы щитовидной железы и пульс",
		"Щитовидная железа утренние измерения",
	}
	var ruEntries []*catalogEntry
	for i, title := range ruInflectedTitles {
		ruEntries = append(ruEntries, makeTopicTestEntry(
			fmt.Sprintf("ru-inf-%d", i), "gemini-web", "",
			title, "Обсуждение физиологии щитовидной железы.",
			now.Add(-time.Duration(i+1)*time.Hour), nil, nil, FacetRules{},
		))
	}
	ruCat := buildAutoTopics(ruEntries, nil, FacetRules{}, now)
	foundThyroid := false
	for _, ts := range ruCat.topics {
		if strings.Contains(ts.Slug, "shchitovidn") {
			foundThyroid = true
			if ts.EpisodeCount != 5 {
				t.Fatalf("inflected RU topic EpisodeCount = %d, want 5 (%+v)", ts.EpisodeCount, ts)
			}
		}
	}
	if !foundThyroid {
		t.Fatalf("expected Russian stemmer to discover inflected thyroid topic, got %v", topicSlugList(ruCat.topics))
	}

	// English plural folding + exceptions.
	pluralPairs := [][2]string{
		{"agents", "agent"},
		{"languages", "language"},
		{"models", "model"},
		{"bots", "bot"},
		{"prompts", "prompt"},
		{"servers", "server"},
		{"sessions", "session"},
		{"proxies", "proxy"},
		{"caches", "cache"},
		{"windows", "windows"},
		{"devops", "devops"},
		{"k8s", "k8s"},
		{"series", "series"},
		{"mars", "mars"},
		{"status", "status"},
		{"process", "process"},
	}
	for _, p := range pluralPairs {
		if got := foldClusterToken(p[0]); got != p[1] {
			t.Errorf("foldClusterToken(%q) = %q, want %q", p[0], got, p[1])
		}
	}

	// 3. topics.go: max(headerUpdated, mtime), vault path self-match guard, and C4 session/subproj harvesting.
	headerT := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	newerMtime := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	win7Card := parseTopicMarkdown("windows7", `# TOPIC: windows7
Topic: windows7
Domain: infra
Updated: 2026-11-10T00:00:00Z

## 1. Context (C1)
Retro Windows 7 gaming rig.

## 4. Connections & Canonical Pointers (C4)
- Launcher: /mnt/nfs/huuh/tmp/ai/windows7/launcher.py
- Proxy helper: /home/dev/Projects/beanp/src/agyctl/proxy.py
- Canonical session: conversation://260d68ab-9106-48ef-8f4c-e9c35360d67c
- Debug session: session://ee65fd96-1111-2222-3333-444455556666
`, newerMtime)

	if !win7Card.updatedTime.Equal(newerMtime) {
		t.Fatalf("parseTopicMarkdown updatedTime = %v, want max(header=%v, mtime=%v) = %v", win7Card.updatedTime, headerT, newerMtime, newerMtime)
	}
	if !slices.Contains(win7Card.c4Repos, "windows7") || !slices.Contains(win7Card.c4Repos, "agyctl") {
		t.Fatalf("c4Repos = %v, want windows7 and agyctl", win7Card.c4Repos)
	}
	if !slices.Contains(win7Card.c4Sessions, "260d68ab-9106-48ef-8f4c-e9c35360d67c") ||
		!slices.Contains(win7Card.c4Sessions, "ee65fd96-1111-2222-3333-444455556666") {
		t.Fatalf("c4Sessions = %v, want both conversation:// and session:// IDs", win7Card.c4Sessions)
	}

	// Self-match guard: editing wiki/topics/windows7.md MUST NOT match topic:windows7 via titleLow or settledLow!
	selfRef := makeTopicTestEntry("edit-card", "antigravity", "Projects/beanp",
		"topic /home/dev/Projects/beanp/wiki/topics/windows7.md check",
		"Updated /home/dev/Projects/beanp/wiki/topics/windows7.md frontmatter.",
		now, []string{"/home/dev/Projects/beanp/wiki/topics/windows7.md"}, nil, FacetRules{})
	if entryMatchesTopic(selfRef, win7Card) {
		t.Fatal("session referencing /wiki/topics/windows7.md self-matched topic:windows7")
	}

	// C4 canonical session ID match & /beanp/src/agyctl/ path match!
	c4SessHit := makeTopicTestEntry("260d68ab-9106-48ef-8f4c-e9c35360d67c", "antigravity", "tmp/ai",
		"Debug retro GPU driver", "Done.", now, nil, nil, FacetRules{})
	if !entryMatchesTopic(c4SessHit, win7Card) {
		t.Fatal("C4 conversation:// session did not match windows7 topic")
	}
	agySubprojHit := makeTopicTestEntry("agy-sub-1", "claude", "Projects/beanp",
		"Refactor failover pool", "Updated pool.", now,
		[]string{"/home/dev/Projects/beanp/src/agyctl/pool.py"}, nil, FacetRules{})
	if !entryMatchesTopic(agySubprojHit, win7Card) {
		t.Fatal("C4 /beanp/src/agyctl/ pointer did not match entry touching agyctl")
	}
}

func TestPod4StandaloneRememberNotesAndDedupe(t *testing.T) {
	tmp, indexDir, _ := hermeticServeEnv(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	// Write 2 standalone `deja remember` notes (1 allowed local, 1 imported denied by policy) + 1 promoted note.
	if err := sources.AppendNote("Projects/deja-vu", "Always pass --noproxy '*' -4 for local probes\nSecond line detail", now.Add(-2*time.Hour)); err != nil {
		t.Fatalf("AppendNote local: %v", err)
	}
	if err := sources.AppendNote("imported:peer/secret", "Secret imported remember note", now.Add(-time.Hour)); err != nil {
		t.Fatalf("AppendNote imported: %v", err)
	}
	if err := sources.AppendPromotedSourced("Projects/deja-vu", "RCU swap decision", "Build snapshot outside e.mu", "claude:s1", model.LifecycleAccepted, []string{"serve"}, now.Add(-3*time.Hour), now); err != nil {
		t.Fatalf("AppendPromotedSourced: %v", err)
	}

	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	// Deny imported notes via policy file.
	polPath := filepath.Join(tmp, "policy.json")
	if err := os.WriteFile(polPath, []byte(`{"activations":{"search":{"imported":false}}}`), 0o600); err != nil {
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
	defer func() { _ = eng.Close() }()

	// Case 1: Both notes.jsonl AND indexed deja-* session are visible -> MUST deduplicate (1 promoted + 1 remembered = 2, NOT 3!).
	nr := eng.NotesAndRecalls()
	if nr.TotalNotes != 2 {
		t.Fatalf("TotalNotes with both notes.jsonl and index = %d (notes=%+v), want 2 (zero double-count)", nr.TotalNotes, nr.Notes)
	}
	if nr.NotesWithheld != 1 {
		t.Fatalf("NotesWithheld = %d, want 1 (imported standalone note denied)", nr.NotesWithheld)
	}
	foundRemembered := false
	for _, n := range nr.Notes {
		if n.State == "remembered" && strings.Contains(n.Text, "--noproxy") && strings.Contains(n.Title, "--noproxy") {
			foundRemembered = true
		}
	}
	if !foundRemembered {
		t.Fatalf("standalone remembered note missing from /api/notes: %+v", nr.Notes)
	}

	// Case 2: Hide notes.jsonl (simulating locked/missing personal file) -> indexed deja-* session STILL surfaces the remembered note!
	t.Setenv("DEJA_NOTES_FILE", filepath.Join(tmp, "missing-or-locked-notes.jsonl"))
	nrIndexedOnly := eng.NotesAndRecalls()
	if nrIndexedOnly.TotalNotes != 1 || nrIndexedOnly.Notes[0].State != "remembered" || !strings.Contains(nrIndexedOnly.Notes[0].Text, "--noproxy") {
		t.Fatalf("indexed-only standalone note fallback failed: %+v", nrIndexedOnly)
	}
}
