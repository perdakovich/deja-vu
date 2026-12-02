package usage

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestStatusCountersCacheStaysWarmAcrossSeconds(t *testing.T) {
	dir := t.TempDir() + "/idx"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := Path(dir)
	ts := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	line := `{"t":"` + ts + `","kind":"recall","q":"alpha","sessions":2,"bytes":512,"raw":4096}` + "\n"
	blob := strings.Repeat(line, (statusCountersCacheMinBytes/len(line))+16)
	if err := os.WriteFile(p, []byte(blob), 0o600); err != nil {
		t.Fatal(err)
	}

	_ = StatusCounters(dir)
	cp := statusCountersCachePath(dir)
	st1, err := os.Stat(cp)
	if err != nil {
		t.Fatalf("expected cache file %s: %v", cp, err)
	}
	t0 := time.Now().Unix()
	for time.Now().Unix() == t0 {
		time.Sleep(10 * time.Millisecond)
	}
	_ = StatusCounters(dir)
	st2, err := os.Stat(cp)
	if err != nil {
		t.Fatal(err)
	}
	if !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatalf("StatusCounters rewrote %s across 1s boundary with zero log writes (mtime %v -> %v)",
			cp, st1.ModTime(), st2.ModTime())
	}
}
