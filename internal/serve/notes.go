package serve

import (
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
)

const (
	maxNotesReturned   = 200
	maxRecallsReturned = 100
	maxNoteBodyBytes   = 6 << 10
)

func statStampForFile(path string) string {
	if path == "" {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil {
		return path + ":missing"
	}
	return path + ":" + fi.ModTime().UTC().Format(time.RFC3339Nano) + ":" + strconv.FormatInt(fi.Size(), 10)
}

func (e *Engine) notesAndRecallsStamp(snap *catalogSnapshot) string {
	notesPath := sources.NotesFile()
	repoNotesPath := sources.RepoNotesFile("")
	injPath := usage.SnapshotPath(e.cfg.IndexDir)
	return snap.stamp + "|" +
		snap.policyStamp + "|" +
		policyFileStamp() + "|" +
		statStampForFile(notesPath) + "|" +
		statStampForFile(repoNotesPath) + "|" +
		statStampForFile(injPath) + "|" +
		snap.noteMetaSig
}

// NotesAndRecalls returns policy-filtered, redacted promoted/synced notes and
// recent recall injection snapshots matching cmd/deja/view.go semantics.
func (e *Engine) NotesAndRecalls() NotesRecallsResponse {
	snap := e.snapshot()
	stamp := e.notesAndRecallsStamp(snap)
	e.cacheMu.Lock()
	if e.notesCacheOK && e.notesCacheStamp == stamp {
		cached := e.notesCacheResp
		e.cacheMu.Unlock()
		return NotesRecallsResponse{
			Notes:           slices.Clone(cached.Notes),
			TotalNotes:      cached.TotalNotes,
			NotesWithheld:   cached.NotesWithheld,
			Recalls:         slices.Clone(cached.Recalls),
			TotalRecalls:    cached.TotalRecalls,
			RecallsWithheld: cached.RecallsWithheld,
			PolicyRule:      cached.PolicyRule,
		}
	}
	e.cacheMu.Unlock()

	pol := policy.Load()
	gate := newLivePolicyGate(pol, policy.ActivationSearch)
	liveHidden := maps.Clone(snap.hiddenProjects)
	if liveHidden == nil {
		liveHidden = make(map[string]bool)
	}

	// 1. Local promoted notes, standalone `deja remember` notes, and synced lifecycle decisions.
	loaded := sources.LoadPromotedNotes()
	keptNotes := make([]sources.PromotedNote, 0, len(loaded))
	seenNote := make(map[string]bool, len(loaded)+16)
	for _, n := range loaded {
		if n.Project != "" && !pol.Allows(policy.ActivationSearch, n.Project) {
			continue
		}
		keptNotes = append(keptNotes, n)
		seenNote[noteDedupeKey(n.Project, n.Text)] = true
	}
	notesWithheld := len(loaded) - len(keptNotes)

	// 1b. Standalone `deja remember` notes from notes.jsonl / .deja/notes.jsonl.
	for _, s := range sources.LoadNotes() {
		if s.IsPromotedNote() || len(s.Messages) == 0 {
			continue
		}
		if s.Project != "" && !pol.Allows(policy.ActivationSearch, s.Project) {
			notesWithheld += len(s.Messages)
			continue
		}
		for _, msg := range s.Messages {
			txt := strings.TrimSpace(msg.Text)
			if txt == "" {
				continue
			}
			dk := noteDedupeKey(s.Project, txt)
			if seenNote[dk] {
				continue
			}
			seenNote[dk] = true
			at := msg.Time
			if at.IsZero() {
				at = s.Updated
			}
			keptNotes = append(keptNotes, sources.PromotedNote{
				Project: s.Project,
				State:   "remembered",
				Title:   firstLineOfNote(txt),
				Text:    txt,
				At:      at,
			})
		}
	}

	// 1c. Synced lifecycle decisions & indexed standalone `deja` remember sessions.
	for _, ent := range snap.entries {
		if gate.blocked(ent) {
			if ent != nil && ent.meta.Project != "" && !pol.Allows(policy.ActivationSearch, ent.meta.Project) {
				liveHidden[ent.meta.Project] = true
			}
			continue
		}
		m := ent.meta
		if m.Lifecycle != "" && sources.NoteStates[m.Lifecycle] {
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
			seenNote[noteDedupeKey(m.Project, text)] = true
			continue
		}
		if m.Harness != model.NotesHarness || m.Lifecycle != "" || m.IsPromotedNote() {
			continue
		}
		full, ok, err := e.loadSessionCached(snap.stamp, m.Harness, m.ID, m.Path)
		if err == nil && ok && len(full.Messages) > 0 {
			for _, msg := range full.Messages {
				txt := strings.TrimSpace(msg.Text)
				if txt == "" {
					continue
				}
				dk := noteDedupeKey(m.Project, txt)
				if seenNote[dk] {
					continue
				}
				seenNote[dk] = true
				at := msg.Time
				if at.IsZero() {
					at = m.Updated
				}
				keptNotes = append(keptNotes, sources.PromotedNote{
					Project: m.Project,
					State:   "remembered",
					Title:   firstLineOfNote(txt),
					Text:    txt,
					At:      at,
				})
			}
			continue
		}
		if txt := strings.TrimSpace(m.Title); txt != "" {
			dk := noteDedupeKey(m.Project, txt)
			if !seenNote[dk] {
				seenNote[dk] = true
				keptNotes = append(keptNotes, sources.PromotedNote{
					Project: m.Project,
					State:   "remembered",
					Title:   firstLineOfNote(txt),
					Text:    txt,
					At:      m.Updated,
				})
			}
		}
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
		if snapshotWithheld(pol, sn, liveHidden) {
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

	resp := NotesRecallsResponse{
		Notes:           notes,
		TotalNotes:      totalNotes,
		NotesWithheld:   notesWithheld,
		Recalls:         recalls,
		TotalRecalls:    totalRecalls,
		RecallsWithheld: recallsWithheld,
		PolicyRule:      policy.ActivationSearch + ": " + pol.Describe(policy.ActivationSearch),
	}
	e.cacheMu.Lock()
	e.notesCacheStamp = stamp
	e.notesCacheResp = resp
	e.notesCacheOK = true
	e.cacheMu.Unlock()
	return NotesRecallsResponse{
		Notes:           slices.Clone(resp.Notes),
		TotalNotes:      resp.TotalNotes,
		NotesWithheld:   resp.NotesWithheld,
		Recalls:         slices.Clone(resp.Recalls),
		TotalRecalls:    resp.TotalRecalls,
		RecallsWithheld: resp.RecallsWithheld,
		PolicyRule:      resp.PolicyRule,
	}
}

func noteDedupeKey(project, text string) string {
	return strings.TrimSpace(project) + "\x00" + strings.TrimSpace(text)
}

func firstLineOfNote(text string) string {
	for line := range strings.SplitSeq(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return clipRunes(trimmed, 120)
		}
	}
	return ""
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
