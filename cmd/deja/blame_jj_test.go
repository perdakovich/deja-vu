package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func requireJJ(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("jj"); err != nil {
		t.Skip("jj not available")
	}
}

func runJJTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"--no-pager", "--color=never"}, args...)
	cmd := exec.CommandContext(t.Context(), "jj", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"JJ_EDITOR=true",
		"GIT_TERMINAL_PROMPT=0",
		"JJ_USER=Test Author",
		"JJ_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("jj %v in %s: %v\n%s", args, dir, err, out)
	}
	return string(out)
}

func runGitTest(t *testing.T, dir string, extraEnv []string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test Author",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test Author",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return string(out)
}

func jjCurrentOpID(t *testing.T, dir string) string {
	t.Helper()
	out, err := jjRun(dir, "op", "log", "-n", "1", "--no-graph", "-T", "id")
	if err != nil {
		t.Fatalf("jj op log: %v", err)
	}
	return strings.TrimSpace(out)
}

func TestFindJJRootColocatedPureAndWorktree(t *testing.T) {
	base := t.TempDir()

	// Colocated (.jj dir + .git dir)
	colo := filepath.Join(base, "colo")
	sub := filepath.Join(colo, "a", "b")
	for _, d := range []string{filepath.Join(colo, ".jj"), filepath.Join(colo, ".git"), sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if root, hasGit := findJJRoot(sub); root != colo || !hasGit {
		t.Errorf("colocated: got (%q, %v), want (%q, true)", root, hasGit, colo)
	}

	// Colocated with git worktree (.jj dir + .git file)
	wt := filepath.Join(base, "wt")
	if err := os.MkdirAll(filepath.Join(wt, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: ../main/.git/worktrees/wt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if root, hasGit := findJJRoot(wt); root != wt || !hasGit {
		t.Errorf("gitfile colocated: got (%q, %v), want (%q, true)", root, hasGit, wt)
	}

	// Pure .jj repo (no .git)
	pure := filepath.Join(base, "pure")
	pureSub := filepath.Join(pure, "pkg", "core")
	for _, d := range []string{filepath.Join(pure, ".jj"), pureSub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if root, hasGit := findJJRoot(pureSub); root != pure || hasGit {
		t.Errorf("pure jj: got (%q, %v), want (%q, false)", root, hasGit, pure)
	}

	// Plain git repo (no .jj)
	plain := filepath.Join(base, "plain")
	if err := os.MkdirAll(filepath.Join(plain, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if root, hasGit := findJJRoot(plain); root != "" || hasGit {
		t.Errorf("plain git: got (%q, %v), want (\"\", false)", root, hasGit)
	}
}

func TestJJColocatedBlameEnrichesChangeIDAndNeverMutatesOpStore(t *testing.T) {
	requireJJ(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	runJJTest(t, repo, "git", "init", "--colocate")

	file := filepath.Join(repo, "pool.go")
	if err := os.WriteFile(file, []byte("package pool\n\nvar maxConns = defaultPoolSizeOldValue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runJJTest(t, repo, "describe", "-m", "initial pool setup")
	runJJTest(t, repo, "new", "-m", "tune pool cap")
	if err := os.WriteFile(file, []byte("package pool\n\nvar maxConns = tunedPoolSizeNewValue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runJJTest(t, repo, "new", "-m", "empty tip")

	wantCID := strings.TrimSpace(runJJTest(t, repo, "--ignore-working-copy", "log", "--no-graph", "-r", "@-", "-T", "change_id.short(12)"))
	if !isJJChangeID(wantCID) {
		t.Fatalf("unexpected change_id from jj: %q", wantCID)
	}

	// Capture op_store head BEFORE making a dirty untracked write on disk and
	// running blame helpers. Read-only --ignore-working-copy MUST NOT snapshot
	// the dirty write or advance the operation log.
	opBefore := jjCurrentOpID(t, repo)
	if err := os.WriteFile(filepath.Join(repo, "dirty_untracked.txt"), []byte("must not be snapshotted\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	c, why := gitLineCommit(file, 3)
	if why != "" {
		t.Fatalf("gitLineCommit failed: %s", why)
	}
	if c.SHA == "" {
		t.Fatal("expected git SHA")
	}
	if c.ChangeID != wantCID {
		t.Errorf("ChangeID = %q, want %q", c.ChangeID, wantCID)
	}
	if c.CommitterWhen.IsZero() {
		t.Error("expected non-zero CommitterWhen")
	}

	_ = commitRemovedLines(file, c)
	_ = jjEvologRemovedLines(repo, c)

	opAfter := jjCurrentOpID(t, repo)
	if opAfter != opBefore {
		t.Fatalf("deja blame mutated .jj/op_store! op before=%s after=%s", opBefore, opAfter)
	}

	// Verify prose header includes `(jj <short-change-id>)` AND stays filtered by WithoutOwnReport.
	target := search.BlameTarget{FullPath: file, Base: "pool.go", Line: 3}
	var prose bytes.Buffer
	printLineAuthor(&prose, target, c, lineAuthor{}, false)
	wantTag := shortSHA(c.SHA) + " (jj " + shortSHA(c.ChangeID) + ")"
	if !strings.Contains(prose.String(), wantTag) {
		t.Errorf("prose missing %q:\n%s", wantTag, prose.String())
	}
	if stripped := strings.TrimSpace(search.WithoutOwnReport(prose.String())); stripped != "" {
		t.Errorf("WithoutOwnReport did not filter jj prose answer: %q", stripped)
	}

	// Verify single-line JSON answer includes additive `change_id`.
	var js bytes.Buffer
	if err := writeLineAnswerJSON(&js, buildLineAnswer(target, c, lineAuthor{}, false, "")); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.TrimRight(js.String(), "\n"), "\n"); n != 0 {
		t.Errorf("JSON answer is %d lines, want 1", n+1)
	}
	var got lineAnswerJSON
	if err := json.Unmarshal(js.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Commit == nil || got.Commit.ChangeID != wantCID || got.Commit.SHA != c.SHA {
		t.Errorf("JSON commit = %+v, want SHA=%q ChangeID=%q", got.Commit, c.SHA, wantCID)
	}
}

func TestJJPureRepoAndWorkspaceBlameWithoutGit(t *testing.T) {
	requireJJ(t)
	tmp := hermeticEnv(t)
	repo := filepath.Join(tmp, "pure-jj")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runJJTest(t, repo, "git", "init", "--no-colocate")

	// Confirm truly pure .jj (no .git entry at all).
	if _, err := os.Stat(filepath.Join(repo, ".git")); err == nil {
		t.Fatal("expected pure .jj repo without .git")
	}

	sub := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sub, "worker.go")
	const oldLine = "var workers = initialWorkerCountBeforeTuning"
	const newLine = "var workers = tunedWorkerCountForPureJJRepo"
	if err := os.WriteFile(file, []byte("package pkg\n\n"+oldLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runJJTest(t, repo, "describe", "-m", "initial worker")
	runJJTest(t, repo, "new", "-m", "tune worker count")
	if err := os.WriteFile(file, []byte("package pkg\n\n"+newLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runJJTest(t, repo, "new", "-m", "clean working copy")

	opBefore := jjCurrentOpID(t, repo)
	// Write a dirty edit on disk to ensure pure-jj annotate stays strictly read-only.
	if err := os.WriteFile(filepath.Join(repo, "untracked.go"), []byte("package pkg\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	c, why := gitLineCommit(file, 3)
	if why != "" {
		t.Fatalf("pure jj gitLineCommit failed: %s", why)
	}
	if !isJJChangeID(c.ChangeID) || c.Subject != "tune worker count" {
		t.Fatalf("pure jj commit = %+v", c)
	}

	// Range blame in pure .jj repo resolves cleanly via single annotate pass.
	targetRange := search.BlameTarget{FullPath: file, Base: "worker.go", Line: 1, EndLine: 3}
	rc, rwhy := gitTargetCommit(targetRange)
	if rwhy != "" || rc.ChangeID != c.ChangeID {
		t.Fatalf("pure jj gitTargetCommit = %+v why=%q, want ChangeID=%q", rc, rwhy, c.ChangeID)
	}

	// Removed lines come from `jj diff --git` even without `.git`.
	removed := commitRemovedLines(file, c)
	if !removed[blameSpanKey(oldLine)] {
		t.Errorf("pure jj commitRemovedLines missed %q: %v", oldLine, removed)
	}

	// Refusal cases in pure .jj repo.
	if _, uwhy := gitLineCommit(filepath.Join(repo, "untracked.go"), 1); !strings.Contains(uwhy, "not tracked") {
		t.Errorf("untracked refusal = %q, want 'not tracked'", uwhy)
	}
	if _, ewhy := gitLineCommit(file, 99); !strings.Contains(ewhy, "the file has 3 lines") {
		t.Errorf("past-EOF refusal = %q, want 'the file has 3 lines'", ewhy)
	}

	// Verify op_store did NOT advance!
	if opAfter := jjCurrentOpID(t, repo); opAfter != opBefore {
		t.Fatalf("pure jj blame mutated .jj/op_store! before=%s after=%s", opBefore, opAfter)
	}

	// Verify `jj workspace add` (separate workspace without .git) resolves identically.
	ws := filepath.Join(tmp, "ws2")
	runJJTest(t, repo, "workspace", "add", ws)
	wsFile := filepath.Join(ws, "pkg", "worker.go")
	wc, wwhy := gitLineCommit(wsFile, 3)
	if wwhy != "" || wc.ChangeID != c.ChangeID {
		t.Fatalf("jj workspace blame = %+v why=%q, want ChangeID=%q", wc, wwhy, c.ChangeID)
	}

	// End-to-end lineAttribution against an indexed Claude session in pure .jj repo.
	store := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-pure")
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	const sid = "bbbb1111-2222-4000-8000-c3d4e5f6a7b8"
	stamp := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	var b strings.Builder
	for _, rec := range []map[string]any{
		{"type": "user", "sessionId": sid, "cwd": repo, "timestamp": stamp,
			"message": map[string]any{"role": "user", "content": "tune worker count in pure jj repo"}},
		{"type": "assistant", "sessionId": sid, "cwd": repo, "timestamp": stamp,
			"message": map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "name": "Edit", "input": map[string]any{
					"file_path":  file,
					"old_string": oldLine,
					"new_string": newLine,
				}},
			}}},
	} {
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(store, sid+".jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	idxDir := index.DefaultDir()
	if err := index.Ensure(idxDir, "", true, nil); err != nil {
		t.Fatal(err)
	}
	target := search.BlameTarget{FullPath: file, Base: "worker.go", Stem: "worker", Line: 3}
	hits, _, _, err := findBlameHits(idxDir, target, search.BlameOptions{All: true}, "search", nil)
	if err != nil {
		t.Fatal(err)
	}
	gotC, author, found, lwhy := lineAttribution(idxDir, target, hits)
	if lwhy != "" || !found || author.Session.ID != sid || gotC.ChangeID != c.ChangeID {
		t.Fatalf("pure jj lineAttribution: found=%v sid=%q cid=%q why=%q", found, author.Session.ID, gotC.ChangeID, lwhy)
	}
}

func TestJJSquashIntoOlderParentSurvivesTimestampAndEvolog(t *testing.T) {
	requireJJ(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	tmp := hermeticEnv(t)
	repo := filepath.Join(tmp, "squash-repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runJJTest(t, repo, "git", "init", "--colocate")

	file := filepath.Join(repo, "retry.go")
	const (
		v1 = "var retryBackoff = initialBackoffDurationBeforeRefactor"
		v2 = "var retryBackoff = intermediateBackoffFromFirstSession"
		v3 = "var retryBackoff = finalSquashedBackoffFromSecondSession"
	)

	// Step 1: Create parent commit and backdate its author-time to 2026-01-01.
	if err := os.WriteFile(file, []byte("package retry\n\n"+v1+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runJJTest(t, repo, "describe", "-m", "old parent commit")
	runJJTest(t, repo, "new", "-m", "working")
	oldDate := "2026-01-01T10:00:00Z"
	runGitTest(t, repo, []string{
		"GIT_AUTHOR_DATE=" + oldDate,
		"GIT_COMMITTER_DATE=" + oldDate,
	}, "commit", "--amend", "--no-edit", "--date="+oldDate)
	runJJTest(t, repo, "status")

	// Step 2: Write v2 into child, squash into old parent (so parent now holds v2),
	// then write v3 into a new child and squash into the SAME parent!
	// Now `git show` only shows `-v1 / +v3` (v2 vanished from git show!),
	// AND parent's author-time is still 2026-01-01 while committer-time is NOW.
	if err := os.WriteFile(file, []byte("package retry\n\n"+v2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runJJTest(t, repo, "squash", "-m", "parent with v2")
	if err := os.WriteFile(file, []byte("package retry\n\n"+v3+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runJJTest(t, repo, "squash", "-m", "parent with v3")

	c, why := gitLineCommit(file, 3)
	if why != "" {
		t.Fatalf("gitLineCommit after squash: %s", why)
	}
	if c.ChangeID == "" {
		t.Fatal("expected jj ChangeID on squashed commit")
	}
	// Verify author-time stayed old (2026-01-01) while committer-time advanced to now.
	if c.When.Year() != 2026 || c.When.Month() != time.January {
		t.Fatalf("expected backdated author-time in Jan 2026, got %v", c.When)
	}
	if !c.CommitterWhen.After(c.When.Add(24 * time.Hour)) {
		t.Fatalf("expected CommitterWhen (%v) >> author When (%v)", c.CommitterWhen, c.When)
	}

	// Verify `gitRemovedLines` does NOT contain intermediate v2, while `jjEvologRemovedLines` DOES!
	gitRm := gitRemovedLines(file, c.SHA)
	if gitRm[blameSpanKey(v2)] {
		t.Fatalf("unexpected v2 in final git diff: %v", gitRm)
	}
	evoRm := jjEvologRemovedLines(repo, c)
	if !evoRm[blameSpanKey(v2)] {
		t.Fatalf("jjEvologRemovedLines missed intermediate squashed hunk %q; got %v", v2, evoRm)
	}
	// Verify JJ-COMMIT-DESCRIPTION lines are never leaked into evoRm.
	for k := range evoRm {
		if strings.Contains(k, "parent with v2") || strings.Contains(k, "old parent commit") {
			t.Errorf("JJ-COMMIT-DESCRIPTION leaked into evolog removed set: %q", k)
		}
	}

	// Session S2 edited v2 -> v3 AFTER parent's 2026-01-01 author-time, BEFORE squash committer-time.
	// It ONLY holds RoleEdit (no RoleWrote), so ONLY CommitterWhen + evolog can attribute it!
	editAt := c.CommitterWhen.Add(-2 * time.Minute)
	laterAt := c.CommitterWhen.Add(time.Hour)
	s2 := model.Session{
		Harness: "claude", ID: "sess-s2", Project: repo,
		Messages: []model.Message{
			{Role: "user", Text: "finalize backoff after benchmark", Time: editAt.Add(-time.Second)},
			{Role: sources.RoleEdit, Text: file + "\n" + v2, Time: editAt},
		},
	}
	tooLate := model.Session{
		Harness: "claude", ID: "sess-after", Project: repo,
		Messages: []model.Message{
			{Role: sources.RoleEdit, Text: file + "\n" + v2, Time: laterAt},
		},
	}
	c.EvoRemoved = evoRm
	target := search.BlameTarget{FullPath: file, Base: "retry.go", Line: 3}
	got, ok := attributeLine([]model.Session{tooLate, s2}, target, c, gitRm)
	if !ok || got.Session.ID != "sess-s2" {
		t.Fatalf("squashed attribution = (%q, %v), want sess-s2", got.Session.ID, ok)
	}
}

func TestAttributeLineChangeIDTieBreakerAndFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "short.go")
	// Short line (< 24 runes): written-line hashing intentionally ignores it.
	if err := os.WriteFile(path, []byte("package p\n\treturn ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := search.BlameTarget{FullPath: path, Base: "short.go", Line: 2}
	commitTime := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	commit := lineCommit{
		SHA:           "abcdef1234567890",
		ChangeID:      "momutlspksqs",
		Subject:       "jj rewrite change",
		When:          commitTime.Add(-2 * time.Hour),
		CommitterWhen: commitTime,
	}

	// 1. Tie-breaker: two unrelated sessions replaced the exact same line at the
	// exact same instant; the one that uttered the 8-char Change-ID prefix wins
	// regardless of slice order.
	longReplaced := "var oldThreshold = computeRetryBudgetThreshold()"
	at := commitTime.Add(-10 * time.Minute)
	plain := model.Session{
		Harness: "claude", ID: "plain",
		Messages: []model.Message{
			{Role: "user", Text: "try adjusting threshold in first attempt", Time: at.Add(-time.Second)},
			{Role: sources.RoleEdit, Text: path + "\n" + longReplaced, Time: at},
		},
	}
	withCID := model.Session{
		Harness: "claude", ID: "with-cid",
		Messages: []model.Message{
			{Role: "user", Text: "apply final threshold rewrite with jj", Time: at.Add(-time.Second)},
			{Role: sources.RoleEdit, Text: path + "\n" + longReplaced, Time: at},
			{Role: sources.RoleCommand, Text: "$ jj describe -r momutlsp -m 'jj rewrite change'", Time: at.Add(time.Second)},
		},
	}
	rm := map[string]bool{blameSpanKey(longReplaced): true}
	for _, order := range [][]model.Session{{plain, withCID}, {withCID, plain}} {
		got, ok := attributeLine(order, target, commit, rm)
		if !ok || got.Session.ID != "with-cid" {
			t.Errorf("tie-breaker order [%s,%s]: got (%q, %v), want with-cid", order[0].ID, order[1].ID, got.Session.ID, ok)
		}
	}

	// 2. Fallback: removed is empty and line is too short for written-line match;
	// session that touched target before cutoff AND recorded Change-ID wins.
	// Negative controls:
	//   - untouched: mentions Change-ID without touching target
	//   - selfReport: only mentions Change-ID inside deja's own blame report
	//   - afterCommit: touched target 1 hour after committer-time
	untouched := model.Session{
		Harness: "claude", ID: "untouched",
		Messages: []model.Message{
			{Role: sources.RoleCommand, Text: "$ jj log -r momutlsp", Time: at},
		},
	}
	selfReport := model.Session{
		Harness: "claude", ID: "self-report",
		Messages: []model.Message{
			{Role: sources.RoleFiles, Text: path, Time: at},
			{Role: sources.RoleToolOutput, Text: "short.go:2 last changed in abcdef12 (jj momutlsp) · 2026-10-18 · jj rewrite change\n", Time: at},
		},
	}
	afterCommit := model.Session{
		Harness: "claude", ID: "after-commit",
		Messages: []model.Message{
			{Role: sources.RoleEdit, Text: path + "\nsomething else", Time: commitTime.Add(time.Hour)},
			{Role: "assistant", Text: "checked momutlspksqs later", Time: commitTime.Add(time.Hour)},
		},
	}
	fallbackSess := model.Session{
		Harness: "claude", ID: "fallback-cid",
		Messages: []model.Message{
			{Role: "user", Text: "update short.go in momutlsp", Time: at.Add(-time.Second)},
			{Role: sources.RoleEdit, Text: path + "\nreturn err", Time: at},
			{Role: sources.RoleToolOutput, Text: "Working copy (@) now at: momutlsp abcdef12 jj rewrite change", Time: at.Add(time.Second)},
		},
	}

	// Only negative controls -> must NOT attribute!
	if got, ok := attributeLine([]model.Session{untouched, selfReport, afterCommit}, target, commit, nil); ok {
		t.Fatalf("negative controls falsely attributed to %q", got.Session.ID)
	}

	// With fallbackSess present -> attributes via Change-ID fallback!
	got, ok := attributeLine([]model.Session{untouched, selfReport, afterCommit, fallbackSess}, target, commit, nil)
	if !ok || got.Session.ID != "fallback-cid" || !got.ChangeIDMatch {
		t.Fatalf("fallback attribution = (%+v, %v), want fallback-cid with ChangeIDMatch=true", got, ok)
	}

	// Verify JSON & prose renderings for Change-ID rule.
	ans := buildLineAnswer(target, commit, got, true, "")
	if ans.Rule != lineRuleChangeID {
		t.Errorf("JSON rule = %q, want %q", ans.Rule, lineRuleChangeID)
	}
	var prose bytes.Buffer
	printLineAuthor(&prose, target, commit, got, true)
	if !strings.Contains(prose.String(), "jj change-id: momutlspksqs") {
		t.Errorf("prose missing jj change-id label:\n%s", prose.String())
	}
}

func TestJJGracefulFallbackWhenJJMissingFromPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink PATH isolation test is unix-specific")
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	repo := t.TempDir()
	// Create a real git commit and a fake .jj directory to simulate a colocated
	// repo on a machine without `jj` installed.
	if err := os.MkdirAll(filepath.Join(repo, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "app.go")
	if err := os.WriteFile(file, []byte("package app\n\nvar n = 42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, repo, nil, "init", "-q")
	runGitTest(t, repo, nil, "add", "app.go")
	runGitTest(t, repo, nil, "commit", "-qm", "initial")

	// Restrict PATH to a temp bin dir holding ONLY git (no jj binary).
	binDir := t.TempDir()
	if err := os.Symlink(gitBin, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	c, why := gitLineCommit(file, 3)
	if why != "" || c.SHA == "" {
		t.Fatalf("expected silent fallback to git without jj, got c=%+v why=%q", c, why)
	}
	if c.ChangeID != "" {
		t.Errorf("expected empty ChangeID when jj is missing, got %q", c.ChangeID)
	}
}

func TestPrintLineAuthorAndJSONPureJJWithoutSHA(t *testing.T) {
	target := search.BlameTarget{Base: "pool.go", Line: 7, FullPath: "/w/pool.go"}
	c := lineCommit{
		ChangeID: "qpvuntsmwlqt",
		Subject:  "pure jj change without sha",
		Author:   "alice",
		When:     time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC),
	}
	var prose bytes.Buffer
	printLineAuthor(&prose, target, c, lineAuthor{}, false)
	if !strings.Contains(prose.String(), "last changed in jj qpvuntsm") {
		t.Errorf("prose = %q, want 'last changed in jj qpvuntsm'", prose.String())
	}
	var js bytes.Buffer
	if err := writeLineAnswerJSON(&js, buildLineAnswer(target, c, lineAuthor{}, false, "")); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(js.String(), `"sha":""`) {
		t.Errorf("empty sha leaked into JSON: %s", js.String())
	}
	if !strings.Contains(js.String(), `"change_id":"qpvuntsmwlqt"`) {
		t.Errorf("change_id missing from JSON: %s", js.String())
	}
}
