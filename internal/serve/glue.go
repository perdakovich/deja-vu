package serve

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/query"
	"github.com/vshulcz/deja-vu/internal/usage"
)

var (
	dejaCiteURIRE  = regexp.MustCompile(`(?i)deja://session/(?:([a-zA-Z0-9_-]+)/)?([A-Za-z0-9][A-Za-z0-9._-]{3,127})`)
	dejaCiteTagRE  = regexp.MustCompile(`(?i)\bdeja:(?:([a-zA-Z0-9_-]+):)?([A-Za-z0-9][A-Za-z0-9._-]{3,127})`)
	convCiteURIRE  = regexp.MustCompile(`(?i)conversation://([A-Za-z0-9][A-Za-z0-9._-]{5,127})`)
	dejaCLIShowRE  = regexp.MustCompile(`(?i)\bdeja\s+(?:show|inspect|ctx|context)\s+[` + "`" + `"']?(?:([a-zA-Z0-9_-]+):)?([A-Za-z0-9][A-Za-z0-9._-]{5,127})[` + "`" + `"']?`)
	recallBlockRE  = regexp.MustCompile(`(?is)(?:<deja-recall>.*?</deja-recall>|&lt;deja-recall&gt;.*?&lt;/deja-recall&gt;)`)
	noisyGlueFiles = map[string]bool{
		"readme.md":         true,
		"gemini.md":         true,
		"agents.md":         true,
		"claude.md":         true,
		"go.mod":            true,
		"go.sum":            true,
		"package.json":      true,
		"package-lock.json": true,
		"pnpm-lock.yaml":    true,
		"yarn.lock":         true,
		"cargo.toml":        true,
		"cargo.lock":        true,
		"makefile":          true,
		"dockerfile":        true,
		".gitignore":        true,
		"license":           true,
	}
	nonIDKeywords = map[string]bool{
		"session": true, "spine": true, "state": true, "effects": true,
		"lineage": true, "resources": true, "timeline": true, "compactions": true,
		"search": true, "recall": true, "orient": true, "blame": true,
		"stats": true, "serve": true, "help": true,
	}
)

type rawCitationRef struct {
	harnessHint string
	id          string
}

type coOpenPeer struct {
	entry  *catalogEntry
	count  int
	weight float32
}

type coOpenPair struct {
	from   *catalogEntry
	to     *catalogEntry
	count  int
	weight float32
}

type causalTransmuteEdge struct {
	from     *catalogEntry
	to       *catalogEntry
	fromTurn int
	op       string // "handoff" | "fork" | "merge"
}

type rawTransmuteSource struct {
	ref      rawCitationRef
	fromTurn int
}

type rawTransmuteSpec struct {
	op      string
	sources []rawTransmuteSource
}

type glueSnapshot struct {
	snap              *catalogSnapshot
	usageStamp        string
	stamp             string
	rawWornByID       map[string]int
	rawCoOpen         []usage.CoOpenEdge
	rawTransmuteByVer map[uint64][]rawTransmuteSpec
	byShortID         map[string][]*catalogEntry
	wornByID          map[string]int
	cites             map[string][]*catalogEntry
	citedBy           map[string][]*catalogEntry
	forkChildren      map[string][]*catalogEntry
	coOpenByKey       map[string][]coOpenPeer
	coOpenPairs       []coOpenPair
	transmuteEdges    []causalTransmuteEdge
	transmuteIn       map[string][]causalTransmuteEdge
	transmuteOut      map[string][]causalTransmuteEdge
	transmuteOp       map[string]string
	parentCount       map[string]int
}

func canonicalGlueFileKey(raw string) string {
	sp := safePath(raw)
	if sp == "" {
		return ""
	}
	return canonicalGlueFileKeyFromSafeLow(strings.ToLower(strings.ReplaceAll(strings.TrimSpace(sp), `\`, "/")))
}

func canonicalGlueFileKeyFromSafeLow(norm string) string {
	if norm == "" {
		return ""
	}
	norm = path.Clean(norm)
	norm = strings.TrimPrefix(norm, "/")
	for strings.HasPrefix(norm, "../") {
		norm = strings.TrimPrefix(norm, "../")
	}
	norm = strings.Trim(norm, "/")
	if norm == "" || norm == "." || norm == ".." {
		return ""
	}
	if !strings.ContainsRune(norm, '/') && !strings.ContainsRune(norm, '.') {
		return ""
	}
	base := path.Base(norm)
	if base == "" || base == "." || base == ".." || noisyGlueFiles[base] {
		return ""
	}
	parts := strings.Split(norm, "/")
	cleaned := make([]string, 0, len(parts))
	for i := 0; i < len(parts); i++ {
		seg := parts[i]
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		if seg == ".t3" && i+3 < len(parts) && parts[i+1] == "worktrees" {
			if slug := canonicalRepoAlias(cleanSlug(parts[i+2])); slug != "" && !genericDirs[slug] {
				cleaned = append(cleaned, slug)
				i += 3 // collapse .t3/worktrees/<repo>/<wt> -> <repo>
				continue
			}
		}
		if seg == ".gemini" && i+4 < len(parts) && parts[i+1] == "antigravity-cli" && parts[i+2] == "worktrees" {
			if slug := canonicalRepoAlias(cleanSlug(parts[i+3])); slug != "" && !genericDirs[slug] {
				cleaned = append(cleaned, slug)
				i += 4 // collapse .gemini/antigravity-cli/worktrees/<repo>/<wt> -> <repo>
				continue
			}
		}
		if seg == "antigravity-cli" && i+3 < len(parts) && parts[i+1] == "worktrees" {
			if slug := canonicalRepoAlias(cleanSlug(parts[i+2])); slug != "" && !genericDirs[slug] {
				cleaned = append(cleaned, slug)
				i += 3 // collapse antigravity-cli/worktrees/<repo>/<wt> -> <repo>
				continue
			}
		}
		if i+1 < len(parts) {
			if m := dotWorktreeRE.FindStringSubmatch(seg); len(m) == 2 {
				if slug := canonicalRepoAlias(cleanSlug(m[1])); slug != "" && !genericDirs[slug] {
					cleaned = append(cleaned, slug)
					i++ // collapse .<repo>-wt/<branch> -> <repo>
					continue
				}
			}
			if seg == "wt" && podWorktreeRE.MatchString(parts[i+1]) {
				cleaned = append(cleaned, "deja-vu")
				i++
				continue
			}
		}
		if seg == "deja-vu-inspect" || seg == "logovo-deja" {
			cleaned = append(cleaned, "deja-vu")
			continue
		}
		cleaned = append(cleaned, seg)
	}
	if len(cleaned) == 0 {
		return ""
	}
	if len(cleaned) > 3 {
		cleaned = cleaned[len(cleaned)-3:]
	}
	return strings.Join(cleaned, "/")
}

func usageFileStamp(indexDir string) string {
	dir := strings.TrimSpace(indexDir)
	if dir == "" {
		return ""
	}
	var b strings.Builder
	for _, p := range []string{usage.Path(dir), usage.ACTRPath(dir)} {
		if fi, err := os.Stat(p); err == nil {
			b.WriteString(strconv.FormatInt(fi.ModTime().UnixNano(), 10))
			b.WriteByte(':')
			b.WriteString(strconv.FormatInt(fi.Size(), 10))
		}
		b.WriteByte(';')
	}
	return b.String()
}

func stripRecallBlocks(s string) string {
	if s == "" {
		return ""
	}
	if indexFoldASCII(s, "deja-recall", 0) < 0 {
		return s
	}
	return recallBlockRE.ReplaceAllString(s, "\n")
}

func stripMarkdownCodeFences(s string) string {
	if s == "" || (!strings.Contains(s, "```") && !strings.Contains(s, "~~~")) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	inFence := false
	var fenceChar byte
	fenceLen := 0
	for rawLine := range strings.SplitSeq(s, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := strings.TrimLeft(line, " \t")
		if !inFence {
			if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
				ch := trimmed[0]
				run := 0
				for run < len(trimmed) && trimmed[run] == ch {
					run++
				}
				if run >= 3 {
					inFence = true
					fenceChar = ch
					fenceLen = run
					b.WriteByte('\n')
					continue
				}
			}
			b.WriteString(line)
			b.WriteByte('\n')
			continue
		}
		if len(trimmed) >= fenceLen && trimmed[0] == fenceChar {
			run := 0
			for run < len(trimmed) && trimmed[run] == fenceChar {
				run++
			}
			if run >= fenceLen && strings.TrimSpace(trimmed[run:]) == "" {
				inFence = false
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func stripQuotedSessionBlocks(s string) string {
	if s == "" || indexFoldASCII(s, "begin quoted session", 0) < 0 {
		return s
	}
	const openNeedle = "--- begin quoted session"
	const closeNeedle = "--- end quoted session"
	var b strings.Builder
	b.Grow(len(s))
	cursor := 0
	for cursor < len(s) {
		openIdx := indexFoldASCII(s, openNeedle, cursor)
		if openIdx < 0 {
			b.WriteString(s[cursor:])
			break
		}
		b.WriteString(s[cursor:openIdx])
		b.WriteByte('\n')
		searchFrom := openIdx + len(openNeedle)
		closeIdx := indexFoldASCII(s, closeNeedle, searchFrom)
		if closeIdx < 0 {
			// Unclosed quoted transcript block extends to end of message.
			break
		}
		afterClose := closeIdx + len(closeNeedle)
		if nl := strings.IndexByte(s[afterClose:], '\n'); nl >= 0 {
			cursor = afterClose + nl + 1
		} else {
			break
		}
	}
	return b.String()
}

func normalizeTransmuteOp(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "handoff":
		return "handoff"
	case "fork":
		return "fork"
	case "merge", "synthesize":
		return "merge"
	default:
		return ""
	}
}

func parseTransmuteSourceToken(raw string) (rawTransmuteSource, bool) {
	tok := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(raw), ".,;:!?)`\"']"))
	if tok == "" || strings.ContainsAny(tok, "<>{}[]\"'`") {
		return rawTransmuteSource{}, false
	}
	fromTurn := 0
	if atIdx := strings.LastIndexByte(tok, '@'); atIdx > 0 {
		turnPart := strings.TrimSpace(tok[atIdx+1:])
		turnPart = strings.TrimPrefix(strings.TrimPrefix(turnPart, "T"), "t")
		if n, err := strconv.Atoi(turnPart); err == nil && n >= 0 {
			fromTurn = n
			tok = strings.TrimSpace(tok[:atIdx])
		} else {
			return rawTransmuteSource{}, false
		}
	} else if hashIdx := strings.LastIndexByte(tok, '#'); hashIdx > 0 {
		frag := strings.ToLower(strings.TrimSpace(tok[hashIdx+1:]))
		frag = strings.TrimPrefix(frag, "turn=")
		frag = strings.TrimPrefix(frag, "t")
		if n, err := strconv.Atoi(frag); err == nil && n >= 0 {
			fromTurn = n
			tok = strings.TrimSpace(tok[:hashIdx])
		} else {
			return rawTransmuteSource{}, false
		}
	}
	harnessHint := ""
	id := tok
	if lhs, rhs, hasColon := strings.Cut(tok, ":"); hasColon {
		if lhs == "" || rhs == "" {
			return rawTransmuteSource{}, false
		}
		harnessHint = strings.ToLower(strings.TrimSpace(lhs))
		id = strings.TrimSpace(rhs)
	}
	if len(id) < 2 || strings.HasPrefix(id, "-") || nonIDKeywords[strings.ToLower(id)] {
		return rawTransmuteSource{}, false
	}
	return rawTransmuteSource{
		ref:      rawCitationRef{harnessHint: harnessHint, id: id},
		fromTurn: fromTurn,
	}, true
}

func extractTransmuteSpecsFromText(raw string) []rawTransmuteSpec {
	if raw == "" || indexFoldASCII(raw, "deja-transmute", 0) < 0 {
		return nil
	}
	s := stripMarkdownCodeFences(stripQuotedSessionBlocks(stripRecallBlocks(raw)))
	if s == "" || indexFoldASCII(s, "deja-transmute", 0) < 0 {
		return nil
	}
	const prefix = "[deja-transmute:"
	var specs []rawTransmuteSpec
	for rawLine := range strings.SplitSeq(s, "\n") {
		trimmed := strings.TrimLeft(strings.TrimSuffix(rawLine, "\r"), " \t")
		if len(trimmed) <= len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
			continue
		}
		afterPrefix := trimmed[len(prefix):]
		relEnd := strings.IndexByte(afterPrefix, ']')
		if relEnd < 0 || relEnd > maxTransmuteHeaderBytes {
			continue
		}
		body := afterPrefix[:relEnd]
		if strings.ContainsAny(body, "<>") {
			continue
		}
		body = strings.TrimSpace(body)
		if body == "" {
			continue
		}
		var op string
		var rawSrcTokens []string
		for _, field := range strings.Fields(body) {
			lowField := strings.ToLower(field)
			if lowField == "v1" || lowField == "v2" {
				continue
			}
			if k, v, hasEq := strings.Cut(field, "="); hasEq && k != "" && !strings.ContainsAny(k, ":#@/") {
				switch strings.ToLower(k) {
				case "op":
					if parsedOp := normalizeTransmuteOp(v); parsedOp != "" {
						op = parsedOp
					}
				case "src", "from", "source":
					for part := range strings.SplitSeq(v, ",") {
						if p := strings.TrimSpace(part); p != "" {
							rawSrcTokens = append(rawSrcTokens, p)
						}
					}
				}
				continue
			}
			for part := range strings.SplitSeq(field, ",") {
				if p := strings.TrimSpace(part); p != "" {
					rawSrcTokens = append(rawSrcTokens, p)
				}
			}
		}
		if len(rawSrcTokens) == 0 {
			continue
		}
		sources := make([]rawTransmuteSource, 0, len(rawSrcTokens))
		for _, st := range rawSrcTokens {
			if parsed, ok := parseTransmuteSourceToken(st); ok {
				sources = append(sources, parsed)
			}
		}
		if len(sources) == 0 {
			continue
		}
		if len(sources) > 1 {
			op = "merge"
		} else if op == "" {
			if sources[0].fromTurn > 0 {
				op = "fork"
			} else {
				op = "handoff"
			}
		}
		specs = append(specs, rawTransmuteSpec{
			op:      op,
			sources: sources,
		})
	}
	return specs
}

func extractCitationRefsFromText(raw string) []rawCitationRef {
	s := stripRecallBlocks(raw)
	if s == "" {
		return nil
	}
	if indexFoldASCII(s, "deja", 0) < 0 && indexFoldASCII(s, "conversation://", 0) < 0 {
		return nil
	}
	var out []rawCitationRef
	seen := make(map[string]bool, 4)
	push := func(h, id string) {
		h = strings.ToLower(strings.TrimSpace(h))
		id = strings.TrimRight(strings.TrimSpace(id), ".,;:!?)`\"']")
		if len(id) < 4 || strings.HasPrefix(id, "-") {
			return
		}
		lowID := strings.ToLower(id)
		if nonIDKeywords[lowID] {
			return
		}
		k := h + "\x00" + lowID
		if !seen[k] {
			seen[k] = true
			out = append(out, rawCitationRef{harnessHint: h, id: id})
		}
	}
	for _, m := range dejaCiteURIRE.FindAllStringSubmatch(s, 32) {
		if len(m) >= 3 {
			push(m[1], m[2])
		}
	}
	for _, m := range dejaCiteTagRE.FindAllStringSubmatch(s, 32) {
		if len(m) >= 3 {
			// Guard against matching `deja://session/...` as `deja:` if any slipped through.
			if strings.EqualFold(m[1], "session") {
				continue
			}
			push(m[1], m[2])
		}
	}
	for _, m := range convCiteURIRE.FindAllStringSubmatch(s, 32) {
		if len(m) >= 2 {
			push("conversation", m[1])
		}
	}
	for _, m := range dejaCLIShowRE.FindAllStringSubmatch(s, 32) {
		if len(m) >= 3 {
			push(m[1], m[2])
		}
	}
	return out
}

func resolveCitationTarget(snap *catalogSnapshot, byShortID map[string][]*catalogEntry, ref rawCitationRef) *catalogEntry {
	if snap == nil || ref.id == "" {
		return nil
	}
	h := ref.harnessHint
	if h == "conversation" {
		if ent := findCatalogEntryWithShort(snap, byShortID, "antigravity", ref.id); ent != nil {
			return ent
		}
		return findCatalogEntryWithShort(snap, byShortID, "", ref.id)
	}
	return findCatalogEntryWithShort(snap, byShortID, h, ref.id)
}

func findCatalogEntryWithShort(snap *catalogSnapshot, byShortID map[string][]*catalogEntry, harness, id string) *catalogEntry {
	if snap == nil {
		return nil
	}
	harness = strings.ToLower(strings.TrimSpace(harness))
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	if harness != "" {
		if ent, ok := snap.byKey[model.SessionKey(harness, id)]; ok {
			return ent
		}
	} else if cands := snap.byID[id]; len(cands) > 0 {
		return cands[0]
	}
	if len(id) < 6 {
		return nil
	}
	low := strings.ToLower(id)
	if byShortID != nil {
		for _, ent := range byShortID[low] {
			if harness == "" || ent.meta.Harness == harness {
				return ent
			}
		}
	}
	var matched *catalogEntry
	ambiguousPrefix := false
	for _, ent := range snap.entries {
		if harness != "" && ent.meta.Harness != harness {
			continue
		}
		if strings.EqualFold(ent.shortID, id) {
			return ent
		}
		if !ambiguousPrefix && strings.HasPrefix(strings.ToLower(ent.meta.ID), low) {
			if matched == nil {
				matched = ent
			} else if matched.key != ent.key {
				// Ambiguous arbitrary prefix -> keep scanning for a later exact shortID match.
				ambiguousPrefix = true
				matched = nil
			}
		}
	}
	if ambiguousPrefix {
		return nil
	}
	return matched
}

func (e *Engine) getGlueSnapshot(snap *catalogSnapshot) *glueSnapshot {
	if snap == nil {
		return &glueSnapshot{}
	}
	uStamp := usageFileStamp(e.cfg.IndexDir)
	wantStamp := snap.stamp + "|" + snap.policyStamp + "|" + uStamp

	var prevWorn map[string]int
	var prevCoOpen []usage.CoOpenEdge
	var prevTransmute map[uint64][]rawTransmuteSpec
	hasPrevUsage := false

	e.glueMu.Lock()
	if e.glueState != nil {
		if e.glueState.snap == snap && e.glueState.usageStamp == uStamp {
			gs := e.glueState
			e.glueMu.Unlock()
			return gs
		}
		prevTransmute = e.glueState.rawTransmuteByVer
		if e.glueState.usageStamp == uStamp && uStamp != "" {
			prevWorn = e.glueState.rawWornByID
			prevCoOpen = e.glueState.rawCoOpen
			hasPrevUsage = true
		}
	}
	e.glueMu.Unlock()

	built := buildGlueSnapshotWithUsage(snap, e.cfg.IndexDir, uStamp, prevWorn, prevCoOpen, hasPrevUsage, prevTransmute, e.now())
	built.stamp = wantStamp

	e.glueMu.Lock()
	curSnap := e.snapshot()
	if curSnap == snap {
		if e.glueState != nil && e.glueState.snap == snap && e.glueState.usageStamp == uStamp {
			gs := e.glueState
			e.glueMu.Unlock()
			return gs
		}
		latestUStamp := usageFileStamp(e.cfg.IndexDir)
		if e.glueState == nil || e.glueState.snap != snap || latestUStamp == uStamp {
			e.glueStamp = wantStamp
			e.glueState = built
		} else {
			gs := e.glueState
			e.glueMu.Unlock()
			return gs
		}
	}
	e.glueMu.Unlock()
	return built
}

func buildGlueSnapshot(snap *catalogSnapshot, indexDir string, now time.Time) *glueSnapshot {
	return buildGlueSnapshotWithUsage(snap, indexDir, usageFileStamp(indexDir), nil, nil, false, nil, now)
}

func transmuteVerKey(ent *catalogEntry) uint64 {
	if ent == nil {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(entryVersionKey(ent)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(ent.rawTitle))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(ent.meta.Title))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(ent.meta.LifecycleNote))
	return h.Sum64()
}

func buildGlueSnapshotWithUsage(
	snap *catalogSnapshot,
	indexDir, uStamp string,
	cachedWorn map[string]int,
	cachedCoOpen []usage.CoOpenEdge,
	hasCachedUsage bool,
	prevTransmute map[uint64][]rawTransmuteSpec,
	now time.Time,
) *glueSnapshot {
	gs := &glueSnapshot{
		snap:         snap,
		usageStamp:   uStamp,
		byShortID:    make(map[string][]*catalogEntry, len(snap.entries)),
		wornByID:     make(map[string]int),
		cites:        make(map[string][]*catalogEntry),
		citedBy:      make(map[string][]*catalogEntry),
		forkChildren: make(map[string][]*catalogEntry),
		coOpenByKey:  make(map[string][]coOpenPeer),
		transmuteIn:  make(map[string][]causalTransmuteEdge),
		transmuteOut: make(map[string][]causalTransmuteEdge),
		transmuteOp:  make(map[string]string),
		parentCount:  make(map[string]int),
	}
	shortBacking := make([]*catalogEntry, len(snap.entries))
	for i, ent := range snap.entries {
		if ent.shortID != "" {
			low := strings.ToLower(ent.shortID)
			if cur, exists := gs.byShortID[low]; exists {
				gs.byShortID[low] = append(cur, ent)
			} else {
				shortBacking[i] = ent
				gs.byShortID[low] = shortBacking[i : i+1 : i+1]
			}
		}
		if !ent.isSpawned && ent.parentKey != "" {
			gs.forkChildren[ent.parentKey] = append(gs.forkChildren[ent.parentKey], ent)
		}
	}

	if strings.TrimSpace(indexDir) != "" {
		var worn map[string]int
		var coOpen []usage.CoOpenEdge
		if hasCachedUsage {
			worn = cachedWorn
			coOpen = cachedCoOpen
		} else {
			worn, coOpen = parseGlueUsageSinglePass(indexDir, now)
		}
		gs.rawWornByID = worn
		gs.rawCoOpen = coOpen
		for id, n := range worn {
			if n > gs.wornByID[id] {
				gs.wornByID[id] = n
			}
		}
		for _, ce := range coOpen {
			aEnt := findCatalogEntryWithShort(snap, gs.byShortID, "", ce.A)
			bEnt := findCatalogEntryWithShort(snap, gs.byShortID, "", ce.B)
			if aEnt == nil || bEnt == nil || aEnt.key == bEnt.key {
				continue
			}
			gs.coOpenByKey[aEnt.key] = append(gs.coOpenByKey[aEnt.key], coOpenPeer{entry: bEnt, count: ce.Count, weight: ce.Weight})
			gs.coOpenByKey[bEnt.key] = append(gs.coOpenByKey[bEnt.key], coOpenPeer{entry: aEnt, count: ce.Count, weight: ce.Weight})
			from, to := aEnt, bEnt
			if !aEnt.meta.Updated.IsZero() && !bEnt.meta.Updated.IsZero() && bEnt.meta.Updated.Before(aEnt.meta.Updated) {
				from, to = bEnt, aEnt
			}
			gs.coOpenPairs = append(gs.coOpenPairs, coOpenPair{from: from, to: to, count: ce.Count, weight: ce.Weight})
		}
	}

	// Scan in-memory summary/title/note metadata for explicit cross-session citations (0 disk I/O).
	seenEdge := make(map[string]bool)
	addCiteEdge := func(src, dst *catalogEntry) {
		if src == nil || dst == nil || src.key == dst.key {
			return
		}
		ek := src.key + "\x00" + dst.key
		if seenEdge[ek] {
			return
		}
		seenEdge[ek] = true
		gs.cites[src.key] = append(gs.cites[src.key], dst)
		gs.citedBy[dst.key] = append(gs.citedBy[dst.key], src)
	}
	for _, ent := range snap.entries {
		for _, field := range []string{ent.meta.Settled, ent.meta.LifecycleNote, ent.meta.Title} {
			for _, ref := range extractCitationRefsFromText(field) {
				if dst := resolveCitationTarget(snap, gs.byShortID, ref); dst != nil {
					addCiteEdge(ent, dst)
				}
			}
		}
	}

	// Extract structured [deja-transmute: ...] causal edges from early prompt turns.
	checkedTransmute := make(map[string]bool)
	seenTransmutePair := make(map[string]bool)
	recordTransmuteSpecs := func(dst *catalogEntry, specs []rawTransmuteSpec) {
		if dst == nil || len(specs) == 0 {
			return
		}
		var addedForDst []causalTransmuteEdge
		chosenOp := ""
		for _, spec := range specs {
			type resolvedSrc struct {
				ent      *catalogEntry
				fromTurn int
			}
			resolved := make([]resolvedSrc, 0, len(spec.sources))
			seenInSpec := make(map[string]bool, len(spec.sources))
			for _, src := range spec.sources {
				srcEnt := resolveCitationTarget(snap, gs.byShortID, src.ref)
				if srcEnt == nil || srcEnt.key == dst.key {
					continue
				}
				specKey := fmt.Sprintf("%s@%d", srcEnt.key, src.fromTurn)
				if seenInSpec[specKey] {
					continue
				}
				seenInSpec[specKey] = true
				resolved = append(resolved, resolvedSrc{ent: srcEnt, fromTurn: src.fromTurn})
			}
			if len(resolved) == 0 {
				continue
			}
			effOp := spec.op
			if len(resolved) > 1 {
				effOp = "merge"
			} else if effOp == "" {
				if resolved[0].fromTurn > 0 {
					effOp = "fork"
				} else {
					effOp = "handoff"
				}
			}
			if chosenOp == "" || effOp == "merge" {
				chosenOp = effOp
			}
			for _, r := range resolved {
				pk := fmt.Sprintf("%s@%d->%s", r.ent.key, r.fromTurn, dst.key)
				if seenTransmutePair[pk] {
					continue
				}
				seenTransmutePair[pk] = true
				ce := causalTransmuteEdge{
					from:     r.ent,
					to:       dst,
					fromTurn: r.fromTurn,
					op:       effOp,
				}
				addedForDst = append(addedForDst, ce)
			}
		}
		if len(addedForDst) == 0 {
			return
		}
		if len(addedForDst) > 1 {
			chosenOp = "merge"
			for i := range addedForDst {
				addedForDst[i].op = "merge"
			}
		}
		for _, ce := range addedForDst {
			gs.transmuteEdges = append(gs.transmuteEdges, ce)
			gs.transmuteIn[dst.key] = append(gs.transmuteIn[dst.key], ce)
			gs.transmuteOut[ce.from.key] = append(gs.transmuteOut[ce.from.key], ce)
		}
		gs.transmuteOp[dst.key] = chosenOp
	}

	extractPromptSpecs := func(msgs []model.Message) []rawTransmuteSpec {
		var specs []rawTransmuteSpec
		promptsSeen := 0
		for _, m := range msgs {
			if m.Role != model.RoleUser && m.Role != "developer" {
				continue
			}
			promptsSeen++
			if s := extractTransmuteSpecsFromText(m.Text); len(s) > 0 {
				specs = append(specs, s...)
			}
			if promptsSeen >= 2 {
				break
			}
		}
		return specs
	}
	extractTitleSpecs := func(ent *catalogEntry) []rawTransmuteSpec {
		var specs []rawTransmuteSpec
		for _, field := range []string{ent.rawTitle, ent.meta.Title, ent.meta.LifecycleNote} {
			if s := extractTransmuteSpecsFromText(field); len(s) > 0 {
				specs = append(specs, s...)
			}
		}
		return specs
	}

	nextTransmute := make(map[uint64][]rawTransmuteSpec, len(snap.entries))
	unseen := make([]*catalogEntry, 0, len(snap.entries))
	for _, ent := range snap.entries {
		vk := transmuteVerKey(ent)
		if prevTransmute != nil {
			if specs, ok := prevTransmute[vk]; ok {
				nextTransmute[vk] = specs
				checkedTransmute[ent.key] = true
				recordTransmuteSpecs(ent, specs)
				continue
			}
		}
		unseen = append(unseen, ent)
	}

	if strings.TrimSpace(indexDir) != "" && len(unseen) > 0 {
		promptRoles := map[string]bool{model.RoleUser: true, "developer": true}
		if prevTransmute != nil && len(unseen) <= 32 {
			for _, dst := range unseen {
				var specs []rawTransmuteSpec
				full, ok, findErr := index.FindByIdentityInRoles(indexDir, dst.meta.Harness, dst.meta.ID, promptRoles)
				if findErr == nil && ok && len(full.Messages) > 0 {
					specs = extractPromptSpecs(full.Messages)
				}
				if len(specs) == 0 {
					specs = extractTitleSpecs(dst)
				}
				checkedTransmute[dst.key] = true
				if findErr == nil {
					nextTransmute[transmuteVerKey(dst)] = specs
				}
				recordTransmuteSpecs(dst, specs)
			}
		} else {
			hits, err := index.SearchDetailed(indexDir, query.Options{
				Query:      `"deja-transmute"`,
				Role:       model.RoleUser,
				Window:     0,
				Activation: "",
				ExactOnly:  true,
			})
			if err == nil {
				unseenByKey := make(map[string]*catalogEntry, len(unseen))
				for _, u := range unseen {
					unseenByKey[u.key] = u
				}
				for _, hs := range hits.Sessions {
					dst := unseenByKey[hs.Key()]
					if dst == nil {
						continue
					}
					checkedTransmute[dst.key] = true
					msgs := hs.Messages
					if full, ok, findErr := index.FindByIdentityInRoles(indexDir, dst.meta.Harness, dst.meta.ID, promptRoles); findErr == nil && ok && len(full.Messages) > 0 {
						msgs = full.Messages
					}
					specs := extractPromptSpecs(msgs)
					if len(specs) == 0 {
						specs = extractTitleSpecs(dst)
					}
					nextTransmute[transmuteVerKey(dst)] = specs
					recordTransmuteSpecs(dst, specs)
				}
				for _, u := range unseen {
					if checkedTransmute[u.key] {
						continue
					}
					specs := extractTitleSpecs(u)
					checkedTransmute[u.key] = true
					nextTransmute[transmuteVerKey(u)] = specs
					recordTransmuteSpecs(u, specs)
				}
			}
		}
		index.TrimCaches(indexDir)
	}

	// Fast 0-I/O metadata pass for synthetic tests or entries whose title carries [deja-transmute:].
	for _, ent := range snap.entries {
		if checkedTransmute[ent.key] {
			continue
		}
		specs := extractTitleSpecs(ent)
		recordTransmuteSpecs(ent, specs)
	}
	if strings.TrimSpace(indexDir) != "" && len(nextTransmute) > 0 {
		gs.rawTransmuteByVer = nextTransmute
	}

	// Populate per-target causal parentCount combining explicit Parent + transmute sources.
	for _, ent := range snap.entries {
		parents := make(map[string]bool, 2)
		if ent.parentKey != "" && ent.parentKey != ent.key {
			if p := snap.byKey[ent.parentKey]; p != nil {
				parents[p.key] = true
			}
		}
		for _, ce := range gs.transmuteIn[ent.key] {
			if ce.from != nil && ce.from.key != ent.key {
				parents[ce.from.key] = true
			}
		}
		if len(parents) > 0 {
			gs.parentCount[ent.key] = len(parents)
		}
	}

	return gs
}

func isUsageExplicitOpen(e usage.Event) bool {
	if e.Empty {
		return false
	}
	switch e.Kind {
	case usage.KindContext, usage.KindInspect, usage.KindShow, usage.KindContextShort, usage.KindResource:
		return true
	case usage.KindBlame:
		return len(e.SessionIDs) == 1
	}
	return false
}

// parseGlueUsageSinglePass reads .usage.jsonl once to compute combined worn
// counts (max of served recalls and 30-min deduplicated explicit opens) plus
// ACT-R co-open edges, avoiding 3 separate full-file JSONL scans.
func parseGlueUsageSinglePass(indexDir string, now time.Time) (map[string]int, []usage.CoOpenEdge) {
	p := usage.Path(indexDir)
	f, err := os.Open(p)
	if err != nil {
		return nil, nil
	}
	defer func() { _ = f.Close() }()

	if now.IsZero() {
		now = time.Now().UTC()
	}

	worn := make(map[string]int)
	var opens []usage.Event

	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 4096), 1<<20)
	for s.Scan() {
		var e usage.Event
		if json.Unmarshal(s.Bytes(), &e) != nil || e.Time.IsZero() || e.Kind == "" {
			continue
		}
		if e.Kind == usage.KindRecall || e.Kind == usage.KindContext || e.Kind == usage.KindInspect || e.Kind == usage.KindBlame {
			for _, id := range e.SessionIDs {
				worn[id]++
			}
		}
		if isUsageExplicitOpen(e) && len(e.SessionIDs) > 0 {
			opens = append(opens, e)
		}
	}
	if len(opens) == 0 {
		if len(worn) == 0 {
			return nil, nil
		}
		return worn, nil
	}

	sort.SliceStable(opens, func(i, j int) bool {
		return opens[i].Time.Before(opens[j].Time)
	})

	const (
		epWindow            = 30 * time.Minute
		coOpenMaxPerEpisode = 25
		actrTauFloorHrs     = 0.25
		actrDecayD          = 0.50
	)

	// 1. 30-minute deduplicated ranking opens.
	type rankEpKey struct {
		sessionID string
		callerKey string
	}
	lastOpen := make(map[rankEpKey]time.Time, len(opens))
	rankWorn := make(map[string]int)
	for _, e := range opens {
		ck := "anon:" + e.Kind
		if e.Into != "" {
			ck = "into:" + e.Into
		}
		seenInEvent := make(map[string]bool, len(e.SessionIDs))
		for _, id := range e.SessionIDs {
			if seenInEvent[id] {
				continue
			}
			seenInEvent[id] = true
			k := rankEpKey{sessionID: id, callerKey: ck}
			if prev, ok := lastOpen[k]; ok && !e.Time.After(prev.Add(epWindow)) {
				lastOpen[k] = e.Time
				continue
			}
			lastOpen[k] = e.Time
			rankWorn[id]++
		}
	}
	for id, n := range rankWorn {
		if n > worn[id] {
			worn[id] = n
		}
	}

	// 2. 30-minute ACT-R co-open episodes.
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

	maxValidTime := now.Add(5 * time.Second)
	for _, e := range opens {
		if e.Time.After(maxValidTime) {
			continue
		}
		ck := "anon"
		if e.Into != "" {
			ck = "into:" + e.Into
		}
		tr, ok := active[ck]
		if ok && e.Time.After(tr.lastTime.Add(epWindow)) {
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
		if len(worn) == 0 {
			return nil, nil
		}
		return worn, nil
	}

	type pair struct{ a, b string }
	rawWeight := make(map[pair]float64)
	pairCount := make(map[pair]int)
	for _, tr := range finished {
		k := len(tr.sessions)
		if k < 2 {
			continue
		}
		tau := now.Sub(tr.lastTime).Hours()
		if tau < actrTauFloorHrs {
			tau = actrTauFloorHrs
		}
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
				pr := pair{a: a, b: b}
				rawWeight[pr] += wEp
				pairCount[pr]++
			}
		}
	}
	if len(rawWeight) == 0 {
		return worn, nil
	}

	deg := make(map[string]int)
	for pr := range rawWeight {
		deg[pr.a]++
		deg[pr.b]++
	}
	edges := make([]usage.CoOpenEdge, 0, len(rawWeight))
	for pr, rw := range rawWeight {
		damp := math.Sqrt(float64(deg[pr.a]) * float64(deg[pr.b]))
		if damp < 1 {
			damp = 1
		}
		edges = append(edges, usage.CoOpenEdge{
			A:      pr.a,
			B:      pr.b,
			Weight: float32(rw / damp),
			Count:  pairCount[pr],
		})
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].Weight != edges[j].Weight {
			return edges[i].Weight > edges[j].Weight
		}
		if edges[i].Count != edges[j].Count {
			return edges[i].Count > edges[j].Count
		}
		if edges[i].A != edges[j].A {
			return edges[i].A < edges[j].A
		}
		return edges[i].B < edges[j].B
	})
	return worn, edges
}

func (gs *glueSnapshot) wornCount(ent *catalogEntry) int {
	if gs == nil || ent == nil || len(gs.wornByID) == 0 {
		return 0
	}
	n := gs.wornByID[ent.meta.ID]
	if s := gs.wornByID[ent.shortID]; s > n {
		n = s
	}
	if k := gs.wornByID[ent.key]; k > n {
		n = k
	}
	return n
}

func isImportedTwinCandidate(m index.SessionMeta) bool {
	if strings.TrimSpace(m.OrigID) == "" || m.IsPromotedNote() {
		return false
	}
	return m.IsImported() || strings.TrimSpace(m.From) != "" || strings.HasPrefix(m.ID, "imported-")
}

func sharedTwinsForEntry(snap *catalogSnapshot, ent *catalogEntry) []*catalogEntry {
	if snap == nil || ent == nil {
		return nil
	}
	var out []*catalogEntry
	seen := map[string]bool{ent.key: true}
	add := func(peer *catalogEntry) {
		if peer == nil || seen[peer.key] {
			return
		}
		seen[peer.key] = true
		out = append(out, peer)
	}
	// Local session -> imported peers whose OrigID points here.
	for _, twin := range snap.byOrigID[ent.meta.ID] {
		if isImportedTwinCandidate(twin.meta) && twin.meta.Harness == ent.meta.Harness {
			add(twin)
		}
	}
	// Imported session -> original session and sibling imports sharing OrigID under the same harness.
	if isImportedTwinCandidate(ent.meta) {
		if orig := strings.TrimSpace(ent.meta.OrigID); orig != "" {
			for _, local := range snap.byID[orig] {
				if local.meta.Harness == ent.meta.Harness {
					add(local)
				}
			}
			for _, sib := range snap.byOrigID[orig] {
				if isImportedTwinCandidate(sib.meta) && sib.meta.Harness == ent.meta.Harness {
					add(sib)
				}
			}
		}
	}
	return out
}

func episodeGlueSummary(snap *catalogSnapshot, gs *glueSnapshot, ent *catalogEntry) (reusedCount, citedByCount, trailCount int) {
	if snap == nil || gs == nil || ent == nil {
		return 0, 0, 0
	}
	gate := newSearchLivePolicyGate()
	if gate.blocked(ent) {
		return 0, 0, 0
	}
	citedByCount = countAllowedPeers(gs.citedBy[ent.key], ent.key, gate)
	reusedCount = max(gs.wornCount(ent), citedByCount)

	peers := make(map[string]bool, 8)
	addPeer := func(p *catalogEntry) {
		if p != nil && p.key != ent.key && !p.isSpawned && !gate.blocked(p) {
			peers[p.key] = true
		}
	}
	for _, p := range gs.cites[ent.key] {
		addPeer(p)
	}
	for _, p := range gs.citedBy[ent.key] {
		addPeer(p)
	}
	for _, cp := range gs.coOpenByKey[ent.key] {
		addPeer(cp.entry)
	}
	if !ent.isSpawned && ent.parentKey != "" {
		addPeer(snap.byKey[ent.parentKey])
	}
	for _, fc := range gs.forkChildren[ent.key] {
		addPeer(fc)
	}
	for _, ce := range gs.transmuteIn[ent.key] {
		addPeer(ce.from)
	}
	for _, ce := range gs.transmuteOut[ent.key] {
		addPeer(ce.to)
	}
	if ent.meta.Opening != 0 {
		for _, op := range snap.byOpening[ent.meta.Opening] {
			addPeer(op)
		}
	}
	for _, tw := range sharedTwinsForEntry(snap, ent) {
		addPeer(tw)
	}
	for _, rawP := range ent.meta.Touched {
		if gate != nil && gate.pol.IgnoredCached(rawP, "", ent.meta.Project, gate.realDirCache) {
			continue
		}
		fk := canonicalGlueFileKey(rawP)
		if fk == "" {
			continue
		}
		filePeers := snap.byFileLow[fk]
		if len(filePeers) > 1 && len(filePeers) <= 16 {
			for _, fp := range filePeers {
				addPeer(fp)
				if len(peers) >= 24 {
					break
				}
			}
		}
		if len(peers) >= 24 {
			break
		}
	}
	return reusedCount, citedByCount, len(peers)
}

func makeRelatedEpisode(peer *catalogEntry, kind, reason, note string, now time.Time) RelatedEpisode {
	return RelatedEpisode{
		Kind:         kind,
		ID:           safeSessionID(peer.meta.ID),
		ShortID:      peer.shortID,
		Harness:      peer.meta.Harness,
		HarnessColor: peer.harnessColor,
		Project:      peer.projectSafe,
		Title:        peer.title,
		Updated:      formatRFC3339(peer.meta.Updated),
		RelativeTime: formatRelativeTime(peer.meta.Updated, now),
		Reason:       safeLine(reason),
		Note:         safeLine(note),
	}
}

func (e *Engine) buildSessionGlue(snap *catalogSnapshot, gs *glueSnapshot, ent *catalogEntry, rawMsgs []model.Message, now time.Time, gate *livePolicyGate) ([]RelatedEpisode, []CitationItem, int, int) {
	if snap == nil || ent == nil {
		return nil, nil, 0, 0
	}
	if gs == nil {
		gs = e.getGlueSnapshot(snap)
	}
	if gate == nil {
		gate = newLivePolicyGate(policy.Load(), policy.ActivationSearch)
	}

	related := make([]RelatedEpisode, 0, 12)
	citations := make([]CitationItem, 0, 8)
	seenPeer := map[string]bool{ent.key: true}
	seenCite := make(map[string]bool, 8)

	addCitation := func(item CitationItem) {
		if len(citations) >= 32 {
			return
		}
		key := item.Direction + "\x00" + strings.ToLower(item.Target)
		if seenCite[key] {
			return
		}
		seenCite[key] = true
		citations = append(citations, item)
	}

	// 1. Outgoing citations in transcript turns (skipping RoleWrote and <deja-recall> blocks).
	for idx, m := range rawMsgs {
		if m.Role == model.RoleWrote || strings.TrimSpace(m.Text) == "" {
			continue
		}
		clean := safeText(stripRecallBlocks(m.Text))
		for _, ref := range extractCitationRefsFromText(clean) {
			dst := resolveCitationTarget(snap, gs.byShortID, ref)
			if dst != nil && dst.key == ent.key {
				continue
			}
			seqCopy := idx
			if dst != nil && !gate.blocked(dst) {
				targetToken := dst.meta.Harness + ":" + safeSessionID(dst.meta.ID)
				addCitation(CitationItem{
					Target:    targetToken,
					ID:        safeSessionID(dst.meta.ID),
					ShortID:   dst.shortID,
					Harness:   dst.meta.Harness,
					Title:     dst.title,
					Direction: "cites",
					Seq:       &seqCopy,
				})
				if !seenPeer[dst.key] && len(related) < 24 {
					seenPeer[dst.key] = true
					rel := makeRelatedEpisode(dst, "cites", fmt.Sprintf("cited at #%d", idx), "", now)
					rel.TurnIndex = idx
					related = append(related, rel)
				}
			} else if dst == nil {
				// Unresolved external or pruned citation token (still useful in the Citations list).
				tok := safeSessionID(ref.id)
				if ref.harnessHint != "" && ref.harnessHint != "conversation" {
					tok = safeSessionID(ref.harnessHint) + ":" + tok
				}
				if tok != "" && !strings.EqualFold(tok, ent.meta.ID) && !strings.EqualFold(tok, ent.shortID) {
					addCitation(CitationItem{
						Target:    tok,
						Direction: "cites",
						Seq:       &seqCopy,
					})
				}
			}
		}
	}

	// Outgoing citations from metadata (Settled / LifecycleNote) not already captured.
	for _, metaText := range []string{ent.meta.Settled, ent.meta.LifecycleNote} {
		for _, ref := range extractCitationRefsFromText(safeText(metaText)) {
			dst := resolveCitationTarget(snap, gs.byShortID, ref)
			if dst == nil || dst.key == ent.key || gate.blocked(dst) {
				continue
			}
			addCitation(CitationItem{
				Target:    dst.meta.Harness + ":" + safeSessionID(dst.meta.ID),
				ID:        safeSessionID(dst.meta.ID),
				ShortID:   dst.shortID,
				Harness:   dst.meta.Harness,
				Title:     dst.title,
				Direction: "cites",
			})
			if !seenPeer[dst.key] && len(related) < 24 {
				seenPeer[dst.key] = true
				related = append(related, makeRelatedEpisode(dst, "cites", "cited in summary", "", now))
			}
		}
	}

	// 2. Incoming citations (`cited_by`): warm metadata graph + bounded exact-token trigram lookup.
	citedByPeers := make([]*catalogEntry, 0, len(gs.citedBy[ent.key])+4)
	citedBySeen := map[string]bool{ent.key: true}
	for _, src := range gs.citedBy[ent.key] {
		if src != nil && !citedBySeen[src.key] && !gate.blocked(src) {
			citedBySeen[src.key] = true
			citedByPeers = append(citedByPeers, src)
		}
	}
	if strings.TrimSpace(e.cfg.IndexDir) != "" {
		tokens := make([]string, 0, 2)
		if len(ent.shortID) >= 8 {
			tokens = append(tokens, ent.shortID)
		}
		if len(ent.meta.ID) >= 8 && !strings.EqualFold(ent.meta.ID, ent.shortID) {
			tokens = append(tokens, ent.meta.ID)
		}
		effAct := gate.activation
		if effAct == "" {
			effAct = policy.ActivationSearch
		}
		for _, tok := range tokens {
			if len(citedByPeers) >= 12 {
				break
			}
			hits, err := index.SearchDetailed(e.cfg.IndexDir, query.Options{
				Query:      tok,
				Window:     12,
				Activation: effAct,
			})
			if err != nil {
				continue
			}
			for _, hs := range hits.Sessions {
				src := snap.byKey[hs.Key()]
				if src == nil || citedBySeen[src.key] || gate.blocked(src) {
					continue
				}
				verified := false
				for _, m := range hs.Messages {
					if m.Role == model.RoleWrote {
						continue
					}
					for _, ref := range extractCitationRefsFromText(m.Text) {
						if resolved := resolveCitationTarget(snap, gs.byShortID, ref); resolved != nil && resolved.key == ent.key {
							verified = true
							break
						}
					}
					if verified {
						break
					}
				}
				if verified {
					citedBySeen[src.key] = true
					citedByPeers = append(citedByPeers, src)
				}
			}
		}
	}
	for _, src := range citedByPeers {
		addCitation(CitationItem{
			Target:    src.meta.Harness + ":" + safeSessionID(src.meta.ID),
			ID:        safeSessionID(src.meta.ID),
			ShortID:   src.shortID,
			Harness:   src.meta.Harness,
			Title:     src.title,
			Direction: "cited_by",
		})
		if !seenPeer[src.key] && len(related) < 24 {
			seenPeer[src.key] = true
			related = append(related, makeRelatedEpisode(src, "cited_by", "cited this", "", now))
		}
	}

	// 3. Shared-from imported twins (strictly guarded by IsImported()).
	for _, twin := range sharedTwinsForEntry(snap, ent) {
		if seenPeer[twin.key] || gate.blocked(twin) || len(related) >= 24 {
			continue
		}
		seenPeer[twin.key] = true
		reason := "synced twin"
		if twin.sharedFrom != "" {
			reason = "shared from " + twin.sharedFrom
		} else if ent.sharedFrom != "" {
			reason = "origin for " + ent.sharedFrom
		}
		related = append(related, makeRelatedEpisode(twin, "shared_from", reason, "", now))
	}

	// 4. Fork / shared-opening peers.
	if !ent.isSpawned && ent.parentKey != "" {
		if p := snap.byKey[ent.parentKey]; p != nil && !seenPeer[p.key] && !gate.blocked(p) && len(related) < 24 {
			seenPeer[p.key] = true
			related = append(related, makeRelatedEpisode(p, "fork", "branched from", "", now))
		}
	}
	for _, fc := range gs.forkChildren[ent.key] {
		if !seenPeer[fc.key] && !gate.blocked(fc) && len(related) < 24 {
			seenPeer[fc.key] = true
			related = append(related, makeRelatedEpisode(fc, "fork", "branched into", "", now))
		}
	}
	for _, ce := range gs.transmuteIn[ent.key] {
		if ce.from != nil && !seenPeer[ce.from.key] && !gate.blocked(ce.from) && len(related) < 24 {
			seenPeer[ce.from.key] = true
			reason := "transmuted from"
			if ce.fromTurn > 0 {
				reason = fmt.Sprintf("forked from @T%d", ce.fromTurn)
			} else if ce.op == "merge" {
				reason = "synthesized from"
			}
			related = append(related, makeRelatedEpisode(ce.from, "fork", reason, "", now))
		}
	}
	for _, ce := range gs.transmuteOut[ent.key] {
		if ce.to != nil && !seenPeer[ce.to.key] && !gate.blocked(ce.to) && len(related) < 24 {
			seenPeer[ce.to.key] = true
			reason := "transmuted into"
			if ce.fromTurn > 0 {
				reason = fmt.Sprintf("forked at @T%d", ce.fromTurn)
			} else if ce.op == "merge" {
				reason = "synthesized into"
			}
			related = append(related, makeRelatedEpisode(ce.to, "fork", reason, "", now))
		}
	}
	if ent.meta.Opening != 0 {
		for _, op := range snap.byOpening[ent.meta.Opening] {
			if !seenPeer[op.key] && !gate.blocked(op) && len(related) < 24 {
				seenPeer[op.key] = true
				related = append(related, makeRelatedEpisode(op, "fork", "shared opening", "", now))
			}
		}
	}

	// 5. Memex ACT-R co-opened associative trails.
	for _, cp := range gs.coOpenByKey[ent.key] {
		if cp.entry == nil || seenPeer[cp.entry.key] || gate.blocked(cp.entry) || len(related) >= 24 {
			continue
		}
		seenPeer[cp.entry.key] = true
		reason := "co-opened"
		if cp.count > 1 {
			reason = fmt.Sprintf("co-opened %d×", cp.count)
		}
		rel := makeRelatedEpisode(cp.entry, "co_open", reason, "", now)
		rel.Count = cp.count
		related = append(related, rel)
	}

	// 6. Causal shared-file continuations (file_before / file_after).
	type fileCand struct {
		peer  *catalogEntry
		files []string
	}
	fileCandsByKey := make(map[string]*fileCand)
	for _, rawP := range ent.meta.Touched {
		if gate != nil && gate.pol.IgnoredCached(rawP, "", ent.meta.Project, gate.realDirCache) {
			continue
		}
		fk := canonicalGlueFileKey(rawP)
		if fk == "" {
			continue
		}
		peers := snap.byFileLow[fk]
		if len(peers) <= 1 || len(peers) > 16 {
			continue
		}
		disp := path.Base(fk)
		for _, p := range peers {
			if seenPeer[p.key] || gate.blocked(p) {
				continue
			}
			fc := fileCandsByKey[p.key]
			if fc == nil {
				fc = &fileCand{peer: p}
				fileCandsByKey[p.key] = fc
			}
			if !slices.Contains(fc.files, disp) && len(fc.files) < 4 {
				fc.files = append(fc.files, disp)
			}
		}
	}
	if len(fileCandsByKey) > 0 && len(related) < 24 {
		cands := make([]*fileCand, 0, len(fileCandsByKey))
		for _, fc := range fileCandsByKey {
			cands = append(cands, fc)
		}
		slices.SortFunc(cands, func(a, b *fileCand) int {
			if c := cmp.Compare(len(b.files), len(a.files)); c != 0 {
				return c
			}
			da := a.peer.meta.Updated.Sub(ent.meta.Updated).Abs()
			db := b.peer.meta.Updated.Sub(ent.meta.Updated).Abs()
			if c := cmp.Compare(da, db); c != 0 {
				return c
			}
			return strings.Compare(a.peer.key, b.peer.key)
		})
		addedFiles := 0
		for _, fc := range cands {
			if addedFiles >= 6 || len(related) >= 24 {
				break
			}
			seenPeer[fc.peer.key] = true
			kind := "file_before"
			prefix := "earlier: "
			if !ent.meta.Updated.IsZero() && fc.peer.meta.Updated.After(ent.meta.Updated) {
				kind = "file_after"
				prefix = "later: "
			}
			rel := makeRelatedEpisode(fc.peer, kind, prefix+strings.Join(fc.files, ", "), "", now)
			rel.SharedFiles = fc.files
			related = append(related, rel)
			addedFiles++
		}
	}

	citedByCount := len(citedByPeers)
	reusedCount := max(gs.wornCount(ent), citedByCount)
	return related, citations, reusedCount, citedByCount
}
