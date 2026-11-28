package embed

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/vshulcz/deja-vu/internal/index"
)

func TestSRHTOrthogonalityAcrossPowerOf2Dims(t *testing.T) {
	rng := rand.New(rand.NewSource(5122026))
	for _, d := range []int{64, 128, 256, 512} {
		plan := newSRHTPlan(d, djv3RotSeed)
		if plan.dim != d || plan.words != d/64 {
			t.Fatalf("newSRHTPlan(%d) = %+v", d, plan)
		}
		a := make([]float32, d)
		b := make([]float32, d)
		for i := range d {
			a[i] = float32(rng.NormFloat64())
			b[i] = float32(rng.NormFloat64())
		}
		pa := make([]float32, d)
		pb := make([]float32, d)
		plan.transform(pa, a)
		plan.transform(pb, b)

		var na, npa, dab, dpab float64
		for i := range d {
			na += float64(a[i]) * float64(a[i])
			npa += float64(pa[i]) * float64(pa[i])
			dab += float64(a[i]) * float64(b[i])
			dpab += float64(pa[i]) * float64(pb[i])
		}
		normRatio := math.Sqrt(npa / na)
		if math.Abs(normRatio-1.0) > 1e-5 {
			t.Fatalf("dim=%d SRHT norm ratio = %.7f, want 1.0", d, normRatio)
		}
		if diff := math.Abs(dpab - dab); diff > 1e-3 {
			t.Fatalf("dim=%d SRHT inner-product drift = %.6f (got %.6f, want %.6f)", d, diff, dpab, dab)
		}
	}
}

func TestDJV3CacheLineAlignmentZeroVectorsAndCorruptBounds(t *testing.T) {
	// Odd uniqueVecs count (137) catches mod-64 alignment drift after rbMeta/lvqParams.
	const (
		nVecs = 137
		dim   = 1024
	)
	rng := rand.New(rand.NewSource(137))
	vecs := make([]Vector, nVecs)
	for i := range nVecs {
		v := make([]float32, dim)
		var norm float64
		for d := range dim {
			x := 0.02 + rng.NormFloat64()*0.05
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
			Key:    fmt.Sprintf("claude:align-%03d", i%17),
			Values: v,
		}
	}
	dir := filepath.Join(t.TempDir(), "align.db")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	car := Sidecar{Model: "omni-small|Document: ", Generation: "2026-11-28T00:00:00Z+1024", Dim: dim, Covered: nVecs, Vectors: vecs}
	if err := write(dir, car); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw[:4]) != "DJV3" {
		t.Fatalf("magic = %q, want DJV3", string(raw[:4]))
	}
	if ver := binary.LittleEndian.Uint16(raw[4:6]); ver != sidecarVersion {
		t.Fatalf("version = %d, want %d", ver, sidecarVersion)
	}

	p, err := parseDJV3Bytes(raw)
	if err != nil {
		t.Fatalf("parseDJV3Bytes: %v", err)
	}
	if len(p.rbCodesB) == 0 || len(p.lvqCodesB) == 0 {
		t.Fatalf("expected non-empty rbCodesB (%d) and lvqCodesB (%d)", len(p.rbCodesB), len(p.lvqCodesB))
	}
	basePtr := uintptr(unsafe.Pointer(&raw[0]))
	rbOff := uintptr(unsafe.Pointer(&p.rbCodesB[0])) - basePtr
	lvqOff := uintptr(unsafe.Pointer(&p.lvqCodesB[0])) - basePtr
	if p.rbCodesOffset%64 != 0 || rbOff%64 != 0 {
		t.Fatalf("rbCodes offset=%d ptrOff=%d (mod 64 = %d), want exact 64B alignment", p.rbCodesOffset, rbOff, rbOff%64)
	}
	if p.lvqCodesOffset%64 != 0 || lvqOff%64 != 0 {
		t.Fatalf("lvqCodes offset=%d ptrOff=%d (mod 64 = %d), want exact 64B alignment", p.lvqCodesOffset, lvqOff, lvqOff%64)
	}

	// Corrupt header checks: non-power-of-2 stage1Dim, unsupported stage2Kind, truncated payload.
	badStage1 := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint16(badStage1[10:12], 300)
	if _, err := parseDJV3Bytes(badStage1); err == nil {
		t.Fatal("parseDJV3Bytes accepted non-power-of-2 stage1Dim=300")
	}
	badStage2 := append([]byte(nil), raw...)
	badStage2[9] = 99
	if _, err := parseDJV3Bytes(badStage2); err == nil {
		t.Fatal("parseDJV3Bytes accepted unsupported stage2Kind=99")
	}
	if _, err := parseDJV3Bytes(raw[:len(raw)-17]); err == nil {
		t.Fatal("parseDJV3Bytes accepted truncated lvqCodes")
	}

	// All-zero vectors must never produce NaN/Inf in header, params, or cosine scan.
	zeroDir := filepath.Join(t.TempDir(), "zeros.db")
	if err := os.MkdirAll(zeroDir, 0o755); err != nil {
		t.Fatal(err)
	}
	zeroCar := Sidecar{
		Model: "zero-m", Generation: "g", Dim: dim, Covered: 3,
		Vectors: []Vector{
			{Offset: 0, Ident: 1, Key: "claude:z1", Values: make([]float32, dim)},
			{Offset: 10, Ident: 2, Key: "claude:z2", Values: make([]float32, dim)},
			{Offset: 20, Ident: 3, Key: "claude:z3", Values: make([]float32, dim)},
		},
	}
	if err := write(zeroDir, zeroCar); err != nil {
		t.Fatalf("write all-zero DJV3: %v", err)
	}
	zmm, err := OpenMmap(zeroDir)
	if err != nil {
		t.Fatalf("OpenMmap all-zero DJV3: %v", err)
	}
	defer func() { _ = zmm.Close() }()
	q := make([]float32, dim)
	q[0] = 1
	for k, sc := range zmm.MaxSessionCosines(q, nil) {
		if math.IsNaN(sc) || math.IsInf(sc, 0) || sc != 0 {
			t.Fatalf("all-zero vector score[%s] = %v, want 0", k, sc)
		}
	}
}

func TestOpenMmapAndReadBackwardCompatDJV1DJV2DJV3AndWALIdentShadowing(t *testing.T) {
	const dim = 64
	vA := make([]float32, dim)
	vB := make([]float32, dim)
	vC := make([]float32, dim)
	vA[0] = 1.0
	vB[1] = 1.0
	vC[2] = 1.0

	base := Sidecar{
		Model:      "compat-model",
		Generation: "2026-11-28T00:00:00Z+4096",
		Dim:        dim,
		Covered:    2,
		Vectors: []Vector{
			{Offset: 10, Ident: 1001, Key: "claude:s1", Values: vA},
			{Offset: 20, Ident: 1002, Key: "claude:s2", Values: vB},
		},
	}

	formats := []struct {
		name  string
		write func(dir string) error
	}{
		{"DJV1", func(dir string) error { return writeDJV1(dir, base) }},
		{"DJV2", func(dir string) error {
			f, err := os.Create(Path(dir))
			if err != nil {
				return err
			}
			if err := writeDJV2Stream(f, base); err != nil {
				_ = f.Close()
				return err
			}
			return f.Close()
		}},
		{"DJV3", func(dir string) error { return write(dir, base) }},
	}

	for _, tc := range formats {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "index.db")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := tc.write(dir); err != nil {
				t.Fatal(err)
			}

			rCar, err := Read(dir)
			if err != nil {
				t.Fatalf("Read(%s): %v", tc.name, err)
			}
			mm, err := OpenMmap(dir)
			if err != nil {
				t.Fatalf("OpenMmap(%s): %v", tc.name, err)
			}
			if rCar.Model != base.Model || mm.Model() != base.Model || mm.Dim() != dim || mm.Covered() != 2 || mm.Format() != tc.name {
				_ = mm.Close()
				t.Fatalf("%s metadata mismatch: Read=%q Mmap=(%q, fmt=%q, dim=%d, cov=%d)", tc.name, rCar.Model, mm.Model(), mm.Format(), mm.Dim(), mm.Covered())
			}
			scores := mm.MaxSessionCosines(vA, nil)
			if math.Abs(scores["claude:s1"]-1.0) > 0.01 || math.Abs(scores["claude:s2"]) > 0.01 {
				_ = mm.Close()
				t.Fatalf("%s base scores = %v, want s1~1.0 s2~0.0", tc.name, scores)
			}
			_ = mm.Close()

			// Append a .vectors.wal entry updating Ident 1001 ("claude:s1") from vA
			// (cos=1.0 vs query vA) to vC (cos=0.0 vs query vA). Both Read and OpenMmap
			// MUST shadow the stale base row instead of returning stale max=1.0!
			walUpdate := []Vector{
				{Offset: 30, Ident: 1001, Key: "claude:s1", Values: vC},
				{Offset: 40, Ident: 1003, Key: "claude:s3", Values: vA},
			}
			if err := appendWALBatch(dir, base.Model, "2026-11-28T00:00:00Z+8192", dim, 3, walUpdate); err != nil {
				t.Fatalf("appendWALBatch(%s): %v", tc.name, err)
			}
			invalidateReadMemo()

			r2, err := Read(dir)
			if err != nil {
				t.Fatalf("Read+WAL(%s): %v", tc.name, err)
			}
			if len(r2.Vectors) != 3 {
				t.Fatalf("%s Read+WAL len=%d, want 3 (Ident 1001 replaced)", tc.name, len(r2.Vectors))
			}
			for _, v := range r2.Vectors {
				if v.Ident == 1001 && Cosine(vA, v.Values) > 0.05 {
					t.Fatalf("%s Read+WAL did not replace Ident 1001 (cos=%.3f)", tc.name, Cosine(vA, v.Values))
				}
			}

			mm2, err := OpenMmap(dir)
			if err != nil {
				t.Fatalf("OpenMmap+WAL(%s): %v", tc.name, err)
			}
			defer func() { _ = mm2.Close() }()
			if mm2.Count() != 3 {
				t.Fatalf("%s Mmap+WAL Count=%d, want 3", tc.name, mm2.Count())
			}
			scores2 := mm2.MaxSessionCosines(vA, nil)
			if scores2["claude:s1"] > 0.05 {
				t.Fatalf("%s Mmap+WAL failed Ident shadowing: s1 score = %.4f (stale base leaked!), want ~0.0", tc.name, scores2["claude:s1"])
			}
			if math.Abs(scores2["claude:s3"]-1.0) > 0.01 {
				t.Fatalf("%s Mmap+WAL s3 score = %.4f, want ~1.0", tc.name, scores2["claude:s3"])
			}
		})
	}
}

func TestDJV3RaBitQ512MRLRecallCenteredLVQ8RMSEAndNarrowAllowKey(t *testing.T) {
	const (
		nTopics  = 50
		perTopic = 50
		nVecs    = nTopics * perTopic // 2,500 unique 1024d vectors
		dim      = 1024
		nQueries = 40
	)
	rng := rand.New(rand.NewSource(20261128))

	// Realistic anisotropic cone + 8 rogue +15sigma DC channels in dims 0..63
	// + Matryoshka energy decay across dims 0..1024.
	muTrue := make([]float32, dim)
	for _, rd := range []int{2, 4, 13, 14, 28, 29, 35, 45} {
		sign := float32(1.0)
		if rd%2 == 0 {
			sign = -1.0
		}
		muTrue[rd] = sign * 0.14
	}
	for d := range dim {
		if muTrue[d] == 0 {
			muTrue[d] = float32(rng.NormFloat64() * 0.008)
		}
	}

	topics := make([][]float32, nTopics)
	for ti := range nTopics {
		c := make([]float32, dim)
		for d := range dim {
			w := 0.018
			if d < 64 {
				w = 0.048
			} else if d < 512 {
				w = 0.032
			}
			c[d] = float32(rng.NormFloat64() * w)
		}
		topics[ti] = c
	}

	vecs := make([]Vector, nVecs)
	for i := range nVecs {
		tc := topics[i/perTopic]
		rankInTopic := i % perTopic
		topicScale := 1.25 - 0.015*float64(rankInTopic)
		v := make([]float32, dim)
		var norm float64
		for d := range dim {
			std := 0.012
			if d < 512 {
				std = 0.014
			}
			x := float64(muTrue[d]) + topicScale*float64(tc[d]) + rng.NormFloat64()*std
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
			Key:    fmt.Sprintf("antigravity:vec-%04d", i),
			Values: v,
		}
	}

	car := Sidecar{Model: "omni-small|Document: ", Generation: "g", Dim: dim, Covered: nVecs, Vectors: vecs}
	tmp := t.TempDir()
	djv2Dir := filepath.Join(tmp, "v2", "index.db")
	djv3Dir := filepath.Join(tmp, "v3", "index.db")
	_ = os.MkdirAll(djv2Dir, 0o755)
	_ = os.MkdirAll(djv3Dir, 0o755)

	f2, err := os.Create(Path(djv2Dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDJV2Stream(f2, car); err != nil {
		_ = f2.Close()
		t.Fatal(err)
	}
	_ = f2.Close()

	if err := write(djv3Dir, car); err != nil {
		t.Fatal(err)
	}

	readV2, err := Read(djv2Dir)
	if err != nil {
		t.Fatal(err)
	}
	readV3, err := Read(djv3Dir)
	if err != nil {
		t.Fatal(err)
	}
	mm3, err := OpenMmap(djv3Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mm3.Close() }()

	var seDJV2, seLVQ float64
	var pairs int
	var sumR10, sumR20 float64

	type kv struct {
		key string
		sc  float64
	}
	var lastQ []float32
	for qi := range nQueries {
		tc := topics[qi%nTopics]
		q := make([]float32, dim)
		var qn float64
		for d := range dim {
			val := float64(muTrue[d]) + float64(tc[d]) + rng.NormFloat64()*0.012
			q[d] = float32(val)
			qn += val * val
		}
		// Scale query by 3.7 to assert exact norm invariance.
		qScale := float32(3.7 / math.Sqrt(qn))
		for d := range dim {
			q[d] *= qScale
		}
		lastQ = q

		gt := make([]kv, nVecs)
		for i := range nVecs {
			cf := Cosine(q, vecs[i].Values)
			c2 := Cosine(q, readV2.Vectors[i].Values)
			c3 := Cosine(q, readV3.Vectors[i].Values)
			seDJV2 += (cf - c2) * (cf - c2)
			seLVQ += (cf - c3) * (cf - c3)
			pairs++
			gt[i] = kv{vecs[i].Key, cf}
		}
		sort.Slice(gt, func(i, j int) bool { return gt[i].sc > gt[j].sc })
		gt10 := make(map[string]bool, 10)
		gt20 := make(map[string]bool, 20)
		for i := range 20 {
			if i < 10 {
				gt10[gt[i].key] = true
			}
			gt20[gt[i].key] = true
		}

		mmScores := mm3.MaxSessionCosines(q, nil)
		got := make([]kv, 0, len(mmScores))
		for k, sc := range mmScores {
			got = append(got, kv{k, sc})
		}
		sort.Slice(got, func(i, j int) bool { return got[i].sc > got[j].sc })
		h10, h20 := 0, 0
		for i := range 20 {
			if i < 10 && gt10[got[i].key] {
				h10++
			}
			if gt20[got[i].key] {
				h20++
			}
		}
		sumR10 += float64(h10) / 10.0
		sumR20 += float64(h20) / 20.0
	}

	rmseDJV2 := math.Sqrt(seDJV2 / float64(pairs))
	rmseLVQ := math.Sqrt(seLVQ / float64(pairs))
	r10 := 100.0 * sumR10 / nQueries
	r20 := 100.0 * sumR20 / nQueries
	t.Logf("2500x1024d cone+15sigma rogues: RMSE DJV2=%.6f vs Centered LVQ8=%.6f (-%.1f%%); RaBitQ 512d+Top768 R@10=%.2f%% R@20=%.2f%%",
		rmseDJV2, rmseLVQ, 100*(1-rmseLVQ/rmseDJV2), r10, r20)

	if rmseLVQ >= rmseDJV2 {
		t.Fatalf("Centered LVQ-UINT8 RMSE (%.6f) is not strictly lower than DJV2 AsymUINT8 (%.6f)", rmseLVQ, rmseDJV2)
	}
	if r10 < 99.0 || r20 < 99.0 {
		t.Fatalf("DJV3 RaBitQ 512d MRL + Top-768 recall too low: R@10=%.2f%%, R@20=%.2f%% (want >= 99.0%%)", r10, r20)
	}

	// Narrow allowKey subset (5 sessions far outside global Top-768) must still get
	// exact Stage-2 Centered LVQ8 precision (< 0.002 error vs float32 ground truth).
	narrow := map[string]bool{
		vecs[2400].Key: true,
		vecs[2401].Key: true,
		vecs[2402].Key: true,
		vecs[2403].Key: true,
		vecs[2404].Key: true,
	}
	subScores := mm3.MaxSessionCosines(lastQ, func(k string) bool { return narrow[k] })
	if len(subScores) != len(narrow) {
		t.Fatalf("narrow allowKey returned %d sessions, want %d", len(subScores), len(narrow))
	}
	for idx := 2400; idx <= 2404; idx++ {
		want := Cosine(lastQ, vecs[idx].Values)
		got := subScores[vecs[idx].Key]
		if diff := math.Abs(got - want); diff > 0.002 {
			t.Fatalf("narrow allowKey session %s score=%.5f want=%.5f (diff=%.5f > 0.002, Stage-2 bypassed?)",
				vecs[idx].Key, got, want, diff)
		}
	}
}

// Regression test for P0 review finding (#446): when > stage1TopK (768) unique
// vectors exist and a marathon session fills Top-768 so another Top-32 session
// triggers needRefresh == true, already-exact rank #1 sessions MUST NOT be dropped!
func TestDJV3Top32RefreshPreservesRank1WhenMarathonFillsTop768(t *testing.T) {
	const (
		dim        = 512
		marathonN  = 780 // > stage1TopK (768), filling Stage-1 Top-768 slots
		otherSessN = 45
	)
	rng := rand.New(rand.NewSource(446))
	q := make([]float32, dim)
	q[0] = 1.0

	makeAligned := func(targetCos float64) []float32 {
		v := make([]float32, dim)
		var orthSq float64
		for d := 1; d < dim; d++ {
			x := rng.NormFloat64()
			v[d] = float32(x)
			orthSq += x * x
		}
		orthScale := math.Sqrt(max(0, 1.0-targetCos*targetCos)) / math.Sqrt(orthSq)
		v[0] = float32(targetCos)
		for d := 1; d < dim; d++ {
			v[d] *= float32(orthScale)
		}
		return v
	}

	vecs := make([]Vector, 0, 1+marathonN+otherSessN)
	var id uint64
	// Rank #1 exact gold session (cos = 0.99, guaranteed inside Top-768!).
	id++
	vecs = append(vecs, Vector{
		Offset: int64(id * 64),
		Ident:  id,
		Key:    "claude:gold-rank1",
		Values: makeAligned(0.99),
	})
	// One marathon session with 780 high-scoring vectors (cos ~0.85) occupying
	// almost all remaining Top-768 slots!
	for range marathonN {
		id++
		vecs = append(vecs, Vector{
			Offset: int64(id * 64),
			Ident:  id,
			Key:    "deepseek:marathon-filler",
			Values: makeAligned(0.85),
		})
	}
	// 45 other sessions with moderate cosines (~0.35..0.55) so their peak vids
	// sit OUTSIDE Top-768 while their sessions sit INSIDE Top-32, forcing
	// needRefresh == true!
	for i := range otherSessN {
		id++
		vecs = append(vecs, Vector{
			Offset: int64(id * 64),
			Ident:  id,
			Key:    fmt.Sprintf("claude:other-%02d", i),
			Values: makeAligned(0.35 + 0.004*float64(i)),
		})
	}

	dir := filepath.Join(t.TempDir(), "refresh.db")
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

	scores := mm.MaxSessionCosines(q, nil)
	goldSc, ok := scores["claude:gold-rank1"]
	if !ok {
		t.Fatalf("rank #1 session claude:gold-rank1 was DROPPED during Top-32 refresh! got %d sessions", len(scores))
	}
	if math.Abs(goldSc-0.99) > 0.01 {
		t.Fatalf("claude:gold-rank1 score = %.4f, want ~0.99", goldSc)
	}
	if _, ok := scores["deepseek:marathon-filler"]; !ok {
		t.Fatal("deepseek:marathon-filler was dropped during Top-32 refresh")
	}
	if len(scores) != 2+otherSessN {
		t.Fatalf("len(scores) = %d, want %d (no top sessions dropped)", len(scores), 2+otherSessN)
	}
}

func TestDJV3CanaryDetectsSubspaceSchismAndReEmbedsCleanly(t *testing.T) {
	tmp := t.TempDir()
	proj := filepath.Join(tmp, "claude", "-work-canary")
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
	writeSess := func(id, content string) {
		line := fmt.Sprintf(`{"type":"user","sessionId":%q,"timestamp":"2026-04-01T00:00:00Z","message":{"role":"user","content":%q}}`+"\n", id, content)
		if err := os.WriteFile(filepath.Join(proj, id+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		writeSess(fmt.Sprintf("c%d", i), fmt.Sprintf("canary subspace verification record number %d", i))
	}
	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "claude", true, nil); err != nil {
		t.Fatal(err)
	}

	// Subspace A lives in dims [0..63]; Subspace B (silent weight/pooling change
	// under identical model name) lives in orthogonal dims [64..127].
	const dim = 128
	var regime atomic.Int32
	embedFor := func(s string, reg int32) []float32 {
		h := textHash128(s)
		rng := rand.New(rand.NewSource(int64(binary.LittleEndian.Uint64(h[:8]))))
		vec := make([]float32, dim)
		lo, hi := 0, 64
		if reg == 1 {
			lo, hi = 64, 128
		}
		var norm float64
		for d := lo; d < hi; d++ {
			x := rng.NormFloat64()
			vec[d] = float32(x)
			norm += x * x
		}
		inv := float32(1.0 / math.Sqrt(norm))
		for d := lo; d < hi; d++ {
			vec[d] *= inv
		}
		return vec
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reg := regime.Load()
		out := make([][]float32, len(body.Input))
		for i, s := range body.Input {
			out[i] = embedFor(s, reg)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer ts.Close()
	client := &Client{URL: ts.URL, Model: "omni-small-retrieval", PassagePrefix: "Document: ", HTTP: ts.Client(), VerifyCanary: true}

	if _, err := EmbedIndex(dir, client, nil); err != nil {
		t.Fatalf("initial EmbedIndex: %v", err)
	}
	cosOK, ok, err := VerifySidecarCanary(context.Background(), dir, client)
	if err != nil || !ok || cosOK < 0.999 {
		t.Fatalf("VerifySidecarCanary Subspace A = (cos=%.5f, ok=%v, err=%v), want >=0.999 true", cosOK, ok, err)
	}

	// Flip backend subspace under identical model name & add 1 new session.
	regime.Store(1)
	cosBad, okBad, err := VerifySidecarCanary(context.Background(), dir, client)
	if err != nil || okBad || cosBad >= 0.999 {
		t.Fatalf("VerifySidecarCanary after flip = (cos=%.5f, ok=%v, err=%v), want <0.999 false", cosBad, okBad, err)
	}

	writeSess("c5", "brand new session after silent endpoint subspace flip")
	if err := index.Ensure(dir, "claude", false, nil); err != nil {
		t.Fatal(err)
	}
	car2, err := EmbedIndex(dir, client, nil)
	if err != nil {
		t.Fatalf("re-EmbedIndex after schism: %v", err)
	}
	if len(car2.Vectors) != 6 {
		t.Fatalf("after schism re-embed got %d vectors, want 6", len(car2.Vectors))
	}
	for _, v := range car2.Vectors {
		var energyA, energyB float64
		for d := range 64 {
			energyA += float64(v.Values[d]) * float64(v.Values[d])
			energyB += float64(v.Values[64+d]) * float64(v.Values[64+d])
		}
		if energyB < 0.95 || energyA > 0.05 {
			t.Fatalf("stale Subspace A vector survived recovery: key=%s energyA=%.3f energyB=%.3f", v.Key, energyA, energyB)
		}
	}
	if cosAfter, okAfter, err := VerifySidecarCanary(context.Background(), dir, client); err != nil || !okAfter || cosAfter < 0.999 {
		t.Fatalf("VerifySidecarCanary after recovery = (cos=%.5f, ok=%v, err=%v)", cosAfter, okAfter, err)
	}
}

func TestIngestHygieneStripsThinkingBeforeTruncationAndSkipsDegenerateHubs(t *testing.T) {
	tmp := t.TempDir()
	proj := filepath.Join(tmp, "claude", "-work-hygiene")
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

	longCoT := strings.Repeat("internal reasoning chain of thought token ", 70) // > 2,800 runes (> 2,000-rune cut!)
	entries := []struct {
		id         string
		text       string
		wantSent   bool
		wantSubstr string
	}{
		{"cot-bracket", "[Thinking]\n" + longCoT + "\n\nANSWER_BRACKET_VACUUM_FIX", true, "ANSWER_BRACKET_VACUUM_FIX"},
		{"cot-xml", "<think>" + longCoT + "</think>\nANSWER_XML_LIFETIME_FIX", true, "ANSWER_XML_LIFETIME_FIX"},
		{"cot-fence", "::: thoughts\n" + longCoT + "\n:::\nANSWER_FENCE_MMAP_FIX", true, "ANSWER_FENCE_MMAP_FIX"},
		{"cot-only", "[Thinking]\nONLY_THINKING_BODY_STILL_KEPT", true, "ONLY_THINKING_BODY_STILL_KEPT"},
		{"hub-ra", "ра", false, ""},
		{"hub-ok", "ок", false, ""},
		{"hub-thanks", "thanks", false, ""},
		{"hub-horosho", "хорошо", false, ""},
		{"hub-dots", "...", false, ""},
		{"hub-ws", "   \n\t  ", false, ""},
		{"short-en", "weak answer", true, "weak answer"},
		{"short-ru", "утечка в логах", true, "утечка в логах"},
		{"short-cursor", "cursor answer 0", true, "cursor answer 0"},
	}

	for i, e := range entries {
		line := fmt.Sprintf(`{"type":"user","sessionId":%q,"timestamp":"2026-04-01T00:%02d:00Z","message":{"role":"user","content":%q}}`+"\n", e.id, i, e.text)
		if err := os.WriteFile(filepath.Join(proj, e.id+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "claude", true, nil); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var sent []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		sent = append(sent, body.Input...)
		mu.Unlock()
		out := make([][]float32, len(body.Input))
		for i := range out {
			out[i] = []float32{1, 0, 0, 0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer ts.Close()

	car, err := EmbedIndex(dir, &Client{URL: ts.URL, Model: "hygiene-m", HTTP: ts.Client()}, nil)
	if err != nil {
		t.Fatalf("EmbedIndex: %v", err)
	}

	recs, err := index.ReadRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	if car.Covered != len(recs) {
		t.Fatalf("Sidecar.Covered = %d, want total kept records %d", car.Covered, len(recs))
	}

	wantSentCount := 0
	for _, e := range entries {
		if !e.wantSent {
			for _, s := range sent {
				if strings.TrimSpace(s) == strings.TrimSpace(e.text) && strings.TrimSpace(e.text) != "" {
					t.Errorf("degenerate hub %q (%s) was unexpectedly embedded", e.text, e.id)
				}
			}
			continue
		}
		wantSentCount++
		found := false
		for _, s := range sent {
			if strings.Contains(s, e.wantSubstr) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("entry %s expected embedded text containing %q; sent=%q", e.id, e.wantSubstr, sent)
		}
	}
	if len(sent) != wantSentCount {
		t.Fatalf("embedded %d texts, want %d; sent=%q", len(sent), wantSentCount, sent)
	}
}

func TestMmapSidecarSessionMeanVectorsBaseAndWAL(t *testing.T) {
	const dim = 16
	mk := func(vals ...float32) []float32 {
		v := make([]float32, dim)
		copy(v, vals)
		var norm float64
		for _, x := range v {
			norm += float64(x) * float64(x)
		}
		inv := float32(1.0 / math.Sqrt(norm))
		for i := range v {
			v[i] *= inv
		}
		return v
	}

	v1 := mk(1, 0, 0, 0)
	v2 := mk(0, 1, 0, 0)
	v3 := mk(0, 0, 1, 0)
	v4 := mk(0, 0, 0, 1)

	h1 := textHash128("text one")
	h2 := textHash128("text two")
	h3 := textHash128("text three")
	h4 := textHash128("text four")

	base := Sidecar{
		Model: "mean-m", Generation: "g1", Dim: dim, Covered: 5,
		Vectors: []Vector{
			// Session s1 has duplicate h1 (must count ONCE!) + h2
			{Offset: 10, Ident: 1, Key: "claude:s1", Values: v1, textHash: h1},
			{Offset: 20, Ident: 2, Key: "claude:s1", Values: v1, textHash: h1},
			{Offset: 30, Ident: 3, Key: "claude:s1", Values: v2, textHash: h2},
			// Session s2 has h1 which WAL will overwrite via Ident 4 -> v4!
			{Offset: 40, Ident: 4, Key: "claude:s2", Values: v1, textHash: h1},
			// Unwanted session s3
			{Offset: 50, Ident: 5, Key: "claude:s3", Values: v3, textHash: h3},
		},
	}
	dir := filepath.Join(t.TempDir(), "mean.db")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := write(dir, base); err != nil {
		t.Fatal(err)
	}
	// Append WAL:
	// - add v3 (h3) to s1 PLUS a duplicate-textHash (h1) repeat in s1 (must be deduped!)
	// - overwrite Ident 4 in s2 from v1 -> v4!
	walBatch := []Vector{
		{Offset: 60, Ident: 6, Key: "claude:s1", Values: v3, textHash: h3},
		{Offset: 65, Ident: 7, Key: "claude:s1", Values: v1, textHash: h1},
		{Offset: 70, Ident: 4, Key: "claude:s2", Values: v4, textHash: h4},
	}
	if err := appendWALBatch(dir, base.Model, "g2", dim, 7, walBatch); err != nil {
		t.Fatal(err)
	}

	mm, err := OpenMmap(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mm.Close() }()

	wanted := map[string]bool{"claude:s1": true, "claude:s2": true}
	means := mm.SessionMeanVectors(wanted)
	if len(means) != 2 {
		t.Fatalf("len(means) = %d, want 2 (wanted keys only)", len(means))
	}
	if _, leaked := means["claude:s3"]; leaked {
		t.Fatal("unwanted session s3 appeared in SessionMeanVectors")
	}

	// Expected mean for s1: normalized(v1 + v2 + v3) = equal weights [1,1,1,0]/sqrt(3).
	// If duplicate h1 in WAL was NOT deduped, s1 would skew to [2,1,1,0]/sqrt(6) (cos = 0.9428 < 0.998)!
	wantS1 := mk(1, 1, 1, 0)
	if c := Cosine(means["claude:s1"], wantS1); c < 0.998 {
		t.Fatalf("s1 mean cosine = %.5f, want >= 0.998 (got %v, want %v)", c, means["claude:s1"][:4], wantS1[:4])
	}
	if c := Cosine(means["claude:s2"], v4); c < 0.998 {
		t.Fatalf("s2 mean cosine = %.5f, want >= 0.998 (got %v, want %v)", c, means["claude:s2"][:4], v4[:4])
	}
}

func TestOpenMmapCachedConcurrentRefCountSafetyUnderRace(t *testing.T) {
	const dim = 64
	dir := filepath.Join(t.TempDir(), "cached.db")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	q := make([]float32, dim)
	q[0] = 1
	car := Sidecar{
		Model: "cache-m", Generation: "g1", Dim: dim, Covered: 10,
		Vectors: func() []Vector {
			vs := make([]Vector, 10)
			for i := range vs {
				v := make([]float32, dim)
				v[i%dim] = 1
				vs[i] = Vector{Offset: int64(i * 64), Ident: uint64(i + 1), Key: fmt.Sprintf("claude:c%d", i), Values: v}
			}
			return vs
		}(),
	}
	if err := write(dir, car); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	// Concurrent readers holding cached handles across repeated invalidations & rewrites.
	for range 4 {
		wg.Go(func() {
			for range 25 {
				m, err := OpenMmapCached(dir)
				if err != nil {
					errCh <- err
					return
				}
				scores := m.MaxSessionCosines(q, nil)
				if len(scores) == 0 {
					_ = m.Close()
					errCh <- fmt.Errorf("empty scores on cached mmap")
					return
				}
				// Idempotent double close must not double-decrement refcount!
				_ = m.Close()
				_ = m.Close()
			}
		})
	}
	wg.Go(func() {
		for i := range 15 {
			invalidateMmapMemo()
			carCopy := car
			carCopy.Generation = fmt.Sprintf("g-%d", i+2)
			if err := write(dir, carCopy); err != nil {
				errCh <- err
				return
			}
		}
	})
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func makeBenchSidecar(nVecs, dim int) (Sidecar, []float32) {
	rng := rand.New(rand.NewSource(99))
	vecs := make([]Vector, nVecs)
	for i := range nVecs {
		v := make([]float32, dim)
		var norm float64
		for d := range dim {
			x := 0.02 + rng.NormFloat64()*0.05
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
			Key:    fmt.Sprintf("antigravity:sess-%04d", i/8),
			Values: v,
		}
	}
	return Sidecar{Model: "bench-m", Generation: "g", Dim: dim, Covered: nVecs, Vectors: vecs}, vecs[0].Values
}

func BenchmarkDJV3RaBitQMmap(b *testing.B) {
	const (
		nVecs = 20000
		dim   = 1024
	)
	car, q := makeBenchSidecar(nVecs, dim)
	dir := filepath.Join(b.TempDir(), "djv3.db")
	_ = os.MkdirAll(dir, 0o755)
	if err := write(dir, car); err != nil {
		b.Fatal(err)
	}
	mm, err := OpenMmap(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = mm.Close() }()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		scores := mm.MaxSessionCosines(q, nil)
		if len(scores) == 0 {
			b.Fatal("empty scores")
		}
	}
}

func BenchmarkDJV2Mmap(b *testing.B) {
	const (
		nVecs = 20000
		dim   = 1024
	)
	car, q := makeBenchSidecar(nVecs, dim)
	dir := filepath.Join(b.TempDir(), "djv2.db")
	_ = os.MkdirAll(dir, 0o755)
	f, err := os.Create(Path(dir))
	if err != nil {
		b.Fatal(err)
	}
	if err := writeDJV2Stream(f, car); err != nil {
		_ = f.Close()
		b.Fatal(err)
	}
	_ = f.Close()

	mm, err := OpenMmap(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = mm.Close() }()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		scores := mm.MaxSessionCosines(q, nil)
		if len(scores) == 0 {
			b.Fatal("empty scores")
		}
	}
}

func TestDJV2ToDJV3MigrationPurgesPrefixSchismHubsAndUpgradesMagic(t *testing.T) {
	tmp := t.TempDir()
	proj := filepath.Join(tmp, "claude", "-work-mig")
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

	const totalSess = 120
	const stalePrefix = 20
	const dim = 128

	for i := range totalSess {
		txt := fmt.Sprintf("migration session %03d detailed technical debugging analysis", i)
		if i == 5 {
			txt = "ра" // degenerate 2-rune hub stored in legacy DJV2
		} else if i == 50 {
			txt = "[Thinking]\n" + strings.Repeat("thought chain word ", 120) + "\n\nREAL_ANSWER_50"
		}
		line := fmt.Sprintf(`{"type":"user","sessionId":"mig-%03d","timestamp":"2026-04-01T00:00:00Z","message":{"role":"user","content":%q}}`+"\n", i, txt)
		if err := os.WriteFile(filepath.Join(proj, fmt.Sprintf("mig-%03d.jsonl", i)), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "claude", true, nil); err != nil {
		t.Fatal(err)
	}
	recs, err := index.ReadRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := index.Generation(dir)
	if err != nil {
		t.Fatal(err)
	}

	embedSubspace := func(s string, sub int) []float32 {
		h := textHash128(s)
		seed := int64(binary.LittleEndian.Uint64(h[:8]))
		rng := rand.New(rand.NewSource(seed)) //nolint:gosec // deterministic
		vec := make([]float32, dim)
		start := 0
		if sub == 1 {
			start = 64
		}
		var sq float64
		for d := range 64 {
			x := rng.NormFloat64()
			vec[start+d] = float32(x)
			sq += x * x
		}
		inv := float32(1.0 / math.Sqrt(sq))
		for d := range 64 {
			vec[start+d] *= inv
		}
		return vec
	}

	// Build a legacy DJV2 sidecar where records 0..19 have Subspace 0, record 5 is "ра",
	// record 50 has pre-strip textHash, and records 20..119 have Subspace 1.
	legacyVecs := make([]Vector, 0, len(recs))
	for i, r := range recs {
		rawTrunc := truncate(strings.TrimSpace(r.Record.Text))
		th := textHash128(rawTrunc)
		sub := 1
		if i < stalePrefix {
			sub = 0
		}
		legacyVecs = append(legacyVecs, Vector{
			Offset:   r.Offset,
			Ident:    RecordIdent(r.Record),
			Key:      r.Record.Key,
			Values:   embedSubspace("Document: "+rawTrunc, sub),
			textHash: th,
		})
	}
	if err := writeDJV2(dir, Sidecar{
		Model:      "omni-small-retrieval|Document: ",
		Generation: gen,
		Dim:        dim,
		Covered:    len(recs),
		Version:    sidecarVersion,
		Vectors:    legacyVecs,
	}); err != nil {
		t.Fatal(err)
	}

	var embeddedInputs atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		embeddedInputs.Add(int64(len(body.Input)))
		out := make([][]float32, len(body.Input))
		for i, s := range body.Input {
			out[i] = embedSubspace(s, 1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer ts.Close()

	client := &Client{URL: ts.URL, Model: "omni-small-retrieval", PassagePrefix: "Document: ", HTTP: ts.Client(), VerifyCanary: true}
	migrated, err := EmbedIndex(dir, client, nil)
	if err != nil {
		t.Fatalf("EmbedIndex DJV2->DJV3 migration: %v", err)
	}

	rawBytes, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if string(rawBytes[:4]) != "DJV3" {
		t.Fatalf("on-disk magic after EmbedIndex = %q, want DJV3", string(rawBytes[:4]))
	}
	// 120 sessions minus 1 purged "ра" hub = 119 vectors.
	if len(migrated.Vectors) != totalSess-1 {
		t.Fatalf("migrated vector count = %d, want %d (purging 'ра')", len(migrated.Vectors), totalSess-1)
	}
	// Suffix reuse must avoid re-embedding the majority of valid Subspace-1 vectors!
	if got := embeddedInputs.Load(); got > 60 {
		t.Fatalf("prefix binary-search migration embedded %d texts, want <= 60 (reusing valid suffix)", got)
	}
	// Every surviving vector must sit in Subspace 1 (dims 64..127), zero Subspace 0 survivors.
	for _, v := range migrated.Vectors {
		var e0, e1 float64
		for d := range 64 {
			e0 += float64(v.Values[d]) * float64(v.Values[d])
			e1 += float64(v.Values[64+d]) * float64(v.Values[64+d])
		}
		if e1 < 0.95 || e0 > 0.05 {
			t.Fatalf("stale Subspace 0 vector survived migration: key=%s e0=%.3f e1=%.3f", v.Key, e0, e1)
		}
	}
}
