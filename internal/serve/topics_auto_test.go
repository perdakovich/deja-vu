package serve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
)

func makeTopicTestEntry(id, harness, project, title, settled string, updated time.Time, touched, cmds []string, rules FacetRules) *catalogEntry {
	meta := index.SessionMeta{
		ID:               id,
		Harness:          harness,
		Project:          project,
		Title:            title,
		Started:          updated.Add(-20 * time.Minute),
		Updated:          updated,
		SessionWatermark: index.SessionWatermark{Words: 420},
		SessionDerived:   index.SessionDerived{Settled: settled, Touched: touched},
	}
	fact := index.SessionFact{}
	for _, c := range cmds {
		fact.Commands = append(fact.Commands, index.SessionCommand{Text: c})
	}
	ent := buildCatalogEntry(meta, fact)
	facets, primaryRepo := extractSessionFacets(ent.meta, ent.commands, ent.isSpawned, ent.isPreserved, len(ent.childEntries), rules)
	ent.facets = facets
	ent.primaryRepo = primaryRepo
	ent.facetSet = make(map[string]bool, len(facets))
	for _, f := range facets {
		ent.facetSet[f] = true
	}
	return ent
}

func TestCuratedGeminiWebFalsePositiveFixAndAliases(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	geminiCard := parseTopicMarkdown("gemini-web", `# TOPIC: gemini-web
Topic: gemini-web
Domain: knowledge
Updated: 2026-11-10T00:00:00Z
Aliases: hnvqhb, batchexecute

## 1. Context (C1)
Reverse-engineered Gemini Web archiver using batchexecute RPC.

## 4. Connections & Canonical Pointers (C4)
- Sibling Topics: carve, gorge
- Archiver repo: /home/dev/Projects/gemini-web/cmd/main.go
`, now)

	raypeatCard := parseTopicMarkdown("raypeat", `# TOPIC: raypeat
Topic: raypeat
Domain: research
Updated: 2026-11-10T00:00:00Z

## 1. Context (C1)
Bioenergetic physiology and metabolic research notes.
`, now)

	browserCard := parseTopicMarkdown("browser", `# TOPIC: browser
Topic: browser
Domain: tooling
Updated: 2026-11-10T00:00:00Z

## 1. Context (C1)
Firefox browser automation via gb and gorge.sock.
`, now)

	// Ordinary Gemini Web chat MUST NOT match curated gemini-web archiver card.
	ordinaryWeb := makeTopicTestEntry("gw-1", "gemini-web", "gemini-web",
		"Explain mitochondrial respiration and ATP synthesis",
		"Oxidative phosphorylation produces ATP across the inner mitochondrial membrane.",
		now.Add(-2*time.Hour), nil, nil, FacetRules{})

	// Web chat discussing the actual batchexecute archiver SHOULD match.
	archiverWeb := makeTopicTestEntry("gw-2", "gemini-web", "gemini-web",
		"Debugging hNvQHb batchexecute pagination in gemini-web",
		"Fixed cursor decoding for batchexecute archive responses.",
		now.Add(-1*time.Hour), nil, nil, FacetRules{})

	// Bilingual Ray Peat & site:haidut.me sessions.
	rpRU := makeTopicTestEntry("gw-3", "ai-mode", "ai-mode",
		"Что думал Рэй Пит про щитовидку и T3",
		"Рэй Пит рекомендовал отслеживать пульс и температуру.",
		now.Add(-3*time.Hour), nil, nil, FacetRules{})
	rpSite := makeTopicTestEntry("gw-4", "ai-mode", "ai-mode",
		"site:haidut.me cyproheptadine serotonin antagonism",
		"Summarized haidut notes on cyproheptadine dosing.",
		now.Add(-4*time.Hour), nil, nil, FacetRules{})

	// Word-boundary check: "rgb" MUST NOT match short alias "gb", while "gb list" MUST match.
	rgbSession := makeTopicTestEntry("cli-rgb", "claude", "Projects/shader",
		"Convert sRGB and RGB color space to OKLCH",
		"Updated rgb conversion shader.",
		now.Add(-5*time.Hour), nil, nil, FacetRules{})
	gbSession := makeTopicTestEntry("cli-gb", "claude", "tmp/ai",
		"Fix gb daemon tab focus race",
		"Updated gb switch --focus handling.",
		now.Add(-6*time.Hour), []string{"/home/dev/Projects/beanp/gb/daemon.py"}, []string{"gb tabs"}, FacetRules{})

	if entryMatchesTopic(ordinaryWeb, geminiCard) {
		t.Fatal("ordinary gemini-web chat falsely matched curated gemini-web archiver card")
	}
	if !entryMatchesTopic(archiverWeb, geminiCard) {
		t.Fatal("archiver web chat should match curated gemini-web card")
	}
	if !entryMatchesTopic(rpRU, raypeatCard) {
		t.Fatal("Russian Рэй Пит session should match raypeat curated card")
	}
	if !entryMatchesTopic(rpSite, raypeatCard) {
		t.Fatal("haidut/cyproheptadine session should match raypeat curated card")
	}
	if entryMatchesTopic(rgbSession, browserCard) {
		t.Fatal("short alias 'gb' falsely matched 'rgb' inside word")
	}
	if !entryMatchesTopic(gbSession, browserCard) {
		t.Fatal("word-bounded 'gb' should match curated browser card")
	}

	// Verify C4 repo/host harvesting ignores sibling topic lines and generic dirs.
	apinetCard := parseTopicMarkdown("apinet", `# TOPIC: apinet
Topic: apinet
Domain: infra
Updated: 2026-11-10T00:00:00Z

## 4. Connections & Canonical Pointers (C4)
- Sibling Topics: phasma, omniroute
- Codebase: /home/dev/Projects/apinet/relay/main.go
- Ignored umbrella: /home/dev/Projects/beanp/wiki/topics/apinet.md
- Production VPS: ssh root@apinet
- Staging LXC: ssh jenkem
`, now)
	if !slices.Contains(apinetCard.c4Repos, "apinet") || slices.Contains(apinetCard.c4Repos, "beanp") {
		t.Fatalf("c4Repos = %v, want [apinet] without beanp", apinetCard.c4Repos)
	}
	if !slices.Contains(apinetCard.c4Hosts, "apinet") || !slices.Contains(apinetCard.c4Hosts, "jenkem") {
		t.Fatalf("c4Hosts = %v, want apinet and jenkem", apinetCard.c4Hosts)
	}
	hostOnly := makeTopicTestEntry("cli-jenkem", "claude", "tmp/ai",
		"Inspect LXC memory limits",
		"Adjusted cgroup memory limit.",
		now.Add(-1*time.Hour), nil, []string{"ssh jenkem free -m"}, FacetRules{})
	if !entryMatchesTopic(hostOnly, apinetCard) {
		t.Fatal("host:jenkem from C4 pointers should match apinet card")
	}
}

func TestTrackAStructuralDiscoveryAndSandersonCroftSubsumption(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	cardTime := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	apinetCard := parseTopicMarkdown("apinet", `# TOPIC: apinet
Topic: apinet
Domain: infra
Updated: 2026-11-20T00:00:00Z

## 1. Context (C1)
Commercial AI gateway running on apinet VPS.
`, cardTime)
	browserCard := parseTopicMarkdown("browser", `# TOPIC: browser
Topic: browser
Domain: tooling
Updated: 2026-11-20T00:00:00Z

## 1. Context (C1)
Firefox automation via gb.
`, cardTime)

	var entries []*catalogEntry
	// 1. Curated apinet: 5 episodes with host:apinet on 3 of them (P(apinet|host:apinet)=1.0, |apinet|>|host:apinet|).
	for i := range 5 {
		cmds := []string{"go test ./..."}
		if i < 3 {
			cmds = []string{"ssh apinet systemctl status new-api"}
		}
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("api-%d", i), "antigravity", "Projects/apinet",
			fmt.Sprintf("Fix apinet quota relay #%d", i),
			fmt.Sprintf("Resolved quota ledger check #%d in relay.", i),
			now.Add(-time.Duration(i+1)*24*time.Hour),
			[]string{"/home/dev/Projects/apinet/relay/quota.go"},
			cmds, FacetRules{},
		))
	}

	// 2. Uncurated repo:deja-vu (4 distinct episodes) -> emergent code topic.
	for i := range 4 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("deja-%d", i), "claude", "Projects/deja-vu",
			fmt.Sprintf("Optimize deja search index #%d", i),
			fmt.Sprintf("Reduced search allocation count #%d.", i),
			now.Add(-time.Duration(i+1)*12*time.Hour),
			[]string{"/home/dev/Projects/deja-vu/internal/serve/search.go"},
			[]string{"go test ./internal/serve/..."}, FacetRules{},
		))
	}

	// 3. Mega-bucket beanp + sub-dir decomposition (agyctl: 4 eps, gb: 4 eps -> gb folds into curated browser).
	for i := range 4 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("agyctl-%d", i), "antigravity", "Projects/beanp",
			fmt.Sprintf("Tune agyctl failover pool #%d", i),
			fmt.Sprintf("Improved 429 failover rotation #%d.", i),
			now.Add(-time.Duration(i+1)*18*time.Hour),
			[]string{"/home/dev/Projects/beanp/agyctl/pool.py"},
			[]string{"pytest agyctl"}, FacetRules{},
		))
	}
	for i := range 4 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("gb-%d", i), "antigravity", "Projects/beanp",
			fmt.Sprintf("Fix gb tab picker #%d", i),
			fmt.Sprintf("Updated gb wireframes #%d.", i),
			now.Add(-time.Duration(i+2)*24*time.Hour),
			[]string{"/home/dev/Projects/beanp/gb/daemon.py"},
			[]string{"gb tabs"}, FacetRules{},
		))
	}
	// Extra beanp episodes so |beanp| > |dir:agyctl| and |beanp| > |dir:gb| for Sanderson-Croft.
	for i := range 3 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("beanp-misc-%d", i), "claude", "Projects/beanp",
			fmt.Sprintf("Update beanp scripts #%d", i),
			"",
			now.Add(-time.Duration(i+5)*24*time.Hour),
			[]string{"/home/dev/Projects/beanp/sovereign-team/run.py"},
			nil, FacetRules{},
		))
	}

	// 4. Standalone host:prox (3 distinct episodes across scratch tmp/ai) -> emergent infra topic.
	for i := range 3 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("prox-%d", i), "codex", "tmp/ai",
			fmt.Sprintf("Inspect proxmox storage zfs #%d", i),
			fmt.Sprintf("Verified zpool scrub on prox #%d.", i),
			now.Add(-time.Duration(i+1)*24*time.Hour),
			nil,
			[]string{"ssh prox zpool status"}, FacetRules{},
		))
	}

	// 5. Blocked noise repos (hex hash, flattened home-huuh-*, tmp-ai) MUST NOT become topics.
	hexRepo := "7b725e598c4a1b2c3d4e5f6a7b8c9d0e"
	for i := range 4 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("noise-%d", i), "claude", "Projects/"+hexRepo,
			fmt.Sprintf("Scratch hex check #%d", i), "",
			now.Add(-time.Duration(i+10)*24*time.Hour), nil, nil, FacetRules{},
		))
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("flat-%d", i), "claude", "home-huuh-other-pkgbuild",
			fmt.Sprintf("Pkgbuild run #%d", i), "",
			now.Add(-time.Duration(i+10)*24*time.Hour), nil, nil, FacetRules{},
		))
	}

	cat := buildAutoTopics(entries, []parsedTopic{apinetCard, browserCard}, FacetRules{}, now)

	// Verify curated apinet subsumes host:apinet and never subsumes lang:go / kind:edits.
	apinetTS, ok := cat.bySlug["apinet"]
	if !ok || apinetTS.Kind != "curated" {
		t.Fatalf("missing curated apinet topic: %#v", apinetTS)
	}
	if !slices.Contains(apinetTS.SubsumedTags, "host:apinet") {
		t.Fatalf("apinet.SubsumedTags = %v, want host:apinet", apinetTS.SubsumedTags)
	}
	for _, tag := range apinetTS.SubsumedTags {
		if strings.HasPrefix(tag, "lang:") || strings.HasPrefix(tag, "kind:") || strings.HasPrefix(tag, "harness:") {
			t.Fatalf("forbidden non-entity tag %q in SubsumedTags", tag)
		}
	}
	if apinetTS.DriftCount != 5 {
		t.Fatalf("apinet DriftCount = %d, want 5", apinetTS.DriftCount)
	}

	// Verify emergent code/infra discovery.
	for _, want := range []struct {
		slug   string
		domain string
	}{
		{"deja-vu", "code"},
		{"beanp", "code"},
		{"agyctl", "code"},
		{"prox", "infra"},
	} {
		ts, ok := cat.bySlug[want.slug]
		if !ok {
			t.Fatalf("expected emergent topic %q to be discovered; got slugs=%v", want.slug, topicSlugList(cat.topics))
		}
		if ts.Kind != "emergent" || ts.Domain != want.domain {
			t.Errorf("topic %q = (kind=%q, domain=%q), want (emergent, %q)", want.slug, ts.Kind, ts.Domain, want.domain)
		}
		if ts.Query != "+topic:"+want.slug {
			t.Errorf("topic %q query = %q", want.slug, ts.Query)
		}
	}

	// Verify beanp subsumes dir:agyctl via Sanderson-Croft.
	beanpTS := cat.bySlug["beanp"]
	if !slices.Contains(beanpTS.SubsumedTags, "dir:agyctl") {
		t.Fatalf("beanp.SubsumedTags = %v, want dir:agyctl", beanpTS.SubsumedTags)
	}

	// Verify gb folded into curated browser rather than duplicating as emergent "gb".
	if _, dup := cat.bySlug["gb"]; dup {
		t.Fatalf("dir:gb should have folded into curated browser, not emitted standalone emergent 'gb'")
	}

	// Verify blocked repos never became emergent topics.
	for _, banned := range []string{"tmp-ai", hexRepo, "home-huuh-other-pkgbuild"} {
		if _, found := cat.bySlug[banned]; found {
			t.Fatalf("blocked repo %q must not emit an emergent topic", banned)
		}
	}
}

func TestTrackBBilingualLexicalDedupNoiseAndTranslit(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	var entries []*catalogEntry

	// 1. 40 duplicate branched copies of one thread -> MUST NOT mint a topic (unique_threads == 1).
	for i := range 40 {
		prefix := ""
		if i > 0 {
			prefix = "Branch • "
		}
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("dup-%d", i), "gemini-web", "gemini-web",
			prefix+"Исламские аналоги фразы о господи",
			"В исламе используются выражения субханаллах и машаллах.",
			now.Add(-time.Duration(i+1)*time.Hour), nil, nil, FacetRules{},
		))
	}

	// 2. Boilerplate / cron digests / smoke tests -> MUST NOT mint topics.
	for i := range 8 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("cron-%d", i), "claude", "huuh",
			fmt.Sprintf("proxy-endpoint-health-scan report #%d", i),
			"All endpoints nominal.",
			now.Add(-time.Duration(i+1)*time.Hour), nil, nil, FacetRules{},
		))
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("util-%d", i), "gemini-web", "gemini-web",
			fmt.Sprintf("Запрос на улучшение формулировки #%d", i),
			"Улучшенная формулировка текста.",
			now.Add(-time.Duration(i+1)*time.Hour), nil, nil, FacetRules{},
		))
	}

	// 3. Genuine English research stream with 60-rune severed half-token guard + 1 CLI cross-attachment.
	wgTitles := []string{
		"Wireguard routing over multi-hop linux kernel prevalenc…",
		"Wireguard routing MTU fragmentation on VPS tunnel",
		"Wireguard routing policy table ip rule setup",
		"Wireguard routing keepalive behind strict NAT",
		"Wireguard routing failover between Austria and Sweden",
	}
	for i, title := range wgTitles {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("wg-web-%d", i), "ai-mode", "ai-mode",
			title,
			fmt.Sprintf("Configured wireguard routing table #%d with fwmark.", i),
			now.Add(-time.Duration(i+1)*12*time.Hour), nil, nil, FacetRules{},
		))
	}
	// Cross-world CLI episode mentioning wireguard routing.
	entries = append(entries, makeTopicTestEntry(
		"wg-cli-1", "claude", "tmp/ai",
		"Apply wireguard routing fwmark script",
		"Verified wireguard routing works over wg0.",
		now.Add(-2*time.Hour), nil, []string{"wg show"}, FacetRules{},
	))

	// 4. Genuine Russian research stream -> ASCII-transliterated slug + Russian Title preserved.
	ruTitles := []string{
		"Квантовая гравитация и спиновые сети в физике",
		"Квантовая гравитация против теории струн",
		"Квантовая гравитация и энтропия черных дыр",
		"Квантовая гравитация: современные эксперименты",
		"Квантовая гравитация в работах Ровелли",
	}
	for i, title := range ruTitles {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("ru-web-%d", i), "gemini-web", "gemini-web",
			title,
			fmt.Sprintf("Обзор моделей квантовой гравитации #%d.", i),
			now.Add(-time.Duration(i+2)*24*time.Hour), nil, nil, FacetRules{},
		))
	}

	// 5. Overlapping phrases ("zswap compression" + "zswap memory") -> should merge into 1 topic.
	for i := range 5 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("zswap-%d", i), "ai-mode", "ai-mode",
			fmt.Sprintf("Zswap compression and zswap memory zstd tuning #%d", i),
			fmt.Sprintf("Enabled zswap compression with zsmalloc pool #%d.", i),
			now.Add(-time.Duration(i+3)*24*time.Hour), nil, nil, FacetRules{},
		))
	}

	cat := buildAutoTopics(entries, nil, FacetRules{}, now)

	// Duplicate 40x thread MUST NOT mint a topic.
	for _, ts := range cat.topics {
		if strings.Contains(ts.Slug, "islamskie") || strings.Contains(ts.Slug, "gospodi") {
			t.Fatalf("duplicate 40x thread wrongly minted topic %#v", ts)
		}
		if strings.Contains(ts.Slug, "proxy-endpoint") || strings.Contains(ts.Slug, "uluchshenie") {
			t.Fatalf("boilerplate wrongly minted topic %#v", ts)
		}
		if !safeIDPattern.MatchString(ts.Slug) {
			t.Fatalf("topic slug %q violates ASCII safeIDPattern", ts.Slug)
		}
		if slices.Contains(ts.SignatureTerms, "prevalenc") {
			t.Fatalf("severed 60-rune half-token 'prevalenc' leaked into SignatureTerms: %v", ts.SignatureTerms)
		}
	}

	// Verify wireguard routing discovered + CLI episode cross-attached (5 web + 1 CLI = 6).
	wgTS, ok := cat.bySlug["wireguard-routing"]
	if !ok {
		t.Fatalf("expected emergent 'wireguard-routing'; got slugs=%v", topicSlugList(cat.topics))
	}
	if wgTS.EpisodeCount != 6 || wgTS.Domain != "research" {
		t.Fatalf("wireguard-routing = (count=%d, domain=%q), want (6, research)", wgTS.EpisodeCount, wgTS.Domain)
	}

	// Verify Russian topic has ASCII-transliterated slug and preserves Russian title.
	ruTS, ok := cat.bySlug["kvantovaya-gravitatsiya"]
	if !ok {
		t.Fatalf("expected transliterated 'kvantovaya-gravitatsiya'; got slugs=%v", topicSlugList(cat.topics))
	}
	if !strings.Contains(ruTS.Title, "квантовая гравитация") {
		t.Fatalf("Russian title not preserved: %q", ruTS.Title)
	}

	// Verify overlap merge kept zswap as a single emergent topic instead of splitting two duplicates.
	zswapCount := 0
	for _, ts := range cat.topics {
		if strings.Contains(ts.Slug, "zswap") {
			zswapCount++
		}
	}
	if zswapCount != 1 {
		t.Fatalf("expected overlapping zswap phrases to merge into 1 topic, got %d (%v)", zswapCount, topicSlugList(cat.topics))
	}
}

func TestKleinbergBurstHawkesRankingAndTransitiveReduction(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	// Direct Kleinberg 3-state burst test: surging sprint vs dormant archive.
	var global [topicSparkBins]int
	for i := range global {
		global[i] = 20
	}
	surgeBins := []int{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 14}
	dormantBins := []int{6, 5, 4, 2, 0, 0, 0, 0, 0, 0, 0, 0}

	if lvl := kleinbergBurstLevel(surgeBins, global, 15, 240); lvl != 2 {
		t.Fatalf("surging burst level = %d, want 2", lvl)
	}
	if lvl := kleinbergBurstLevel(dormantBins, global, 17, 240); lvl != 0 {
		t.Fatalf("dormant burst level = %d, want 0", lvl)
	}
	if lvl := kleinbergBurstLevel(nil, global, 0, 0); lvl != 0 {
		t.Fatalf("empty burst level = %d, want 0", lvl)
	}
	// Edge cases on binomialNegLogLik and topicWeekBin.
	if v := binomialNegLogLik(0, 0, 0.1); v != 0 {
		t.Fatalf("d=0 negLogLik = %v, want 0", v)
	}
	if v := binomialNegLogLik(-2, 5, 0.1); v <= 0 {
		t.Fatalf("clamped r<0 negLogLik = %v, want >0", v)
	}
	if v := binomialNegLogLik(9, 5, 0.1); v <= 0 {
		t.Fatalf("clamped r>d negLogLik = %v, want >0", v)
	}
	if b := topicWeekBin(time.Time{}, now); b != -1 {
		t.Fatalf("zero time bin = %d, want -1", b)
	}
	if b := topicWeekBin(now.Add(2*time.Hour), now); b != topicSparkBins-1 {
		t.Fatalf("future time bin = %d, want %d", b, topicSparkBins-1)
	}
	if b := topicWeekBin(now.AddDate(0, 0, -120), now); b != -1 {
		t.Fatalf("old time bin = %d, want -1", b)
	}

	// Verify transitive reduction in computeSubsumedTags:
	// topic X (0..9) subsumes dir:parent (0..5) and dir:child (0..3);
	// since dir:parent subsumes dir:child (P=1.0, 6 > 4), dir:child must be reduced away.
	topic := &topicCandidate{
		slug:   "mono",
		docSet: map[int]bool{0: true, 1: true, 2: true, 3: true, 4: true, 5: true, 6: true, 7: true, 8: true, 9: true},
	}
	entIdx := map[string]map[int]bool{
		"dir:parent": {0: true, 1: true, 2: true, 3: true, 4: true, 5: true},
		"dir:child":  {0: true, 1: true, 2: true, 3: true},
		"host:box":   {6: true, 7: true},
	}
	got := computeSubsumedTags(nil, topic, entIdx)
	if !slices.Contains(got, "dir:parent") || !slices.Contains(got, "host:box") {
		t.Fatalf("computeSubsumedTags = %v, want dir:parent and host:box", got)
	}
	if slices.Contains(got, "dir:child") {
		t.Fatalf("transitive reduction failed: dir:child should be dropped under dir:parent: %v", got)
	}

	// Verify Hawkes intensity puts a fresh 4-episode sprint above a dormant 12-episode legacy repo.
	var entries []*catalogEntry
	for i := range 12 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("legacy-%d", i), "claude", "Projects/legacy-monolith",
			fmt.Sprintf("Legacy refactor task #%d", i),
			fmt.Sprintf("Done legacy task #%d.", i),
			now.AddDate(0, 0, -70-i),
			[]string{"/home/dev/Projects/legacy-monolith/app.go"}, nil, FacetRules{},
		))
	}
	for i := range 5 {
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("sprint-%d", i), "antigravity", "Projects/fresh-sprint",
			fmt.Sprintf("Fresh sprint feature #%d", i),
			fmt.Sprintf("Shipped fresh sprint feature #%d.", i),
			now.Add(-time.Duration(i+1)*6*time.Hour),
			[]string{"/home/dev/Projects/fresh-sprint/engine.go"}, nil, FacetRules{},
		))
	}
	cat := buildAutoTopics(entries, nil, FacetRules{}, now)
	if len(cat.topics) < 2 {
		t.Fatalf("expected >=2 topics, got %d", len(cat.topics))
	}
	if cat.topics[0].Slug != "fresh-sprint" {
		t.Fatalf("top activity topic = %q (score=%.1f), want fresh-sprint ahead of dormant legacy-monolith",
			cat.topics[0].Slug, cat.topics[0].ActivityScore)
	}
}

func TestEngineTopicsAPIGaloisParityRedactionAndConcurrency(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	tmp, idxDir, claudeRoot := hermeticServeEnv(t)
	topicsDir := filepath.Join(tmp, "topics")
	if err := os.MkdirAll(topicsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Curated card with an older timestamp so newer sessions create drift.
	cardBody := "# TOPIC: apinet\nTopic: apinet\nDomain: infra\nUpdated: 2026-11-15T00:00:00Z\n\n## 1. Context (C1)\nCommercial API gateway.\n"
	cardPath := filepath.Join(topicsDir, "apinet.md")
	if err := os.WriteFile(cardPath, []byte(cardBody), 0o644); err != nil {
		t.Fatal(err)
	}
	headerTime := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(cardPath, headerTime, headerTime); err != nil {
		t.Fatal(err)
	}

	fakeSecret := "ghp_" + strings.Repeat("z", 36)
	writeClaudeSess := func(projDir, id, cwd, prompt, reply, touched string, ts time.Time) {
		p := filepath.Join(claudeRoot, projDir, id+".jsonl")
		lines := []string{
			mustJSON(t, map[string]any{
				"type": "user", "sessionId": id, "cwd": cwd,
				"timestamp": ts.Add(-5 * time.Minute).Format(time.RFC3339),
				"message":   map[string]any{"role": "user", "content": prompt},
			}),
			mustJSON(t, map[string]any{
				"type": "assistant", "sessionId": id, "cwd": cwd,
				"timestamp": ts.Add(-3 * time.Minute).Format(time.RFC3339),
				"message": map[string]any{
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "tool_use", "id": "tu-" + id, "name": "Edit", "input": map[string]any{"file_path": touched}},
					},
				},
			}),
			mustJSON(t, map[string]any{
				"type": "assistant", "sessionId": id, "cwd": cwd,
				"timestamp": ts.Format(time.RFC3339),
				"message":   map[string]any{"role": "assistant", "content": reply},
			}),
		}
		writeJSONLLines(t, p, lines)
	}

	writeClaudeSess("-home-dev-Projects-apinet", "api-1", "/home/dev/Projects/apinet",
		"Fix apinet relay timeout",
		"Fixed relay timeout and masked "+fakeSecret+" cleanly.",
		"/home/dev/Projects/apinet/relay.go", now.Add(-1*time.Hour))
	writeClaudeSess("-home-dev-Projects-apinet", "api-2", "/home/dev/Projects/apinet",
		"Audit apinet channels",
		"Channel priority weights verified.",
		"/home/dev/Projects/apinet/channels.go", now.Add(-47*time.Hour))

	for i := range 4 {
		writeClaudeSess("-home-dev-Projects-deja-vu", fmt.Sprintf("deja-%d", i), "/home/dev/Projects/deja-vu",
			fmt.Sprintf("Implement auto topics part #%d", i),
			fmt.Sprintf("Shipped auto topics milestone #%d without token %s.", i, fakeSecret),
			"/home/dev/Projects/deja-vu/internal/serve/topics_auto.go",
			now.Add(-time.Duration(i+2)*time.Hour))
	}

	if err := index.Ensure(idxDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	curNow := now
	var clockMu sync.Mutex
	eng, err := NewEngine(Config{
		IndexDir:  idxDir,
		TopicsDir: topicsDir,
		ReadOnly:  true,
		Now: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curNow
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify HTTP GET /api/topics, HEAD /api/topics, and /api/meta topics_rail.
	handler := NewHandler(eng, "")
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8071/api/topics?kind=all&sort=activity", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/topics status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var allResp TopicsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &allResp); err != nil {
		t.Fatalf("unmarshal /api/topics: %v", err)
	}
	if allResp.Total < 2 || allResp.CuratedCount != 1 || allResp.EmergentCount < 1 || allResp.DriftedCount != 1 {
		t.Fatalf("Topics(all) counts = %+v", allResp)
	}
	if allResp.CoveredEpisodes != 6 || allResp.VisibleEpisodes != 6 {
		t.Fatalf("coverage = %d/%d, want 6/6", allResp.CoveredEpisodes, allResp.VisibleEpisodes)
	}

	headReq := httptest.NewRequest(http.MethodHead, "http://127.0.0.1:8071/api/topics", nil)
	headRec := httptest.NewRecorder()
	handler.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD /api/topics = (%d, len=%d)", headRec.Code, headRec.Body.Len())
	}

	meta := eng.Meta()
	if len(meta.TopicsRail) < 2 {
		t.Fatalf("Meta.TopicsRail = %#v, want >=2", meta.TopicsRail)
	}

	// Galois extent parity: every topic's Query ("+topic:<slug>") MUST match Search().Total == EpisodeCount.
	for _, ts := range allResp.Topics {
		if strings.Contains(ts.Summary, fakeSecret) || strings.Contains(ts.LatestConclusion, fakeSecret) {
			t.Fatalf("topic %q leaked raw secret in summary/conclusion", ts.Slug)
		}
		sr := eng.Search(SearchRequest{Query: ts.Query, Limit: 50})
		if sr.Total != ts.EpisodeCount {
			t.Fatalf("Galois parity violated for %q: Search(%q).Total = %d, TopicSummary.EpisodeCount = %d",
				ts.Slug, ts.Query, sr.Total, ts.EpisodeCount)
		}
		if sr.Topic == nil || sr.Topic.Slug != ts.Slug || sr.Topic.Kind != ts.Kind {
			t.Fatalf("Search(%q).Topic = %#v, want slug=%q kind=%q", ts.Query, sr.Topic, ts.Slug, ts.Kind)
		}
		// Negated -topic:<slug> excludes all members.
		neg := eng.Search(SearchRequest{Query: "-topic:" + ts.Slug, Limit: 50})
		if neg.Total != allResp.VisibleEpisodes-ts.EpisodeCount {
			t.Fatalf("Search(-topic:%s).Total = %d, want %d", ts.Slug, neg.Total, allResp.VisibleEpisodes-ts.EpisodeCount)
		}
	}

	// Exercise kind filters, sort modes, and query filtering.
	if r := eng.Topics(TopicsRequest{Kind: "auto"}); r.Total != r.EmergentCount || r.Total == 0 {
		t.Fatalf("Kind=auto mismatch: %+v", r)
	}
	if r := eng.Topics(TopicsRequest{Kind: "5c"}); r.Total != 1 || r.Topics[0].Slug != "apinet" {
		t.Fatalf("Kind=5c mismatch: %+v", r)
	}
	if r := eng.Topics(TopicsRequest{Kind: "drifted", Sort: "drift"}); r.Total != 1 || r.Topics[0].Slug != "apinet" {
		t.Fatalf("Kind=drifted mismatch: %+v", r)
	}
	if r := eng.Topics(TopicsRequest{Sort: "count"}); r.Topics[0].Slug != "deja-vu" {
		t.Fatalf("Sort=count top = %q, want deja-vu", r.Topics[0].Slug)
	}
	if r := eng.Topics(TopicsRequest{Sort: "recent"}); len(r.Topics) < 2 {
		t.Fatalf("Sort=recent topics = %d", len(r.Topics))
	}
	if r := eng.Topics(TopicsRequest{Query: `+repo:deja-vu "auto topics"`}); r.Total != 1 || r.Topics[0].Slug != "deja-vu" {
		t.Fatalf("Query filter mismatch: %+v", r)
	}
	if r := eng.Topics(TopicsRequest{Query: "-topic:apinet"}); r.Total != 1 || r.Topics[0].Slug != "deja-vu" {
		t.Fatalf("Negated topic filter mismatch: %+v", r)
	}
	if r := eng.Topics(TopicsRequest{Query: "+harness:claude"}); r.Total < 2 {
		t.Fatalf("Harness filter mismatch: %+v", r)
	}
	if r := eng.Topics(TopicsRequest{Query: "+host:nonexistent"}); r.Total != 0 {
		t.Fatalf("Non-matching host filter = %d, want 0", r.Total)
	}

	// Exercise nil railItems helper and day-rollover race safety under -race.
	if emptyRail := (*autoTopicCatalog)(nil).railItems(); len(emptyRail) != 0 {
		t.Fatalf("nil railItems = %v", emptyRail)
	}

	clockMu.Lock()
	curNow = now.AddDate(0, 0, 1)
	clockMu.Unlock()

	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			r := eng.Topics(TopicsRequest{Kind: "all", Sort: "activity"})
			if r.Total < 2 {
				t.Errorf("concurrent Topics() after day rollover got %d", r.Total)
			}
		})
	}
	wg.Wait()
}

func TestTopicHelpersEdgeCases(t *testing.T) {
	cleaned, hints := cleanTitleForTopics("Branch • [11/20/26] site:haidut.me https://example.com/x Thyroid metabolis…")
	if cleaned != "Thyroid" {
		t.Fatalf("cleanTitleForTopics = %q, want %q", cleaned, "Thyroid")
	}
	if !slices.Contains(hints, "haidut") {
		t.Fatalf("siteHints = %v, want haidut", hints)
	}
	if c, _ := cleanTitleForTopics("SingleWordTrunc…"); c != "" {
		t.Fatalf("single severed word = %q, want empty", c)
	}
	if got := transliterateSlug("Рэй Пит & T3 / CO2"); got != "rey-pit-t3-co2" {
		t.Fatalf("transliterateSlug = %q, want rey-pit-t3-co2", got)
	}
	if got := transliterateSlug("!!!"); got != "" {
		t.Fatalf("transliterateSlug punctuation = %q, want empty", got)
	}
	used := map[string]bool{"foo": true, "foo-2": true}
	if got := uniqueTopicSlug("foo", used); got != "foo-3" {
		t.Fatalf("uniqueTopicSlug = %q, want foo-3", got)
	}
	if got := uniqueTopicSlug("", used); got != "" {
		t.Fatalf("uniqueTopicSlug empty = %q", got)
	}
	toks := tokenizeTopicText(strings.ToLower("Using C++ and T3 with CO2 2026 in Go"))
	for _, want := range []string{"c++", "t3", "co2", "go"} {
		if !slices.Contains(toks, want) {
			t.Errorf("tokenizeTopicText = %v, missing %q", toks, want)
		}
	}
	if slices.Contains(toks, "2026") || slices.Contains(toks, "using") {
		t.Errorf("tokenizeTopicText leaked digits/stopword: %v", toks)
	}
	if got := tokenizeTopicText(""); len(got) != 0 {
		t.Fatalf("empty tokenize = %v", got)
	}
	if got := foldClusterToken("рэй"); got != "рей" {
		t.Fatalf("foldClusterToken(рэй) = %q", got)
	}
	if got := foldBigramKey("рэй питу"); got != "рей пит" {
		t.Fatalf("foldBigramKey = %q", got)
	}
	if got := foldBigramKey("single"); got != "single" {
		t.Fatalf("foldBigramKey single = %q", got)
	}
	if got := clipBytesAtSpace("hello world extra text", 12); got != "hello world" {
		t.Fatalf("clipBytesAtSpace = %q", got)
	}
	if got := normalizeThreadKey("", "fallback-key"); got != "fallback-key" {
		t.Fatalf("normalizeThreadKey empty = %q", got)
	}
	if got := cleanCuratedTitle("TOPIC: ", "slug-a"); got != "slug-a" {
		t.Fatalf("cleanCuratedTitle fallback = %q", got)
	}
	if got := cleanTopicFileLinks("See [main.go](file:///home/dev/main.go) and [](#)"); !strings.Contains(got, "`main.go`") {
		t.Fatalf("cleanTopicFileLinks = %q", got)
	}

	// Cover topicContainsText list fallback & topicHasFacet default branch & sort tie-breakers.
	tsA := TopicSummary{
		Slug: "alpha", Title: "Alpha", EpisodeCount: 5, DriftCount: 2, ActivityScore: 10,
		LastActive: "2026-11-26T10:00:00Z", SubsumedTags: []string{"dir:sub-a"}, TopFiles: []string{"relay.go"},
	}
	tsB := TopicSummary{
		Slug: "beta", Title: "Beta", EpisodeCount: 5, DriftCount: 2, ActivityScore: 10,
		LastActive: "2026-11-26T10:00:00Z", SubsumedTags: []string{"dir:sub-b"}, TopCommands: []string{"ssh prox"},
	}
	if !topicContainsText(tsA, "relay.go") || !topicContainsText(tsB, "ssh prox") || topicContainsText(tsA, "not-there-xyz") {
		t.Fatal("topicContainsText list fallback check failed")
	}
	if !topicHasFacet(tsA, "dir", "sub-a") || topicHasFacet(tsA, "dir", "nope") {
		t.Fatal("topicHasFacet default branch failed")
	}
	for _, mode := range []string{"activity", "count", "drift", "recent"} {
		pair := []TopicSummary{tsB, tsA}
		sortTopicSummaries(pair, mode)
		if pair[0].Slug != "alpha" {
			t.Errorf("sortTopicSummaries(%q) tie-breaker got %q first, want alpha", mode, pair[0].Slug)
		}
	}
	if overlapCoeff(nil, map[int]bool{1: true}) != 0 {
		t.Fatal("overlapCoeff empty should be 0")
	}
	if subsumedByCurated("x", nil, nil) || subsumedByAny("x", nil, nil) {
		t.Fatal("empty docSet should not be subsumed")
	}

	// Bigram matchTopic lookup ("ray peat") without autoTopics.
	rpCard := parseTopicMarkdown("raypeat", "# TOPIC: raypeat\nTopic: raypeat\n## 1. Context (C1)\nBioenergetics.\n", time.Now())
	snap := &catalogSnapshot{topics: []parsedTopic{rpCard}}
	if card := snap.matchTopic(ParseQuery("ray peat", time.Now(), FacetRules{})); card == nil || card.Slug != "raypeat" {
		t.Fatalf("bigram matchTopic('ray peat') = %#v", card)
	}
	if card := snap.matchTopic(ParseQuery("+topic:raypeat", time.Now(), FacetRules{})); card == nil || card.Slug != "raypeat" {
		t.Fatalf("+topic:raypeat fallback matchTopic = %#v", card)
	}

	stems := extractWorkstreamDirStems([]string{
		"/home/dev/.dsh/plugins/foo.js",
		"/tmp/ai/tools/agyctl/pool.py",
		"/home/dev/Projects/beanp/src/xhsearch/main.go",
		"README.md",
	})
	for _, want := range []string{"dsh", "agyctl", "xhsearch"} {
		if !slices.Contains(stems, want) {
			t.Errorf("extractWorkstreamDirStems = %v, missing %q", stems, want)
		}
	}
}

func BenchmarkBuildAutoTopics7600(b *testing.B) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	entries := make([]*catalogEntry, 0, 7600)
	webTopics := []string{
		"Wireguard kernel routing latency", "Zswap zstd memory compression",
		"Ghidra reverse engineering stripped ELF", "Linux PipeWire surround DSP",
		"Квантовая гравитация спиновые сети", "Ray Peat thyroid metabolism T3",
		"PostgreSQL vacuum autovacuum bloat", "Nvidia P104 CUDA driver patch",
	}
	for i := range 5400 {
		title := webTopics[i%len(webTopics)] + " case " + strconv.Itoa(i)
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("w-%d", i), "ai-mode", "ai-mode",
			title, "Settled note on "+title,
			now.Add(-time.Duration(i%2000)*time.Hour), nil, nil, FacetRules{},
		))
	}
	repos := []string{"apinet", "deja-vu", "beanp", "roo", "agyctl", "bee", "flopparchive", "kartoshki"}
	for i := range 2200 {
		repo := repos[i%len(repos)]
		entries = append(entries, makeTopicTestEntry(
			fmt.Sprintf("c-%d", i), "antigravity", "Projects/"+repo,
			"Implement feature "+strconv.Itoa(i)+" in "+repo,
			"Completed change in "+repo,
			now.Add(-time.Duration(i%1000)*time.Hour),
			[]string{"/home/dev/Projects/" + repo + "/main.go"},
			[]string{"go test ./..."}, FacetRules{},
		))
	}
	curated := []parsedTopic{
		parseTopicMarkdown("apinet", "# TOPIC: apinet\nTopic: apinet\nDomain: infra\nUpdated: 2026-11-10\n## 1. Context (C1)\nGateway.\n", now),
		parseTopicMarkdown("raypeat", "# TOPIC: raypeat\nTopic: raypeat\nDomain: research\nUpdated: 2026-11-10\n## 1. Context (C1)\nBioenergetics.\n", now),
	}

	b.ResetTimer()
	for range b.N {
		cat := buildAutoTopicsWithStamp(entries, curated, FacetRules{}, now, false)
		if len(cat.topics) == 0 {
			b.Fatal("empty topics")
		}
	}
}

func topicSlugList(topics []TopicSummary) []string {
	out := make([]string, 0, len(topics))
	for _, ts := range topics {
		out = append(out, ts.Slug)
	}
	return out
}
