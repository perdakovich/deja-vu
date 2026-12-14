package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func TestTidyNotesCLI(t *testing.T) {
	hermeticEnv(t)
	home := filepath.Join(t.TempDir(), "alice")
	dejaRepo := filepath.Join(home, "Projects", "deja-vu")
	if err := os.MkdirAll(filepath.Join(dejaRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DEJA_UMBRELLA_ROOTS", "")

	customFile := filepath.Join(home, "custom-notes.jsonl")
	seed := strings.Join([]string{
		`{"ts":"2026-11-01T10:00:00Z","project":"Projects/beanp","text":"first"}`,
		`{"ts":"2026-11-02T10:00:00Z","project":"deja/vu","text":"second"}`,
		`{"ts":"2026-11-03T10:00:00Z","project":"alice","text":"third"}`,
		`deja:v1:c2VhbGVkLWxpbmU=`,
	}, "\n") + "\n"
	if err := os.WriteFile(customFile, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	// Unknown flag and missing --file value must error cleanly.
	if err := runTidyNotes("", []string{"--bogus"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
	if err := runTidyNotes("", []string{"--file"}); err == nil {
		t.Fatal("expected error for missing --file value")
	}
	if err := runTidyNotes("", []string{"extra-pos"}); err == nil {
		t.Fatal("expected error for unexpected positional argument")
	}

	// Dry-run with --json reports planned changes and leaves file untouched.
	var dryReport sources.TidyReport
	dryOut := captureStdout(t, func() {
		if err := runTidyNotes("", []string{"--dry-run", "--json", "--file=" + customFile}); err != nil {
			t.Fatalf("runTidyNotes dry-run json: %v", err)
		}
	})
	if err := json.Unmarshal([]byte(dryOut), &dryReport); err != nil {
		t.Fatalf("decode dry-run json: %v\n%s", err, dryOut)
	}
	if !dryReport.DryRun || dryReport.Changed != 3 || dryReport.Encrypted != 1 {
		t.Fatalf("dryReport = %+v, want DryRun=true Changed=3 Encrypted=1", dryReport)
	}
	raw, err := os.ReadFile(customFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != seed {
		t.Fatal("dry-run modified file")
	}

	// Real run rewrites atomically, then second run is a clean no-op.
	applyOut := captureStdout(t, func() {
		if aerr := runTidyNotes("", []string{"--file", customFile}); aerr != nil {
			t.Fatalf("runTidyNotes apply: %v", aerr)
		}
	})
	if !strings.Contains(applyOut, "normalized 3/4 lines") {
		t.Fatalf("unexpected apply output: %q", applyOut)
	}

	secondOut := captureStdout(t, func() {
		if serr := runTidyNotes("", []string{"--file", customFile}); serr != nil {
			t.Fatalf("runTidyNotes second run: %v", serr)
		}
	})
	if !strings.Contains(secondOut, "already clean") {
		t.Fatalf("expected second run to report already clean, got: %q", secondOut)
	}
}

func TestRememberAndPromoteCanonicalizeProjectsAndUmbrella(t *testing.T) {
	hermeticEnv(t)
	home := filepath.Join(t.TempDir(), "alice")
	dejaRepo := filepath.Join(home, "Projects", "deja-vu")
	if err := os.MkdirAll(filepath.Join(dejaRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DEJA_UMBRELLA_ROOTS", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	dir := index.DefaultDir()

	// 1. Standing in $HOME (umbrella root) without --project stores under "*".
	t.Chdir(home)
	if err := runRemember(dir, []string{"global umbrella preference"}); err != nil {
		t.Fatalf("runRemember in $HOME: %v", err)
	}

	// 2. Standing in a hyphenated repo stores "deja-vu" (not "deja/vu").
	t.Chdir(dejaRepo)
	if err := runRemember(dir, []string{"keep hyphenated repo intact"}); err != nil {
		t.Fatalf("runRemember in deja-vu: %v", err)
	}

	// 3. Promoting a session whose project is "Projects/beanp" stores canonical "beanp".
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-home-alice-Projects-beanp")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	writeClaudeFixture(t, filepath.Join(proj, "canon-01.jsonl"), "canon-01", []string{
		`{"type":"user","sessionId":"canon-01","cwd":"/home/alice/Projects/beanp","timestamp":"2026-11-10T10:00:00Z","message":{"role":"user","content":"Should we use WAL mode?"}}`,
		`{"type":"assistant","sessionId":"canon-01","cwd":"/home/alice/Projects/beanp","timestamp":"2026-11-10T10:01:00Z","message":{"role":"assistant","content":"Yes, always enable WAL mode for concurrent reads."}}`,
	})
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	var promoteOut bytes.Buffer
	if err := runPromote(dir, []string{"canon-01", "--state", "accepted", "--note", "enable WAL mode"}, &promoteOut); err != nil {
		t.Fatalf("runPromote: %v", err)
	}

	rawBytes, err := os.ReadFile(sources.NotesFile())
	if err != nil {
		t.Fatal(err)
	}
	body := string(rawBytes)
	if !strings.Contains(body, `"project":"*"`) {
		t.Errorf("expected umbrella remember to store project=\"*\", got:\n%s", body)
	}
	if strings.Contains(body, `"project":"alice"`) {
		t.Errorf("umbrella remember created a alice bucket:\n%s", body)
	}
	if !strings.Contains(body, `"project":"deja-vu"`) || strings.Contains(body, `"project":"deja/vu"`) {
		t.Errorf("expected hyphenated repo to store project=\"deja-vu\", got:\n%s", body)
	}
	if !strings.Contains(body, `"project":"beanp"`) {
		t.Errorf("expected promote to canonicalize Projects/beanp -> beanp, got:\n%s", body)
	}
}
