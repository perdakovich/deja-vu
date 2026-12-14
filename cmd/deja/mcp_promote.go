package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/cliarg"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
)

func callMCPPromoteFor(dir string, raw json.RawMessage, clientName string) (string, error) {
	if index.IsReadOnly(dir) {
		return "", errors.New("promote: daemon is running in --read-only mode")
	}
	var a mcpPromoteArgs
	if err := decodeToolArgs("promote", raw, &a); err != nil {
		return "", err
	}
	sel, serr := cliarg.ParseSelector(strings.TrimSpace(a.Session))
	if serr != nil || cliarg.CleanSelector(sel.Clean) == "" {
		return "", argErrorf("promote: session id prefix required (pass q or session)")
	}
	prefix := sel.Clean
	state := strings.ToLower(strings.TrimSpace(a.State))
	if state == "" {
		state = "accepted"
	}
	if !sources.NoteStates[state] {
		return "", argErrorf("promote: state must be accepted, rejected, superseded or stale (got %q)", a.State)
	}
	if line := buildingNowForBlockingTool(dir); line != "" {
		return line, nil
	}
	s, ok, err := findByPrefix(dir, prefix)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", argErrorf("promote: no session matches %q", prefix)
	}
	pol := policy.Load()
	if !policyAllowsProjectForClient(pol, policy.ActivationMCP, clientName, s.Project) || pol.Ignored(s.Path, s.Project) {
		return "", argErrorf("promote: no session matches %q", prefix)
	}
	if err := checkMCPAccessAs(dir, clientName, "write", s.Project); err != nil {
		return "", err
	}
	if s.Harness != "deja" && sources.ExcludedProject(s.Project) {
		return "", fmt.Errorf("promote: %s is in an excluded project", prefix)
	}

	noteText := strings.TrimSpace(a.Note)
	if noteText == "" {
		noteText = strings.TrimSpace(a.Text)
	}
	src := s.Key()
	if s.Harness == "deja" {
		origin, noteTitle, noteBody, isPromoted := promotedNoteSource(s.ID)
		if !isPromoted {
			return "", argErrorf("promote: %q is a plain note, not a session — use mode=\"remember\"", prefix)
		}
		src = origin
		s.Title = noteTitle
		if noteBody != "" && noteText == "" {
			noteText = noteBody
		}
	}
	if noteText == "" {
		noteText = distillSession(s)
	}
	title := strings.TrimSpace(s.Title)
	if title == "" {
		title = firstLine(noteText)
	}

	promoteProject := canonicalPromoteProject(s.Project)
	if promoteProject != s.Project {
		if err := checkMCPAccessAs(dir, clientName, "write", promoteProject); err != nil {
			return "", err
		}
	}

	if a.Repo {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		repoRoot := sources.NotesRepoRoot(cwd)
		if _, err := sources.AppendRepoPromotedSourced(repoRoot, promoteProject, title, noteText, src, state, a.Tags, s.Updated, time.Now()); err != nil {
			return "", notesWriteError(err)
		}
	} else if err := sources.AppendPromotedSourced(promoteProject, title, noteText, src, state, a.Tags, s.Updated, time.Now()); err != nil {
		return "", notesWriteError(err)
	}
	usage.RecordResult(dir, usage.KindRemember, len(noteText), 1, false)

	var b strings.Builder
	fmt.Fprintf(&b, "Promoted %s as %s: %s.", safeForStatusline(src, 200), state, search.SafeNote(title))
	if state == "accepted" {
		all := sources.LoadPromotedNotes()
		me := sources.PromotedNote{Project: promoteProject, Session: src, State: state, Title: title, Text: noteText, Tags: sources.NormalizeTags(a.Tags)}
		for _, c := range sources.ConflictingNotes(me, all) {
			fmt.Fprintf(&b, "\nconflict: another accepted note covers this ground — %q (from %s). Supersede with mode=\"promote\" state=\"superseded\".",
				firstLine(c.Title+" "+c.Text), c.Session)
		}
	}
	if index.Manual() {
		b.WriteString(" Automatic indexing is off; searchable after `deja index`.")
		return b.String(), nil
	}
	busy, err := index.EnsureForSearchNoWait(dir, search.Options{All: true}, mcpProgress())
	if err != nil {
		return "", err
	}
	if busy {
		requestWarmup(dir)
		b.WriteString(" " + rememberSavedNote(dir))
	}
	return b.String(), nil
}
