package serve

import (
	"cmp"
	"encoding/json"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/cjkfold"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/query"
	"github.com/vshulcz/deja-vu/internal/sources"
)

// FacetRules holds optional Booru tag alias and implication mappings loaded from
// facets.json. Keys may be qualified ("host:192.168.1.133") or bare ("py").
type FacetRules struct {
	Aliases map[string]string   `json:"aliases,omitempty"`
	Implies map[string][]string `json:"implies,omitempty"`
}

// ParsedQuery is the structured result of parsing a Booru + free-text search query.
type ParsedQuery struct {
	Raw          string
	FreeText     string
	Terms        []string
	Phrases      []string
	ActiveFacets []ActiveFacet
	SinceRaw     string
	SinceTime    time.Time
	AsOfRaw      string
	AsOfTime     time.Time
}

var facetNamespaces = map[string]bool{
	"repo":    true,
	"host":    true,
	"harness": true,
	"lang":    true,
	"kind":    true,
	"topic":   true,
	"file":    true,
}

var genericDirs = map[string]bool{
	"": true, ".": true, "..": true, "~": true,
	"home": true, "users": true, "user": true, "root": true,
	"tmp": true, "var": true, "opt": true, "etc": true, "mnt": true, "srv": true,
	"projects": true, "project": true, "repos": true, "repo": true, "src": true,
	"work": true, "workspace": true, "workspaces": true, "code": true, "dev": true,
	"git": true, "github": true, "desktop": true, "documents": true, "downloads": true,
}

var projectContainerDirs = map[string]bool{
	"projects":   true,
	"repos":      true,
	"src":        true,
	"work":       true,
	"workspace":  true,
	"workspaces": true,
	"code":       true,
}

var extToLang = map[string]string{
	".go":         "go",
	".py":         "python",
	".pyi":        "python",
	".ts":         "ts",
	".tsx":        "ts",
	".mts":        "ts",
	".cts":        "ts",
	".js":         "js",
	".jsx":        "js",
	".mjs":        "js",
	".cjs":        "js",
	".rs":         "rust",
	".sh":         "shell",
	".bash":       "shell",
	".zsh":        "shell",
	".fish":       "shell",
	".md":         "markdown",
	".mdx":        "markdown",
	".sql":        "sql",
	".css":        "css",
	".scss":       "css",
	".html":       "html",
	".htm":        "html",
	".json":       "json",
	".yaml":       "yaml",
	".yml":        "yaml",
	".toml":       "toml",
	".c":          "c",
	".h":          "c",
	".cc":         "cpp",
	".cpp":        "cpp",
	".hpp":        "cpp",
	".java":       "java",
	".rb":         "ruby",
	".php":        "php",
	".lua":        "lua",
	".nix":        "nix",
	".dockerfile": "docker",
}

// sshFlagsWithArg are OpenSSH options that consume the next argv token.
var sshFlagsWithArg = map[string]bool{
	"-b": true, "-c": true, "-D": true, "-E": true, "-e": true, "-F": true,
	"-I": true, "-i": true, "-J": true, "-L": true, "-l": true, "-m": true,
	"-O": true, "-o": true, "-p": true, "-Q": true, "-R": true, "-S": true,
	"-W": true, "-w": true,
}

var scpFlagsWithArg = map[string]bool{
	"-c": true, "-F": true, "-i": true, "-J": true, "-l": true,
	"-o": true, "-P": true, "-S": true,
}

var (
	validHostRE   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9._-]{0,61}[a-z0-9])?$`)
	slugCleanRE   = regexp.MustCompile(`[^a-z0-9._-]+`)
	dotWorktreeRE = regexp.MustCompile(`^\.([a-z0-9][a-z0-9._-]*)-wt$`)
	podWorktreeRE = regexp.MustCompile(`^pod[1-6]-[a-z0-9._-]+$`)
)

func loadFacetRules(explicitPath string) FacetRules {
	candidates := make([]string, 0, 2)
	if p := strings.TrimSpace(explicitPath); p != "" {
		candidates = append(candidates, p)
	} else if base := sources.ConfigHome(); filepath.IsAbs(base) {
		candidates = append(candidates, filepath.Join(base, "deja", "facets.json"))
	}
	for _, p := range candidates {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var r FacetRules
		if json.Unmarshal(b, &r) == nil {
			return normalizeFacetRules(r)
		}
	}
	return FacetRules{}
}

func normalizeFacetRules(in FacetRules) FacetRules {
	out := FacetRules{}
	if len(in.Aliases) > 0 {
		out.Aliases = make(map[string]string, len(in.Aliases))
		for k, v := range in.Aliases {
			nk := strings.ToLower(strings.TrimSpace(k))
			nv := strings.ToLower(strings.TrimSpace(v))
			if nk != "" && nv != "" {
				out.Aliases[nk] = nv
			}
		}
	}
	if len(in.Implies) > 0 {
		out.Implies = make(map[string][]string, len(in.Implies))
		for k, vals := range in.Implies {
			nk := strings.ToLower(strings.TrimSpace(k))
			if nk == "" {
				continue
			}
			clean := make([]string, 0, len(vals))
			for _, v := range vals {
				nv := strings.ToLower(strings.TrimSpace(v))
				if nv != "" {
					clean = append(clean, nv)
				}
			}
			if len(clean) > 0 {
				out.Implies[nk] = clean
			}
		}
	}
	return out
}

func (r FacetRules) resolveAlias(ns, val string) (string, string) {
	ns = strings.ToLower(strings.TrimSpace(ns))
	val = strings.ToLower(strings.TrimSpace(val))
	if val == "" || len(r.Aliases) == 0 {
		return ns, val
	}
	seen := make(map[string]bool, 4)
	for range 8 {
		full := ns + ":" + val
		if seen[full] {
			break
		}
		seen[full] = true
		if target, ok := r.Aliases[full]; ok {
			if tns, tval, hasColon := strings.Cut(target, ":"); hasColon && facetNamespaces[tns] {
				ns, val = tns, tval
			} else {
				val = target
			}
			continue
		}
		if target, ok := r.Aliases[val]; ok {
			if tns, tval, hasColon := strings.Cut(target, ":"); hasColon && facetNamespaces[tns] {
				ns, val = tns, tval
			} else {
				val = target
			}
			continue
		}
		break
	}
	return ns, val
}

func (r FacetRules) expandImplications(facets []string) []string {
	if len(r.Implies) == 0 || len(facets) == 0 {
		return facets
	}
	have := make(map[string]bool, len(facets)+4)
	out := make([]string, 0, len(facets)+4)
	queue := make([]string, 0, len(facets))
	for _, f := range facets {
		if !have[f] {
			have[f] = true
			out = append(out, f)
			queue = append(queue, f)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		_, val, _ := strings.Cut(cur, ":")
		implied := slices.Clone(r.Implies[cur])
		if val != "" {
			implied = append(implied, r.Implies[val]...)
		}
		for _, next := range implied {
			ns, nv, ok := strings.Cut(next, ":")
			if !ok || !facetNamespaces[ns] || nv == "" {
				continue
			}
			ns, nv = r.resolveAlias(ns, nv)
			tok := ns + ":" + nv
			if !have[tok] {
				have[tok] = true
				out = append(out, tok)
				queue = append(queue, tok)
			}
		}
	}
	return out
}

// ParseQuery splits a Booru-style query string into structured facet filters,
// relative/absolute `since:` bounds, quoted phrases, and free-text terms.
func ParseQuery(raw string, now time.Time, rules FacetRules) ParsedQuery {
	pq := ParsedQuery{
		Raw:          strings.TrimSpace(raw),
		Terms:        []string{},
		Phrases:      []string{},
		ActiveFacets: []ActiveFacet{},
	}
	if pq.Raw == "" {
		return pq
	}
	tokens := scanQueryTokens(pq.Raw)
	freeParts := make([]string, 0, len(tokens))
	seenFacet := make(map[string]bool)
	for _, tok := range tokens {
		if tok.quoted {
			phrase := strings.TrimSpace(tok.value)
			if phrase != "" {
				pq.Phrases = append(pq.Phrases, strings.ToLower(phrase))
				freeParts = append(freeParts, `"`+phrase+`"`)
			}
			continue
		}
		if af, ok := parseFacetToken(tok.value, rules); ok {
			key := af.Namespace + ":" + af.Value + ":" + strconv.FormatBool(af.Negated)
			if !seenFacet[key] {
				seenFacet[key] = true
				pq.ActiveFacets = append(pq.ActiveFacets, af)
			}
			continue
		}
		if rawSince, sinceTime, ok := parseSinceToken(tok.value, now); ok {
			pq.SinceRaw = rawSince
			pq.SinceTime = sinceTime
			continue
		}
		if rawAsOf, asOfTime, ok := parseAsOfToken(tok.value, now); ok {
			pq.AsOfRaw = rawAsOf
			pq.AsOfTime = asOfTime
			continue
		}
		freeParts = append(freeParts, tok.value)
	}
	pq.FreeText = strings.TrimSpace(strings.Join(freeParts, " "))
	pq.Terms = extractQueryTerms(pq.FreeText, pq.Phrases)
	return pq
}

type rawToken struct {
	value  string
	quoted bool
}

func scanQueryTokens(s string) []rawToken {
	var out []rawToken
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] == '"' {
			start := i + 1
			end := strings.IndexByte(s[start:], '"')
			if end < 0 {
				out = append(out, rawToken{value: s[start:], quoted: true})
				break
			}
			out = append(out, rawToken{value: s[start : start+end], quoted: true})
			i = start + end + 1
			continue
		}
		start := i
		inQuote := false
		for i < len(s) {
			if s[i] == '"' {
				inQuote = !inQuote
				i++
				continue
			}
			if !inQuote && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
				break
			}
			i++
		}
		out = append(out, rawToken{value: s[start:i]})
	}
	return out
}

func parseFacetToken(tok string, rules FacetRules) (ActiveFacet, bool) {
	negated := false
	clean := tok
	switch {
	case strings.HasPrefix(clean, "-"):
		negated = true
		clean = clean[1:]
	case strings.HasPrefix(clean, "+"):
		clean = clean[1:]
	}
	ns, val, ok := strings.Cut(clean, ":")
	if !ok {
		return ActiveFacet{}, false
	}
	ns = strings.ToLower(strings.TrimSpace(ns))
	if !facetNamespaces[ns] {
		return ActiveFacet{}, false
	}
	val = strings.Trim(strings.TrimSpace(val), `"`)
	if val == "" {
		return ActiveFacet{}, false
	}
	ns, val = rules.resolveAlias(ns, val)
	prefix := ""
	if negated {
		prefix = "-"
	}
	return ActiveFacet{
		Namespace: ns,
		Value:     val,
		Negated:   negated,
		Token:     prefix + ns + ":" + val,
	}, true
}

func parseSinceToken(tok string, now time.Time) (string, time.Time, bool) {
	ns, val, ok := strings.Cut(tok, ":")
	if !ok || !strings.EqualFold(strings.TrimPrefix(ns, "+"), "since") {
		return "", time.Time{}, false
	}
	val = strings.Trim(strings.TrimSpace(val), `"`)
	if val == "" {
		return "", time.Time{}, false
	}
	if t, err := time.Parse("2006-01-02", val); err == nil {
		return val, t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339Nano, val); err == nil {
		return val, t.UTC(), true
	}
	return parseRelativeTimeOffset(val, now)
}

func parseAsOfToken(tok string, now time.Time) (string, time.Time, bool) {
	ns, val, ok := strings.Cut(tok, ":")
	if !ok {
		return "", time.Time{}, false
	}
	nsClean := strings.TrimPrefix(ns, "+")
	if !strings.EqualFold(nsClean, "as_of") && !strings.EqualFold(nsClean, "until") {
		return "", time.Time{}, false
	}
	return parseAsOfSpec(val, now)
}

func parseAsOfSpec(val string, now time.Time) (string, time.Time, bool) {
	val = strings.Trim(strings.TrimSpace(val), `"`)
	if val == "" {
		return "", time.Time{}, false
	}
	if t, err := time.Parse("2006-01-02", val); err == nil {
		eod := time.Date(t.Year(), t.Month(), t.Day(), 23, 59, 59, 999999999, time.UTC)
		return val, eod, true
	}
	if t, err := time.Parse(time.RFC3339Nano, val); err == nil {
		return val, t.UTC(), true
	}
	return parseRelativeTimeOffset(val, now)
}

func parseRelativeTimeOffset(val string, now time.Time) (string, time.Time, bool) {
	low := strings.ToLower(strings.TrimSpace(val))
	if len(low) < 2 {
		return "", time.Time{}, false
	}
	unit := low[len(low)-1]
	numStr := low[:len(low)-1]
	n, err := strconv.Atoi(numStr)
	if err != nil || n <= 0 {
		return "", time.Time{}, false
	}
	switch unit {
	case 'h':
		return low, now.Add(-time.Duration(n) * time.Hour), true
	case 'd':
		return low, now.AddDate(0, 0, -n), true
	case 'w':
		return low, now.AddDate(0, 0, -n*7), true
	case 'm':
		return low, now.AddDate(0, -n, 0), true
	}
	return "", time.Time{}, false
}

var queryStopWords = map[string]bool{
	// English prepositions, articles, auxiliaries, and question framing words
	"a": true, "an": true, "the": true, "in": true, "of": true, "to": true,
	"on": true, "at": true, "by": true, "or": true, "is": true, "it": true,
	"as": true, "be": true, "if": true, "so": true, "do": true, "no": true,
	"up": true, "we": true, "he": true, "me": true, "my": true, "for": true,
	"you": true, "your": true, "any": true, "all": true, "some": true,
	"and": true, "with": true, "from": true, "into": true, "when": true,
	"what": true, "where": true, "which": true, "that": true, "this": true,
	"how": true, "why": true, "who": true, "are": true, "was": true,
	"were": true, "been": true, "have": true, "has": true, "had": true,
	"can": true, "will": true, "about": true, "after": true, "before": true,
	// Russian prepositions, conjunctions, particles, and question words
	"в": true, "во": true, "с": true, "со": true, "и": true, "к": true,
	"ко": true, "о": true, "об": true, "обо": true, "у": true, "а": true,
	"но": true, "да": true, "не": true, "ни": true, "же": true, "ли": true,
	"бы": true, "на": true, "по": true, "из": true, "за": true, "от": true,
	"до": true, "при": true, "про": true, "без": true, "под": true, "над": true,
	"для": true, "или": true, "как": true, "что": true, "это": true,
	"где": true, "когда": true, "чтобы": true, "если": true, "через": true,
	"между": true,
}

func isSubstantiveQueryTerm(t string) bool {
	if t == "" || queryStopWords[t] {
		return false
	}
	if utf8.RuneCountInString(t) >= 2 {
		return true
	}
	r, _ := utf8.DecodeRuneInString(t)
	return r != utf8.RuneError && cjkfold.Unspaced(r)
}

func extractQueryTerms(freeText string, phrases []string) []string {
	if strings.TrimSpace(freeText) == "" {
		return []string{}
	}
	seen := make(map[string]bool)
	rawOut := make([]string, 0, 8)
	add := func(t string) {
		t = strings.ToLower(strings.TrimSpace(t))
		t = strings.Trim(t, `"'.,;!?()[]{}`)
		if t == "" || seen[t] {
			return
		}
		seen[t] = true
		rawOut = append(rawOut, t)
	}
	qTerms, qPhrases := query.QueryParts(freeText)
	for _, p := range phrases {
		for w := range strings.FieldsSeq(p) {
			add(w)
		}
	}
	for _, p := range qPhrases {
		for w := range strings.FieldsSeq(p) {
			add(w)
		}
	}
	for _, t := range qTerms {
		add(t)
	}
	if len(rawOut) == 0 {
		for w := range strings.FieldsSeq(freeText) {
			add(w)
		}
	}
	substantive := make([]string, 0, len(rawOut))
	for _, t := range rawOut {
		if isSubstantiveQueryTerm(t) {
			substantive = append(substantive, t)
		}
	}
	if len(substantive) > 0 {
		return substantive
	}
	return rawOut
}

// extractSessionFacets deterministically derives repo:, host:, harness:, lang:,
// and kind: facets for one session and applies any alias/implication rules.
func extractSessionFacets(meta index.SessionMeta, cmds []string, isSpawned, isPreserved bool, childCount int, rules FacetRules) (facets []string, primaryRepo string) {
	seen := make(map[string]bool, 12)
	out := make([]string, 0, 12)
	add := func(ns, rawVal string) string {
		val := strings.ToLower(strings.TrimSpace(rawVal))
		if val == "" {
			return ""
		}
		ns, val = rules.resolveAlias(ns, val)
		if val == "" {
			return ""
		}
		tok := ns + ":" + val
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
		return val
	}

	addRepo := func(rawVal string) string {
		val := strings.ToLower(strings.TrimSpace(rawVal))
		if val == "" {
			return ""
		}
		ns, resolved := rules.resolveAlias("repo", val)
		if resolved == "" {
			return ""
		}
		if ns == "repo" && isBlockedEmergentRepo(resolved) {
			return ""
		}
		tok := ns + ":" + resolved
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
		if ns == "repo" {
			return resolved
		}
		return ""
	}

	// 1. repo: from touched file paths first (more accurate when session ran in /tmp/ai or ~),
	// then from meta.BareProject(). Never emit blocked umbrella/scratch pseudo-repos.
	reposFromTouched := extractReposFromPaths(meta.Touched)
	for _, r := range reposFromTouched {
		v := addRepo(r)
		if primaryRepo == "" && v != "" {
			primaryRepo = v
		}
	}
	bareProj := meta.BareProject()
	projRepo := repoSlugFromProject(bareProj)
	if projRepo != "" &&
		!(IsWebHarness(meta.Harness) && (strings.EqualFold(projRepo, meta.Harness) || IsWebHarness(projRepo))) {
		if !isScratchProject(bareProj) && !isBlockedEmergentRepo(projRepo) {
			v := addRepo(projRepo)
			if v != "" {
				primaryRepo = v
			}
		}
	}
	if primaryRepo == "" && !IsWebHarness(meta.Harness) && isWorkspaceRootProject(bareProj, projRepo) {
		add("kind", "workspace")
	}

	// 2. host: from executed commands and sync origin machine.
	for _, h := range extractHostsFromCommands(cmds, rules) {
		add("host", h)
	}
	if meta.From != "" && meta.From != "repo" && meta.From != "local" {
		if h := cleanHostToken(meta.From, rules); h != "" {
			add("host", h)
		}
	}

	// 3. harness:
	if meta.Harness != "" {
		add("harness", meta.Harness)
	}

	// 4. lang: from touched file extensions.
	for _, p := range meta.Touched {
		if lang := langFromPath(p); lang != "" {
			add("lang", lang)
		}
	}

	// 5. kind:
	if hasEditSignal(meta) {
		add("kind", "edits")
	}
	if childCount > 0 {
		add("kind", "swarm")
	}
	if meta.IsPromotedNote() || meta.Lifecycle != "" {
		add("kind", "notes")
	}
	if isPreserved {
		add("kind", "preserved")
	}
	if isSpawned {
		add("kind", "spawned")
	}

	out = rules.expandImplications(out)
	// Keep deterministic order by namespace priority then value.
	slices.SortFunc(out, compareFacetToken)
	return out, primaryRepo
}

func compareFacetToken(a, b string) int {
	na, va, _ := strings.Cut(a, ":")
	nb, vb, _ := strings.Cut(b, ":")
	if c := cmp.Compare(namespaceOrder(na), namespaceOrder(nb)); c != 0 {
		return c
	}
	return strings.Compare(va, vb)
}

func namespaceOrder(ns string) int {
	switch ns {
	case "repo":
		return 0
	case "host":
		return 1
	case "harness":
		return 2
	case "lang":
		return 3
	case "kind":
		return 4
	default:
		return 5
	}
}

func isScratchProject(proj string) bool {
	p := strings.ToLower(strings.Trim(strings.ReplaceAll(proj, `\`, "/"), "/"))
	return p == "" || p == "tmp/ai" || p == "tmp" || p == "~" || p == "home" || p == "root"
}

func isWorkspaceRootProject(bareProj, projRepo string) bool {
	p := strings.ToLower(strings.Trim(strings.ReplaceAll(bareProj, `\`, "/"), "/"))
	if p == "" {
		return false
	}
	if isScratchProject(p) {
		return true
	}
	switch projRepo {
	case "tmp-ai", "huuh", "tmp", "home", "root":
		return true
	}
	parts := strings.Split(p, "/")
	return len(parts) == 2 && (parts[0] == "home" || parts[0] == "users")
}

func canonicalRepoAlias(slug string) string {
	switch slug {
	case "deja", "deja-vu-inspect", "logovo-deja":
		return "deja-vu"
	}
	return slug
}

func worktreeRepoFromParts(parts []string, lowPath string) string {
	for i, raw := range parts {
		seg := strings.ToLower(strings.TrimSpace(raw))
		if seg == "" {
			continue
		}
		// Match /.deja-wt/<branch> or /.<repo>-wt/<branch>.
		if m := dotWorktreeRE.FindStringSubmatch(seg); len(m) == 2 {
			if slug := canonicalRepoAlias(cleanSlug(m[1])); slug != "" && !genericDirs[slug] {
				return slug
			}
		}
		// Match /wt/pod[1-6]-<branch> or /wt/<branch> containing deja-vu package paths.
		if seg == "wt" && i+1 < len(parts) {
			branch := strings.ToLower(strings.TrimSpace(parts[i+1]))
			if podWorktreeRE.MatchString(branch) ||
				strings.Contains(lowPath, "/internal/serve/") ||
				strings.Contains(lowPath, "/internal/index/") ||
				strings.Contains(lowPath, "/internal/embed/") ||
				strings.Contains(lowPath, "/cmd/deja/") {
				return "deja-vu"
			}
		}
		// Map known deja-vu scratch clones directly to deja-vu.
		if seg == "deja-vu-inspect" || seg == "logovo-deja" {
			return "deja-vu"
		}
	}
	return ""
}

func repoSlugFromProject(proj string) string {
	p := strings.Trim(strings.ReplaceAll(strings.TrimSpace(proj), `\`, "/"), "/")
	if p == "" {
		return ""
	}
	parts := strings.Split(p, "/")
	lowPath := "/" + strings.ToLower(p) + "/"
	if wt := worktreeRepoFromParts(parts, lowPath); wt != "" {
		return wt
	}
	// Look for explicit container parent like Projects/<repo> or .deja-wt/<branch>.
	for i := range len(parts) - 1 {
		seg := strings.ToLower(parts[i])
		if projectContainerDirs[seg] {
			if slug := canonicalRepoAlias(cleanSlug(parts[i+1])); slug != "" && !genericDirs[slug] {
				return slug
			}
		}
	}
	// Special-case tmp/ai so scratch sessions stay identifiable for workspace checks.
	if strings.EqualFold(p, "tmp/ai") {
		return "tmp-ai"
	}
	// Otherwise walk from leaf backwards to the first non-generic segment.
	for _, seg := range slices.Backward(parts) {
		slug := canonicalRepoAlias(cleanSlug(seg))
		if slug != "" && !genericDirs[slug] && !strings.HasPrefix(seg, ".") {
			return slug
		}
	}
	return canonicalRepoAlias(cleanSlug(parts[len(parts)-1]))
}

func extractReposFromPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	counts := make(map[string]int, 4)
	for _, raw := range paths {
		p := strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/")
		parts := strings.Split(p, "/")
		lowPath := strings.ToLower(p)
		if wt := worktreeRepoFromParts(parts, lowPath); wt != "" {
			counts[wt]++
			continue
		}
		for i := range len(parts) - 1 {
			seg := strings.ToLower(parts[i])
			if projectContainerDirs[seg] && i+2 < len(parts) {
				if seg == "src" && !isHomeSrcDir(parts, i) {
					continue
				}
				cand := parts[i+1]
				if strings.HasPrefix(cand, ".") || langFromPath(cand) != "" {
					continue
				}
				if slug := canonicalRepoAlias(cleanSlug(cand)); slug != "" && !genericDirs[slug] {
					counts[slug]++
					break
				}
			}
			// Handle /root/<repo>/... on VPS paths.
			if seg == "root" && i+2 < len(parts) {
				cand := parts[i+1]
				if strings.HasPrefix(cand, ".") || langFromPath(cand) != "" {
					continue
				}
				if slug := canonicalRepoAlias(cleanSlug(cand)); slug != "" && !genericDirs[slug] {
					counts[slug]++
					break
				}
			}
		}
	}
	if len(counts) == 0 {
		return nil
	}
	repos := make([]string, 0, len(counts))
	for k := range counts {
		repos = append(repos, k)
	}
	slices.SortFunc(repos, func(a, b string) int {
		if c := cmp.Compare(counts[b], counts[a]); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return repos
}

func isHomeSrcDir(parts []string, i int) bool {
	if i == 1 && parts[0] == "~" {
		return true
	}
	return i >= 2 && (strings.EqualFold(parts[i-2], "home") || strings.EqualFold(parts[i-2], "users"))
}

func cleanSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugCleanRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-._")
	if hexSlugRE.MatchString(s) {
		return ""
	}
	return s
}

func langFromPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	base := strings.ToLower(path.Base(p))
	if base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") {
		return "docker"
	}
	if base == "makefile" {
		return "make"
	}
	ext := strings.ToLower(path.Ext(base))
	return extToLang[ext]
}

func hasEditSignal(meta index.SessionMeta) bool {
	if len(meta.Touched) > 0 {
		return true
	}
	for tool, count := range meta.ToolCalls {
		if count <= 0 {
			continue
		}
		low := strings.ToLower(tool)
		if strings.Contains(low, "edit") || strings.Contains(low, "write") || strings.Contains(low, "patch") || strings.Contains(low, "replace") {
			return true
		}
	}
	return false
}

// extractHostsFromCommands scans shell commands for ssh/scp/rsync/--remote
// targets and filters out flags, localhost, loopback, and bare IP octets.
func extractHostsFromCommands(cmds []string, rules FacetRules) []string {
	if len(cmds) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	addHost := func(raw string) {
		if h := cleanHostToken(raw, rules); h != "" && !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	for _, cmd := range cmds {
		for seg := range strings.SplitSeq(splitShellDelims(cmd), "\n") {
			fields := splitShellWords(seg)
			if len(fields) == 0 {
				continue
			}
			// Check --remote <host> / --remote=<host> anywhere in the command.
			for i := 0; i < len(fields); i++ {
				f := fields[i]
				if val, ok := strings.CutPrefix(f, "--remote="); ok {
					addHost(val)
				} else if f == "--remote" && i+1 < len(fields) {
					addHost(fields[i+1])
					i++
				}
			}
			// Advance past env assignments and common wrappers (sudo, timeout, env).
			idx := skipShellWrappers(fields)
			if idx >= len(fields) {
				continue
			}
			prog := strings.ToLower(path.Base(fields[idx]))
			args := fields[idx+1:]
			switch prog {
			case "ssh":
				if target := extractSSHHost(args); target != "" {
					addHost(target)
				}
			case "scp", "rsync":
				for _, h := range extractCopyHosts(args, prog == "scp") {
					addHost(h)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func splitShellDelims(cmd string) string {
	repl := strings.NewReplacer("&&", "\n", "||", "\n", ";", "\n", "|", "\n")
	return repl.Replace(cmd)
}

func splitShellWords(s string) []string {
	var out []string
	var cur strings.Builder
	quote := byte(0)
	for i := range len(s) {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func skipShellWrappers(fields []string) int {
	i := 0
	for i < len(fields) {
		f := fields[i]
		if f == "$" || f == "#" {
			i++
			continue
		}
		if strings.Contains(f, "=") && !strings.HasPrefix(f, "-") && !strings.Contains(f, "/") {
			i++
			continue
		}
		base := strings.ToLower(path.Base(f))
		switch base {
		case "sudo", "guisudo", "env", "nohup", "command", "exec":
			i++
			continue
		case "timeout":
			i += 2
			continue
		}
		break
	}
	return i
}

func extractSSHHost(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if strings.HasPrefix(a, "-") {
			if sshFlagsWithArg[a] {
				i++
			}
			continue
		}
		return a
	}
	return ""
}

func extractCopyHosts(args []string, isSCP bool) []string {
	var hosts []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			if isSCP && scpFlagsWithArg[a] {
				i++
			}
			continue
		}
		if strings.Contains(a, "://") {
			continue
		}
		hostPart, _, ok := strings.Cut(a, ":")
		if !ok || len(hostPart) <= 1 || strings.Contains(hostPart, "/") || strings.Contains(hostPart, `\`) {
			continue
		}
		hosts = append(hosts, hostPart)
	}
	return hosts
}

func cleanHostToken(raw string, rules FacetRules) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'[](),;`)
	if s == "" || strings.HasPrefix(s, "-") || strings.ContainsAny(s, "$<>{}*?/|\\ \t") {
		return ""
	}
	if _, after, ok := strings.Cut(s, "@"); ok {
		s = after
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.ToLower(strings.Trim(s, "[]"))
	if s == "" || s == "localhost" || s == "local" || strings.HasSuffix(s, ".localdomain") {
		return ""
	}
	// Check explicit aliases before filtering numeric IPs so users can map
	// "host:192.168.1.133" -> "host:jenkem" cleanly.
	if len(rules.Aliases) > 0 {
		if _, resolved := rules.resolveAlias("host", s); resolved != s {
			s = resolved
		}
	}
	if ip := net.ParseIP(s); ip != nil {
		// Filter loopback and unspecified IPs; keep unaliased IPs out of the
		// host rail so raw octets/IPs don't clutter human host tags.
		return ""
	}
	// Reject bare numbers / IP octets and require at least one ASCII letter.
	hasLetter := false
	for i := range len(s) {
		if s[i] >= 'a' && s[i] <= 'z' {
			hasLetter = true
			break
		}
	}
	if !hasLetter || len(s) < 2 || !validHostRE.MatchString(s) {
		return ""
	}
	return s
}
