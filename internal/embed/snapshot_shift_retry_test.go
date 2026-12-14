package embed

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
)

func TestEmbedIndexOnlyContextRespectsCanceledCtx(t *testing.T) {
	dir, _ := embedStore(t)
	var called atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{{1, 0, 0, 0}}})
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := &Client{URL: srv.URL, Model: "test-m", HTTP: srv.Client()}
	if err := EmbedIndexOnlyContext(ctx, dir, client, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("EmbedIndexOnlyContext(canceled) = %v, want context.Canceled", err)
	}
	if called.Load() != 0 {
		t.Fatalf("canceled EmbedIndexOnlyContext still sent %d embed requests", called.Load())
	}
}

func zeroRecordPayloadInPlace(t *testing.T, logPath string, off int64) {
	t.Helper()
	f, err := os.OpenFile(logPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var hdr [4]byte
	if _, rerr := f.ReadAt(hdr[:], off); rerr != nil {
		t.Fatal(rerr)
	}
	n := int(binary.LittleEndian.Uint32(hdr[:]))
	if n <= 0 {
		t.Fatalf("unexpected record payload size %d at offset %d", n, off)
	}
	zeros := make([]byte, n)
	if _, werr := f.WriteAt(zeros, off+4); werr != nil {
		t.Fatal(werr)
	}
	if serr := f.Sync(); serr != nil {
		t.Fatal(serr)
	}
}

func TestEmbedIndexFlushesWALAndRetriesOnceOnSnapshotShift(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("RecordSnapshot only pins records.bin fd on POSIX")
	}
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	claudeDir := filepath.Join(tmp, "claude")
	t.Setenv("DEJA_CLAUDE_ROOT", claudeDir)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	writeSess := func(id, msg string, idx int) {
		p := filepath.Join(claudeDir, "proj", id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/proj","timestamp":"2026-11-28T10:%02d:00Z","message":{"role":"user","content":%q}}`+"\n", id, idx, msg)
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for i := range 6 {
		writeSess(fmt.Sprintf("s%d", i), fmt.Sprintf("unique embed record payload number %d", i), i)
	}
	if err := index.Ensure(dir, "claude", true, nil); err != nil {
		t.Fatal(err)
	}

	prevBatch, prevCkpt := embedBatch, checkpointEvery
	prevHook := beforeEmbedBatchRead
	defer func() {
		embedBatch, checkpointEvery = prevBatch, prevCkpt
		beforeEmbedBatchRead = prevHook
	}()
	// High checkpointEvery ensures batch 0's vectors sit ONLY in deltaForWAL until
	// the mismatch defensive flush runs.
	embedBatch = 2
	checkpointEvery = 100

	var textsEmbedded atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		textsEmbedded.Add(int64(len(body.Input)))
		out := make([][]float32, len(body.Input))
		for i := range body.Input {
			out[i] = []float32{1, 0, 0, 0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer srv.Close()
	client := &Client{URL: srv.URL, Model: "test-m", HTTP: srv.Client()}

	// First run: corrupt batch 1's first record in place right before batch 1 reads it,
	// then restore the original bytes before the retry opens its fresh snapshot.
	origLog, err := os.ReadFile(filepath.Join(dir, "records.bin"))
	if err != nil {
		t.Fatal(err)
	}
	var shiftedOnce atomic.Bool
	var sawRetryBatch0 atomic.Bool
	// Mutate the pinned inode in place so attempt 0's snap sees a zeroed record,
	// then atomically replace records.bin with a clean copy (new inode) so attempt 1's
	// fresh snapshot walks and embeds the remaining records cleanly.
	beforeEmbedBatchRead = func(batchIndex int, sampleOffsets []int64) {
		if batchIndex == 1 && shiftedOnce.CompareAndSwap(false, true) {
			logPath := filepath.Join(dir, "records.bin")
			zeroRecordPayloadInPlace(t, logPath, sampleOffsets[0])
			tmpCopy := logPath + ".clean"
			if werr := os.WriteFile(tmpCopy, origLog, 0o600); werr != nil {
				t.Errorf("write clean copy: %v", werr)
				return
			}
			if rerr := os.Rename(tmpCopy, logPath); rerr != nil {
				t.Errorf("rename clean copy: %v", rerr)
			}
			return
		}
		if shiftedOnce.Load() && batchIndex == 0 && sawRetryBatch0.CompareAndSwap(false, true) {
			if st, serr := os.Stat(WALPath(dir)); serr != nil || st.Size() == 0 {
				t.Errorf("expected non-empty WAL flushed before retry, stat=%v err=%v", st, serr)
			}
		}
	}

	if runErr := EmbedIndexOnlyContext(context.Background(), dir, client, nil); runErr != nil {
		t.Fatalf("EmbedIndexOnlyContext failed after single retry: %v", runErr)
	}
	if !shiftedOnce.Load() {
		t.Fatal("control: beforeEmbedBatchRead never triggered batch 1 shift")
	}
	// Batch 0 embedded 2 records on attempt 0 and flushed them to WAL; retry must
	// reuse those 2 vectors and only embed the remaining 4 records (total 6 texts, not 8).
	if got := textsEmbedded.Load(); got != 6 {
		t.Fatalf("textsEmbedded = %d, want 6 (flushed WAL batch must be reused on retry)", got)
	}
	car, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(car.Vectors) != 6 {
		t.Fatalf("final sidecar has %d vectors, want 6", len(car.Vectors))
	}
}

func TestEmbedIndexPersistentShiftReturnsErrorWithoutLosingFlushedWAL(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("RecordSnapshot only pins records.bin fd on POSIX")
	}
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	claudeDir := filepath.Join(tmp, "claude")
	t.Setenv("DEJA_CLAUDE_ROOT", claudeDir)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	for i := range 6 {
		p := filepath.Join(claudeDir, "proj", fmt.Sprintf("p%d.jsonl", i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf(`{"type":"user","sessionId":"p%d","cwd":"/work/proj","timestamp":"2026-11-28T11:%02d:00Z","message":{"role":"user","content":"persistent shift record %d"}}`+"\n", i, i, i)
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := index.Ensure(dir, "claude", true, nil); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := make([][]float32, len(body.Input))
		for i := range body.Input {
			out[i] = []float32{0, 1, 0, 0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer srv.Close()
	client := &Client{URL: srv.URL, Model: "test-m", HTTP: srv.Client()}

	prevBatch, prevCkpt := embedBatch, checkpointEvery
	prevHook := beforeEmbedBatchRead
	defer func() {
		embedBatch, checkpointEvery = prevBatch, prevCkpt
		beforeEmbedBatchRead = prevHook
	}()
	embedBatch = 2
	checkpointEvery = 100

	// Corrupt a record on BOTH attempt 0 and attempt 1 right before batch 1 reads it
	// (always leaving the file corrupt on that batch so retry also hits mismatch).
	origLog, err := os.ReadFile(filepath.Join(dir, "records.bin"))
	if err != nil {
		t.Fatal(err)
	}
	var hookCalls atomic.Int32
	beforeEmbedBatchRead = func(batchIndex int, sampleOffsets []int64) {
		// On attempt 0: batch 0 succeeds (2 vectors in deltaForWAL), batch 1 shifts -> flushed to WAL.
		// On attempt 1: batch 0 has 2 remaining, batch 1 still shifts -> flushed to WAL & returns error.
		if batchIndex == 1 {
			n := hookCalls.Add(1)
			logPath := filepath.Join(dir, "records.bin")
			zeroRecordPayloadInPlace(t, logPath, sampleOffsets[0])
			if n == 1 {
				// Restore clean file for attempt 1's snapshot open, so attempt 1 can walk
				// records cleanly and then fail again on batch 1.
				tmpCopy := logPath + ".clean"
				_ = os.WriteFile(tmpCopy, origLog, 0o600)
				_ = os.Rename(tmpCopy, logPath)
			}
		}
	}

	err = EmbedIndexOnlyContext(context.Background(), dir, client, nil)
	if err == nil {
		t.Fatal("expected error when record shift persists on retry")
	}
	if !errors.Is(err, errSnapshotRecordShift) {
		t.Fatalf("expected errSnapshotRecordShift, got %v", err)
	}
	if !strings.Contains(err.Error(), "missing record at offset") && !strings.Contains(err.Error(), "record identity mismatch at offset") {
		t.Fatalf("unexpected error message: %v", err)
	}
	if hookCalls.Load() != 2 {
		t.Fatalf("expected exactly 2 attempts (1 initial + 1 retry), got %d batch-1 hits", hookCalls.Load())
	}

	// Prior embedded batches must have been preserved in the sidecar/WAL.
	partial, rerr := Read(dir)
	if rerr != nil {
		t.Fatalf("expected preserved partial sidecar/WAL after persistent shift, got err=%v", rerr)
	}
	if len(partial.Vectors) < 4 {
		t.Fatalf("expected at least 4 preserved vectors across attempts 0 and 1, got %d", len(partial.Vectors))
	}
}

func TestEmbedIncrementalDJV3FlushesWALAndRetriesOnceOnSnapshotShift(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("RecordSnapshot only pins records.bin fd on POSIX")
	}
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	claudeDir := filepath.Join(tmp, "claude")
	t.Setenv("DEJA_CLAUDE_ROOT", claudeDir)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	writeSess := func(id, msg string, idx int) {
		p := filepath.Join(claudeDir, "proj", id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work/proj","timestamp":"2026-11-28T12:%02d:00Z","message":{"role":"user","content":%q}}`+"\n", id, idx, msg)
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Build a base DJV3 sidecar with enough records so 4 new records stay well below
	// walCompactRatio and execute through tryEmbedIncrementalDJV3.
	for i := range 30 {
		writeSess(fmt.Sprintf("b%02d", i), fmt.Sprintf("base djv3 session message %d", i), i)
	}
	if err := index.Ensure(dir, "claude", true, nil); err != nil {
		t.Fatal(err)
	}

	var textsEmbedded atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		textsEmbedded.Add(int64(len(body.Input)))
		out := make([][]float32, len(body.Input))
		for i := range body.Input {
			out[i] = []float32{1, 0, 0, 0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer srv.Close()
	client := &Client{URL: srv.URL, Model: "test-m", HTTP: srv.Client()}

	if err := EmbedIndexOnlyContext(context.Background(), dir, client, nil); err != nil {
		t.Fatal(err)
	}
	textsEmbedded.Store(0)

	// Append 4 new sessions so incremental DJV3 embeds them in two batches of 2.
	for i := range 4 {
		writeSess(fmt.Sprintf("n%02d", i), fmt.Sprintf("new incremental djv3 message %d", i), 30+i)
	}
	if err := index.Ensure(dir, "claude", false, nil); err != nil {
		t.Fatal(err)
	}

	origLog, err := os.ReadFile(filepath.Join(dir, "records.bin"))
	if err != nil {
		t.Fatal(err)
	}

	prevBatch, prevCkpt := embedBatch, checkpointEvery
	prevHook := beforeEmbedBatchRead
	defer func() {
		embedBatch, checkpointEvery = prevBatch, prevCkpt
		beforeEmbedBatchRead = prevHook
	}()
	embedBatch = 2
	checkpointEvery = 100

	var shiftedOnce atomic.Bool
	beforeEmbedBatchRead = func(batchIndex int, sampleOffsets []int64) {
		if batchIndex == 1 && shiftedOnce.CompareAndSwap(false, true) {
			logPath := filepath.Join(dir, "records.bin")
			zeroRecordPayloadInPlace(t, logPath, sampleOffsets[0])
			tmpCopy := logPath + ".clean"
			if werr := os.WriteFile(tmpCopy, origLog, 0o600); werr != nil {
				t.Errorf("write clean copy: %v", werr)
				return
			}
			if rerr := os.Rename(tmpCopy, logPath); rerr != nil {
				t.Errorf("rename clean copy: %v", rerr)
			}
		}
	}

	if runErr := EmbedIndexOnlyContext(context.Background(), dir, client, nil); runErr != nil {
		t.Fatalf("incremental DJV3 retry failed: %v", runErr)
	}
	if !shiftedOnce.Load() {
		t.Fatal("control: incremental DJV3 batch-1 shift hook did not run")
	}
	if got := textsEmbedded.Load(); got != 4 {
		t.Fatalf("incremental textsEmbedded = %d, want 4 (flushed WAL batch must be reused on retry)", got)
	}
	car, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(car.Vectors) != 34 {
		t.Fatalf("final incremental DJV3 sidecar has %d vectors, want 34", len(car.Vectors))
	}
}
