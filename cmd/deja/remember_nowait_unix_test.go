//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/vshulcz/deja-vu/internal/sources"
)

func TestRememberDoesNotBlockWhenIndexLocked(t *testing.T) {
	hermeticEnv(t)
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "index.db")

	lockFile, err := os.OpenFile(dir+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lockFile.Close() }()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("flock: %v", err)
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()

	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	t.Cleanup(func() { os.Stdout = oldStdout })

	const noteText = "non-blocking note under held lock"
	runErr := runRemember(dir, []string{"--project", "demo", noteText})
	_ = w.Close()
	os.Stdout = oldStdout

	buf := make([]byte, 4096)
	n, _ := r.Read(buf)
	_ = r.Close()
	out := string(buf[:n])

	if runErr != nil {
		t.Fatalf("runRemember failed under held lock: %v", runErr)
	}
	if !strings.Contains(out, "index busy") {
		t.Fatalf("expected busy notice in stdout, got %q", out)
	}
	data, err := os.ReadFile(sources.NotesFile())
	if err != nil {
		t.Fatalf("read notes file: %v", err)
	}
	if !strings.Contains(string(data), noteText) {
		t.Fatalf("expected note persisted in %s, got %q", sources.NotesFile(), string(data))
	}
}
