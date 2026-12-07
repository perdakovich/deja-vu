package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/cliarg"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/jsonout"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
)

var doneFlags = []string{"--undo", "--list", "--json", "--harness"}

type doneRowJSON struct {
	Session string `json:"session"`
	Harness string `json:"harness"`
	ID      string `json:"id"`
	Status  string `json:"status"`
	DoneAt  string `json:"done_at,omitempty"`
}

type doneListJSON struct {
	SchemaVersion int           `json:"schema_version"`
	Sessions      []doneRowJSON `json:"sessions"`
}

type doneActionJSON struct {
	SchemaVersion int    `json:"schema_version"`
	Session       string `json:"session"`
	Harness       string `json:"harness"`
	ID            string `json:"id"`
	Status        string `json:"status"`
	Changed       bool   `json:"changed"`
}

func isSessionDone(done policy.Done, s model.Session) bool {
	if len(done) == 0 {
		return false
	}
	if done.Has(s.Harness, s.ID) {
		return true
	}
	return s.OrigID != "" && done.Has(s.Harness, s.OrigID)
}

func attachSessionStatus(s *model.Session) {
	if s == nil {
		return
	}
	if isSessionDone(policy.LoadDone(), *s) {
		s.Status = model.StatusDone
	}
}

func attachSessionStatuses(ss []model.Session) {
	done := policy.LoadDone()
	if len(done) == 0 {
		return
	}
	for i := range ss {
		if isSessionDone(done, ss[i]) {
			ss[i].Status = model.StatusDone
		}
	}
}

func runDone(dir string, args []string, stdout io.Writer) error {
	var selector string
	var undoSelector string
	undoGiven := false
	list := false
	asJSON := false
	harness := ""

	args = splitKnownValueFlags(args, "--undo", "--harness")
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--list":
			list = true
		case "--json":
			asJSON = true
		case "--undo":
			undoGiven = true
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return errors.New("done: --undo needs a session id prefix — `deja done --list` names marked sessions")
			}
			i++
			undoSelector = args[i]
		case "--harness":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return errors.New("done: --harness needs a source name")
			}
			i++
			harness = args[i]
		default:
			if strings.HasPrefix(args[i], "-") {
				return unknownFlag("done", args[i], doneFlags)
			}
			if selector != "" {
				return fmt.Errorf("done takes one id-prefix — got %q and %q", selector, args[i])
			}
			selector = args[i]
		}
	}

	if harness != "" {
		if err := checkHarness(&harness); err != nil {
			return err
		}
	}

	if list {
		if undoGiven || selector != "" {
			return errors.New("done: --list takes no session id")
		}
		return printDoneList(stdout, harness, asJSON)
	}
	if undoGiven {
		if selector != "" {
			return errors.New("done: --undo takes one session id prefix")
		}
		return runUndoDone(dir, undoSelector, harness, asJSON, stdout)
	}
	if strings.TrimSpace(selector) == "" {
		return idPrefixNeeded(dir, "done needs a session id prefix", "done needs a session id prefix (see `deja last`)")
	}

	sel, err := cliarg.ParseSelector(selector)
	if err != nil {
		return idPrefixNeeded(dir, "done needs a session id prefix", "done needs a session id prefix (see `deja last`)")
	}
	if sel.Harness != "" && harness == "" {
		cand := sel.Harness
		if checkHarness(&cand) == nil {
			harness = cand
			sel.Clean = sel.ID
		}
	}

	h, id, title, err := resolveDoneTarget(dir, sel.Clean, harness, asJSON, "marking done")
	if err != nil {
		return err
	}
	already := policy.LoadDone().Has(h, id)
	if err := policy.MarkDone(h, id, time.Now()); err != nil {
		return fmt.Errorf("done: %w", err)
	}
	key := model.SessionKey(h, id)
	if asJSON {
		return json.NewEncoder(stdout).Encode(doneActionJSON{
			SchemaVersion: jsonout.Version,
			Session:       key,
			Harness:       h,
			ID:            id,
			Status:        model.StatusDone,
			Changed:       !already,
		})
	}
	if title != "" {
		fmt.Fprintf(stdout, "marked %s done: %s\n", safeForStatusline(key, 200), search.SafeNote(title))
	} else {
		fmt.Fprintf(stdout, "marked %s done\n", safeForStatusline(key, 200))
	}
	return nil
}

func resolveDoneTarget(dir, idOrPrefix, harness string, asJSON bool, action string) (string, string, string, error) {
	var s model.Session
	var ok bool
	var err error
	if harness != "" {
		_ = ensureForCLIRead(dir)
		s, ok, err = index.FindByIdentity(dir, harness, idOrPrefix)
		if err == nil && !ok {
			s, ok = findByPrefixHarness(dir, idOrPrefix, harness)
			if ok {
				if asJSON {
					err = ambiguousJSONPrefixIn(dir, idOrPrefix, harness)
				} else {
					noteAmbiguousPrefixIn(dir, idOrPrefix, harness, action)
				}
			}
		}
	} else {
		s, ok, err = findByPrefix(dir, idOrPrefix)
		if err == nil && ok {
			if asJSON {
				err = ambiguousJSONPrefix(dir, idOrPrefix)
			} else {
				noteAmbiguousPrefix(dir, idOrPrefix, action)
			}
		}
	}
	if err != nil {
		return "", "", "", err
	}
	if ok {
		if s.Harness == model.NotesHarness {
			origin, noteTitle, _, isPromoted := promotedNoteSource(s.ID)
			if !isPromoted {
				return "", "", "", fmt.Errorf("%q is a note you wrote, not a session", idOrPrefix)
			}
			oh, oid, hasSep := strings.Cut(origin, ":")
			if hasSep && oh != "" && oid != "" {
				return oh, oid, strings.TrimSpace(noteTitle), nil
			}
		}
		if err := checkPromoteAllowed(dir, idOrPrefix, s); err != nil {
			return "", "", "", err
		}
		title := strings.TrimSpace(s.Title)
		if title == "" {
			title = firstUserTitle(s)
		}
		return s.Harness, s.ID, title, nil
	}
	// A live session closed straight from Herdr can be marked done before the
	// background indexer has ingested its transcript. When the caller supplied a
	// verified harness and an un-elided session id, record the mark directly so
	// it takes effect as soon as the transcript is indexed.
	if harness != "" && len(idOrPrefix) >= 8 && !strings.Contains(idOrPrefix, "…") {
		return harness, idOrPrefix, "", nil
	}
	return "", "", "", noSessionMatches(dir, idOrPrefix)
}

func runUndoDone(dir, raw, harness string, asJSON bool, stdout io.Writer) error {
	sel, err := cliarg.ParseSelector(raw)
	if err != nil {
		return errors.New("done: --undo needs a session id prefix — `deja done --list` names marked sessions")
	}
	idPart := sel.Clean
	if sel.Harness != "" && harness == "" {
		cand := sel.Harness
		if checkHarness(&cand) == nil {
			harness = cand
			idPart = sel.ID
		}
	}
	// Match directly against done.json first so a mark can be cleared without
	// rebuilding or even when the transcript has since been removed.
	if h, id, matched, ambigErr := matchStoredDone(policy.LoadDone(), harness, idPart); ambigErr != nil {
		return ambigErr
	} else if matched {
		had, uerr := policy.UnmarkDone(h, id)
		if uerr != nil {
			return fmt.Errorf("done: %w", uerr)
		}
		return writeUndoResult(stdout, h, id, had, asJSON)
	}

	h, id, _, rerr := resolveDoneTarget(dir, idPart, harness, asJSON, "reopening")
	if rerr != nil {
		return rerr
	}
	had, uerr := policy.UnmarkDone(h, id)
	if uerr != nil {
		return fmt.Errorf("done: %w", uerr)
	}
	if !had && !asJSON {
		return fmt.Errorf("done: %s is not marked done", safeForStatusline(model.SessionKey(h, id), 200))
	}
	return writeUndoResult(stdout, h, id, had, asJSON)
}

func matchStoredDone(done policy.Done, harness, prefix string) (string, string, bool, error) {
	if len(done) == 0 || prefix == "" {
		return "", "", false, nil
	}
	type pair struct{ h, id string }
	var matches []pair
	for key := range done {
		h, id, ok := strings.Cut(key, ":")
		if !ok {
			continue
		}
		if harness != "" && !strings.EqualFold(h, harness) {
			continue
		}
		if id == prefix {
			return h, id, true, nil
		}
		if strings.HasPrefix(id, prefix) {
			matches = append(matches, pair{h, id})
		}
	}
	if len(matches) == 1 {
		return matches[0].h, matches[0].id, true, nil
	}
	if len(matches) > 1 {
		return "", "", false, fmt.Errorf("done: %d marked sessions match %q — `deja done --list` prints full ids", len(matches), prefix)
	}
	return "", "", false, nil
}

func writeUndoResult(stdout io.Writer, harness, id string, changed, asJSON bool) error {
	key := model.SessionKey(harness, id)
	if asJSON {
		return json.NewEncoder(stdout).Encode(doneActionJSON{
			SchemaVersion: jsonout.Version,
			Session:       key,
			Harness:       harness,
			ID:            id,
			Status:        "",
			Changed:       changed,
		})
	}
	fmt.Fprintf(stdout, "reopened %s\n", safeForStatusline(key, 200))
	return nil
}

func printDoneList(stdout io.Writer, harness string, asJSON bool) error {
	done := policy.LoadDone()
	rows := make([]doneRowJSON, 0, len(done))
	type timedRow struct {
		row doneRowJSON
		at  time.Time
	}
	var timed []timedRow
	for key, at := range done {
		h, id, ok := strings.Cut(key, ":")
		if !ok {
			continue
		}
		if harness != "" && !strings.EqualFold(h, harness) {
			continue
		}
		stamp := ""
		if !at.IsZero() {
			stamp = at.UTC().Format(time.RFC3339)
		}
		timed = append(timed, timedRow{
			row: doneRowJSON{
				Session: model.SessionKey(h, id),
				Harness: h,
				ID:      id,
				Status:  model.StatusDone,
				DoneAt:  stamp,
			},
			at: at,
		})
	}
	sort.Slice(timed, func(i, j int) bool {
		if timed[i].at.Equal(timed[j].at) {
			return timed[i].row.Session < timed[j].row.Session
		}
		return timed[i].at.After(timed[j].at)
	})
	for _, tr := range timed {
		rows = append(rows, tr.row)
	}
	if asJSON {
		return json.NewEncoder(stdout).Encode(doneListJSON{
			SchemaVersion: jsonout.Version,
			Sessions:      rows,
		})
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "deja: no sessions marked done")
		return nil
	}
	for _, r := range rows {
		when := "-"
		if t, err := time.Parse(time.RFC3339, r.DoneAt); err == nil && !t.IsZero() {
			when = search.DisplayDate(t)
		}
		fmt.Fprintf(stdout, "%s  %s\n", safeForStatusline(r.Session, 200), when)
	}
	return nil
}
