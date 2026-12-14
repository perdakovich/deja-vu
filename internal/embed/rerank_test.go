package embed

import (
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestIsCodeOrIdentifierQuery(t *testing.T) {
	codeQueries := []string{
		"manifest-immich",
		"b450-bios",
		"internal/embed/rerank.go",
		"--max-tokens",
		"StoreRead",
		"parseConfig_v2",
		`"exact phrase"`,
		"pg-bouncer",
	}
	for _, q := range codeQueries {
		if !isCodeOrIdentifierQuery(q) {
			t.Errorf("isCodeOrIdentifierQuery(%q) = false, want true", q)
		}
	}

	proseQueries := []string{
		"refreshing stale cache entries",
		"database clients ran out",
		"отключить прокси для локалхоста",
		"сброс устаревших записей кэша",
		"how did we make search understand meaning",
		"beszel dockge",
		"exhaustion query",
		"из-за чего упал сервер",
		"read-only mode discussion",
	}
	for _, q := range proseQueries {
		if isCodeOrIdentifierQuery(q) {
			t.Errorf("isCodeOrIdentifierQuery(%q) = true, want false", q)
		}
	}
}

func TestSemanticGateKillsCodeIdentifierWebChatHallucinations(t *testing.T) {
	bg := background{med: 0.30, sigma: 0.05, tau: 3.5}
	baseFloor := bg.med + tailOnset*bg.tau*bg.sigma // 0.475

	// 1. Concrete hyphenated code/identifier queries ("manifest-immich", "b450-bios"):
	// block unrequested ai-mode / gemini-web chats and raise coding floor to 1.35*tau.
	for _, q := range []string{"manifest-immich", "b450-bios", "internal/embed/rerank.go"} {
		o := search.Options{Query: q}
		cf, _, blockWeb := semanticFloorsForQuery(o, baseFloor, bg, true, true)
		if !blockWeb {
			t.Errorf("%q: expected blockWebChat=true when Harness unset", q)
		}
		if cf <= baseFloor {
			t.Errorf("%q: codingFloor=%.4f did not rise above baseFloor=%.4f", q, cf, baseFloor)
		}

		cands := map[string]match{
			"ai-mode:immanent": {
				session: model.Session{ID: "immanent", Harness: "ai-mode", Updated: time.Now()},
				score:   bg.med + 1.50*bg.tau*bg.sigma,
			},
			"gemini-web:cudimm": {
				session: model.Session{ID: "cudimm", Harness: "gemini-web", Updated: time.Now()},
				score:   bg.med + 1.50*bg.tau*bg.sigma,
			},
			"claude:weak": {
				session: model.Session{ID: "weak", Harness: "claude", Updated: time.Now()},
				score:   bg.med + 1.10*bg.tau*bg.sigma, // barely above 1.0*tau noise
			},
			"claude:strong": {
				session: model.Session{ID: "strong", Harness: "claude", Updated: time.Now()},
				score:   bg.med + 1.45*bg.tau*bg.sigma,
			},
		}
		hits, _, _, _ := finalizeSemanticRankWithPolicy(o, cands, cf, cf, blockWeb)
		if len(hits) != 1 || hits[0].Session.ID != "strong" {
			t.Fatalf("%q: got %+v, want only strong coding hit", q, hits)
		}
	}

	// 2. Non-identifier query ("beszel dockge") with Harness unset:
	// web-chat hallucinations below 1.40*tau are rejected, while coding sessions
	// keep the exact baseFloor (preserving semantic_only_rephrased_recall = 1.0).
	proseOpt := search.Options{Query: "beszel dockge"}
	cf, wf, blockWeb := semanticFloorsForQuery(proseOpt, baseFloor, bg, true, true)
	if blockWeb {
		t.Fatal("non-identifier query should not hard-block web-chat")
	}
	if cf != baseFloor {
		t.Fatalf("prose codingFloor = %.4f, want exact baseFloor %.4f", cf, baseFloor)
	}
	if wf <= baseFloor {
		t.Fatalf("webChatFloor = %.4f did not rise above baseFloor %.4f", wf, baseFloor)
	}
	proseCands := map[string]match{
		"ai-mode:hallucination": {
			session: model.Session{ID: "hallucination", Harness: "ai-mode", Updated: time.Now()},
			score:   bg.med + 1.15*bg.tau*bg.sigma,
		},
		"claude:paraphrase": {
			session: model.Session{ID: "paraphrase", Harness: "claude", Updated: time.Now()},
			score:   bg.med + 1.05*bg.tau*bg.sigma,
		},
	}
	hits, _, _, _ := finalizeSemanticRankWithPolicy(proseOpt, proseCands, cf, wf, blockWeb)
	if len(hits) != 1 || hits[0].Session.ID != "paraphrase" {
		t.Fatalf("beszel dockge: got %+v, want only paraphrase coding hit", hits)
	}

	// 3. Explicit --harness ai-mode honours user intent and keeps web-chat unblocked.
	explicitOpt := search.Options{Query: "b450-bios", Harness: "ai-mode"}
	cfExp, wfExp, blockExp := semanticFloorsForQuery(explicitOpt, baseFloor, bg, true, true)
	if blockExp || wfExp != cfExp {
		t.Fatalf("explicit harness ai-mode blocked: cf=%.3f wf=%.3f block=%v", cfExp, wfExp, blockExp)
	}

	// 4. Hybrid mode (zeroLex=false) preserves baseFloor for coding sessions on code queries
	// while still blocking unrequested web-chat hallucinations.
	hybOpt := search.Options{Query: "manifest-immich"}
	cfHyb, _, blockHyb := semanticFloorsForQuery(hybOpt, baseFloor, bg, true, false)
	if cfHyb != baseFloor || !blockHyb {
		t.Fatalf("hybrid mode code query: cf=%.4f (want %.4f) blockWeb=%v (want true)", cfHyb, baseFloor, blockHyb)
	}
}

func TestFuseHybridDownweightsDelegationBoilerplateAndWebChatExtras(t *testing.T) {
	const dim = 32
	s := noiseSidecar(300, dim, 23)
	s.Vectors = append(s.Vectors,
		Vector{Key: "antigravity:boiler", Values: unitAt(dim, 1, 0.90)},
		Vector{Key: "claude:human", Values: unitAt(dim, 2, 0.90)},
		Vector{Key: "ai-mode:web", Values: unitAt(dim, 3, 0.90)},
	)
	hits := []search.Hit{
		{
			Session:  model.Session{ID: "boiler", Harness: "antigravity", Title: "invoked by a caller agent"},
			Snippets: []string{"[Message] timestamp=2026-12-14 invoked by a caller agent"},
			LexRaw:   10, Score: 10, Count: 2, Tier: search.TierExact,
		},
		{
			Session:  model.Session{ID: "human", Harness: "claude", Title: "real fix"},
			Snippets: []string{"fixed the pool leak in staging"},
			LexRaw:   10, Score: 10, Count: 2, Tier: search.TierExact,
		},
	}
	extra := []search.Hit{
		{
			Session: model.Session{ID: "web", Harness: "ai-mode"},
			Score:   0.90, Tier: search.TierSemantic,
		},
	}
	got := fuseHybrid(hits, extra, axis(dim), s)
	if got[0].Session.ID != "human" {
		t.Fatalf("genuine human session did not beat delegation boilerplate in hybrid fusion: %+v", got)
	}
	if got[len(got)-1].Session.ID != "web" {
		t.Fatalf("web-chat extra outranked coding lexical hits: %+v", got)
	}
}
