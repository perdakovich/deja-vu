package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/cliarg"
	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/redact"
	"github.com/vshulcz/deja-vu/internal/serve"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
)

const handoffBudget = 6 * 1024

type handoverMergeItem struct {
	rawSelector string
	harness     string
	prefix      string
	atTurn      int
}

// handoverArgs holds parsed CLI arguments shared by `deja handoff` and `deja transmute`.
type handoverArgs struct {
	target      string
	targetSet   bool
	pasteOnly   bool
	project     string
	harness     string
	prefix      string
	rawSelector string
	doExec      bool
	atTurn      int
	merges      []handoverMergeItem
	goal        string
	spineFile   bool
	herdr       bool
	t3          bool
	launcher    string
	fresh        bool
	mode         string
	modeExplicit string
	t3Project    string
	t3Worktree  string
	t3Branch    string
	t3Provider  string
	t3Model     string
	t3Title     string
	query       string
	top         int
	topSet      bool
	jsonOut     bool
}

func parseHandoffArgs(dir string, args []string) (handoverArgs, error) {
	out := handoverArgs{}
	args = splitKnownValueFlags(args, "--to", "--project", "--harness")
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--to", "--project", "--harness", "--exec":
			adv, err := consumeCommonHandoverFlag(&out, "handoff", args, i)
			if err != nil {
				return handoverArgs{}, err
			}
			i += adv
		default:
			if strings.HasPrefix(args[i], "-") {
				return handoverArgs{}, unknownFlag("handoff", args[i], handoffFlags)
			}
			if err := consumeHandoverSelector(&out, "handoff", "hand off", false, false, dir, args[i]); err != nil {
				return handoverArgs{}, err
			}
		}
	}
	if err := finalizeHandoverTarget(&out, "handoff", "hand off", false); err != nil {
		return handoverArgs{}, err
	}
	return out, nil
}

func parseTransmuteArgs(dir string, args []string) (handoverArgs, error) {
	out := handoverArgs{target: "antigravity"}
	args = splitKnownValueFlags(args,
		"--to", "--project", "--harness", "--at-turn", "--merge", "--goal", "--launcher",
		"--mode", "--t3-project", "--worktree", "--branch", "--provider", "--model", "--title",
		"--query", "--top",
	)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--to", "--project", "--harness", "--exec":
			adv, err := consumeCommonHandoverFlag(&out, "transmute", args, i)
			if err != nil {
				return handoverArgs{}, err
			}
			i += adv
		case "--at-turn":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --at-turn needs a positive turn number (>= 1)")
			}
			n, err := strconv.Atoi(strings.TrimSpace(args[i+1]))
			if err != nil || n <= 0 {
				return handoverArgs{}, fmt.Errorf("transmute: --at-turn needs a positive turn number (>= 1), got %q", args[i+1])
			}
			if out.atTurn > 0 && out.atTurn != n {
				return handoverArgs{}, fmt.Errorf("transmute: --at-turn %d conflicts with selector turn @T%d", n, out.atTurn)
			}
			out.atTurn = n
			i++
		case "--merge":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --merge needs a session selector")
			}
			rawM := strings.TrimPrefix(strings.TrimSpace(args[i+1]), "deja://session/")
			if p0, p1, hasSlash := strings.Cut(rawM, "/"); hasSlash && p0 != "" && p1 != "" {
				rawM = p0 + ":" + p1
			}
			cleanM, turnM, terr := serve.ParseTransmuteTurnSelector(rawM)
			if terr != nil {
				return handoverArgs{}, fmt.Errorf("transmute: %w", terr)
			}
			selM, serr := cliarg.ParseSelector(cleanM)
			if serr != nil || strings.TrimSpace(selM.Clean) == "" {
				return handoverArgs{}, errors.New("transmute: --merge needs a session selector")
			}
			item := handoverMergeItem{
				rawSelector: selM.Clean,
				prefix:      selM.Clean,
				atTurn:      turnM,
			}
			if selM.Harness != "" {
				candH := selM.Harness
				if checkHarness(&candH) == nil {
					item.harness = candH
					item.prefix = selM.ID
				}
			}
			out.merges = append(out.merges, item)
			i++
		case "--goal":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --goal needs directive text")
			}
			out.goal = strings.TrimSpace(args[i+1])
			i++
		case "--spine-file":
			out.spineFile = true
		case "--herdr":
			if out.launcher == "terminal" || out.launcher == "t3" || out.t3 {
				return handoverArgs{}, fmt.Errorf("transmute: --herdr conflicts with --launcher %s", out.launcher)
			}
			out.herdr = true
			out.launcher = "herdr"
			out.doExec = true
		case "--t3":
			if out.herdr || out.launcher == "herdr" || out.launcher == "terminal" {
				return handoverArgs{}, fmt.Errorf("transmute: --t3 conflicts with --launcher %s", out.launcher)
			}
			out.t3 = true
			out.launcher = "t3"
			out.doExec = true
			if !out.targetSet {
				out.target = "t3"
			}
		case "--launcher":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --launcher takes auto, herdr, terminal, or t3")
			}
			mode := strings.ToLower(strings.TrimSpace(args[i+1]))
			switch mode {
			case "auto", "herdr", "terminal", "t3":
			default:
				return handoverArgs{}, fmt.Errorf("transmute: --launcher takes auto, herdr, terminal, or t3, not %q", args[i+1])
			}
			if out.herdr && mode != "herdr" {
				return handoverArgs{}, fmt.Errorf("transmute: --herdr conflicts with --launcher %s", mode)
			}
			if out.t3 && mode != "t3" {
				return handoverArgs{}, fmt.Errorf("transmute: --t3 conflicts with --launcher %s", mode)
			}
			out.launcher = mode
			if mode == "t3" && !out.targetSet {
				out.target = "t3"
			}
			i++
		case "--mode":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --mode takes auto, research, code, or split")
			}
			rawMode := strings.ToLower(strings.TrimSpace(args[i+1]))
			normMode, merr := serve.NormalizeTransmuteMode(rawMode)
			if merr != nil {
				return handoverArgs{}, fmt.Errorf("transmute: %w", merr)
			}
			if out.mode == "split" && normMode != "split" {
				return handoverArgs{}, fmt.Errorf("transmute: --split conflicts with --mode %s", args[i+1])
			}
			out.modeExplicit = rawMode
			out.mode = normMode
			i++
		case "--split":
			if out.modeExplicit != "" && out.mode != "split" {
				return handoverArgs{}, fmt.Errorf("transmute: --split conflicts with --mode %s", out.modeExplicit)
			}
			out.mode = "split"
		case "--t3-project":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --t3-project needs a project id, name, or path")
			}
			out.t3Project = strings.TrimSpace(args[i+1])
			i++
		case "--worktree":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --worktree needs a branch, tag, or commit ref")
			}
			out.t3Worktree = strings.TrimSpace(args[i+1])
			i++
		case "--branch":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --branch needs a branch name")
			}
			out.t3Branch = strings.TrimSpace(args[i+1])
			i++
		case "--provider":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --provider needs a provider instance id")
			}
			out.t3Provider = strings.TrimSpace(args[i+1])
			i++
		case "--model":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --model needs a model slug")
			}
			out.t3Model = strings.TrimSpace(args[i+1])
			i++
		case "--title":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --title needs title text")
			}
			out.t3Title = strings.TrimSpace(args[i+1])
			i++
		case "--query":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --query needs a search phrase")
			}
			out.query = strings.TrimSpace(args[i+1])
			i++
		case "--top":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return handoverArgs{}, errors.New("transmute: --top needs a number between 1 and 5")
			}
			n, nerr := strconv.Atoi(strings.TrimSpace(args[i+1]))
			if nerr != nil || n < 1 || n > 5 {
				return handoverArgs{}, fmt.Errorf("transmute: --top must be between 1 and 5, not %q", args[i+1])
			}
			out.top = n
			out.topSet = true
			i++
		case "--json":
			out.jsonOut = true
		case "--fresh":
			out.fresh = true
		default:
			if strings.HasPrefix(args[i], "-") {
				return handoverArgs{}, unknownFlag("transmute", args[i], transmuteFlags)
			}
			if err := consumeHandoverSelector(&out, "transmute", "transmute", true, true, dir, args[i]); err != nil {
				return handoverArgs{}, err
			}
		}
	}
	if out.topSet && out.query == "" {
		return handoverArgs{}, errors.New("transmute: --top requires --query")
	}
	if out.query != "" {
		if out.prefix != "" || out.rawSelector != "" {
			return handoverArgs{}, errors.New("transmute: --query conflicts with an explicit session id")
		}
		if out.atTurn > 0 {
			return handoverArgs{}, errors.New("transmute: --query conflicts with --at-turn (select a session id first, then use <id>@T<N>)")
		}
		if !out.topSet {
			out.top = 1
		}
	}
	if err := finalizeHandoverTarget(&out, "transmute", "transmute", true); err != nil {
		return handoverArgs{}, err
	}
	return out, nil
}

func consumeCommonHandoverFlag(out *handoverArgs, cmdName string, args []string, i int) (int, error) {
	switch args[i] {
	case "--to":
		// Empty as well as absent: an empty value fell through the
		// `target != ""` gate below and printed the paste-only handoff, so
		// a scripted `--to "$AGENT"` with the variable unset read like a
		// handoff to an agent (#1647).
		if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
			return 0, fmt.Errorf("%s: --to needs an agent name: %s", cmdName, strings.Join(handoffTargets(), ", "))
		}
		out.target = args[i+1]
		out.targetSet = true
		return 1, nil
	case "--project":
		if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
			return 0, fmt.Errorf("%s: --project needs a project name", cmdName)
		}
		out.project = args[i+1]
		return 1, nil
	case "--harness":
		if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
			return 0, fmt.Errorf("%s: --harness needs a source name", cmdName)
		}
		candH := args[i+1]
		if err := checkHarness(&candH); err != nil {
			return 0, err
		}
		if out.harness != "" && !strings.EqualFold(out.harness, candH) {
			return 0, fmt.Errorf("%s: --harness %s conflicts with selector %q", cmdName, candH, out.rawSelector)
		}
		out.harness = candH
		return 1, nil
	case "--exec":
		out.doExec = true
		return 0, nil
	}
	return 0, nil
}

func consumeHandoverSelector(out *handoverArgs, cmdName, verb string, splitHarnesses, isTransmute bool, dir, rawArg string) error {
	raw := rawArg
	if splitHarnesses {
		raw = strings.TrimPrefix(strings.TrimSpace(raw), "deja://session/")
		if p0, p1, hasSlash := strings.Cut(raw, "/"); hasSlash && p0 != "" && p1 != "" {
			raw = p0 + ":" + p1
		}
	}
	if isTransmute {
		cleanSel, parsedTurn, terr := serve.ParseTransmuteTurnSelector(raw)
		if terr != nil {
			return fmt.Errorf("%s: %w", cmdName, terr)
		}
		if parsedTurn > 0 {
			if out.atTurn > 0 && out.atTurn != parsedTurn {
				return fmt.Errorf("%s: --at-turn %d conflicts with selector %q", cmdName, out.atTurn, rawArg)
			}
			out.atTurn = parsedTurn
		}
		raw = cleanSel
	}
	sel, serr := cliarg.ParseSelector(raw)
	if serr != nil {
		return idPrefixNeeded(dir, cmdName+": empty session id prefix",
			fmt.Sprintf("%s: empty session id prefix (see `deja last`, or omit the argument to %s the latest session)", cmdName, verb))
	}
	// The last one used to win, so a stray word replaced the id and
	// the refusal named it as the session that was missing (#2251).
	if out.rawSelector != "" {
		return fmt.Errorf("%s takes one id-prefix — got %q and %q", cmdName, out.rawSelector, rawArg)
	}
	out.rawSelector = sel.Clean
	if splitHarnesses && sel.Harness != "" {
		candH := sel.Harness
		if checkHarness(&candH) == nil {
			if out.harness != "" && !strings.EqualFold(out.harness, candH) {
				return fmt.Errorf("%s: --harness %s conflicts with selector %q", cmdName, out.harness, rawArg)
			}
			out.harness = candH
			out.prefix = sel.ID
			return nil
		}
	}
	out.prefix = sel.Clean
	return nil
}

func finalizeHandoverTarget(out *handoverArgs, cmdName, verb string, splitHarnesses bool) error {
	if out.target != "" {
		norm := strings.ToLower(strings.TrimSpace(out.target))
		if splitHarnesses && (norm == "t3" || norm == "t3-code" || norm == "t3code") {
			out.target = "t3"
			if out.launcher == "" || out.launcher == "auto" {
				out.launcher = "t3"
			}
		} else if canon, ok := handoffAlias[norm]; ok {
			out.target = canon
		} else if splitHarnesses {
			out.target = norm
		}
	}
	if splitHarnesses && out.launcher == "t3" && !out.targetSet {
		out.target = "t3"
	}
	if splitHarnesses && out.target == "t3" {
		if out.launcher != "" && out.launcher != "auto" && out.launcher != "t3" {
			return fmt.Errorf("%s: --to t3 conflicts with --launcher %s", cmdName, out.launcher)
		}
		out.pasteOnly = false
		return nil
	}
	out.pasteOnly = out.target == "" || handoffPasteOnly[out.target]
	if !out.pasteOnly {
		if _, ok := handoffCommand(out.target, ""); !ok {
			return fmt.Errorf("don't know how to %s to %q; targets: %s (or omit --to and paste the digest anywhere)", verb, out.target, strings.Join(handoffTargets(), ", "))
		}
	}
	if out.pasteOnly && out.doExec {
		if out.target == "" {
			return fmt.Errorf("%s --exec needs --to <agent>: %s", cmdName, strings.Join(handoffTargets(), ", "))
		}
		return fmt.Errorf("%s has no CLI prompt entry — run `deja %s --to %s` and paste the digest into a new chat", out.target, cmdName, out.target)
	}
	return nil
}

func isHandoverPathIgnored(pol policy.Policy, rawPath, project string, dirCache map[string]string) bool {
	trimmed := strings.TrimSpace(rawPath)
	cleanP := ""
	resolvedP := ""
	if trimmed != "" {
		cleanP = filepath.Clean(trimmed)
		if rp, err := filepath.EvalSymlinks(cleanP); err == nil {
			resolvedP = rp
		}
	}
	return pol.IgnoredCached(cleanP, resolvedP, project, dirCache)
}

func resolveHandoverSession(dir string, p handoverArgs, cmdName, verb string) (model.Session, error) {
	s, err := handoffSourceFilteredForCmd(dir, p.prefix, p.project, p.harness, cmdName)
	if err != nil {
		return model.Session{}, err
	}
	denyRef := p.prefix
	if denyRef == "" {
		denyRef = p.rawSelector
	}
	if denyRef == "" {
		denyRef = digest.Short(s.ID)
	}
	if sources.HarnessExcluded(s.Harness) {
		return model.Session{}, fmt.Errorf("no session matches %q", denyRef)
	}
	pol := policy.Load()
	if isHandoverPathIgnored(pol, s.Path, s.Project, nil) {
		fmt.Fprint(os.Stderr, policyHiddenNote(policy.ActivationSearch, 1))
		return model.Session{}, fmt.Errorf("no session matches %q", denyRef)
	}
	if err := denyPolicyHidden(denyRef, s, os.Stderr); err != nil {
		return model.Session{}, err
	}
	// The exclude list is a privacy control that only runs at ingest, so an
	// index built before the pattern still holds the session (#1307, #2278, #2280).
	if sources.ExcludedProject(s.Project) {
		ref := p.prefix
		if ref == "" {
			ref = digest.Short(s.ID)
		}
		return model.Session{}, fmt.Errorf("%s is in a project your exclude list covers — `deja index --rebuild` drops it from the index, or remove the pattern to %s it", ref, verb)
	}
	return s, nil
}

func runHandoff(dir string, args []string, stdout io.Writer) error {
	p, err := parseHandoffArgs(dir, args)
	if err != nil {
		return err
	}
	s, err := resolveHandoverSession(dir, p, "handoff", "hand it off")
	if err != nil {
		return err
	}
	target := p.target
	prefix := p.prefix
	pasteOnly := p.pasteOnly
	doExec := p.doExec
	// Source receipt: the user must always see WHAT is being handed off —
	// wrong-project or stale handoffs should be obvious before they land.
	age := "unknown age"
	if !s.Updated.IsZero() {
		age = humanAge(time.Since(s.Updated))
	}
	fmt.Fprintf(os.Stderr, "deja: handing off %s · %s · %s · %s\n", s.Harness, s.Project, digest.Short(s.ID), age)
	if target == "openclaw" {
		if _, note := openclawTUI(); note != "" {
			fmt.Fprintf(os.Stderr, "deja: %s\n", note)
		}
	}
	if !s.Updated.IsZero() && time.Since(s.Updated) > 7*24*time.Hour && pickedOnScreen == nil {
		// The line above already says how old; saying it again here read as
		// two warnings. One picked on the screen was picked knowing its age.
		fmt.Fprintln(os.Stderr, "deja: older than a week — `deja last` lists newer sessions to hand off")
	}
	// The quoted half carries the same frame recall does: this text becomes
	// the next agent's first prompt, and nothing else said which half of it
	// was the session's (#2866).
	digest := digest.Handoff(s, handoffBudget)
	usage.RecordDigestPolicyFrom(dir, usage.KindHandoff, digest, "", 1, rawSize([]model.Session{s}), projectsOf(s), "")
	if !doExec {
		printSanitized(stdout, digest)
		if pasteOnly {
			fmt.Fprint(os.Stderr, pasteOnlyFooter(prefix))
		} else {
			argv, _ := handoffCommand(target, "")
			head := make([]string, 0, len(argv))
			for _, a := range argv {
				if a != "" {
					head = append(head, a)
				}
			}
			fmt.Fprintf(os.Stderr, "\nhand it off:\n  %s \"$(deja handoff --to %s%s)\"\nor run it now: deja handoff --to %s%s --exec\n",
				strings.Join(head, " "), target, prefixArg(prefix), target, prefixArg(prefix))
		}
		if tip := cliStarTip(dir, 15); tip != "" {
			fmt.Fprintln(os.Stderr, strings.TrimSpace(tip))
		}
		return nil
	}
	argv, _ := handoffArgv(target, digest)
	if _, err := exec.LookPath(argv[0]); err != nil {
		return fmt.Errorf("handoff: %s is not installed (looked for %q in PATH)", target, argv[0])
	}
	return execInteractive("", argv)
}

// handoffArgv is the command that opens the target with this digest as its
// first prompt. One seam, so the sanitising below cannot be wired past: the
// exec path used to build the argv from the raw digest a few lines from the
// printed path that sanitised it.
func handoffArgv(target, digest string) ([]string, bool) {
	return handoffCommand(target, handoffPrompt(digest))
}

// handoffPrompt is the digest as it leaves for another agent's command line.
//
// The printed handoff has always gone through printSanitized — secrets
// redacted, bidi and zero-width characters stripped — and --exec passed the
// digest raw, so one session left this machine clean when pasted and unclean
// when handed over directly. The two differ in how the text leaves, not in
// what it is.
//
// The leading-dash guard rides here too: a prompt can never start with "-"
// today, but a future digest change must not be able to turn the prompt into
// a flag for the target.
func handoffPrompt(digest string) string {
	redacted, _ := redact.Text(digest)
	out := stripBidiAndInvisible(redacted)
	if strings.HasPrefix(out, "-") {
		out = " " + out
	}
	return out
}

func humanAge(d time.Duration) string {
	switch {
	case d < 0:
		// A timestamp ahead of the clock. Transcripts carry whatever time the
		// machine that wrote them had, and a store synced from a machine whose
		// clock runs fast brings that here — measured as "-576000m old" on a
		// session dated a year ahead, since every negative duration fell into
		// the minutes branch. The receipt exists for the reader to sanity-check
		// what is being handed off, so it says what it knows rather than a
		// number that cannot be true.
		return "unknown age"
	case d < time.Hour:
		return fmt.Sprintf("%dm old", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh old", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd old", int(d.Hours()/24))
	}
}

func prefixArg(prefix string) string {
	if prefix == "" {
		return ""
	}
	return " " + prefix
}

func handoverGerund(cmdName string) string {
	if cmdName == "transmute" {
		return "transmuting"
	}
	return "handing off"
}

// handoffSourceFiltered resolves the handed-off session, narrowing prefix or
// latest-session lookup by optional --project and --harness filters.
func handoffSourceFiltered(dir, prefix, project, harness string) (model.Session, error) {
	return handoffSourceFilteredForCmd(dir, prefix, project, harness, "handoff")
}

func handoffSourceFilteredForCmd(dir, prefix, project, harness, cmdName string) (model.Session, error) {
	if cmdName == "" {
		cmdName = "handoff"
	}
	if project == "" && harness == "" {
		return handoffSourceForCmd(dir, prefix, cmdName)
	}
	picked := pickedOnScreen != nil && prefix == pickedOnScreen.ID
	if !picked {
		if err := index.Ensure(dir, "", false, os.Stderr); err != nil {
			return model.Session{}, err
		}
	}
	var scope []string
	explicitProject := project != ""
	if explicitProject {
		scope = howScope("", project, false)
	} else {
		scope = howScope(howCwd(), "", false)
	}
	if prefix != "" {
		s, ok, err := index.FindByPrefixIn(dir, prefix, harness)
		if !picked && harness == "" {
			noteAmbiguousPrefix(dir, prefix, handoverGerund(cmdName))
		}
		if err != nil {
			return model.Session{}, err
		}
		if !ok {
			return model.Session{}, noSessionMatches(dir, prefix)
		}
		if explicitProject && !handoffMatchesScope(s.Project, scope, true) {
			return model.Session{}, fmt.Errorf("%s: session %s is in project %q, not %q", cmdName, s.ID, s.Project, project)
		}
		return s, nil
	}
	metas, err := index.AllMetaShared(dir)
	if err != nil {
		return model.Session{}, err
	}
	pol := policy.Load()
	dirCache := make(map[string]string, 8)
	hidden := map[string]bool{}
	var hiddenNewest time.Time
	var eligible []index.SessionMeta
	for _, m := range metas {
		if !isHandoverMeta(m) {
			continue
		}
		if sources.HarnessExcluded(m.Harness) || isHandoverPathIgnored(pol, m.Path, m.Project, dirCache) {
			continue
		}
		if !explicitProject && m.IsImported() {
			continue
		}
		if harness != "" && m.Harness != harness {
			continue
		}
		if !handoffMatchesScope(m.Project, scope, explicitProject) {
			continue
		}
		if !pol.Allows(policy.ActivationSearch, m.Project) {
			hidden[m.Key()] = true
			if m.Updated.After(hiddenNewest) {
				hiddenNewest = m.Updated
			}
			continue
		}
		eligible = append(eligible, m)
	}
	for len(eligible) > 0 {
		bestIdx := 0
		for i := 1; i < len(eligible); i++ {
			m := eligible[i]
			b := eligible[bestIdx]
			if m.Updated.After(b.Updated) || (m.Updated.Equal(b.Updated) && m.ID > b.ID) {
				bestIdx = i
			}
		}
		cand := eligible[bestIdx]
		eligible = append(eligible[:bestIdx], eligible[bestIdx+1:]...)
		if s, ok, ferr := index.FindByIdentity(dir, cand.Harness, cand.ID); ferr == nil && ok && isHandoverSession(s) {
			if hiddenNewest.After(s.Updated) {
				fmt.Fprintf(os.Stderr, "deja: newer work in this project is withheld by the trust policy (%s: %s) — this is the newest session it allows\n",
					policy.ActivationSearch, pol.Describe(policy.ActivationSearch))
			}
			return s, nil
		}
	}
	if len(hidden) > 0 {
		return model.Session{}, errors.New(strings.TrimPrefix(policyHiddenNote(policy.ActivationSearch, len(hidden)), "deja: "))
	}
	if explicitProject && harness != "" {
		return model.Session{}, fmt.Errorf("no %s session indexed for project %q — run `deja last --harness %s` to pick by id", harness, project, harness)
	}
	if explicitProject {
		return model.Session{}, fmt.Errorf("no session indexed for project %q — run `deja last` to pick by id", project)
	}
	return model.Session{}, fmt.Errorf("no %s session indexed for this project — run `deja last --harness %s` to pick by id", harness, harness)
}

func handoffMatchesScope(sessProject string, scope []string, explicitProject bool) bool {
	if len(scope) == 0 {
		return true
	}
	for _, name := range scope {
		if index.ProjectInScopeStrict(sessProject, name) || (explicitProject && howProjectMatches(sessProject, []string{name})) {
			return true
		}
	}
	return false
}

// handoffSource resolves the session being handed off: an explicit id-prefix,
// or the newest indexed session for the project in the current directory.
func handoffSource(dir, prefix string) (model.Session, error) {
	return handoffSourceForCmd(dir, prefix, "handoff")
}

func handoffSourceForCmd(dir, prefix, cmdName string) (model.Session, error) {
	if cmdName == "" {
		cmdName = "handoff"
	}
	picked := pickedOnScreen != nil && prefix == pickedOnScreen.ID
	if !picked {
		if err := index.Ensure(dir, "", false, os.Stderr); err != nil {
			return model.Session{}, err
		}
	}
	if prefix != "" {
		s, ok, err := findByPrefix(dir, prefix)
		if !picked {
			noteAmbiguousPrefix(dir, prefix, handoverGerund(cmdName))
		}
		if err != nil {
			return model.Session{}, err
		}
		if !ok {
			return model.Session{}, noSessionMatches(dir, prefix)
		}
		return s, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return model.Session{}, err
	}
	var newest model.Session
	distinct := map[string]bool{}
	// By session, not by pass: a directory yields several project-name
	// candidates and the same session answers to more than one of them, so
	// counting per pass told the reader the rule hides more than the project
	// holds (#981).
	hidden := map[string]bool{}
	// Newest of the withheld ones, so the pick can say it is not the latest
	// work in this project rather than handing over older work in silence.
	var hiddenNewest time.Time
	for _, name := range digest.ProjectNameCandidates(cwd) {
		// More than the three handed on: notes are skipped below, and a few
		// `deja remember` calls in a row outnumbered them.
		ss, err := index.RecentInProject(dir, name, 10)
		if err != nil || len(ss) == 0 {
			continue
		}
		// Nobody named this session — deja is choosing it, which is what a
		// listing does and what a listing filters (#937). Without this the
		// pick landed on a session the rule keeps out of recall and packaged
		// its content for another agent (#953).
		// Synced work is offered by recall under the looser rule, but handing
		// it to another agent on a directory-name match is a different act:
		// from a directory named api, the newest match was a teammate's
		// clients/acme/api (#2347).
		// A note from `deja remember` or `promote` is filed under the project
		// too, and is newer than the work it records: picked here, it was
		// handed off as the session, with the note as its objective.
		pol := policy.Load()
		dirCache := make(map[string]string, 8)
		var own []model.Session
		for _, s := range ss {
			if !isHandoverSession(s) {
				continue
			}
			if sources.HarnessExcluded(s.Harness) || isHandoverPathIgnored(pol, s.Path, s.Project, dirCache) {
				continue
			}
			if index.ProjectInScopeStrict(s.Project, name) {
				own = append(own, s)
			}
		}
		ss = own
		kept, _ := policyFilterSessionsCounted(policy.ActivationSearch, ss)
		keptKeys := map[string]bool{}
		for _, k := range kept {
			keptKeys[k.Key()] = true
		}
		for _, s := range ss {
			if !keptKeys[s.Key()] {
				hidden[s.Key()] = true
				if s.Updated.After(hiddenNewest) {
					hiddenNewest = s.Updated
				}
			}
		}
		if len(kept) == 0 {
			continue
		}
		distinct[kept[0].Key()] = true
		if kept[0].Updated.After(newest.Updated) {
			newest = kept[0]
		}
	}
	if newest.ID == "" {
		if len(hidden) > 0 {
			return model.Session{}, errors.New(strings.TrimPrefix(policyHiddenNote(policy.ActivationSearch, len(hidden)), "deja: "))
		}
		return model.Session{}, idPrefixNeeded(dir, cmdName+" needs a session to package", "no indexed sessions for this project — pass a session id-prefix (see `deja last`)")
	}
	// The pick is deja's, and a rule that removed newer work from the choice
	// changes what the pick means: handing over a month-old session while
	// today's is withheld looked exactly like a project nobody has touched
	// since (#1013).
	if hiddenNewest.After(newest.Updated) {
		fmt.Fprintf(os.Stderr, "deja: newer work in this project is withheld by the trust policy (%s: %s) — this is the newest session it allows\n",
			policy.ActivationSearch, policy.Load().Describe(policy.ActivationSearch))
	}
	if len(distinct) > 1 {
		fmt.Fprintf(os.Stderr, "deja: %d different sessions match this directory's project names — picked the newest; pass an id-prefix to choose (see `deja last`)\n", len(distinct))
	}
	return newest, nil
}

// handoffCommand maps a target agent to the argv that opens it with an
// initial prompt. Prompt is passed as a single argv element — no shell.
func handoffCommand(target, prompt string) ([]string, bool) {
	switch target {
	case "claude":
		return []string{"claude", prompt}, true
	case "codex":
		return []string{"codex", prompt}, true
	case "opencode":
		return []string{"opencode", "--prompt", prompt}, true
	case "gemini":
		return []string{"gemini", "-i", prompt}, true
	case "qwen":
		return []string{"qwen", "-i", prompt}, true
	case "gigacode":
		return []string{"gigacode", "-i", prompt}, true
	case "aider":
		return []string{"aider", "--message", prompt}, true
	case "pi":
		return []string{"pi", prompt}, true
	case "senpi":
		// Same shape as pi's — a bare prompt argument, from its own usage line
		// (`senpi [options] [--] [@files...] [messages...]`), measured on a
		// live install (#3670).
		return []string{"senpi", prompt}, true
	case "omp":
		return []string{"omp", prompt}, true
	case "amp":
		// Amp's execute mode: it takes the prompt as the flag's value and
		// prints the last assistant message.
		return []string{"amp", "-x", prompt}, true
	case "prime":
		// prime-agent takes the message as its trailing argument, and --print
		// answers once and exits.
		return []string{"prime-agent", "--print", prompt}, true
	case "grok":
		return []string{"grok", prompt}, true
	case "crush":
		// `crush run` answers once and exits; the bare command opens the TUI.
		return []string{"crush", "run", prompt}, true
	case "cursor":
		return []string{"cursor-agent", prompt}, true
	case "copilot":
		// -i starts the interactive session and runs the prompt in it; -p
		// answered once and exited (1.0.79 --help).
		return []string{"copilot", "-i", prompt}, true
	case "copilot-chat":
		// Opens VS Code's chat in agent mode with the prompt (1.140.0
		// `code chat --help`: `code chat [options] [prompt]`).
		return []string{"code", "chat", "-m", "agent", prompt}, true
	case "kilocode":
		// The TUI's own option, "prompt to use" (kilo 7.8.8 --help).
		return []string{"kilo", "--prompt", prompt}, true
	case "mimo":
		return []string{"mimo", "--prompt", prompt}, true
	case "omnigent":
		return []string{"omnigent", "run", "--prompt", prompt}, true
	case "orca":
		return []string{"orca", prompt}, true
	case "continue":
		// `cn [options] [command] [prompt]` starts an interactive session with
		// the prompt (1.5.47).
		return []string{"cn", prompt}, true
	case "commandcode":
		// `cmd "message"` starts with an initial message (1.77.0); on Windows
		// the bin is cmdc, as for resume.
		bin := "cmd"
		if runtime.GOOS == "windows" {
			bin = "cmdc"
		}
		return []string{bin, prompt}, true
	case "codebuddy":
		// Interactive by default, prompt as the trailing argument (2.161.4).
		return []string{"codebuddy", prompt}, true
	case "trae":
		// `traecli [OPTIONS] [PROMPT]` (0.207.1); traex is the name resume
		// prints too.
		return []string{"traex", prompt}, true
	case "muse":
		// `muse exec "<prompt>"` runs one task and exits (1.4.2, #4709).
		return []string{"muse", "exec", prompt}, true
	case "mcode":
		// The MiniMax Code CLI takes the prompt as its argument and starts the
		// TUI with it (mcode [options] [prompt]).
		return []string{"mcode", prompt}, true
	case "kiro":
		// `kiro-cli chat [INPUT]`, "the first question to ask" (2.22.0).
		return []string{"kiro-cli", "chat", prompt}, true
	case "gjc":
		// Interactive mode with an initial prompt (0.18.7 cli-main.ts).
		return []string{"gjc", prompt}, true
	case "kimchi":
		// `kimchi [options] [@files…] [messages…]` launches the harness with
		// the messages (0.1.99).
		return []string{"kimchi", prompt}, true
	case "codewhale":
		// "[PROMPT] Initial prompt to submit in the interactive TUI" (0.10.0).
		return []string{"codewhale", prompt}, true
	case "junie":
		// `junie <task>` runs the task and exits (3110.7).
		return []string{"junie", prompt}, true
	case "hermes":
		// `hermes chat -q` is a single query, the only prompt entry (0.17.0).
		return []string{"hermes", "chat", "-q", prompt}, true
	case "openclaw":
		// The TUI; --message is sent after it connects (2026.7.1-2). The
		// gateway's when one answers, so the plugin and hooks run (#5337).
		sub, _ := openclawTUI()
		return []string{"openclaw", sub, "--message", prompt}, true
	case "deepseek":
		// The headless profile answers one task and exits (dsh 0.1.1-rc.2).
		return []string{"dsh", "--profile", "headless", prompt}, true
	case "reasonix":
		// `reasonix run <task>` (2.30.0); the TUI takes no prompt.
		return []string{"reasonix", "run", prompt}, true
	case "zcode":
		// `zcode -p <text>` runs one prompt without the TUI, the only prompt
		// entry (zcode-app-cli 3.14.4).
		return []string{"zcode", "-p", prompt}, true
	case "cline":
		// The CLI runs the extension headlessly and takes the prompt as its
		// argument; verified by running one.
		return []string{"cline", prompt}, true
	case "goose":
		return []string{"goose", "run", "-t", prompt}, true
	case "kimi":
		return []string{"kimi", "-p", prompt}, true
	case "antigravity":
		// Antigravity's CLI is `agy`; -i seeds a prompt into an interactive session.
		return []string{"agy", "-i", prompt}, true
	case "devin":
		// Devin CLI's one-shot mode: -p prints an answer and exits.
		return []string{"devin", "-p", prompt}, true
	case "clawcode":
		return []string{"claw", "-p", prompt}, true
	case "ante":
		return []string{"ante", "-p", prompt}, true
	default:
		return nil, false
	}
}

// handoffAlias lets a target be spelled the way its own CLI is invoked.
var handoffAlias = map[string]string{
	"agy": "antigravity", "kilo": "kilocode", "mimocode": "mimo", "cn": "continue", "cmd": "commandcode",
	"cmdc": "commandcode", "traex": "trae", "traecli": "trae", "kiro-cli": "kiro",
	"dsh": "deepseek", "code": "copilot-chat", "vscode": "copilot-chat", "claw": "clawcode",
	"claw-code": "clawcode",
}

// handoffPasteOnly mirrors the registry's `handoff: paste` entries; the
// capability drift test keeps the two in sync.
// Roo, Zed, Cherry Studio, JetBrains AI Assistant and Windsurf run the agent
// inside the app, so there is no command line to hand a prompt to.
var handoffPasteOnly = map[string]bool{"codearts": true, "doubao": true, "roo": true, "cherrystudio": true, "zed": true, "jetbrains": true, "windsurf": true, "qoder": true, "teleagent": true, "ai-mode": true, "gemini-web": true, "carve": true}

// pasteOnlyFooter ends a handoff printed for pasting. It named all of
// handoffTargets inline, a four-line wall at 80 columns; the agents a reader
// can actually open here are the ones whose command is on PATH.
func pasteOnlyFooter(prefix string) string {
	return pasteOnlyFooterForCmd("handoff", prefix)
}

func pasteOnlyFooterForCmd(cmdName, prefix string) string {
	if cmdName == "" {
		cmdName = "handoff"
	}
	var found []string
	for _, t := range handoffTargets() {
		if handoffPasteOnly[t] {
			continue
		}
		argv, ok := handoffCommand(t, "")
		if !ok || len(argv) == 0 {
			continue
		}
		if _, err := exec.LookPath(argv[0]); err == nil {
			found = append(found, t)
		}
	}
	if len(found) == 0 {
		return fmt.Sprintf("\npaste this into a new chat — `deja %s --help` names the agents it can open directly\n", cmdName)
	}
	const shown = 3
	var b strings.Builder
	b.WriteString("\npaste this into a new chat, or open it in an agent found here:\n")
	for i, t := range found {
		if i == shown {
			width := printableWidth(os.Stderr)
			if width <= 0 {
				width = 76
			}
			more := fmt.Sprintf("(%d more: %s)", len(found)-shown, strings.Join(found[shown:], ", "))
			for line := range strings.SplitSeq(wrapProse(more, width-2), "\n") {
				b.WriteString("  " + line + "\n")
			}
			break
		}
		fmt.Fprintf(&b, "  deja %s --to %s%s --exec\n", cmdName, t, prefixArg(prefix))
	}
	return b.String()
}

func handoffTargets() []string {
	return []string{"claude", "codex", "opencode", "cursor", "copilot", "copilot-chat", "gemini", "qwen", "gigacode", "antigravity", "aider", "pi", "senpi", "omp", "amp", "prime", "grok", "cline", "goose", "kimi", "crush",
		"kilocode", "mimo", "omnigent", "orca", "continue", "commandcode", "codebuddy", "trae", "muse", "kiro", "gjc", "kimchi", "codewhale", "junie", "hermes", "openclaw", "deepseek", "reasonix", "zcode", "devin",
		"mcode", "clawcode", "ante"}
}
