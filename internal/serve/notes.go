package serve

import (
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
)

const (
	maxNotesReturned   = 200
	maxRecallsReturned = 100
	maxNoteBodyBytes   = 6 << 10
)

// NotesAndRecalls returns policy-filtered, redacted promoted/synced notes and
// recent recall injection snapshots matching cmd/deja/view.go semantics.
func (e *Engine) NotesAndRecalls() NotesRecallsResponse {
	snap := e.snapshot()
	pol := policy.Load()

	// 1. Local promoted notes + synced lifecycle decisions.
	loaded := sources.LoadPromotedNotes()
	keptNotes := make([]sources.PromotedNote, 0, len(loaded))
	for _, n := range loaded {
		if n.Project != "" && !pol.Allows(policy.ActivationSearch, n.Project) {
			continue
		}
		keptNotes = append(keptNotes, n)
	}
	notesWithheld := len(loaded) - len(keptNotes)

	for _, ent := range snap.entries {
		m := ent.meta
		if m.Lifecycle == "" || !sources.NoteStates[m.Lifecycle] {
			continue
		}
		text := strings.TrimSpace(m.LifecycleNote)
		if text == "" {
			text = m.Title
		}
		keptNotes = append(keptNotes, sources.PromotedNote{
			Project: m.Project,
			State:   m.Lifecycle,
			Title:   m.Title,
			Text:    text,
			At:      m.LifecycleTime(),
		})
	}
	sort.SliceStable(keptNotes, func(i, j int) bool {
		return keptNotes[i].At.After(keptNotes[j].At)
	})
	totalNotes := len(keptNotes)
	if len(keptNotes) > maxNotesReturned {
		keptNotes = keptNotes[:maxNotesReturned]
	}

	notes := make([]NoteItem, 0, len(keptNotes))
	for _, n := range keptNotes {
		tags := make([]string, 0, len(n.Tags))
		for _, t := range n.Tags {
			if st := safePath(t); st != "" {
				tags = append(tags, st)
			}
		}
		notes = append(notes, NoteItem{
			Project: safePath(n.Project),
			State:   n.State,
			Title:   safeNoteTitle(n.Title),
			Text:    clipNoteBody(safeText(n.Text)),
			Tags:    tags,
			At:      formatDay(n.At),
		})
	}

	// 2. Recall injection snapshots.
	allRecalls := usage.Snapshots(e.cfg.IndexDir, 0)
	keptRecalls := make([]usage.Snapshot, 0, len(allRecalls))
	for _, sn := range allRecalls {
		if snapshotWithheld(pol, sn, snap.hiddenProjects) {
			continue
		}
		keptRecalls = append(keptRecalls, sn)
	}
	recallsWithheld := len(allRecalls) - len(keptRecalls)
	totalRecalls := len(keptRecalls)
	if len(keptRecalls) > maxRecallsReturned {
		keptRecalls = keptRecalls[:maxRecallsReturned]
	}

	recalls := make([]RecallItem, 0, len(keptRecalls))
	for _, sn := range keptRecalls {
		terms := make([]string, 0, len(sn.Terms))
		for _, t := range sn.Terms {
			terms = append(terms, safeLine(t))
		}
		recalls = append(recalls, RecallItem{
			Time:     sn.Time.Local().Format("2006-01-02 15:04"),
			Kind:     safeLine(sn.Kind),
			Sessions: sn.Sessions,
			Bytes:    sn.Bytes,
			Policy:   safeLine(sn.Policy),
			Terms:    terms,
			Digest:   safeText(sn.Digest),
		})
	}

	return NotesRecallsResponse{
		Notes:           notes,
		TotalNotes:      totalNotes,
		NotesWithheld:   notesWithheld,
		Recalls:         recalls,
		TotalRecalls:    totalRecalls,
		RecallsWithheld: recallsWithheld,
		PolicyRule:      snap.policyRule,
	}
}

func clipNoteBody(s string) string {
	if len(s) <= maxNoteBodyBytes {
		return s
	}
	cut := maxNoteBodyBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
