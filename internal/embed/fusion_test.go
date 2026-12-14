package embed

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/search"
)

// unit returns a unit vector in dim dimensions at angle theta (radians) from
// axis 0, rotated into axis k.
func unitAt(dim, k int, cos float64) []float32 {
	v := make([]float32, dim)
	v[0] = float32(cos)
	v[k] = float32(math.Sqrt(max(0, 1-cos*cos)))
	return v
}

// noiseSidecar is a store of n random unit vectors in dim dimensions: what
// an unrelated corpus looks like to a query on axis 0.
func noiseSidecar(n, dim int, seed int64) Sidecar {
	r := rand.New(rand.NewSource(seed))
	s := Sidecar{Model: "m", Dim: dim}
	for i := range n {
		v := make([]float32, dim)
		var norm float64
		for j := range v {
			x := r.NormFloat64()
			v[j] = float32(x)
			norm += x * x
		}
		for j := range v {
			v[j] /= float32(math.Sqrt(norm))
		}
		s.Vectors = append(s.Vectors, Vector{Key: model.SessionKey("claude", "noise"+itoa(i)), Values: v})
	}
	return s
}

func itoa(i int) string { return strconv.Itoa(i) }

func axis(dim int) []float32 {
	q := make([]float32, dim)
	q[0] = 1
	return q
}

// The best of N unrelated passages is noise however high its cosine: EB-TailZ
// must give the whole noise store zero evidence, which is what lets a query
// about something the store never held abstain instead of promoting the
// nearest stranger.
func TestEBTailZAbstainsOnOutOfDistributionNoise(t *testing.T) {
	for _, dim := range []int{384, 768} {
		for _, n := range []int{8, 100, 2000} {
			s := noiseSidecar(n, dim, int64(n*dim))
			q := axis(dim)
			bg := queryBackground(q, s)
			for _, v := range s.Vectors {
				if e := bg.evidence(Cosine(q, v.Values)); e != 0 {
					t.Fatalf("dim=%d n=%d: noise vector got evidence %.3f (cos %.3f, med %.3f, sigma %.3f, tau %.2f)", dim, n, e, Cosine(q, v.Values), bg.med, bg.sigma, bg.tau)
				}
			}
			// And a genuinely close passage still counts.
			if e := bg.evidence(0.6); e <= 0 {
				t.Fatalf("dim=%d n=%d: cos 0.6 against a noise background got no evidence", dim, n)
			}
		}
	}
}

// A sidecar that records its corpus dispersion (DJV2) shrinks by it: on a
// low-dimensional store where the slope rule underestimates the spread, the
// recorded figure is what keeps the best of N strangers below the onset.
func TestEBTailZUsesRecordedCorpusSigma(t *testing.T) {
	const dim = 64
	for _, n := range []int{8, 100, 2000} {
		s := noiseSidecar(n, dim, int64(n))
		q := axis(dim)
		sample := make([]float64, 0, len(s.Vectors))
		for _, v := range s.Vectors {
			sample = append(sample, Cosine(q, v.Values))
		}
		// The noise spread of a 64-dimensional sphere: 1/sqrt(64).
		bg := newBackground(sample, n, 1/math.Sqrt(dim))
		// On eight vectors the extreme-value threshold is low by design — the
		// best of eight strangers is not far out — so a rare draw may show a
		// trace of evidence; from a hundred on, none.
		limit := 0.0
		if n < 100 {
			limit = 0.1
		}
		for _, c := range sample {
			if e := bg.evidence(c); e > limit {
				t.Fatalf("n=%d: noise cos %.3f got evidence %.3f with the recorded sigma", n, c, e)
			}
		}
		if e := bg.evidence(0.9); e < 1 {
			t.Fatalf("n=%d: cos 0.9 got evidence %.3f", n, e)
		}
	}
}

// An anisotropic model puts every vector in one cone: unrelated passages
// score 0.7 and a relevant one 0.85. Evidence must be read relative to the
// cone, not on the raw cosine — and the same store shifted and scaled
// (an affine map of every cosine) must rank identically.
func TestEBTailZIsConeAndAffineInvariant(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	sample := make([]float64, 512)
	for i := range sample {
		sample[i] = 0.70 + 0.02*r.NormFloat64()
	}
	// sigma_corpus that scales with the map, as a recorded one does.
	base := newBackground(sample, 5000, 0.02)
	cands := []float64{0.86, 0.80, 0.76, 0.72, 0.70}
	ev := make([]float64, len(cands))
	for i, c := range cands {
		ev[i] = base.evidence(c)
	}
	if ev[0] <= 0 {
		t.Fatalf("a passage far above the cone got no evidence: %v", ev)
	}
	if ev[3] != 0 || ev[4] != 0 {
		t.Fatalf("passages inside the cone got evidence: %v", ev)
	}
	for i := 1; i < len(ev); i++ {
		if ev[i] > ev[i-1] {
			t.Fatalf("evidence not monotone in cosine: %v", ev)
		}
	}
	const a, b = 0.5, 0.2
	mapped := make([]float64, len(sample))
	for i, c := range sample {
		mapped[i] = a*c + b
	}
	shifted := newBackground(mapped, 5000, 0.02*a)
	for i, c := range cands {
		got := shifted.evidence(a*c + b)
		if math.Abs(got-ev[i]) > 1e-9 {
			t.Fatalf("affine map changed evidence for cos %.2f: %.6f vs %.6f", c, got, ev[i])
		}
	}
}

// The calibration the fusion is built on: evidence starts at 1.0 tau and
// reaches 1 at 1.5 tau, capped at 1.5.
func TestEBTailZCalibration(t *testing.T) {
	b := background{med: 0.3, sigma: 0.05, tau: math.Sqrt(2 * math.Log(1000))}
	at := func(z float64) float64 { return b.evidence(b.med + z*b.sigma) }
	if got := at(1.0 * b.tau); math.Abs(got) > 1e-9 {
		t.Fatalf("onset: %v", got)
	}
	if got := at(1.5 * b.tau); math.Abs(got-1) > 1e-9 {
		t.Fatalf("unit point: %v", got)
	}
	if got := at(10 * b.tau); got != evidenceCap {
		t.Fatalf("cap: %v", got)
	}
	if got := (background{}).evidence(0.9); got != 0 {
		t.Fatalf("degenerate background gave evidence %v", got)
	}
	if got := b.evidence(math.NaN()); got != 0 {
		t.Fatalf("NaN cosine gave evidence %v", got)
	}
	// Small stores: the median of two cosines is a candidate itself, so the
	// geometric null stands in and the threshold still exists.
	small := newBackground([]float64{0.9, 0.1}, 2, 0)
	if small.med != 0 || small.tau <= 0 || small.sigma < fallbackSigmaFloor {
		t.Fatalf("small-store background = %+v", small)
	}
}

func TestCorpusSigmaContractAndFallback(t *testing.T) {
	if got := corpusSigmaOf(Sidecar{}, 0.6); math.Abs(got-0.085*0.4) > 1e-12 {
		t.Fatalf("DJV1 fallback = %v", got)
	}
	if got := corpusSigmaOf(Sidecar{}, 0.99); got != fallbackSigmaFloor {
		t.Fatalf("fallback floor = %v", got)
	}
	// The newBackground guard holds against NaN/Inf/negative too.
	for _, bad := range []float64{math.NaN(), math.Inf(1), -1, 0} {
		bg := newBackground(make([]float64, 10), 10, bad)
		if math.IsNaN(bg.sigma) || bg.sigma <= 0 {
			t.Fatalf("sigma_corpus %v gave sigma %v", bad, bg.sigma)
		}
	}
}

// A store embedded only in part: 30% of the sessions were indexed after the
// last `deja embed`. Fusion must never rank below lexical-only for them —
// reciprocal rank used to drop the unembedded leader below every embedded
// session the lexical pass ranked under it.
func TestFusionWithStalePartialCoverageNeverFallsBelowLexical(t *testing.T) {
	const dim = 32
	s := noiseSidecar(200, dim, 3)
	var hits []search.Hit
	for i := range 10 {
		id := "s" + itoa(i)
		hits = append(hits, search.Hit{Session: model.Session{ID: id, Harness: "claude"}, Score: float64(20 - i), LexRaw: float64(20 - i), Count: 1, Tier: search.TierExact})
		// 30% unembedded: s0, s3, s6.
		if i%3 == 0 {
			continue
		}
		s.Vectors = append(s.Vectors, Vector{Key: model.SessionKey("claude", id), Values: unitAt(dim, 1+i, 0.05)})
	}
	got := rerankWithQuery(append([]search.Hit(nil), hits...), axis(dim), s)
	for i, h := range got {
		if h.Session.ID != hits[i].Session.ID {
			t.Fatalf("unrelated vectors reordered the lexical page at %d: %s, want %s", i, h.Session.ID, hits[i].Session.ID)
		}
	}
}

// With every embedded neighbour showing strong evidence, a fresh unembedded
// session borrows it — but never more than its own lexical share, so it
// cannot pass a session that beats it on both legs.
func TestCohortImputationIsClampedToLexicalShare(t *testing.T) {
	const dim = 256
	s := noiseSidecar(300, dim, 5)
	hits := []search.Hit{
		{Session: model.Session{ID: "a", Harness: "claude"}, LexRaw: 10, Score: 10, Count: 1},
		{Session: model.Session{ID: "fresh", Harness: "claude"}, LexRaw: 4, Score: 4, Count: 1},
		{Session: model.Session{ID: "b", Harness: "claude"}, LexRaw: 3, Score: 3, Count: 1},
	}
	s.Vectors = append(s.Vectors,
		Vector{Key: "claude:a", Values: unitAt(dim, 1, 0.97)},
		Vector{Key: "claude:b", Values: unitAt(dim, 2, 0.97)},
	)
	got := rerankWithQuery(hits, axis(dim), s)
	if got[0].Session.ID != "a" {
		t.Fatalf("leader on both legs lost the top: %s", got[0].Session.ID)
	}
	var fresh, b float64
	for _, h := range got {
		switch h.Session.ID {
		case "fresh":
			fresh = h.Score
		case "b":
			b = h.Score
		}
	}
	// fresh: p=0.4, imputed min(0.4, cohort<=1) = 0.4 -> symmetric (0.4+0.4)/2.
	want := (0.4 + 0.4) / 2
	if math.Abs(fresh-want) > 1e-9 {
		t.Fatalf("fresh fused %.6f, want clamped %.6f", fresh, want)
	}
	// b holds less keyword evidence but its own strong cosine: real
	// evidence is not capped the way borrowed evidence is.
	if b <= fresh {
		t.Fatalf("own evidence (b=%.4f) did not beat clamped borrowed evidence (fresh=%.4f)", b, fresh)
	}
	// No embedded neighbour at all: nothing is borrowed, lexical order stands.
	bare := []search.Hit{
		{Session: model.Session{ID: "x", Harness: "claude"}, LexRaw: 5, Count: 1},
		{Session: model.Session{ID: "y", Harness: "claude"}, LexRaw: 4, Count: 1},
	}
	got = rerankWithQuery(bare, axis(dim), noiseSidecar(50, dim, 9))
	if got[0].Session.ID != "x" {
		t.Fatalf("unembedded page reordered: %+v", got)
	}
	if math.Abs(got[1].Score-0.8/2) > 1e-12 {
		t.Fatalf("unembedded hit borrowed evidence with no embedded neighbour: %v", got[1].Score)
	}
}

// At full coverage a session the lexical pass ranked second but which stands
// far out of the cosine tail overtakes a keyword leader the vectors call
// noise — the hybrid lift.
func TestFullCoverageHybridLiftsSemanticAnswer(t *testing.T) {
	const dim = 32
	s := noiseSidecar(400, dim, 11)
	hits := []search.Hit{
		{Session: model.Session{ID: "loud", Harness: "claude"}, LexRaw: 10, Count: 5},
		{Session: model.Session{ID: "answer", Harness: "claude"}, LexRaw: 8, Count: 1},
	}
	s.Vectors = append(s.Vectors,
		Vector{Key: "claude:loud", Values: unitAt(dim, 1, 0.0)},
		Vector{Key: "claude:answer", Values: unitAt(dim, 2, 0.95)},
	)
	got := rerankWithQuery(hits, axis(dim), s)
	if got[0].Session.ID != "answer" {
		t.Fatalf("hybrid did not lift the semantic answer: %s first", got[0].Session.ID)
	}
	// Vector-only extras below the floor of evidence never pass a lexical hit.
	extra := []search.Hit{{Session: model.Session{ID: "stranger", Harness: "claude"}, Score: 0.2, Tier: search.TierSemantic}}
	got = fuseHybrid(hits, extra, axis(dim), s)
	if got[len(got)-1].Session.ID != "stranger" {
		t.Fatalf("a noise-level vector-only hit outranked lexical hits: %+v", got)
	}
	// When lexical only partially covers a paraphrase query (LexCov < 1) and is
	// semantically unrelated, a strong vector-only hit decisively overtakes it.
	partialLex := []search.Hit{
		{Session: model.Session{ID: "loud", Harness: "claude"}, LexRaw: 2.0, LexCov: 0.25, Score: 2, Count: 1, Tier: search.TierRelevance},
	}
	goldVec := []search.Hit{
		{Session: model.Session{ID: "gold", Harness: "claude"}, Score: 0.92, Tier: search.TierSemantic},
	}
	got = fuseHybrid(partialLex, goldVec, axis(dim), s)
	if got[0].Session.ID != "gold" {
		t.Fatalf("vector-only gold hit did not beat weak partial lexical hit: %s first (scores %.3f vs %.3f)", got[0].Session.ID, got[0].Score, got[1].Score)
	}
	// Two strong cosines above 1.3125*tau_N must not flatline at 1.5 == 1.5:
	// cos=0.96 with slightly lower lexical score beats cos=0.65.
	s2 := noiseSidecar(400, dim, 17)
	s2.Vectors = append(s2.Vectors,
		Vector{Key: "claude:med", Values: unitAt(dim, 1, 0.65)},
		Vector{Key: "claude:exact", Values: unitAt(dim, 2, 0.96)},
	)
	twoStrong := []search.Hit{
		{Session: model.Session{ID: "med", Harness: "claude"}, LexRaw: 10, Count: 2},
		{Session: model.Session{ID: "exact", Harness: "claude"}, LexRaw: 8, Count: 1},
	}
	got = rerankWithQuery(twoStrong, axis(dim), s2)
	if got[0].Session.ID != "exact" {
		t.Fatalf("high-cosine candidates saturated together: %s first (%.4f vs %.4f)", got[0].Session.ID, got[0].Score, got[1].Score)
	}
}

func TestStrongLexicalBypassNeedsAllThreeSignals(t *testing.T) {
	lead := func(l1, l2 float64, strict bool) []search.Hit {
		tier := search.TierRelevance
		if strict {
			tier = search.TierExact
		}
		return []search.Hit{{LexRaw: l1, Tier: tier}, {LexRaw: l2, Tier: tier}}
	}
	for _, tc := range []struct {
		name  string
		hits  []search.Hit
		query string
		want  bool
	}{
		{"exact symbol, clear lead", lead(10, 5, true), "fix parseConfig_v2 crash", true},
		{"camelCase identifier, clear lead", lead(10, 5, true), "how does RerankAndFuse work", true},
		{"sentence caps is not camelCase", lead(10, 1, true), "Why did Postgres stop answering", false},
		{"exact path, clear lead", lead(10, 6, true), "internal/embed/rerank.go fusion", true},
		{"quoted phrase", lead(10, 2, true), `"connection reset by peer"`, true},
		{"paraphrase never bypasses", lead(10, 1, true), "how did we make search understand meaning", false},
		{"narrow lead", lead(10, 8, true), "parseConfig_v2", false},
		{"not strict", lead(10, 1, false), "parseConfig_v2", false},
		{"bare number is a value", lead(10, 1, true), "port 8080 refused", false},
		{"flag alone is not a name", lead(10, 1, true), "--verbose output", false},
	} {
		if got := strongLexical(tc.hits, tc.query); got != tc.want {
			t.Errorf("%s: strongLexical = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestStrongLexicalExactPoolConcreteVsAdversarial(t *testing.T) {
	exactPool := func(scores ...float64) []search.Hit {
		out := make([]search.Hit, len(scores))
		for i, sc := range scores {
			out[i] = search.Hit{LexRaw: sc, Score: sc, Tier: search.TierExact}
		}
		return out
	}

	narrowThree := exactPool(10.0, 9.6, 9.2)
	for _, q := range []string{
		"copyMessageShapes",
		"scrubSwapped",
		"internal/embed/rerank.go",
		"internal/embed/rerank.go fusion",
		"god-compiler.lock",
		`"exact quoted phrase"`,
	} {
		if !StrongLexical(narrowThree, q) {
			t.Errorf("StrongLexical(%q) with 3 narrow-margin exact hits = false, want true", q)
		}
	}

	// Adversarial non-concrete queries (polysemous single words, multi-word
	// exact, and RU->EN paraphrases) MUST NOT bypass semantic reranking even
	// with >=3 exact hits.
	for _, q := range []string{
		"docker",
		"auth",
		"proxy",
		"migration",
		"sqlite lock",
		"systemd memory",
		"oauth callback",
		"отключить прокси для локалхоста",
	} {
		if StrongLexical(narrowThree, q) {
			t.Errorf("StrongLexical(%q) with 3 exact hits = true, want false (adversarial non-concrete)", q)
		}
	}

	// Fewer than 3 positive-strength exact hits with a narrow lead must still
	// defer to the dense leg.
	mixedPool := []search.Hit{
		{LexRaw: 10.0, Score: 10.0, Tier: search.TierExact},
		{LexRaw: 9.5, Score: 9.5, Tier: search.TierExact},
		{LexRaw: 0.0, Score: 0.0, Tier: search.TierExact},
	}
	if StrongLexical(mixedPool, "copyMessageShapes") {
		t.Error("StrongLexical bypassed with zero-strength 3rd hit; want false")
	}
	closePool := []search.Hit{
		{LexRaw: 10.0, Score: 10.0, Tier: search.TierClose},
		{LexRaw: 9.5, Score: 9.5, Tier: search.TierClose},
		{LexRaw: 9.0, Score: 9.0, Tier: search.TierClose},
	}
	if StrongLexical(closePool, "copyMessageShapes") {
		t.Error("StrongLexical bypassed on TierClose hits; want false")
	}

	strictRelPool := []search.Hit{
		{LexRaw: 10.0, Score: 10.0, Tier: search.TierRelevance, Strict: true},
		{LexRaw: 9.6, Score: 9.6, Tier: search.TierRelevance, Strict: true},
		{LexRaw: 9.2, Score: 9.2, Tier: search.TierRelevance, Strict: true},
	}
	if !StrongLexical(strictRelPool, "internal/embed/rerank.go fusion") {
		t.Error("StrongLexical = false for 3 Strict TierRelevance hits on concrete path; want true")
	}
}

// The sidecar's model name records the passage prefix it was embedded with.
// "Document: " pairs with "Query: ", and with nothing configured that pairing
// is applied; a configured prefix — even an empty one — is never overridden.
func TestQueryPrefixAutoPairsWithDocumentSidecar(t *testing.T) {
	var mu sync.Mutex
	var inputs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		inputs = append(inputs, body.Input...)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1,0]}]}`))
	}))
	defer srv.Close()
	doc := Sidecar{Model: "jina-embeddings-v5|Document: "}
	plain := Sidecar{Model: "nomic-embed-text"}

	t.Setenv("DEJA_EMBED_QUERY_PREFIX", "")
	c := &Client{URL: srv.URL, Model: "pair-test", queryPrefixSet: true}
	if got := c.queryPrefixFor(doc); got != "" {
		t.Fatalf("an explicitly empty prefix was overridden: %q", got)
	}
	unsetEnv(t, "DEJA_EMBED_QUERY_PREFIX")
	c = &Client{URL: srv.URL, Model: "pair-test"}
	if got := c.queryPrefixFor(doc); got != "Query: " {
		t.Fatalf("Document sidecar did not pair: %q", got)
	}
	if got := c.queryPrefixFor(Sidecar{Model: "omni-small|Document:"}); got != "Query: " {
		t.Fatalf("trimmed Document sidecar did not pair: %q", got)
	}
	if got := c.queryPrefixFor(plain); got != "" {
		t.Fatalf("plain sidecar got a prefix: %q", got)
	}
	if got := (&Client{QueryPrefix: "query: "}).queryPrefixFor(doc); got != "query: " {
		t.Fatalf("configured prefix overridden: %q", got)
	}
	if _, err := c.embedQueryFor(context.Background(), doc, "лимит"); err != nil {
		t.Fatal(err)
	}
	if c.QueryPrefix != "" {
		t.Fatal("pairing mutated the client")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(inputs) != 1 || inputs[0] != "Query: лимит" {
		t.Fatalf("endpoint saw %q", inputs)
	}
}

func unsetEnv(t *testing.T, k string) {
	t.Helper()
	t.Setenv(k, "")
	if err := os.Unsetenv(k); err != nil {
		t.Fatal(err)
	}
}

// The dense leg's prior favours the replaced fact (cosine 1 against 0), and
// fusion alone puts it first. RerankAndFuse applies the view as of now after
// fusing, so the correction leads and the replaced hit names it; a question
// about the past keeps the fused order.
func TestRerankAndFuseAppliesViewAsOfAfterFusion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1,0,0,0]}]}`))
	}))
	defer srv.Close()
	now := time.Now()
	mk := func(id, port string, at time.Time, lex float64) search.Hit {
		return search.Hit{Session: model.Session{ID: id, Harness: "claude", Project: "api", Updated: at},
			Snippets: []string{"postgres listens on port " + port + " for the staging database cluster"},
			LexRaw:   lex, Score: lex, Count: 1}
	}
	sc := noiseSidecar(200, 4, 1)
	sc.Vectors = append(sc.Vectors,
		Vector{Key: "claude:old", Values: []float32{1, 0, 0, 0}},
		Vector{Key: "claude:new", Values: []float32{0, 1, 0, 0}},
	)
	client := &Client{URL: srv.URL, Model: "view-test", HTTP: srv.Client()}
	hits := []search.Hit{mk("old", "5432", now.Add(-5*time.Hour), 1), mk("new", "6433", now.Add(-time.Minute), 1)}
	fusedOnly := fuseHybrid(append([]search.Hit(nil), hits...), nil, []float32{1, 0, 0, 0}, sc)
	if fusedOnly[0].Session.ID != "old" {
		t.Fatalf("precondition: the dense prior should favour the replaced fact, got %s", fusedOnly[0].Session.ID)
	}
	o := search.Options{Query: "what port does postgres listen on", Now: now}
	got, _, err := RerankAndFuse(context.Background(), "", append([]search.Hit(nil), hits...), o, sc, client)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Session.ID != "new" || got[1].SupersededBy != "new" {
		t.Fatalf("view not applied after fusion: %s first, superseded_by %q", got[0].Session.ID, got[1].SupersededBy)
	}
	o.Query = "what port did postgres use before"
	got, _, err = RerankAndFuse(context.Background(), "", append([]search.Hit(nil), hits...), o, sc, client)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Session.ID != "old" {
		t.Fatalf("historical query rewritten: %s first", got[0].Session.ID)
	}
}
