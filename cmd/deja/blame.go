package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vshulcz/deja-vu/internal/app"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
)

// blameMode is what the caller asked for beyond the hits: the line answer on
// its own (`--attribution`), as JSON, and whether to record it in
// refs/notes/deja (#3723).
type blameMode struct {
	JSON        bool
	Attribution bool
	GitNote     bool
	// AllProjects answers from the whole machine. A path names a file in this
	// checkout, so by default sessions in other projects are left out.
	AllProjects bool
}

var blameFlags = []string{
	"--json", "--attribution", "--git-note", "--all", "--all-projects",
	"--harness", "--project", "--since",
}

func parseBlame(args []string) (string, search.BlameOptions, blameMode, error) {
	o := search.BlameOptions{}
	mode := blameMode{}
	var path string
	afterDashDash := false
	args = splitKnownValueFlags(args, "--harness", "--project", "--since")
	for i := 0; i < len(args); i++ {
		a := args[i]
		if afterDashDash {
			if strings.TrimSpace(a) == "" {
				return "", o, mode, errBlameNeedsPath
			}
			if path != "" {
				return "", o, mode, errors.New("blame accepts one path")
			}
			path = a
			continue
		}
		switch a {
		case "--":
			// The rest is the path, dash or not — the spelling search, fix and
			// how already take. A file really named `-report.md` was otherwise
			// unreachable, and the refusal reads to a caller like a file
			// nobody has ever touched.
			afterDashDash = true
		case "--json":
			mode.JSON = true
		case "--attribution":
			// The line answer on its own, without the file's listing under it:
			// a caller asking about a line wants one answer, and --json turns
			// it into the object that answer needs (#3723).
			mode.Attribution = true
		case "--git-note":
			mode.GitNote = true
		case "--all":
			o.All = true
		case "--all-projects":
			mode.AllProjects = true
		case "--harness", "--project", "--since":
			if i+1 >= len(args) {
				return "", o, mode, fmt.Errorf("%s needs value", a)
			}
			i++
			if strings.TrimSpace(args[i]) == "" {
				// Empty is how "no filter" is spelled inside deja (#1612).
				return "", o, mode, fmt.Errorf("%s needs value", a)
			}
			switch a {
			case "--harness":
				o.Harness = args[i]
			case "--project":
				o.Project = args[i]
			case "--since":
				d, err := parseDur(args[i])
				if err != nil {
					return "", o, mode, err
				}
				o.Since = d
			}
		default:
			if strings.HasPrefix(a, "-") {
				if flagName(a) == "--limit" {
					// blame widens with --all rather than a count (#3405).
					return "", o, mode, fmt.Errorf("blame: unknown flag %q — it takes --all to show every session", a)
				}
				if nearestKnownFlag(a, blameFlags) != "" {
					return "", o, mode, unknownFlag("blame", a, blameFlags)
				}
				return "", o, mode, fmt.Errorf("blame: unknown flag %q; a path or question that starts with a dash goes after `--`", a)
			}
			if strings.TrimSpace(a) == "" {
				// A blank path names no file, and checking only after the loop
				// let `deja blame "" main.go` swap in the next argument (#5938).
				return "", o, mode, errBlameNeedsPath
			}
			if path != "" {
				return "", o, mode, errors.New("blame accepts one path")
			}
			path = a
		}
	}
	if path == "" {
		return "", o, mode, errBlameNeedsPath
	}
	return path, o, mode, nil
}

var errBlameNeedsPath = errors.New("blame needs a path — `deja blame <file>` or `deja blame <file>:<line>`")

func runBlame(dir string, args []string) error {
	if handled, err := tryDaemonCLI(dir, howCwd(), "blame", args, "", os.Stdout, os.Stderr); handled {
		return err
	}
	return runBlameIO(dir, howCwd(), args, os.Stdout, os.Stderr)
}

func runBlameIO(dir, cwd string, args []string, stdout, stderr io.Writer) error {
	path, o, mode, err := parseBlame(args)
	if err != nil {
		return err
	}
	jsonOutput := mode.JSON
	// A typo'd harness must name the mistake, not read as "nobody touched this
	// file under harness X" — the same reason search and the MCP blame validate
	// it (#1113). blame has no --role to check.
	if herr := checkHarness(&o.Harness); herr != nil {
		return herr
	}
	projDir := cwd
	if projDir == "" {
		projDir = howCwd()
	}
	if strings.TrimSpace(o.Project) != "" {
		if ps, psErr := resolveQueryScope(QueryScopeInput{CWD: projDir, Project: o.Project, Activation: policy.ActivationSearch}); psErr == nil {
			o.Projects = ps.Projects
			if ps.ProjectDir != "" {
				projDir = ps.ProjectDir
			}
		}
	}
	target, err := search.ResolveBlamePathIn(projDir, path)
	if err != nil {
		return err
	}
	// Both of the line-level flags answer about a line and have nothing to say
	// about a file. Refusing here, by name, beats answering about the whole
	// file and leaving the caller to notice their `:42` went nowhere (#3726).
	if (mode.Attribution || mode.GitNote) && target.Line <= 0 {
		flag := "--attribution"
		if mode.GitNote {
			flag = "--git-note"
		}
		if target.LineNote != "" {
			return fmt.Errorf("blame %s: %s", flag, target.LineNote)
		}
		return fmt.Errorf("blame %s answers about one line — `deja blame %s:42 %s`", flag, path, flag)
	}
	// Before the answer, because the answer is about the file and the reader
	// asked about a line: said afterwards it reads as a footnote to a result
	// they think is line-level (#3738).
	if target.LineNote != "" && !jsonOutput {
		fmt.Fprintf(stderr, "deja: %s — answering for the whole file\n", target.LineNote)
	}
	// A path names a file in this checkout. Other repos have their own
	// internal/pool/pool.go, and their sessions are about that file, not this
	// one; they were listed in among this project's.
	scope := blameScope(projDir, target, o.Project, mode.AllProjects)
	wantAll := o.All
	if len(scope) > 0 {
		o.All = true
	}
	// Non-blocking EnsureForSearchStale + detached warmup when an index already
	// exists on disk (keeping first-build blocking natively inside EnsureForSearchStale).
	hits, hidden, total, _, err := findBlameHitsStale(dir, target, o, policy.ActivationSearch, stderr)
	if err != nil {
		return fmt.Errorf("blame search: %w", err)
	}
	elsewhere, onlyElsewhere := 0, false
	if len(scope) > 0 {
		scoped := app.FilterBlameByScope(hits, scope)
		hits = scoped.Filtered
		elsewhere = scoped.Elsewhere
		onlyElsewhere = scoped.OnlyElsewhere
		total = len(hits)
		o.All = wantAll
		hits = search.CapBlame(hits, o)
	}
	if onlyElsewhere && !jsonOutput && !mode.Attribution && !mode.GitNote {
		fmt.Fprintf(stderr, "deja: no session in %s mentions %s — these are from other projects\n", howScopeName(scope), target.Base)
	}
	// The line answer alone, in either rendering, and nothing about the file
	// under it: that is what was asked for.
	if mode.Attribution || mode.GitNote {
		return blameLineOnly(stdout, dir, target, hits, mode)
	}
	// A line was asked about, so answer about the line first: git says which
	// commit wrote it, and the store says which session wrote the text that
	// commit replaced (#1181). Before the branches below, because a file no
	// session mentions still has a commit behind the line — and "no session
	// wrote this" is the answer, not silence.
	if target.Line > 0 && !jsonOutput {
		lineBlame(stdout, dir, target, hits)
	}
	if jsonOutput {
		// The session object search returns, source and all: a consumer
		// telling local sessions from imported ones reads it on both.
		for i := range hits {
			hits[i].Session.SetSource(os.Getenv("DEJA_SOURCE_INSTANCE"))
		}
		search.PrintBlame(stdout, hits, true)
		return nil
	}
	if len(hits) == 0 {
		// The file was edited — a rule withheld the session that touched it.
		// "no sessions mention it" reads as looked-and-absent, the misread
		// search and last already avoid by naming the rule (#686, #680).
		if note := policyHiddenNote(policy.ActivationSearch, hidden); note != "" {
			fmt.Fprint(stderr, note)
			return nil
		}
		// And the other rule that empties this answer, which said nothing here
		// while the listing and search both named it (#2632). Before the count
		// below, for the same reason it goes before "try fewer words": a
		// denominator that includes the ignored sessions reads as a store that
		// was searched and came back empty.
		if note := ignoredHiddenNoteFor("answer", ignoredTouching(dir, target)); note != "" {
			fmt.Fprint(stderr, note)
			return nil
		}
		// "run deja index" is advice for an empty store. With sessions in the
		// index it is advice for a state the tool is not in — indexing changes
		// nothing and doctor reports the stores as found — and it sends the
		// reader to fix an index that is fine (#637, same shape).
		if n, err := index.SessionCount(dir); err == nil && n > 0 {
			fmt.Fprintf(stderr, "deja: no sessions mention %s — searched %d indexed session%s\n", target.Base, n, pluralS(n))
		} else {
			fmt.Fprintln(stderr, emptyIndexHint("no sessions mention "+target.Base))
		}
		return nil
	}
	search.PrintBlameWidth(stdout, hits, printableWidth(stdout))
	// The name the reader has is the one in their editor, and a rename drops
	// everything said under the old one out of this answer (#1627).
	if note := earlierNameNote(dir, path, target); note != "" {
		fmt.Fprint(stderr, note)
	}
	// blame answers "who touched this file". Ten blocks and nothing else reads
	// as all of them, the misread search already avoids with the same sentence
	// (#2299). --json keeps its bare array: a machine consumer reading a total
	// would need a different shape, and that is a break, not a note.
	if total > len(hits) {
		fmt.Fprintf(stderr, "deja: showing %d of %d — add --all to see the rest\n", len(hits), total)
	}
	if elsewhere > 0 && !onlyElsewhere {
		fmt.Fprintln(stderr, fitLine(stderr, fmt.Sprintf("deja: %d session%s in other projects mention their own %s — --all-projects lists them", elsewhere, pluralS(elsewhere), target.Base)))
	}
	return nil
}

// blameScope is the project a blame answers from: the working directory's,
// when the file lies inside it and nothing else was asked for. A file outside
// the working directory, --project and --all-projects all leave it to the
// rest of the options.
func blameScope(cwd string, target search.BlameTarget, project string, allProjects bool) []string {
	if allProjects || strings.TrimSpace(project) != "" || !blameTargetInsideCheckout(cwd, target.FullPath) {
		return nil
	}
	return howScope(cwd, "", false)
}

func blameTargetInsideCheckout(cwd, fullPath string) bool {
	if strings.TrimSpace(cwd) == "" || strings.TrimSpace(fullPath) == "" {
		return false
	}
	if app.TargetInsideCheckout(cwd, fullPath) {
		return true
	}
	evalCWD := evalSymlinksWithMissingTail(cwd)
	evalTarget := evalSymlinksWithMissingTail(fullPath)
	if app.TargetInsideCheckout(evalCWD, evalTarget) {
		return true
	}
	cwdKey := coordLogicalFileKey(evalCWD)
	targetKey := coordLogicalFileKey(evalTarget)
	return cwdKey.commonRoot != "" && targetKey.commonRoot != "" && strings.EqualFold(cwdKey.commonRoot, targetKey.commonRoot)
}

func blameTargetAliases(target search.BlameTarget) []search.BlameTarget {
	out := []search.BlameTarget{target}
	if strings.TrimSpace(target.FullPath) == "" {
		return out
	}
	seen := map[string]bool{
		strings.ToLower(filepath.ToSlash(filepath.Clean(target.FullPath))): true,
	}
	addPath := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		key := strings.ToLower(filepath.ToSlash(clean))
		if seen[key] {
			return
		}
		seen[key] = true
		cp := target
		cp.FullPath = clean
		out = append(out, cp)
	}

	resolved := evalSymlinksWithMissingTail(target.FullPath)
	addPath(resolved)

	if logical := coordLogicalFileKey(resolved); logical.commonRoot != "" && logical.relPath != "" {
		addPath(filepath.Join(logical.commonRoot, filepath.FromSlash(logical.relPath)))
	}
	if synth := blameSyntheticWorktreeFallback(resolved); synth != "" {
		addPath(synth)
	}
	if synthOrig := blameSyntheticWorktreeFallback(target.FullPath); synthOrig != "" {
		addPath(synthOrig)
	}
	return out
}

func blameSyntheticWorktreeFallback(fullPath string) string {
	slash := filepath.ToSlash(filepath.Clean(strings.TrimSpace(fullPath)))
	if slash == "" {
		return ""
	}
	parts := strings.Split(strings.TrimPrefix(slash, "/"), "/")
	// .t3/worktrees/<repo>/<wt>/<rel...> -> <repo>/<rel...>
	for i := 0; i+3 < len(parts); i++ {
		if parts[i] == ".t3" && parts[i+1] == "worktrees" && parts[i+2] != "" && parts[i+3] != "" {
			repo := parts[i+2]
			rel := strings.Join(parts[i+4:], "/")
			if rel != "" {
				return filepath.Join(repo, filepath.FromSlash(rel))
			}
		}
	}
	// .deja-wt/<wt>/<rel...> -> <canonRepo>/<rel...>
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] == ".deja-wt" && parts[i+1] != "" {
			rel := strings.Join(parts[i+2:], "/")
			if rel == "" {
				continue
			}
			canon := sources.CanonicalProjectForDir(filepath.Dir(fullPath))
			if canon != "" && canon != "*" {
				return filepath.Join(canon, filepath.FromSlash(rel))
			}
		}
	}
	return ""
}

func blameWithTargetAliases(ss []model.Session, aliases []search.BlameTarget, o search.BlameOptions) []search.BlameHit {
	if len(aliases) <= 1 {
		return search.Blame(ss, aliases[0], o)
	}
	bestByKey := make(map[string]search.BlameHit)
	order := make([]string, 0)
	for _, cand := range aliases {
		for _, h := range search.Blame(ss, cand, o) {
			k := h.Session.Key()
			prev, ok := bestByKey[k]
			if !ok {
				bestByKey[k] = h
				order = append(order, k)
				continue
			}
			if h.Specificity > prev.Specificity || (h.Specificity == prev.Specificity && h.Score > prev.Score) {
				bestByKey[k] = h
			}
		}
	}
	merged := make([]search.BlameHit, 0, len(order))
	for _, k := range order {
		merged = append(merged, bestByKey[k])
	}
	sort.SliceStable(merged, func(i, j int) bool {
		pi := merged[i].Specificity > 1.0
		pj := merged[j].Specificity > 1.0
		if pi != pj {
			return pi
		}
		if pi && !merged[i].Session.Updated.Equal(merged[j].Session.Updated) {
			return merged[i].Session.Updated.After(merged[j].Session.Updated)
		}
		if merged[i].Score != merged[j].Score {
			return merged[i].Score > merged[j].Score
		}
		return merged[i].Session.ID < merged[j].Session.ID
	})
	return merged
}

func findBlameHits(dir string, target search.BlameTarget, o search.BlameOptions, activation string, progress io.Writer) ([]search.BlameHit, int, int, error) {
	hits, hidden, total, _, err := blameHits(dir, target, o, activation, progress, false)
	return hits, hidden, total, err
}

// findBlameHitsStale is findBlameHits for a caller that must not wait: it
// serves the snapshot on disk while a rebuild runs, the way recall does, and
// hands the rebuild to the detached warmup. blame is the tool an agent calls
// before editing a file, so declining for the length of a refresh means the
// edit happens without the history (#1784). The CLI keeps the blocking path —
// someone typed it and is watching the progress (#1306).
func findBlameHitsStale(dir string, target search.BlameTarget, o search.BlameOptions, activation string, progress io.Writer) ([]search.BlameHit, int, int, bool, error) {
	return findBlameHitsStaleForClient(dir, target, o, activation, activeClientForPolicy(), progress)
}

func findBlameHitsStaleForClient(dir string, target search.BlameTarget, o search.BlameOptions, activation, clientName string, progress io.Writer) ([]search.BlameHit, int, int, bool, error) {
	return blameHitsForClient(dir, target, o, activation, clientName, progress, true)
}

func blameHits(dir string, target search.BlameTarget, o search.BlameOptions, activation string, progress io.Writer, stale bool) ([]search.BlameHit, int, int, bool, error) {
	return blameHitsForClient(dir, target, o, activation, activeClientForPolicy(), progress, stale)
}

func blameHitsForClient(dir string, target search.BlameTarget, o search.BlameOptions, activation, clientName string, progress io.Writer, stale bool) ([]search.BlameHit, int, int, bool, error) {
	query := search.Options{Query: target.Stem, Harness: o.Harness, Project: o.Project, Projects: o.Projects, Since: o.Since, All: true}
	refreshing := false
	if stale {
		var err error
		if refreshing, err = index.EnsureForSearchStale(dir, query, progress); err != nil {
			return nil, 0, 0, false, err
		} else if refreshing && !warmupRunning(dir) {
			requestWarmup(dir)
		}
	} else if err := index.EnsureForSearch(dir, query, false, progress); err != nil {
		return nil, 0, 0, false, err
	}
	result, err := index.SearchWithRecoveryDetailed(dir, query, progress)
	if err != nil {
		return nil, 0, 0, false, err
	}
	aliases := blameTargetAliases(target)
	all := blameWithTargetAliases(withFileTouchers(dir, result.Sessions, aliases[0], aliases), aliases, o)
	visible := policyFilterBlameForClient(activation, clientName, all)
	// Cap after the trust filter, not before: cutting first meant a withheld
	// session ate one of the ten slots, so a reader could get eight hits with
	// forty sessions still waiting behind --all.
	hits := search.CapBlame(visible, o)
	attachBlameLifecycles(dir, hits, target)
	return hits, len(all) - len(visible), len(visible), refreshing, nil
}

// blameToucherCap bounds how many extra sessions a blame reads from the
// manifest. Measured on 500 sessions all touching one file: 0.08s uncapped
// against 0.02s capped, with the same ten at the top.
const blameToucherCap = 50

// ignoredTouching counts the sessions that touched this file and are covered by
// the ignore rule. Not IgnoredWithAllTerms, which the other surfaces use: that
// reads the text postings, and a file path reaches the index as a `files`
// record, which is served by role and never ranked — so the count for a blame
// has to come from the same Touched lists blame itself reads (#2632).
func ignoredTouching(dir string, target search.BlameTarget) int {
	metas, err := index.AllMeta(dir)
	if err != nil {
		return 0
	}
	pol := policy.Load()
	base := strings.ToLower(filepath.Base(target.FullPath))
	n := 0
	for _, meta := range metas {
		if sources.HarnessExcluded(meta.Harness) || !pol.Ignored(meta.Path, meta.Project) {
			continue
		}
		for _, p := range meta.Touched {
			if strings.ToLower(filepath.Base(filepath.FromSlash(p))) == base {
				n++
				break
			}
		}
	}
	return n
}

// withFileTouchers adds the sessions that edited or opened the file but never
// said its name.
//
// blame picks its candidates with an ordinary search for the file's stem, and
// the paths a tool call recorded do not answer one: the newer session that
// actually changed pool.go was invisible while an older one that only
// mentioned it in passing was the answer (#688). The manifest already knows
// which files each session touched, so this costs one metadata read.
func withFileTouchers(dir string, ss []model.Session, target search.BlameTarget, aliases ...[]search.BlameTarget) []model.Session {
	metas, err := index.AllMeta(dir)
	if err != nil {
		return ss
	}
	pol := policy.Load()
	// Where each session sits, not merely whether it is here: search returns
	// sessions with only their matching messages attached, so one that matched
	// on speech arrives with its `files` record stripped. Skipping it as
	// "already present" is how mentioning the subject removed a session from
	// its own file's blame (#723) — it has to be replaced by the full record.
	at := make(map[string]int, len(ss))
	for i, s := range ss {
		at[s.Key()] = i
	}
	base := strings.ToLower(filepath.Base(target.FullPath))
	var pathSuffixes []string
	var canonProj string
	if target.FullPath != "" {
		resolved := evalSymlinksWithMissingTail(target.FullPath)
		canonProj = strings.ToLower(sources.CanonicalProjectForDir(filepath.Dir(resolved)))
		if canonProj == "*" {
			canonProj = ""
		}
		allTargets := []search.BlameTarget{target}
		if len(aliases) > 0 && len(aliases[0]) > 0 {
			allTargets = aliases[0]
		}
		seenSfx := map[string]bool{}
		for _, cand := range allTargets {
			if logical := coordLogicalFileKey(evalSymlinksWithMissingTail(cand.FullPath)); logical.relPath != "" {
				s := strings.ToLower(filepath.ToSlash(logical.relPath))
				if strings.ContainsRune(s, '/') && !seenSfx[s] {
					seenSfx[s] = true
					pathSuffixes = append(pathSuffixes, s)
				}
			}
			slash := strings.ToLower(filepath.ToSlash(filepath.Clean(cand.FullPath)))
			parts := strings.Split(strings.TrimPrefix(slash, "/"), "/")
			if len(parts) >= 2 {
				s := parts[len(parts)-2] + "/" + parts[len(parts)-1]
				if !seenSfx[s] {
					seenSfx[s] = true
					pathSuffixes = append(pathSuffixes, s)
				}
			}
		}
	}
	// Newest first, so the cap below keeps the sessions a "who last worked on
	// this" question is actually about.
	// Identity breaks ties, or which sessions survive the cap depends on Go's
	// map order and two runs disagree — the same failure as #668.
	sort.Slice(metas, func(i, j int) bool { return newestFirst(metas[i], metas[j]) })
	// Pick the identities first and read them in one pass: per-identity reads
	// stream the whole record log each time, so the cap alone did not bound
	// the cost — 50 sessions meant 50 scans (#1069).
	// Prefer sessions touching the canonical/relative path or canonical project
	// before falling back to bare-basename matches so common filenames (SKILL.md,
	// main.go) do not get crowded out of blameToucherCap by unrelated repos.
	var preferred, fallback []index.Identity
	for _, meta := range metas {
		if len(preferred) >= blameToucherCap {
			break
		}
		if !metaVisible(pol, "", meta) {
			continue
		}
		matchedBase := false
		matchedPath := false
		for _, p := range meta.Touched {
			norm := strings.ToLower(filepath.ToSlash(filepath.FromSlash(p)))
			if filepath.Base(norm) != base {
				continue
			}
			matchedBase = true
			for _, sfx := range pathSuffixes {
				if norm == sfx || strings.HasSuffix(norm, "/"+sfx) {
					matchedPath = true
					break
				}
			}
			if matchedPath {
				break
			}
		}
		if !matchedBase {
			continue
		}
		id := index.Identity{Harness: meta.Harness, ID: meta.ID}
		if matchedPath || (canonProj != "" && strings.Contains(strings.ToLower(meta.Project), canonProj)) {
			preferred = append(preferred, id)
		} else if len(fallback) < blameToucherCap {
			fallback = append(fallback, id)
		}
	}
	want := preferred
	for _, id := range fallback {
		if len(want) >= blameToucherCap {
			break
		}
		want = append(want, id)
	}
	full, err := index.FindManyByIdentityInRoles(dir, want, map[string]bool{
		"*":                    true,
		sources.RoleToolOutput: false,
	})
	if err != nil {
		return ss
	}
	for _, s := range full {
		// The manifest is keyed by identity, so each session reaches this once
		// — there is no second visit to record a position for.
		if i, present := at[s.Key()]; present {
			for _, m := range ss[i].Messages {
				if m.Role == sources.RoleToolOutput {
					s.Messages = append(s.Messages, m)
				}
			}
			ss[i] = s
		} else {
			ss = append(ss, s)
		}
	}
	return ss
}
