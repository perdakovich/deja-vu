package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func TestMCPPromoteLifecycleAndValidation(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-app")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	writeClaudeFixture(t, filepath.Join(proj, "deadend-01.jsonl"), "deadend-01", []string{
		`{"type":"user","sessionId":"deadend-01","cwd":"/work/app","timestamp":"2026-10-12T10:00:00Z","message":{"role":"user","content":"Try custom binary framing over stdio"}}`,
		`{"type":"assistant","sessionId":"deadend-01","cwd":"/work/app","timestamp":"2026-10-12T10:01:00Z","message":{"role":"assistant","content":"Rejected binary framing: stdio line parsers broke immediately."}}`,
	})
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// Reject invalid state cleanly
	if _, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"promote","q":"deadend-01","state":"bogus"}`)); err == nil {
		t.Fatal("expected error for invalid promote state")
	}

	// Promote as rejected with explicit note
	out, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"promote","q":"deadend-01","state":"rejected","note":"Binary framing over stdio broke line parsers"}`))
	if err != nil {
		t.Fatalf("mcp promote rejected failed: %v", err)
	}
	if !strings.Contains(out, "Promoted claude:deadend-01 as rejected") {
		t.Fatalf("unexpected promote receipt: %q", out)
	}

	promoted := sources.LoadPromotedNotes()
	if len(promoted) != 1 || promoted[0].State != "rejected" || promoted[0].Session != "claude:deadend-01" {
		t.Fatalf("promoted notes = %+v, want 1 rejected note for claude:deadend-01", promoted)
	}
}

func TestRememberCLICanonicalizesAbsoluteProjectPath(t *testing.T) {
	hermeticEnv(t)
	repoDir := filepath.Join(t.TempDir(), "Projects", "beanp")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := index.DefaultDir()
	if err := runRemember(dir, []string{"--project", repoDir, "Always test before committing"}); err != nil {
		t.Fatalf("runRemember failed: %v", err)
	}
	raw, err := os.ReadFile(sources.NotesFile())
	if err != nil {
		t.Fatalf("read notes file: %v", err)
	}
	wantProj := sources.ClaudeProjectName(repoDir)
	if !strings.Contains(string(raw), `"project":"`+wantProj+`"`) {
		t.Fatalf("notes.jsonl did not canonicalize project path %q -> %q:\n%s", repoDir, wantProj, string(raw))
	}
	if strings.Contains(string(raw), `"project":"`+repoDir+`"`) {
		t.Fatalf("notes.jsonl still stored raw absolute path %q:\n%s", repoDir, string(raw))
	}
}
