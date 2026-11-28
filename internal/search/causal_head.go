package search

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/sources"
)

// Causal survival: a session whose written lines are still in the repository
// at HEAD did work that lasted; one whose lines are gone was an experiment
// that was rolled back. The written side is already indexed as FNV-1a line
// hashes (sources.RoleWrote), so the check is a set intersection against the
// files on disk — no git fork, no diff.
//
// The lift only ever raises a score. A rolled-back experiment is still the
// record of what did not work, and a session that wrote nothing, or wrote
// outside this repository, or a query run outside any repository, is left at
// exactly 1.00×.

// causalSurvivalCeiling is the most a fully surviving edit is lifted: the
// weight a curated note gets over a raw transcript (promotedNoteBoost). Code
// that is still in the tree is distilled truth of the same rank.
const causalSurvivalCeiling = promotedNoteBoost

// causalMaxFiles bounds the files read from disk per query.
const causalMaxFiles = 6

// causalWindow is how many leading hits are considered.
const causalWindow = 10

// causalMaxFileBytes bounds one file read: a generated or vendored blob is
// not what a session's edit is judged against.
const causalMaxFileBytes = 4 << 20

// RepoRoot is the nearest directory at or above dir holding a `.git` entry
// (a directory, or the file a linked worktree has), or "" outside any
// repository. Bounded to the path's depth; no git fork.
func RepoRoot(dir string) string {
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Lstat(filepath.Join(abs, ".git")); err == nil {
			return abs
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return ""
		}
		abs = parent
	}
}

// CausalSurvival lifts the leading hits whose written lines survive at HEAD in
// repoRoot and re-orders that window by the lifted strength. Hits outside the
// window, and every hit when repoRoot is "", are returned untouched.
func CausalSurvival(hits []Hit, repoRoot string) []Hit {
	if repoRoot == "" || len(hits) == 0 {
		return hits
	}
	n := min(len(hits), causalWindow)
	writes := make([]map[string][]uint64, n)
	freq := map[string]int{}
	for i := range n {
		writes[i] = repoWrites(hits[i].Session, repoRoot)
		for p := range writes[i] {
			freq[p]++
		}
	}
	if len(freq) == 0 {
		return hits
	}
	files := make([]string, 0, len(freq))
	for p := range freq {
		files = append(files, p)
	}
	sort.Slice(files, func(i, j int) bool {
		if freq[files[i]] != freq[files[j]] {
			return freq[files[i]] > freq[files[j]]
		}
		return files[i] < files[j]
	})
	if len(files) > causalMaxFiles {
		files = files[:causalMaxFiles]
	}
	head := make(map[string]map[uint64]bool, len(files))
	for _, p := range files {
		if set := headLines(p); set != nil {
			head[p] = set
		}
	}
	if len(head) == 0 {
		return hits
	}
	lifted := false
	factors := make([]float64, n)
	for i := range n {
		factors[i] = 1
		total, kept := 0, 0
		for p, hs := range writes[i] {
			set, ok := head[p]
			if !ok {
				continue
			}
			for _, h := range hs {
				total++
				if set[h] {
					kept++
				}
			}
		}
		if total == 0 || kept == 0 {
			continue
		}
		rho := float64(kept) / float64(total)
		f := 1 + (causalSurvivalCeiling-1)*rho
		// Bjork storage-strength (S) age-decay exemption: code still surviving
		// at HEAD is live ground truth, so recover age decay proportionally to
		// its survival ratio rho rather than halving older foundational code.
		if hits[i].Tier != TierRelevance && !hits[i].Session.Updated.IsZero() {
			if decay := freshnessDecay(hits[i].Session.Updated, (Options{}).Clock()); decay > 0 && decay < 1 {
				effectiveDecay := decay + rho*(1-decay)
				f *= effectiveDecay / decay
			}
		}
		factors[i] = f
		lifted = true
	}
	if !lifted {
		return hits
	}
	// Only a lifted hit moves, and only when the survival lift actually flips
	// its strength above the neighbour ahead of it: everything else keeps the
	// order it was ranked in. The relevance tier publishes rank positions as
	// its score, so checking pre[j-1] >= pre[j] prevents an unlifted hit with
	// lower raw weight (e.g. a promoted note) from being displaced unless the
	// lift itself crossed it.
	pre := make([]float64, n)
	post := make([]float64, n)
	lifts := make([]bool, n)
	for i := range n {
		pre[i] = strength(hits[i])
		post[i] = pre[i] * factors[i]
		if factors[i] > 1 {
			lifts[i] = true
			hits[i].Score *= factors[i]
			hits[i].LexRaw *= factors[i]
		}
	}
	for i := 1; i < n; i++ {
		if !lifts[i] {
			continue
		}
		for j := i; j > 0 && post[j] > post[j-1] && (pre[j-1] >= pre[j] || lifts[j-1]); j-- {
			hits[j-1], hits[j] = hits[j], hits[j-1]
			pre[j-1], pre[j] = pre[j], pre[j-1]
			post[j-1], post[j] = post[j], post[j-1]
			lifts[j-1], lifts[j] = lifts[j], lifts[j-1]
		}
	}
	LiftNotesAboveTheirSource(hits[:n])
	return hits
}

// cwdRepo is the repository the process is working in, or "" outside one.
// The CLI runs in the reader's checkout; a long-lived server usually does not,
// and there the survival lift is simply neutral.
func cwdRepo() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return RepoRoot(wd)
}

// strength is the score a re-order inside the window compares: the true
// lexical strength where a tier publishes rank positions as its score.
func strength(h Hit) float64 {
	if h.Tier == TierRelevance && h.LexRaw > 0 {
		return h.LexRaw
	}
	return h.Score
}

// repoWrites is what a session wrote inside repoRoot, by absolute path, with
// duplicate hashes per file collapsed so repeated edits do not skew the ratio.
func repoWrites(s model.Session, repoRoot string) map[string][]uint64 {
	var out map[string][]uint64
	var seen map[string]map[uint64]bool
	repoRoot = filepath.Clean(repoRoot)
	prefix := repoRoot
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	for _, m := range s.Messages {
		if m.Role != sources.RoleWrote {
			continue
		}
		p, hashes, ok := strings.Cut(m.Text, "\n")
		if !ok || p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(repoRoot, p)
		}
		p = filepath.Clean(p)
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		for f := range strings.FieldsSeq(hashes) {
			h, err := strconv.ParseUint(f, 16, 64)
			if err != nil {
				continue
			}
			if out == nil {
				out = map[string][]uint64{}
				seen = map[string]map[uint64]bool{}
			}
			if seen[p] == nil {
				seen[p] = map[uint64]bool{}
			}
			if seen[p][h] {
				continue
			}
			seen[p][h] = true
			out[p] = append(out[p], h)
		}
	}
	return out
}

type headKey struct {
	path  string
	mtime time.Time
	size  int64
}

// headCache keeps each file's line hashes for as long as its mtime and size
// say it has not changed, so the MCP server answering many recalls reads a
// file once per edit, not once per query.
var headCache = struct {
	sync.Mutex
	m map[string]headEntry
}{m: map[string]headEntry{}}

type headEntry struct {
	key  headKey
	sets map[uint64]bool
}

// headCacheMax bounds the cache; past it the cache starts over.
const headCacheMax = 256

// headLines is the set of written-line hashes the file holds now, or nil when
// it cannot be read.
func headLines(p string) map[uint64]bool {
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > causalMaxFileBytes {
		return nil
	}
	key := headKey{path: p, mtime: fi.ModTime(), size: fi.Size()}
	headCache.Lock()
	if e, ok := headCache.m[p]; ok && e.key == key {
		headCache.Unlock()
		return e.sets
	}
	headCache.Unlock()
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	set := map[uint64]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), causalMaxFileBytes)
	for sc.Scan() {
		if h, ok := sources.HashWrittenLine(sc.Text()); ok {
			set[h] = true
		}
	}
	if sc.Err() != nil {
		return nil
	}
	headCache.Lock()
	if len(headCache.m) >= headCacheMax {
		headCache.m = map[string]headEntry{}
	}
	headCache.m[p] = headEntry{key: key, sets: set}
	headCache.Unlock()
	return set
}

// headSupersedes reports whether cand structurally superseded stale on at least
// one shared written file in repoRoot: stale's lines were mostly replaced at
// HEAD (rho < 0.25) while cand's lines survive at HEAD (rho >= 0.50).
func headSupersedes(stale, cand model.Session, repoRoot string) bool {
	if repoRoot == "" || cand.GaveUp {
		return false
	}
	sw := repoWrites(stale, repoRoot)
	if len(sw) == 0 {
		return false
	}
	cw := repoWrites(cand, repoRoot)
	if len(cw) == 0 {
		return false
	}
	checked := 0
	for p, sHashes := range sw {
		cHashes, ok := cw[p]
		if !ok || len(sHashes) == 0 || len(cHashes) == 0 {
			continue
		}
		if checked >= causalMaxFiles {
			break
		}
		checked++
		set := headLines(p)
		if set == nil {
			continue
		}
		sKept := 0
		for _, h := range sHashes {
			if set[h] {
				sKept++
			}
		}
		cKept := 0
		for _, h := range cHashes {
			if set[h] {
				cKept++
			}
		}
		rhoStale := float64(sKept) / float64(len(sHashes))
		rhoCand := float64(cKept) / float64(len(cHashes))
		if rhoStale < 0.25 && rhoCand >= 0.50 {
			return true
		}
	}
	return false
}
