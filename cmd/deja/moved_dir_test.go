package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestFilesMovedSinceSkipsDirectoryPaths(t *testing.T) {
	root := t.TempDir()
	subDir := filepath.Join(root, "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	untouchedFile := filepath.Join(subDir, "other.go")
	if err := os.WriteFile(untouchedFile, []byte("package pkg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-q")
	runGit("add", "pkg/other.go")
	runGit("commit", "-qm", "commit inside pkg")

	since := time.Now().Add(-24 * time.Hour)

	// Passing the directory path itself must be skipped (neither Looked nor Changed),
	// rather than walking the whole subtree with `git log -- pkg`.
	gotDir := filesMovedSince([]string{subDir, root}, since, 5*time.Second)
	if gotDir.Changed != 0 || gotDir.Looked != 0 {
		t.Fatalf("filesMovedSince on directories = %+v, want {Changed:0 Looked:0}", gotDir)
	}

	// Control: passing the actual file path still counts the commit.
	gotFile := filesMovedSince([]string{untouchedFile}, since, 5*time.Second)
	if gotFile.Changed != 1 || gotFile.Looked != 1 {
		t.Fatalf("filesMovedSince on file = %+v, want {Changed:1 Looked:1}", gotFile)
	}
}
