package index

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func writeSnapshotTestSessions(t *testing.T, claudeProj string, count int, payloadRepeat int, prefix string) {
	t.Helper()
	for i := range count {
		id := fmt.Sprintf("snap-sess-%03d", i)
		var b strings.Builder
		// Mix small raw records (< 256 B) and larger deflated records (> 512 B)
		// so both recordRaw and recordDeflated paths are exercised.
		msg1 := fmt.Sprintf("%s short question %d about record snapshot pinning", prefix, i)
		msg2 := fmt.Sprintf("%s detailed answer %d: %s", prefix, i, strings.Repeat("vector-embed-batch-safety ", payloadRepeat+i%5))
		fmt.Fprintf(&b, `{"type":"user","sessionId":%q,"cwd":"/work/snap","timestamp":"2026-04-01T10:%02d:00Z","message":{"role":"user","content":%q}}`+"\n", id, i%60, msg1)
		fmt.Fprintf(&b, `{"type":"assistant","sessionId":%q,"cwd":"/work/snap","timestamp":"2026-04-01T10:%02d:01Z","message":{"role":"assistant","content":%q}}`+"\n", id, i%60, msg2)
		if err := os.WriteFile(filepath.Join(claudeProj, id+".jsonl"), []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func setupSnapshotTestEnv(t *testing.T) (dir string, claudeProj string) {
	t.Helper()
	tmp := t.TempDir()
	setHome(t, tmp)
	claudeRoot := filepath.Join(tmp, "claude")
	claudeProj = filepath.Join(claudeRoot, "-work-snap")
	if err := os.MkdirAll(claudeProj, 0o755); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"DEJA_CLAUDE_ROOT":      claudeRoot,
		"DEJA_CODEX_ROOT":       filepath.Join(tmp, "codex"),
		"DEJA_OPENCODE_DB":      filepath.Join(tmp, "opencode.db"),
		"DEJA_AIDER_ROOTS":      filepath.Join(tmp, "aider"),
		"DEJA_GEMINI_ROOT":      filepath.Join(tmp, "gemini"),
		"DEJA_CURSOR_ROOT":      filepath.Join(tmp, "cursor"),
		"DEJA_CURSOR_CLI_ROOT":  filepath.Join(tmp, "cursor-cli"),
		"DEJA_ANTIGRAVITY_ROOT": filepath.Join(tmp, "antigravity"),
		"DEJA_GROK_ROOT":        filepath.Join(tmp, "grok"),
		"DEJA_QWEN_ROOT":        filepath.Join(tmp, "qwen"),
		"DEJA_NOTES_FILE":       filepath.Join(tmp, "notes.jsonl"),
	} {
		t.Setenv(k, v)
	}
	dir = filepath.Join(tmp, "index.db")
	return dir, claudeProj
}

func TestSnapshotSurvivesRebuildAndUnlink(t *testing.T) {
	dir, proj := setupSnapshotTestEnv(t)
	writeSnapshotTestSessions(t, proj, 16, 15, "gen-one")
	if err := Ensure(dir, "claude", true, nil); err != nil {
		t.Fatalf("initial Ensure: %v", err)
	}

	snap, err := OpenRecordSnapshot(dir)
	if err != nil {
		t.Fatalf("OpenRecordSnapshot: %v", err)
	}
	defer func() { _ = snap.Close() }()

	genBefore := snap.Generation()
	if genBefore == "" {
		t.Fatal("snapshot Generation() is empty")
	}

	var walked []OffsetRecord
	if err := snap.WalkRecords(func(r OffsetRecord) error {
		walked = append(walked, r)
		return nil
	}); err != nil {
		t.Fatalf("snap.WalkRecords: %v", err)
	}
	if len(walked) != 32 {
		t.Fatalf("walked %d records, want 32", len(walked))
	}

	// Aggressively replace transcripts with completely different lengths and force
	// multiple full rebuilds (swapIndexDir + clearParked unlinking old records.bin!).
	for round := 1; round <= 3; round++ {
		writeSnapshotTestSessions(t, proj, 20, 40+round*10, fmt.Sprintf("gen-rebuilt-%d-shifted-offsets", round))
		if err := Ensure(dir, "claude", true, nil); err != nil {
			t.Fatalf("rebuild round %d Ensure: %v", round, err)
		}
	}

	genAfter, err := Generation(dir)
	if err != nil {
		t.Fatalf("Generation after rebuild: %v", err)
	}
	if genAfter == genBefore {
		t.Fatalf("index generation did not advance after rebuild (%q)", genAfter)
	}

	// ReadRecordsAt on the pinned snapshot MUST still return every single gen-one
	// record intact — zero ENOENT, zero "exceeds cap" corruption!
	offsets := make([]int64, len(walked))
	for i, w := range walked {
		offsets[i] = w.Offset
	}
	// Pass offsets in reverse + duplicated order to exercise sort+compact.
	revOffsets := make([]int64, 0, len(offsets)+2)
	for i := len(offsets) - 1; i >= 0; i-- {
		revOffsets = append(revOffsets, offsets[i])
	}
	revOffsets = append(revOffsets, offsets[0], offsets[len(offsets)-1])

	got, err := snap.ReadRecordsAt(revOffsets)
	if err != nil {
		t.Fatalf("snap.ReadRecordsAt after concurrent rebuild+unlink failed: %v", err)
	}
	if len(got) != len(walked) {
		t.Fatalf("ReadRecordsAt returned %d records, want %d", len(got), len(walked))
	}
	for i := range walked {
		if got[i].Offset != walked[i].Offset ||
			got[i].Record.Key != walked[i].Record.Key ||
			got[i].Record.Role != walked[i].Record.Role ||
			got[i].Record.Text != walked[i].Record.Text {
			t.Fatalf("record %d mismatch:\n got: %+v\nwant: %+v", i, got[i], walked[i])
		}
	}

	// A second WalkRecords on the same snapshot must still start cleanly at offset 0.
	var walked2 int
	if err := snap.WalkRecords(func(r OffsetRecord) error {
		if r.Record.Text != walked[walked2].Record.Text {
			return fmt.Errorf("walk2[%d] text mismatch", walked2)
		}
		walked2++
		return nil
	}); err != nil || walked2 != len(walked) {
		t.Fatalf("second WalkRecords count=%d err=%v, want %d nil", walked2, err, len(walked))
	}

	// Close must be idempotent.
	if err := snap.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := snap.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestSnapshotConcurrentStressUnderRace(t *testing.T) {
	dir, proj := setupSnapshotTestEnv(t)
	writeSnapshotTestSessions(t, proj, 12, 12, "init-epoch")
	if err := Ensure(dir, "claude", true, nil); err != nil {
		t.Fatalf("initial Ensure: %v", err)
	}

	var stop atomic.Bool
	var writerErr atomic.Value
	var wg sync.WaitGroup

	// Writer goroutine continuously mutates transcripts (changing record lengths
	// so offsets shift wildly!) and runs full Ensure(..., true, nil) rebuilds.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for round := 1; round <= 10; round++ {
			writeSnapshotTestSessions(t, proj, 12+(round%5), 10+(round*7)%35, fmt.Sprintf("epoch-%02d-prefix", round))
			if err := Ensure(dir, "claude", true, nil); err != nil {
				writerErr.Store(fmt.Errorf("writer round %d: %w", round, err))
				stop.Store(true)
				return
			}
		}
		stop.Store(true)
	}()

	// 4 concurrent reader goroutines repeatedly open snapshots, walk all records,
	// and fetch batches via ReadRecordsAt verifying exact content parity.
	const readers = 4
	errCh := make(chan error, readers)
	for rIdx := range readers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			iters := 0
			for !stop.Load() || iters < 3 {
				iters++
				snap, err := OpenRecordSnapshot(dir)
				if err != nil {
					errCh <- fmt.Errorf("reader %d iter %d OpenRecordSnapshot: %w", id, iters, err)
					return
				}
				var recs []OffsetRecord
				if err := snap.WalkRecords(func(r OffsetRecord) error {
					recs = append(recs, r)
					return nil
				}); err != nil {
					_ = snap.Close()
					errCh <- fmt.Errorf("reader %d iter %d WalkRecords: %w", id, iters, err)
					return
				}
				if len(recs) == 0 {
					_ = snap.Close()
					errCh <- fmt.Errorf("reader %d iter %d walked 0 records", id, iters)
					return
				}
				// Fetch in multiple small batches (like EmbedIndex does!) while swaps keep firing.
				for start := 0; start < len(recs); start += 7 {
					end := min(start+7, len(recs))
					offs := make([]int64, end-start)
					for i := start; i < end; i++ {
						offs[i-start] = recs[i].Offset
					}
					batch, err := snap.ReadRecordsAt(offs)
					if err != nil {
						_ = snap.Close()
						errCh <- fmt.Errorf("reader %d iter %d ReadRecordsAt: %w", id, iters, err)
						return
					}
					if len(batch) != end-start {
						_ = snap.Close()
						errCh <- fmt.Errorf("reader %d iter %d batch len=%d want %d", id, iters, len(batch), end-start)
						return
					}
					for i, got := range batch {
						want := recs[start+i]
						if got.Offset != want.Offset || got.Record.Key != want.Record.Key || got.Record.Text != want.Record.Text {
							_ = snap.Close()
							errCh <- fmt.Errorf("reader %d iter %d batch mismatch at off=%d", id, iters, want.Offset)
							return
						}
					}
				}
				if err := snap.Close(); err != nil {
					errCh <- fmt.Errorf("reader %d iter %d Close: %w", id, iters, err)
					return
				}
			}
		}(rIdx)
	}

	wg.Wait()
	close(errCh)
	if werr := writerErr.Load(); werr != nil {
		t.Fatal(werr)
	}
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestSnapshotErrorPaths(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := OpenRecordSnapshot(missing); err == nil {
		t.Fatal("OpenRecordSnapshot succeeded on missing dir")
	}
	emptyDir := filepath.Join(t.TempDir(), "empty.db")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRecordSnapshot(emptyDir); err == nil {
		t.Fatal("OpenRecordSnapshot succeeded on empty dir without records.bin/manifest.gob")
	}
	var nilSnap *RecordSnapshot
	if err := nilSnap.Close(); err != nil {
		t.Fatalf("nil snapshot Close returned error: %v", err)
	}
}
