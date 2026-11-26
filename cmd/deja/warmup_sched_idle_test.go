package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestHookEmbedTakesWarmupBudget(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("single-core host")
	}
	was := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(was) })
	all := runtime.NumCPU()
	runtime.GOMAXPROCS(all)

	t.Setenv("DEJA_WARMUP_SENTINEL", "")
	t.Setenv("DEJA_HOOK_REFRESH", "")
	t.Setenv("DEJA_HOOK_EMBED", "1")
	t.Setenv("GOMAXPROCS", "")

	takeWarmupBudget()
	if now, want := runtime.GOMAXPROCS(0), min(max(all/2, 1), 8); now != want {
		t.Fatalf("DEJA_HOOK_EMBED kept %d of %d cores, want %d", now, all, want)
	}
}

func TestFinishPromptArmClampsPrecisionAgainstFalseFires(t *testing.T) {
	arm := promptArmReport{
		Cases:      10,
		Fired:      5,
		Correct:    4,
		FalseFires: 2,
	}
	finishPromptArm(&arm, []int{3, 4, 5})
	if arm.Precision != 0.6 {
		t.Fatalf("Precision = %v, want 0.6 (clamped to Fired-FalseFires = 3/5)", arm.Precision)
	}
}

func TestMeasureLiveRepoFollowsSymlinkedWorkspaceRoot(t *testing.T) {
	hermeticEnv(t)
	tmp := t.TempDir()
	realRepo := filepath.Join(tmp, "real-repo")
	if err := os.MkdirAll(realRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRepo, "app.go"), []byte("package app\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkRepo := filepath.Join(tmp, "sym-repo")
	if err := os.Symlink(realRepo, linkRepo); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	indexDir := filepath.Join(tmp, "index.db")
	rep, err := measureLiveRepo(indexDir, linkRepo)
	if err != nil {
		t.Fatalf("measureLiveRepo(symlink): %v", err)
	}
	if rep.SourceFiles != 1 || rep.Repo != "real-repo" {
		t.Fatalf("symlinked measureLiveRepo = {Repo:%q SourceFiles:%d}, want {Repo:\"real-repo\" SourceFiles:1}", rep.Repo, rep.SourceFiles)
	}
}
