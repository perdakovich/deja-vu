package usage

import (
	"math"
	"os"
	"testing"
	"time"
)

func TestInspectRestoredInServedAndWorn(t *testing.T) {
	dir := usageDir(t)
	now := time.Now().UTC()
	appendEventForTest(t, dir, Event{Time: now.Add(-2 * time.Hour), Kind: KindInspect, Bytes: 250, Sessions: 1, RawBytes: 2500, SessionIDs: []string{"s-inspect"}})
	appendEventForTest(t, dir, Event{Time: now.Add(-time.Hour), Kind: KindShow, Bytes: 120, Sessions: 1, SessionIDs: []string{"s-show"}})
	appendEventForTest(t, dir, Event{Time: now.Add(-30 * time.Minute), Kind: KindContextShort, Bytes: 120, Sessions: 1, SessionIDs: []string{"s-ctx-short"}})

	worn := WornSessions(dir)
	if worn["s-inspect"] != 1 {
		t.Fatalf("WornSessions missing inspect: %v", worn)
	}
	if worn["s-show"] != 0 || worn["s-ctx-short"] != 0 {
		t.Fatalf("WornSessions should not include show/context short unless servedKind: %v", worn)
	}

	rankWorn := WornSessionsForRanking(dir)
	for _, id := range []string{"s-inspect", "s-show", "s-ctx-short"} {
		if rankWorn[id] != 1 {
			t.Fatalf("WornSessionsForRanking[%q] = %d, want 1 (%v)", id, rankWorn[id], rankWorn)
		}
	}

	imp := Impact(dir)
	if imp.Recalls != 1 || imp.ServedBytes != 250 || imp.RawBytes != 2500 {
		t.Fatalf("Impact missed inspect event: %+v", imp)
	}
}

func TestEpisodicDeduplicationCollapsesPaginationBursts(t *testing.T) {
	dir := usageDir(t)
	base := time.Now().UTC().Add(-3 * time.Hour)

	// 19 consecutive KindInspect calls by the same caller within 10 minutes -> 1 episode!
	for i := range 19 {
		appendEventForTest(t, dir, Event{
			Time:       base.Add(time.Duration(i*20) * time.Second),
			Kind:       KindInspect,
			Bytes:      500,
			Sessions:   1,
			Into:       "caller-a",
			SessionIDs: []string{"paginated"},
		})
	}
	// A distinct caller opening the same session starts a second episode.
	appendEventForTest(t, dir, Event{
		Time:       base.Add(5 * time.Minute),
		Kind:       KindContext,
		Bytes:      500,
		Sessions:   1,
		Into:       "caller-b",
		SessionIDs: []string{"paginated"},
	})
	// Same caller-a coming back 45 minutes later (> 30m episodeWindow) starts a third episode.
	appendEventForTest(t, dir, Event{
		Time:       base.Add(50 * time.Minute),
		Kind:       KindInspect,
		Bytes:      500,
		Sessions:   1,
		Into:       "caller-a",
		SessionIDs: []string{"paginated"},
	})
	// 19 consecutive anonymous KindInspect calls (Into == "") within 10 minutes -> 1 episode!
	for i := range 19 {
		appendEventForTest(t, dir, Event{
			Time:       base.Add(time.Duration(i*20) * time.Second),
			Kind:       KindInspect,
			Bytes:      500,
			Sessions:   1,
			SessionIDs: []string{"anon-paginated"},
		})
	}

	got := WornSessionsForRanking(dir)
	if got["paginated"] != 3 {
		t.Fatalf("paginated episodes = %d, want 3 (got %v)", got["paginated"], got)
	}
	if got["anon-paginated"] != 1 {
		t.Fatalf("anon-paginated episodes = %d, want 1 (got %v)", got["anon-paginated"], got)
	}
}

func TestACTRUtilityCraswellCascadeAndBounds(t *testing.T) {
	dir := usageDir(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	// Recall listing [r1, r2, r3, r4, r5] followed within 2m by click on r3.
	// Craswell cascade: r1 and r2 accrue skip-above penalty; r3 gets positive open; r4 & r5 get ZERO penalty!
	appendEventForTest(t, dir, Event{
		Time:       now.Add(-time.Hour),
		Kind:       KindRecall,
		Bytes:      400,
		Sessions:   5,
		Into:       "agent-1",
		SessionIDs: []string{"r1", "r2", "r3", "r4", "r5"},
	})
	appendEventForTest(t, dir, Event{
		Time:       now.Add(-58 * time.Minute),
		Kind:       KindContext,
		Bytes:      300,
		Sessions:   1,
		Into:       "agent-1",
		SessionIDs: []string{"r3"},
	})

	// Abandoned top-5 recall listing after >= 10m (no open) -> gentle abandonment demotion.
	appendEventForTest(t, dir, Event{
		Time:       now.Add(-2 * time.Hour),
		Kind:       KindRecall,
		Bytes:      400,
		Sessions:   3,
		Into:       "agent-2",
		SessionIDs: []string{"ab1", "ab2", "ab3"},
	})

	// Chronic noisy hub shown 200 times with 0 opens + hyper-active session opened 50 times -> strict bounds (0.85, 1.35).
	for i := range 200 {
		appendEventForTest(t, dir, Event{
			Time:       now.Add(-time.Duration(30+i) * time.Minute),
			Kind:       KindRecall,
			Bytes:      100,
			Sessions:   1,
			SessionIDs: []string{"noisy-hub"},
		})
	}
	for i := range 50 {
		appendEventForTest(t, dir, Event{
			Time:       now.Add(-time.Duration(i+1) * time.Hour),
			Kind:       KindContext,
			Bytes:      100,
			Sessions:   1,
			Into:       "caller-" + string(rune('a'+i%26)),
			SessionIDs: []string{"star-session"},
		})
	}

	u := ACTRUtility(dir, now)
	if u["r1"] >= 1.0 || u["r2"] >= 1.0 {
		t.Fatalf("ranks above clicked r3 should be demoted: r1=%v r2=%v", u["r1"], u["r2"])
	}
	if u["r1"] >= u["r2"] {
		t.Fatalf("rank 1 (p_exam=1.0) should be penalized more than rank 2 (p_exam=0.631): r1=%v r2=%v", u["r1"], u["r2"])
	}
	if u["r3"] <= 1.0 {
		t.Fatalf("clicked r3 should be boosted > 1.0: r3=%v", u["r3"])
	}
	if _, penalized := u["r4"]; penalized {
		t.Fatalf("rank below deepest click r4 must accrue ZERO penalty, got %v", u["r4"])
	}
	if _, penalized := u["r5"]; penalized {
		t.Fatalf("rank below deepest click r5 must accrue ZERO penalty, got %v", u["r5"])
	}
	if u["ab1"] >= 1.0 || u["ab2"] >= 1.0 || u["ab3"] >= 1.0 {
		t.Fatalf("abandoned listing should gently demote top-5: ab1=%v ab2=%v ab3=%v", u["ab1"], u["ab2"], u["ab3"])
	}
	if u["ab1"] >= u["ab2"] || u["ab2"] >= u["ab3"] {
		t.Fatalf("abandoned penalties should decay with rank: %v %v %v", u["ab1"], u["ab2"], u["ab3"])
	}

	for id, m := range u {
		if math.IsNaN(m) || m <= 0.85 || m >= 1.35 {
			t.Fatalf("ACTRUtility[%q] = %v violates strict (0.85, 1.35) bound", id, m)
		}
	}
	if u["noisy-hub"] <= 0.85 || u["noisy-hub"] >= 0.86 {
		t.Fatalf("noisy-hub = %v, expected near lower asymptote > 0.85", u["noisy-hub"])
	}
	if u["star-session"] <= 1.34 || u["star-session"] >= 1.35 {
		t.Fatalf("star-session = %v, expected near upper asymptote < 1.35", u["star-session"])
	}
}

func TestACTRPetrovRotationPreservesHistory(t *testing.T) {
	dir := usageDir(t)
	now := time.Now().UTC()

	// Seed 4000 old events (>20d) so rotate(p) drops them via cutoff or keepAtLeast,
	// including 3 episodic opens for "old-gold" (first == last timestamp case included!).
	for i := range 3 {
		appendEventForTest(t, dir, Event{
			Time:       now.Add(-time.Duration(25-i) * 24 * time.Hour),
			Kind:       KindInspect,
			Bytes:      200,
			Sessions:   1,
			Into:       "c",
			SessionIDs: []string{"old-gold"},
		})
	}
	// Single-point open at exact same timestamp (T_first == T_last edge case).
	appendEventForTest(t, dir, Event{
		Time:       now.Add(-22 * 24 * time.Hour),
		Kind:       KindContext,
		Bytes:      200,
		Sessions:   1,
		Into:       "c",
		SessionIDs: []string{"single-old"},
	})
	// Pad log past rotateAt with events older than 14 days plus 2 recent events.
	pad := Event{Time: now.Add(-20 * 24 * time.Hour), Kind: KindSearch, Bytes: 100, SessionIDs: []string{"pad-pad-pad-pad-pad-pad-pad-pad-pad"}}
	for {
		appendEventForTest(t, dir, pad)
		fi, err := os.Stat(Path(dir))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() >= rotateAt {
			break
		}
	}
	appendEventForTest(t, dir, Event{Time: now.Add(-time.Hour), Kind: KindRecall, Bytes: 50, Sessions: 1, SessionIDs: []string{"fresh-rec"}})

	// Trigger rotation via Record.
	Record(dir, KindHook, 10)

	if _, err := os.Stat(ACTRPath(dir)); err != nil {
		t.Fatalf("expected %s to be written on rotation: %v", ACTRPath(dir), err)
	}
	u := ACTRUtility(dir, now)
	if u["old-gold"] <= 1.0 {
		t.Fatalf("old-gold lost activation after rotation: %v", u["old-gold"])
	}
	if u["single-old"] <= 1.0 || math.IsNaN(u["single-old"]) {
		t.Fatalf("single-old (T_first == T_last) failed Petrov fallback: %v", u["single-old"])
	}

	// Verify extreme skip/open stress + future clock skew stay strictly within (0.85, 1.35).
	stressDir := usageDir(t)
	for i := range 1000 {
		appendEventForTest(t, stressDir, Event{Time: now.Add(-time.Duration(i+1) * time.Minute), Kind: KindRecall, Bytes: 50, Sessions: 1, SessionIDs: []string{"mega-skip"}})
	}
	for i := range 1000 {
		appendEventForTest(t, stressDir, Event{Time: now.Add(-time.Duration(i+1) * time.Hour), Kind: KindContext, Bytes: 50, Sessions: 1, Into: "u", SessionIDs: []string{"mega-open"}})
	}
	// Future clock skew (>1y ahead) must be ignored.
	appendEventForTest(t, stressDir, Event{Time: now.AddDate(1, 0, 0), Kind: KindContext, Bytes: 50, Sessions: 1, SessionIDs: []string{"clock-skew"}})
	su := ACTRUtility(stressDir, now)
	if su["mega-skip"] <= 0.85 || su["mega-skip"] >= 1.0 {
		t.Fatalf("mega-skip out of (0.85, 1.0): %v", su["mega-skip"])
	}
	if su["mega-open"] <= 1.0 || su["mega-open"] >= 1.35 {
		t.Fatalf("mega-open out of (1.0, 1.35): %v", su["mega-open"])
	}
	if _, leaked := su["clock-skew"]; leaked {
		t.Fatalf("future clock-skew event leaked into ACTRUtility: %v", su["clock-skew"])
	}
}

func TestCoOpenEdgesMemexTrails(t *testing.T) {
	dir := usageDir(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	// Episode 1 (caller-1, 1h ago): opens s1 and s2 (with pagination repeats).
	appendEventForTest(t, dir, Event{Time: now.Add(-60 * time.Minute), Kind: KindInspect, Bytes: 100, Sessions: 1, Into: "caller-1", SessionIDs: []string{"s1"}})
	appendEventForTest(t, dir, Event{Time: now.Add(-59 * time.Minute), Kind: KindInspect, Bytes: 100, Sessions: 1, Into: "caller-1", SessionIDs: []string{"s1"}})
	appendEventForTest(t, dir, Event{Time: now.Add(-55 * time.Minute), Kind: KindContext, Bytes: 100, Sessions: 1, Into: "caller-1", SessionIDs: []string{"s2"}})

	// Episode 2 (caller-1, 5h later > 30m): opens s1 and s2 again -> Count = 2!
	appendEventForTest(t, dir, Event{Time: now.Add(-360 * time.Minute), Kind: KindContext, Bytes: 100, Sessions: 1, Into: "caller-1", SessionIDs: []string{"s1"}})
	appendEventForTest(t, dir, Event{Time: now.Add(-350 * time.Minute), Kind: KindResource, Bytes: 100, Sessions: 1, Into: "caller-1", SessionIDs: []string{"s2"}})

	// Separate caller-2 opens s3 5m after caller-1 opened s1 -> must NOT bridge across distinct callers!
	appendEventForTest(t, dir, Event{Time: now.Add(-56 * time.Minute), Kind: KindContext, Bytes: 100, Sessions: 1, Into: "caller-2", SessionIDs: []string{"s3"}})

	edges := CoOpenEdges(dir, now)
	if len(edges) != 1 {
		t.Fatalf("edges = %+v, want 1 edge (s1, s2)", edges)
	}
	e := edges[0]
	if e.A != "s1" || e.B != "s2" || e.Count != 2 || e.Weight <= 0 {
		t.Fatalf("unexpected CoOpenEdge: %+v", e)
	}
}

func TestACTRRecentSkipsNotMaskedByOldSkips(t *testing.T) {
	dir := usageDir(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	// 200 abandoned recalls 13 days ago must NOT exhaust a cap that blinds
	// ACTRUtility to 12 fresh abandoned recalls today vs 1 open today (<8% CTR).
	for i := range 200 {
		appendEventForTest(t, dir, Event{
			Time:       now.Add(-13*24*time.Hour - time.Duration(i)*time.Minute),
			Kind:       KindRecall,
			Bytes:      80,
			Sessions:   1,
			SessionIDs: []string{"chronic-hub"},
		})
	}
	for i := range 12 {
		appendEventForTest(t, dir, Event{
			Time:       now.Add(-time.Duration(15+i) * time.Minute),
			Kind:       KindRecall,
			Bytes:      80,
			Sessions:   1,
			SessionIDs: []string{"chronic-hub"},
		})
	}
	appendEventForTest(t, dir, Event{
		Time:       now.Add(-20 * time.Minute),
		Kind:       KindContext,
		Bytes:      80,
		Sessions:   1,
		Into:       "c1",
		SessionIDs: []string{"chronic-hub"},
	})

	u := ACTRUtility(dir, now)
	if u["chronic-hub"] >= 1.0 || u["chronic-hub"] <= 0.85 {
		t.Fatalf("chronic-hub with <8%% recent CTR should stay demoted in (0.85, 1.0), got %v", u["chronic-hub"])
	}
}
