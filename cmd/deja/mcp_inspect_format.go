package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func runMCPInspect(dir, clientName string, a mcpInspectArgs) (text, resolvedID, resolvedProject string, err error) {
	target := strings.TrimSpace(a.Target)
	if target == "" {
		return "", "", "", argErrorf("target required")
	}
	if int(a.Offset) < 0 {
		return "", "", "", argErrorf("inspect: offset must be >= 0")
	}
	if int(a.Limit) < 0 {
		return "", "", "", argErrorf("inspect: limit must be >= 0")
	}
	harness := strings.TrimSpace(a.Harness)
	if err := checkHarness(&harness); err != nil {
		return "", "", "", asArgError(err)
	}
	if err := checkRole(strings.TrimSpace(a.Role)); err != nil {
		return "", "", "", asArgError(err)
	}

	cursor := strings.TrimSpace(a.Cursor)
	offset := int(a.Offset)
	if cursor == "" && offset > 0 {
		cursor = strconv.Itoa(offset)
	}
	if harness != "" && !strings.Contains(target, ":") && !strings.HasPrefix(target, "deja://") {
		target = model.SessionKey(harness, target)
	}

	effLimit := int(a.Limit)
	if effLimit <= 0 {
		switch strings.ToLower(strings.TrimSpace(a.View)) {
		case "spine", "dialogue", "chat", "lineage":
			effLimit = 20
		case "timeline", "effects":
			effLimit = 25
		}
	}

	runCursor := cursor
	runLimit := effLimit
	if inspect.CanonicalView(a.View) == "lineage" {
		runCursor = ""
		runLimit = 0
	}
	resp, err := inspect.Run(dir, inspect.Options{
		Target:     target,
		View:       a.View,
		Cursor:     runCursor,
		Filter:     a.Filter,
		Role:       a.Role,
		Tool:       a.Tool,
		Fields:     a.Fields,
		Limit:      runLimit,
		Activation: policy.ActivationMCP,
	})
	if err != nil {
		if inspect.CanonicalView(a.View) == "" {
			return "", "", "", asArgError(err)
		}
		return "", "", "", err
	}

	// #6071: enforce AllowsClientProject on the resolved session's project
	// even when inspect was invoked by bare session ID without a project arg.
	pol := policy.Load()
	if !clientAllowsProjectStrict(pol, clientName, resp.Target.Project) {
		targetProj := resp.Target.Project
		if targetProj == "" {
			targetProj = "*"
		}
		if err := checkMCPAccessAs(dir, clientName, "read", targetProj); err != nil {
			return "", "", "", err
		}
		return "", "", "", fmt.Errorf("client not permitted to read project %q", resp.Target.Project)
	}
	if p := strings.TrimSpace(a.Project); p != "" && !search.IsGlobalProject(p) {
		if !inspectMatchesRequestedProject(resp.Target.Project, p) {
			return "", "", "", fmt.Errorf("no session matching %q in project %q", target, p)
		}
	}
	filterInspectResponseForClient(dir, &resp, pol, policy.ActivationMCP, clientName, cursor, effLimit)

	if a.JSON {
		b, err := json.Marshal(resp)
		if err != nil {
			return "", "", "", err
		}
		return string(b), resp.Target.ID, resp.Target.Project, nil
	}

	budget := contextMCPBudget - recallFrameOverhead
	startOff := max(0, offset)
	if startOff == 0 && cursor != "" {
		startOff = parseInspectOffsetCursor(cursor)
	}
	return formatMCPInspectResponse(resp, budget, startOff), resp.Target.ID, resp.Target.Project, nil
}

func inspectMatchesRequestedProject(targetProject, requested string) bool {
	wp := strings.ToLower(strings.TrimSpace(requested))
	if wp == "" || search.IsGlobalProject(wp) {
		return true
	}
	rp := strings.ToLower(strings.TrimSpace(targetProject))
	if rp == "" {
		return false
	}
	return rp == wp || strings.HasSuffix(rp, "/"+wp) || index.ProjectInScopeStrict(targetProject, requested)
}

func parseInspectOffsetCursor(cursor string) int {
	c := strings.TrimSpace(cursor)
	if c == "" {
		return 0
	}
	c = strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(c, "offset="), "offset:"), "seq:")
	if n, err := strconv.Atoi(strings.TrimSpace(c)); err == nil && n > 0 {
		return n
	}
	return 0
}

func inspectParentAllowedForClient(dir string, pol policy.Policy, activation, clientName, parentID string) bool {
	parentID = strings.TrimSpace(parentID)
	if parentID == "" {
		return true
	}
	s, ok, _ := index.FindByID(dir, parentID)
	if !ok {
		s, ok, _ = index.FindByPrefix(dir, parentID)
	}
	if ok {
		return !sources.HarnessExcluded(s.Harness) &&
			!pol.Ignored(s.Path, s.Project) &&
			policyAllowsProjectForClient(pol, activation, clientName, s.Project) &&
			clientAllowsProjectStrict(pol, clientName, s.Project)
	}
	return pol.AllowsClientProject(clientName, "*")
}

func filterInspectResponseForClient(dir string, resp *inspect.Response, pol policy.Policy, activation, clientName, cursor string, effLimit int) {
	if resp == nil {
		return
	}
	if resp.Session != nil && resp.Session.ParentSession != "" {
		if !inspectParentAllowedForClient(dir, pol, activation, clientName, resp.Session.ParentSession) {
			resp.Session.ParentSession = ""
		}
	}
	if resp.Lineage == nil {
		return
	}
	resp.Cursor = cursor
	if resp.Lineage.ParentSession != "" && !inspectParentAllowedForClient(dir, pol, activation, clientName, resp.Lineage.ParentSession) {
		resp.Lineage.ParentSession = ""
	}
	kept := make([]inspect.ChildSession, 0, len(resp.Lineage.Children))
	for _, ch := range resp.Lineage.Children {
		if policyAllowsProjectForClient(pol, activation, clientName, ch.Project) && clientAllowsProjectStrict(pol, clientName, ch.Project) {
			kept = append(kept, ch)
		}
	}
	total := len(kept)
	startOff := parseInspectOffsetCursor(cursor)
	if startOff > 0 {
		if startOff >= len(kept) {
			kept = nil
		} else {
			kept = kept[startOff:]
		}
	}
	next := ""
	comp := inspect.CompletenessComplete
	if effLimit > 0 && len(kept) > effLimit {
		next = fmt.Sprintf("offset=%d", startOff+effLimit)
		comp = inspect.CompletenessTruncated
		kept = kept[:effLimit]
	}
	resp.Lineage.TotalChildren = total
	resp.Lineage.Children = kept
	resp.NextCursor = next
	resp.Completeness = comp
}

func formatMCPInspectResponse(resp inspect.Response, budget, startOff int) string {
	var b strings.Builder
	id := search.SafeLine(resp.Target.ID)
	h := search.SafeLine(resp.Target.Harness)
	fmt.Fprintf(&b, "deja inspect [%s] %s · view=%s (%d events)\n", h, id, search.SafeLine(resp.View), resp.SourceCoverage.TotalEvents)
	if resp.Notice != "" && resp.Completeness == inspect.CompletenessUnknown {
		fmt.Fprintf(&b, "%s\n", search.SafeLine(resp.Notice))
		return b.String()
	}

	switch {
	case resp.Session != nil:
		sv := resp.Session
		if sv.Title != "" {
			fmt.Fprintf(&b, "title: %s\n", truncateToolLine(search.SafeLine(sv.Title), 140))
		}
		if sv.Project != "" {
			fmt.Fprintf(&b, "project: %s\n", search.SafeLine(sv.Project))
		}
		if !sv.CreatedAt.IsZero() {
			fmt.Fprintf(&b, "started: %s\n", sv.CreatedAt.Local().Format("2006-01-02 15:04"))
		}
		if sv.Model != nil && sv.Model.ID != "" {
			mLabel := sv.Model.ID
			if sv.Model.Provider != "" {
				mLabel = sv.Model.Provider + "/" + mLabel
			}
			fmt.Fprintf(&b, "model: %s\n", search.SafeLine(mLabel))
		}
		if sv.Tokens != nil {
			fmt.Fprintf(&b, "tokens: in=%d out=%d reasoning=%d cache=%d\n",
				sv.Tokens.Input, sv.Tokens.Output, sv.Tokens.Reasoning, sv.Tokens.CacheRead)
		}
		fmt.Fprintf(&b, "turns: %d · tool calls: %d · compactions: %d · events: %d\n", sv.TurnCount, sv.ToolCallCount, sv.Compactions, sv.TotalEvents)
		if sv.Kind != "" || sv.ParentSession != "" {
			fmt.Fprintf(&b, "lineage: kind=%s parent=%s agent=%s\n", search.SafeLine(sv.Kind), search.SafeLine(sv.ParentSession), search.SafeLine(sv.AgentPreset))
		}
		if len(sv.Touched) > 0 {
			maxF := min(len(sv.Touched), 8)
			clean := make([]string, 0, maxF)
			for _, f := range sv.Touched[:maxF] {
				clean = append(clean, search.SafePath(f))
			}
			fmt.Fprintf(&b, "touched: %s\n", strings.Join(clean, ", "))
		}
		if len(sv.AvailableViews) > 0 {
			fmt.Fprintf(&b, "views: %s (pass view=\"state\"|\"spine\"|\"compactions\"|\"lineage\"|\"timeline\"|\"effects\"|\"resources\")\n", strings.Join(sv.AvailableViews, ", "))
		}
	case resp.Lineage != nil:
		lv := resp.Lineage
		if lv.ParentSession != "" {
			fmt.Fprintf(&b, "parent: %s (kind=%s)\n", search.SafeLine(lv.ParentSession), search.SafeLine(firstNonEmpty(lv.Kind, "child")))
		} else {
			fmt.Fprintln(&b, "parent: none (root session)")
		}
		if lv.AgentPreset != "" {
			fmt.Fprintf(&b, "role: %s\n", search.SafeLine(lv.AgentPreset))
		}
		totalKids := max(lv.TotalChildren, len(lv.Children))
		fmt.Fprintf(&b, "children (%d total, showing %d):\n", totalKids, len(lv.Children))
		for i, ch := range lv.Children {
			line := fmt.Sprintf("  %d. [%s] %s", startOff+i+1, search.SafeLine(ch.Harness), search.SafeLine(ch.ID))
			if ch.Kind != "" {
				line += " (" + search.SafeLine(ch.Kind) + ")"
			}
			if ch.Agent != "" {
				line += " · " + search.SafeLine(ch.Agent)
			}
			if !ch.Updated.IsZero() {
				line += " · " + ch.Updated.Local().Format("2006-01-02")
			}
			if ch.Title != "" {
				line += " — " + truncateToolLine(search.SafeLine(ch.Title), 90)
			}
			line += "\n"
			if b.Len()+len(line)+150 > budget {
				fmt.Fprintf(&b, "\n[page full — call again with mode=\"inspect\" view=\"lineage\" offset=%d on %s]\n", startOff+i, id)
				return b.String()
			}
			b.WriteString(line)
		}
	case resp.Spine != nil:
		sp := resp.Spine
		fmt.Fprintf(&b, "dialogue spine (%d turns total, showing %d):\n", sp.TotalTurns, len(sp.Turns))
		for i, t := range sp.Turns {
			entry := fmt.Sprintf("\n[turn %d/%d]", t.Turn, sp.TotalTurns)
			if t.ToolCallCount > 0 {
				entry += fmt.Sprintf(" (%d tools)", t.ToolCallCount)
			}
			if strings.TrimSpace(t.UserPrompt) != "" {
				entry += "\n  P: " + truncateToolLine(search.SafeLine(t.UserPrompt), 200) + "\n"
			} else {
				entry += "\n"
			}
			if strings.TrimSpace(t.AssistantAnswer) != "" {
				entry += "  A: " + truncateToolLine(search.SafeLine(t.AssistantAnswer), 240) + "\n"
			}
			if b.Len()+len(entry)+160 > budget {
				fmt.Fprintf(&b, "\n[page full — call again with mode=\"inspect\" view=\"spine\" offset=%d on %s]\n", startOff+i, id)
				return b.String()
			}
			b.WriteString(entry)
		}
	case resp.State != nil:
		st := resp.State
		fmt.Fprintf(&b, "state: %d compactions, %d total turns:\n", st.TotalCompacted, st.TotalTurns)
		for i, c := range st.Compactions {
			line := fmt.Sprintf("\n[compaction %d]\n%s\n", i+1, truncateToolLine(search.SafeText(c.SummaryText), 900))
			if b.Len()+len(line)+200 > budget {
				fmt.Fprintf(&b, "\n[%d more compactions omitted]\n", len(st.Compactions)-i)
				break
			}
			b.WriteString(line)
		}
		for i, t := range st.LiveTail {
			entry := fmt.Sprintf("\n[tail turn %d] P: %s\n", t.Turn, truncateToolLine(search.SafeLine(t.UserPrompt), 180))
			if strings.TrimSpace(t.AssistantAnswer) != "" {
				entry += "  A: " + truncateToolLine(search.SafeLine(t.AssistantAnswer), 220) + "\n"
			}
			if b.Len()+len(entry)+150 > budget {
				fmt.Fprintf(&b, "\n[%d more live-tail turns omitted — pass mode=\"inspect\" view=\"spine\" offset=%d on %s]\n", len(st.LiveTail)-i, max(0, t.Turn-1), id)
				break
			}
			b.WriteString(entry)
		}
	case resp.Compactions != nil:
		cv := resp.Compactions
		fmt.Fprintf(&b, "compactions (%d):\n", cv.TotalCount)
		for i, c := range cv.Compactions {
			line := fmt.Sprintf("\n[%d] %s\n", i+1, truncateToolLine(search.SafeText(c.SummaryText), 1200))
			if b.Len()+len(line)+140 > budget {
				fmt.Fprintf(&b, "\n[%d more compactions omitted]\n", len(cv.Compactions)-i)
				break
			}
			b.WriteString(line)
		}
	case resp.Timeline != nil:
		tl := resp.Timeline
		fmt.Fprintf(&b, "timeline (%d total events, showing %d):\n", tl.TotalCount, len(tl.Items))
		for _, it := range tl.Items {
			label := it.Role
			if it.Tool != "" {
				label += "/" + it.Tool
			}
			line := fmt.Sprintf("  [%d %s] %s\n", it.Seq, search.SafeLine(label), truncateToolLine(search.SafeLine(it.Summary), 200))
			if b.Len()+len(line)+160 > budget {
				fmt.Fprintf(&b, "\n[page full — call again with mode=\"inspect\" view=\"timeline\" offset=%d on %s]\n", it.Seq, id)
				return b.String()
			}
			b.WriteString(line)
		}
	case resp.Effects != nil:
		ef := resp.Effects
		fmt.Fprintf(&b, "effects (%d total, showing %d):\n", ef.TotalCount, len(ef.Items))
		for _, it := range ef.Items {
			line := fmt.Sprintf("  [%d %s:%s] %s\n", it.Seq, search.SafeLine(it.Tool), search.SafeLine(it.Stage), truncateToolLine(search.SafeLine(it.Details), 200))
			if b.Len()+len(line)+160 > budget {
				fmt.Fprintf(&b, "\n[page full — call again with mode=\"inspect\" view=\"effects\" offset=%d on %s]\n", it.Seq, id)
				return b.String()
			}
			b.WriteString(line)
		}
	case resp.Resources != nil:
		rv := resp.Resources
		if len(rv.Tools) > 0 {
			var parts []string
			for _, tu := range rv.Tools {
				parts = append(parts, fmt.Sprintf("%s:%d", search.SafeLine(tu.Name), tu.Calls))
			}
			fmt.Fprintf(&b, "tools: %s\n", strings.Join(parts, ", "))
		}
		if len(rv.Files) > 0 {
			maxF := min(len(rv.Files), 25)
			clean := make([]string, 0, maxF)
			for _, f := range rv.Files[:maxF] {
				clean = append(clean, search.SafePath(f))
			}
			fmt.Fprintf(&b, "files (%d): %s\n", len(rv.Files), strings.Join(clean, ", "))
		}
		if len(rv.Commands) > 0 {
			fmt.Fprintf(&b, "commands (%d):\n", len(rv.Commands))
			for i, c := range rv.Commands {
				if i >= 15 || b.Len()+180 > budget {
					fmt.Fprintf(&b, "  … (%d more commands)\n", len(rv.Commands)-i)
					break
				}
				fmt.Fprintf(&b, "  $ %s\n", truncateToolLine(commandListingLine(c), 160))
			}
		}
		if len(rv.URLs) > 0 {
			fmt.Fprintf(&b, "urls (%d):\n", len(rv.URLs))
			for i, u := range rv.URLs {
				if i >= 10 || b.Len()+180 > budget {
					fmt.Fprintf(&b, "  … (%d more urls)\n", len(rv.URLs)-i)
					break
				}
				fmt.Fprintf(&b, "  %s\n", truncateToolLine(search.SafeLine(u), 160))
			}
		}
		if len(rv.Errors) > 0 {
			fmt.Fprintf(&b, "errors (%d):\n", len(rv.Errors))
			for i, e := range rv.Errors {
				if i >= 10 || b.Len()+180 > budget {
					fmt.Fprintf(&b, "  … (%d more errors)\n", len(rv.Errors)-i)
					break
				}
				fmt.Fprintf(&b, "  [%d] %s\n", e.Seq, truncateToolLine(search.SafeLine(e.Message), 160))
			}
		}
	}

	if resp.NextCursor != "" {
		nextOff := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(resp.NextCursor, "offset="), "offset:"), "seq:")
		fmt.Fprintf(&b, "\n[more available — call again with mode=\"inspect\" view=%q offset=%s on %s]\n", resp.View, nextOff, id)
	}
	return b.String()
}
