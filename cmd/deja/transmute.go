package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/cliarg"
	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/proc"
	"github.com/vshulcz/deja-vu/internal/serve"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
)

type transmuteExecSpec struct {
	Target  string
	Argv    []string
	WorkDir string
}

var transmuteExecRunner = defaultTransmuteExecRunner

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
	c := proc.InteractiveCommandContext(context.Background(), argv[0], argv[1:]...)
	if spec.WorkDir != "" {
		c.Dir = spec.WorkDir
	}
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

// runTransmute packages any indexed session (notably .crv gemini-web / ai-mode
// threads and cross-harness sessions) into a compact IR continuation seed with
// spine + verbatim tail + direct transcript file pointer, defaulting --to
// antigravity (`agy -i`).
func runTransmute(dir string, args []string, stdout io.Writer) error {
	target := "antigravity"
	targetSet := false
	project := ""
	harness := ""
	prefix := ""
	rawSelector := ""
	doExec := false

	args = splitKnownValueFlags(args, "--to", "--project", "--harness")
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--to":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("transmute: --to needs an agent name: %s", strings.Join(handoffTargets(), ", "))
			}
			target = strings.TrimSpace(args[i+1])
			targetSet = true
			i++
		case "--project":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return errors.New("transmute: --project needs a project name")
			}
			project = args[i+1]
			i++
		case "--harness":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return errors.New("transmute: --harness needs a source name")
			}
			harness = args[i+1]
			if err := checkHarness(&harness); err != nil {
				return err
			}
			i++
		case "--exec":
			doExec = true
		default:
			if strings.HasPrefix(args[i], "-") {
				return unknownFlag("transmute", args[i], transmuteFlags)
			}
			cleaned := strings.TrimPrefix(strings.TrimSpace(args[i]), "deja://session/")
			if strings.Contains(cleaned, "/") {
				parts := strings.SplitN(cleaned, "/", 2)
				if parts[0] != "" && parts[1] != "" {
					cleaned = parts[0] + ":" + parts[1]
				}
			}
			sel, serr := cliarg.ParseSelector(cleaned)
			if serr != nil {
				return idPrefixNeeded(dir, "transmute: empty session id prefix",
					"transmute: empty session id prefix (see `deja last`, or omit the argument to transmute the latest session)")
			}
			if rawSelector != "" {
				return fmt.Errorf("transmute takes one id-prefix — got %q and %q", rawSelector, args[i])
			}
			rawSelector = sel.Clean
			if sel.Harness != "" && harness == "" {
				candH := sel.Harness
				if checkHarness(&candH) == nil {
					harness = candH
					prefix = sel.ID
					continue
				}
			}
			prefix = sel.Clean
		}
	}

	target = strings.ToLower(strings.TrimSpace(target))
	if canon, ok := handoffAlias[target]; ok {
		target = canon
	}
	pasteOnly := handoffPasteOnly[target]
	if !pasteOnly {
		if _, ok := handoffCommand(target, ""); !ok {
			return fmt.Errorf("don't know how to transmute to %q; targets: %s", target, strings.Join(handoffTargets(), ", "))
		}
	}
	if pasteOnly && doExec {
		return fmt.Errorf("%s has no CLI prompt entry — run `deja transmute --to %s` and paste the seed into a new chat", target, target)
	}

	s, err := handoffSourceFiltered(dir, prefix, project, harness)
	if err != nil {
		return err
	}
	denyRef := prefix
	if denyRef == "" {
		denyRef = rawSelector
	}
	if err := denyPolicyHidden(denyRef, s, os.Stderr); err != nil {
		return err
	}
	if sources.ExcludedProject(s.Project) {
		return fmt.Errorf("%s is in a project your exclude list covers — `deja index --rebuild` drops it from the index, or remove the pattern to transmute it", digest.Short(s.ID))
	}

	age := "unknown age"
	if !s.Updated.IsZero() {
		age = humanAge(time.Since(s.Updated))
	}
	projLabel := s.Project
	if projLabel == "" {
		projLabel = s.Harness
	}
	fmt.Fprintf(os.Stderr, "deja: transmuting %s · %s · %s -> %s (%s)\n", s.Harness, projLabel, digest.Short(s.ID), target, age)
	if target == "openclaw" {
		if _, note := openclawTUI(); note != "" {
			fmt.Fprintf(os.Stderr, "deja: %s\n", note)
		}
	}

	seed := serve.BuildTransmuteSeed(s, serve.TransmuteOptions{Target: target})
	usage.RecordDigestPolicyFrom(dir, usage.KindHandoff, seed, "", 1, rawSize([]model.Session{s}), projectsOf(s), "")

	if !doExec {
		printSanitized(stdout, seed)
		selArg := rawSelector
		if selArg == "" && prefix != "" {
			selArg = prefix
		}
		toFlag := ""
		if targetSet && target != "antigravity" {
			toFlag = " --to " + target
		}
		if pasteOnly {
			fmt.Fprint(os.Stderr, pasteOnlyFooter(selArg))
		} else {
			argv, _ := handoffCommand(target, "")
			head := make([]string, 0, len(argv))
			for _, a := range argv {
				if a != "" {
					head = append(head, a)
				}
			}
			fmt.Fprintf(os.Stderr, "\ncontinue it in %s:\n  %s \"$(deja transmute%s%s)\"\nor run it now: deja transmute%s%s --exec\n",
				target, strings.Join(head, " "), toFlag, prefixArg(selArg), toFlag, prefixArg(selArg))
		}
		return nil
	}

	argv, ok := handoffArgv(target, seed)
	if !ok || len(argv) == 0 {
		return fmt.Errorf("don't know how to transmute to %q", target)
	}
	return transmuteExecRunner(transmuteExecSpec{
		Target:  target,
		Argv:    argv,
		WorkDir: transmuteWorkDir(s),
	})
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
	return ""
}
