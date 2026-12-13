package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func TestCompactionFreshnessCollectsLiveDirtyAndUntrackedPaths(t *testing.T) {
	t.Parallel()
	repo := compactionGitRepo(t)
	compactionWrite(t, filepath.Join(repo, "clean.go"), "package main\n")
	compactionWrite(t, filepath.Join(repo, "hot.go"), "package main\n")
	compactionWrite(t, filepath.Join(repo, "old.go"), "package main\n")
	compactionWrite(t, filepath.Join(repo, "docs", "spec.md"), strings.Repeat("spec\n", 1000))
	compactionGit(t, repo, "add", ".")
	compactionGit(t, repo, "commit", "-m", "initial")

	// Clean repo encodes an empty complete dirty set.
	cleanFresh := compactionFreshness(repo)
	if cleanFresh.Error != "" {
		t.Fatalf("clean repo freshness error: %#v", cleanFresh)
	}
	dirty, known, complete := digest.ParseWorktreeState(cleanFresh.WorktreeState)
	if !known || !complete || len(dirty) != 0 {
		t.Fatalf("clean repo parsed dirty=%v known=%t complete=%t (raw=%q)", dirty, known, complete, cleanFresh.WorktreeState)
	}

	// Dirty tracked edit + staged rename + untracked new file.
	compactionWrite(t, filepath.Join(repo, "hot.go"), "package main\n// edited\n")
	compactionGit(t, repo, "mv", "old.go", "renamed.go")
	compactionWrite(t, filepath.Join(repo, "pkg", "new_untracked.go"), "package pkg\n")

	dirtyFresh := compactionFreshness(repo)
	if dirtyFresh.Error != "" {
		t.Fatalf("dirty repo freshness error: %#v", dirtyFresh)
	}
	dirty, known, complete = digest.ParseWorktreeState(dirtyFresh.WorktreeState)
	if !known || !complete {
		t.Fatalf("expected known & complete dirty state, got known=%t complete=%t (raw=%q)", known, complete, dirtyFresh.WorktreeState)
	}
	for _, want := range []string{"hot.go", "renamed.go", "pkg/new_untracked.go"} {
		if !dirty[want] {
			t.Errorf("missing dirty path %q in %v", want, dirty)
		}
	}
	if dirty["clean.go"] || dirty["docs/spec.md"] || dirty["old.go"] {
		t.Errorf("unexpected clean/old path marked dirty: %v", dirty)
	}

	// End-to-end intersection with ExtractCompactionContext + RenderCompactionContext.
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	sess := model.Session{
		ID:      "git-temp-e2e",
		Harness: "claude",
		Project: "deja-vu",
		Messages: []model.Message{
			{Role: "user", Text: "Refactor compaction temperature handling", Time: at},
			{Role: sources.RoleFiles, Text: filepath.Join(repo, "docs", "spec.md"), Time: at.Add(time.Minute)},
			{Role: sources.RoleEdit, Text: filepath.Join(repo, "clean.go") + "\n-a\n+b", Time: at.Add(2 * time.Minute)},
			{Role: sources.RoleEdit, Text: filepath.Join(repo, "hot.go") + "\n-a\n+b", Time: at.Add(3 * time.Minute)},
			{Role: sources.RoleWrote, Text: filepath.Join(repo, "pkg", "new_untracked.go") + "\npackage pkg", Time: at.Add(4 * time.Minute)},
		},
	}
	ctx := digest.ExtractCompactionContext(sess, digest.ExtractOptions{Workspace: repo})
	ctx.Freshness = dirtyFresh
	rendered := digest.RenderCompactionContext(ctx, 4096)

	for _, want := range []string{
		"Session files (HOT=dirty, clean=committed, [skip]=read-only)",
		"- [HOT] hot.go",
		"- [HOT] pkg/new_untracked.go",
		"- [clean] clean.go",
		"- [skip] docs/spec.md",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered packet missing %q:\n%s", want, rendered)
		}
	}
}
