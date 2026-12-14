package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/proc"
	"github.com/vshulcz/deja-vu/internal/sources"
)

const (
	// terminalHoldScript runs the argv passed via positional parameters ("$@")
	// without interpolating any user/session string into sh -c. On exit 0 the
	// terminal closes cleanly; on non-zero exit it holds open until Enter so
	// diagnostic output is never lost.
	terminalHoldScript = `"$@"; rc=$?; if [ "$rc" -ne 0 ]; then printf '\n[deja: exited %d — press Enter to close] ' "$rc"; read -r _; fi; exit "$rc"`

	carveFrontmatterMaxBytes = 8192
	defaultDSHWebURL         = "http://127.0.0.1:3080"
	envDSHWebURL             = "DEJA_DSH_URL"
	gbDialTimeout            = 1500 * time.Millisecond
	gbHTTPTimeout            = 3 * time.Second
	herdrDialTimeout         = 150 * time.Millisecond
	herdrIOTimeout           = 150 * time.Millisecond
	herdrAgentStartIOTimeout = 20 * time.Second
	envDejaHerdrSock         = "DEJA_HERDR_SOCK"
	envHerdrSocket           = "HERDR_SOCKET_PATH"
)

var (
	safeContainerPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

	strippedDesktopEnvKeys = map[string]bool{
		"NO_PROXY":         true,
		"no_proxy":         true,
		"ALL_PROXY":        true,
		"all_proxy":        true,
		"HTTP_PROXY":       true,
		"HTTPS_PROXY":      true,
		"http_proxy":       true,
		"https_proxy":      true,
		"GOMAXPROCS":       true,
		"GOMEMLIMIT":       true,
		"GOGC":             true,
		"DEJA_SERVE_TOKEN": true,
		"DEJA_MCP_TOKEN":   true,
	}
)

// CarveMeta holds relevant frontmatter fields extracted from a .crv archive.
type CarveMeta struct {
	CanonicalURL  string
	URL           string
	Account       string
	ChatID        string
	CookieStoreID string
	Container     string
}

type gorgeLedgerEntry struct {
	Account       string `json:"account"`
	CookieStoreID string `json:"cookie_store_id"`
}

type gorgeLedgerCache struct {
	mu        sync.Mutex
	path      string
	modTime   time.Time
	size      int64
	stamp     string
	byChatID  map[string]string
	byAccount map[string]string
}

var (
	defaultGorgeLedger  gorgeLedgerCache
	defaultGorgeStateDB gorgeLedgerCache
)

// ParseCarveFrontmatter reads at most the first 8 KiB of a regular .crv file
// and extracts canonical_url/url, account, chat_id, and optional container keys
// from its leading YAML frontmatter block (---, ---yaml, or ---yml). Non-regular
// paths (FIFOs, symlinks, devices, directories) return immediately without opening.
func ParseCarveFrontmatter(path string) CarveMeta {
	path = strings.TrimSpace(path)
	if path == "" {
		return CarveMeta{}
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return CarveMeta{}
	}
	f, err := os.Open(path)
	if err != nil {
		return CarveMeta{}
	}
	defer func() { _ = f.Close() }()

	buf := make([]byte, carveFrontmatterMaxBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return CarveMeta{}
	}
	raw := strings.ReplaceAll(string(buf[:n]), "\r\n", "\n")
	lines := strings.Split(raw, "\n")
	if len(lines) < 2 {
		return CarveMeta{}
	}
	first := strings.TrimSpace(strings.TrimPrefix(lines[0], "\ufeff"))
	if first != "---" && first != "---yaml" && first != "---yml" {
		return CarveMeta{}
	}

	var meta CarveMeta
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" || trimmed == "..." {
			break
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// Only parse top-level keys (ignore indented nested mappings/lists).
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := unquoteYAMLValue(v)
		switch key {
		case "canonical_url":
			meta.CanonicalURL = val
		case "url":
			meta.URL = val
		case "account":
			meta.Account = val
		case "chat_id":
			meta.ChatID = val
		case "cookie_store_id":
			meta.CookieStoreID = val
		case "container":
			meta.Container = val
		}
	}
	return meta
}

func unquoteYAMLValue(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 {
		if s[0] == '"' && s[len(s)-1] == '"' {
			if uq, err := strconv.Unquote(s); err == nil {
				return strings.TrimSpace(uq)
			}
			return strings.TrimSpace(s[1 : len(s)-1])
		}
		if s[0] == '\'' && s[len(s)-1] == '\'' {
			return strings.TrimSpace(strings.ReplaceAll(s[1:len(s)-1], "''", "'"))
		}
	}
	return s
}

// IsSafeHTTPURL reports whether raw is a well-formed http/https URL without
// whitespace, C0/C1 control characters, or Unicode Bidi/zero-width overrides.
func IsSafeHTTPURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || unicode.IsSpace(r) {
			return false
		}
		if (r >= 0x200b && r <= 0x200f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) || r == 0xfeff {
			return false
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return strings.TrimSpace(u.Host) != ""
}

// NormalizeWebChatID strips known harness prefixes (gemini:, ai-mode:) from a
// web session ID.
func NormalizeWebChatID(harness, id string) string {
	id = strings.TrimSpace(id)
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "gemini-web":
		id = strings.TrimPrefix(id, "gemini:")
	case "ai-mode":
		id = strings.TrimPrefix(id, "ai-mode:")
	case "carve":
		id = strings.TrimPrefix(id, "gemini:")
		id = strings.TrimPrefix(id, "ai-mode:")
	}
	return strings.TrimSpace(id)
}

// ResolveWebSession resolves the canonical http(s) URL and optional Firefox
// cookieStoreId container for gemini-web, ai-mode, or carve sessions using the
// .crv frontmatter, canonical ID fallback, and lazy-cached Gorge ledger.
func ResolveWebSession(harness, id, path string) (webURL, container string) {
	h := strings.ToLower(strings.TrimSpace(harness))
	chatID := NormalizeWebChatID(h, id)

	meta := ParseCarveFrontmatter(path)
	if meta.ChatID != "" && chatID == "" {
		chatID = strings.TrimSpace(meta.ChatID)
	}

	candURL := strings.TrimSpace(meta.CanonicalURL)
	if candURL == "" {
		candURL = strings.TrimSpace(meta.URL)
	}
	if IsSafeHTTPURL(candURL) {
		webURL = candURL
	} else if h == "gemini-web" && chatID != "" && safeIDPattern.MatchString(chatID) {
		webURL = "https://gemini.google.com/app/" + chatID
	}

	candContainer := strings.TrimSpace(meta.CookieStoreID)
	if candContainer == "" {
		candContainer = strings.TrimSpace(meta.Container)
	}
	if candContainer != "" && safeContainerPattern.MatchString(candContainer) {
		container = candContainer
	} else {
		container = lookupGorgeContainer(chatID, meta.Account)
	}
	return webURL, container
}

func gorgeStateDBPath() string {
	if p := strings.TrimSpace(os.Getenv("DEJA_GORGE_STATE_DB")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "gorge", "state.sqlite")
}

func gorgeLedgerPath() string {
	if p := strings.TrimSpace(os.Getenv("DEJA_GORGE_LEDGER")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "gorge", "ledger", "gemini.google.com.json")
}

func lookupGorgeContainer(chatID, account string) string {
	explicitDB := strings.TrimSpace(os.Getenv("DEJA_GORGE_STATE_DB")) != ""
	explicitJSON := strings.TrimSpace(os.Getenv("DEJA_GORGE_LEDGER")) != ""
	dbPath := gorgeStateDBPath()
	jsonPath := gorgeLedgerPath()

	if explicitJSON && !explicitDB {
		if cid := defaultGorgeLedger.lookupJSON(jsonPath, chatID, account); cid != "" {
			return cid
		}
		return defaultGorgeStateDB.lookupSQLite(dbPath, chatID, account)
	}
	if cid := defaultGorgeStateDB.lookupSQLite(dbPath, chatID, account); cid != "" {
		return cid
	}
	return defaultGorgeLedger.lookupJSON(jsonPath, chatID, account)
}

func (c *gorgeLedgerCache) resolveCached(chatID, account string) string {
	if chatID != "" {
		if cid := c.byChatID[chatID]; cid != "" {
			return cid
		}
	}
	if acc := strings.ToLower(strings.TrimSpace(account)); acc != "" {
		if cid := c.byAccount[acc]; cid != "" {
			return cid
		}
	}
	return ""
}

func (c *gorgeLedgerCache) lookupSQLite(path, chatID, account string) string {
	stamp, ok := sources.GorgeStateStamp(path)
	if !ok {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.path != path || c.stamp != stamp {
		rows, err := sources.ReadGorgeStateEntities(path)
		if err != nil {
			return ""
		}
		byChat := make(map[string]string, len(rows))
		byAcc := make(map[string]string, 8)
		chatAcc := make(map[string]string, len(rows))
		for _, row := range rows {
			id := strings.TrimSpace(row.EntityID)
			acc := strings.ToLower(strings.TrimSpace(row.Account))
			if id != "" && acc != "" {
				if _, exists := chatAcc[id]; !exists {
					chatAcc[id] = acc
				}
			}
			cid := strings.TrimSpace(row.CookieStoreID)
			if cid == "" || !safeContainerPattern.MatchString(cid) {
				continue
			}
			if id != "" {
				if _, exists := byChat[id]; !exists {
					byChat[id] = cid
				}
			}
			if acc != "" {
				if _, exists := byAcc[acc]; !exists {
					byAcc[acc] = cid
				}
			}
		}
		for id, acc := range chatAcc {
			if byChat[id] == "" {
				if cid := byAcc[acc]; cid != "" {
					byChat[id] = cid
				}
			}
		}
		c.path = path
		c.stamp = stamp
		c.byChatID = byChat
		c.byAccount = byAcc
	}
	return c.resolveCached(chatID, account)
}

func (c *gorgeLedgerCache) lookupJSON(path, chatID, account string) string {
	if path == "" {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.path != path || !c.modTime.Equal(fi.ModTime()) || c.size != fi.Size() {
		raw, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		var entries map[string]gorgeLedgerEntry
		if err := json.Unmarshal(raw, &entries); err != nil {
			return ""
		}
		byChat := make(map[string]string, len(entries))
		byAcc := make(map[string]string, 8)
		for k, v := range entries {
			cid := strings.TrimSpace(v.CookieStoreID)
			if cid == "" || !safeContainerPattern.MatchString(cid) {
				continue
			}
			if k != "" {
				byChat[k] = cid
			}
			if acc := strings.ToLower(strings.TrimSpace(v.Account)); acc != "" {
				if _, exists := byAcc[acc]; !exists {
					byAcc[acc] = cid
				}
			}
		}
		c.path = path
		c.modTime = fi.ModTime()
		c.size = fi.Size()
		c.byChatID = byChat
		c.byAccount = byAcc
	}
	return c.resolveCached(chatID, account)
}

// BrowserResumeCommand formats a safe, pasteable single-line command that opens
// webURL in the platform's browser without triggering Windows cmd.exe %VAR%
// checks on POSIX shells (so percent-encoded AI Mode URLs work cleanly).
func BrowserResumeCommand(goos, webURL string) string {
	if !IsSafeHTTPURL(webURL) {
		return ""
	}
	switch goos {
	case "darwin":
		return "open " + posixSingleQuote(webURL)
	case "windows":
		return `rundll32 url.dll,FileProtocolHandler "` + strings.ReplaceAll(webURL, `"`, `%22`) + `"`
	default:
		return "xdg-open " + posixSingleQuote(webURL)
	}
}

func posixSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// BuildTermURI encodes a shell command line into an evgvs/terminal-url-handler
// compatible term:// URI. All non-RFC3986-unreserved bytes (including '+') are
// percent-encoded so Python's urllib.parse.unquote_plus never mangles '+' into
// spaces.
func BuildTermURI(cmdline string) string {
	cmdline = strings.TrimSpace(cmdline)
	if cmdline == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len("term://") + len(cmdline)*2)
	b.WriteString("term://")
	const hexDigits = "0123456789ABCDEF"
	for i := range len(cmdline) {
		c := cmdline[i]
		isUnreserved := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~'
		if isUnreserved {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		}
	}
	return b.String()
}

// IsWebHarness reports whether harness is a web/Carve session type that opens
// directly in a browser tab rather than a terminal emulator.
func IsWebHarness(harness string) bool {
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "gemini-web", "ai-mode", "carve":
		return true
	default:
		return false
	}
}

// NormalizeDSHSessionID strips the optional "session-" directory prefix used by
// DeepSeek Harness on disk and verifies the result matches safeIDPattern.
func NormalizeDSHSessionID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || !safeIDPattern.MatchString(id) {
		return ""
	}
	dsID := strings.TrimPrefix(id, "session-")
	if dsID == "" || !safeIDPattern.MatchString(dsID) {
		return ""
	}
	return dsID
}

func isDisabledOpenSetting(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "none", "0", "false":
		return true
	default:
		return false
	}
}

// ResolveDSHWebURL builds the deterministic DSH Web deep-link URL
// (http://127.0.0.1:3080/?session=<id> by default, overridable via DEJA_DSH_URL)
// consumed by the dsh-deeplink browser plugin.
func ResolveDSHWebURL(id string) string {
	dsID := NormalizeDSHSessionID(id)
	if dsID == "" {
		return ""
	}
	base := defaultDSHWebURL
	if raw, ok := os.LookupEnv(envDSHWebURL); ok {
		if isDisabledOpenSetting(raw) {
			return ""
		}
		if trimmed := strings.TrimRight(strings.TrimSpace(raw), "/"); trimmed != "" {
			base = trimmed
		}
	}
	if !IsSafeHTTPURL(base) {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return ""
	}
	if u.Path == "" {
		u.Path = "/"
	}
	q := u.Query()
	q.Set("session", dsID)
	u.RawQuery = q.Encode()
	u.Fragment = ""
	out := u.String()
	if !IsSafeHTTPURL(out) {
		return ""
	}
	return out
}

// DefaultOpenResolver builds OpenInfo using built-in per-harness rules when
// Config.Open is not supplied by the CLI layer.
func DefaultOpenResolver(harness, id, path string) OpenInfo {
	h := strings.ToLower(strings.TrimSpace(harness))
	id = strings.TrimSpace(id)
	path = strings.TrimSpace(path)

	if IsWebHarness(h) {
		webURL, container := ResolveWebSession(h, id, path)
		if webURL == "" {
			return OpenInfo{ErrReason: fmt.Sprintf("%s session has no resolvable web URL", h)}
		}
		return OpenInfo{
			OpenKind:  "browser",
			OpenLabel: "Firefox · " + h,
			ResumeCmd: BrowserResumeCommand(runtime.GOOS, webURL),
			WebURL:    webURL,
			Container: container,
		}
	}

	if id == "" || !safeIDPattern.MatchString(id) {
		return OpenInfo{ErrReason: "session id contains unsupported characters"}
	}

	if h == "deepseek" {
		webURL := ResolveDSHWebURL(id)
		if webURL == "" {
			return OpenInfo{ErrReason: "deepseek session has no resolvable DSH web URL"}
		}
		return OpenInfo{
			OpenKind:  "browser",
			OpenLabel: "Firefox · dsh",
			ResumeCmd: BrowserResumeCommand(runtime.GOOS, webURL),
			WebURL:    webURL,
		}
	}

	var argv []string
	var shortBin string
	var webURL string
	var workDir string
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		workDir = path
	}

	switch h {
	case "antigravity":
		convID := NormalizeAntigravityID(id)
		shortBin = "agy"
		argv = []string{"agy", "--conversation", convID}
		webURL = "https://127.0.0.1:41997/?cascadeId=" + convID
	case "claude":
		shortBin = "claude"
		argv = []string{"claude", "--resume", id}
	case "codex":
		shortBin = "codex"
		argv = []string{"codex", "resume", id}
	case "opencode":
		shortBin = "opencode"
		argv = []string{"opencode", "-s", id}
	case "gemini":
		shortBin = "gemini"
		argv = []string{"gemini", "--resume", id}
	case "cursor":
		shortBin = "cursor-agent"
		argv = []string{"cursor-agent", "--resume", id}
	case "qwen":
		shortBin = "qwen"
		argv = []string{"qwen", "-r", id}
	case "gigacode":
		shortBin = "gigacode"
		argv = []string{"gigacode", "-r", id}
	case "kimi":
		shortBin = "kimi"
		argv = []string{"kimi", "--session", id}
	case "crush":
		shortBin = "crush"
		argv = []string{"crush", "--session", id}
	case "hermes":
		shortBin = "hermes"
		argv = []string{"hermes", "--resume", id}
	default:
		return OpenInfo{ErrReason: fmt.Sprintf("harness %q does not support native open", harness)}
	}

	cmdLine := strings.Join(argv, " ")
	termCmd := cmdLine
	if workDir != "" {
		termCmd = "cd " + posixSingleQuote(workDir) + " && " + cmdLine
	}
	return OpenInfo{
		OpenKind:  "terminal",
		OpenLabel: "st · " + shortBin,
		ResumeCmd: cmdLine,
		WebURL:    webURL,
		TermURI:   BuildTermURI(termCmd),
		WorkDir:   workDir,
		Argv:      argv,
	}
}

// ResolveSessionWorkDir resolves an existing local project directory for a
// session from its path, encoded harness project folder, JSONL cwd metadata,
// or project label (`~/<proj>`, `~/Projects/<proj>`).
func ResolveSessionWorkDir(path, project string) string {
	path = strings.TrimSpace(path)
	if path != "" && filepath.IsAbs(path) {
		if fi, err := os.Stat(path); err == nil && fi.IsDir() {
			return path
		}
		if base := sources.ClaudeProjectDirBase(path); base != "" {
			if resolved := sources.ResolveEncodedPath(base); resolved != "" {
				if fi, err := os.Stat(resolved); err == nil && fi.IsDir() {
					return resolved
				}
			}
		}
		if cwd := peekJSONLWorkDir(path); cwd != "" {
			return cwd
		}
	}

	proj := strings.TrimSpace(project)
	if proj == "" || strings.EqualFold(proj, "history") || model.IsImportedProject(strings.ToLower(proj)) {
		return ""
	}
	if filepath.IsAbs(proj) {
		if fi, err := os.Stat(proj); err == nil && fi.IsDir() {
			return proj
		}
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	rel := filepath.FromSlash(proj)
	for _, cand := range []string{
		filepath.Join(home, rel),
		filepath.Join(home, "Projects", rel),
	} {
		if fi, statErr := os.Stat(cand); statErr == nil && fi.IsDir() {
			return cand
		}
	}
	return ""
}

func peekJSONLWorkDir(path string) string {
	low := strings.ToLower(path)
	if !strings.HasSuffix(low, ".jsonl") {
		return ""
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	const maxPeekBytes = 128 * 1024
	sc := bufio.NewScanner(io.LimitReader(f, maxPeekBytes))
	sc.Buffer(make([]byte, 8*1024), maxPeekBytes)
	scanned := 0
	for sc.Scan() && scanned < 16 {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		scanned++
		if !strings.Contains(line, `"cwd"`) {
			continue
		}
		var rec struct {
			CWD     string `json:"cwd"`
			Payload struct {
				CWD string `json:"cwd"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		cand := strings.TrimSpace(rec.CWD)
		if cand == "" {
			cand = strings.TrimSpace(rec.Payload.CWD)
		}
		if filepath.IsAbs(cand) {
			if dirInfo, statErr := os.Stat(cand); statErr == nil && dirInfo.IsDir() {
				return filepath.Clean(cand)
			}
		}
	}
	return ""
}

func (e *Engine) resolveOpenInfo(ent *catalogEntry) OpenInfo {
	if ent == nil {
		return OpenInfo{ErrReason: "session not found"}
	}
	if ent.meta.IsImported() {
		return OpenInfo{ErrReason: "imported session cannot be opened locally"}
	}
	var info OpenInfo
	if e.cfg.Open != nil {
		info = e.cfg.Open(ent.meta.Harness, ent.meta.ID, ent.meta.Path)
	} else {
		info = DefaultOpenResolver(ent.meta.Harness, ent.meta.ID, ent.meta.Path)
	}
	if info.OpenKind == "terminal" && info.WorkDir == "" {
		if wd := ResolveSessionWorkDir(ent.meta.Path, ent.meta.Project); wd != "" {
			info.WorkDir = wd
			if info.ResumeCmd != "" && !strings.HasPrefix(info.ResumeCmd, "cd ") {
				info.TermURI = BuildTermURI("cd " + posixSingleQuote(wd) + " && " + info.ResumeCmd)
			}
		}
	}
	return info
}

// Open validates an ID-only open request against the policy-filtered warm
// catalog and dispatches it to the configured Launcher. Returns an HTTP status
// code alongside any error so http.go can emit exact 400/404/422/502 errors.
func (e *Engine) Open(ctx context.Context, req OpenRequest) (OpenResponse, int, error) {
	id := strings.TrimSpace(req.ID)
	harness := strings.TrimSpace(req.Harness)
	target := strings.ToLower(strings.TrimSpace(req.Target))

	if target == "" {
		target = "auto"
	}
	if target == "bucket" || target == "bucket-lf" {
		return e.openBucket(ctx, e.snapshot(), req, target)
	}
	if target == "transmute" {
		return e.openTransmute(ctx, e.snapshot(), req)
	}
	if id == "" || !safeIDPattern.MatchString(id) {
		return OpenResponse{}, http.StatusBadRequest, errors.New("invalid session id")
	}
	if harness != "" && !safeIDPattern.MatchString(harness) {
		return OpenResponse{}, http.StatusBadRequest, errors.New("invalid harness")
	}
	switch target {
	case "auto", "terminal", "browser", "agy-web":
	default:
		return OpenResponse{}, http.StatusBadRequest, errors.New("invalid target")
	}

	snap := e.snapshot()
	gate := newSearchLivePolicyGate()
	ent := findCatalogEntry(snap, harness, id)
	if ent == nil || gate.blocked(ent) {
		return OpenResponse{}, http.StatusNotFound, errors.New("session not found")
	}
	if ent.meta.IsImported() {
		return OpenResponse{}, http.StatusUnprocessableEntity, errors.New("session was synced from another machine and cannot be opened locally")
	}

	info := e.resolveOpenInfo(ent)
	spec := LaunchSpec{
		Harness:   ent.meta.Harness,
		ID:        ent.meta.ID,
		ShortID:   ent.shortID,
		WorkDir:   info.WorkDir,
		Argv:      info.Argv,
		WebURL:    info.WebURL,
		Container: info.Container,
	}

	switch target {
	case "agy-web":
		if !strings.EqualFold(ent.meta.Harness, "antigravity") || !IsSafeHTTPURL(info.WebURL) {
			return OpenResponse{}, http.StatusUnprocessableEntity, errors.New("agy-web target is only available for antigravity sessions")
		}
		spec.Target = "agy-web"
	case "browser":
		if !IsSafeHTTPURL(info.WebURL) {
			reason := info.ErrReason
			if reason == "" {
				reason = "session has no web URL to open"
			}
			return OpenResponse{}, http.StatusUnprocessableEntity, errors.New(reason)
		}
		spec.Target = "browser"
	case "terminal":
		if len(info.Argv) == 0 {
			reason := info.ErrReason
			if reason == "" {
				reason = "session cannot be reopened in a terminal"
			}
			return OpenResponse{}, http.StatusUnprocessableEntity, errors.New(reason)
		}
		spec.Target = "terminal"
	default: // "auto"
		switch {
		case info.OpenKind == "terminal" && len(info.Argv) > 0:
			spec.Target = "terminal"
		case info.OpenKind == "browser" && IsSafeHTTPURL(info.WebURL):
			spec.Target = "browser"
		case len(info.Argv) > 0:
			spec.Target = "terminal"
		case IsSafeHTTPURL(info.WebURL):
			spec.Target = "browser"
		default:
			reason := info.ErrReason
			if reason == "" {
				reason = "session cannot be opened natively"
			}
			return OpenResponse{}, http.StatusUnprocessableEntity, errors.New(reason)
		}
	}

	if spec.Target == "terminal" {
		bin := filepath.Base(spec.Argv[0])
		if bin == "wrapthrone" && len(spec.Argv) > 1 {
			bin = filepath.Base(spec.Argv[1])
		}
		spec.Title = fmt.Sprintf("deja: %s %s", bin, digest.Short(ent.meta.ID))
	}

	launcher := e.cfg.Launcher
	if launcher == nil {
		launcher = NewDesktopLauncher()
	}
	resp, err := launcher.Launch(ctx, spec)
	if err != nil {
		return OpenResponse{}, http.StatusBadGateway, fmt.Errorf("launch failed: %w", err)
	}
	resp.OK = true
	if resp.Target == "" {
		resp.Target = spec.Target
	}
	resp.Harness = ent.meta.Harness
	resp.ID = ent.meta.ID
	resp.ShortID = ent.shortID
	if resp.WebURL == "" && (spec.Target == "browser" || spec.Target == "agy-web") {
		resp.WebURL = spec.WebURL
	}
	if resp.Container == "" && spec.Container != "" {
		resp.Container = spec.Container
	}
	return resp, http.StatusOK, nil
}

// DesktopLauncher spawns local terminals (st + wrapthrone) and routes browser
// sessions through the Gorge/gb UDS daemon with OS opener fallback.
type DesktopLauncher struct {
	lookPath    func(bin string, env []string) (string, error)
	startCmd    func(cmd *exec.Cmd) (int, error)
	environ     func() []string
	homeDir     func() string
	gbSocket    func() string
	herdrSocket func() string
	copyBucket  func(goos, uriList, pointerPath string, env []string) bool
	runT3       func(ctx context.Context, bin string, args []string, stdin string, env []string) ([]byte, []byte, error)
	goos        string
}

// NewDesktopLauncher constructs the production local desktop launcher.
func NewDesktopLauncher() *DesktopLauncher {
	return &DesktopLauncher{
		lookPath: lookPathInEnv,
		startCmd: proc.StartDetachedPID,
		environ:  os.Environ,
		homeDir: func() string {
			h, _ := os.UserHomeDir()
			return h
		},
		gbSocket:    defaultGBSocketPath,
		herdrSocket: defaultHerdrSocketPath,
		copyBucket:  defaultCopyBucketClipboard,
		goos:        runtime.GOOS,
	}
}

// SanitizeDesktopEnv strips server-only proxy/runtime/auth variables (notably
// deja-serve.service's NO_PROXY=*) and prepends $HOME/.local/bin to PATH when
// that directory exists so ~/.local/bin/agy wins over stale /usr/bin/agy.
func SanitizeDesktopEnv(env []string) []string {
	home := envValue(env, "HOME")
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	localBin := ""
	if home != "" {
		cand := filepath.Join(home, ".local", "bin")
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			localBin = cand
		}
	}

	out := make([]string, 0, len(env)+1)
	sawPath := false
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strippedDesktopEnvKeys[k] {
			continue
		}
		if k == "PATH" {
			sawPath = true
			out = append(out, "PATH="+prependPathDir(v, localBin))
			continue
		}
		out = append(out, kv)
	}
	if !sawPath && localBin != "" {
		out = append(out, "PATH="+localBin)
	}
	return out
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v
		}
	}
	return ""
}

func prependPathDir(pathVal, dir string) string {
	if dir == "" {
		return pathVal
	}
	sep := string(os.PathListSeparator)
	parts := strings.Split(pathVal, sep)
	cleaned := make([]string, 0, len(parts)+1)
	cleaned = append(cleaned, dir)
	for _, p := range parts {
		if p == "" || p == dir {
			continue
		}
		cleaned = append(cleaned, p)
	}
	return strings.Join(cleaned, sep)
}

func lookPathInEnv(bin string, env []string) (string, error) {
	if strings.ContainsAny(bin, `/\`) {
		if isExecutableFile(bin) {
			return bin, nil
		}
		return "", fmt.Errorf("%s not executable", bin)
	}
	pathVal := envValue(env, "PATH")
	for dir := range strings.SplitSeq(pathVal, string(os.PathListSeparator)) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, bin)
		if isExecutableFile(cand) {
			return cand, nil
		}
	}
	return proc.LookPath(bin)
}

func isExecutableFile(p string) bool {
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return fi.Mode()&0o111 != 0
}

// Launch executes spec either in a detached st terminal or in Firefox via the
// Gorge UDS daemon (with OS browser opener fallback).
func (l *DesktopLauncher) Launch(ctx context.Context, spec LaunchSpec) (OpenResponse, error) {
	switch spec.Target {
	case "terminal":
		if l.herdrSocket != nil {
			if sock := l.herdrSocket(); sock != "" {
				if resp, ok := l.focusViaHerdr(ctx, sock, spec); ok {
					return resp, nil
				}
			}
		}
		return l.launchTerminal(spec)
	case "transmute":
		launcherMode := strings.ToLower(strings.TrimSpace(spec.Launcher))
		if launcherMode == "t3" {
			return l.launchT3(ctx, spec)
		}
		if launcherMode != "terminal" && spec.AgentKind != "" && l.herdrSocket != nil {
			if sock := l.herdrSocket(); sock != "" {
				resp, err := l.spawnViaHerdr(ctx, sock, spec)
				if err == nil {
					return resp, nil
				}
				if launcherMode == "herdr" {
					return OpenResponse{}, err
				}
			} else if launcherMode == "herdr" {
				return OpenResponse{}, errors.New("herdr socket unavailable")
			}
		} else if launcherMode == "herdr" {
			if spec.AgentKind == "" {
				return OpenResponse{}, errors.New("herdr agent.start does not support requested target")
			}
			return OpenResponse{}, errors.New("herdr socket unavailable")
		}
		return l.launchTerminal(spec)
	case "bucket-lf":
		return l.launchTerminal(spec)
	case "browser", "agy-web":
		return l.launchBrowser(ctx, spec)
	case "bucket":
		return l.launchBucket(spec)
	default:
		return OpenResponse{}, fmt.Errorf("unsupported launch target %q", spec.Target)
	}
}

func (l *DesktopLauncher) launchTerminal(spec LaunchSpec) (OpenResponse, error) {
	if len(spec.Argv) == 0 || strings.TrimSpace(spec.Argv[0]) == "" {
		return OpenResponse{}, errors.New("empty terminal command")
	}
	cleanEnv := SanitizeDesktopEnv(l.environ())
	home := strings.TrimSpace(l.homeDir())

	argv := make([]string, len(spec.Argv))
	copy(argv, spec.Argv)

	// Prefer $HOME/.local/bin/agy wrapper over stale /usr/bin/agy.
	if argv[0] == "agy" && home != "" {
		localAgy := filepath.Join(home, ".local", "bin", "agy")
		if isExecutableFile(localAgy) {
			argv[0] = localAgy
		}
	}

	// Prepend wrapthrone unless already wrapped or opening local file manager lf.
	if filepath.Base(argv[0]) != "wrapthrone" && spec.Target != "bucket-lf" {
		if wt, err := l.lookPath("wrapthrone", cleanEnv); err == nil && wt != "" {
			argv = append([]string{wt}, argv...)
		} else if home != "" {
			cand := filepath.Join(home, ".local", "bin", "wrapthrone")
			if isExecutableFile(cand) {
				argv = append([]string{cand}, argv...)
			}
		}
	}

	stBin, err := l.lookPath("st", cleanEnv)
	if err != nil || stBin == "" {
		if isExecutableFile("/usr/local/bin/st") {
			stBin = "/usr/local/bin/st"
		} else {
			return OpenResponse{}, errors.New("terminal emulator 'st' not found on PATH")
		}
	}

	title := sanitizeTerminalTitle(spec.Title, spec.Harness, spec.ShortID)
	args := make([]string, 0, 7+len(argv))
	args = append(args, "-t", title, "-e", "sh", "-c", terminalHoldScript, "_")
	args = append(args, argv...)

	cmd := proc.Command(stBin, args...)
	cmd.Env = cleanEnv
	if dir := resolveLaunchDir(spec.WorkDir, home); dir != "" {
		cmd.Dir = dir
	}

	if _, err := l.startCmd(cmd); err != nil {
		return OpenResponse{}, err
	}
	action := "spawned"
	outTarget := "terminal"
	label := "opened in st"
	switch spec.Target {
	case "transmute":
		action = "transmuted"
		outTarget = "transmute"
		binName := "agy"
		if len(spec.Argv) > 0 && spec.Argv[0] != "" {
			binName = filepath.Base(spec.Argv[0])
		}
		label = "continued in " + binName
	case "bucket-lf":
		outTarget = "bucket-lf"
		label = "opened bucket in lf"
	}
	return OpenResponse{
		OK:          true,
		Action:      action,
		Target:      outTarget,
		Label:       label,
		Harness:     spec.Harness,
		ID:          spec.ID,
		ShortID:     spec.ShortID,
		SpinePath:   spec.SpinePath,
		PointerPath: spec.PointerPath,
		URI:         spec.URI,
	}, nil
}

func sanitizeTerminalTitle(title, harness, shortID string) string {
	s := safeLine(title)
	if s == "" {
		s = safeLine(fmt.Sprintf("deja: %s %s", harness, shortID))
	}
	return clipRunes(s, 80)
}

func resolveLaunchDir(workDir, home string) string {
	if workDir != "" && filepath.IsAbs(workDir) {
		if fi, err := os.Stat(workDir); err == nil && fi.IsDir() {
			return workDir
		}
	}
	if home != "" {
		if fi, err := os.Stat(home); err == nil && fi.IsDir() {
			return home
		}
	}
	return ""
}

func (l *DesktopLauncher) launchBrowser(ctx context.Context, spec LaunchSpec) (OpenResponse, error) {
	if !IsSafeHTTPURL(spec.WebURL) {
		return OpenResponse{}, errors.New("invalid web URL")
	}
	if sock := l.gbSocket(); sock != "" {
		if resp, ok := l.launchViaGB(ctx, sock, spec); ok {
			return resp, nil
		}
	}

	var name string
	var args []string
	switch l.goos {
	case "darwin":
		name, args = "open", []string{spec.WebURL}
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", spec.WebURL}
	default:
		name, args = "xdg-open", []string{spec.WebURL}
	}
	cmd := proc.Command(name, args...)
	cmd.Env = SanitizeDesktopEnv(l.environ())
	if _, err := l.startCmd(cmd); err != nil {
		return OpenResponse{}, err
	}
	return OpenResponse{
		OK:        true,
		Action:    "opened",
		Target:    spec.Target,
		Label:     "opened in browser",
		Harness:   spec.Harness,
		ID:        spec.ID,
		ShortID:   spec.ShortID,
		WebURL:    spec.WebURL,
		Container: spec.Container,
	}, nil
}

func defaultGBSocketPath() string {
	candidates := make([]string, 0, 4)
	if env := strings.TrimSpace(os.Getenv("GB_SOCKET_PATH")); env != "" {
		candidates = append(candidates, env)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		candidates = append(candidates, filepath.Join(xdg, "gorge.sock"))
	}
	if uid := os.Getuid(); uid >= 0 {
		candidates = append(candidates, fmt.Sprintf("/run/user/%d/gorge.sock", uid))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "state", "gorge", "gb.sock"))
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

type gbTab struct {
	ID            int    `json:"id"`
	URL           string `json:"url"`
	WindowID      int    `json:"windowId"`
	CookieStoreID string `json:"cookieStoreId"`
	Active        bool   `json:"active"`
}

type gbTabsEnvelope struct {
	OK   *bool   `json:"ok"`
	Tabs []gbTab `json:"tabs"`
	Data struct {
		Tabs []gbTab `json:"tabs"`
	} `json:"data"`
}

type gbNavigateEnvelope struct {
	OK    *bool `json:"ok"`
	TabID int   `json:"tab_id"`
	Data  struct {
		TabID int `json:"tab_id"`
	} `json:"data"`
}

type gbSwitchEnvelope struct {
	OK *bool `json:"ok"`
}

func gbEnvelopeOK(okPtr *bool) bool {
	return okPtr == nil || *okPtr
}

func (l *DesktopLauncher) launchViaGB(ctx context.Context, sockPath string, spec LaunchSpec) (OpenResponse, bool) {
	parsedTarget, err := url.Parse(spec.WebURL)
	if err != nil {
		return OpenResponse{}, false
	}

	client := &http.Client{
		Timeout: gbHTTPTimeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				d.Timeout = gbDialTimeout
				return d.DialContext(dctx, "unix", sockPath)
			},
			DisableKeepAlives: true,
		},
	}

	// 1. Check open tabs across all Firefox windows. Omit "domain" on loopback
	// targets so 127.0.0.1 and localhost tabs both arrive for port+ID matching.
	tabsPayload := map[string]any{
		"allWindows": true,
	}
	if host := strings.TrimSpace(parsedTarget.Hostname()); host != "" && !isLoopbackHostname(strings.ToLower(host)) {
		tabsPayload["domain"] = host
	}
	if rawTabs, err := gbPostJSON(ctx, client, "http://localhost/tabs", tabsPayload); err == nil {
		var env gbTabsEnvelope
		if json.Unmarshal(rawTabs, &env) == nil && gbEnvelopeOK(env.OK) {
			tabs := env.Tabs
			if len(tabs) == 0 {
				tabs = env.Data.Tabs
			}
			if matched, found := matchOpenBrowserTab(tabs, spec, parsedTarget); found {
				if rawSw, swErr := gbPostJSON(ctx, client, "http://localhost/switch", map[string]any{
					"tab_id": matched.ID,
					"focus":  true,
				}); swErr == nil {
					var swEnv gbSwitchEnvelope
					if json.Unmarshal(rawSw, &swEnv) == nil && gbEnvelopeOK(swEnv.OK) {
						cid := matched.CookieStoreID
						if cid == "" {
							cid = spec.Container
						}
						return OpenResponse{
							OK:        true,
							Action:    "focused",
							Target:    spec.Target,
							Label:     "focused Firefox tab",
							Harness:   spec.Harness,
							ID:        spec.ID,
							ShortID:   spec.ShortID,
							WebURL:    spec.WebURL,
							Container: cid,
						}, true
					}
				}
			}
		}
	}

	// 2. Open new tab in the matching container and immediately activate+focus it.
	navPayload := map[string]any{
		"url":     spec.WebURL,
		"new_tab": true,
	}
	if spec.Container != "" && safeContainerPattern.MatchString(spec.Container) {
		navPayload["cookie_store_id"] = spec.Container
	}
	rawNav, err := gbPostJSON(ctx, client, "http://localhost/navigate", navPayload)
	if err != nil {
		return OpenResponse{}, false
	}
	var navEnv gbNavigateEnvelope
	if json.Unmarshal(rawNav, &navEnv) != nil || !gbEnvelopeOK(navEnv.OK) {
		return OpenResponse{}, false
	}
	newID := navEnv.Data.TabID
	if newID == 0 {
		newID = navEnv.TabID
	}
	if newID > 0 {
		_, _ = gbPostJSON(ctx, client, "http://localhost/switch", map[string]any{
			"tab_id": newID,
			"focus":  true,
		})
	}
	return OpenResponse{
		OK:        true,
		Action:    "opened",
		Target:    spec.Target,
		Label:     "opened in Firefox",
		Harness:   spec.Harness,
		ID:        spec.ID,
		ShortID:   spec.ShortID,
		WebURL:    spec.WebURL,
		Container: spec.Container,
	}, true
}

func gbPostJSON(ctx context.Context, client *http.Client, endpoint string, payload any) ([]byte, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gb %s status %d", endpoint, resp.StatusCode)
	}
	return body, nil
}

func matchOpenBrowserTab(tabs []gbTab, spec LaunchSpec, targetURL *url.URL) (gbTab, bool) {
	chatID := NormalizeWebChatID(spec.Harness, spec.ID)
	targetQuery := targetURL.Query()
	targetMSTK := targetQuery.Get("mstk")
	targetMTID := targetQuery.Get("mtid")
	targetNoFrag := stripURLFragment(spec.WebURL)

	var fallback *gbTab
	for i := range tabs {
		tab := tabs[i]
		if tab.ID <= 0 || tab.URL == "" {
			continue
		}
		u, err := url.Parse(tab.URL)
		if err != nil {
			continue
		}

		matched := false
		switch {
		case spec.Target == "agy-web":
			convID := NormalizeAntigravityID(spec.ID)
			host := strings.ToLower(u.Hostname())
			if convID != "" && (host == "127.0.0.1" || host == "localhost") && u.Port() == "41997" && u.Query().Get("cascadeId") == convID {
				matched = true
			}
		case strings.EqualFold(spec.Harness, "deepseek"):
			dsID := NormalizeDSHSessionID(spec.ID)
			if dsID != "" && sameOriginOrLoopbackPort(u, targetURL) {
				if tabSession := NormalizeDSHSessionID(u.Query().Get("session")); tabSession != "" && tabSession == dsID {
					matched = true
				} else if fragID := extractDSHFragmentSessionID(u.Fragment); fragID != "" && fragID == dsID {
					matched = true
				}
			}
		case strings.EqualFold(spec.Harness, "gemini-web"):
			if strings.HasSuffix(strings.ToLower(u.Hostname()), "gemini.google.com") && chatID != "" {
				p := strings.TrimSuffix(u.Path, "/")
				if strings.HasSuffix(p, "/app/"+chatID) || strings.HasSuffix(p, "/app/c_"+chatID) {
					matched = true
				}
			}
		case strings.EqualFold(spec.Harness, "ai-mode"):
			if strings.Contains(strings.ToLower(u.Hostname()), "google.") {
				q := u.Query()
				if (targetMSTK != "" && q.Get("mstk") == targetMSTK) ||
					(targetMTID != "" && q.Get("mtid") == targetMTID) ||
					stripURLFragment(tab.URL) == targetNoFrag {
					matched = true
				}
			}
		default:
			if stripURLFragment(tab.URL) == targetNoFrag {
				matched = true
			}
		}

		if !matched {
			continue
		}
		if spec.Container == "" || tab.CookieStoreID == spec.Container {
			return tab, true
		}
		if fallback == nil {
			tCopy := tab
			fallback = &tCopy
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return gbTab{}, false
}

func stripURLFragment(raw string) string {
	before, _, _ := strings.Cut(raw, "#")
	return before
}

func sameOriginOrLoopbackPort(a, b *url.URL) bool {
	if a == nil || b == nil || !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if urlEffectivePort(a) != urlEffectivePort(b) {
		return false
	}
	ha := strings.ToLower(a.Hostname())
	hb := strings.ToLower(b.Hostname())
	return ha == hb || (isLoopbackHostname(ha) && isLoopbackHostname(hb))
}

func urlEffectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func isLoopbackHostname(h string) bool {
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func extractDSHFragmentSessionID(frag string) string {
	frag = strings.TrimSpace(frag)
	if frag == "" {
		return ""
	}
	for _, prefix := range []string{"conversation://", "session="} {
		if _, rest, ok := strings.Cut(frag, prefix); ok {
			cand := rest
			if i := strings.IndexAny(cand, "#&?"); i >= 0 {
				cand = cand[:i]
			}
			return NormalizeDSHSessionID(cand)
		}
	}
	return ""
}

func defaultHerdrSocketPath() string {
	for _, key := range []string{envDejaHerdrSock, envHerdrSocket} {
		if raw, ok := os.LookupEnv(key); ok {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" || strings.EqualFold(trimmed, "0") || strings.EqualFold(trimmed, "off") || strings.EqualFold(trimmed, "none") || strings.EqualFold(trimmed, "false") {
				return ""
			}
			if fi, err := os.Stat(trimmed); err == nil && fi.Mode()&os.ModeSocket != 0 {
				return trimmed
			}
			return ""
		}
	}
	if flag.Lookup("test.v") != nil {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	cand := filepath.Join(home, ".config", "herdr", "herdr.sock")
	if fi, statErr := os.Stat(cand); statErr == nil && fi.Mode()&os.ModeSocket != 0 {
		return cand
	}
	return ""
}

type herdrAgentEntry struct {
	Agent        string `json:"agent"`
	PaneID       string `json:"pane_id"`
	TabID        string `json:"tab_id"`
	WorkspaceID  string `json:"workspace_id"`
	CWD          string `json:"cwd"`
	AgentSession struct {
		Agent string `json:"agent"`
		Kind  string `json:"kind"`
		Value string `json:"value"`
	} `json:"agent_session"`
}

type herdrRPCEnvelope struct {
	ID     string          `json:"id"`
	Error  json.RawMessage `json:"error"`
	Result struct {
		OK     *bool             `json:"ok"`
		Agents []herdrAgentEntry `json:"agents"`
		PaneID string            `json:"pane_id"`
		TabID  string            `json:"tab_id"`
		Tab    struct {
			TabID       string `json:"tab_id"`
			WorkspaceID string `json:"workspace_id"`
		} `json:"tab"`
		RootPane struct {
			PaneID string `json:"pane_id"`
		} `json:"root_pane"`
	} `json:"result"`
}

type herdrRPCError struct {
	Method  string
	Code    string
	Message string
}

func (e *herdrRPCError) Error() string {
	switch {
	case e.Code != "" && e.Message != "":
		return fmt.Sprintf("herdr rpc %s error (%s): %s", e.Method, e.Code, e.Message)
	case e.Code != "":
		return fmt.Sprintf("herdr rpc %s error (%s)", e.Method, e.Code)
	case e.Message != "":
		return fmt.Sprintf("herdr rpc %s error: %s", e.Method, e.Message)
	default:
		return fmt.Sprintf("herdr rpc %s error", e.Method)
	}
}

func parseHerdrRPCError(method string, raw json.RawMessage) error {
	var obj struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		codeStr := ""
		switch v := obj.Code.(type) {
		case string:
			codeStr = strings.TrimSpace(v)
		case float64:
			codeStr = strconv.Itoa(int(v))
		}
		return &herdrRPCError{
			Method:  method,
			Code:    codeStr,
			Message: strings.TrimSpace(obj.Message),
		}
	}
	var msg string
	if err := json.Unmarshal(raw, &msg); err == nil && strings.TrimSpace(msg) != "" {
		return &herdrRPCError{Method: method, Message: strings.TrimSpace(msg)}
	}
	return &herdrRPCError{Method: method}
}

func isHerdrErrorCode(err error, code string) bool {
	var herr *herdrRPCError
	return errors.As(err, &herr) && strings.EqualFold(herr.Code, code)
}

func herdrAgentMatchesHarness(herdrAgent, dejaHarness string) bool {
	ha := strings.ToLower(strings.TrimSpace(herdrAgent))
	dh := strings.ToLower(strings.TrimSpace(dejaHarness))
	if ha == "" || dh == "" || ha == dh {
		return true
	}
	if (ha == "agy" || ha == "antigravity") && (dh == "antigravity" || dh == "agy") {
		return true
	}
	if (ha == "cursor" || ha == "cursor-agent") && dh == "cursor" {
		return true
	}
	return false
}

func matchHerdrAgentPane(agents []herdrAgentEntry, spec LaunchSpec) (herdrAgentEntry, bool) {
	wantID := strings.TrimSpace(spec.ID)
	if strings.EqualFold(spec.Harness, "antigravity") {
		wantID = NormalizeAntigravityID(wantID)
	}
	if wantID == "" {
		return herdrAgentEntry{}, false
	}
	for _, a := range agents {
		paneID := strings.TrimSpace(a.PaneID)
		if paneID == "" || !safeContainerPattern.MatchString(strings.ReplaceAll(paneID, ":", "_")) {
			continue
		}
		val := strings.TrimSpace(a.AgentSession.Value)
		if val == "" {
			continue
		}
		if strings.EqualFold(spec.Harness, "antigravity") {
			val = NormalizeAntigravityID(val)
		}
		agentKind := strings.TrimSpace(a.Agent)
		if agentKind == "" {
			agentKind = strings.TrimSpace(a.AgentSession.Agent)
		}
		if val == wantID && herdrAgentMatchesHarness(agentKind, spec.Harness) {
			a.PaneID = paneID
			return a, true
		}
	}
	return herdrAgentEntry{}, false
}

func herdrRPCCall(ctx context.Context, sockPath, id, method string, params any) (herdrRPCEnvelope, error) {
	return herdrRPCCallTimeout(ctx, sockPath, id, method, params, herdrIOTimeout)
}

func herdrRPCCallTimeout(ctx context.Context, sockPath, id, method string, params any, ioTimeout time.Duration) (herdrRPCEnvelope, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return herdrRPCEnvelope{}, err
	}
	if ioTimeout <= 0 {
		ioTimeout = herdrIOTimeout
	}
	var d net.Dialer
	d.Timeout = max(herdrDialTimeout, min(ioTimeout, time.Second))
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return herdrRPCEnvelope{}, err
	}
	defer func() { _ = conn.Close() }()
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancel()

	deadline := time.Now().Add(ioTimeout)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(deadline) {
		deadline = ctxDL
	}
	_ = conn.SetDeadline(deadline)

	reqBytes, err := json.Marshal(map[string]any{
		"id":     id,
		"method": method,
		"params": params,
	})
	if err != nil {
		return herdrRPCEnvelope{}, err
	}
	reqBytes = append(reqBytes, '\n')
	if _, err := conn.Write(reqBytes); err != nil {
		return herdrRPCEnvelope{}, err
	}
	line, err := bufio.NewReader(io.LimitReader(conn, 2<<20)).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return herdrRPCEnvelope{}, err
	}
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return herdrRPCEnvelope{}, errors.New("empty herdr rpc response")
	}
	var env herdrRPCEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		return herdrRPCEnvelope{}, err
	}
	if env.ID != id {
		return herdrRPCEnvelope{}, fmt.Errorf("herdr rpc %s id mismatch: got %q, want %q", method, env.ID, id)
	}
	if len(env.Error) > 0 && string(env.Error) != "null" {
		return herdrRPCEnvelope{}, parseHerdrRPCError(method, env.Error)
	}
	return env, nil
}

func (l *DesktopLauncher) spawnViaHerdr(ctx context.Context, sockPath string, spec LaunchSpec) (OpenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	home := strings.TrimSpace(l.homeDir())
	launchDir := resolveLaunchDir(spec.WorkDir, home)
	wsID := l.resolveHerdrWorkspaceAffinity(ctx, sockPath, spec.WorkDir)

	tabParams := map[string]any{
		"focus": true,
	}
	if launchDir != "" {
		tabParams["cwd"] = launchDir
	}
	if wsID != "" {
		tabParams["workspace_id"] = wsID
	}
	// herdr-fork C3 #2: deliberately omit "label" so tab naming stays dynamic.
	tabEnv, err := herdrRPCCallTimeout(ctx, sockPath, "deja-tm-tab", "tab.create", tabParams, 3*time.Second)
	if err != nil {
		return OpenResponse{}, err
	}
	tabID := strings.TrimSpace(tabEnv.Result.Tab.TabID)
	if tabID == "" {
		tabID = strings.TrimSpace(tabEnv.Result.TabID)
	}
	if gotWS := strings.TrimSpace(tabEnv.Result.Tab.WorkspaceID); gotWS != "" {
		wsID = gotWS
	}
	paneID := strings.TrimSpace(tabEnv.Result.RootPane.PaneID)
	if paneID == "" {
		paneID = strings.TrimSpace(tabEnv.Result.PaneID)
	}
	if paneID == "" {
		if tabID != "" {
			_, _ = herdrRPCCallTimeout(context.Background(), sockPath, "deja-tm-close", "tab.close", map[string]any{"tab_id": tabID}, time.Second)
		}
		return OpenResponse{}, errors.New("herdr tab.create returned empty pane_id")
	}

	tempName := buildHerdrTempAgentName(paneID, spec.ShortID, spec.ID)
	startParams := map[string]any{
		"name":       tempName,
		"kind":       spec.AgentKind,
		"pane_id":    paneID,
		"args":       spec.AgentArgs,
		"timeout_ms": 15000,
	}
	retryDeadline := time.Now().Add(3500 * time.Millisecond)
	var startErr error
	for {
		_, startErr = herdrRPCCallTimeout(ctx, sockPath, "deja-tm-start", "agent.start", startParams, herdrAgentStartIOTimeout)
		if startErr == nil {
			break
		}
		if !isHerdrErrorCode(startErr, "agent_pane_busy") || !time.Now().Before(retryDeadline) {
			break
		}
		if err := sleepCtx(ctx, 80*time.Millisecond); err != nil {
			startErr = err
			break
		}
	}
	if startErr != nil {
		// herdr-fork C3 #1: close the newly created tab so no blank orphan shell tab remains.
		if tabID != "" {
			_, _ = herdrRPCCallTimeout(context.Background(), sockPath, "deja-tm-close", "tab.close", map[string]any{"tab_id": tabID}, time.Second)
		}
		return OpenResponse{}, startErr
	}

	// herdr-fork C3 #2: clear transient agent launch handle so herdr-pulse owns dynamic naming.
	for attempt := range 8 {
		_, renErr := herdrRPCCallTimeout(ctx, sockPath, "deja-tm-rename", "agent.rename", map[string]any{
			"target": paneID,
			"name":   nil,
		}, 500*time.Millisecond)
		if renErr == nil || !isHerdrErrorCode(renErr, "agent_launch_pending") {
			break
		}
		if attempt < 7 {
			if sleepCtx(ctx, 80*time.Millisecond) != nil {
				break
			}
		}
	}

	return OpenResponse{
		OK:          true,
		Action:      "transmuted",
		Target:      "herdr",
		Label:       "continued in Herdr (" + spec.AgentKind + ")",
		Harness:     spec.Harness,
		ID:          spec.ID,
		ShortID:     spec.ShortID,
		PaneID:      paneID,
		TabID:       tabID,
		WorkspaceID: wsID,
		SpinePath:   spec.SpinePath,
		PointerPath: spec.PointerPath,
		URI:         spec.URI,
		WebURL:      spec.WebURL,
		Count:       spec.Count,
	}, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (l *DesktopLauncher) resolveHerdrWorkspaceAffinity(ctx context.Context, sockPath, workDir string) string {
	cleanWork := ""
	if workDir != "" && filepath.IsAbs(workDir) {
		if fi, err := os.Stat(workDir); err == nil && fi.IsDir() {
			cleanWork = filepath.Clean(workDir)
		}
	}
	if cleanWork != "" {
		if listEnv, err := herdrRPCCallTimeout(ctx, sockPath, "deja-tm-list", "agent.list", map[string]any{}, 300*time.Millisecond); err == nil {
			nestedWS := ""
			prefix := cleanWork + string(filepath.Separator)
			for _, a := range listEnv.Result.Agents {
				ws := strings.TrimSpace(a.WorkspaceID)
				rawCWD := strings.TrimSpace(a.CWD)
				if ws == "" || rawCWD == "" || !safeContainerPattern.MatchString(strings.ReplaceAll(ws, ":", "_")) {
					continue
				}
				cleanAgentCWD := filepath.Clean(rawCWD)
				if cleanAgentCWD == cleanWork {
					return ws
				}
				if nestedWS == "" && strings.HasPrefix(cleanAgentCWD, prefix) {
					nestedWS = ws
				}
			}
			if nestedWS != "" {
				return nestedWS
			}
		}
	}
	if l.environ != nil {
		if envWS := strings.TrimSpace(envValue(l.environ(), "HERDR_WORKSPACE_ID")); envWS != "" && safeContainerPattern.MatchString(strings.ReplaceAll(envWS, ":", "_")) {
			return envWS
		}
	}
	return ""
}

func sanitizeHerdrNamePart(raw string, maxLen int) string {
	var b strings.Builder
	prevSep := true
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevSep = false
		case r == '_':
			if !prevSep {
				b.WriteByte('_')
				prevSep = true
			}
		case r == '-' || r == ':' || r == '.':
			if !prevSep {
				b.WriteByte('-')
				prevSep = true
			}
		}
		if maxLen > 0 && b.Len() >= maxLen {
			break
		}
	}
	return strings.Trim(b.String(), "-_")
}

func buildHerdrTempAgentName(paneID, shortID, fullID string) string {
	rawID := strings.TrimSpace(shortID)
	if rawID == "" {
		rawID = strings.TrimSpace(fullID)
	}
	paneSlug := sanitizeHerdrNamePart(paneID, 12)
	idSlug := sanitizeHerdrNamePart(rawID, 14)

	var b strings.Builder
	b.WriteString("tm")
	if paneSlug != "" {
		b.WriteByte('-')
		b.WriteString(paneSlug)
	}
	if idSlug != "" {
		b.WriteByte('-')
		b.WriteString(idSlug)
	}
	res := b.String()
	if len(res) > 32 {
		res = strings.TrimRight(res[:32], "-_")
	}
	if len(res) <= 3 {
		return "tm-deja"
	}
	return res
}

func (l *DesktopLauncher) focusViaHerdr(ctx context.Context, sockPath string, spec LaunchSpec) (OpenResponse, bool) {
	listEnv, err := herdrRPCCall(ctx, sockPath, "deja-open-list", "agent.list", map[string]any{})
	if err != nil {
		return OpenResponse{}, false
	}
	matched, ok := matchHerdrAgentPane(listEnv.Result.Agents, spec)
	if !ok {
		return OpenResponse{}, false
	}
	focusEnv, err := herdrRPCCall(ctx, sockPath, "deja-open-focus", "agent.focus", map[string]any{
		"target": matched.PaneID,
	})
	if err != nil {
		return OpenResponse{}, false
	}
	if focusEnv.Result.OK != nil && !*focusEnv.Result.OK {
		return OpenResponse{}, false
	}
	return OpenResponse{
		OK:      true,
		Action:  "focused",
		Target:  "terminal",
		Label:   "focused Herdr pane",
		Harness: spec.Harness,
		ID:      spec.ID,
		ShortID: spec.ShortID,
		PaneID:  matched.PaneID,
	}, true
}
