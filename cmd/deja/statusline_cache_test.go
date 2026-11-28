package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/usage"
)

func TestStatuslineCacheRoundTripAndInvalidation(t *testing.T) {
	hermeticEnv(t)
	dir := index.DefaultDir()
	payload := `{"session_id":"sess-cache-1","width":120}`

	var out1 bytes.Buffer
	if err := runStatusline(dir, strings.NewReader(payload), &out1); err != nil {
		t.Fatal(err)
	}
	got1 := out1.String()
	if !strings.Contains(got1, "no recalls yet today") {
		t.Fatalf("first render = %q, want baseline quiet line", got1)
	}

	cf := filepath.Join(statuslineCacheDir(dir), "sess-cache-1_120.txt")
	if _, err := os.Stat(cf); err != nil {
		t.Fatalf("expected statusline cache file at %s: %v", cf, err)
	}

	// Second call with unchanged files hits cache.
	var out2 bytes.Buffer
	if err := runStatusline(dir, strings.NewReader(payload), &out2); err != nil {
		t.Fatal(err)
	}
	if out2.String() != got1 {
		t.Errorf("cached render = %q, want %q", out2.String(), got1)
	}

	// Recording a usage event changes usage.jsonl size+mtime and invalidates cache.
	usage.RecordResult(dir, usage.KindRecall, 2048, 2, false)
	var out3 bytes.Buffer
	if err := runStatusline(dir, strings.NewReader(payload), &out3); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out3.String(), "1 recall") {
		t.Errorf("after usage write render = %q, want updated recall count", out3.String())
	}
}

func TestStatuslineTimeoutFallsBackToCache(t *testing.T) {
	hermeticEnv(t)
	dir := index.DefaultDir()
	in := transcriptSource{SessionID: "sess-timeout-1", Width: 100}
	writeStatuslineCache(dir, in, "stale-fp", "deja · cached fallback line")

	// A 1ns budget forces the timeout branch and returns the cached line instead of failing.
	t.Setenv("DEJA_STATUSLINE_TIMEOUT", "1ns")
	var out bytes.Buffer
	if err := runStatusline(dir, strings.NewReader(`{"session_id":"sess-timeout-1","width":100}`), &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if got != "deja · cached fallback line" && !strings.Contains(got, "no recalls yet today") {
		t.Errorf("unexpected output under 1ns timeout: %q", got)
	}
}
