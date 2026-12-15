package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/app"
	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/nfcfold"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/serve"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
)

type transmuteExecSpec struct {
	Target  string
	Argv    []string
	WorkDir string
}

var (
	transmuteExecRunner      = defaultTransmuteExecRunner
	transmuteDesktopLauncher = func() serve.Launcher { return serve.NewDesktopLauncher() }
)

func defaultTransmuteExecRunner(spec transmuteExecSpec) error {
	if len(spec.Argv) == 0 {
		return errors.New("transmute: empty command")
	}
	argv := append([]string(nil), spec.Argv...)
	if argv[0] == "agy" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			localAgy := filepath.Join(home, ".local", "bin", "agy")
			if fi, statErr := os.Stat(localAgy); statErr == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
				argv[0] = localAgy
			}
		}
	}
	if !strings.ContainsAny(argv[0], `/\`) {
		if _, err := exec.LookPath(argv[0]); err != nil {
			return fmt.Errorf("transmute: %s is not installed (looked for %q in PATH)", spec.Target, argv[0])
		}
	}
	return execInteractive(spec.WorkDir, argv)
}

// runTransmute packages one or more indexed sessions (including .crv web
// threads, turn-level forks via --at-turn / @T<N>, and multi-session LCA merges
// via repeatable --merge) into a v2 continuation seed, defaulting --to
// antigravity (`agy -i`) and supporting direct Herdr UDS tab spawning (--herdr).
func runTransmute(dir string, args []string, stdout io.Writer) error {
	p, err := parseTransmuteArgs(dir, args)
	if err != nil {
		return err
	}
	var s model.Session
	var allSessions []model.Session
	var mergeSources []serve.TransmuteSource
	seenKeys := map[string]bool{}

	if p.query != "" {
		picked, qerr := resolveTransmuteQuerySessions(dir, p)
		if qerr != nil {
			return qerr
		}
		s = picked[0]
		seenKeys[s.Key()] = true
		allSessions = append(allSessions, s)
		for _, extra := range picked[1:] {
			if seenKeys[extra.Key()] {
				continue
			}
			seenKeys[extra.Key()] = true
			mergeSources = append(mergeSources, serve.TransmuteSource{Session: extra})
			allSessions = append(allSessions, extra)
		}
	} else {
		var rerr error
		s, rerr = resolveHandoverSession(dir, p, "transmute", "transmute")
		if rerr != nil {
			return rerr
		}
		if s.IsPromotedNote() || strings.EqualFold(s.Harness, model.NotesHarness) {
			return errors.New("transmute: promoted notes cannot be transmuted as sessions")
		}
		if p.atTurn > 0 {
			if _, _, serr := serve.SliceSessionAtTurn(s, p.atTurn); serr != nil {
				return fmt.Errorf("transmute: %w", serr)
			}
		}
		seenKeys[s.Key()] = true
		allSessions = append(allSessions, s)
	}

	for _, m := range p.merges {
		ms, merr := resolveHandoverSession(dir, handoverArgs{
			prefix:      m.prefix,
			harness:     m.harness,
			rawSelector: m.rawSelector,
		}, "transmute", "transmute")
		if merr != nil {
			return merr
		}
		if ms.IsPromotedNote() || strings.EqualFold(ms.Harness, model.NotesHarness) {
			return errors.New("transmute: promoted notes cannot be transmuted as sessions")
		}
		if m.atTurn > 0 {
			if _, _, serr := serve.SliceSessionAtTurn(ms, m.atTurn); serr != nil {
				return fmt.Errorf("transmute: %s: %w", m.rawSelector, serr)
			}
		}
		if m.atTurn <= 0 && seenKeys[ms.Key()] {
			continue
		}
		seenKeys[ms.Key()] = true
		mergeSources = append(mergeSources, serve.TransmuteSource{
			Session: ms,
			AtTurn:  m.atTurn,
		})
		allSessions = append(allSessions, ms)
	}

	canonTarget := serve.NormalizeTransmuteTarget(p.target)
	useT3Launcher := p.doExec && (p.t3 || p.launcher == "t3" || canonTarget == "t3")
	useDesktopLauncher := p.doExec && (useT3Launcher || p.herdr || p.launcher == "herdr" || p.launcher == "terminal")
	if useDesktopLauncher &&
		!useT3Launcher &&
		p.atTurn <= 0 &&
		len(mergeSources) == 0 &&
		strings.TrimSpace(p.goal) == "" &&
		!p.fresh &&
		strings.EqualFold(strings.TrimSpace(s.Harness), canonTarget) {
		shortID := digest.Short(s.ID)
		return fmt.Errorf("transmute: session %s is already in %s; use `deja resume %s` to reopen it natively, or pass --fresh / --at-turn <N> to start a fresh continuation", shortID, canonTarget, shortID)
	}

	age := "unknown age"
	if !s.Updated.IsZero() {
		age = humanAge(time.Since(s.Updated))
	}
	projLabel := s.Project
	if projLabel == "" {
		projLabel = s.Harness
	}
	if len(mergeSources) > 0 {
		fmt.Fprintf(os.Stderr, "deja: transmuting %d sessions (%s · %s +%d) -> %s (%s)\n",
			len(allSessions), s.Harness, digest.Short(s.ID), len(mergeSources), p.target, age)
	} else if p.atTurn > 0 {
		fmt.Fprintf(os.Stderr, "deja: transmuting %s · %s · %s@T%d -> %s (%s)\n",
			s.Harness, projLabel, digest.Short(s.ID), p.atTurn, p.target, age)
	} else {
		fmt.Fprintf(os.Stderr, "deja: transmuting %s · %s · %s -> %s (%s)\n",
			s.Harness, projLabel, digest.Short(s.ID), p.target, age)
	}
	if p.target == "openclaw" {
		if _, note := openclawTUI(); note != "" {
			fmt.Fprintf(os.Stderr, "deja: %s\n", note)
		}
	}

	opts := serve.TransmuteOptions{
		Target:       p.target,
		AtTurn:       p.atTurn,
		Goal:         p.goal,
		MergeSources: mergeSources,
		Fresh:        p.fresh,
		Mode:         p.mode,
	}
	if p.spineFile || (p.doExec && p.mode != "split") {
		spinePath, serr := serve.WriteTransmuteSpineFile(s, opts)
		if serr != nil {
			if p.spineFile {
				return fmt.Errorf("transmute: write spine file: %w", serr)
			}
		} else {
			opts.SpinePath = spinePath
		}
	}

	seed := serve.BuildTransmuteSeed(s, opts)
	usage.RecordDigestPolicyFrom(dir, usage.KindHandoff, seed, "", len(allSessions), rawSize(allSessions), transmuteProjectsOf(allSessions), "")

	if !p.doExec {
		printSanitized(stdout, seed)
		selArg := p.rawSelector
		if selArg == "" && p.prefix != "" {
			selArg = p.prefix
		}
		if p.atTurn > 0 && selArg != "" {
			selArg = fmt.Sprintf("%s@T%d", selArg, p.atTurn)
		}
		toFlag := ""
		if p.targetSet && p.target != "antigravity" {
			toFlag = " --to " + p.target
		}
		if p.pasteOnly {
			if p.query != "" {
				fmt.Fprint(os.Stderr, pasteOnlyFooterForCmd("transmute", ""))
			} else {
				fmt.Fprint(os.Stderr, pasteOnlyFooterForCmd("transmute", selArg))
			}
		} else if canonTarget == "t3" {
			splitFlag := ""
			if p.mode == "split" {
				splitFlag = " --split"
			}
			if p.query != "" {
				fmt.Fprintf(os.Stderr, "\nstart a T3 Code thread now:\n  deja transmute%s%s --t3\n", transmuteQueryRerunFlags(p), splitFlag)
			} else {
				fmt.Fprintf(os.Stderr, "\nstart a T3 Code thread now:\n  deja transmute%s%s --t3\n", prefixArg(selArg), splitFlag)
			}
		} else {
			argv, _ := handoffCommand(p.target, "")
			head := make([]string, 0, len(argv))
			for _, a := range argv {
				if a != "" {
					head = append(head, a)
				}
			}
			splitFlag := ""
			if p.mode == "split" {
				splitFlag = " --split"
			}
			targetArg := prefixArg(selArg)
			if p.query != "" {
				targetArg = transmuteQueryRerunFlags(p)
			}
			fmt.Fprintf(os.Stderr, "\ncontinue it in %s:\n  %s \"$(deja transmute%s%s%s)\"\nor run it now: deja transmute%s%s%s --exec\n",
				p.target, strings.Join(head, " "), toFlag, targetArg, splitFlag, toFlag, targetArg, splitFlag)
		}
		return nil
	}

	workDir := ""
	sessionProject := ""
	for _, sess := range allSessions {
		if sessionProject == "" && strings.TrimSpace(sess.Project) != "" {
			sessionProject = strings.TrimSpace(sess.Project)
		}
		if wd := transmuteWorkDir(sess); wd != "" {
			workDir = wd
			break
		}
	}

	if useDesktopLauncher {
		if useT3Launcher {
			title := strings.TrimSpace(p.t3Title)
			explicitTitle := title != ""
			if title == "" {
				if len(allSessions) > 1 {
					if g := strings.TrimSpace(p.goal); g != "" {
						title = g
					} else if p.query != "" {
						safeQ := strings.TrimSpace(search.SafeLine(p.query))
						if runes := []rune(safeQ); len(runes) > 64 {
							safeQ = string(runes[:63]) + "…"
						}
						if safeQ == "" {
							title = fmt.Sprintf("synth: %d sessions", len(allSessions))
						} else {
							title = fmt.Sprintf("restore: %s (%d sessions)", safeQ, len(allSessions))
						}
					} else {
						title = fmt.Sprintf("synth: %d sessions", len(allSessions))
					}
				} else if t := strings.TrimSpace(s.Title); t != "" {
					title = t
				} else {
					title = fmt.Sprintf("%s %s", s.Harness, digest.Short(s.ID))
				}
			}
			resp, lerr := transmuteDesktopLauncher().Launch(context.Background(), serve.LaunchSpec{
				Harness:       s.Harness,
				ID:            s.ID,
				ShortID:       digest.Short(s.ID),
				Target:        "transmute",
				Launcher:      "t3",
				WorkDir:       workDir,
				Project:       sessionProject,
				Seed:          seed,
				Title:         title,
				ExplicitTitle: explicitTitle,
				T3Project:     p.t3Project,
				T3Worktree:    p.t3Worktree,
				T3Branch:      p.t3Branch,
				T3Provider:    p.t3Provider,
				T3Model:       p.t3Model,
				SpinePath:     opts.SpinePath,
				Count:         len(allSessions),
			})
			if lerr != nil {
				return fmt.Errorf("transmute: %w", lerr)
			}
			if p.jsonOut {
				enc := json.NewEncoder(stdout)
				enc.SetEscapeHTML(false)
				return enc.Encode(resp)
			}
			if resp.T3Link != "" {
				fmt.Fprintf(stdout, "%s\n", resp.T3Link)
			} else if resp.ThreadID != "" {
				fmt.Fprintf(stdout, "%s\n", resp.ThreadID)
			}
			projNote := ""
			if resp.ProjectTitle != "" {
				projNote = " in " + resp.ProjectTitle
			}
			if resp.ThreadID != "" {
				fmt.Fprintf(os.Stderr, "deja: started T3 thread %s%s\n", resp.ThreadID, projNote)
			} else {
				fmt.Fprintf(os.Stderr, "deja: %s\n", resp.Label)
			}
			if resp.SpinePath != "" {
				fmt.Fprintf(os.Stderr, "deja: spine %s\n", resp.SpinePath)
			}
			return nil
		}

		mode := p.launcher
		if mode == "" && p.herdr {
			mode = "herdr"
		}
		_, shortBin, termArgv, ok := serve.TransmuteTargetArgv(p.target, seed)
		agentKind, agentArgs, herdrOK := serve.TransmuteHerdrAgent(p.target, seed)
		if mode == "herdr" && (!ok || !herdrOK) {
			return fmt.Errorf("transmute: target %q is not supported by Herdr agent.start", p.target)
		}
		if !ok || len(termArgv) == 0 {
			return fmt.Errorf("don't know how to transmute to %q", p.target)
		}
		title := fmt.Sprintf("deja: %s %s -> %s", s.Harness, digest.Short(s.ID), shortBin)
		if len(allSessions) > 1 {
			title = fmt.Sprintf("deja: merge %d sessions -> %s", len(allSessions), shortBin)
		}
		resp, lerr := transmuteDesktopLauncher().Launch(context.Background(), serve.LaunchSpec{
			Harness:   s.Harness,
			ID:        s.ID,
			ShortID:   digest.Short(s.ID),
			Target:    "transmute",
			Launcher:  mode,
			WorkDir:   workDir,
			Argv:      termArgv,
			AgentKind: agentKind,
			AgentArgs: agentArgs,
			Title:     title,
			SpinePath: opts.SpinePath,
			Count:     len(allSessions),
		})
		if lerr != nil {
			return fmt.Errorf("transmute: %w", lerr)
		}
		if p.jsonOut {
			enc := json.NewEncoder(stdout)
			enc.SetEscapeHTML(false)
			return enc.Encode(resp)
		}
		if resp.Target == "herdr" && resp.PaneID != "" {
			fmt.Fprintf(os.Stderr, "deja: spawned Herdr pane %s\n", resp.PaneID)
		}
		return nil
	}

	argv, ok := handoffArgv(p.target, seed)
	if !ok || len(argv) == 0 {
		return fmt.Errorf("don't know how to transmute to %q", p.target)
	}
	return transmuteExecRunner(transmuteExecSpec{
		Target:  p.target,
		Argv:    argv,
		WorkDir: workDir,
	})
}

func transmuteProjectsOf(sessions []model.Session) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range sessions {
		for _, p := range projectsOf(s) {
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

func transmuteWorkDir(s model.Session) string {
	if s.IsImported() || serve.IsWebHarness(s.Harness) {
		return ""
	}
	if dir, _, err := resumeCommand(s); err == nil && dir != "" {
		if ex := existingDir(dir); ex != "" {
			return ex
		}
	}
	if dir := existingDir(resumeRecordedDir(s)); dir != "" {
		return dir
	}
	if harnessUsesWorkspaceCWD(s.Harness) {
		if dir := existingDir(s.Path); dir != "" {
			return dir
		}
	}
	if wd := serve.ResolveSessionWorkDir(s.Path, s.Project); wd != "" {
		return wd
	}
	return ""
}

func shellSingleQuote(s string) string {
	safe := search.SafeLine(s)
	return "'" + strings.ReplaceAll(safe, "'", `'\''`) + "'"
}

func transmuteQueryRerunFlags(p handoverArgs) string {
	var b strings.Builder
	b.WriteString(" --query ")
	b.WriteString(shellSingleQuote(p.query))
	if p.topSet && p.top > 1 {
		fmt.Fprintf(&b, " --top %d", p.top)
	}
	if strings.TrimSpace(p.project) != "" {
		b.WriteString(" --project ")
		b.WriteString(shellSingleQuote(p.project))
	}
	if strings.TrimSpace(p.harness) != "" {
		b.WriteString(" --harness ")
		b.WriteString(shellSingleQuote(p.harness))
	}
	return b.String()
}

func resolveTransmuteQuerySessions(dir string, p handoverArgs) ([]model.Session, error) {
	q := strings.TrimSpace(p.query)
	if q == "" {
		return nil, errors.New("transmute: --query needs a search phrase")
	}
	ops := search.ParseQueryOps(q, search.Options{}.Clock())
	effectiveQ := q
	if ops.HasOps {
		effectiveQ = strings.TrimSpace(ops.Query)
	}
	if effectiveQ == "" {
		return nil, errors.New("transmute: --query needs search terms (pass a session id directly to transmute one session)")
	}
	if ops.Topic != "" {
		return nil, fmt.Errorf("transmute: topic:%s is not supported inside --query yet (run `deja recall topic:%s` to inspect sessions, then pass id or --merge)", ops.Topic, ops.Topic)
	}
	harness := strings.TrimSpace(p.harness)
	if ops.Harness != "" {
		if harness != "" && !strings.EqualFold(harness, ops.Harness) {
			return nil, fmt.Errorf("transmute: --harness %q conflicts with query harness %q", harness, ops.Harness)
		}
		harness = ops.Harness
	}
	if err := checkHarness(&harness); err != nil {
		return nil, err
	}
	project := strings.TrimSpace(p.project)
	flagGlobal := search.IsGlobalProject(project)
	if flagGlobal {
		project = ""
	}
	if ops.AllProjects && project != "" {
		return nil, fmt.Errorf("transmute: --project %q conflicts with global scope in query", project)
	}
	if ops.Project != "" {
		if project != "" && !strings.EqualFold(project, ops.Project) {
			return nil, fmt.Errorf("transmute: --project %q conflicts with query project %q", project, ops.Project)
		}
		project = ops.Project
	}
	gateProject := project
	if flagGlobal || ops.AllProjects {
		gateProject = "*"
		project = ""
	}
	if gateProject != "" {
		if err := checkCLIAccess(dir, "read", gateProject); err != nil {
			return nil, err
		}
	}

	top := p.top
	if top <= 0 {
		top = 1
	}
	window := max(top*20, 100)
	o := search.Options{
		Query:      nfcfold.Compose(effectiveQ),
		Harness:    harness,
		Project:    project,
		Role:       ops.Role,
		Since:      ops.Since,
		Regex:      ops.Regex,
		Session:    ops.Session,
		RecallWorn: usage.WornSessionsForQuery(dir, effectiveQ),
		Activation: policy.ActivationSearch,
		Limit:      window,
		Window:     window,
	}
	if err := ensureForCLISearch(dir, o, false, os.Stderr); err != nil {
		if !staleUnwritableIndex(dir, err) {
			return nil, err
		}
		fmt.Fprintf(os.Stderr, "deja: answering from the index as it was — %v\n", ensureError(dir, err))
	}
	result, err := index.SearchWithRecoveryDetailed(dir, o, os.Stderr)
	if err != nil {
		return nil, err
	}
	clientName := cliClientName()
	ss := search.WithoutIgnored(result.Sessions)
	ss, prePolicyHidden := policyFilterSessionsCountedForClient(policy.ActivationSearch, clientName, ss)
	o.Tier = result.Tier
	switch app.ApplySearchLadder(&o, searchLadderInput(result)) {
	case app.RungExact:
	case app.RungNeighbour:
		printNeighbour(os.Stderr, result.Variants)
	case app.RungStemmed:
		printStemmed(os.Stderr, result.Variants)
	case app.RungFuzzy:
		printSpellings(os.Stderr, result.Variants)
	}
	var hits []search.Hit
	if result.Tier == search.TierError {
		hits, _ = capTierHits(search.ErrorHits(ss, o.Query), o)
	} else if result.Tier == search.TierRelevance {
		o.Strict = result.Strict
		hits, _ = capTierHits(markStrictHits(search.RelevanceHitsWeighted(ss, relevanceMatchTermsFor(o.Query, result), result.TermIDF), result), o)
	} else if hits, err = search.Run(ss, o); err != nil {
		if o.Regex {
			return nil, rePatternError(o.Query, err)
		}
		return nil, err
	}
	hits, policyHidden := policyFilterHitsCounted(policy.ActivationSearch, hits)
	policyHidden += prePolicyHidden
	if !o.Regex && !o.NoEmbed && !embedOff() && o.Sort != search.SortDate {
		notice, closeNotice := noticeFileForWriter(os.Stderr)
		if len(hits) > 0 {
			hits = maybeRerank(dir, hits, o, notice)
		}
		var semantic bool
		hits, semantic = maybeSemantic(dir, hits, o, notice)
		closeNotice()
		if semantic {
			var semHidden int
			hits, semHidden = policyFilterHitsCounted(policy.ActivationSearch, hits)
			policyHidden += semHidden
		}
	}
	if !o.Regex && o.Sort != search.SortDate {
		hits = search.ViewAsOf(hits, o.Query, o.Clock())
	}
	hits = dropCopiedHits(dir, hits)
	attachLifecycles(dir, hits)
	demoteRejected(hits)

	pol := policy.Load()
	dirCache := make(map[string]string, 8)
	seen := make(map[string]bool, top)
	picked := make([]model.Session, 0, top)
	skippedImported := 0
	ignoredHidden := 0

	for _, h := range hits {
		if len(picked) >= top {
			break
		}
		cand := h.Session
		if cand.ID == "" || seen[cand.Key()] {
			continue
		}
		if !isHandoverSession(cand) || cand.IsPromotedNote() || sources.IsSubagentPath(cand.Path) {
			continue
		}
		if sources.HarnessExcluded(cand.Harness) || sources.ExcludedProject(cand.Project) {
			continue
		}
		if isHandoverPathIgnored(pol, cand.Path, cand.Project, dirCache) {
			ignoredHidden++
			continue
		}
		if !pol.Allows(policy.ActivationSearch, cand.Project) || !clientAllowsProjectStrict(pol, clientName, cand.Project) {
			policyHidden++
			continue
		}
		if p.doExec && cand.IsImported() {
			skippedImported++
			continue
		}
		loaded, ok, ferr := index.FindByIdentity(dir, cand.Harness, cand.ID)
		if ferr != nil {
			if errors.Is(ferr, index.ErrStoreWithheld) {
				return nil, ferr
			}
			continue
		}
		if !ok {
			continue
		}
		full := loaded
		if len(full.Messages) == 0 || !isHandoverSession(full) || full.IsPromotedNote() || sources.IsSubagentPath(full.Path) {
			continue
		}
		if sources.HarnessExcluded(full.Harness) || sources.ExcludedProject(full.Project) {
			continue
		}
		if isHandoverPathIgnored(pol, full.Path, full.Project, dirCache) {
			ignoredHidden++
			continue
		}
		if !pol.Allows(policy.ActivationSearch, full.Project) || !clientAllowsProjectStrict(pol, clientName, full.Project) {
			policyHidden++
			continue
		}
		if p.doExec && full.IsImported() {
			skippedImported++
			continue
		}
		seen[cand.Key()] = true
		seen[full.Key()] = true
		picked = append(picked, full)
	}

	if len(picked) == 0 {
		if ignoredHidden > 0 {
			fmt.Fprint(os.Stderr, ignoredHiddenNoteFor("transmute", ignoredHidden))
		}
		if policyHidden > 0 {
			fmt.Fprint(os.Stderr, policyHiddenNote(policy.ActivationSearch, policyHidden))
		}
		if skippedImported > 0 {
			return nil, fmt.Errorf("transmute: %q only matched synced remote sessions (cannot launch locally; omit --t3/--exec to print the seed)", effectiveQ)
		}
		return nil, fmt.Errorf("transmute: no eligible session matches %q", effectiveQ)
	}

	fmt.Fprintf(os.Stderr, "deja: --query %q matched %d session(s):\n", search.SafeLine(q), len(picked))
	for i, ps := range picked {
		age := "unknown age"
		if !ps.Updated.IsZero() {
			age = humanAge(time.Since(ps.Updated))
		}
		proj := ps.Project
		if proj == "" {
			proj = ps.Harness
		}
		title := strings.TrimSpace(search.SafeLine(ps.Title))
		if runes := []rune(title); len(runes) > 64 {
			title = string(runes[:63]) + "…"
		}
		fmt.Fprintf(os.Stderr, "  #%d %s:%s · %s · %s (%s)\n",
			i+1, search.SafeLine(ps.Harness), search.SafeLine(digest.Short(ps.ID)), search.SafeLine(proj), title, age)
	}
	return picked, nil
}
