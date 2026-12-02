package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/usage"
)

var inspectFlags = []string{
	"--view", "--role", "--filter", "--tool", "--fields",
	"--cursor", "--offset", "--limit", "--harness", "--json",
}

func runInspect(dir string, args []string, stdout io.Writer) error {
	var target string
	view := "session"
	cursor := ""
	filter := ""
	role := ""
	tool := ""
	fields := ""
	harness := ""
	limit := 0
	asJSON := false

	args = splitKnownValueFlags(args, "--view", "--role", "--filter", "--tool", "--fields", "--cursor", "--offset", "--limit", "--harness")
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--json":
			asJSON = true
		case "--view", "-v":
			if i+1 >= len(args) {
				return fmt.Errorf("inspect: --view needs value")
			}
			i++
			view = args[i]
		case "--filter", "-f":
			if i+1 >= len(args) {
				return fmt.Errorf("inspect: --filter needs value")
			}
			i++
			filter = args[i]
		case "--role", "-r":
			if i+1 >= len(args) {
				return fmt.Errorf("inspect: --role needs value")
			}
			i++
			role = args[i]
		case "--tool":
			if i+1 >= len(args) {
				return fmt.Errorf("inspect: --tool needs value")
			}
			i++
			tool = args[i]
		case "--fields":
			if i+1 >= len(args) {
				return fmt.Errorf("inspect: --fields needs value")
			}
			i++
			fields = args[i]
		case "--cursor", "-c", "--offset":
			if i+1 >= len(args) {
				return fmt.Errorf("inspect: %s needs value", a)
			}
			i++
			cursor = args[i]
		case "--harness":
			if i+1 >= len(args) {
				return fmt.Errorf("inspect: --harness needs value")
			}
			i++
			harness = args[i]
		case "--limit", "-n":
			if i+1 >= len(args) {
				return fmt.Errorf("inspect: --limit needs value")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 {
				return fmt.Errorf("inspect: invalid --limit %q", args[i])
			}
			limit = n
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
	if err := checkHarness(&harness); err != nil {
		return err
	}
	if err := checkRole(role); err != nil {
		return err
	}
	if harness != "" && !strings.Contains(target, ":") && !strings.HasPrefix(target, "deja://") {
		target = model.SessionKey(harness, target)
	}

	_ = ensureForCLIRead(dir)
	resp, err := inspect.Run(dir, inspect.Options{
		Target:     target,
		View:       view,
		Cursor:     cursor,
		Limit:      limit,
		Filter:     filter,
		Role:       role,
		Tool:       tool,
		Fields:     fields,
		Activation: policy.ActivationInspect,
	})
	if err != nil {
		return err
	}

	var ids []string
	if resp.Target.ID != "" {
		ids = []string{resp.Target.ID}
	}
	var projects []string
	if resp.Target.Project != "" {
		projects = []string{resp.Target.Project}
	}

	if asJSON {
		b, err := json.MarshalIndent(resp, "", "  ")
		if err != nil {
			return err
		}
		out := string(b) + "\n"
		fmt.Fprint(stdout, out)
		usage.RecordServedFromInto(dir, "inspect", out, "cli", 1, 0, ids, projects, policy.Load().Describe(policy.ActivationInspect))
		return nil
	}

	var buf strings.Builder
	formatInspectText(&buf, resp)
	out := buf.String()
	fmt.Fprint(stdout, out)
	usage.RecordServedFromInto(dir, "inspect", out, "cli", 1, 0, ids, projects, policy.Load().Describe(policy.ActivationInspect))
	return nil
}

func formatInspectText(w io.Writer, resp inspect.Response) {
	fmt.Fprintf(w, "Target:       %s:%s\n", resp.Target.Harness, resp.Target.ID)
	fmt.Fprintf(w, "View:         %s\n", resp.View)
	fmt.Fprintf(w, "Completeness: %s\n", resp.Completeness)
	if resp.SourceCoverage.LogFile != "" {
		fmt.Fprintf(w, "Source:       %s (%d events)\n", resp.SourceCoverage.LogFile, resp.SourceCoverage.TotalEvents)
	}
	if resp.Completeness == inspect.CompletenessUnknown && resp.Notice != "" {
		fmt.Fprintf(w, "Notice:       %s\n", resp.Notice)
		return
	}
	fmt.Fprintln(w)

	switch resp.View {
	case "session":
		if s := resp.Session; s != nil {
			if s.Title != "" {
				fmt.Fprintf(w, "Title:        %s\n", s.Title)
			}
			if !s.CreatedAt.IsZero() {
				fmt.Fprintf(w, "Created:      %s\n", s.CreatedAt.Format("2006-01-02 15:04:05"))
			}
			if s.UpdatedAt != nil && !s.UpdatedAt.IsZero() && !s.UpdatedAt.Equal(s.CreatedAt) {
				fmt.Fprintf(w, "Updated:      %s\n", s.UpdatedAt.Format("2006-01-02 15:04:05"))
			}
			if s.Project != "" {
				fmt.Fprintf(w, "Project:      %s\n", s.Project)
			}
			if s.ParentSession != "" {
				fmt.Fprintf(w, "Parent:       %s\n", s.ParentSession)
			}
			if s.Kind != "" {
				fmt.Fprintf(w, "Kind:         %s\n", s.Kind)
			}
			if s.AgentPreset != "" {
				fmt.Fprintf(w, "Agent:        %s\n", s.AgentPreset)
			}
			if s.Model != nil && s.Model.ID != "" {
				mLabel := s.Model.ID
				if s.Model.Provider != "" {
					mLabel = s.Model.Provider + "/" + mLabel
				}
				fmt.Fprintf(w, "Model:        %s\n", mLabel)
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
				fmt.Fprintf(w, "Touched:      %s\n", strings.Join(s.Touched[:min(len(s.Touched), 10)], ", "))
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
				fmt.Fprintf(w, "=== Checkpoint #%d (seq:%d%s) ===\n%s\n\n", i+1, entry.Seq, timeStr, entry.SummaryText)
			}
		}
	case "spine":
		if sp := resp.Spine; sp != nil {
			fmt.Fprintf(w, "Dialogue Spine (%d turns):\n\n", sp.TotalTurns)
			for _, t := range sp.Turns {
				printSpineTurn(w, "Turn", t)
			}
			if resp.NextCursor != "" {
				fmt.Fprintf(w, "Next cursor: %s\n", resp.NextCursor)
			}
		}
	case "state":
		if st := resp.State; st != nil {
			fmt.Fprintf(w, "Session State (Total Turns: %d | Milestones: %d | Live Tail: %d)\n\n",
				st.TotalTurns, st.TotalCompacted, len(st.LiveTail))
			for i, entry := range st.Compactions {
				fmt.Fprintf(w, "### Milestone #%d (seq:%d)\n%s\n\n", i+1, entry.Seq, entry.SummaryText)
			}
			for _, t := range st.LiveTail {
				printSpineTurn(w, "Live Turn", t)
			}
		}
	case "lineage":
		if l := resp.Lineage; l != nil {
			if l.ParentSession != "" {
				fmt.Fprintf(w, "Parent Session: %s\n", l.ParentSession)
			}
			if len(l.Children) > 0 {
				fmt.Fprintf(w, "Child Sessions (%d):\n", len(l.Children))
				for _, c := range l.Children {
					kindTag := ""
					if c.Kind != "" {
						kindTag = " [" + c.Kind + "]"
					}
					fmt.Fprintf(w, "  - %s:%s%s (%s)\n", c.Harness, c.ID, kindTag, c.Updated.Format("2006-01-02 15:04"))
				}
			} else {
				fmt.Fprintln(w, "Child Sessions: none")
			}
			if resp.NextCursor != "" {
				fmt.Fprintf(w, "\nNext cursor: %s\n", resp.NextCursor)
			}
		}
	case "resources":
		if r := resp.Resources; r != nil {
			for _, t := range r.Tools {
				fmt.Fprintf(w, "Tool %-12s %d calls\n", t.Name+":", t.Calls)
			}
			for _, c := range r.Commands {
				fmt.Fprintf(w, "$ %s\n", c)
			}
			for _, f := range r.Files {
				fmt.Fprintf(w, "file: %s\n", f)
			}
			for _, u := range r.URLs {
				fmt.Fprintf(w, "url:  %s\n", u)
			}
			for _, e := range r.Errors {
				fmt.Fprintf(w, "err[seq:%d]: %s\n", e.Seq, e.Message)
			}
		}
	case "timeline":
		if tl := resp.Timeline; tl != nil {
			for _, item := range tl.Items {
				timeStr := ""
				if !item.Time.IsZero() {
					timeStr = item.Time.Format("15:04:05") + " "
				}
				fmt.Fprintf(w, "[seq:%d] %s(%s) %s\n", item.Seq, timeStr, item.Role, item.Summary)
			}
			if resp.NextCursor != "" {
				fmt.Fprintf(w, "\nNext cursor: %s\n", resp.NextCursor)
			}
		}
	case "effects":
		if ef := resp.Effects; ef != nil {
			for _, it := range ef.Items {
				fmt.Fprintf(w, "[seq:%d] %s (%s): %s\n", it.Seq, it.Tool, it.Stage, it.Details)
			}
			if resp.NextCursor != "" {
				fmt.Fprintf(w, "\nNext cursor: %s\n", resp.NextCursor)
			}
		}
	}
}

func printSpineTurn(w io.Writer, label string, t inspect.SpineTurn) {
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
		fmt.Fprintf(w, "[USER]:\n%s\n\n", t.UserPrompt)
	}
	if t.AssistantAnswer != "" {
		fmt.Fprintf(w, "[ASSISTANT (seq:%d)]:\n%s\n\n", t.AssistantSeq, t.AssistantAnswer)
	}
}
