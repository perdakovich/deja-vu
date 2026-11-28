package embed

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestCorpusSigmaConsistentSDUnitsAcrossDJV2AndDJV3(t *testing.T) {
	const (
		nVecs = 200
		dim   = 1024
	)
	rng := rand.New(rand.NewSource(777))
	vecs := make([]Vector, nVecs)
	for i := range nVecs {
		v := make([]float32, dim)
		var norm float64
		for d := range dim {
			x := rng.NormFloat64()
			v[d] = float32(x)
			norm += x * x
		}
		inv := float32(1.0 / math.Sqrt(norm))
		for d := range dim {
			v[d] *= inv
		}
		vecs[i] = Vector{
			Offset: int64(i * 64),
			Ident:  uint64(i + 1),
			Key:    model.SessionKey("claude", "s"+itoa(i)),
			Values: v,
		}
	}
	car := Sidecar{Model: "m", Generation: "g", Dim: dim, Covered: nVecs, Vectors: vecs}
	wantSD := 1.0 / math.Sqrt(float64(dim))

	// 1. DJV3 sidecar
	dir3 := filepath.Join(t.TempDir(), "djv3.db")
	if err := os.MkdirAll(dir3, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := write(dir3, car); err != nil {
		t.Fatal(err)
	}
	r3, err := Read(dir3)
	if err != nil {
		t.Fatal(err)
	}
	m3, err := OpenMmap(dir3)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m3.Close() }()

	s3 := r3.CorpusSigma()
	if math.Abs(s3-m3.CorpusSigma()) > 1e-6 {
		t.Fatalf("DJV3 Read vs Mmap CorpusSigma mismatch: %v vs %v", s3, m3.CorpusSigma())
	}
	if s3 < wantSD*0.75 || s3 > wantSD*1.30 {
		t.Fatalf("DJV3 CorpusSigma = %.5f, want true SD ~%.5f (not unscaled 0.6745*SD ~%.5f)", s3, wantSD, 0.6745*wantSD)
	}

	// 2. New DJV2 sidecar (written with djv2FlagSigmaScaled)
	dir2 := filepath.Join(t.TempDir(), "djv2.db")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	f2, err := os.Create(Path(dir2))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDJV2Stream(f2, car); err != nil {
		_ = f2.Close()
		t.Fatal(err)
	}
	_ = f2.Close()

	r2, err := Read(dir2)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := OpenMmap(dir2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2.Close() }()

	if math.Abs(r2.CorpusSigma()-s3) > 0.002 || math.Abs(m2.CorpusSigma()-s3) > 0.002 {
		t.Fatalf("DJV2 CorpusSigma Read=%.5f Mmap=%.5f, want consistent with DJV3 %.5f", r2.CorpusSigma(), m2.CorpusSigma(), s3)
	}

	// 3. Legacy DJV2 file (flags == 0, raw unscaled MAD stored in header[10:14])
	dir2Legacy := filepath.Join(t.TempDir(), "djv2_legacy.db")
	if err := os.MkdirAll(dir2Legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	raw2, err := os.ReadFile(Path(dir2))
	if err != nil {
		t.Fatal(err)
	}
	raw2[9] = 0 // legacy flags == 0
	rawUnscaledMAD := float32(s3 / madToSigma)
	binary.LittleEndian.PutUint32(raw2[10:14], math.Float32bits(rawUnscaledMAD))
	if err := os.WriteFile(Path(dir2Legacy), raw2, 0o600); err != nil {
		t.Fatal(err)
	}
	r2L, err := Read(dir2Legacy)
	if err != nil {
		t.Fatal(err)
	}
	m2L, err := OpenMmap(dir2Legacy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2L.Close() }()
	if math.Abs(r2L.CorpusSigma()-s3) > 1e-4 || math.Abs(m2L.CorpusSigma()-s3) > 1e-4 {
		t.Fatalf("legacy DJV2 (flags=0) CorpusSigma Read=%.5f Mmap=%.5f, want %.5f (1.4826*MAD)", r2L.CorpusSigma(), m2L.CorpusSigma(), s3)
	}
}

func TestEmpiricalBayesConvexShrinkageDoesNotInflateVariance(t *testing.T) {
	// Symmetric sample of size m=64 whose exact 1.4826 * MAD == 0.08.
	const targetSigma = 0.08
	const m = 64
	halfMAD := targetSigma / madToSigma
	sample := make([]float64, m)
	for i := range m / 2 {
		sample[i] = 0.20 - halfMAD
		sample[m/2+i] = 0.20 + halfMAD
	}

	// When sigma_q == sigma_corpus == 0.08, convex shrinkage MUST return 0.08
	// (NOT sqrt(2) * 0.08 = 0.11314!).
	bgEq := newBackground(sample, 1000, targetSigma)
	if math.Abs(bgEq.sigma-targetSigma) > 1e-9 {
		t.Fatalf("equal-variance EB sigma = %.6f, want %.6f (quadrature would be %.6f)",
			bgEq.sigma, targetSigma, targetSigma*math.Sqrt2)
	}

	// At m == 64 (ebPriorWeight == 64), w = 64/(64+64) = 0.5 -> exact variance midpoint.
	const priorSigma = 0.04
	bgBlend := newBackground(sample, 1000, priorSigma)
	wantBlend := math.Sqrt(0.5*targetSigma*targetSigma + 0.5*priorSigma*priorSigma)
	if math.Abs(bgBlend.sigma-wantBlend) > 1e-9 {
		t.Fatalf("m=64 EB convex blend sigma = %.6f, want %.6f", bgBlend.sigma, wantBlend)
	}

	// Below ebMinSample, w == 0 -> exact prior sigmaCorpus.
	bgTiny := newBackground([]float64{0.9, 0.1}, 10, 0.07)
	if math.Abs(bgTiny.sigma-0.07) > 1e-9 {
		t.Fatalf("tiny-sample EB sigma = %.6f, want prior 0.07", bgTiny.sigma)
	}
}

func TestSidakDebiasingNeutralizesMarathonLottery(t *testing.T) {
	// 1. Exact closed-form checks via background.sidakCosine.
	bgUnit := background{med: 0.15, sigma: 0.05, tau: 4.0}
	for _, z := range []float64{-2.5, 0.0, 3.7, 8.2} {
		c := bgUnit.med + z*bgUnit.sigma
		cAdj, zAdj := bgUnit.sidakCosine(c, 1)
		if math.Abs(cAdj-c) > 1e-12 || math.Abs(zAdj-z) > 1e-12 {
			t.Fatalf("sidakCosine(z=%.3f, M=1) = (%.6f, %.6f), want identity", z, cAdj, zAdj)
		}
	}
	// Genuine strong hit inside a marathon session (z=12, M=250) retains strong z_adj (~11.53).
	_, zStrong := bgUnit.sidakCosine(bgUnit.med+12.0*bgUnit.sigma, 250)
	wantStrong := math.Sqrt(144.0 - 2.0*math.Log(250.0))
	if math.Abs(zStrong-wantStrong) > 1e-9 {
		t.Fatalf("sidakCosine(z=12, M=250) zAdj = %.6f, want %.6f", zStrong, wantStrong)
	}
	// Negative z preserves sign when |z|^2 > 2 ln M, and clamps to 0 inside the null band.
	_, zNeg := bgUnit.sidakCosine(bgUnit.med-5.0*bgUnit.sigma, 10)
	if math.Abs(zNeg+math.Sqrt(25.0-2.0*math.Log(10.0))) > 1e-9 {
		t.Fatalf("sidakCosine negative sign broken: got %.6f", zNeg)
	}
	cClamp, zClamp := bgUnit.sidakCosine(bgUnit.med+2.0*bgUnit.sigma, 250)
	if cClamp != bgUnit.med || zClamp != 0 {
		t.Fatalf("sidakCosine inside null band = (%.4f, %.4f), want (med, 0)", cClamp, zClamp)
	}

	// 2. Empirical isotropic null lottery simulation in 128d:
	//    4 marathon sessions (M_uniq = 250 each) vs 40 focused sessions (M_uniq = 2 each).
	const (
		dim       = 128
		nMarathon = 4
		mMarathon = 250
		nFocused  = 40
		mFocused  = 2
		trials    = 150
	)
	rng := rand.New(rand.NewSource(202604))
	randUnit := func() []float32 {
		v := make([]float32, dim)
		var n2 float64
		for d := range dim {
			x := rng.NormFloat64()
			v[d] = float32(x)
			n2 += x * x
		}
		inv := float32(1.0 / math.Sqrt(n2))
		for d := range dim {
			v[d] *= inv
		}
		return v
	}

	var vecs []Vector
	isMarathon := make(map[string]bool)
	mCounts := make(map[string]int)
	var off int64
	var id uint64
	for i := range nMarathon {
		k := model.SessionKey("deepseek", "marathon-"+itoa(i))
		isMarathon[k] = true
		mCounts[k] = mMarathon
		for range mMarathon {
			id++
			off += 64
			vecs = append(vecs, Vector{Offset: off, Ident: id, Key: k, Values: randUnit()})
		}
	}
	for i := range nFocused {
		k := model.SessionKey("claude", "focused-"+itoa(i))
		mCounts[k] = mFocused
		for range mFocused {
			id++
			off += 64
			vecs = append(vecs, Vector{Offset: off, Ident: id, Key: k, Values: randUnit()})
		}
	}

	dir := filepath.Join(t.TempDir(), "sidak.db")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	car := Sidecar{Model: "m", Generation: "g", Dim: dim, Covered: len(vecs), Vectors: vecs}
	if err := write(dir, car); err != nil {
		t.Fatal(err)
	}
	mm, err := OpenMmap(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mm.Close() }()

	counts := mm.SessionUniqueCounts()
	for k, wantM := range mCounts {
		if counts[k] != wantM || mm.SessionUniqueCount(k) != wantM {
			t.Fatalf("SessionUniqueCount(%s) = %d/%d, want %d", k, counts[k], mm.SessionUniqueCount(k), wantM)
		}
	}

	// Verify QueryBackground tau uses session count (N_sessions = 44), not passage count (1080),
	// preventing multiplicity double-counting with Sidak debiasing!
	_, _, tauGot := mm.QueryBackground(randUnit())
	wantTau := math.Sqrt(2 * math.Log(float64(nMarathon+nFocused)))
	if math.Abs(tauGot-wantTau) > 1e-9 {
		t.Fatalf("QueryBackground tau = %.6f, want session-level tau_44 = %.6f", tauGot, wantTau)
	}

	rawMarathonWins := 0
	sidakMarathonWins := 0
	for range trials {
		q := randUnit()
		rawScores := mm.MaxSessionCosines(q, nil)
		bg := mm.queryBackground(q)
		bestRawKey, bestRaw := "", -2.0
		bestSidKey, bestSid := "", -1e9
		for k, c := range rawScores {
			if c > bestRaw {
				bestRaw, bestRawKey = c, k
			}
			_, zAdj := bg.sidakCosine(c, counts[k])
			if zAdj > bestSid {
				bestSid, bestSidKey = zAdj, k
			}
		}
		if isMarathon[bestRawKey] {
			rawMarathonWins++
		}
		if isMarathon[bestSidKey] {
			sidakMarathonWins++
		}
	}
	if rawMarathonWins < trials/2 {
		t.Fatalf("precondition failed: expected raw MaxP marathon lottery dominance, got %d/%d", rawMarathonWins, trials)
	}
	if sidakMarathonWins >= rawMarathonWins/3 {
		t.Fatalf("Sidak failed to neutralize marathon lottery: raw=%d/%d, sidak=%d/%d",
			rawMarathonWins, trials, sidakMarathonWins, trials)
	}
	t.Logf("Sidak marathon null top-1 wins: raw=%d/%d (%.1f%%) -> sidak=%d/%d (%.1f%%)",
		rawMarathonWins, trials, 100*float64(rawMarathonWins)/trials,
		sidakMarathonWins, trials, 100*float64(sidakMarathonWins)/trials)
}

func TestNamesSomethingConcreteIgnoresProseHyphensKeepCodeSymbols(t *testing.T) {
	lead := []search.Hit{
		{LexRaw: 10, Score: 10, Tier: search.TierExact, Strict: true},
		{LexRaw: 1, Score: 1, Tier: search.TierExact, Strict: true},
	}

	proseQueries := []string{
		"ошибка из-за блокировки файла",
		"какой-то странный баг в кэше",
		"по-моему индекс устарел",
		"все-таки сервер упал",
		"read-only filesystem failure",
		"end-to-end latency regression",
		"out-of-memory kill on daemon",
		"up-to-date vector cache",
		"8-bit quantization accuracy",
		"16-bit floating point drift",
		"32-bit integer overflow",
		"64-bit cache line alignment",
		"utf-8 rune truncation",
	}
	for _, q := range proseQueries {
		if namesSomethingConcrete(q) {
			t.Errorf("namesSomethingConcrete(%q) = true, want false", q)
		}
		if strongLexical(lead, q) {
			t.Errorf("strongLexical(%q) = true, want false", q)
		}
	}

	codeQueries := []string{
		"fix parseConfig_v2 crash",
		"how does RerankAndFuse work",
		"internal/embed/rerank.go fusion",
		"verify sha256sum mismatch",
		"release v1.2.3 regression",
		`"exact quoted phrase"`,
	}
	for _, q := range codeQueries {
		if !namesSomethingConcrete(q) {
			t.Errorf("namesSomethingConcrete(%q) = false, want true", q)
		}
		if !strongLexical(lead, q) {
			t.Errorf("strongLexical(%q) = false, want true", q)
		}
	}
}

func TestHighConfidenceSemanticRescueBeatsNoisyLexicalBelowDualHit(t *testing.T) {
	const dim = 64
	s := noiseSidecar(250, dim, 42)
	s.Vectors = append(s.Vectors,
		Vector{Offset: 10001, Ident: 10001, Key: "claude:noisy", Values: unitAt(dim, 1, 0.0)},
		Vector{Offset: 10002, Ident: 10002, Key: "claude:dual", Values: unitAt(dim, 2, 0.94)},
		Vector{Offset: 10003, Ident: 10003, Key: "claude:summary-rescue", Values: unitAt(dim, 3, 0.96)},
	)

	lexHits := []search.Hit{
		{Session: model.Session{ID: "noisy", Harness: "claude"}, LexRaw: 10, LexCov: 1.0, Score: 10, Count: 2, Tier: search.TierRelevance},
		{Session: model.Session{ID: "dual", Harness: "claude"}, LexRaw: 8, LexCov: 1.0, Score: 8, Count: 1, Tier: search.TierRelevance},
	}
	extra := []search.Hit{
		{Session: model.Session{ID: "summary-rescue", Harness: "claude"}, Score: 0.96, Tier: search.TierSemantic},
	}

	checkOrder := func(label string, got []search.Hit) {
		t.Helper()
		if len(got) != 3 {
			t.Fatalf("%s: len(got) = %d, want 3", label, len(got))
		}
		if got[0].Session.ID != "dual" || got[1].Session.ID != "summary-rescue" || got[2].Session.ID != "noisy" {
			t.Fatalf("%s: unexpected ranking: [0]=%s(%.4f) [1]=%s(%.4f) [2]=%s(%.4f); want dual > summary-rescue (>0.50) > noisy (0.50)",
				label, got[0].Session.ID, got[0].Score, got[1].Session.ID, got[1].Score, got[2].Session.ID, got[2].Score)
		}
		if got[1].Score <= 0.50 {
			t.Fatalf("%s: high-confidence semantic rescue score = %.4f, want > 0.50", label, got[1].Score)
		}
		if got[0].Score <= got[1].Score {
			t.Fatalf("%s: dual hit (%.4f) must rank above semantic-only rescue (%.4f)", label, got[0].Score, got[1].Score)
		}
	}

	checkOrder("fuseHybrid", fuseHybrid(lexHits, extra, axis(dim), s))

	// Verify identical rescue ranking through MmapSidecar (fuseHybridMmap + RerankMmap).
	dir := filepath.Join(t.TempDir(), "rescue.db")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := write(dir, s); err != nil {
		t.Fatal(err)
	}
	mm, err := OpenMmap(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mm.Close() }()

	checkOrder("fuseHybridMmap", fuseHybridMmap(lexHits, extra, axis(dim), mm))

	// Also verify a borderline semantic extra (z_adj < 1.25 * tau) stays <= 0.50
	// and does NOT beat noisy lexical surface match (p=1.0, e=0 -> 0.50).
	bg := mm.queryBackground(axis(dim))
	borderlineCos := bg.med + 1.10*bg.tau*bg.sigma
	weakExtra := []search.Hit{
		{Session: model.Session{ID: "weak-rescue", Harness: "claude"}, Score: borderlineCos, Tier: search.TierSemantic},
	}
	gotWeak := fuseHybridMmap(lexHits, weakExtra, axis(dim), mm)
	if gotWeak[len(gotWeak)-1].Session.ID != "weak-rescue" || gotWeak[len(gotWeak)-1].Score > 0.50 {
		t.Fatalf("borderline extra (z=1.10*tau) unexpectedly exceeded 0.50: %+v", gotWeak)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		b := make([]byte, 0, (dim-1)*2)
		for range dim - 1 {
			b = append(b, ',', '0')
		}
		_, _ = w.Write([]byte(`{"embeddings":[[1` + string(b) + `]]}`))
	}))
	defer ts.Close()
	client := &Client{URL: ts.URL, Model: "m", HTTP: ts.Client()}
	reranked, err := RerankMmap(context.Background(), append([]search.Hit(nil), lexHits...), "semantic rescue query", mm, client)
	if err != nil {
		t.Fatalf("RerankMmap: %v", err)
	}
	if reranked[0].Session.ID != "dual" {
		t.Fatalf("RerankMmap top hit = %s, want dual", reranked[0].Session.ID)
	}
}

// Regression test for [P1-B] (#454): SemanticSearch / SemanticSearchMmap already
// applies Sidak (-2*ln M_s) when scoring extra rescue sessions; RerankAndFuse and
// RerankAndFuseMmap MUST NOT apply a second Sidak penalty (-4*ln M_s) in fuseHybridScored.
func TestRerankAndFuseNoDoubleSidakPenaltyOnMultiTurnExtra(t *testing.T) {
	tmp := t.TempDir()
	proj := filepath.Join(tmp, "claude", "-work-p1b")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"HOME": tmp, "USERPROFILE": tmp, "DEJA_CLAUDE_ROOT": filepath.Join(tmp, "claude"),
		"DEJA_CODEX_ROOT": filepath.Join(tmp, "codex"), "DEJA_OPENCODE_DB": filepath.Join(tmp, "open.db"),
		"DEJA_AIDER_ROOTS": filepath.Join(tmp, "aider"), "DEJA_GEMINI_ROOT": filepath.Join(tmp, "gemini"),
		"DEJA_CURSOR_ROOT": filepath.Join(tmp, "cursor"), "DEJA_CURSOR_CLI_ROOT": filepath.Join(tmp, "cursor-cli"),
		"DEJA_ANTIGRAVITY_ROOT": filepath.Join(tmp, "antigravity"), "DEJA_GROK_ROOT": filepath.Join(tmp, "grok"),
		"DEJA_QWEN_ROOT": filepath.Join(tmp, "qwen"),
	} {
		t.Setenv(k, v)
	}

	// Build 40 single-turn background sessions + 1 lexical hit + 1 multi-turn extra
	// session (M_uniq = 20 distinct messages).
	const (
		dim        = 64
		nBg        = 40
		extraTurns = 20
	)
	for i := range nBg {
		id := fmt.Sprintf("bg-%02d", i)
		line := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/p1b","timestamp":"2026-04-01T10:00:00Z","message":{"role":"user","content":"background unrelated chatter number %d"}}`+"\n", id, i)
		if err := os.WriteFile(filepath.Join(proj, id+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lexLine := `{"type":"user","sessionId":"lex-hit","cwd":"/work/p1b","timestamp":"2026-04-01T10:00:00Z","message":{"role":"user","content":"surface lexical match about widgets"}}` + "\n"
	if err := os.WriteFile(filepath.Join(proj, "lex-hit.jsonl"), []byte(lexLine), 0o600); err != nil {
		t.Fatal(err)
	}
	var extraBuf strings.Builder
	for i := range extraTurns {
		txt := fmt.Sprintf("multi turn semantic rescue turn %d", i)
		if i == 0 {
			txt = "MULTI_TURN_PEAK_SEMANTIC_NEEDLE"
		}
		fmt.Fprintf(&extraBuf, `{"type":"user","sessionId":"extra-multi","cwd":"/work/p1b","timestamp":"2026-04-01T10:%02d:00Z","message":{"role":"user","content":%q}}`+"\n", i, txt)
	}
	if err := os.WriteFile(filepath.Join(proj, "extra-multi.jsonl"), []byte(extraBuf.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "claude", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	// Deterministic 64-d mock embedder:
	// - query vector = axis(64)
	// - lex-hit = orthogonal to query (cos = 0)
	// - extra-multi peak turn = unitAt(64, 1, 0.56) -> raw z ≈ 4.5, single-Sidak z_adj ≈ 3.78 >> tau_42 (2.73),
	//   while double-Sidak would crush z_adj down near ~2.85!
	// - all other turns = random isotropic unit vectors in dims 1..63 (with realistic ~0.125 SD on axis 0).
	const peakCos = 0.56
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([][]float32, len(body.Input))
		for i, text := range body.Input {
			switch {
			case strings.Contains(text, "semantic rescue lookup"):
				out[i] = axis(dim)
			case strings.Contains(text, "MULTI_TURN_PEAK_SEMANTIC_NEEDLE"):
				out[i] = unitAt(dim, 1, peakCos)
			case strings.Contains(text, "surface lexical match"):
				out[i] = unitAt(dim, 2, 0.0)
			default:
				var seed int64
				for _, b := range []byte(text) {
					seed = seed*131 + int64(b)
				}
				rng := rand.New(rand.NewSource(seed))
				v := make([]float32, dim)
				var norm float64
				for d := range dim {
					x := rng.NormFloat64()
					v[d] = float32(x)
					norm += x * x
				}
				inv := float32(1.0 / math.Sqrt(norm))
				for d := range dim {
					v[d] *= inv
				}
				out[i] = v
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer ts.Close()
	client := &Client{URL: ts.URL, Model: "p1b-m", HTTP: ts.Client()}

	if _, err := EmbedIndex(dir, client, nil); err != nil {
		t.Fatalf("EmbedIndex: %v", err)
	}
	car, err := Read(dir)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	mm, err := OpenMmap(dir)
	if err != nil {
		t.Fatalf("OpenMmap: %v", err)
	}
	defer func() { _ = mm.Close() }()

	if gotM := mm.SessionUniqueCount("claude:extra-multi"); gotM != extraTurns {
		t.Fatalf("extra-multi M_uniq = %d, want %d", gotM, extraTurns)
	}

	// Compute exact expected single-Sidak vs double-Sidak fused scores for extra-multi.
	q := axis(dim)
	bg := mm.queryBackground(q)
	rawCos := mm.MaxSessionCosines(q, func(k string) bool { return k == "claude:extra-multi" })["claude:extra-multi"]
	cAdj1, zAdj1 := bg.sidakCosine(rawCos, extraTurns)
	cAdj2, zAdj2 := bg.sidakCosine(cAdj1, extraTurns)

	scoreFor := func(cAdj, zAdj float64) float64 {
		ramp := max(tailRamp*bg.tau, bg.excess(cAdj))
		e := min(bg.evidenceWithRamp(cAdj, ramp), 1.0)
		sc := e / 2.0
		if bg.sigma > 0 && bg.tau >= 2.0 && zAdj >= 1.25*bg.tau {
			sc += 0.20 * min(max((zAdj-1.25*bg.tau)/(0.25*bg.tau), 0), 1.0) * e
		}
		return sc
	}
	wantSingle := scoreFor(cAdj1, zAdj1)
	doublePenalized := scoreFor(cAdj2, zAdj2)
	if wantSingle-doublePenalized < 0.15 {
		t.Fatalf("test fixture does not separate single (%.4f) vs double Sidak (%.4f) cleanly", wantSingle, doublePenalized)
	}

	lexHits := []search.Hit{
		{Session: model.Session{ID: "lex-hit", Harness: "claude"}, LexRaw: 10, LexCov: 1.0, Score: 10, Count: 1, Tier: search.TierRelevance},
	}
	opts := search.Options{Query: "semantic rescue lookup", All: true}

	// Verify RerankAndFuseMmap matches single-Sidak score (NOT double-Sidak!).
	fusedMM, didFuseMM, err := RerankAndFuseMmap(context.Background(), dir, append([]search.Hit(nil), lexHits...), opts, mm, client)
	if err != nil || !didFuseMM {
		t.Fatalf("RerankAndFuseMmap didFuse=%v err=%v", didFuseMM, err)
	}
	var gotMM float64
	foundMM := false
	for _, h := range fusedMM {
		if h.Session.ID == "extra-multi" {
			gotMM = h.Score
			foundMM = true
		}
	}
	if !foundMM {
		t.Fatalf("extra-multi missing from RerankAndFuseMmap hits: %+v", fusedMM)
	}
	if math.Abs(gotMM-wantSingle) > 0.01 {
		t.Fatalf("RerankAndFuseMmap extra-multi score = %.4f, want single-Sidak %.4f (double-Sidak would be %.4f)",
			gotMM, wantSingle, doublePenalized)
	}

	// Verify RerankAndFuse (in-memory Sidecar path) also applies single-Sidak!
	fusedMem, didFuseMem, err := RerankAndFuse(context.Background(), dir, append([]search.Hit(nil), lexHits...), opts, car, client)
	if err != nil || !didFuseMem {
		t.Fatalf("RerankAndFuse didFuse=%v err=%v", didFuseMem, err)
	}
	var gotMem float64
	foundMem := false
	for _, h := range fusedMem {
		if h.Session.ID == "extra-multi" {
			gotMem = h.Score
			foundMem = true
		}
	}
	if !foundMem {
		t.Fatalf("extra-multi missing from RerankAndFuse hits: %+v", fusedMem)
	}
	if math.Abs(gotMem-wantSingle) > 0.02 {
		t.Fatalf("RerankAndFuse extra-multi score = %.4f, want single-Sidak ~%.4f (double-Sidak would be %.4f)",
			gotMem, wantSingle, doublePenalized)
	}
}
