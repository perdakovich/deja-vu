package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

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

	// Cache file must exist at the exact path the shell launcher expects.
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

func TestLauncherStatuslineFastPathAndSWR(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no shell launcher on windows")
	}
	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("timeout binary unavailable")
	}
	tmp := hermeticEnv(t)
	dir := index.DefaultDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.gob"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create a mock deja binary that records invocations and writes the cache file.
	callsFile := filepath.Join(tmp, "calls.log")
	delayFile := filepath.Join(tmp, "delay.flag")
	mockBin := filepath.Join(tmp, "mock-deja")
	mockScript := `#!/bin/sh
echo "call:$*" >> ` + shellQuote(callsFile) + `
if [ -f ` + shellQuote(delayFile) + ` ]; then
  sleep 1
fi
mkdir -p ` + shellQuote(statuslineCacheDir(dir)) + `
today=$(date +%Y-%m-%d)
msig="-"
if [ -e ` + shellQuote(filepath.Join(dir, "manifest.gob")) + ` ]; then
  msig="present"
fi
printf '%s|%s|sig\ndeja · %s\n' "$today" "$msig" "$msig" > ` + shellQuote(filepath.Join(statuslineCacheDir(dir), "abc-123_100.txt")) + `
printf 'deja · %s' "$msig"
`
	if err := os.WriteFile(mockBin, []byte(mockScript), 0o755); err != nil {
		t.Fatal(err)
	}

	launcher := filepath.Join(tmp, "deja-hook")
	if err := os.WriteFile(launcher, []byte(dejaLauncherScript(mockBin)), 0o755); err != nil {
		t.Fatal(err)
	}

	payload := `{"session_id":"abc-123","width":100}`
	run := func() (string, time.Duration) {
		t.Helper()
		cmd := exec.Command(launcher, "statusline")
		cmd.Stdin = strings.NewReader(payload)
		cmd.Env = append(os.Environ(), "DEJA_BIN="+mockBin, "DEJA_INDEX_DIR="+dir, "COLUMNS=")
		start := time.Now()
		out, err := cmd.CombinedOutput()
		dur := time.Since(start)
		if err != nil {
			t.Fatalf("launcher failed (%v): %s", err, out)
		}
		return string(out), dur
	}

	// 1. Cold cache miss invokes mock deja and populates cache.
	got1, _ := run()
	if got1 != "deja · present" {
		t.Fatalf("cold run = %q, want %q", got1, "deja · present")
	}

	// 2. Warm fresh hit returns cached line WITHOUT invoking mock deja.
	got2, dur2 := run()
	if got2 != "deja · present" {
		t.Fatalf("warm hit = %q, want %q", got2, "deja · present")
	}
	calls, _ := os.ReadFile(callsFile)
	if n := len(strings.Split(strings.TrimSpace(string(calls)), "\n")); n != 1 {
		t.Fatalf("warm hit invoked deja again: calls=%d (%q)", n, calls)
	}
	if dur2 > 500*time.Millisecond {
		t.Errorf("warm hit took %v, expected fast shell return", dur2)
	}

	// 3. Stale cache (manifest newer than cache) returns cached line immediately
	// WITHOUT waiting for the 1s slow background refresh (proves FDs are closed).
	if err := os.WriteFile(delayFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(filepath.Join(dir, "manifest.gob"), future, future); err != nil {
		t.Fatal(err)
	}
	got3, dur3 := run()
	if got3 != "deja · present" {
		t.Fatalf("stale SWR run = %q, want cached line", got3)
	}
	if dur3 >= 700*time.Millisecond {
		t.Errorf("stale SWR blocked on 1s background refresh: took %v", dur3)
	}

	// 4. Removing manifest.gob when cached _msig != "-" triggers SWR refresh
	// so deleted-index state (#2419) self-heals instead of sticking all day.
	_ = os.Remove(delayFile)
	_ = os.Remove(filepath.Join(dir, "manifest.gob"))
	// Wait briefly for any prior background flock holder to finish, then trigger deleted-manifest SWR.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, _ = run()
		got4, _ := run()
		if got4 == "deja · -" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	gotFinal, _ := run()
	if gotFinal != "deja · -" {
		t.Fatalf("after manifest removal got %q, want refreshed missing-manifest state", gotFinal)
	}
}
