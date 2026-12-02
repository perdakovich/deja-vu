package usage

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/atomicfile"
)

const (
	episodeWindow = 30 * time.Minute
	zoomWindow    = 10 * time.Minute

	actrTauFloorHrs = 0.25 // 15 minutes
	actrDecayD      = 0.50
	actrAlphaPlus   = 0.35
	actrAlphaMinus  = 0.15
	actrKappa       = 2.50

	skipAboveWeight = 0.25
	skipAbandonW    = 0.12

	// Bounding cumulative skip impulses prevents chronic hubs from saturating
	// float64 tanh to exact -1.0 (preserving 0.85 < M_ACTR < 1.35 strictly)
	// while still letting future genuine opens recover.
	actrMaxSkipWeightSum = 20.0
	actrMaxNegTrace      = 15.0
	actrClampActivation  = 25.0

	coOpenMaxPerEpisode = 25
)

// ACTRState is the O(1)-space Petrov (2006) rotation accumulator stored per
// session when .usage.jsonl drops events older than keepWindow.
type ACTRState struct {
	EpisodicOpens uint32  `json:"opens"`
	DwellPages    uint32  `json:"dwell,omitempty"`
	SkipWeightSum float64 `json:"skip_w,omitempty"`
	FirstOpenUnix int64   `json:"first_open,omitempty"`
	LastOpenUnix  int64   `json:"last_open,omitempty"`
	FirstSkipUnix int64   `json:"first_skip,omitempty"`
	LastSkipUnix  int64   `json:"last_skip,omitempty"`
}

// CoOpenEdge represents a Memex associative trail between two distinct sessions
// explicitly opened within the same 30-minute caller episode.
type CoOpenEdge struct {
	A      string
	B      string
	Weight float32
	Count  int
}

// ACTRPath returns the sibling state file path for persisted rotated ACT-R
// accumulators so they survive full index rebuilds alongside .usage.jsonl.
func ACTRPath(indexDir string) string {
	return strings.TrimSuffix(indexDir, string(filepath.Separator)) + ".usage.actr.json"
}

func actrPathForLog(logPath string) string {
	if base, ok := strings.CutSuffix(logPath, ".usage.jsonl"); ok {
		return base + ".usage.actr.json"
	}
	return logPath + ".actr.json"
}

func callerEpisodeKey(e Event) string {
	if e.Into != "" {
		return "into:" + e.Into
	}
	return "anon:" + e.Kind
}

func coOpenCallerKey(e Event) string {
	if e.Into != "" {
		return "into:" + e.Into
	}
	return "anon"
}

type timedEvent struct {
	e    Event
	kept bool
}

type openEpisode struct {
	sessionID string
	startTime time.Time
	lastTime  time.Time
	pages     int
	anyKept   bool
}

type skipImpulse struct {
	sessionID string
	at        time.Time
	weight    float64
	kept      bool
}

// extractEpisodesAndSkips computes deduplicated episodic opens and Craswell
// cascade skip impulses over events already filtered and sorted chronologically.
func extractEpisodesAndSkips(events []timedEvent, now time.Time) ([]openEpisode, []skipImpulse) {
	type epKey struct {
		sessionID string
		callerKey string
	}
	var episodes []openEpisode
	activeEp := make(map[epKey]int)

	for _, te := range events {
		e := te.e
		if !explicitOpen(e) || len(e.SessionIDs) == 0 {
			continue
		}
		ck := callerEpisodeKey(e)
		seenInEvent := make(map[string]bool, len(e.SessionIDs))
		for _, id := range e.SessionIDs {
			if id == "" || seenInEvent[id] {
				continue
			}
			seenInEvent[id] = true
			k := epKey{sessionID: id, callerKey: ck}
			if idx, ok := activeEp[k]; ok {
				ep := &episodes[idx]
				if !e.Time.After(ep.lastTime.Add(episodeWindow)) {
					ep.lastTime = e.Time
					ep.pages++
					if te.kept {
						ep.anyKept = true
					}
					continue
				}
			}
			activeEp[k] = len(episodes)
			episodes = append(episodes, openEpisode{
				sessionID: id,
				startTime: e.Time,
				lastTime:  e.Time,
				pages:     1,
				anyKept:   te.kept,
			})
		}
	}

	var skips []skipImpulse
	for i, te := range events {
		e := te.e
		if e.Kind != KindRecall || e.Empty || len(e.SessionIDs) == 0 {
			continue
		}
		rankOf := make(map[string]int, len(e.SessionIDs))
		for idx, id := range e.SessionIDs {
			if id == "" {
				continue
			}
			if _, exists := rankOf[id]; !exists {
				rankOf[id] = idx + 1 // 1-based rank
			}
		}
		if len(rankOf) == 0 {
			continue
		}

		maxClickedRank := 0
		clickedRanks := make(map[int]bool)
		sawLaterQuery := false

		for j := i + 1; j < len(events); j++ {
			next := events[j].e
			if next.Time.After(e.Time.Add(zoomWindow)) {
				break
			}
			callerMatches := e.Into == "" || next.Into == e.Into
			if !callerMatches {
				continue
			}
			if (next.Kind == KindRecall || next.Kind == KindSearch) && len(next.SessionIDs) > 0 {
				sawLaterQuery = true
			}
			if explicitOpen(next) {
				for _, openedID := range next.SessionIDs {
					if r, ok := rankOf[openedID]; ok {
						clickedRanks[r] = true
						if r > maxClickedRank {
							maxClickedRank = r
						}
					}
				}
			}
		}

		if maxClickedRank > 0 {
			// Case 1: Explicit click at r_max; penalize only unclicked slots strictly above r_max within top-5.
			limit := min(5, maxClickedRank-1)
			for r := 1; r <= limit; r++ {
				if clickedRanks[r] {
					continue
				}
				id := e.SessionIDs[r-1]
				if id == "" {
					continue
				}
				pExam := 1.0 / math.Log2(float64(1+r))
				skips = append(skips, skipImpulse{
					sessionID: id,
					at:        e.Time,
					weight:    skipAboveWeight * pExam,
					kept:      te.kept,
				})
			}
		} else if sawLaterQuery || now.Sub(e.Time) >= zoomWindow {
			// Case 2: Abandoned / reformulated top-5 listing.
			limit := min(5, len(e.SessionIDs))
			for r := 1; r <= limit; r++ {
				id := e.SessionIDs[r-1]
				if id == "" {
					continue
				}
				pExam := 1.0 / math.Log2(float64(1+r))
				skips = append(skips, skipImpulse{
					sessionID: id,
					at:        e.Time,
					weight:    skipAbandonW * pExam,
					kept:      te.kept,
				})
			}
		}
	}

	return episodes, skips
}

func foldDroppedIntoACTR(logPath string, all []Event, keepMask []bool) {
	if len(all) == 0 || len(keepMask) != len(all) {
		return
	}
	hasDropped := false
	for _, kept := range keepMask {
		if !kept {
			hasDropped = true
			break
		}
	}
	if !hasDropped {
		return
	}

	events := make([]timedEvent, len(all))
	for i, e := range all {
		events[i] = timedEvent{e: e, kept: keepMask[i]}
	}
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].e.Time.Before(events[j].e.Time)
	})

	now := time.Now().UTC()
	episodes, skips := extractEpisodesAndSkips(events, now)

	// Check whether any dropped episode or skip actually contributes to state.
	needWrite := false
	for _, ep := range episodes {
		if !ep.anyKept {
			needWrite = true
			break
		}
	}
	if !needWrite {
		for _, sk := range skips {
			if !sk.kept {
				needWrite = true
				break
			}
		}
	}
	if !needWrite {
		return
	}

	actrPath := actrPathForLog(logPath)
	perm := atomicfile.SharedPerm(logPath, 0o600)
	withLogLock(actrPath, func() {
		states := loadACTRState(actrPath)
		if states == nil {
			states = make(map[string]ACTRState)
		}
		for _, ep := range episodes {
			if ep.anyKept {
				// Episode still has retained events in .usage.jsonl; fold once it leaves completely.
				continue
			}
			st := states[ep.sessionID]
			st.EpisodicOpens++
			boundedPages := uint32(1 + min(ep.pages-1, 3))
			st.DwellPages += boundedPages
			ts := ep.startTime.Unix()
			if ts > 0 {
				if st.FirstOpenUnix == 0 || ts < st.FirstOpenUnix {
					st.FirstOpenUnix = ts
				}
				if ts > st.LastOpenUnix {
					st.LastOpenUnix = ts
				}
			}
			states[ep.sessionID] = st
		}
		for _, sk := range skips {
			if sk.kept || sk.weight <= 0 {
				continue
			}
			st := states[sk.sessionID]
			st.SkipWeightSum += sk.weight
			if st.SkipWeightSum > actrMaxSkipWeightSum {
				st.SkipWeightSum = actrMaxSkipWeightSum
			}
			ts := sk.at.Unix()
			if ts > 0 {
				if st.FirstSkipUnix == 0 || ts < st.FirstSkipUnix {
					st.FirstSkipUnix = ts
				}
				if ts > st.LastSkipUnix {
					st.LastSkipUnix = ts
				}
			}
			states[sk.sessionID] = st
		}
		saveACTRState(actrPath, states, perm)
	})
}

func loadACTRState(path string) map[string]ACTRState {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return nil
	}
	var states map[string]ACTRState
	if json.Unmarshal(b, &states) != nil {
		return nil
	}
	return states
}

func saveACTRState(path string, states map[string]ACTRState, perm os.FileMode) {
	if len(states) == 0 {
		return
	}
	if err := atomicfile.MkdirSharedAll(filepath.Dir(path)); err != nil {
		return
	}
	b, err := json.Marshal(states)
	if err != nil {
		return
	}
	_ = atomicfile.Write(path, b, perm)
}

func hoursSinceTime(now, t time.Time) float64 {
	if t.IsZero() {
		return actrTauFloorHrs
	}
	h := now.Sub(t).Hours()
	if math.IsNaN(h) || math.IsInf(h, 0) || h < actrTauFloorHrs {
		return actrTauFloorHrs
	}
	return h
}

func hoursSinceUnix(now time.Time, unixSec int64) float64 {
	if unixSec <= 0 {
		return actrTauFloorHrs
	}
	return hoursSinceTime(now, time.Unix(unixSec, 0).UTC())
}

// petrovKernel evaluates Petrov's (2006) closed-form power-law integral over
// [T_last, T_first], falling back smoothly to T_mid^-d when T_first ≈ T_last.
func petrovKernel(tFirst, tLast, d float64) float64 {
	if tFirst < tLast {
		tFirst, tLast = tLast, tFirst
	}
	if tLast < actrTauFloorHrs {
		tLast = actrTauFloorHrs
	}
	if tFirst < actrTauFloorHrs {
		tFirst = actrTauFloorHrs
	}
	diff := tFirst - tLast
	if diff <= 0.25 {
		tMid := 0.5 * (tFirst + tLast)
		return math.Pow(tMid, -d)
	}
	return (math.Pow(tFirst, 1-d) - math.Pow(tLast, 1-d)) / ((1 - d) * diff)
}

// ACTRUtility returns a bounded cognitive utility multiplier per session ID in
// the strict open interval (0.85, 1.35), combining ACT-R power-law base-level
// activation over deduplicated episodic opens, Craswell cascade position-debiased
// skip demotion, and Petrov O(1) rotated history state.
func ACTRUtility(indexDir string, now time.Time) map[string]float64 {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	persisted := loadACTRState(ACTRPath(indexDir))

	rawEvents := read(Path(indexDir))
	var events []timedEvent
	for _, e := range rawEvents {
		if ahead(e.Time, now) || e.Time.After(now.Add(5*time.Second)) {
			continue
		}
		events = append(events, timedEvent{e: e})
	}
	if len(events) == 0 && len(persisted) == 0 {
		return nil
	}
	sort.SliceStable(events, func(i, j int) bool {
		return events[i].e.Time.Before(events[j].e.Time)
	})

	episodes, skips := extractEpisodesAndSkips(events, now)

	ePlus := make(map[string]float64)
	eMinus := make(map[string]float64)

	for _, ep := range episodes {
		uDwell := 1.0 + 0.15*float64(min(ep.pages-1, 3))
		tau := hoursSinceTime(now, ep.startTime)
		ePlus[ep.sessionID] += uDwell * math.Pow(tau, -actrDecayD)
	}

	for _, sk := range skips {
		if sk.weight <= 0 {
			continue
		}
		tau := hoursSinceTime(now, sk.at)
		eMinus[sk.sessionID] += sk.weight * math.Pow(tau, -actrDecayD)
	}

	// Fold rotated Petrov O(1) history state.
	for id, st := range persisted {
		if st.EpisodicOpens > 0 {
			extra := 0.0
			if st.DwellPages > st.EpisodicOpens {
				extra = float64(st.DwellPages-st.EpisodicOpens) / float64(st.EpisodicOpens)
				if extra > 3.0 {
					extra = 3.0
				}
			}
			avgU := 1.0 + 0.15*extra
			tLast := hoursSinceUnix(now, st.LastOpenUnix)
			tFirst := tLast
			if st.FirstOpenUnix > 0 {
				tFirst = hoursSinceUnix(now, st.FirstOpenUnix)
			}
			ePlus[id] += float64(st.EpisodicOpens) * avgU * petrovKernel(tFirst, tLast, actrDecayD)
		}
		if st.SkipWeightSum > 0 && !math.IsNaN(st.SkipWeightSum) {
			wSum := st.SkipWeightSum
			if math.IsInf(wSum, 1) || wSum > actrMaxSkipWeightSum {
				wSum = actrMaxSkipWeightSum
			}
			tLast := hoursSinceUnix(now, st.LastSkipUnix)
			tFirst := tLast
			if st.FirstSkipUnix > 0 {
				tFirst = hoursSinceUnix(now, st.FirstSkipUnix)
			}
			eMinus[id] += wSum * petrovKernel(tFirst, tLast, actrDecayD)
		}
	}

	allIDs := make(map[string]struct{}, len(ePlus)+len(eMinus))
	for id := range ePlus {
		allIDs[id] = struct{}{}
	}
	for id := range eMinus {
		allIDs[id] = struct{}{}
	}
	if len(allIDs) == 0 {
		return nil
	}

	out := make(map[string]float64, len(allIDs))
	for id := range allIDs {
		neg := eMinus[id]
		if neg > actrMaxNegTrace {
			neg = actrMaxNegTrace
		}
		a := ePlus[id] - neg
		if math.IsNaN(a) {
			a = 0
		} else if a > actrClampActivation {
			a = actrClampActivation
		} else if a < -actrClampActivation {
			a = -actrClampActivation
		}
		var m float64
		if a >= 0 {
			m = 1.0 + actrAlphaPlus*math.Tanh(a/actrKappa)
		} else {
			m = 1.0 + actrAlphaMinus*math.Tanh(a/actrKappa)
		}
		out[id] = m
	}
	return out
}

// CoOpenEdges builds Memex co-open edges for distinct sessions explicitly opened
// within the same 30-minute caller episode, decayed by tau^-0.5 and dampened by
// both episode fan-out 1/(k-1) and global co-open degree 1/sqrt(deg(A)*deg(B)).
func CoOpenEdges(indexDir string, now time.Time) []CoOpenEdge {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var opens []Event
	for _, e := range read(Path(indexDir)) {
		if ahead(e.Time, now) || e.Time.After(now.Add(5*time.Second)) {
			continue
		}
		if !explicitOpen(e) || len(e.SessionIDs) == 0 {
			continue
		}
		opens = append(opens, e)
	}
	if len(opens) == 0 {
		return nil
	}
	sort.SliceStable(opens, func(i, j int) bool {
		return opens[i].Time.Before(opens[j].Time)
	})

	type epTrail struct {
		lastTime time.Time
		sessions []string
		seen     map[string]bool
	}
	active := make(map[string]*epTrail)
	var finished []epTrail

	flush := func(ck string) {
		if tr, ok := active[ck]; ok {
			if len(tr.sessions) >= 2 {
				finished = append(finished, *tr)
			}
			delete(active, ck)
		}
	}

	for _, e := range opens {
		ck := coOpenCallerKey(e)
		tr, ok := active[ck]
		if ok && e.Time.After(tr.lastTime.Add(episodeWindow)) {
			flush(ck)
			ok = false
		}
		if !ok {
			tr = &epTrail{
				lastTime: e.Time,
				seen:     make(map[string]bool, 4),
			}
			active[ck] = tr
		} else {
			tr.lastTime = e.Time
		}
		for _, id := range e.SessionIDs {
			if id == "" || tr.seen[id] {
				continue
			}
			if len(tr.sessions) >= coOpenMaxPerEpisode {
				break
			}
			tr.seen[id] = true
			tr.sessions = append(tr.sessions, id)
		}
	}
	for ck := range active {
		flush(ck)
	}
	if len(finished) == 0 {
		return nil
	}

	type pair struct{ a, b string }
	rawWeight := make(map[pair]float64)
	pairCount := make(map[pair]int)

	for _, tr := range finished {
		k := len(tr.sessions)
		if k < 2 {
			continue
		}
		tau := hoursSinceTime(now, tr.lastTime)
		wEp := math.Pow(tau, -actrDecayD) / float64(k-1)
		for i := 0; i < k; i++ {
			for j := i + 1; j < k; j++ {
				a, b := tr.sessions[i], tr.sessions[j]
				if a == b {
					continue
				}
				if a > b {
					a, b = b, a
				}
				p := pair{a: a, b: b}
				rawWeight[p] += wEp
				pairCount[p]++
			}
		}
	}
	if len(rawWeight) == 0 {
		return nil
	}

	deg := make(map[string]int)
	for p := range rawWeight {
		deg[p.a]++
		deg[p.b]++
	}

	out := make([]CoOpenEdge, 0, len(rawWeight))
	for p, rw := range rawWeight {
		damp := math.Sqrt(float64(deg[p.a]) * float64(deg[p.b]))
		if damp < 1 {
			damp = 1
		}
		out = append(out, CoOpenEdge{
			A:      p.a,
			B:      p.b,
			Weight: float32(rw / damp),
			Count:  pairCount[p],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Weight != out[j].Weight {
			return out[i].Weight > out[j].Weight
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].A != out[j].A {
			return out[i].A < out[j].A
		}
		return out[i].B < out[j].B
	})
	return out
}
