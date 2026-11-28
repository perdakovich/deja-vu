package search

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

func TestPod2GlobalBM25IDFAndBM25PlusAndCompoundTokens(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	// 1. Exact-Tier BM25 global IDF separation:
	// Without global stats, both sessions contain "pgbouncer" and "error" so
	// df[i] == N == 2 collapses IDF("pgbouncer") == IDF("error") and the session
	// spamming "error" 15x outranks the session repeating rare "pgbouncer" 12x.
	errorSpam := model.Session{
		ID: "err-spam", Harness: "claude", Project: "api", Updated: now,
		Messages: []model.Message{{
			Role: "user", Time: now,
			Text: "pgbouncer " + strings.Repeat("error ", 15),
		}},
	}
	pgFocused := model.Session{
		ID: "pg-focused", Harness: "claude", Project: "api", Updated: now,
		Messages: []model.Message{{
			Role: "user", Time: now,
			Text: "error " + strings.Repeat("pgbouncer ", 12),
		}},
	}
	stats := CorpusStats{
		CorpusSessions:  7849,
		AvgSessionWords: 450,
		TermDF: map[string]int{
			"pgbouncer": 12,   // rare: IDF ~ 6.48
			"error":     5400, // ubiquitous: IDF ~ 0.37
		},
	}

	hits, err := RunWithCorpus([]model.Session{errorSpam, pgFocused}, Options{
		Query: "pgbouncer error", Now: now, All: true,
	}, stats)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].Session.ID != "pg-focused" {
		t.Fatalf("RunWithCorpus global IDF failed: order=%v (scores %.4f vs %.4f)",
			[]string{hits[0].Session.ID, hits[1].Session.ID}, hits[0].Score, hits[1].Score)
	}
	if hits[0].Score <= hits[1].Score*1.2 {
		t.Fatalf("expected strong IDF separation, got %.4f vs %.4f", hits[0].Score, hits[1].Score)
	}

	// 2. RegisterCorpusStats matches subset-filtered ss (e.g. after policy filter).
	extra := model.Session{
		ID: "filtered-out", Harness: "claude", Project: "secret", Updated: now,
		Messages: []model.Message{{Role: "user", Time: now, Text: "pgbouncer error"}},
	}
	fullRetrieved := []model.Session{errorSpam, pgFocused, extra}
	RegisterCorpusStats("pgbouncer error", fullRetrieved, stats)
	// Pass a policy-filtered subset (dropping extra) to plain Run.
	regHits, err := Run([]model.Session{errorSpam, pgFocused}, Options{
		Query: "pgbouncer error", Now: now, All: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(regHits) != 2 || regHits[0].Session.ID != "pg-focused" {
		t.Fatalf("RegisterCorpusStats bridge failed on filtered subset: %v", regHits)
	}

	// 3. BM25+ lower-bound floor (delta = 0.5): a 25,000-word marathon holding
	// a rare term must retain >= 0.5 * idf per matched term instead of crushing near 0.
	idf := math.Log(1 + (float64(7849-12)+0.5)/(float64(12)+0.5))
	marathonDoc := bm25Document{
		hit:       Hit{Session: model.Session{ID: "marathon", Updated: now}, Count: 1},
		termCount: []int{1},
		userCount: []int{0},
		length:    25000,
	}
	mHits := scoreBM25At([]bm25Document{marathonDoc}, []int{12}, 7849, 450, 1, nil, now)
	if len(mHits) != 1 || mHits[0].Score < bm25PlusDelta*idf {
		t.Fatalf("BM25+ lower-bound floor violated: got %.4f, want >= %.4f", mHits[0].Score, bm25PlusDelta*idf)
	}

	// 4. Multi-token compound matching: "retry backoff" must credit both tokens
	// inside hyphenated "retry-backoff" (previously gated by len(scoreToks) == 1).
	compound := model.Session{
		ID: "compound", Harness: "claude", Project: "api", Updated: now,
		Messages: []model.Message{{
			Role: "user", Time: now,
			Text: "tuned retry-backoff retry-backoff retry-backoff retry-backoff schedule",
		}},
	}
	single := model.Session{
		ID: "single", Harness: "claude", Project: "api", Updated: now,
		Messages: []model.Message{{
			Role: "user", Time: now,
			Text: "one retry and one backoff here",
		}},
	}
	compHits, err := Run([]model.Session{single, compound}, Options{
		Query: "retry backoff", Now: now, All: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(compHits) != 2 || compHits[0].Session.ID != "compound" {
		t.Fatalf("multi-token compound scoring failed: %+v", compHits)
	}
}

func TestPod2SymbolShapedBilingualAndProseGuards(t *testing.T) {
	wantFalse := []string{
		"из-за", "какой-то", "по-моему", "во-первых", "по-прежнему", "точь-в-точь",
		"read-only", "write-only", "end-to-end", "up-to-date", "step-by-step",
		"real-time", "long-term", "well-known", "8-bit", "32-bit", "64-bit", "2-step",
		"plain", "",
	}
	for _, tok := range wantFalse {
		if SymbolShaped(tok) {
			t.Errorf("SymbolShaped(%q) = true, want false", tok)
		}
	}
	wantTrue := []string{
		"foo_bar", "a/b", "--port", "-v", "v2.1", "v2", "sha256", "port5432",
		"1234", "deja-vu", "retry-backoff", "pg-bouncer", "api-gateway",
		"pkg:sym", `a\b`, "parseConfig-v2",
	}
	for _, tok := range wantTrue {
		if !SymbolShaped(tok) {
			t.Errorf("SymbolShaped(%q) = false, want true", tok)
		}
	}
}

func TestPod2ViewAsOfV2ChannelsBoilerplateAndRelevance(t *testing.T) {
	now := time.Date(2026, 11, 20, 18, 0, 0, 0, time.UTC)

	// 1. Two-Pole bilingual IsArchivalQuery.
	for q, want := range map[string]bool{
		"Where did Rachel move to after her recent relocation?":               false,
		"What type of camera lens did I purchase most recently?":              false,
		"How many engineers did I lead initially? How many do I lead now?":    false,
		"How many Crash Course videos have I watched in the past few weeks?":  false,
		"what port did postgres use before":                                   true,
		"what port did postgres use originally":                               true,
		"какой порт был изначально":                                           true,
		"какой порт был раньше до того как переехали":                         true,
		"какой порт был изначально и какой сейчас":                            false,
		"какая настройка актуальная на данный момент":                         false,
	} {
		if got := IsArchivalQuery(q); got != want {
			t.Errorf("IsArchivalQuery(%q) = %v, want %v", q, got, want)
		}
	}

	// 2. Channel 1: RoleWrote HEAD replacement (stale rho=0, cand rho=1).
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "worker.go")
	liveLine := "const workerBatchSize = 256 // surviving HEAD value"
	if err := os.WriteFile(file, []byte("package w\n"+liveLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	origWD, _ := os.Getwd()
	if err := os.Chdir(repo); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	ch1Old := Hit{
		Session: model.Session{
			ID: "ch1-old", Harness: "claude", Project: "app", Updated: now.Add(-10 * time.Hour),
			Messages: []model.Message{
				{Role: "user", Text: "workerBatchSize sizing discussion"},
				writeRecord(file, "const workerBatchSize = 32 // old reverted setting"),
			},
		},
		Snippets: []string{"workerBatchSize sizing discussion initial draft"},
		Score:    1.0, LexRaw: 10,
	}
	ch1New := Hit{
		Session: model.Session{
			ID: "ch1-new", Harness: "claude", Project: "app", Updated: now.Add(-1 * time.Hour),
			Messages: []model.Message{
				{Role: "assistant", Text: "raised workerBatchSize to 256 in worker.go"},
				writeRecord(file, liveLine),
			},
		},
		Snippets: []string{"raised workerBatchSize to 256 in worker.go"},
		Score:    0.6, LexRaw: 4,
	}
	origSlice := []Hit{ch1Old, ch1New}
	gotCh1 := ViewAsOf(origSlice, "workerBatchSize", now)
	if gotCh1[0].Session.ID != "ch1-new" || gotCh1[1].SupersededBy != "ch1-new" {
		t.Fatalf("Channel 1 HEAD replacement failed: %+v", gotCh1)
	}
	// Verify caller slice was not mutated and ViewAsOf is idempotent.
	if origSlice[0].Session.ID != "ch1-old" {
		t.Fatalf("ViewAsOf mutated caller's backing array")
	}
	idem := ViewAsOf(gotCh1, "workerBatchSize", now)
	if idem[0].Session.ID != gotCh1[0].Session.ID || idem[1].SupersededBy != gotCh1[1].SupersededBy {
		t.Fatalf("ViewAsOf not idempotent: %+v vs %+v", gotCh1, idem)
	}

	// 3. Channel 2: Config slot mutation (CPUAffinity=0 -> CPUAffinity=2) with
	// DSH boilerplate noise injected into both snippets.
	ch2Old := Hit{
		Session: model.Session{
			ID: "ch2-old", Harness: "deepseek", Project: "infra", Updated: now.Add(-48 * time.Hour),
			Messages: []model.Message{{Role: "assistant", Text: "Configured CPUAffinity=0 for deja-embed service."}},
		},
		Snippets: []string{"[some output was dropped: 12000 chars] Configured CPUAffinity=0 for deja-embed service."},
		Score:    1.0, LexRaw: 12,
	}
	ch2New := Hit{
		Session: model.Session{
			ID: "ch2-new", Harness: "deepseek", Project: "infra", Updated: now.Add(-2 * time.Hour),
			Messages: []model.Message{{Role: "assistant", Text: "Moved deja-embed onto CCX1 with CPUAffinity=2."}},
		},
		Snippets: []string{"[output truncated: 400 lines] Moved deja-embed onto CCX1 with CPUAffinity=2."},
		Score:    0.55, LexRaw: 4.0,
	}
	gotCh2 := ViewAsOf([]Hit{ch2Old, ch2New}, "what CPUAffinity does deja-embed use", now)
	if gotCh2[0].Session.ID != "ch2-new" || gotCh2[1].SupersededBy != "ch2-new" {
		t.Fatalf("Channel 2 config slot mutation failed: %+v", gotCh2)
	}

	// 4. Channel 3: GaveUp -> verified repair.
	ch3Old := Hit{
		Session: model.Session{
			ID: "ch3-old", Harness: "claude", Project: "app", Updated: now.Add(-24 * time.Hour),
			GaveUp: true, Touched: []string{"internal/pool/conn.go"},
			Messages: []model.Message{{Role: "assistant", Text: "tried pooling conn cap but backed it out"}},
		},
		Snippets: []string{"tried pooling conn cap in conn.go"},
		Score:    1.0, LexRaw: 10,
	}
	ch3New := Hit{
		Session: model.Session{
			ID: "ch3-new", Harness: "claude", Project: "app", Updated: now.Add(-1 * time.Hour),
			GaveUp: false, Touched: []string{"internal/pool/conn.go"},
			Messages: []model.Message{{Role: "assistant", Text: "fixed pooling conn leak with idle timeout"}},
		},
		Snippets: []string{"fixed pooling conn leak with idle timeout"},
		Score:    0.5, LexRaw: 3.5,
	}
	gotCh3 := ViewAsOf([]Hit{ch3Old, ch3New}, "pooling conn leak", now)
	if gotCh3[0].Session.ID != "ch3-new" || gotCh3[1].SupersededBy != "ch3-new" {
		t.Fatalf("Channel 3 GaveUp->repair failed: %+v", gotCh3)
	}

	// 5. Channel 4 + RelevanceHitsWeighted + RegisterQueryContext (LongMemEval shape):
	// Stale verbose session at rank 0 vs concise recent update at rank 2,
	// with past-tense auxiliary "did" + low snippet overlap (~0.20) + LexRaw ratio 3x!
	staleLME := model.Session{
		ID: "lme-stale", Harness: "claude", Project: "haystack", Updated: now.Add(-30 * 24 * time.Hour),
		Messages: []model.Message{{
			Role: "user", Time: now.Add(-30 * 24 * time.Hour),
			Text: "My friend Rachel is planning a big relocation next month. Rachel looked at apartments in Austin, Denver, and Seattle before signing a lease in Austin for her new role.",
		}},
	}
	distractorLME := model.Session{
		ID: "lme-dist", Harness: "claude", Project: "haystack", Updated: now.Add(-15 * 24 * time.Hour),
		Messages: []model.Message{{
			Role: "user", Time: now.Add(-15 * 24 * time.Hour),
			Text: "We cooked pasta and talked about weekend hiking trails near the coast.",
		}},
	}
	latestLME := model.Session{
		ID: "lme-latest", Harness: "claude", Project: "haystack", Updated: now.Add(-2 * 24 * time.Hour),
		Messages: []model.Message{{
			Role: "user", Time: now.Add(-2 * 24 * time.Hour),
			Text: "Quick update: Rachel moved to Portland after her recent relocation package came through.",
		}},
	}
	qLME := "Where did Rachel move to after her recent relocation?"
	lmeSessions := []model.Session{staleLME, distractorLME, latestLME}
	RegisterQueryContext(lmeSessions, qLME, now)
	relHits := RelevanceHitsWeighted(lmeSessions, []string{"rachel", "move", "relocation"}, map[string]float64{
		"rachel": 4.5, "move": 2.0, "relocation": 4.0,
	})
	if len(relHits) != 3 || relHits[0].Session.ID != "lme-latest" {
		t.Fatalf("RelevanceHitsWeighted ViewAsOf failed to promote lme-latest: got %s first (%+v)",
			relHits[0].Session.ID, relHits)
	}
	if relHits[2].Session.ID != "lme-stale" || relHits[2].SupersededBy != "lme-latest" {
		t.Fatalf("lme-stale missing SupersededBy=lme-latest: %+v", relHits[2])
	}

	// 6. Web chat harness (gemini-web / ai-mode) must NEVER cross-supersede separate chats.
	gwOld := Hit{
		Session:  model.Session{ID: "gw-1", Harness: "gemini-web", Project: "gemini-web", Updated: now.Add(-48 * time.Hour)},
		Snippets: []string{"postgres listens on port 5432 for staging"},
		Score:    1.0,
	}
	gwNew := Hit{
		Session:  model.Session{ID: "gw-2", Harness: "gemini-web", Project: "gemini-web", Updated: now.Add(-1 * time.Hour)},
		Snippets: []string{"postgres listens on port 6433 for staging now"},
		Score:    0.8,
	}
	gotGW := ViewAsOf([]Hit{gwOld, gwNew}, "postgres port", now)
	if gotGW[0].Session.ID != "gw-1" || gotGW[0].Superseded != "" {
		t.Fatalf("gemini-web chats cross-superseded each other: %+v", gotGW)
	}

	// 7. Regression tests for #458 (LoCoMo episodic safety + LongMemEval df==1 / H&M / low-ov / LexRaw):
	for q, want := range map[string]bool{
		"When did Caroline meet up with her friends?":                               true,
		"When did Melanie go camping in June?":                                      true,
		"What was my previous frequent flyer status before I got the current status?": true,
	} {
		if got := IsArchivalQuery(q); got != want {
			t.Errorf("IsArchivalQuery(%q) = %v, want %v", q, got, want)
		}
	}

	// LoCoMo episodic non-state-cue query must NOT promote a later casual mention.
	locomoGold := Hit{
		Session:  model.Session{ID: "sess-3", Harness: "claude", Project: "locomo", Updated: now.Add(-30 * 24 * time.Hour)},
		Snippets: []string{"Caroline recommended The Alchemist to Melanie because it inspired her journey"},
		Tier:     TierRelevance, Score: 10, LexRaw: 8,
	}
	locomoLater := Hit{
		Session:  model.Session{ID: "sess-18", Harness: "claude", Project: "locomo", Updated: now.Add(-1 * 24 * time.Hour)},
		Snippets: []string{"Caroline and Melanie went to the park to sketch birds"},
		Tier:     TierRelevance, Score: 9, LexRaw: 4,
	}
	gotLocomo := ViewAsOf([]Hit{locomoGold, locomoLater}, "What book did Caroline recommend to Melanie?", now)
	if gotLocomo[0].Session.ID != "sess-3" {
		t.Fatalf("LoCoMo episodic hit displaced by casual later mention: %+v", gotLocomo)
	}

	// LongMemEval H&M + df==1 ("bought") + un-stemmed LexRaw < 0.25 + low ov (~0.08):
	hmOld := Hit{
		Session:  model.Session{ID: "hm-old", Harness: "claude", Project: "lme", Updated: now.Add(-20 * 24 * time.Hour)},
		Snippets: []string{"I bought two striped tops from H&M at the mall yesterday afternoon"},
		Tier:     TierRelevance, Score: 10, LexRaw: 10,
	}
	hmNew := Hit{
		Session:  model.Session{ID: "hm-new", Harness: "claude", Project: "lme", Updated: now.Add(-1 * 24 * time.Hour)},
		Snippets: []string{"Added three more H&M cotton tops to my closet during the weekend sale"},
		Tier:     TierRelevance, Score: 9, LexRaw: 2.0, // 0.20 < 0.25 un-stemmed LexRaw ratio
	}
	hmDist := Hit{
		Session:  model.Session{ID: "hm-dist", Harness: "claude", Project: "lme", Updated: now.Add(-5 * 24 * time.Hour)},
		Snippets: []string{"We watched a documentary about astronomy and galaxies"},
		Tier:     TierRelevance, Score: 8, LexRaw: 1.0,
	}
	gotHM := ViewAsOf([]Hit{hmOld, hmNew, hmDist}, "How many tops have I bought from H&M so far?", now)
	if gotHM[0].Session.ID != "hm-new" || gotHM[1].SupersededBy != "hm-new" {
		t.Fatalf("H&M df==1 / LexRaw / low-ov promotion failed: %+v", gotHM)
	}
}

func TestPod2BjorkCausalSurvivalAndDeadEndWarning(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "engine.go")
	liveLine := "const maxEnginePoolConns = 64 // live at HEAD"
	if err := os.WriteFile(file, []byte("package e\n"+liveLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// 60-day-old session whose code is 100% surviving at HEAD:
	// freshnessDecay(60d) ~ 0.508; Bjork storage-strength recovers age decay AND
	// applies causalSurvivalCeiling (1.25x), lifting it cleanly over a fresh talk-only hit.
	oldSurviving := Hit{
		Session: model.Session{
			ID: "old-live", Harness: "claude", Project: "e", Updated: now.Add(-60 * 24 * time.Hour),
			Messages: []model.Message{writeRecord(file, liveLine)},
		},
		Score: 5.5, LexRaw: 5.5, Tier: TierExact,
	}
	freshTalk := Hit{
		Session: model.Session{ID: "fresh-talk", Harness: "claude", Project: "e", Updated: now},
		Score:   9.0, LexRaw: 9.0, Tier: TierExact,
	}
	got := CausalSurvival([]Hit{freshTalk, oldSurviving}, repo)
	if got[0].Session.ID != "old-live" {
		t.Fatalf("Bjork storage-strength exemption failed: %s first (scores %.2f vs %.2f)",
			got[0].Session.ID, got[0].Score, got[1].Score)
	}
	if got[0].Score <= 5.5*causalSurvivalCeiling*1.5 {
		t.Fatalf("expected age decay recovery on 60d surviving code, got score %.3f", got[0].Score)
	}

	// [DEAD-END WARNING] on pure GaveUp without a settled conclusion vs mild line
	// when the session also decided an alternative.
	pureDeadEnd := Hit{
		Session: model.Session{
			ID: "dead", Harness: "claude", Project: "e", GaveUp: true, Words: 500, Updated: now,
			Messages: []model.Message{{Role: "assistant", Text: "tried capping retries, had to revert"}},
		},
		Count: 1, Snippets: []string{"tried capping retries, had to revert"},
	}
	pivoted := Hit{
		Session: model.Session{
			ID: "pivot", Harness: "claude", Project: "e", GaveUp: true, Words: 500, Updated: now,
			Messages: []model.Message{{Role: "assistant", Text: "reverted the pool cap; the fix was switching to pgx"}},
		},
		Count: 1, Snippets: []string{"reverted the pool cap; the fix was switching to pgx"},
	}
	var b1, b2 bytes.Buffer
	Print(&b1, []Hit{pureDeadEnd}, Options{Query: "retries"})
	if !strings.Contains(b1.String(), "[DEAD-END WARNING] mentions backing an approach out") {
		t.Fatalf("pure dead-end missing [DEAD-END WARNING]:\n%s", b1.String())
	}
	Print(&b2, []Hit{pivoted}, Options{Query: "pgx"})
	if strings.Contains(b2.String(), "[DEAD-END WARNING]") || !strings.Contains(b2.String(), "mentions backing an approach out") {
		t.Fatalf("pivoted session should keep mild abandonment line without [DEAD-END WARNING]:\n%s", b2.String())
	}
}

func TestPod2RoleSummaryFallbackAndDialogueRoleOp(t *testing.T) {
	now := time.Now()

	// 1. role:dialogue inline parsing & Run filtering.
	ops := ParseQueryOps("role:dialogue pgbouncer", now)
	if !ops.HasOps || ops.Role != "dialogue" || ops.Query != "pgbouncer" {
		t.Fatalf("ParseQueryOps(role:dialogue) = %+v", ops)
	}
	if !RoleMatches("user", "dialogue") || !RoleMatches("assistant", "dialogue") ||
		RoleMatches("tool-output", "dialogue") || RoleMatches("summary", "dialogue") {
		t.Fatalf("RoleMatches dialogue semantics broken")
	}
	toolOnly := model.Session{
		ID: "tool-only", Harness: "claude", Project: "p", Updated: now,
		Messages: []model.Message{{Role: roleToolOutput, Text: "pgbouncer tool dump"}},
	}
	spoken := model.Session{
		ID: "spoken", Harness: "claude", Project: "p", Updated: now,
		Messages: []model.Message{{Role: "assistant", Text: "pgbouncer configured in transaction mode"}},
	}
	dhits, err := Run([]model.Session{toolOnly, spoken}, Options{Query: "pgbouncer", Role: "dialogue", All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(dhits) != 1 || dhits[0].Session.ID != "spoken" {
		t.Fatalf("role:dialogue filter failed: %+v", dhits)
	}

	// 2. RoleSummary fallback in search.Run & PrintContext for summary-only sessions.
	summaryOnly := model.Session{
		ID: "artifact-42", Harness: "antigravity", Project: "p", Updated: now,
		Messages: []model.Message{
			{Role: roleSummary, Text: "PhasmaVPN 4.10.1 upgrade resolved the wireguard handshake stall."},
		},
	}
	shits, err := Run([]model.Session{summaryOnly}, Options{Query: "PhasmaVPN", All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(shits) != 1 || shits[0].Count == 0 || len(shits[0].Snippets) == 0 {
		t.Fatalf("RoleSummary fallback in Run failed: %+v", shits)
	}
	var ctxBuf bytes.Buffer
	PrintContext(&ctxBuf, summaryOnly, "PhasmaVPN")
	if !strings.Contains(ctxBuf.String(), "PhasmaVPN 4.10.1") {
		t.Fatalf("PrintContext dropped summary-only session:\n%s", ctxBuf.String())
	}

	// Hybrid session where spoken turns don't match query but RoleSummary does.
	hybrid := model.Session{
		ID: "hybrid-sum", Harness: "claude", Project: "p", Updated: now,
		Messages: []model.Message{
			{Role: roleSummary, Text: "Compacted history: PhasmaVPN 4.10.1 broke DNS resolution on tunnel up."},
			{Role: "user", Text: "continue with the UI styling task"},
			{Role: "assistant", Text: "updated CSS margins in app.css"},
		},
	}
	ctxBuf.Reset()
	PrintContext(&ctxBuf, hybrid, "PhasmaVPN")
	if !strings.Contains(ctxBuf.String(), "PhasmaVPN 4.10.1") {
		t.Fatalf("PrintContext missed matching RoleSummary when spoken turns didn't match:\n%s", ctxBuf.String())
	}
	// When spoken turns DO match, RoleSummary stays excluded in Run.
	hybridSpokenMatch := model.Session{
		ID: "hybrid-spoken", Harness: "claude", Project: "p", Updated: now,
		Messages: []model.Message{
			{Role: roleSummary, Text: "widget widget widget widget widget"},
			{Role: "user", Text: "spoken widget line"},
		},
	}
	hHits, err := Run([]model.Session{hybridSpokenMatch}, Options{Query: "widget", All: true})
	if err != nil || len(hHits) != 1 || hHits[0].Count != 1 {
		t.Fatalf("expected RoleSummary skipped when spoken turn matches, got %+v err=%v", hHits, err)
	}
}

func TestPod2BridgeRingConcurrency(t *testing.T) {
	now := time.Now()
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ss := []model.Session{{ID: "conc", Harness: "claude", Updated: now.Add(time.Duration(id) * time.Second)}}
			df := map[string]int{"alpha": id + 1}
			RegisterCorpusStats("alpha", ss, CorpusStats{CorpusSessions: 100, AvgSessionWords: 200, TermDF: df})
			df["alpha"] = 9999 // mutate caller map after register to verify deep copy
			RegisterQueryContext(ss, "what is alpha now", now)
			if got, ok := lookupCorpusStats("alpha", ss); ok && got.TermDF["alpha"] == 9999 {
				t.Errorf("caller map mutation leaked into ring")
			}
			_, _, _ = lookupQueryContext(ss)
		}(g)
	}
	wg.Wait()
}
