package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/gitread"
	"github.com/vshulcz/deja-vu/internal/harnesscolor"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/proc"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/termwidth"
)

// `deja blame <path>:<line>` answers why a line is the way it is.
//
// git says who changed it and when; the session that changed it says what was
// tried first and why the shape was unavoidable. The hard part is not the
// plumbing, it is attribution: a session whose span merely contains the commit
// time and that touched the same file is the wrong session more often than
// anyone would accept. Measured over 494 commits and 4 dependency bumps from a
// month of this repository (#1181):
//
//	rule                                   one session  several  none  bumps wrongly attributed
//	time and file overlap                       378         7     109         2 of 4
//	the session replaced the text the commit deleted 116     0     378         0 of 4
//	the session names the number it closes      355         0     139         2 of 4
//
// So this takes the middle rule and nothing else: the session has to have
// replaced the same text the commit shows as deleted. An edit record holds
// what an edit replaced, so a match means that session performed this very
// change — which makes it the author of the line being read, and the text it
// replaced is what stood there before. It answers for about a quarter
// of commits and says nothing for the rest, which is the trade the issue asks
// for — a rationale invented for a line nobody reasoned about is worse than no
// rationale. The number-closed signal is out for a reason that only shows up in
// the control: the maintainer's own session names the PR number while merging
// it, and that session edited the files too.
type lineCommit struct {
	SHA           string
	ChangeID      string
	Subject       string
	When          time.Time
	CommitterWhen time.Time
	Author        string
	EvoRemoved    map[string]bool
}

func (c lineCommit) hasIdentity() bool {
	return c.SHA != "" || c.ChangeID != ""
}

// latestWhen returns the later of author-time and committer-time so edits made
// before a `jj squash` / `jj rebase` / `jj absorb` into an older parent commit
// are not falsely rejected by the parent's older author-time.
func (c lineCommit) latestWhen() time.Time {
	if c.CommitterWhen.After(c.When) {
		return c.CommitterWhen
	}
	return c.When
}

func (c lineCommit) displayWhen() time.Time {
	if !c.When.IsZero() {
		return c.When
	}
	return c.CommitterWhen
}

const (
	blameGitTimeout = 5 * time.Second
	blameJJTimeout  = 2 * time.Second

	jjLogEnrichTemplate = `change_id.short(12) ++ "\t" ++ committer.timestamp().utc().format("%Y-%m-%dT%H:%M:%S%.fZ") ++ "\n"`
	jjAnnotateTemplate  = `line_number ++ "\t" ++ commit.commit_id() ++ "\t" ++ commit.change_id().short(12) ++ "\t" ++ commit.author().name() ++ "\t" ++ commit.author().timestamp().utc().format("%Y-%m-%dT%H:%M:%S%.fZ") ++ "\t" ++ commit.committer().timestamp().utc().format("%Y-%m-%dT%H:%M:%S%.fZ") ++ "\t" ++ commit.description().first_line() ++ "\n"`
)

func parseJJTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil && !t.IsZero() {
		return t, true
	}
	if sec, err := strconv.ParseInt(s, 10, 64); err == nil && sec > 0 {
		return time.Unix(sec, 0), true
	}
	return time.Time{}, false
}

// findJJRoot walks upward from dir looking for a `.jj` directory and reports
// whether a sibling `.git` entry (directory or worktree gitfile) is also present.
func findJJRoot(dir string) (jjRoot string, hasGit bool) {
	if dir == "" {
		return "", false
	}
	cur := filepath.Clean(dir)
	for {
		if fi, err := os.Stat(filepath.Join(cur, ".jj")); err == nil && fi.IsDir() {
			_, gitErr := os.Stat(filepath.Join(cur, ".git"))
			return cur, gitErr == nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

// isJJChangeID reports whether s is a valid Jujutsu reverse-hex Change-ID token
// (8..32 lowercase ASCII letters in 'k'..'z').
func isJJChangeID(s string) bool {
	if len(s) < 8 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'k' || s[i] > 'z' {
			return false
		}
	}
	return true
}

// jjRun executes a strictly read-only Jujutsu command in repoDir.
// Every invocation passes --ignore-working-copy --no-pager --color=never with a
// bounded timeout and non-interactive environment so `deja blame` never
// snapshots the working copy, mutates `.jj/op_store`, or contends on locks.
func jjRun(repoDir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), blameJJTimeout)
	defer cancel()
	fullArgs := make([]string, 0, len(args)+3)
	fullArgs = append(fullArgs, "--ignore-working-copy", "--no-pager", "--color=never")
	fullArgs = append(fullArgs, args...)
	cmd := proc.CommandContext(ctx, "jj", fullArgs...)
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(),
		"JJ_EDITOR=true",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_LAZY_FETCH=1",
	)
	out, err := cmd.Output()
	return string(out), err
}

func jjRelPath(jjRoot, path string) (string, bool) {
	absRoot, err1 := filepath.Abs(jjRoot)
	absPath, err2 := filepath.Abs(path)
	if err1 == nil && err2 == nil {
		if rel, err := filepath.Rel(absRoot, absPath); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel), true
		}
	}
	evalRoot, err1 := filepath.EvalSymlinks(jjRoot)
	evalPath, err2 := filepath.EvalSymlinks(path)
	if err1 == nil && err2 == nil {
		if rel, err := filepath.Rel(evalRoot, evalPath); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel), true
		}
	}
	return "", false
}

// enrichCommitWithJJ attaches the immutable Jujutsu Change-ID and committer
// timestamp to a commit resolved via git in a colocated repo. Fails silently if
// jj is missing or cannot answer.
func enrichCommitWithJJ(jjRoot string, c *lineCommit) {
	if jjRoot == "" || c == nil || c.SHA == "" {
		return
	}
	if _, err := proc.LookPath("jj"); err != nil {
		return
	}
	out, err := jjRun(jjRoot, "log", "--no-graph", "-r", c.SHA, "-T", jjLogEnrichTemplate)
	if err != nil {
		return
	}
	for ln := range strings.SplitSeq(out, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		parts := strings.Split(ln, "\t")
		cid := strings.ToLower(strings.TrimSpace(parts[0]))
		if isJJChangeID(cid) {
			c.ChangeID = cid
		}
		if len(parts) >= 2 {
			if ts, ok := parseJJTimestamp(parts[1]); ok && ts.After(c.CommitterWhen) {
				c.CommitterWhen = ts
			}
		}
		return
	}
}

func jjAnnotateFile(jjRoot, path string) (map[int]lineCommit, string) {
	if _, err := proc.LookPath("jj"); err != nil {
		return nil, "jj is not installed, so nothing can say which commit wrote this line"
	}
	rel, ok := jjRelPath(jjRoot, path)
	if !ok {
		return nil, "this file is not in a repository"
	}
	out, err := jjRun(jjRoot, "file", "annotate", "-T", jjAnnotateTemplate, "--", rel)
	if err != nil || strings.TrimSpace(out) == "" {
		if err != nil && strings.Contains(strings.ToLower(gitStderrLine(err)), "no such path") {
			return nil, "this file is not tracked, so no commit wrote the line"
		}
		return nil, "jj could not say which commit wrote this line"
	}
	byLine := make(map[int]lineCommit)
	for ln := range strings.SplitSeq(out, "\n") {
		if ln == "" {
			continue
		}
		parts := strings.SplitN(ln, "\t", 7)
		if len(parts) < 6 {
			continue
		}
		lineNum, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil || lineNum <= 0 {
			continue
		}
		sha := strings.TrimSpace(parts[1])
		if strings.HasPrefix(sha, "0000000") {
			sha = ""
		}
		cid := strings.ToLower(strings.TrimSpace(parts[2]))
		if !isJJChangeID(cid) {
			cid = ""
		}
		c := lineCommit{
			SHA:      sha,
			ChangeID: cid,
			Author:   parts[3],
		}
		if ts, ok := parseJJTimestamp(parts[4]); ok {
			c.When = ts
		}
		if ts, ok := parseJJTimestamp(parts[5]); ok {
			c.CommitterWhen = ts
		}
		if len(parts) >= 7 {
			c.Subject = parts[6]
		}
		if c.hasIdentity() {
			byLine[lineNum] = c
		}
	}
	if len(byLine) == 0 {
		return nil, "jj named no commit for this line"
	}
	return byLine, ""
}

func jjLineCommit(jjRoot, path string, line int) (lineCommit, string) {
	if n, err := countLines(path); err == nil && line > n {
		return lineCommit{}, fmt.Sprintf("the file has %d line%s", n, pluralS(n))
	}
	byLine, why := jjAnnotateFile(jjRoot, path)
	if why != "" {
		return lineCommit{}, why
	}
	c, ok := byLine[line]
	if !ok || !c.hasIdentity() {
		return lineCommit{}, "this line is not committed yet"
	}
	return c, ""
}

// gitLineCommit asks git (or Jujutsu when in a pure `.jj` repo / workspace,
// enriching colocated repos with the immutable Jujutsu Change-ID) which commit
// last wrote a line. The second return is why it could not, in the reader's
// words: a line asked about and then not mentioned at all leaves them unable to
// tell "this line has no history" from "your `:120` was ignored" (#3726).
func gitLineCommit(path string, line int) (lineCommit, string) {
	if fi, err := os.Stat(path); err != nil {
		return lineCommit{}, "there is no such file here"
	} else if fi.IsDir() {
		return lineCommit{}, "that is a directory, not a file"
	}
	jjRoot, hasGit := findJJRoot(filepath.Dir(path))
	if jjRoot != "" && !hasGit {
		return jjLineCommit(jjRoot, path, line)
	}
	c, why := gitLineCommitRaw(path, line)
	if why == "" {
		if jjRoot != "" {
			enrichCommitWithJJ(jjRoot, &c)
		}
		return c, ""
	}
	if jjRoot != "" && canFallbackToJJ(why) {
		if jc, jwhy := jjLineCommit(jjRoot, path, line); jwhy == "" {
			return jc, ""
		}
	}
	return lineCommit{}, why
}

func canFallbackToJJ(why string) bool {
	return !strings.HasPrefix(why, "the file has ") &&
		why != "this line is not committed yet" &&
		why != "this file is not tracked, so no commit wrote the line"
}

func gitLineCommitRaw(path string, line int) (lineCommit, string) {
	if _, err := proc.LookPath("git"); err != nil {
		return lineCommit{}, "git is not installed, so nothing can say which commit wrote this line"
	}
	dir := filepath.Dir(path)
	out, err := gitRun(dir, "blame", "-L", fmt.Sprintf("%d,%d", line, line), "--porcelain", "--", path)
	if err != nil || strings.TrimSpace(out) == "" {
		return lineCommit{}, lineBlameRefusal(dir, path, line)
	}
	var c lineCommit
	for i, ln := range strings.Split(out, "\n") {
		switch {
		case i == 0:
			head, _, _ := strings.Cut(ln, " ")
			if len(head) < 7 || strings.HasPrefix(head, "0000000") {
				// An uncommitted line has the null sha: there is no commit to
				// attribute, and the reader is looking at their own edit.
				return lineCommit{}, "this line is not committed yet"
			}
			c.SHA = head
		case strings.HasPrefix(ln, "summary "):
			c.Subject = strings.TrimPrefix(ln, "summary ")
		case strings.HasPrefix(ln, "author "):
			c.Author = strings.TrimPrefix(ln, "author ")
		case strings.HasPrefix(ln, "author-time "):
			if sec, err := strconv.ParseInt(strings.TrimPrefix(ln, "author-time "), 10, 64); err == nil {
				c.When = time.Unix(sec, 0)
			}
		case strings.HasPrefix(ln, "committer-time "):
			if sec, err := strconv.ParseInt(strings.TrimPrefix(ln, "committer-time "), 10, 64); err == nil {
				c.CommitterWhen = time.Unix(sec, 0)
			}
		}
	}
	if c.SHA == "" {
		return lineCommit{}, "git named no commit for this line"
	}
	return c, ""
}

func gitTargetCommit(target search.BlameTarget) (lineCommit, string) {
	if target.EndLine <= target.Line {
		return gitLineCommit(target.FullPath, target.Line)
	}
	if fi, err := os.Stat(target.FullPath); err != nil {
		return lineCommit{}, "there is no such file here"
	} else if fi.IsDir() {
		return lineCommit{}, "that is a directory, not a file"
	}
	jjRoot, hasGit := findJJRoot(filepath.Dir(target.FullPath))
	endLine := min(target.EndLine, target.Line+50)
	if jjRoot != "" && !hasGit {
		return jjTargetCommit(jjRoot, target.FullPath, target.Line, endLine)
	}
	var best lineCommit
	var firstWhy string
	dir := filepath.Dir(target.FullPath)
	for ln := target.Line; ln <= endLine; ln++ {
		c, why := gitLineCommitRaw(target.FullPath, ln)
		if why != "" {
			if firstWhy == "" {
				firstWhy = why
			}
			continue
		}
		if !best.hasIdentity() || c.latestWhen().After(best.latestWhen()) ||
			(c.latestWhen().Equal(best.latestWhen()) && c.SHA != best.SHA && gitIsDescendant(dir, c.SHA, best.SHA)) {
			best = c
		}
	}
	if best.hasIdentity() {
		if jjRoot != "" {
			enrichCommitWithJJ(jjRoot, &best)
		}
		return best, ""
	}
	if jjRoot != "" && canFallbackToJJ(firstWhy) {
		if jc, jwhy := jjTargetCommit(jjRoot, target.FullPath, target.Line, endLine); jwhy == "" {
			return jc, ""
		}
	}
	return lineCommit{}, firstWhy
}

func gitIsDescendant(dir, candSHA, ancSHA string) bool {
	if candSHA == "" || ancSHA == "" || candSHA == ancSHA {
		return false
	}
	_, err := gitRun(dir, "merge-base", "--is-ancestor", ancSHA, candSHA)
	return err == nil
}

func jjTargetCommit(jjRoot, path string, startLine, endLine int) (lineCommit, string) {
	if n, err := countLines(path); err == nil && startLine > n {
		return lineCommit{}, fmt.Sprintf("the file has %d line%s", n, pluralS(n))
	}
	byLine, why := jjAnnotateFile(jjRoot, path)
	if why != "" {
		return lineCommit{}, why
	}
	var best lineCommit
	var tied []lineCommit
	seenTie := make(map[string]bool)
	commitKey := func(c lineCommit) string {
		if c.SHA != "" {
			return c.SHA
		}
		return c.ChangeID
	}
	for ln := startLine; ln <= endLine; ln++ {
		c, ok := byLine[ln]
		if !ok || !c.hasIdentity() {
			continue
		}
		if !best.hasIdentity() || c.latestWhen().After(best.latestWhen()) {
			best = c
			clear(seenTie)
			k := commitKey(c)
			seenTie[k] = true
			tied = append(tied[:0], c)
			continue
		}
		if c.latestWhen().Equal(best.latestWhen()) {
			if k := commitKey(c); !seenTie[k] {
				seenTie[k] = true
				tied = append(tied, c)
			}
		}
	}
	if len(tied) > 1 {
		best = jjPickTopologicalTip(jjRoot, tied, best)
	}
	if best.hasIdentity() {
		return best, ""
	}
	return lineCommit{}, "this line is not committed yet"
}

// jjPickTopologicalTip breaks same-second timestamp ties (common when jj uses a
// Git object backend with 1-second timestamp granularity) by asking `jj log` for
// the newest topological commit among the tied revisions.
func jjPickTopologicalTip(jjRoot string, tied []lineCommit, fallback lineCommit) lineCommit {
	revs := make([]string, 0, len(tied))
	byID := make(map[string]lineCommit, len(tied)*2)
	for _, c := range tied {
		if c.SHA != "" {
			revs = append(revs, c.SHA)
			byID[c.SHA] = c
			if c.ChangeID != "" {
				byID[c.ChangeID] = c
			}
		} else if c.ChangeID != "" {
			revs = append(revs, c.ChangeID)
			byID[c.ChangeID] = c
		}
	}
	if len(revs) < 2 {
		return fallback
	}
	out, err := jjRun(jjRoot, "log", "--no-graph", "-n", "1", "-r", strings.Join(revs, " | "), "-T", `commit_id ++ "\t" ++ change_id.short(12) ++ "\n"`)
	if err != nil {
		return fallback
	}
	for ln := range strings.SplitSeq(out, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		parts := strings.Split(ln, "\t")
		if c, ok := byID[strings.TrimSpace(parts[0])]; ok {
			return c
		}
		if len(parts) >= 2 {
			if c, ok := byID[strings.ToLower(strings.TrimSpace(parts[1]))]; ok {
				return c
			}
		}
		break
	}
	return fallback
}

// lineBlameRefusal turns git's own refusal into the one sentence a reader
// needs. The common one is a line past the end of the file, and the count is
// what makes it actionable.
func lineBlameRefusal(dir, path string, line int) string {
	if n, err := countLines(path); err == nil && line > n {
		return fmt.Sprintf("the file has %d line%s", n, pluralS(n))
	}
	if out, err := gitRun(dir, "rev-parse", "--is-inside-work-tree"); err != nil || strings.TrimSpace(out) != "true" {
		return "this file is not in a repository"
	}
	if out, err := gitRun(dir, "ls-files", "--error-unmatch", "--", path); err != nil || strings.TrimSpace(out) == "" {
		return "this file is not tracked, so no commit wrote the line"
	}
	return "git could not say which commit wrote this line"
}

// countLines is how many lines a file has, for the refusal above.
func countLines(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 64*1024)
	n := 0
	for {
		read, err := f.Read(buf)
		for _, b := range buf[:read] {
			if b == '\n' {
				n++
			}
		}
		if err != nil {
			return n, nil
		}
	}
}

// parseRemovedDiffLines extracts normalised deleted `-` lines from unified/git
// diff output, skipping synthetic Jujutsu `JJ-COMMIT-DESCRIPTION` hunks.
func parseRemovedDiffLines(out string) map[string]bool {
	removed := map[string]bool{}
	skipDesc := false
	for ln := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(ln, "diff --git ") {
			skipDesc = strings.HasPrefix(ln, "diff --git a/JJ-COMMIT-DESCRIPTION ")
			continue
		}
		if skipDesc {
			continue
		}
		if !strings.HasPrefix(ln, "-") || strings.HasPrefix(ln, "---") {
			continue
		}
		if body := blameSpanKey(strings.TrimPrefix(ln, "-")); body != "" {
			removed[body] = true
		}
	}
	return removed
}

// gitRemovedLines is what a commit deleted, normalised the way a recorded edit
// span will be. Short lines are left out: `}` and `return nil` are in every
// diff and match every session.
func gitRemovedLines(path, sha string) map[string]bool {
	if sha == "" {
		return nil
	}
	out, err := gitRun(filepath.Dir(path), "show", "--unified=0", "--format=", sha)
	if err != nil {
		return nil
	}
	return parseRemovedDiffLines(out)
}

func jjDiffRemovedLines(jjRoot string, c lineCommit) map[string]bool {
	if jjRoot == "" {
		return nil
	}
	if _, err := proc.LookPath("jj"); err != nil {
		return nil
	}
	rev := c.SHA
	if rev == "" {
		rev = c.ChangeID
	}
	if rev == "" {
		return nil
	}
	out, err := jjRun(jjRoot, "diff", "--git", "--context=0", "-r", rev)
	if err != nil {
		return nil
	}
	return parseRemovedDiffLines(out)
}

// jjEvologRemovedLines collects deleted lines across a Jujutsu change's
// evolution history so intermediate edits rewritten by `jj squash` / `jj amend`
// still match the session that performed them.
func jjEvologRemovedLines(jjRoot string, c lineCommit) map[string]bool {
	if jjRoot == "" {
		return nil
	}
	if _, err := proc.LookPath("jj"); err != nil {
		return nil
	}
	rev := c.SHA
	if rev == "" {
		rev = c.ChangeID
	}
	if rev == "" {
		return nil
	}
	out, err := jjRun(jjRoot, "evolog", "--no-graph", "-n", "16", "-T", `""`, "-p", "--git", "--context=0", "-r", rev)
	if err != nil {
		return nil
	}
	return parseRemovedDiffLines(out)
}

func commitRemovedLines(path string, c lineCommit) map[string]bool {
	jjRoot, hasGit := findJJRoot(filepath.Dir(path))
	if c.SHA != "" && (jjRoot == "" || hasGit) {
		if rm := gitRemovedLines(path, c.SHA); len(rm) > 0 {
			return rm
		}
	}
	if jjRoot != "" {
		return jjDiffRemovedLines(jjRoot, c)
	}
	return nil
}

// blameSpanKey is the form a diff line and a recorded edit span are compared
// in. The indexer hashes the written side through the same function, because a
// normalisation that differs by one space attributes nothing and reads as a
// ranking problem.
func blameSpanKey(s string) string { return sources.WrittenLineKey(s) }

// gitRun is one git call, bounded. git is optional for deja and a repository
// can be enormous; a caller that cannot answer says nothing.
func gitRun(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), blameGitTimeout)
	defer cancel()
	cmd := gitread.Command(ctx, append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	return string(out), err
}

// lineAuthor is the session that wrote the line, with the line of its own that
// says why.
type lineAuthor struct {
	Session model.Session
	Matched string // the text this session replaced, the line it wrote, or the jj Change-ID
	Asked   string // what the session was asked to do, which is its own title
	// Prompt is the nearest substantive user turn before this edit, with
	// TurnGap recording how long before the edit it arrived.
	Prompt  string
	TurnGap time.Duration
	// Wrote distinguishes the written rule from replaced. Replacing the text a
	// commit deleted proves the session made that very change; having written
	// the line, in this file, before the commit is weaker — a line written in
	// twenty sessions attributes to the last of them rather than to all.
	Wrote bool
	// ChangeIDMatch marks fallback attribution via an exact immutable Jujutsu
	// Change-ID recorded in a session that touched the target file.
	ChangeIDMatch bool
	// Said is what the session said in the turn this edit sits in, which is
	// the closest thing to a reason the transcript holds — see saidBefore.
	Said string
}

// saidBefore is what the session said in the turn the edit sits in: the
// nearest thing it wrote before the record, in its own words.
//
// It is not called the reason, because it is not always one. #3722 measured
// the session's conclusion against the change and found no overlap at all — 0
// of 81 — and concluded no single line lifted out of a session is the why. The
// turn holding the edit is a different question and a better one. Measured
// over 41 attributed lines on this repository, the turn immediately before the
// record was there for 40 of them, and read by eye 16 of 33 distinct turns
// carried an actual reason: a finding, a constraint, a diagnosis. The other
// half say what is about to be done and nothing about why ("now the shared
// writer"). The lexical test #3722 used — the file name, or two content words
// of the commit subject — caught 1 of those 40, so it is the wrong bar: a
// reason written in another language than the commit subject shares no words
// with it (#3723).
//
// So the output says exactly what this is, and the floor below drops the
// shortest half, which is where the pure narration sits.
func saidBefore(s model.Session, at int) string {
	for i := at - 1; i >= 0 && i > at-saidBeforeLookback; i-- {
		m := s.Messages[i]
		if m.Role != "assistant" && m.Role != "developer" {
			continue
		}
		// deja's own output must not come back as the reason for a line: a
		// session that ran deja keeps what it printed, and this reads the
		// messages around an edit rather than the ones blame already filters
		// (#1330, #3723).
		text := strings.Join(strings.Fields(search.WithoutOwnReport(m.Text)), " ")
		r := []rune(text)
		if len(r) < saidBeforeFloor {
			continue
		}
		if len(r) > saidBeforeMax {
			return string(r[:saidBeforeMax]) + "…"
		}
		return text
	}
	return ""
}

const (
	// saidBeforeLookback bounds how far back the turn can be. A record sits
	// among the tool calls of its own turn, and beyond a few dozen messages
	// the text belongs to earlier work.
	saidBeforeLookback = 40
	// saidBeforeFloor is the length below which a turn is a handover line
	// rather than a reason. Of the 16 turns that carried no reason in the
	// measurement above, 9 are shorter than this; of the 16 that carried one,
	// none is.
	saidBeforeFloor = 60
	saidBeforeMax   = 220
)

// saidBeforePrefix labels the line for what it is, in both renderings, and is
// what the own-output recogniser in internal/search keys on.
const saidBeforePrefix = "said just before this edit: "

// attributeLine picks the session that replaced the text the commit deleted —
// the session that made this change, and so wrote the line being read. Failing
// that, the session that wrote this very line into this very file before the
// commit: 71% of commits delete nothing at all, so the replaced side is silent
// about most lines in a repository, and a line a commit added has no replaced
// text for any rule to match (#3773). Nothing when neither has evidence, which
// is the answer for a dependency bump, a merge, and any commit deja never saw.
func attributeLine(sessions []model.Session, target search.BlameTarget, c lineCommit, removed map[string]bool) (lineAuthor, bool) {
	if a, ok := attributeByReplaced(sessions, target, c, removed); ok {
		return a, true
	}
	if len(c.EvoRemoved) > 0 {
		if a, ok := attributeByReplaced(sessions, target, c, c.EvoRemoved); ok {
			return a, true
		}
	}
	if a, ok := attributeByWritten(sessions, target, c); ok {
		return a, true
	}
	if isJJChangeID(strings.ToLower(strings.TrimSpace(c.ChangeID))) {
		if a, ok := attributeByChangeID(sessions, target, c); ok {
			return a, true
		}
	}
	return lineAuthor{}, false
}

// betterOnAttributionTie breaks exact timestamp ties while preserving fork /
// subagent source precedence and using an explicit Jujutsu Change-ID match as
// a deterministic tie-breaker between unrelated candidates.
func betterOnAttributionTie(sessions []model.Session, cand, best model.Session, at time.Time, changeID string) bool {
	if cand.Kind == model.KindFork || best.Kind == model.KindFork || cand.IsSpawned() || best.IsSpawned() || cand.Parent != "" || best.Parent != "" {
		if search.SourceOf(sessions, cand, best, at) {
			return true
		}
		if search.SourceOf(sessions, best, cand, at) {
			return false
		}
	}
	if changeID != "" {
		candHas, _, _ := sessionMentionsChangeID(cand, changeID)
		bestHas, _, _ := sessionMentionsChangeID(best, changeID)
		if candHas != bestHas {
			return candHas
		}
	}
	return search.SourceOf(sessions, cand, best, at)
}

// attributeByWritten is the weaker rule: a session that wrote this line, into
// this file, before the commit that carried it.
func attributeByWritten(sessions []model.Session, target search.BlameTarget, c lineCommit) (lineAuthor, bool) {
	endLine := max(target.Line, target.EndLine)
	for lineNo := target.Line; lineNo <= endLine; lineNo++ {
		if a, ok := attributeSingleLineByWritten(sessions, target, lineNo, c); ok {
			return a, true
		}
	}
	return lineAuthor{}, false
}

func attributeSingleLineByWritten(sessions []model.Session, target search.BlameTarget, lineNo int, c lineCommit) (lineAuthor, bool) {
	line := fileLine(target.FullPath, lineNo)
	want, ok := sources.HashWrittenLine(line)
	if !ok {
		// Too short to be evidence: `}` and `return nil` were written by every
		// session, so a match would say nothing about this one.
		return lineAuthor{}, false
	}
	cutoff := c.latestWhen()
	best := lineAuthor{}
	var bestAt time.Time
	for _, s := range sessions {
		for i, m := range s.Messages {
			if m.Role != sources.RoleWrote {
				continue
			}
			path, has := sources.WroteRecordHas(m.Text, want)
			if !has || !search.RecordNamesFile(path, target) {
				continue
			}
			// A session that wrote it after the commit wrote something else:
			// the same line arrived at again, later.
			if !m.Time.IsZero() && !cutoff.IsZero() && m.Time.After(cutoff) {
				continue
			}
			if best.Matched == "" || m.Time.After(bestAt) || (m.Time.Equal(bestAt) && betterOnAttributionTie(sessions, s, best.Session, m.Time, c.ChangeID)) {
				prompt, turnGap := originUserTurnBefore(s, i, m.Time)
				best = lineAuthor{
					Session: s,
					Matched: blameSpanKey(line),
					Asked:   search.SessionTitle(s),
					Prompt:  prompt,
					TurnGap: turnGap,
					Wrote:   true,
					Said:    saidBefore(s, i),
				}
				bestAt = m.Time
			}
		}
	}
	return best, best.Matched != ""
}

// fileLine reads one line of a file, which is the text git attributed to the
// commit.
func fileLine(path string, n int) string {
	if n <= 0 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	// A generated file can hold a line longer than the scanner's default 64 KB,
	// and stopping there would answer about the wrong line.
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for i := 1; sc.Scan(); i++ {
		if i == n {
			return sc.Text()
		}
	}
	return ""
}

func attributeByReplaced(sessions []model.Session, target search.BlameTarget, c lineCommit, removed map[string]bool) (lineAuthor, bool) {
	if len(removed) == 0 {
		return lineAuthor{}, false
	}
	cutoff := c.latestWhen()
	best := lineAuthor{}
	var bestAt time.Time
	for _, s := range sessions {
		for i, m := range s.Messages {
			if m.Role != sources.RoleEdit {
				continue
			}
			// An edit record is "path\n<the text that was replaced>".
			path, span, ok := strings.Cut(m.Text, "\n")
			if !ok || !search.RecordNamesFile(path, target) {
				continue
			}
			// After the commit it cannot be what the commit removed.
			if !m.Time.IsZero() && !cutoff.IsZero() && m.Time.After(cutoff) {
				continue
			}
			for ln := range strings.SplitSeq(span, "\n") {
				key := blameSpanKey(ln)
				if key == "" || !removed[key] {
					continue
				}
				// Two sessions can have written the same line — on another
				// repository on the same store, 3 of 17 attributed commits had
				// a second candidate. The last one to write it before the
				// commit is the one the commit carried (#3723).
				if best.Matched == "" || m.Time.After(bestAt) || (m.Time.Equal(bestAt) && betterOnAttributionTie(sessions, s, best.Session, m.Time, c.ChangeID)) {
					prompt, turnGap := originUserTurnBefore(s, i, m.Time)
					best = lineAuthor{
						Session: s,
						Matched: key,
						Asked:   search.SessionTitle(s),
						Prompt:  prompt,
						TurnGap: turnGap,
						Said:    saidBefore(s, i),
					}
					bestAt = m.Time
				}
				break
			}
		}
	}
	return best, best.Matched != ""
}

// attributeByChangeID is the Jujutsu-aware fallback when neither replaced lines
// (including evolog) nor written-line hashes matched: a candidate session that
// touched target before the commit cutoff AND explicitly recorded/uttered the
// exact immutable Change-ID (8+ char reverse-hex [k-z] token).
func attributeByChangeID(sessions []model.Session, target search.BlameTarget, c lineCommit) (lineAuthor, bool) {
	want := strings.ToLower(strings.TrimSpace(c.ChangeID))
	if !isJJChangeID(want) {
		return lineAuthor{}, false
	}
	cutoff := c.latestWhen()
	best := lineAuthor{}
	bestEdited := false
	var bestAt time.Time
	for _, s := range sessions {
		mentioned, mentionAt, mentionIdx := sessionMentionsChangeID(s, want)
		if !mentioned {
			continue
		}
		touched, edited, touchAt, editIdx := sessionTouchForTarget(s, target, cutoff)
		if !touched {
			continue
		}
		// Without an edit/write record before cutoff, reject sessions that only
		// looked up the Change-ID long after the commit landed.
		if !edited && !mentionAt.IsZero() && !cutoff.IsZero() && mentionAt.After(cutoff.Add(5*time.Minute)) {
			continue
		}
		candAt := touchAt
		if candAt.IsZero() {
			candAt = mentionAt
		}
		better := best.Matched == "" ||
			(edited && !bestEdited) ||
			(edited == bestEdited && candAt.After(bestAt)) ||
			(edited == bestEdited && candAt.Equal(bestAt) && search.SourceOf(sessions, s, best.Session, candAt))
		if better {
			saidIdx := editIdx
			if saidIdx < 0 {
				saidIdx = mentionIdx
			}
			best = lineAuthor{
				Session:       s,
				Matched:       want,
				Asked:         search.SessionTitle(s),
				ChangeIDMatch: true,
				Said:          saidBefore(s, saidIdx),
			}
			bestEdited = edited
			bestAt = candAt
		}
	}
	return best, best.Matched != ""
}

func sessionMentionsChangeID(s model.Session, changeID string) (bool, time.Time, int) {
	want := strings.ToLower(strings.TrimSpace(changeID))
	if !isJJChangeID(want) {
		return false, time.Time{}, -1
	}
	found := false
	var lastAt time.Time
	lastIdx := -1
	for i, m := range s.Messages {
		switch m.Role {
		case sources.RoleCommand, sources.RoleToolOutput, "user", "assistant", "developer":
		default:
			continue
		}
		text := search.WithoutOwnReport(m.Text)
		if !containsJJChangeID(text, want) {
			continue
		}
		if !found || !m.Time.Before(lastAt) {
			found = true
			lastAt = m.Time
			lastIdx = i
		}
	}
	return found, lastAt, lastIdx
}

// containsJJChangeID reports whether text contains a standalone [k-z]{8,32}
// token that is a prefix or extension of want (so 8-char `jj st`/`jj log`
// prefixes and 12..32-char Change-IDs match deterministically).
func containsJJChangeID(text, want string) bool {
	if !isJJChangeID(want) || len(text) < 8 {
		return false
	}
	n := len(text)
	for i := 0; i < n; {
		if !isReverseHexASCII(text[i]) {
			i++
			continue
		}
		start := i
		for i < n && isReverseHexASCII(text[i]) {
			i++
		}
		tokLen := i - start
		if tokLen < 8 || tokLen > 32 {
			continue
		}
		if start > 0 {
			r, _ := utf8.DecodeLastRuneInString(text[:start])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
				continue
			}
		}
		if i < n {
			r, _ := utf8.DecodeRuneInString(text[i:])
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
				continue
			}
		}
		tok := strings.ToLower(text[start:i])
		if strings.HasPrefix(want, tok) || strings.HasPrefix(tok, want) {
			return true
		}
	}
	return false
}

func isReverseHexASCII(b byte) bool {
	return (b >= 'k' && b <= 'z') || (b >= 'K' && b <= 'Z')
}

func sessionTouchForTarget(s model.Session, target search.BlameTarget, cutoff time.Time) (touched, edited bool, touchAt time.Time, editIdx int) {
	editIdx = -1
	for i, m := range s.Messages {
		switch m.Role {
		case sources.RoleEdit, sources.RoleWrote:
			path, _, ok := strings.Cut(m.Text, "\n")
			if !ok || !search.RecordNamesFile(path, target) {
				continue
			}
			if !m.Time.IsZero() && !cutoff.IsZero() && m.Time.After(cutoff) {
				continue
			}
			if !edited || !m.Time.Before(touchAt) {
				touched = true
				edited = true
				touchAt = m.Time
				editIdx = i
			}
		case sources.RoleFiles:
			if edited {
				continue
			}
			if !m.Time.IsZero() && !cutoff.IsZero() && m.Time.After(cutoff) {
				continue
			}
			for ln := range strings.SplitSeq(m.Text, "\n") {
				if search.RecordNamesFile(strings.TrimSpace(ln), target) {
					if !touched || !m.Time.Before(touchAt) {
						touched = true
						touchAt = m.Time
					}
					break
				}
			}
		}
	}
	if touched {
		return touched, edited, touchAt, editIdx
	}
	if !s.Started.IsZero() && !cutoff.IsZero() && s.Started.After(cutoff) {
		return false, false, time.Time{}, -1
	}
	for _, p := range s.Touched {
		if search.RecordNamesFile(p, target) {
			return true, false, s.Started, -1
		}
	}
	return false, false, time.Time{}, -1
}

// No "why" line is printed, and that is a measured decision rather than an
// omission.
//
// The obvious one — quote what the session settled — was tried both ways over
// 81 attributed lines on a real store: the session's own conclusion overlapped
// the change (its file name, or two content words of the commit subject) 0
// times, and the first conclusion the session reached after writing the line 2
// times. A session runs for hours and settles a dozen things, so any single
// line lifted out of it reads as the reason for a change it has nothing to do
// with — an invented rationale, which is the failure this whole surface exists
// to avoid. What deja can say with evidence is which session replaced the text
// that was there, and where to read it (#1181).

func formatCommitID(c lineCommit) string {
	switch {
	case c.SHA != "" && c.ChangeID != "":
		return shortSHA(c.SHA) + " (jj " + shortSHA(c.ChangeID) + ")"
	case c.ChangeID != "":
		return "jj " + shortSHA(c.ChangeID)
	default:
		return shortSHA(c.SHA)
	}
}

// printLineAuthor writes the line-level answer above the ordinary listing.
func printLineAuthor(w io.Writer, target search.BlameTarget, c lineCommit, a lineAuthor, found bool) {
	color, width := search.ColorOK(w), printableWidth(w)
	line := func(label, text string) {
		hang := "    "
		out := termwidth.Indent(text, width, "  "+label, hang)
		if color && label != "" {
			out = "  " + statBold + strings.TrimSuffix(label, " ") + statReset + " " + strings.TrimPrefix(out, "  "+label)
		}
		fmt.Fprintln(w, out)
	}
	when := ""
	if dw := c.displayWhen(); !dw.IsZero() {
		when = " · " + search.DisplayDate(dw)
	}
	head := fmt.Sprintf("%s:%d last changed in %s%s · %s", target.Base, target.Line, formatCommitID(c), when, firstLine(c.Subject))
	head = termwidth.Indent(head, width, "", "  ")
	if color {
		head = statBold + head + statReset
	}
	fmt.Fprintln(w, head)
	if !found {
		// Silence is the honest answer, and it has to say which silence: deja
		// holds no session that wrote this line, rather than deja having
		// nothing about the file at all.
		line("", "no indexed session wrote this line or the lines this commit replaced — nothing to say about this line")
		return
	}
	s := a.Session
	harness := search.SafeLine(s.Harness)
	if color {
		harness = harnesscolor.Paint(s.Harness, harness, true)
	}
	fmt.Fprintf(w, "  written in %s · %s · %s\n", harness, search.ShortID(s.ID), search.SafeLine(s.Project))
	// Which rule answered, because the rules are not equally strong and a reader
	// deciding whether to trust the attribution needs to know which they have.
	switch {
	case a.Wrote:
		line("wrote this line: ", search.SafeLine(trunc80(a.Matched)))
	case a.ChangeIDMatch:
		line("jj change-id: ", search.SafeLine(trunc80(a.Matched)))
	default:
		line("replaced: ", search.SafeLine(trunc80(a.Matched)))
	}
	if a.Prompt != "" {
		label := "user turn before edit: "
		if a.TurnGap > 0 {
			label = fmt.Sprintf("user turn (%s before edit): ", formatOriginGap(a.TurnGap))
		}
		line(label, search.SafeLine(trunc80(a.Prompt)))
	} else if a.Asked != "" {
		line("session asked: ", search.SafeLine(trunc80(a.Asked)))
	}
	if a.Said != "" {
		line(saidBeforePrefix, search.SafeLine(a.Said))
	}
	line("why, in full: ", "deja ctx "+search.ShortID(s.ID))
}

func trunc80(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 160 {
		return string(r[:160]) + "…"
	}
	return s
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// lineBlame is the whole line-level answer: the commit that last wrote the
// line, and the session that wrote what that commit replaced. Quiet when git
// is not there, when the file is not in a repository, or when the line is
// uncommitted — none of those is a fact about the store.
func lineBlame(w io.Writer, dir string, target search.BlameTarget, hits []search.BlameHit) {
	c, author, found, why := lineAttribution(dir, target, hits)
	if why != "" {
		fmt.Fprintf(w, "%s:%d — %s\n\n", target.Base, target.Line, why)
		return
	}
	printLineAuthor(w, target, c, author, found)
	fmt.Fprintln(w)
}

// lineAttribution is the whole line-level answer as data: the commit git/jj names,
// the session the rules attribute it to, and — when nothing can be said at all
// — the sentence saying which silence this is. The prose answer and the JSON
// one are two renderings of this, so neither can drift from the other (#3723).
func lineAttribution(dir string, target search.BlameTarget, hits []search.BlameHit) (lineCommit, lineAuthor, bool, string) {
	c, why := gitTargetCommit(target)
	if why != "" {
		return lineCommit{}, lineAuthor{}, false, why
	}
	// A blame hit carries only the messages that mention the file, and an edit
	// record is not one of them — the span is what was replaced, which does not
	// have to name the path. So the candidates are read back whole, in the one
	// pass FindManyByIdentity makes (#1069).
	ids := make([]index.Identity, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, index.Identity{Harness: h.Session.Harness, ID: h.Session.ID})
	}
	sessions, err := index.FindManyByIdentity(dir, ids)
	if err != nil {
		return c, lineAuthor{}, false, ""
	}
	removed := commitRemovedLines(target.FullPath, c)
	if author, found := attributeByReplaced(sessions, target, c, removed); found {
		return c, author, true, ""
	}
	if c.ChangeID != "" && len(c.EvoRemoved) == 0 {
		if jjRoot, _ := findJJRoot(filepath.Dir(target.FullPath)); jjRoot != "" {
			c.EvoRemoved = jjEvologRemovedLines(jjRoot, c)
		}
	}
	author, found := attributeLine(sessions, target, c, nil)
	return c, author, found, ""
}
