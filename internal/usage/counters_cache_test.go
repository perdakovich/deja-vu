package usage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStatusCountersCacheLargeLog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index.db")
	// Write enough events to cross the 32 KiB cache threshold.
	for range 400 {
		RecordResultRaw(dir, KindRecall, 512, 1, false, 4096)
	}
	fi, err := os.Stat(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() < statusCountersCacheMinBytes {
		t.Fatalf("usage log size = %d, want >= %d", fi.Size(), statusCountersCacheMinBytes)
	}

	first := StatusCounters(dir)
	if first.Recalls != 400 {
		t.Fatalf("first.Recalls = %d, want 400", first.Recalls)
	}
	if _, err := os.Stat(statusCountersCachePath(dir)); err != nil {
		t.Fatalf("expected counters cache file: %v", err)
	}

	second := StatusCounters(dir)
	if second != first {
		t.Fatalf("cached StatusCounters = %+v, want %+v", second, first)
	}

	// Appending another event invalidates the cache immediately.
	RecordResultRaw(dir, KindRecall, 1024, 1, false, 8192)
	third := StatusCounters(dir)
	if third.Recalls != 401 || third.Bytes != first.Bytes+1024 {
		t.Fatalf("post-append StatusCounters = %+v, want recalls=401 bytes=%d", third, first.Bytes+1024)
	}
}
