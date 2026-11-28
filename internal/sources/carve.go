package sources

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

// Carve (.crv) conversation ledger backend and first-class harnesses built on
// top of it.
//
// Gorge archives web AI conversations as deterministic Carve (.crv) documents:
// leading YAML frontmatter (`---yaml ... ---`), followed by attributed turn
// containers (`{#turn-... date="..."}\n::: turn [#N id="..."]`) containing
// nested sub-containers (`::: user`, `::: thoughts`, `::: model`,
// `::: sources`, `::: media`).
//
// One shared zero-dependency single-pass Carve parser powers:
//   - ai-mode    (~/Documents/Notes/gorge/ai-mode, DEJA_AIMODE_ROOT)
//   - gemini-web (~/Documents/Notes/gorge/gemini,  DEJA_GEMINI_WEB_ROOT)
//   - carve      (optional extra roots via DEJA_CARVE_ROOTS)

// AiModeRoot returns the directory holding Google Search AI Mode .crv archives.
func AiModeRoot() string {
	return expandTilde(EnvPath("DEJA_AIMODE_ROOT", filepath.Join(Home(), "Documents", "Notes", "gorge", "ai-mode")))
}

// GeminiWebRoot returns the directory holding Gemini Web .crv archives.
func GeminiWebRoot() string {
	return expandTilde(EnvPath("DEJA_GEMINI_WEB_ROOT", filepath.Join(Home(), "Documents", "Notes", "gorge", "gemini")))
}

// CarveRoots returns extra user-configured .crv directories from
// DEJA_CARVE_ROOTS (OS path-list separated, empty when unset).
func CarveRoots() []string {
	raw := strings.TrimSpace(os.Getenv("DEJA_CARVE_ROOTS"))
	if raw == "" {
		return []string{}
	}
	var out []string
	for _, entry := range filepath.SplitList(raw) {
		p := strings.TrimSpace(entry)
		if p == "" {
			continue
		}
		p = filepath.Clean(expandTilde(p))
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func carveIncludeThoughts() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("DEJA_CARVE_THOUGHTS")))
	return v == "1" || v == "true" || v == "yes"
}

func carveIncludeSources() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("DEJA_CARVE_SOURCES")))
	return v != "0" && v != "false" && v != "no"
}

func carveIncludeAutomated() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("DEJA_CARVE_INCLUDE_AUTOMATED")))
	return v == "1" || v == "true" || v == "yes"
}

// listDirectCrv returns regular non-hidden *.crv files directly inside root,
// resolving root if it is a symlink while reporting paths under root.
func listDirectCrv(root string) []string {
	if root == "" {
		return nil
	}
	walked, under := walkRoot(root)
	entries, err := os.ReadDir(walked)
	if err != nil {
		if os.IsPermission(err) {
			diagWalkError(root, err)
		}
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".crv") {
			continue
		}
		if !isRegularWalkEntry(e) {
			continue
		}
		out = append(out, under(filepath.Join(walked, name)))
	}
	return out
}

// AiModeFiles lists Google AI Mode .crv files (top-level only, skipping
// attachments/ and hidden directories).
func AiModeFiles() []string {
	return listDirectCrv(AiModeRoot())
}

// AiModeUnderRoot reports whether p belongs to the ai-mode store.
func AiModeUnderRoot(p string) bool {
	root := filepath.Clean(AiModeRoot())
	if root == "" || !strings.HasSuffix(p, ".crv") {
		return false
	}
	base := filepath.Base(p)
	if strings.HasPrefix(base, ".") {
		return false
	}
	return filepath.Clean(filepath.Dir(p)) == root
}

// LoadAiMode reads every Google AI Mode .crv session.
func LoadAiMode() []model.Session {
	return parseFiles(AiModeFiles(), ParseAiModeFile)
}

// carveSubfolderProject returns the nested folder name when path lives inside
// a non-hidden subdirectory under root, or "" when path sits at the flat root
// or outside it.
func carveSubfolderProject(root, path string) string {
	if root == "" {
		return ""
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(filepath.Dir(path)))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	base := filepath.Base(rel)
	if base == "." || base == "" || strings.HasPrefix(base, ".") {
		return ""
	}
	return base
}

// ParseAiModeFile parses one Google AI Mode .crv file.
func ParseAiModeFile(path string) ([]model.Session, error) {
	return parseCarveFile(path, "ai-mode", carveSubfolderProject(AiModeRoot(), path))
}

// GeminiWebFiles lists Gemini Web .crv files (skipping .automated/ unless
// DEJA_CARVE_INCLUDE_AUTOMATED=1, and always skipping attachments/).
func GeminiWebFiles() []string {
	root := GeminiWebRoot()
	out := listDirectCrv(root)
	if carveIncludeAutomated() {
		out = append(out, listDirectCrv(filepath.Join(root, ".automated"))...)
	}
	return out
}

// GeminiWebUnderRoot reports whether p belongs to the gemini-web store.
func GeminiWebUnderRoot(p string) bool {
	root := filepath.Clean(GeminiWebRoot())
	if root == "" || !strings.HasSuffix(p, ".crv") {
		return false
	}
	base := filepath.Base(p)
	if strings.HasPrefix(base, ".") {
		return false
	}
	dir := filepath.Clean(filepath.Dir(p))
	if dir == root {
		return true
	}
	return carveIncludeAutomated() && dir == filepath.Join(root, ".automated")
}

// LoadGeminiWeb reads every Gemini Web .crv session.
func LoadGeminiWeb() []model.Session {
	return parseFiles(GeminiWebFiles(), ParseGeminiWebFile)
}

// ParseGeminiWebFile parses one Gemini Web .crv file.
func ParseGeminiWebFile(path string) ([]model.Session, error) {
	return parseCarveFile(path, "gemini-web", carveSubfolderProject(GeminiWebRoot(), path))
}

// carveSkipDir reports whether a subdirectory should be skipped while walking
// generic DEJA_CARVE_ROOTS.
func carveSkipDir(name string) bool {
	return strings.HasPrefix(name, ".") || name == "attachments" || name == "node_modules"
}

// CarveFiles lists .crv files under DEJA_CARVE_ROOTS, skipping hidden dirs,
// attachments/, and any file already owned by ai-mode or gemini-web.
func CarveFiles() []string {
	roots := CarveRoots()
	if len(roots) == 0 {
		return nil
	}
	var out []string
	var seen []os.FileInfo
	for _, root := range roots {
		walked, under := walkRoot(root)
		_ = filepath.WalkDir(walked, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				if os.IsPermission(err) {
					diagWalkError(p, err)
				}
				return nil
			}
			if d.IsDir() {
				if p != walked && carveSkipDir(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".crv") {
				return nil
			}
			if !isRegularWalkEntry(d) {
				return nil
			}
			q := under(p)
			if AiModeUnderRoot(q) || GeminiWebUnderRoot(q) {
				return nil
			}
			fi, err := os.Stat(q)
			if err != nil || !fi.Mode().IsRegular() {
				return nil
			}
			for _, prev := range seen {
				if os.SameFile(prev, fi) {
					return nil
				}
			}
			seen = append(seen, fi)
			out = append(out, q)
			return nil
		})
	}
	return out
}

// CarveUnderRoot reports whether p belongs to a configured DEJA_CARVE_ROOTS
// directory (and not to ai-mode or gemini-web).
func CarveUnderRoot(p string) bool {
	if !strings.HasSuffix(p, ".crv") || AiModeUnderRoot(p) || GeminiWebUnderRoot(p) {
		return false
	}
	base := filepath.Base(p)
	if strings.HasPrefix(base, ".") {
		return false
	}
	clean := filepath.Clean(p)
	for _, root := range CarveRoots() {
		rel, err := filepath.Rel(root, clean)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		// Reject paths traversing a hidden or attachments directory.
		parts := strings.Split(filepath.ToSlash(filepath.Dir(rel)), "/")
		skip := false
		for _, part := range parts {
			if part != "." && part != "" && carveSkipDir(part) {
				skip = true
				break
			}
		}
		if !skip {
			return true
		}
	}
	return false
}

// LoadCarve reads every session under DEJA_CARVE_ROOTS.
func LoadCarve() []model.Session {
	return parseFiles(CarveFiles(), ParseCarveFile)
}

// ParseCarveFile parses one generic .crv file from DEJA_CARVE_ROOTS.
func ParseCarveFile(path string) ([]model.Session, error) {
	proj := filepath.Base(filepath.Dir(path))
	if proj == "" || proj == "." || proj == string(filepath.Separator) {
		proj = "carve"
	}
	return parseCarveFile(path, "carve", proj)
}

// carveFrontmatter holds metadata extracted from a leading Carve frontmatter block.
type carveFrontmatter struct {
	id           string
	chatID       string
	title        string
	generator    string
	account      string
	canonicalURL string
	createdAt    string
	updatedAt    string
	branchedFrom string
	date         string
	tags         []string
}

type carveFrame struct {
	colons int
	kind   string
}

type carveTurn struct {
	date     string
	user     strings.Builder
	thoughts strings.Builder
	model    strings.Builder
	sources  strings.Builder
}

// parseCarveFile parses a Carve (.crv) conversation ledger (or general .crv
// document) into a single model.Session using exact Carve colon-fence stack
// matching and code-fence awareness.
func parseCarveFile(path, harness, project string) ([]model.Session, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var modTime time.Time
	if fi, statErr := f.Stat(); statErr == nil {
		modTime = fi.ModTime()
	}

	r := bufio.NewReaderSize(watchedReader(path, f), 32*1024)
	firstRaw, firstErr := r.ReadString('\n')
	if firstRaw == "" && firstErr != nil {
		if firstErr == io.EOF {
			return nil, nil
		}
		return nil, firstErr
	}
	firstLine := sanitizeCarveText(strings.TrimRight(strings.TrimPrefix(firstRaw, "\ufeff"), "\r\n"))

	var fm carveFrontmatter
	var buffered []string
	eofReached := firstErr == io.EOF

	firstTrim := strings.TrimSpace(firstLine)
	if !eofReached && (firstTrim == "---" || firstTrim == "---yaml" || firstTrim == "---yml" || firstTrim == "---toml" || firstTrim == "---json") {
		fmLines := []string{firstLine}
		closed := false
		for len(fmLines) < 512 {
			raw, rerr := r.ReadString('\n')
			if raw == "" && rerr != nil {
				if rerr == io.EOF {
					eofReached = true
					break
				}
				return nil, rerr
			}
			ln := sanitizeCarveText(strings.TrimRight(raw, "\r\n"))
			fmLines = append(fmLines, ln)
			if strings.TrimSpace(ln) == "---" {
				closed = true
				break
			}
			if rerr == io.EOF {
				eofReached = true
				break
			}
			if rerr != nil {
				return nil, rerr
			}
		}
		if closed {
			fm, _ = parseCarveFrontmatter(fmLines)
		} else {
			buffered = fmLines
		}
	} else {
		buffered = []string{firstLine}
	}

	s := model.Session{
		ID:      sanitizeCarveText(carveSessionID(fm, path)),
		Harness: harness,
		Project: sanitizeCarveText(carveProjectName(fm, harness, project)),
		Path:    path,
		Title:   sanitizeCarveText(strings.TrimSpace(fm.title)),
	}

	created := parseCarveTime(fm.createdAt)
	if created.IsZero() {
		created = parseCarveTime(fm.date)
	}
	updated := parseCarveTime(fm.updatedAt)
	// Only touch created_at up front: gorge/guard rewrites updated_at on every
	// offline recompile or enrichment, so touching updated_at unconditionally
	// would stamp historical chats as "today" and skew recency ranking.
	s.Touch(created)

	if parent := carveParentID(fm.branchedFrom); parent != "" && parent != s.ID {
		s.Kind = model.KindFork
		s.Parent = parent
	}

	includeThoughts := carveIncludeThoughts()
	includeSources := carveIncludeSources()

	var (
		stack         []carveFrame
		inCodeFence   bool
		codeFenceChar byte
		codeFenceLen  int

		pendingDate string
		curTurn     *carveTurn
		activeSub   string

		inPost      bool
		curPostDate string
		curPostBuf  strings.Builder

		fallbackBuf   strings.Builder
		fallbackTitle string
		sawStructured bool
	)

	flushTurn := func() {
		if curTurn == nil {
			return
		}
		turnTime := parseCarveTime(curTurn.date)
		if turnTime.IsZero() {
			turnTime = created
		}
		if turnTime.IsZero() {
			turnTime = updated
		}
		if turnTime.IsZero() {
			turnTime = modTime
		}
		s.Touch(turnTime)

		if u := strings.TrimSpace(curTurn.user.String()); u != "" {
			s.Messages = append(s.Messages, model.Message{
				Role: model.RoleUser,
				Text: capParsedMessage(u),
				Time: turnTime,
			})
		}

		var ab strings.Builder
		if includeThoughts {
			if th := strings.TrimSpace(curTurn.thoughts.String()); th != "" {
				ab.WriteString("[Thinking]\n")
				ab.WriteString(th)
			}
		}
		if m := strings.TrimSpace(curTurn.model.String()); m != "" {
			if ab.Len() > 0 {
				ab.WriteString("\n\n")
			}
			ab.WriteString(m)
		}
		if includeSources {
			if src := strings.TrimSpace(curTurn.sources.String()); src != "" {
				if ab.Len() > 0 {
					ab.WriteString("\n\nSources:\n")
				} else {
					ab.WriteString("Sources:\n")
				}
				ab.WriteString(src)
			}
		}
		if ans := strings.TrimSpace(ab.String()); ans != "" {
			s.Messages = append(s.Messages, model.Message{
				Role: model.RoleAssistant,
				Text: capParsedMessage(ans),
				Time: turnTime,
			})
		}
		curTurn = nil
		activeSub = ""
	}

	flushPost := func() {
		if !inPost {
			return
		}
		text := strings.TrimSpace(curPostBuf.String())
		if text != "" {
			ts := parseCarveTime(curPostDate)
			if ts.IsZero() {
				ts = created
			}
			if ts.IsZero() {
				ts = modTime
			}
			s.Touch(ts)
			s.Messages = append(s.Messages, model.Message{
				Role: model.RoleAssistant,
				Text: capParsedMessage(text),
				Time: ts,
			})
		}
		inPost = false
		curPostDate = ""
		curPostBuf.Reset()
	}

	appendLine := func(b *strings.Builder, line string) {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}

	appendToActive := func(line string) {
		if curTurn != nil {
			switch activeSub {
			case "user":
				appendLine(&curTurn.user, line)
			case "model", "assistant":
				appendLine(&curTurn.model, line)
			case "thoughts":
				if includeThoughts {
					appendLine(&curTurn.thoughts, line)
				}
			case "sources":
				if includeSources {
					appendLine(&curTurn.sources, line)
				}
			}
			return
		}
		if inPost {
			appendLine(&curPostBuf, line)
		}
	}

	processLine := func(line string) {
		// Track Markdown/Carve fenced code blocks (``` or ~~~) so container
		// markers inside code examples are treated as literal content.
		if inCodeFence {
			trimmed := strings.TrimSpace(line)
			if (strings.HasPrefix(line, "{#turn-") || strings.HasPrefix(line, "{#post-")) &&
				strings.HasSuffix(trimmed, "}") && extractCarveAttr(trimmed, "date") != "" {
				inCodeFence = false
				codeFenceChar = 0
				codeFenceLen = 0
				for top := len(stack) - 1; top >= 0; top-- {
					frame := stack[top]
					stack = stack[:top]
					if top == 0 {
						switch frame.kind {
						case "turn":
							flushTurn()
						case "post":
							flushPost()
						}
					}
				}
			} else {
				appendToActive(line)
				if len(stack) == 0 && !sawStructured {
					appendLine(&fallbackBuf, line)
				}
				if isCodeFenceCloser(line, codeFenceChar, codeFenceLen) {
					inCodeFence = false
					codeFenceChar = 0
					codeFenceLen = 0
				}
				return
			}
		}
		if ch, n, ok := parseCodeFenceOpener(line); ok {
			inCodeFence = true
			codeFenceChar = ch
			codeFenceLen = n
			appendToActive(line)
			if len(stack) == 0 && !sawStructured {
				appendLine(&fallbackBuf, line)
			}
			return
		}

		// Block-attribute line directly before a top-level turn/post container.
		if len(stack) == 0 {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") && len(trimmed) > 2 {
				if d := extractCarveAttr(trimmed, "date"); d != "" {
					pendingDate = d
				}
				return
			}
		}

		// Exact-length bare Carve container closer (`:::`, `::::`, ...).
		if closerLen, ok := parseCarveCloser(line); ok {
			if idx := findMatchingCarveFrame(stack, closerLen); idx >= 0 {
				// Pop any unclosed inner frames down through idx.
				for top := len(stack) - 1; top >= idx; top-- {
					frame := stack[top]
					stack = stack[:top]
					if top == 1 && curTurn != nil {
						activeSub = ""
					} else if top == 0 {
						switch frame.kind {
						case "turn":
							flushTurn()
						case "post":
							flushPost()
						}
					}
				}
				return
			}
		}

		// Carve typed container opener (`::: turn ...`, `::: user`, `::: >`, ...).
		if openerLen, kind, ok := parseCarveOpener(line); ok {
			stack = append(stack, carveFrame{colons: openerLen, kind: kind})
			depth := len(stack)
			if depth == 1 {
				switch kind {
				case "turn":
					sawStructured = true
					curTurn = &carveTurn{date: pendingDate}
					pendingDate = ""
					activeSub = ""
				case "post":
					sawStructured = true
					inPost = true
					curPostDate = pendingDate
					pendingDate = ""
					curPostBuf.Reset()
				}
				return
			}
			if depth == 2 && curTurn != nil {
				activeSub = kind
				return
			}
			// Depth >= 3 (e.g. `::: >`, `::: note`, `::: warning` inside model):
			// container frame is tracked on stack; omit the fence wrapper line
			// itself so inner prose flows cleanly into the active sub-block.
			return
		}

		// Ordinary content line.
		if len(stack) > 0 {
			appendToActive(line)
			return
		}
		if !sawStructured {
			trimmed := strings.TrimSpace(line)
			if fallbackTitle == "" && strings.HasPrefix(trimmed, "# ") {
				fallbackTitle = strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
			}
			appendLine(&fallbackBuf, line)
		}
	}

	for _, line := range buffered {
		processLine(line)
	}
	for !eofReached {
		raw, rerr := r.ReadString('\n')
		if raw == "" && rerr != nil {
			if rerr == io.EOF {
				break
			}
			return nil, rerr
		}
		processLine(sanitizeCarveText(strings.TrimRight(raw, "\r\n")))
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}

	// Per Carve spec PART 9 §12, unclosed containers run to EOF.
	flushTurn()
	flushPost()

	if len(s.Messages) == 0 && !sawStructured {
		if body := strings.TrimSpace(fallbackBuf.String()); body != "" {
			if s.Title == "" && fallbackTitle != "" {
				s.Title = fallbackTitle
			}
			ts := created
			if ts.IsZero() {
				ts = updated
			}
			if ts.IsZero() {
				ts = modTime
			}
			s.Touch(ts)
			s.Messages = append(s.Messages, model.Message{
				Role: model.RoleAssistant,
				Text: capParsedMessage(body),
				Time: ts,
			})
		}
	}

	if len(s.Messages) == 0 {
		return nil, nil
	}
	if s.Started.IsZero() {
		if !updated.IsZero() {
			s.Touch(updated)
		} else if !modTime.IsZero() {
			s.Touch(modTime)
		}
	}
	return []model.Session{s}, nil
}

func sanitizeCarveText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	return strings.ReplaceAll(s, "\x00", "\uFFFD")
}

func parseCarveFrontmatter(lines []string) (carveFrontmatter, int) {
	var fm carveFrontmatter
	if len(lines) == 0 {
		return fm, 0
	}
	first := strings.TrimSpace(lines[0])
	if first != "---" && first != "---yaml" && first != "---yml" && first != "---toml" && first != "---json" {
		return fm, 0
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return fm, 0
	}
	inTags := false
	for _, line := range lines[1:end] {
		if inTags {
			t := strings.TrimSpace(line)
			if strings.HasPrefix(t, "- ") {
				val := parseYAMLScalar(strings.TrimSpace(t[2:]))
				if val != "" {
					fm.tags = append(fm.tags, val)
				}
				continue
			}
			if line != "" && line[0] != ' ' && line[0] != '\t' {
				inTags = false
			} else {
				continue
			}
		}
		// Top-level YAML key: value (column 0 only).
		if line == "" || line[0] == ' ' || line[0] == '\t' || line[0] == '#' {
			continue
		}
		k, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := parseYAMLScalar(strings.TrimSpace(rest))
		switch key {
		case "id":
			fm.id = val
		case "chat_id":
			fm.chatID = val
		case "title":
			fm.title = val
		case "generator":
			fm.generator = val
		case "account":
			fm.account = val
		case "canonical_url":
			fm.canonicalURL = val
		case "created_at":
			fm.createdAt = val
		case "updated_at":
			fm.updatedAt = val
		case "branched_from":
			fm.branchedFrom = val
		case "date":
			fm.date = val
		case "tags":
			inTags = true
			if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
				inTags = false
				for _, item := range strings.Split(val[1:len(val)-1], ",") {
					if s := parseYAMLScalar(strings.TrimSpace(item)); s != "" {
						fm.tags = append(fm.tags, s)
					}
				}
			}
		}
	}
	return fm, end + 1
}

func parseYAMLScalar(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if u, err := strconv.Unquote(s); err == nil {
			return u
		}
		return s[1 : len(s)-1]
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	return s
}

func carveSessionID(fm carveFrontmatter, path string) string {
	if fm.chatID != "" {
		return fm.chatID
	}
	if fm.id != "" {
		if _, rest, ok := strings.Cut(fm.id, ":"); ok && rest != "" {
			return rest
		}
		return fm.id
	}
	return strings.TrimSuffix(filepath.Base(path), ".crv")
}

func carveProjectName(fm carveFrontmatter, harness, fallback string) string {
	if harness == "ai-mode" || harness == "gemini-web" {
		if fallback != "" && fallback != harness && fallback != "carve" {
			return fallback
		}
		return ""
	}
	// For generic DEJA_CARVE_ROOTS, prefer folder name; fall back to generator service.
	if fallback != "" && fallback != "carve" {
		return fallback
	}
	if fm.generator != "" {
		g := fm.generator
		if _, rest, ok := strings.Cut(g, ":"); ok {
			g = rest
		}
		if name, _, ok := strings.Cut(g, "@"); ok && name != "" {
			return name
		}
	}
	return "carve"
}

func carveParentID(branchedFrom string) string {
	s := strings.TrimSpace(branchedFrom)
	if s == "" {
		return ""
	}
	if head, _, ok := strings.Cut(s, "@"); ok {
		s = head
	}
	if _, rest, ok := strings.Cut(s, ":"); ok && rest != "" {
		s = rest
	}
	return strings.TrimSpace(s)
}

func parseCarveTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	// Explicit-offset ISO-8601 / RFC3339 first (preserves exact zone/UTC).
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	// Naive ISO-8601 timestamps (e.g. Python datetime.now().isoformat()) have
	// no offset and are written in local wall time; parsing them in time.Local
	// avoids shifting local stamps hours into the future on UTC+N machines.
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04",
		"2006-01-02",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t
		}
	}
	return parseTimeAny(s)
}

func parseCodeFenceOpener(line string) (byte, int, bool) {
	s := stripUpTo3Spaces(line)
	if len(s) < 3 || (s[0] != '`' && s[0] != '~') {
		return 0, 0, false
	}
	ch := s[0]
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Per CommonMark/Carve, backtick info string may not contain backticks.
	if ch == '`' && strings.IndexByte(s[n:], '`') >= 0 {
		return 0, 0, false
	}
	return ch, n, true
}

func isCodeFenceCloser(line string, ch byte, minLen int) bool {
	s := stripUpTo3Spaces(line)
	if len(s) < minLen || s[0] != ch {
		return false
	}
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	return n >= minLen && strings.TrimSpace(s[n:]) == ""
}

func stripUpTo3Spaces(s string) string {
	for i := 0; i < 3 && len(s) > 0 && s[0] == ' '; i++ {
		s = s[1:]
	}
	return s
}

func parseCarveCloser(line string) (int, bool) {
	s := strings.TrimSpace(line)
	if len(s) < 3 || s[0] != ':' {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != ':' {
			return 0, false
		}
	}
	return len(s), true
}

func parseCarveOpener(line string) (int, string, bool) {
	s := stripUpTo3Spaces(line)
	if len(s) < 5 || s[0] != ':' {
		return 0, "", false
	}
	n := 0
	for n < len(s) && s[n] == ':' {
		n++
	}
	if n < 3 || n >= len(s) || (s[n] != ' ' && s[n] != '\t') {
		return 0, "", false
	}
	rest := strings.TrimSpace(s[n:])
	if rest == "" {
		return 0, "", false
	}
	kind, _, _ := strings.Cut(rest, " ")
	kind, _, _ = strings.Cut(kind, "\t")
	if kind == "" {
		return 0, "", false
	}
	return n, kind, true
}

func findMatchingCarveFrame(stack []carveFrame, colons int) int {
	for i := len(stack) - 1; i >= 0; i-- {
		if stack[i].colons == colons {
			return i
		}
	}
	return -1
}

// extractCarveAttr extracts key="value" or key=value from a Carve attribute
// block `{...}`, properly respecting quoted values with backslash escapes.
func extractCarveAttr(block, wantKey string) string {
	if len(block) < 2 || block[0] != '{' || block[len(block)-1] != '}' {
		return ""
	}
	s := block[1 : len(block)-1]
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		// Read key token up to '=', space, or quote.
		start := i
		for i < len(s) && s[i] != '=' && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		key := s[start:i]
		if i >= len(s) || s[i] != '=' {
			continue
		}
		i++ // skip '='
		if i >= len(s) {
			break
		}
		var val string
		if s[i] == '"' {
			i++ // skip opening quote
			var b strings.Builder
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					b.WriteByte(s[i+1])
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				b.WriteByte(s[i])
				i++
			}
			val = b.String()
		} else {
			vStart := i
			for i < len(s) && s[i] != ' ' && s[i] != '\t' {
				i++
			}
			val = s[vStart:i]
		}
		if key == wantKey {
			return val
		}
	}
	return ""
}
