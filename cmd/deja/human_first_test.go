package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestTUISearchAndRecallHumanFirstParity(t *testing.T) {
	hermeticEnv(t)

	agyRoot := os.Getenv("DEJA_ANTIGRAVITY_ROOT")
	now := time.Now().UTC().Truncate(time.Second)
	oldTime := now.Add(-6 * 24 * time.Hour)

	writeFile := func(p, body string, mtime time.Time) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if !mtime.IsZero() {
			if err := os.Chtimes(p, mtime, mtime); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 1. Active human conversation (parent of subagent).
	parentID := "human-parent-conv"
	parentTranscript := filepath.Join(agyRoot, "brain", parentID, ".system_generated", "logs", "transcript.jsonl")
	writeFile(parentTranscript,
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"`+now.Add(-15*time.Minute).Format(time.RFC3339)+`","content":"check postgres port config"}`+"\n"+
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"`+now.Add(-14*time.Minute).Format(time.RFC3339)+`","content":"postgres listens on port 6433 for staging cluster now"}`+"\n",
		now.Add(-14*time.Minute))

	// 2. Subagent spawned by parentID with higher term repetition.
	subID := "sub-worker-conv"
	subMeta := filepath.Join(agyRoot, "brain", parentID, ".system_generated", "subagents", subID+".json")
	writeFile(subMeta, `{"subagentDescriptor":{"typeName":"research","role":"Researcher"}}`, now.Add(-10*time.Minute))
	subTranscript := filepath.Join(agyRoot, "brain", subID, ".system_generated", "logs", "transcript.jsonl")
	writeFile(subTranscript,
		`{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"`+now.Add(-10*time.Minute).Format(time.RFC3339)+`","content":"Report sent to caller via send_message."}`+"\n"+
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"`+now.Add(-9*time.Minute).Format(time.RFC3339)+`","content":"postgres port postgres port postgres port confirmed 6433"}`+"\n",
		now.Add(-9*time.Minute))

	// 3. 6-day-old synthetic artifact-* plan with heavy keyword spam.
	oldConvID := "old-plan-conv"
	artifactPath := filepath.Join(agyRoot, "brain", oldConvID, "implementation_plan.md")
	writeFile(artifactPath,
		"# Postgres Port Plan\npostgres port 5432\npostgres port 5432\npostgres port 5432\npostgres port 5432\n",
		oldTime)

	// 4. Orphan agent-opened session (no human turn, no parent) in Claude store.
	claudeDir := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-app")
	writeFile(filepath.Join(claudeDir, "orphan.jsonl"),
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"postgres port postgres port postgres port 5432"}]},"timestamp":"`+now.Add(-30*time.Minute).Format(time.RFC3339)+`","sessionId":"orphan-agent","cwd":"/work/app"}`+"\n",
		now.Add(-30*time.Minute))

	// 5. Promoted deja note distilled from parentID.
	noteID := model.PromotedNoteID("antigravity:" + parentID)
	notesFile := os.Getenv("DEJA_NOTES_FILE")
	writeFile(notesFile,
		`{"id":"`+noteID+`","project":"-","title":"Postgres port is 6433 [accepted]","text":"postgres port moved to 6433 for staging","created":"`+now.Add(-5*time.Minute).Format(time.RFC3339)+`"}`+"\n",
		now.Add(-5*time.Minute))

	dir := os.Getenv("DEJA_INDEX_DIR")
	if err := index.Ensure(dir, "", false, nil); err != nil {
		t.Fatal(err)
	}

	opts := search.Options{Query: "postgres port", Now: now, Limit: 20}

	// Verify TUI best-first search parity.
	tuiHits, _, err := tuiSearchRead(dir, opts)
	if err != nil {
		t.Fatalf("tuiSearchRead: %v", err)
	}
	assertHumanFirstOrder := func(label string, hits []search.Hit) {
		t.Helper()
		pos := map[string]int{}
		for i, h := range hits {
			pos[h.Session.ID] = i
		}
		if _, hasSub := pos[subID]; hasSub {
			t.Fatalf("%s: subagent %q was not collapsed onto parent %q: %+v", label, subID, parentID, pos)
		}
		parentIdx, okParent := pos[parentID]
		if !okParent {
			t.Fatalf("%s: human parent %q missing from hits: %+v", label, parentID, pos)
		}
		if noteIdx, okNote := pos[noteID]; okNote && noteIdx > parentIdx {
			t.Errorf("%s: promoted note (%d) ranked below its source (%d)", label, noteIdx, parentIdx)
		}
		artID := "artifact-" + oldConvID + "-implementation_plan"
		if artIdx, okArt := pos[artID]; !okArt || artIdx < parentIdx {
			t.Errorf("%s: 6d-old artifact (%v, ok=%v) displaced human parent (%d): %+v", label, artIdx, okArt, parentIdx, pos)
		}
		if orphIdx, okOrph := pos["orphan-agent"]; !okOrph || orphIdx < parentIdx {
			t.Errorf("%s: orphan agent (%v, ok=%v) displaced human parent (%d): %+v", label, orphIdx, okOrph, parentIdx, pos)
		}
	}
	assertHumanFirstOrder("TUI", tuiHits)

	// Verify recall parity on the same store.
	_, _, recallHits, _, err := recallRankWithLiveForClient(dir, opts.Query, search.Options{Query: opts.Query, Now: now, All: true}, nil, true, "")
	if err != nil {
		t.Fatalf("recallRankWithLiveForClient: %v", err)
	}
	assertHumanFirstOrder("recall", recallHits)

	// Verify TUI TierRelevance wires ViewAsOf supersession + LiftNotesAboveTheirSource + artifact-* demotion.
	relHits := tuiFinalizeBestHits(dir, search.Options{Query: "what port does postgres listen on", Now: now}, []search.Hit{
		{
			Session:  model.Session{ID: "artifact-old-plan", Harness: "antigravity", Project: "app", Kind: "artifact", Updated: oldTime},
			Snippets: []string{"postgres listens on port 5432 for the staging database cluster"},
			Score:    12.0,
		},
		{
			Session:  model.Session{ID: "old-human", Harness: "claude", Project: "app", Title: "old postgres port", Updated: now.Add(-5 * time.Hour)},
			Snippets: []string{"postgres listens on port 5432 for the staging database cluster"},
			Score:    9.0,
		},
		{
			Session:  model.Session{ID: "new-human", Harness: "claude", Project: "app", Title: "new postgres port", Updated: now.Add(-10 * time.Minute)},
			Snippets: []string{"postgres listens on port 6433 for the staging database cluster now"},
			Score:    6.0,
		},
		{
			Session:  model.Session{ID: model.PromotedNoteID("claude:new-human"), Harness: model.NotesHarness, Project: "app", Title: "port is 6433 [accepted]", Updated: now.Add(-5 * time.Minute)},
			Snippets: []string{"port is 6433"},
			Score:    3.0,
		},
	})
	if len(relHits) != 4 {
		t.Fatalf("tuiFinalizeBestHits len = %d, want 4", len(relHits))
	}
	if relHits[0].Session.ID != model.PromotedNoteID("claude:new-human") || relHits[1].Session.ID != "new-human" {
		t.Fatalf("tuiFinalizeBestHits top 2 = [%s, %s], want [note, new-human]", relHits[0].Session.ID, relHits[1].Session.ID)
	}
	if relHits[3].Session.ID != "artifact-old-plan" {
		t.Fatalf("tuiFinalizeBestHits last = %s, want artifact-old-plan demoted to bottom", relHits[3].Session.ID)
	}
	if relHits[2].Session.ID != "old-human" || relHits[2].SupersededBy != "new-human" {
		t.Fatalf("tuiFinalizeBestHits rank 2 = %+v, want old-human superseded by new-human", relHits[2])
	}
}

func TestParentLookupEnforcesFiltersAndSymlinkIgnore(t *testing.T) {
	hermeticEnv(t)

	now := time.Now().UTC().Truncate(time.Second)
	agyRoot := os.Getenv("DEJA_ANTIGRAVITY_ROOT")

	// Create a parent transcript inside a directory pointed to by a symlink, and
	// ignore the canonical target via policy.ignore so symlink-aware IgnoredCached
	// must block parent resurrection.
	realDir := filepath.Join(t.TempDir(), "secret-real")
	if err := os.MkdirAll(filepath.Join(realDir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	parentID := "parent-symlink-ignored"
	linkParent := filepath.Join(agyRoot, "brain", parentID)
	if err := os.MkdirAll(linkParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(linkParent, ".system_generated")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	parentTranscript := filepath.Join(linkParent, ".system_generated", "logs", "transcript.jsonl")
	if err := os.WriteFile(parentTranscript, []byte(
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"`+now.Add(-48*time.Hour).Format(time.RFC3339)+`","content":"secret parent prompt"}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	// Normal visible parent for filter checks.
	visParentID := "parent-visible"
	visTranscript := filepath.Join(agyRoot, "brain", visParentID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(visTranscript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(visTranscript, []byte(
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"`+now.Add(-48*time.Hour).Format(time.RFC3339)+`","content":"visible parent prompt"}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := os.Getenv("DEJA_INDEX_DIR")
	if err := index.Ensure(dir, "", false, nil); err != nil {
		t.Fatal(err)
	}

	// Write policy ignoring realDir (canonical target behind the symlink).
	polFile := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(polFile, []byte(`{"ignore":["`+filepath.ToSlash(realDir)+`"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polFile)

	// 1. Symlink-ignored parent must be rejected.
	lookup := tuiParentLookup(dir, search.Options{Now: now})
	if _, ok := lookup("antigravity", parentID); ok {
		t.Fatalf("symlink-ignored parent %q was resurrected", parentID)
	}

	// 2. Case-insensitive Harness filter allows ANTIGRAVITY and rejects claude.
	lookupUpper := tuiParentLookup(dir, search.Options{Harness: "ANTIGRAVITY", Now: now})
	if _, ok := lookupUpper("antigravity", visParentID); !ok {
		t.Fatalf("case-insensitive Harness=ANTIGRAVITY rejected antigravity parent")
	}
	lookupOther := tuiParentLookup(dir, search.Options{Harness: "claude", Now: now})
	if _, ok := lookupOther("antigravity", visParentID); ok {
		t.Fatalf("Harness=claude allowed antigravity parent")
	}

	// 3. ExcludeSessions blocks parent resurrection.
	lookupExcl := tuiParentLookup(dir, search.Options{ExcludeSessions: map[string]bool{visParentID: true}, Now: now})
	if _, ok := lookupExcl("antigravity", visParentID); ok {
		t.Fatalf("ExcludeSessions allowed excluded parent %q", visParentID)
	}

	// 4. Since window blocks out-of-window parent (48h old vs 24h window).
	lookupSince := tuiParentLookup(dir, search.Options{Since: 24 * time.Hour, Now: now})
	if _, ok := lookupSince("antigravity", visParentID); ok {
		t.Fatalf("Since=24h allowed 48h-old parent %q", visParentID)
	}

	// 5. From filter blocks mismatched origin and allows "local" for empty From.
	lookupRemote := tuiParentLookup(dir, search.Options{From: "mini", Now: now})
	if _, ok := lookupRemote("antigravity", visParentID); ok {
		t.Fatalf("From=mini allowed local parent %q", visParentID)
	}
	lookupLocal := tuiParentLookup(dir, search.Options{From: "local", Now: now})
	if _, ok := lookupLocal("antigravity", visParentID); !ok {
		t.Fatalf("From=local rejected local parent %q", visParentID)
	}
}
