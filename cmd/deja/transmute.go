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

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/proc"
	"github.com/vshulcz/deja-vu/internal/serve"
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
	p, err := parseHandoverArgs("transmute", "antigravity", "transmute", transmuteFlags, true, dir, args)
	if err != nil {
		return err
	}
	s, err := resolveHandoverSession(dir, p, "transmute", "transmute")
	if err != nil {
		return err
	}
	if s.IsPromotedNote() || strings.EqualFold(s.Harness, model.NotesHarness) {
		return errors.New("transmute: promoted notes cannot be transmuted as sessions")
	}

	age := "unknown age"
	if !s.Updated.IsZero() {
		age = humanAge(time.Since(s.Updated))
	}
	projLabel := s.Project
	if projLabel == "" {
		projLabel = s.Harness
	}
	fmt.Fprintf(os.Stderr, "deja: transmuting %s · %s · %s -> %s (%s)\n", s.Harness, projLabel, digest.Short(s.ID), p.target, age)
	if p.target == "openclaw" {
		if _, note := openclawTUI(); note != "" {
			fmt.Fprintf(os.Stderr, "deja: %s\n", note)
		}
	}

	seed := serve.BuildTransmuteSeed(s, serve.TransmuteOptions{Target: p.target})
	usage.RecordDigestPolicyFrom(dir, usage.KindHandoff, seed, "", 1, rawSize([]model.Session{s}), projectsOf(s), "")

	if !p.doExec {
		printSanitized(stdout, seed)
		selArg := p.rawSelector
		if selArg == "" && p.prefix != "" {
			selArg = p.prefix
		}
		toFlag := ""
		if p.targetSet && p.target != "antigravity" {
			toFlag = " --to " + p.target
		}
		if p.pasteOnly {
			fmt.Fprint(os.Stderr, pasteOnlyFooterForCmd("transmute", selArg))
		} else {
			argv, _ := handoffCommand(p.target, "")
			head := make([]string, 0, len(argv))
			for _, a := range argv {
				if a != "" {
					head = append(head, a)
				}
			}
			fmt.Fprintf(os.Stderr, "\ncontinue it in %s:\n  %s \"$(deja transmute%s%s)\"\nor run it now: deja transmute%s%s --exec\n",
				p.target, strings.Join(head, " "), toFlag, prefixArg(selArg), toFlag, prefixArg(selArg))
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
	if wd := serve.ResolveSessionWorkDir(s.Path, s.Project); wd != "" {
		return wd
	}
	return ""
}
