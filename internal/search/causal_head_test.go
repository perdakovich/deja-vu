package search

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func writeRecord(path string, lines ...string) model.Message {
	return model.Message{Role: sources.RoleWrote, Text: sources.WroteRecord(path, strings.Join(lines, "\n"))}
}

// Code still in the tree lifts its session; code that was rolled back costs
// nothing; outside a repository nothing moves.
func TestCausalSurvivalLiftsOnlySurvivingEdits(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "pool.go")
	kept := "func acquireWithTimeout(ctx context.Context) (*Conn, error) {"
	if err := os.WriteFile(file, []byte("package pool\n\n"+kept+"\n\treturn nil, nil\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "internal", "x")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if RepoRoot(sub) != repo {
		t.Fatalf("RepoRoot(%s) = %q", sub, RepoRoot(sub))
	}
	if RepoRoot(t.TempDir()) != "" && !strings.HasPrefix(t.TempDir(), repo) {
		// A temp dir outside any repository finds none — unless the test
		// machine keeps its temp inside one, which is not this test's
		// business.
		t.Log("temp dir sits inside a repository")
	}
	rolledBack := Hit{Session: model.Session{ID: "experiment", Harness: "claude", Messages: []model.Message{
		writeRecord(file, "func acquireWithRetryLoop(ctx context.Context) (*Conn, error) {"),
	}}, Score: 10, LexRaw: 10}
	survived := Hit{Session: model.Session{ID: "fix", Harness: "claude", Messages: []model.Message{
		writeRecord(file, kept),
	}}, Score: 9, LexRaw: 9}
	talk := Hit{Session: model.Session{ID: "talk", Harness: "claude"}, Score: 8, LexRaw: 8}
	hits := CausalSurvival([]Hit{rolledBack, survived, talk}, repo)
	if hits[0].Session.ID != "fix" {
		t.Fatalf("surviving edit not lifted: %s first", hits[0].Session.ID)
	}
	for _, h := range hits {
		switch h.Session.ID {
		case "experiment":
			if h.Score != 10 {
				t.Fatalf("rolled-back experiment punished: %v", h.Score)
			}
		case "talk":
			if h.Score != 8 {
				t.Fatalf("session without writes moved: %v", h.Score)
			}
		case "fix":
			if h.Score != 9*causalSurvivalCeiling {
				t.Fatalf("fully surviving edit lifted to %v, want %v", h.Score, 9*causalSurvivalCeiling)
			}
		}
	}
	// No repository: 1.00x.
	again := CausalSurvival([]Hit{rolledBack, survived}, "")
	if again[0].Session.ID != "experiment" || again[0].Score != 10 {
		t.Fatalf("non-repo query moved hits: %+v", again)
	}
}

// The file cache answers repeat queries from memory and notices an edit.
func TestCausalSurvivalHeadCacheFollowsMtime(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.go")
	line := "const retryBudgetForIngestWorker = 12 // attempts"
	if err := os.WriteFile(p, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, _ := sources.HashWrittenLine(line)
	if !headLines(p)[h] {
		t.Fatal("line not found at HEAD")
	}
	if err := os.WriteFile(p, []byte("// gone entirely, nothing to see here at all\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}
	if headLines(p)[h] {
		t.Fatal("stale cache served a deleted line")
	}
}

// Two lifted hits still order by their lifted strength, and the disk check is
// bounded to causalMaxFiles (6) files per query.
func TestCausalSurvivalOrdersTwoLiftedHitsAndBoundsDiskFiles(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	lineA := "const poolAcquireRetryLimit = 10 // surviving line alpha"
	lineB := "const poolAcquireRetryLimit = 20 // replaced experiment beta"
	lineC := "const poolAcquireTimeoutSec = 30 // surviving line gamma"
	p := filepath.Join(repo, "pool.go")
	if err := os.WriteFile(p, []byte("package pool\n"+lineA+"\n"+lineC+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// partial survives 1/2 lines -> factor 1.125 -> 10 * 1.125 = 11.25.
	// full survives 1/1 line -> factor 1.25 -> 9.5 * 1.25 = 11.875 > 11.25.
	partial := Hit{Session: model.Session{ID: "partial", Harness: "claude", Messages: []model.Message{
		writeRecord(p, lineA, lineB),
	}}, Score: 10, LexRaw: 10}
	full := Hit{Session: model.Session{ID: "full", Harness: "claude", Messages: []model.Message{
		writeRecord(p, lineC),
	}}, Score: 9.5, LexRaw: 9.5}
	got := CausalSurvival([]Hit{partial, full}, repo)
	if got[0].Session.ID != "full" {
		t.Fatalf("fully surviving edit did not beat partially surviving edit: %s first", got[0].Session.ID)
	}
	// Eight distinct files: at most causalMaxFiles (6) are read from disk, so
	// files beyond the 6th stay neutral (1.00x).
	var hits []Hit
	for i := range 8 {
		name := filepath.Join(repo, string(rune('a'+i))+"_file.go")
		line := "const uniqueSurvivingConstantName_" + string(rune('a'+i)) + " = 42 // kept"
		if err := os.WriteFile(name, []byte("package p\n"+line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		hits = append(hits, Hit{
			Session: model.Session{ID: string(rune('a' + i)), Harness: "claude", Messages: []model.Message{writeRecord(name, line)}},
			Score:   10, LexRaw: 10,
		})
	}
	got = CausalSurvival(hits, repo)
	liftedCount := 0
	for _, h := range got {
		if h.Score > 10 {
			liftedCount++
		}
	}
	if liftedCount > causalMaxFiles {
		t.Fatalf("read %d files, exceeds causalMaxFiles=%d", liftedCount, causalMaxFiles)
	}
}
