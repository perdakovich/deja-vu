package sources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeLinkedWorktreeFixture(t *testing.T, mainRepo, wtDir, wtName string, relativeGitDir, withCommonDir, withDejaInWorktree bool) {
	t.Helper()
	wtAdmin := filepath.Join(mainRepo, ".git", "worktrees", wtName)
	if err := os.MkdirAll(wtAdmin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if withCommonDir {
		if err := os.WriteFile(filepath.Join(wtAdmin, "commondir"), []byte("../..\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitTarget := wtAdmin
	if relativeGitDir {
		rel, err := filepath.Rel(wtDir, wtAdmin)
		if err != nil {
			t.Fatal(err)
		}
		gitTarget = rel
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+filepath.ToSlash(gitTarget)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if withDejaInWorktree {
		if err := os.MkdirAll(filepath.Join(wtDir, ".deja"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLinkedGitWorktreeResolvesToMainRepoRootAndPreservesNotes(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("USERPROFILE", base)
	t.Setenv("DEJA_NOTES_FILE", filepath.Join(base, "personal-notes.jsonl"))
	t.Setenv("DEJA_REPO_DIR", "")

	mainRepo := filepath.Join(base, "work", "payments-api")
	if err := os.MkdirAll(filepath.Join(mainRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. External linked worktree with commondir and checked-out .deja/ directory.
	extWT := filepath.Join(base, "ext-worktrees", "swarm_share_worker1")
	makeLinkedWorktreeFixture(t, mainRepo, extWT, "worker1", false, true, true)
	extSub := filepath.Join(extWT, "internal", "billing")
	if err := os.MkdirAll(extSub, 0o755); err != nil {
		t.Fatal(err)
	}
	extFile := filepath.Join(extSub, "charge.go")
	if err := os.WriteFile(extFile, []byte("package billing\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := RepoRoot(extSub); got != mainRepo {
		t.Fatalf("RepoRoot(%q) = %q, want %q", extSub, got, mainRepo)
	}
	if got := NotesRepoRoot(extSub); got != mainRepo {
		t.Fatalf("NotesRepoRoot(%q) = %q, want %q", extSub, got, mainRepo)
	}
	if got := NotesRepoRoot(extWT); got != mainRepo {
		t.Fatalf("NotesRepoRoot(%q) with checked-out .deja = %q, want %q", extWT, got, mainRepo)
	}
	if proj, ok := repoProjectForFile(extFile); !ok || proj != "work/payments-api" {
		t.Fatalf("repoProjectForFile(%q) = (%q, %v), want (%q, true)", extFile, proj, ok, "work/payments-api")
	}

	// AppendRepoNoteTagged from inside the worktree must land in mainRepo/.deja/notes.jsonl.
	t.Chdir(extSub)
	now := time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)
	if _, err := AppendRepoNoteTagged("", "", "use idempotency keys on charge retries", []string{"billing"}, now); err != nil {
		t.Fatalf("AppendRepoNoteTagged from linked worktree: %v", err)
	}
	mainNotes := filepath.Join(mainRepo, ".deja", "notes.jsonl")
	rawMain, err := os.ReadFile(mainNotes)
	if err != nil {
		t.Fatalf("main repo notes missing at %s: %v", mainNotes, err)
	}
	if !strings.Contains(string(rawMain), "use idempotency keys on charge retries") {
		t.Fatalf("main repo notes missing saved text: %s", rawMain)
	}
	if _, err := os.Stat(filepath.Join(extWT, ".deja", "notes.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("ephemeral worktree unexpectedly received notes.jsonl: err=%v", err)
	}

	// 2. Relative gitdir: without commondir file (fallback to /.git/worktrees/).
	relWT := filepath.Join(base, "work", "rel-wt")
	makeLinkedWorktreeFixture(t, mainRepo, relWT, "relwt", true, false, false)
	if got := RepoRoot(relWT); got != mainRepo {
		t.Fatalf("RepoRoot(relative gitdir) = %q, want %q", got, mainRepo)
	}
	if got := NotesRepoRoot(relWT); got != mainRepo {
		t.Fatalf("NotesRepoRoot(relative gitdir) = %q, want %q", got, mainRepo)
	}

	// 3. Custom commondir outside /.git/worktrees/ layout.
	customAdmin := filepath.Join(base, "custom-admin", "wt-x")
	if err := os.MkdirAll(customAdmin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customAdmin, "commondir"), []byte(filepath.Join(mainRepo, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	customWT := filepath.Join(base, "custom-wt")
	if err := os.MkdirAll(customWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customWT, ".git"), []byte("gitdir: "+customAdmin+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := RepoRoot(customWT); got != mainRepo {
		t.Fatalf("RepoRoot(custom commondir) = %q, want %q", got, mainRepo)
	}

	// 4. Git submodule (.git -> .../.git/modules/<name>) must stay at submodule root.
	submodDir := filepath.Join(mainRepo, "vendor", "sublib")
	submodAdmin := filepath.Join(mainRepo, ".git", "modules", "vendor", "sublib")
	if err := os.MkdirAll(submodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(submodAdmin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(submodDir, ".git"), []byte("gitdir: ../../.git/modules/vendor/sublib\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := RepoRoot(submodDir); got != submodDir {
		t.Fatalf("RepoRoot(submodule) = %q, want submodule root %q", got, submodDir)
	}
}

func TestIsAgentScratchPathPreservesGeminiLinkedWorktrees(t *testing.T) {
	base := t.TempDir()
	mainRepo := filepath.Join(base, "work", "deja-vu")
	if err := os.MkdirAll(filepath.Join(mainRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Live linked worktree under ~/.gemini/antigravity-cli/swarm-workspaces/...
	swarmWT := filepath.Join(base, ".gemini", "antigravity-cli", "swarm-workspaces", "conv-1", "worker1")
	makeLinkedWorktreeFixture(t, mainRepo, swarmWT, "swarm-w1", false, true, false)
	swarmFile := filepath.Join(swarmWT, "internal", "sources", "notes.go")
	if err := os.MkdirAll(filepath.Dir(swarmFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(swarmFile, []byte("package sources\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if IsAgentScratchPath(swarmFile) {
		t.Fatalf("IsAgentScratchPath(%q) = true, want false for swarm linked worktree file", swarmFile)
	}
	if proj, ok := repoProjectForFile(swarmFile); !ok || proj != "work/deja-vu" {
		t.Fatalf("repoProjectForFile(%q) = (%q, %v), want (%q, true)", swarmFile, proj, ok, "work/deja-vu")
	}

	// Live linked worktree in an arbitrary directory under ~/.gemini/custom-wt/...
	customGemWT := filepath.Join(base, ".gemini", "custom-wt", "w2")
	makeLinkedWorktreeFixture(t, mainRepo, customGemWT, "gem-w2", false, true, false)
	customGemFile := filepath.Join(customGemWT, "cmd", "main.go")
	if err := os.MkdirAll(filepath.Dir(customGemFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if IsAgentScratchPath(customGemFile) {
		t.Fatalf("IsAgentScratchPath(%q) = true, want false for live linked worktree under .gemini", customGemFile)
	}
	// Nested scratch inside a linked worktree must still be flagged as scratch.
	nestedScratch := filepath.Join(customGemWT, ".claude", "memory.md")
	if !IsAgentScratchPath(nestedScratch) {
		t.Fatalf("IsAgentScratchPath(%q) = false, want true for nested .claude scratch", nestedScratch)
	}

	// Offline/removed swarm-workspaces path (no longer on disk after swarm kill).
	removedSwarmFile := "/Users/me/.gemini/antigravity-cli/swarm-workspaces/conv-9/worker2/pkg/api.go"
	if IsAgentScratchPath(removedSwarmFile) {
		t.Fatalf("IsAgentScratchPath(%q) = true, want false for removed swarm-workspaces file", removedSwarmFile)
	}
	// Real Antigravity brain/scratch files remain scratch.
	for _, scratch := range []string{
		filepath.Join(base, ".gemini", "antigravity-cli", "brain", "conv-1", "implementation_plan.md"),
		"/Users/me/.gemini/antigravity-cli/brain/1234/roadmap.md",
		"/Users/me/.gemini/antigravity-cli/swarm-workspaces/conv-9/worker2/.claude/plan.md",
	} {
		if !IsAgentScratchPath(scratch) {
			t.Errorf("IsAgentScratchPath(%q) = false, want true", scratch)
		}
	}
}
