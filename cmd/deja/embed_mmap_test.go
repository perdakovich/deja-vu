package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/embed"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/search"
)

// asDJV2Sidecar rewrites the sidecar in dir into valid columnar DJV2 format so
// cmd/deja tests can verify maybeRerank and maybeSemantic across DJV3, DJV2, and DJV1.
func asDJV2Sidecar(t *testing.T, dir string) {
	t.Helper()
	s, err := embed.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	keyIdx := make(map[string]uint32)
	var keys []string
	keyIDs := make([]uint32, len(s.Vectors))
	keyArenaLen := 0
	for i, v := range s.Vectors {
		id, ok := keyIdx[v.Key]
		if !ok {
			id = uint32(len(keys))
			keyIdx[v.Key] = id
			keys = append(keys, v.Key)
			keyArenaLen += len(v.Key)
		}
		keyIDs[i] = id
	}

	var b bytes.Buffer
	u16 := func(v uint16) { _ = binary.Write(&b, binary.LittleEndian, v) }
	u32 := func(v uint32) { _ = binary.Write(&b, binary.LittleEndian, v) }
	u64 := func(v uint64) { _ = binary.Write(&b, binary.LittleEndian, v) }
	str := func(v string) { u32(uint32(len(v))); b.WriteString(v) }

	b.WriteString("DJV2")
	u16(3)
	u16(uint16(s.Dim))
	b.WriteByte(1) // AsymUINT8
	b.WriteByte(1) // sigma scaled
	u32(math.Float32bits(float32(s.CorpusSigma())))
	str(s.Model)
	str(s.Generation)
	u64(uint64(len(s.Vectors)))
	u64(uint64(s.Covered))
	u64(uint64(len(s.Vectors))) // unique = count
	u32(uint32(len(keys)))
	u32(uint32(keyArenaLen))
	for _, k := range keys {
		u16(uint16(len(k)))
	}
	for _, k := range keys {
		b.WriteString(k)
	}
	for _, v := range s.Vectors {
		u64(uint64(v.Offset))
	}
	for _, v := range s.Vectors {
		u64(v.Ident)
	}
	var zeroHash [16]byte
	for range s.Vectors {
		b.Write(zeroHash[:])
	}
	for _, kid := range keyIDs {
		u32(kid)
	}
	for i := range s.Vectors {
		u32(uint32(i))
	}
	if rem := b.Len() % 64; rem != 0 {
		b.Write(make([]byte, 64-rem))
	}
	codes := make([]byte, len(s.Vectors)*s.Dim)
	for i, v := range s.Vectors {
		mn, mx := v.Values[0], v.Values[0]
		for _, x := range v.Values[1:] {
			if x < mn {
				mn = x
			}
			if x > mx {
				mx = x
			}
		}
		u32(math.Float32bits(mn))
		u32(math.Float32bits(mx))
		row := codes[i*s.Dim : (i+1)*s.Dim]
		if mx > mn {
			inv := 255.0 / (float64(mx) - float64(mn))
			for d, x := range v.Values {
				q := int(math.Round((float64(x) - float64(mn)) * inv))
				row[d] = uint8(max(0, min(255, q)))
			}
		}
	}
	b.Write(codes)
	if err := os.WriteFile(embed.Path(dir), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	mm, err := embed.OpenMmap(dir)
	if err != nil {
		t.Fatalf("OpenMmap DJV2 fixture: %v", err)
	}
	defer func() { _ = mm.Close() }()
	if mm.Format() != "DJV2" {
		t.Fatalf("asDJV2Sidecar format = %q, want DJV2", mm.Format())
	}
}

func TestEmbedMmapMaybeRerankAndSemanticZeroHeapAndFormatCompat(t *testing.T) {
	hermeticEnv(t)
	unsetTestEnv(t, "DEJA_EMBED", "DEJA_EMBED_OFF", "DEJA_EMBED_QUERY_PREFIX", "DEJA_EMBED_PASSAGE_PREFIX")
	prevUnreadable, prevStale := saidSidecarUnreadable.Load(), saidSidecarStale.Load()
	t.Cleanup(func() {
		saidSidecarUnreadable.Store(prevUnreadable)
		saidSidecarStale.Store(prevStale)
	})

	store := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-proj-mmap")
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	// 3,000 unique 1024-d vectors -> floatArena unpack would allocate ~12.3 MiB per
	// load on the Go heap, whereas MmapSidecar keeps query heap allocations minimal!
	const (
		nNoiseTurns = 3000
		dim         = 1024
	)
	var noiseBuf strings.Builder
	for i := range nNoiseTurns {
		sessID := fmt.Sprintf("bg-%02d", i%30)
		fmt.Fprintf(&noiseBuf, `{"type":"user","sessionId":%q,"cwd":"/proj/mmap","timestamp":"2026-08-01T10:00:00Z","message":{"role":"user","content":"background unique passage number %d about unrelated topic"}}`+"\n", sessID, i)
	}
	if err := os.WriteFile(filepath.Join(store, "bg.jsonl"), []byte(noiseBuf.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct{ id, text string }{
		{"lex-noisy", "database pool configuration overview"},
		{"target-gold", "pgbouncer transaction pooling exhaustion fix"},
	} {
		line := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/proj/mmap","timestamp":"2026-08-02T10:00:00Z","message":{"role":"user","content":%q}}`+"\n", s.id, s.text)
		if err := os.WriteFile(filepath.Join(store, s.id+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	dir := os.Getenv("DEJA_INDEX_DIR")
	if err := index.Ensure(dir, "claude", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	qVec := make([]float32, dim)
	qVec[0] = 1.0
	noisyVec := make([]float32, dim)
	noisyVec[1] = 1.0

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([][]float32, len(body.Input))
		for i, text := range body.Input {
			switch {
			case strings.Contains(text, "pgbouncer") || strings.Contains(text, "exhaustion query"):
				out[i] = qVec
			case strings.Contains(text, "database pool configuration"):
				out[i] = noisyVec
			default:
				var seed int64
				for _, b := range []byte(text) {
					seed = seed*131 + int64(b)
				}
				rng := rand.New(rand.NewSource(seed))
				v := make([]float32, dim)
				var norm float64
				for d := 2; d < dim; d++ {
					x := rng.NormFloat64()
					v[d] = float32(x)
					norm += x * x
				}
				inv := float32(1.0 / math.Sqrt(norm))
				for d := 2; d < dim; d++ {
					v[d] *= inv
				}
				out[i] = v
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer ts.Close()

	t.Setenv("DEJA_EMBED_URL", ts.URL)
	t.Setenv("DEJA_EMBED_MODEL", "mmap-test-1024")
	t.Setenv("DEJA_EMBED_BATCH", "256")

	if _, err := embed.EmbedIndex(dir, &embed.Client{URL: ts.URL, Model: "mmap-test-1024", HTTP: ts.Client()}, nil); err != nil {
		t.Fatalf("EmbedIndex: %v", err)
	}

	noticeFile, err := os.CreateTemp(t.TempDir(), "notice")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = noticeFile.Close() }()

	hits := []search.Hit{
		{Session: model.Session{ID: "lex-noisy", Harness: "claude"}, LexRaw: 10, LexCov: 1.0, Score: 10, Count: 1, Tier: search.TierRelevance},
		{Session: model.Session{ID: "target-gold", Harness: "claude"}, LexRaw: 8, LexCov: 1.0, Score: 8, Count: 1, Tier: search.TierRelevance},
	}

	// 1. Verify DJV3 maybeRerank & maybeSemantic correctness AND near-zero heap allocation
	//    (no multi-MB floatArena unpack!).
	saidSidecarUnreadable.Store(false)
	saidSidecarStale.Store(false)
	ranked := maybeRerank(dir, append([]search.Hit(nil), hits...), search.Options{Query: "exhaustion query"}, noticeFile)
	if len(ranked) < 2 || ranked[0].Session.ID != "target-gold" {
		t.Fatalf("DJV3 maybeRerank top = %+v, want target-gold first", ranked)
	}
	semHits, used := maybeSemantic(dir, nil, search.Options{Query: "exhaustion query"}, noticeFile)
	if !used || len(semHits) == 0 || semHits[0].Session.ID != "target-gold" {
		t.Fatalf("DJV3 maybeSemantic = (used=%v, len=%d, top=%+v), want target-gold", used, len(semHits), semHits)
	}

	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	for range 3 {
		_ = maybeRerank(dir, append([]search.Hit(nil), hits...), search.Options{Query: "exhaustion query"}, noticeFile)
		_, _ = maybeSemantic(dir, nil, search.Options{Query: "exhaustion query"}, noticeFile)
	}
	runtime.ReadMemStats(&mAfter)
	allocDelta := mAfter.TotalAlloc - mBefore.TotalAlloc
	const maxAllowedAlloc = 6 << 20 // floatArena alone would be 12.3 MiB
	t.Logf("DJV3 3x(maybeRerank+maybeSemantic) TotalAlloc delta = %.2f MiB (%d B)", float64(allocDelta)/(1<<20), allocDelta)
	if allocDelta > maxAllowedAlloc {
		t.Fatalf("DJV3 maybeRerank/maybeSemantic allocated %.2f MiB (limit %.2f MiB) — suspected floatArena unpack!",
			float64(allocDelta)/(1<<20), float64(maxAllowedAlloc)/(1<<20))
	}

	// 2. Verify DJV2 and DJV1 compatibility through maybeRerank & maybeSemantic!
	for _, fmtName := range []string{"DJV2", "DJV1"} {
		t.Run(fmtName, func(t *testing.T) {
			subTmp := t.TempDir()
			subDir := filepath.Join(subTmp, "index.db")
			subRoot := filepath.Join(subTmp, "claude")
			subProj := filepath.Join(subRoot, "-proj-sub")
			if err := os.MkdirAll(subProj, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, s := range []struct{ id, text string }{
				{"lex-noisy", "database pool configuration overview"},
				{"target-gold", "pgbouncer transaction pooling exhaustion fix"},
			} {
				line := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/proj/sub","timestamp":"2026-08-02T10:00:00Z","message":{"role":"user","content":%q}}`+"\n", s.id, s.text)
				if err := os.WriteFile(filepath.Join(subProj, s.id+".jsonl"), []byte(line), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("DEJA_CLAUDE_ROOT", subRoot)
			if err := index.Ensure(subDir, "claude", true, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := embed.EmbedIndex(subDir, &embed.Client{URL: ts.URL, Model: "mmap-test-1024", HTTP: ts.Client()}, nil); err != nil {
				t.Fatal(err)
			}
			if fmtName == "DJV2" {
				asDJV2Sidecar(t, subDir)
			} else {
				asVersion1Sidecar(t, subDir)
			}

			saidSidecarUnreadable.Store(false)
	saidSidecarStale.Store(false)
			rOut := maybeRerank(subDir, append([]search.Hit(nil), hits...), search.Options{Query: "exhaustion query"}, noticeFile)
			if len(rOut) < 2 || rOut[0].Session.ID != "target-gold" {
				t.Fatalf("%s maybeRerank top = %+v, want target-gold", fmtName, rOut)
			}
			sOut, sUsed := maybeSemantic(subDir, nil, search.Options{Query: "exhaustion query"}, noticeFile)
			if !sUsed || len(sOut) == 0 || sOut[0].Session.ID != "target-gold" {
				t.Fatalf("%s maybeSemantic = (used=%v, hits=%+v), want target-gold", fmtName, sUsed, sOut)
			}
		})
	}
}
