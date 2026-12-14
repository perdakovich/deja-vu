package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/usage"
)

var inspectFlags = []string{
	"--view", "--role", "--filter", "--tool", "--fields",
	"--cursor", "--offset", "--limit", "--max-chars", "--full", "--fresh",
	"--harness", "--project", "--json",
}

var inspectEnsureForCLIRead = func(dir string, fresh bool, stderr io.Writer) error {
	if fresh {
		defer index.AllowBuild()()
	}
	return index.Ensure(dir, "", false, stderr)
}

func runInspect(dir string, args []string, stdout io.Writer) error {
	if !search.ColorOK(stdout) || slices.Contains(args, "--json") {
		if handled, err := tryDaemonCLI(dir, howCwd(), "inspect", args, "", stdout, os.Stderr); handled {
			return err
		}
	}
	return runInspectIO(dir, howCwd(), args, stdout, os.Stderr)
}

func runInspectIO(dir, _ string, args []string, stdout, stderr io.Writer) error {
	var target string
	view := "session"
	cursor := ""
	filter := ""
	role := ""
	tool := ""
	fields := ""
	harness := ""
	project := ""
	limit := 0
	maxChars := 0
	full := false
	fresh := false
	asJSON := false

	args = splitKnownValueFlags(args, "--view", "--role", "--filter", "--tool", "--fields", "--cursor", "--offset", "--limit", "--max-chars", "--harness", "--project")
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--json":
			asJSON = true
		case "--full":
			full = true
		case "--fresh":
			fresh = true
		case "--project":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("inspect: --project needs value")
			}
			i++
			project = args[i]
		case "--view", "-v":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("inspect: --view needs value")
			}
			i++
			view = args[i]
		case "--filter", "-f":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("inspect: --filter needs value")
			}
			i++
			filter = args[i]
		case "--role", "-r":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("inspect: --role needs value")
			}
			i++
			role = args[i]
		case "--tool":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("inspect: --tool needs value")
			}
			i++
			tool = args[i]
		case "--fields":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("inspect: --fields needs value")
			}
			i++
			fields = args[i]
		case "--cursor", "-c", "--offset":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("inspect: %s needs value", a)
			}
			i++
			cursor = args[i]
		case "--harness":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("inspect: --harness needs value")
			}
			i++
			harness = args[i]
		case "--limit", "-n":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("inspect: --limit needs value")
			}
			i++
			n, parseErr := strconv.Atoi(args[i])
			if parseErr != nil || n < 1 {
				return fmt.Errorf("inspect: invalid --limit %q", args[i])
			}
			limit = n
		case "--max-chars":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("inspect: --max-chars needs value")
			}
			i++
			n, parseErr := strconv.Atoi(args[i])
			if parseErr != nil || n < 1 {
				return fmt.Errorf("inspect: invalid --max-chars %q", args[i])
			}
			maxChars = n
		default:
			if strings.HasPrefix(a, "-") {
				return unknownFlag("inspect", a, inspectFlags)
			}
			if target == "" {
				target = a
			} else {
				return fmt.Errorf("inspect: unexpected extra argument %q", a)
			}
		}
	}

	if strings.TrimSpace(target) == "" {
		return usageError("inspect")
	}
	if inspect.CanonicalView(view) == "" {
		return fmt.Errorf("unknown view %q: must be one of session, state, spine, compactions, timeline, lineage, resources, effects", view)
	}
	if chkErr := checkHarness(&harness); chkErr != nil {
		return chkErr
	}
	if chkErr := checkRole(role); chkErr != nil {
		return chkErr
	}
	if gp := strings.TrimSpace(project); gp != "" {
		if search.IsGlobalProject(gp) {
			gp = "*"
		}
		if accErr := checkCLIAccess(dir, "read", gp); accErr != nil {
			return accErr
		}
	}
	if harness != "" && !strings.Contains(target, ":") && !strings.HasPrefix(target, "deja://") {
		target = model.SessionKey(harness, target)
	}

	tty := search.ColorOK(stdout)
	effLimit := limit
	if effLimit <= 0 && !asJSON && !tty {
		switch strings.ToLower(strings.TrimSpace(view)) {
		case "spine", "dialogue", "chat", "lineage":
			effLimit = 20
		case "timeline", "effects":
			effLimit = 25
		}
	}

	runCursor := cursor
	runLimit := effLimit
	if inspect.CanonicalView(view) == "lineage" {
		runCursor = ""
		runLimit = 0
	}
	opts := inspect.Options{
		Target:     target,
		View:       view,
		Cursor:     runCursor,
		Limit:      runLimit,
		Filter:     filter,
		Role:       role,
		Tool:       tool,
		Fields:     fields,
		Full:       full,
		MaxChars:   maxChars,
		Activation: policy.ActivationInspect,
	}
	var (
		resp   inspect.Response
		runErr error
	)
	if fresh {
		_ = inspectEnsureForCLIRead(dir, true, stderr)
		resp, runErr = inspect.Run(dir, opts)
	} else {
		resp, runErr = inspect.Run(dir, opts)
		if errors.Is(runErr, inspect.ErrSessionNotFound) {
			_ = inspectEnsureForCLIRead(dir, false, stderr)
			resp, runErr = inspect.Run(dir, opts)
		}
	}
	if runErr != nil {
		return runErr
	}

	// #6071: enforce AllowsClientProject on the resolved session's project even
	// when inspect was invoked by bare session ID without --project.
	pol := policy.Load()
	clientName := cliClientName()
	if !clientAllowsProjectStrict(pol, clientName, resp.Target.Project) {
		targetProj := resp.Target.Project
		if targetProj == "" {
			targetProj = "*"
		}
		if accErr := checkCLIAccess(dir, "read", targetProj); accErr != nil {
			return accErr
		}
		return fmt.Errorf("client not permitted to read project %q", resp.Target.Project)
	}
	if p := strings.TrimSpace(project); p != "" && !search.IsGlobalProject(p) {
		if !inspectMatchesRequestedProject(resp.Target.Project, p) {
			return fmt.Errorf("no session matching %q in project %q", target, p)
		}
	}
	filterInspectResponseForClient(dir, &resp, pol, policy.ActivationInspect, clientName, cursor, effLimit)

	var ids []string
	if resp.Target.ID != "" {
		ids = []string{resp.Target.ID}
	}
	var projects []string
	if resp.Target.Project != "" {
		projects = []string{resp.Target.Project}
	}

	if asJSON {
		b, marshalErr := json.MarshalIndent(resp, "", "  ")
		if marshalErr != nil {
			return marshalErr
		}
		out := string(b) + "\n"
		fmt.Fprint(stdout, out)
		usage.RecordServedFromInto(dir, "inspect", out, "cli", 1, 0, ids, projects, policy.Load().Describe(policy.ActivationInspect))
		return nil
	}

	var buf strings.Builder
	formatInspectTextMode(&buf, resp, tty, full, maxChars)
	out := buf.String()
	fmt.Fprint(stdout, out)
	usage.RecordServedFromInto(dir, "inspect", out, "cli", 1, 0, ids, projects, policy.Load().Describe(policy.ActivationInspect))
	return nil
}

func formatInspectTextMode(w io.Writer, resp inspect.Response, tty, full bool, maxChars int) {
	fmt.Fprintf(w, "Target:       %s:%s\n", search.SafeLine(resp.Target.Harness), search.SafeLine(resp.Target.ID))
	fmt.Fprintf(w, "View:         %s\n", search.SafeLine(resp.View))
	fmt.Fprintf(w, "Completeness: %s\n", search.SafeLine(resp.Completeness))
	if resp.SourceCoverage.LogFile != "" {
		fmt.Fprintf(w, "Source:       %s (%d events)\n", search.SafePath(resp.SourceCoverage.LogFile), resp.SourceCoverage.TotalEvents)
	}
	if resp.Completeness == inspect.CompletenessUnknown && resp.Notice != "" {
		fmt.Fprintf(w, "Notice:       %s\n", search.SafeLine(resp.Notice))
		return
	}
	fmt.Fprintln(w)

	maxTurnRunes := 0
	if full {
		maxTurnRunes = 0
	} else if maxChars > 0 {
		maxTurnRunes = maxChars
	} else if !tty {
		maxTurnRunes = 1200
	}

	switch resp.View {
	case "session":
		if s := resp.Session; s != nil {
			if s.Title != "" {
				fmt.Fprintf(w, "Title:        %s\n", search.SafeLine(s.Title))
			}
			if !s.CreatedAt.IsZero() {
				fmt.Fprintf(w, "Created:      %s\n", s.CreatedAt.Format("2006-01-02 15:04:05"))
			}
			if s.UpdatedAt != nil && !s.UpdatedAt.IsZero() && !s.UpdatedAt.Equal(s.CreatedAt) {
				fmt.Fprintf(w, "Updated:      %s\n", s.UpdatedAt.Format("2006-01-02 15:04:05"))
			}
			if s.Project != "" {
				fmt.Fprintf(w, "Project:      %s\n", search.SafeLine(s.Project))
			}
			if s.ParentSession != "" {
				fmt.Fprintf(w, "Parent:       %s\n", search.SafeLine(s.ParentSession))
			}
			if s.Kind != "" {
				fmt.Fprintf(w, "Kind:         %s\n", search.SafeLine(s.Kind))
			}
			if s.AgentPreset != "" {
				fmt.Fprintf(w, "Agent:        %s\n", search.SafeLine(s.AgentPreset))
			}
			if s.Model != nil && s.Model.ID != "" {
				mLabel := s.Model.ID
				if s.Model.Provider != "" {
					mLabel = s.Model.Provider + "/" + mLabel
				}
				fmt.Fprintf(w, "Model:        %s\n", search.SafeLine(mLabel))
			}
			if s.Tokens != nil {
				fmt.Fprintf(w, "Tokens:       in=%d out=%d reasoning=%d cache=%d\n",
					s.Tokens.Input, s.Tokens.Output, s.Tokens.Reasoning, s.Tokens.CacheRead)
			}
			fmt.Fprintf(w, "Turns:        %d\n", s.TurnCount)
			fmt.Fprintf(w, "Tool Calls:   %d\n", s.ToolCallCount)
			if s.ToolErrors > 0 {
				fmt.Fprintf(w, "Tool Errors:  %d\n", s.ToolErrors)
			}
			fmt.Fprintf(w, "Total Events: %d\n", s.TotalEvents)
			fmt.Fprintf(w, "Compactions:  %d\n", s.Compactions)
			if len(s.Touched) > 0 {
				clean := make([]string, 0, min(len(s.Touched), 10))
				for _, p := range s.Touched[:min(len(s.Touched), 10)] {
					clean = append(clean, search.SafePath(p))
				}
				fmt.Fprintf(w, "Touched:      %s\n", strings.Join(clean, ", "))
			}
		}
	case "compactions":
		if c := resp.Compactions; c != nil {
			fmt.Fprintf(w, "Compaction Checkpoints (%d):\n\n", c.TotalCount)
			for i, entry := range c.Compactions {
				timeStr := ""
				if !entry.Time.IsZero() {
					timeStr = " at " + entry.Time.Format("2006-01-02 15:04:05")
				}
				fmt.Fprintf(w, "=== Checkpoint #%d (seq:%d%s) ===\n%s\n\n", i+1, entry.Seq, timeStr, clipInspectBody(search.SafeText(entry.SummaryText), maxTurnRunes, resp.Target.ID, entry.Seq))
			}
			if resp.NextCursor != "" {
				fmt.Fprintf(w, "Next cursor: %s\n", search.SafeLine(resp.NextCursor))
			}
		}
	case "spine":
		if sp := resp.Spine; sp != nil {
			fmt.Fprintf(w, "Dialogue Spine (%d turns):\n\n", sp.TotalTurns)
			for _, t := range sp.Turns {
				printSpineTurn(w, "Turn", t, resp.Target.ID, maxTurnRunes)
			}
			if resp.NextCursor != "" {
				fmt.Fprintf(w, "Next cursor: %s\n", search.SafeLine(resp.NextCursor))
			}
		}
	case "state":
		if st := resp.State; st != nil {
			fmt.Fprintf(w, "Session State (Total Turns: %d | Milestones: %d | Live Tail: %d)\n\n",
				st.TotalTurns, st.TotalCompacted, len(st.LiveTail))
			for i, entry := range st.Compactions {
				fmt.Fprintf(w, "### Milestone #%d (seq:%d)\n%s\n\n", i+1, entry.Seq, clipInspectBody(search.SafeText(entry.SummaryText), maxTurnRunes, resp.Target.ID, entry.Seq))
			}
			for _, t := range st.LiveTail {
				printSpineTurn(w, "Live Turn", t, resp.Target.ID, maxTurnRunes)
			}
			if resp.NextCursor != "" {
				fmt.Fprintf(w, "Next cursor: %s\n", search.SafeLine(resp.NextCursor))
			}
		}
	case "lineage":
		if l := resp.Lineage; l != nil {
			if l.ParentSession != "" {
				fmt.Fprintf(w, "Parent Session: %s\n", search.SafeLine(l.ParentSession))
			}
			if len(l.Children) > 0 {
				fmt.Fprintf(w, "Child Sessions (%d):\n", len(l.Children))
				for _, c := range l.Children {
					kindTag := ""
					if c.Kind != "" {
						kindTag = " [" + search.SafeLine(c.Kind) + "]"
					}
					titleSuffix := ""
					if c.Title != "" {
						titleSuffix = " — " + search.SafeLine(c.Title)
					}
					fmt.Fprintf(w, "  - %s:%s%s (%s)%s\n", search.SafeLine(c.Harness), search.SafeLine(c.ID), kindTag, c.Updated.Format("2006-01-02 15:04"), titleSuffix)
				}
			} else {
				fmt.Fprintln(w, "Child Sessions: none")
			}
			if resp.NextCursor != "" {
				fmt.Fprintf(w, "\nNext cursor: %s\n", search.SafeLine(resp.NextCursor))
			}
		}
	case "resources":
		if r := resp.Resources; r != nil {
			for _, t := range r.Tools {
				fmt.Fprintf(w, "Tool %-12s %d calls\n", search.SafeLine(t.Name)+":", t.Calls)
			}
			for _, c := range r.Commands {
				fmt.Fprintf(w, "$ %s\n", search.SafeLine(c))
			}
			for _, f := range r.Files {
				fmt.Fprintf(w, "file: %s\n", search.SafePath(f))
			}
			for _, u := range r.URLs {
				fmt.Fprintf(w, "url:  %s\n", search.SafeLine(u))
			}
			for _, e := range r.Errors {
				fmt.Fprintf(w, "err[seq:%d]: %s\n", e.Seq, search.SafeLine(e.Message))
			}
		}
	case "timeline":
		if tl := resp.Timeline; tl != nil {
			for _, item := range tl.Items {
				timeStr := ""
				if !item.Time.IsZero() {
					timeStr = item.Time.Format("15:04:05") + " "
				}
				fmt.Fprintf(w, "[seq:%d] %s(%s) %s\n", item.Seq, timeStr, search.SafeLine(item.Role), search.SafeLine(item.Summary))
			}
			if resp.NextCursor != "" {
				fmt.Fprintf(w, "\nNext cursor: %s\n", search.SafeLine(resp.NextCursor))
			}
		}
	case "effects":
		if ef := resp.Effects; ef != nil {
			for _, it := range ef.Items {
				fmt.Fprintf(w, "[seq:%d] %s (%s): %s\n", it.Seq, search.SafeLine(it.Tool), search.SafeLine(it.Stage), search.SafeLine(it.Details))
			}
			if resp.NextCursor != "" {
				fmt.Fprintf(w, "\nNext cursor: %s\n", search.SafeLine(resp.NextCursor))
			}
		}
	}
}

func clipInspectBody(s string, maxRunes int, sessionID string, seq int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return fmt.Sprintf("%s\n[… clipped at %d chars — run `deja --framed ctx %s --offset %d --limit 2` for verbatim turn]",
		strings.TrimSpace(string(r[:maxRunes])), maxRunes, search.SafeLine(sessionID), max(0, seq))
}

func printSpineTurn(w io.Writer, label string, t inspect.SpineTurn, sessionID string, maxRunes int) {
	timeStr := ""
	if t.Time != nil && !t.Time.IsZero() {
		timeStr = " at " + t.Time.Format("2006-01-02 15:04:05")
	}
	toolsStr := ""
	if t.ToolCallCount > 0 {
		toolsStr = fmt.Sprintf(" [%d tool events]", t.ToolCallCount)
	}
	fmt.Fprintf(w, "=== %s %d (seq:%d%s%s) ===\n", label, t.Turn, t.UserSeq, timeStr, toolsStr)
	if t.UserPrompt != "" {
		fmt.Fprintf(w, "[USER]:\n%s\n\n", clipInspectBody(search.SafeText(t.UserPrompt), maxRunes, sessionID, t.UserSeq))
	}
	if t.AssistantAnswer != "" {
		fmt.Fprintf(w, "[ASSISTANT (seq:%d)]:\n%s\n\n", t.AssistantSeq, clipInspectBody(search.SafeText(t.AssistantAnswer), maxRunes, sessionID, t.AssistantSeq))
	}
}
