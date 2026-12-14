package search

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

func TestDecidesSomethingTurnLocalRebukeCancellation(t *testing.T) {
	t.Run("russian rebuke after intermediate work disqualifies decision", func(t *testing.T) {
		s := model.Session{
			ID:      "rebuked-ru",
			Harness: "claude",
			Messages: []model.Message{
				{Role: "user", Text: "как настроен pgbouncer?"},
				{Role: "assistant", Text: "Root cause was transaction pooling. The fix was pinning pgx to 5.4.3."},
				{Role: roleToolOutput, Text: "git diff --stat"},
				{Role: "assistant", Text: "Checked the file."},
				{Role: "user", Text: "бред, ты всё выдумал, это вообще не то"},
			},
		}
		if decidesSomething(s) {
			t.Fatal("expected rebuked assistant claim not to earn decisionBoost")
		}
	})

	t.Run("english rebuke and disambiguation correction disqualify decision", func(t *testing.T) {
		en := model.Session{
			ID:      "rebuked-en",
			Harness: "claude",
			Messages: []model.Message{
				{Role: "user", Text: "why did deploy fail?"},
				{Role: "assistant", Text: "Turned out the TLS cert expired. We switched to LetsEncrypt."},
				{Role: "user", Text: "that's completely wrong, stop guessing and check journalctl"},
			},
		}
		if decidesSomething(en) {
			t.Fatal("expected English rebuked claim to be disqualified")
		}

		disamb := model.Session{
			ID:      "rebuked-disamb",
			Harness: "claude",
			Messages: []model.Message{
				{Role: "user", Text: "проверь доступ"},
				{Role: "assistant", Text: "The fix was routing staging through the billing gateway."},
				{Role: "user", Text: "не путай, у меня два разных контура — один для витрины, второй для биллинга"},
			},
		}
		if decidesSomething(disamb) {
			t.Fatal("expected disambiguation-corrected claim to be disqualified")
		}
	})

	t.Run("later unrebuked decision in same session still earns decisionBoost", func(t *testing.T) {
		s := model.Session{
			ID:      "recovered",
			Harness: "claude",
			Messages: []model.Message{
				{Role: "user", Text: "why is cache stale?"},
				{Role: "assistant", Text: "Root cause was Redis TTL expiry."},
				{Role: "user", Text: "bullshit, we don't even run Redis here"},
				{Role: roleToolOutput, Text: "rg cache internal/"},
				{Role: "assistant", Text: "Turned out the in-memory map was never cleared on write. The fix was deleting the key on save."},
				{Role: "user", Text: "nice, works now"},
			},
		}
		if !decidesSomething(s) {
			t.Fatal("expected later unrebuked decision to preserve decisionBoost")
		}
	})

	t.Run("pasted markdown doc after decision does not count as human rebuke", func(t *testing.T) {
		var report strings.Builder
		report.WriteString("# Postmortem Review\n\n")
		report.WriteString("## Hallucination Checklist\n")
		for i := range 22 {
			fmt.Fprintf(&report, "- item %d: verify no fake metrics appear in automated reports\n", i)
		}
		s := model.Session{
			ID:      "doc-followup",
			Harness: "antigravity",
			Messages: []model.Message{
				{Role: "user", Text: "pin the timeout"},
				{Role: "assistant", Text: "The fix was setting idle_timeout to 30s."},
				{Role: "user", Text: report.String()},
			},
		}
		if !decidesSomething(s) {
			t.Fatal("expected pasted markdown doc not to cancel prior decision")
		}
	})
}

func TestRebukedHallucinationLosesToSettledSessionAndTakesGaveUpPenalty(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	filler := func(id, text string) model.Session {
		return model.Session{
			ID: id, Harness: "claude", Project: "infra", Updated: now,
			Messages: []model.Message{{Role: "user", Text: text, Time: now}},
		}
	}
	corpus := []model.Session{
		filler("f1", "deploy staging cluster metrics"),
		filler("f2", "lint rules and formatting checks"),
		filler("f3", "backup bucket retention schedule"),
	}

	hallucinated := model.Session{
		ID:      "hallucinated",
		Harness: "claude",
		Project: "infra",
		Updated: now,
		GaveUp:  true,
		Messages: []model.Message{
			{Role: "user", Text: "kestrel shard timeout?", Time: now},
			{Role: "assistant", Text: "Root cause was kestrel shard timeout in proxy; kestrel shard timeout fixed by bumping kestrel shard timeout to 90s.", Time: now},
			{Role: "user", Text: "бред, ты всё выдумал", Time: now},
		},
	}
	settled := model.Session{
		ID:      "settled",
		Harness: "claude",
		Project: "infra",
		Updated: now,
		Messages: []model.Message{
			{Role: "user", Text: "kestrel shard timeout?", Time: now},
			{Role: "assistant", Text: "Turned out kestrel shard timeout was caused by keepalive drift. We set keepalive to 15s.", Time: now},
			{Role: "user", Text: "confirmed, works now", Time: now},
		},
	}

	hits, err := Run(append(corpus, hallucinated, settled), Options{
		Query: "kestrel shard timeout",
		Now:   now,
		All:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) < 2 || hits[0].Session.ID != "settled" {
		t.Fatalf("settled session lost to rebuked hallucination: got %+v", hits)
	}
	if hits[0].Score <= hits[1].Score*2.0 {
		t.Fatalf("expected strong epistemic separation (decisionBoost vs cancelled+gaveUp), got %.3f vs %.3f", hits[0].Score, hits[1].Score)
	}
}

func TestUserCorrectionBoostSurfacesTerseHumanTruthOverVerboseAssistantProse(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	filler := func(id, text string) model.Session {
		return model.Session{
			ID: id, Harness: "claude", Project: "infra", Updated: now,
			Messages: []model.Message{{Role: "user", Text: text, Time: now}},
		}
	}
	corpus := []model.Session{
		filler("f1", "deploy pipeline docker cache"),
		filler("f2", "metrics exporter histogram labels"),
		filler("f3", "database vacuum freeze tuning"),
	}

	verboseAssistant := model.Session{
		ID:      "verbose-assistant",
		Harness: "claude",
		Project: "infra",
		Updated: now,
		Messages: []model.Message{
			{
				Role: "assistant",
				Time: now,
				Text: "Detailed walkthrough of envoy ingress routing for showcase and billing clusters. " +
					"Envoy ingress routing handles showcase traffic, envoy ingress routing handles health checks, " +
					"and envoy ingress routing forwards TLS connections across both pools seamlessly.",
			},
		},
	}
	terseHumanCorrection := model.Session{
		ID:      "human-correction",
		Harness: "claude",
		Project: "infra",
		Updated: now,
		Messages: []model.Message{
			{
				Role: "user",
				Time: now,
				Text: "не путай envoy ingress routing — два разных контура, один для витрины, второй для биллинга",
			},
		},
	}

	hits, err := Run(append(corpus, verboseAssistant, terseHumanCorrection), Options{
		Query: "envoy ingress routing",
		Now:   now,
		All:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) < 2 || hits[0].Session.ID != "human-correction" {
		t.Fatalf("terse human correction lost to verbose assistant prose: got %+v", hits)
	}

	// Verify exact boost ratio on identical user messages with and without a correction marker.
	plainUser := model.Session{
		ID: "plain-user", Harness: "claude", Project: "infra", Updated: now,
		Messages: []model.Message{{Role: "user", Time: now, Text: "envoy ingress routing runs on two separate nodes"}},
	}
	correctedUser := model.Session{
		ID: "corrected-user", Harness: "claude", Project: "infra", Updated: now,
		Messages: []model.Message{{Role: "user", Time: now, Text: "envoy ingress routing runs on два разных nodes"}},
	}
	pair, err := Run(append(corpus, plainUser, correctedUser), Options{
		Query: "envoy ingress routing",
		Now:   now,
		All:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pair) != 2 || pair[0].Session.ID != "corrected-user" {
		t.Fatalf("corrected user turn did not beat plain user turn: got %+v", pair)
	}
	ratio := pair[0].Score / pair[1].Score
	if math.Abs(ratio-userCorrectionBoost) > 0.05 {
		t.Fatalf("correction boost ratio = %.3f, want ~%.2f", ratio, userCorrectionBoost)
	}
}

func TestIsPastedUserDocumentDetectionAndScoringDamping(t *testing.T) {
	// 1. Multi-heading 25-line advisor-LLM Markdown report -> true.
	var advisorReport strings.Builder
	advisorReport.WriteString("# Quorum Consensus Audit\n\n")
	advisorReport.WriteString("This executive report summarizes quorum lease behavior across all nodes.\n")
	for i := range 8 {
		fmt.Fprintf(&advisorReport, "Observation %d describes quorum lease timing under bursty failover traffic.\n", i)
	}
	advisorReport.WriteString("\n## Deep Analysis\n\n")
	for i := range 8 {
		fmt.Fprintf(&advisorReport, "Paragraph %d explains quorum lease contention and write amplification paths.\n", i)
	}
	advisorReport.WriteString("\n## Recommendations\n\n")
	for i := range 5 {
		fmt.Fprintf(&advisorReport, "Action %d proposes tuning quorum lease parameters for predictability.\n", i)
	}
	if !isPastedUserDocument(advisorReport.String()) {
		t.Fatal("expected multi-heading 20+ line Markdown report to be detected as pasted user document")
	}

	// 2. Structured 25-line bullet spec (digest.IsDocumentItem) -> true.
	var bulletSpec strings.Builder
	for i := range 25 {
		fmt.Fprintf(&bulletSpec, "- requirement %d: quorum lease must expire cleanly on leader stepdown\n", i)
	}
	if !isPastedUserDocument(bulletSpec.String()) {
		t.Fatal("expected 25-line bullet spec to be detected as pasted user document")
	}

	// 3. High-precision negatives: short prompts, plain prose, and fenced code snippets.
	shortWithHeadings := "## Context\nquorum lease failed\n## Question\nwhy did it drop?\n"
	if isPastedUserDocument(shortWithHeadings) {
		t.Fatal("short multi-heading prompt (<20 lines) must not be treated as pasted document")
	}

	var plainProse strings.Builder
	for i := range 25 {
		fmt.Fprintf(&plainProse, "line %d of a long typed message explaining what happened on staging today\n", i)
	}
	if isPastedUserDocument(plainProse.String()) {
		t.Fatal("25 lines of plain prose without Markdown document structure must not be flagged")
	}

	var fencedCode strings.Builder
	fencedCode.WriteString("please debug this script:\n```python\n")
	for i := range 24 {
		fmt.Fprintf(&fencedCode, "# comment %d about quorum lease\nx_%d = %d\n", i, i, i)
	}
	fencedCode.WriteString("```\n")
	if isPastedUserDocument(fencedCode.String()) {
		t.Fatal("fenced code snippet with `# comments` must not be mistaken for Markdown headings")
	}

	// 3b. A human prompt followed by a fenced 20-line git diff must NOT be
	// classified as a pasted Markdown document (fence-aware proseLines check).
	var fencedDiff strings.Builder
	fencedDiff.WriteString("check this diff please:\n```diff\n")
	for i := range 12 {
		fmt.Fprintf(&fencedDiff, "- old_line_%d := %d\n+ new_line_%d := %d\n", i, i, i, i+1)
	}
	fencedDiff.WriteString("```\n")
	if isPastedUserDocument(fencedDiff.String()) {
		t.Fatal("fenced git diff inside user turn must not be classified as a pasted Markdown document")
	}

	// 3c. Sparse postings slice: a rebuke hours later (>15m) must NOT cancel an
	// earlier assistant decision when intermediate turns were omitted.
	baseAt := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	sparseSess := model.Session{
		ID: "sparse-gap", Harness: "claude", Project: "app", Held: 500,
		Messages: []model.Message{
			{Role: "assistant", Text: "The fix was switching the pool timeout to 5s.", Time: baseAt},
			{Role: "user", Text: "бред, это вообще про другой сервис", Time: baseAt.Add(2 * time.Hour)},
		},
	}
	if !decidesSomething(sparseSess) {
		t.Fatal("sparse slice rebuke >15m later must not cancel an earlier unrelated assistant decision")
	}

	// 4. Scoring check: pasted advisor Markdown report in role:"user" must NOT
	// receive userRoleBoost or humanTurnPrior — it must score identically to
	// the exact same report in role:"assistant".
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	filler := func(id, text string) model.Session {
		return model.Session{
			ID: id, Harness: "antigravity", Project: "app", Updated: now,
			Messages: []model.Message{{Role: "user", Text: text, Time: now}},
		}
	}
	corpus := []model.Session{
		filler("f1", "frontend css layout grid"),
		filler("f2", "telemetry span exporter"),
		filler("f3", "ci pipeline build cache"),
	}

	pastedAsUser := model.Session{
		ID: "pasted-user", Harness: "antigravity", Project: "app", Updated: now,
		Messages: []model.Message{{Role: "user", Text: advisorReport.String(), Time: now}},
	}
	sameAsAssistant := model.Session{
		ID: "same-assistant", Harness: "antigravity", Project: "app", Updated: now,
		Messages: []model.Message{{Role: "assistant", Text: advisorReport.String(), Time: now}},
	}
	pair, err := Run(append(corpus, pastedAsUser, sameAsAssistant), Options{
		Query: "quorum lease",
		Now:   now,
		All:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pair) != 2 {
		t.Fatalf("expected 2 hits, got %d", len(pair))
	}
	if math.Abs(pair[0].Score-pair[1].Score) > 1e-9 {
		t.Fatalf("pasted user document got user-role boost: pasted-user vs assistant scores = %.6f vs %.6f", pair[0].Score, pair[1].Score)
	}

	// 5. Same session with BOTH a pasted report AND a short typed human turn
	// STILL earns userRoleBoost and humanTurnPrior from the typed human turn.
	mixedSession := model.Session{
		ID: "mixed-user", Harness: "antigravity", Project: "app", Updated: now,
		Messages: []model.Message{
			{Role: "user", Text: advisorReport.String(), Time: now},
			{Role: "user", Text: "check quorum lease failover", Time: now},
		},
	}
	mixedHits, err := Run(append(corpus, pastedAsUser, mixedSession), Options{
		Query: "quorum lease",
		Now:   now,
		All:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(mixedHits) != 2 || mixedHits[0].Session.ID != "mixed-user" {
		t.Fatalf("session with short typed human turn lost to pasted-only session: %+v", mixedHits)
	}
	if mixedHits[0].Score <= mixedHits[1].Score*humanTurnPrior {
		t.Fatalf("expected mixed session to earn userRoleBoost + humanTurnPrior over pasted-only session: %.4f vs %.4f", mixedHits[0].Score, mixedHits[1].Score)
	}
}
