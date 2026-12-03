package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
)

// mcpHandoff is `deja handoff` for an agent that cannot run a shell command.
// A host reached through MCP alone, with no shell to run `deja handoff` in,
// had the package that continues another session's work only if the person
// copied it in by hand. Measured over a quarter of real
// switches between harnesses, the person never ran the CLI: every handoff was an
// agent calling it through a shell, or building its own export when it had none.
//
// The subject is a session id-prefix, or a harness name for the newest session
// of that harness in this project, or nothing for the newest session here that
// is not being written right now.
func mcpHandoff(dir, name string, raw json.RawMessage) (string, int, error) {
	return mcpHandoffFor(dir, name, raw, mcpActiveClientName())
}

func mcpHandoffFor(dir, name string, raw json.RawMessage, clientName string) (string, int, error) {
	var a mcpHandoffArgs
	if err := decodeToolArgs(name, raw, &a); err != nil {
		return "", 0, err
	}
	sel := strings.TrimSpace(a.Session)
	harness := strings.TrimSpace(a.Harness)
	project := strings.TrimSpace(a.Project)
	// "continue the claude session" names a harness, not an id.
	if harness == "" && sel != "" && !strings.ContainsAny(sel, " \t\n") && sources.IsKnownHarness(strings.ToLower(sel)) {
		harness, sel = strings.ToLower(sel), ""
	}
	if err := checkHarness(&harness); err != nil {
		return "", 0, asArgError(err)
	}
	if line := buildingNowForAgent(dir); line != "" {
		return frameRecall(line), 0, nil
	}
	s, why, err := handoffTargetForAgentFor(dir, clientName, sel, harness, project)
	if err != nil {
		return "", 0, err
	}
	if s.ID == "" {
		return "deja: " + why, 0, nil
	}
	if len(s.Messages) == 0 {
		if full, ok, err := wholeSessionForMCP(dir, s); err == nil && ok {
			s = full
		}
	}
	text := frameRecall(handoffPrompt(digest.Handoff(s, handoffBudget)))
	return text, 1, nil
}

// handoffTargetForAgent resolves what an agent asked to continue. It never
// blocks on the index lock, the way every MCP read does, and it applies the
// MCP trust policy rather than the CLI's search one.
func handoffTargetForAgent(dir, sel, harness string, projects ...string) (model.Session, string) {
	s, why, err := handoffTargetForAgentFor(dir, mcpActiveClientName(), sel, harness, projects...)
	if err != nil {
		return model.Session{}, err.Error()
	}
	return s, why
}

func handoffTargetForAgentFor(dir, clientName, sel, harness string, projects ...string) (model.Session, string, error) {
	project := ""
	if len(projects) > 0 {
		project = strings.TrimSpace(projects[0])
	}
	pol := policy.Load()
	if sel != "" {
		s, ok, err := index.FindByPrefixIn(dir, sel, harness)
		if err != nil || !ok {
			return model.Session{}, fmt.Sprintf("no session matches %q", sel), nil
		}
		if s.Project != "" && !pol.AllowsClientProject(clientName, s.Project) {
			if err := checkMCPAccessAs(dir, clientName, "read", s.Project); err != nil {
				return model.Session{}, "", err
			}
			return model.Session{}, "", fmt.Errorf("client not permitted to read project %q", s.Project)
		}
		if pol.Ignored(s.Path, s.Project) {
			return model.Session{}, fmt.Sprintf("%q is withheld by this machine's trust policy", sel), nil
		}
		kept, _ := policyFilterSessionsCountedForClient(policy.ActivationMCP, clientName, []model.Session{s})
		if len(kept) == 0 {
			return model.Session{}, fmt.Sprintf("%q is withheld by this machine's trust policy", sel), nil
		}
		return kept[0], "", nil
	}
	cwd, err := os.Getwd()
	if err != nil && project == "" {
		return model.Session{}, "no working directory to find this project's sessions from", nil
	}
	// The caller's own session is being written right now, and the newest one
	// here is usually it. A named harness is different: the session it names
	// may have stopped a minute ago on a usage limit, inside the live window,
	// and that is exactly the one wanted.
	live := map[string]bool{}
	if harness == "" {
		live = liveSessionIDs(dir)
	}
	metas, _ := index.AllMetaShared(dir)
	var newestMeta index.SessionMeta
	handoffScope, _ := resolveQueryScope(QueryScopeInput{
		CWD:        cwd,
		Project:    project,
		Activation: policy.ActivationMCP,
	})
	names := handoffScope.Projects
	for _, name := range names {
		for _, m := range metas {
			inScope := index.ProjectInScopeStrict(m.Project, name) || (project != "" && howProjectMatches(m.Project, []string{name}))
			if !isHandoverMeta(m) || !inScope || live[m.ID] {
				continue
			}
			if harness != "" && m.Harness != harness {
				continue
			}
			if !metaVisible(pol, policy.ActivationMCP, m, clientName) {
				continue
			}
			if newestMeta.ID == "" || m.Updated.After(newestMeta.Updated) || (m.Updated.Equal(newestMeta.Updated) && m.ID > newestMeta.ID) {
				newestMeta = m
			}
		}
	}
	var newest model.Session
	if newestMeta.ID != "" {
		if s, ok, err := index.FindByIdentity(dir, newestMeta.Harness, newestMeta.ID); err == nil && ok && isHandoverSession(s) {
			if kept, _ := policyFilterSessionsCountedForClient(policy.ActivationMCP, clientName, []model.Session{s}); len(kept) > 0 {
				newest = kept[0]
			}
		}
	}
	if newest.ID == "" {
		if harness != "" {
			return model.Session{}, fmt.Sprintf("no %s session indexed for this project — pass a session id instead", harness), nil
		}
		return model.Session{}, "no other session indexed for this project — pass a session id instead", nil
	}
	return newest, "", nil
}
