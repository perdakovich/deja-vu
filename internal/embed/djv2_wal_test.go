package embed

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
)

func TestDJV1BackwardCompatibilityAndCorpusSigmaContract(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index.db")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	orig := Sidecar{
		Model:      "nomic|Document: ",
		Generation: "2026-11-26T00:00:00Z+512",
		Dim:        4,
		Covered:    3,
		Vectors: []Vector{
			{Offset: 10, Ident: 101, Key: "claude:s1", Values: []float32{0.8, 0.6, 0, 0}},
			{Offset: 20, Ident: 102, Key: "claude:s2", Values: []float32{0, 0.8, 0.6, 0}},
			{Offset: 30, Ident: 103, Key: "claude:s3", Values: []float32{0, 0, 0.8, 0.6}},
		},
	}

	// 1. Legacy DJV1 reads cleanly and reports CorpusSigma() == 0 via interface check.
	if err := writeDJV1(dir, orig); err != nil {
		t.Fatal(err)
	}
	djv1Car, err := Read(dir)
	if err != nil {
		t.Fatalf("Read DJV1: %v", err)
	}
	sigmaProvider, ok := any(djv1Car).(interface{ CorpusSigma() float64 })
	if !ok {
		t.Fatal("Sidecar value does not satisfy interface{ CorpusSigma() float64 }")
	}
	if got := sigmaProvider.CorpusSigma(); got != 0 {
		t.Fatalf("DJV1 CorpusSigma() = %v, want 0", got)
	}
	if len(djv1Car.Vectors) != 3 || math.Abs(float64(djv1Car.Vectors[0].Values[0]-0.8)) > 1e-6 {
		t.Fatalf("DJV1 vectors corrupted: %+v", djv1Car.Vectors)
	}

	// 2. Columnar DJV2 (explicit writeDJV2) and DJV3 (default write) compute non-zero CorpusSigma() and round-trip via mmap.
	if err := writeDJV2(dir, orig); err != nil {
		t.Fatal(err)
	}
	rawV2, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if string(rawV2[:4]) != "DJV2" {
		t.Fatalf("writeDJV2 magic = %q, want DJV2", string(rawV2[:4]))
	}
	djv2Car, err := Read(dir)
	if err != nil {
		t.Fatalf("Read DJV2: %v", err)
	}
	if djv2Car.CorpusSigma() <= 0 {
		t.Fatalf("DJV2 CorpusSigma() = %v, want > 0", djv2Car.CorpusSigma())
	}

	if err := write(dir, orig); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw[:4]) != "DJV3" {
		t.Fatalf("magic = %q, want DJV3", string(raw[:4]))
	}
	djv3Car, err := Read(dir)
	if err != nil {
		t.Fatalf("Read DJV3: %v", err)
	}
	if djv3Car.CorpusSigma() <= 0 {
		t.Fatalf("DJV3 CorpusSigma() = %v, want > 0", djv3Car.CorpusSigma())
	}

	mm, err := OpenMmap(dir)
	if err != nil {
		t.Fatalf("OpenMmap: %v", err)
	}
	defer func() { _ = mm.Close() }()
	if mm.CorpusSigma() != djv3Car.CorpusSigma() || mm.Count() != 3 {
		t.Fatalf("MmapSidecar mismatch: sigma=%v count=%d", mm.CorpusSigma(), mm.Count())
	}
	scores := mm.MaxSessionCosines([]float32{0.8, 0.6, 0, 0}, nil)
	if math.Abs(scores["claude:s1"]-1.0) > 0.005 {
		t.Fatalf("MmapSidecar self-cosine = %v, want ~1.0", scores["claude:s1"])
	}
}

func TestSHA256TextDedupAndIncrementalWALAppendAndCompaction(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "claude", "proj")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"HOME": tmp, "USERPROFILE": tmp, "DEJA_CLAUDE_ROOT": filepath.Join(tmp, "claude"),
		"DEJA_CODEX_ROOT": filepath.Join(tmp, "codex"), "DEJA_OPENCODE_DB": filepath.Join(tmp, "open.db"),
		"DEJA_AIDER_ROOTS": filepath.Join(tmp, "aider"), "DEJA_GEMINI_ROOT": filepath.Join(tmp, "gemini"),
		"DEJA_CURSOR_ROOT": filepath.Join(tmp, "cursor"), "DEJA_CURSOR_CLI_ROOT": filepath.Join(tmp, "cursor-cli"),
		"DEJA_ANTIGRAVITY_ROOT": filepath.Join(tmp, "antigravity"), "DEJA_GROK_ROOT": filepath.Join(tmp, "grok"),
		"DEJA_QWEN_ROOT": filepath.Join(tmp, "qwen"),
	} {
		t.Setenv(key, value)
	}

	// Create 20 initial sessions where 10 share an identical repeated prompt ("Reply with just OK")
	// and 10 have distinct messages: 20 total records, only 11 unique texts!
	writeSession := func(id, content string) {
		t.Helper()
		line := fmt.Sprintf(`{"type":"user","sessionId":%q,"timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":%q}}`+"\n", id, content)
		if err := os.WriteFile(filepath.Join(root, id+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 10 {
		writeSession(fmt.Sprintf("dup-%02d", i), "Reply with just OK")
		writeSession(fmt.Sprintf("uniq-%02d", i), fmt.Sprintf("distinct debugging note %d", i))
	}

	dir := filepath.Join(tmp, "index.db")
	if err := index.Ensure(dir, "", false, nil); err != nil {
		t.Fatal(err)
	}

	var embeddedTexts atomic.Int64
	const dim = 64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		embeddedTexts.Add(int64(len(body.Input)))
		out := make([][]float32, len(body.Input))
		for i, s := range body.Input {
			h := textHash128(s)
			rng := rand.New(rand.NewSource(int64(h[0]) | int64(h[1])<<8 | int64(h[2])<<16)) //nolint:gosec // deterministic test vector
			vec := make([]float32, dim)
			var norm float64
			for d := range dim {
				v := rng.Float64()*2 - 1
				vec[d] = float32(v)
				norm += v * v
			}
			inv := float32(1.0 / math.Sqrt(norm))
			for d := range dim {
				vec[d] *= inv
			}
			out[i] = vec
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer srv.Close()
	client := &Client{URL: srv.URL, Model: "test-djv2"}

	// Initial cold EmbedIndex: 20 records -> only 11 unique texts embedded!
	car, err := EmbedIndex(dir, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(car.Vectors) != 20 {
		t.Fatalf("len(car.Vectors) = %d, want 20 logical records", len(car.Vectors))
	}
	if got := embeddedTexts.Load(); got != 11 {
		t.Fatalf("cold EmbedIndex embedded %d texts, want 11 (SHA256_128 dedup over 10 duplicates)", got)
	}
	mm, err := OpenMmap(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mm.UniqueCount() != 11 {
		_ = mm.Close()
		t.Fatalf("DJV2 UniqueCount = %d, want 11", mm.UniqueCount())
	}
	_ = mm.Close()

	baseStatBefore, err := os.Stat(Path(dir))
	if err != nil {
		t.Fatal(err)
	}

	// Incremental append #1: add 1 new session (< 10% of 20 base records = < 2).
	// Must append to .vectors.wal WITHOUT rewriting .vectors.bin!
	writeSession("inc-01", "brand new incremental message one")
	if err := index.Ensure(dir, "", false, nil); err != nil {
		t.Fatal(err)
	}
	embeddedTexts.Store(0)
	car2, err := EmbedIndex(dir, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	if embeddedTexts.Load() != 1 || len(car2.Vectors) != 21 {
		t.Fatalf("incremental #1 embedded=%d len=%d, want 1 and 21", embeddedTexts.Load(), len(car2.Vectors))
	}
	if _, err := os.Stat(WALPath(dir)); err != nil {
		t.Fatalf("expected .vectors.wal after sub-threshold incremental append: %v", err)
	}
	baseStatAfter, err := os.Stat(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if !baseStatAfter.ModTime().Equal(baseStatBefore.ModTime()) || baseStatAfter.Size() != baseStatBefore.Size() {
		t.Fatalf("base .vectors.bin was rewritten on a 1-vector append (size %d->%d)", baseStatBefore.Size(), baseStatAfter.Size())
	}

	// Read(dir) replays .vectors.wal seamlessly.
	replayed, err := Read(dir)
	if err != nil || len(replayed.Vectors) != 21 {
		t.Fatalf("Read with WAL = %d vectors, err=%v; want 21", len(replayed.Vectors), err)
	}

	// Append torn garbage to .vectors.wal tail (simulating crash mid-append) -> Read still recovers all 21!
	wf, err := os.OpenFile(WALPath(dir), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = wf.Write([]byte("DWAL\xff\x00\x00\x00corrupt"))
	_ = wf.Close()
	invalidateReadMemo()
	recovered, err := Read(dir)
	if err != nil || len(recovered.Vectors) != 21 {
		t.Fatalf("Read with torn WAL tail = %d, err=%v; want 21", len(recovered.Vectors), err)
	}

	// Incremental append #2: add 2 more sessions -> WAL reaches >= 10% of 20 (>= 2) -> compacts into DJV2 and removes WAL!
	writeSession("inc-02", "brand new incremental message two")
	writeSession("inc-03", "Reply with just OK") // duplicate of existing text -> 0 HTTP embed calls!
	if err := index.Ensure(dir, "", false, nil); err != nil {
		t.Fatal(err)
	}
	embeddedTexts.Store(0)
	car3, err := EmbedIndex(dir, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	if embeddedTexts.Load() != 1 {
		t.Fatalf("incremental #2 embedded %d texts, want 1 (inc-03 deduplicated against base)", embeddedTexts.Load())
	}
	if len(car3.Vectors) != 23 {
		t.Fatalf("compacted vectors = %d, want 23", len(car3.Vectors))
	}
	if _, err := os.Stat(WALPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("expected .vectors.wal to be removed after >=10%% threshold compaction, stat err=%v", err)
	}
}

func TestDJV2Top1RecallParityAndSizeCompression(t *testing.T) {
	const (
		nVecs   = 1000
		dim     = 1024
		queries = 100
	)
	rng := rand.New(rand.NewSource(42)) //nolint:gosec // deterministic benchmark fixture
	makeUnit := func() []float32 {
		v := make([]float32, dim)
		var norm float64
		for d := range dim {
			// Realistic anisotropic cone (mean shift +0.03 + Gaussian residual).
			x := 0.03 + rng.NormFloat64()*0.1
			v[d] = float32(x)
			norm += x * x
		}
		inv := float32(1.0 / math.Sqrt(norm))
		for d := range dim {
			v[d] *= inv
		}
		return v
	}

	vecs := make([]Vector, nVecs)
	for i := range nVecs {
		key := fmt.Sprintf("antigravity:session-%04d", i)
		vecs[i] = Vector{
			Offset: int64(i * 128),
			Ident:  uint64(i + 1),
			Key:    key,
			Values: makeUnit(),
		}
	}
	car := Sidecar{Model: "qwen3-1024|Document: ", Generation: "2026-11-26T00:00:00Z+128000", Dim: dim, Covered: nVecs, Vectors: vecs}

	tmp := t.TempDir()
	djv1Dir := filepath.Join(tmp, "v1", "index.db")
	djv2Dir := filepath.Join(tmp, "v2", "index.db")
	if err := os.MkdirAll(djv1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(djv2Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeDJV1(djv1Dir, car); err != nil {
		t.Fatal(err)
	}
	if err := writeDJV2(djv2Dir, car); err != nil {
		t.Fatal(err)
	}
	st1, _ := os.Stat(Path(djv1Dir))
	stV2, _ := os.Stat(Path(djv2Dir))
	ratioV2 := float64(st1.Size()) / float64(stV2.Size())
	if ratioV2 < 3.6 {
		t.Fatalf("DJV2 compression ratio = %.2fx (%d B vs %d B), want >= 3.6x", ratioV2, st1.Size(), stV2.Size())
	}
	if err := write(djv2Dir, car); err != nil {
		t.Fatal(err)
	}

	st2, _ := os.Stat(Path(djv2Dir))
	ratio := float64(st1.Size()) / float64(st2.Size())
	if ratio < 3.4 {
		t.Fatalf("DJV3 compression ratio = %.2fx (%d B vs %d B), want >= 3.4x", ratio, st1.Size(), st2.Size())
	}

	readV2, err := Read(djv2Dir)
	if err != nil {
		t.Fatal(err)
	}
	mm, err := OpenMmap(djv2Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mm.Close() }()

	// Verify Top-1 recall parity on planted queries (exact vector + realistic query noise).
	agreeRead := 0
	agreeMmap := 0
	for qIdx := range queries {
		target := qIdx * (nVecs / queries)
		q := make([]float32, dim)
		var qNorm float64
		for d := range dim {
			val := float64(vecs[target].Values[d])*0.75 + rng.NormFloat64()*0.02
			q[d] = float32(val)
			qNorm += val * val
		}
		inv := float32(1.0 / math.Sqrt(qNorm))
		for d := range dim {
			q[d] *= inv
		}

		bestV1, bestV1Score := "", -2.0
		bestV2, bestV2Score := "", -2.0
		for i := range nVecs {
			if c1 := Cosine(q, vecs[i].Values); c1 > bestV1Score {
				bestV1Score, bestV1 = c1, vecs[i].Key
			}
			if c2 := Cosine(q, readV2.Vectors[i].Values); c2 > bestV2Score {
				bestV2Score, bestV2 = c2, readV2.Vectors[i].Key
			}
		}
		mmScores := mm.MaxSessionCosines(q, nil)
		bestMM, bestMMScore := "", -2.0
		for k, sc := range mmScores {
			if sc > bestMMScore {
				bestMMScore, bestMM = sc, k
			}
		}
		if bestV2 == bestV1 {
			agreeRead++
		}
		if bestMM == bestV1 {
			agreeMmap++
		}
	}
	if agreeRead < queries || agreeMmap < queries {
		t.Fatalf("Top-1 parity: DJV2 Read=%d/%d, Mmap=%d/%d (want 100%%)", agreeRead, queries, agreeMmap, queries)
	}
}

func BenchmarkSidecarDJV1vsDJV2(b *testing.B) {
	const (
		nVecs = 4000
		dim   = 1024
	)
	rng := rand.New(rand.NewSource(7)) //nolint:gosec // benchmark fixture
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
			Key:    fmt.Sprintf("antigravity:sess-%04d", i/4),
			Values: v,
		}
	}
	car := Sidecar{Model: "m", Generation: "g", Dim: dim, Covered: nVecs, Vectors: vecs}
	q := vecs[0].Values

	tmp := b.TempDir()
	v1Dir := filepath.Join(tmp, "v1", "index.db")
	v2Dir := filepath.Join(tmp, "v2", "index.db")
	_ = os.MkdirAll(v1Dir, 0o755)
	_ = os.MkdirAll(v2Dir, 0o755)
	if err := writeDJV1(v1Dir, car); err != nil {
		b.Fatal(err)
	}
	if err := write(v2Dir, car); err != nil {
		b.Fatal(err)
	}

	b.Run("DJV1_ColdRead", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			got, err := readFile(Path(v1Dir))
			if err != nil || len(got.Vectors) != nVecs {
				b.Fatal(err)
			}
		}
	})
	b.Run("DJV2_ColdReadDequant", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			got, err := readFile(Path(v2Dir))
			if err != nil || len(got.Vectors) != nVecs {
				b.Fatal(err)
			}
		}
	})
	b.Run("DJV2_ColdOpenMmapOnly", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			mm, err := OpenMmap(v2Dir)
			if err != nil || mm.Count() != nVecs {
				b.Fatal(err)
			}
			_ = mm.Close()
		}
	})
	b.Run("DJV2_MmapQuantizedScan", func(b *testing.B) {
		mm, err := OpenMmap(v2Dir)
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
	})
	b.Run("CosineFloat32Scan", func(b *testing.B) {
		got, _ := readFile(Path(v2Dir))
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			best := -2.0
			for i := range got.Vectors {
				if c := Cosine(q, got.Vectors[i].Values); c > best {
					best = c
				}
			}
			if best <= 0 {
				b.Fatal("bad cosine")
			}
		}
	})
}
