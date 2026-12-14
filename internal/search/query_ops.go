package search

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// QueryOps holds structured inline key:value operators extracted from a query
// string alongside the remaining search text (or regex pattern).
type QueryOps struct {
	Query       string
	Role        string
	Since       time.Duration
	SinceRaw    string
	Regex       bool
	Session     string
	Project     string
	AllProjects bool
	Harness     string
	Topic       string
	HasOps      bool
}

// IsGlobalProject reports whether p explicitly requests machine-wide scope ("*").
func IsGlobalProject(p string) bool {
	return strings.TrimSpace(p) == "*"
}

var validInlineRoles = map[string]bool{
	"user":        true,
	"assistant":   true,
	"dialogue":    true,
	"tool":        true,
	"tool-output": true,
	"files":       true,
	"command":     true,
	"edit":        true,
	"summary":     true,
}

const maxInlineDurationDays = int(math.MaxInt64 / (24 * int64(time.Hour)))

// ParseQueryOps extracts inline key:value filter operators from raw while
// leaving quoted phrases, backticked code/struct tags, URLs, host:port pairs,
// C++/Rust :: paths, Windows drive paths, and unrecognized values intact.
//
// Supported operators (case-insensitive keys):
//   - role:command|edit|files|tool|tool-output|user|assistant|dialogue|summary
//   - since:<dur|YYYY-MM-DD|RFC3339> / after:<dur|YYYY-MM-DD|RFC3339>
//   - re:<pattern> / regex:<pattern> (supports quoted value: re:"foo bar")
//   - session:<id-prefix>
//   - proj:<name|*> / project:<name|*>
//   - harness:<name>
//   - topic:<slug>
func ParseQueryOps(raw string, now time.Time) QueryOps {
	var ops QueryOps
	var plain []string
	var regexes []string
	explicitProjectOp := false

	tokens := splitQueryOpTokens(raw)
	for _, tok := range tokens {
		if tok.quoted || tok.raw == "" {
			if tok.raw != "" {
				plain = append(plain, tok.raw)
			}
			continue
		}
		key, val, ok := splitInlineOp(tok.raw)
		if !ok {
			plain = append(plain, tok.raw)
			continue
		}
		switch strings.ToLower(key) {
		case "role":
			low := strings.ToLower(val)
			if !validInlineRoles[low] {
				plain = append(plain, tok.raw)
				continue
			}
			ops.Role = low
			ops.HasOps = true
		case "since", "after":
			d, ok := parseInlineSince(val, now)
			if !ok {
				plain = append(plain, tok.raw)
				continue
			}
			ops.Since = d
			ops.SinceRaw = val
			ops.HasOps = true
		case "re", "regex":
			if val == "" {
				plain = append(plain, tok.raw)
				continue
			}
			ops.Regex = true
			ops.HasOps = true
			regexes = append(regexes, val)
		case "session":
			if !isValidInlineSession(val) {
				plain = append(plain, tok.raw)
				continue
			}
			ops.Session = val
			ops.HasOps = true
		case "proj", "project":
			if val == "" {
				plain = append(plain, tok.raw)
				continue
			}
			if val == "*" {
				ops.AllProjects = true
				ops.Project = ""
			} else {
				ops.AllProjects = false
				ops.Project = val
			}
			explicitProjectOp = true
			ops.HasOps = true
		case "harness":
			if !isValidInlineHarnessToken(val) {
				plain = append(plain, tok.raw)
				continue
			}
			ops.Harness = strings.ToLower(val)
			ops.HasOps = true
		case "topic":
			if !isValidInlineTopicToken(val) {
				plain = append(plain, tok.raw)
				continue
			}
			ops.Topic = strings.ToLower(val)
			ops.HasOps = true
		default:
			plain = append(plain, tok.raw)
		}
	}
	if ops.Topic != "" && !explicitProjectOp {
		ops.AllProjects = true
	}

	if ops.Regex {
		rx := regexes[0]
		if len(regexes) > 1 {
			wrapped := make([]string, len(regexes))
			for i, r := range regexes {
				wrapped[i] = "(?:" + r + ")"
			}
			rx = strings.Join(wrapped, "|")
		}
		if len(plain) == 0 {
			ops.Query = rx
		} else {
			// Combine plain terms + re: without breaking | precedence or forcing
			// adjacent single-space order: require the plain sequence and regex
			// in either order across lines, preserving plain literals for prefiltering.
			quotedPlain := make([]string, len(plain))
			for i, p := range plain {
				quotedPlain[i] = regexp.QuoteMeta(p)
			}
			pSeq := strings.Join(quotedPlain, `[\s\S]*?`)
			ops.Query = `(?s)(?:` + pSeq + `[\s\S]*?(?:` + rx + `)|(?:` + rx + `)[\s\S]*?` + pSeq + `)`
		}
	} else {
		ops.Query = strings.TrimSpace(strings.Join(plain, " "))
	}
	return ops
}

// ApplyToOptions copies parsed inline filters into o without overriding explicit
// filter flags already populated on o.
func (ops QueryOps) ApplyToOptions(o *Options) {
	if o == nil {
		return
	}
	o.Query = ops.Query
	if ops.Regex {
		o.Regex = true
	}
	if o.Role == "" && ops.Role != "" {
		o.Role = ops.Role
	}
	if o.Since == 0 && ops.Since > 0 {
		o.Since = ops.Since
	}
	if o.Session == "" && ops.Session != "" {
		o.Session = ops.Session
	}
	if o.Harness == "" && ops.Harness != "" {
		o.Harness = ops.Harness
	}
	if o.Topic == "" && ops.Topic != "" {
		o.Topic = ops.Topic
	}
	if o.Project == "" && len(o.Projects) == 0 && !ops.AllProjects && ops.Project != "" {
		o.Project = ops.Project
	}
}

type queryOpToken struct {
	raw    string
	quoted bool
}

// splitQueryOpTokens splits raw on whitespace while keeping quoted phrases
// ("...", '...', `...`) and operator-with-quoted-value tokens (e.g. re:"a b",
// proj:"my app") intact.
func splitQueryOpTokens(raw string) []queryOpToken {
	var out []queryOpToken
	n := len(raw)
	i := 0
	for i < n {
		for i < n {
			r, w := utf8.DecodeRuneInString(raw[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += w
		}
		if i >= n {
			break
		}
		start := i
		ch := raw[i]
		if ch == '"' || ch == '\'' || ch == '`' {
			end := scanQuoted(raw, i, ch)
			out = append(out, queryOpToken{raw: raw[start:end], quoted: true})
			i = end
			continue
		}
		// Unquoted token, possibly carrying a quoted value right after a single colon
		// (e.g. re:"foo bar", proj:"my repo"). Backticks inside a token (like a Go
		// struct tag) mark it non-operator by keeping the full token together.
		sawQuote := false
		for i < n {
			r, w := utf8.DecodeRuneInString(raw[i:])
			if unicode.IsSpace(r) {
				break
			}
			if w == 1 && (raw[i] == '"' || raw[i] == '\'' || raw[i] == '`') {
				sawQuote = true
				end := scanQuoted(raw, i, raw[i])
				i = end
				continue
			}
			i += w
		}
		tok := raw[start:i]
		// Only treat a token as quoted/protected if it contains a backtick, or a
		// quote that does NOT appear immediately after a known operator colon.
		quoted := false
		if sawQuote {
			if strings.ContainsRune(tok, '`') {
				quoted = true
			} else if colon := strings.IndexByte(tok, ':'); colon <= 0 || colon+1 >= len(tok) || (tok[colon+1] != '"' && tok[colon+1] != '\'') {
				quoted = true
			}
		}
		out = append(out, queryOpToken{raw: tok, quoted: quoted})
	}
	return out
}

func scanQuoted(s string, start int, quote byte) int {
	n := len(s)
	i := start + 1
	for i < n {
		if quote != '`' && s[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if s[i] == quote {
			return i + 1
		}
		i++
	}
	return n
}

func splitInlineOp(tok string) (key, val string, ok bool) {
	colon := strings.IndexByte(tok, ':')
	if colon <= 0 || colon+1 >= len(tok) {
		return "", "", false
	}
	key = tok[:colon]
	// Keys are pure ASCII letters only; this immediately rejects IPv4/IPv6,
	// paths (foo/bar:baz), Go selectors (pkg.role:x), brackets, and flags.
	for i := range len(key) {
		c := key[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return "", "", false
		}
	}
	rest := tok[colon+1:]
	// Protect C++/Rust :: and URLs (scheme://). Allow leading \ only for re:/regex:
	// patterns such as re:\d+ or re:\bfoo\b; other operators reject Windows-style \.
	if strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "//") {
		return "", "", false
	}
	if strings.HasPrefix(rest, `\`) {
		lowKey := strings.ToLower(key)
		if lowKey != "re" && lowKey != "regex" {
			return "", "", false
		}
	}
	if len(rest) >= 2 && (rest[0] == '"' || rest[0] == '\'') {
		q := rest[0]
		if rest[len(rest)-1] != q {
			// Unclosed quote: do not misparse.
			return "", "", false
		}
		val = unescapeQuotedOp(rest[1:len(rest)-1], q)
		if val == "" {
			return "", "", false
		}
		return key, val, true
	}
	// Reject stray unquoted quote characters inside value (e.g. Go struct tags
	// like json:"foo" if a future key collides, or malformed fragments).
	if strings.ContainsAny(rest, "`") {
		return "", "", false
	}
	return key, rest, true
}

func unescapeQuotedOp(s string, quote byte) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && (s[i+1] == quote || s[i+1] == '\\') {
			b.WriteByte(s[i+1])
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parseInlineSince(val string, now time.Time) (time.Duration, bool) {
	if val == "" {
		return 0, false
	}
	if now.IsZero() {
		now = time.Now()
	}
	if before, ok := strings.CutSuffix(val, "d"); ok {
		n, err := strconv.Atoi(before)
		if err != nil || n <= 0 {
			return 0, false
		}
		if n > maxInlineDurationDays {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(n) * 24 * time.Hour, true
	}
	if before, ok := strings.CutSuffix(val, "w"); ok {
		n, err := strconv.Atoi(before)
		if err != nil || n <= 0 {
			return 0, false
		}
		days := n * 7
		if days > maxInlineDurationDays || days < 0 {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(days) * 24 * time.Hour, true
	}
	if d, err := time.ParseDuration(val); err == nil {
		if d <= 0 {
			return 0, false
		}
		return d, true
	}
	if t, err := time.Parse(time.RFC3339, val); err == nil {
		return sinceFromTime(t, now), true
	}
	if t, err := time.ParseInLocation("2006-01-02", val, now.Location()); err == nil {
		return sinceFromTime(t, now), true
	}
	return 0, false
}

func sinceFromTime(t, now time.Time) time.Duration {
	d := now.Sub(t)
	if d <= 0 {
		// Future or exact-now timestamp: clamp to 1ns so the filter stays active
		// rather than collapsing to 0 (no filter).
		return time.Nanosecond
	}
	return d
}

func isValidInlineSession(val string) bool {
	if val == "" || strings.ContainsAny(val, " \t\r\n/\\") {
		return false
	}
	return true
}

func isValidInlineHarnessToken(val string) bool {
	if val == "" {
		return false
	}
	for i := range len(val) {
		c := val[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func isValidInlineTopicToken(val string) bool {
	if val == "" || len(val) > 64 {
		return false
	}
	c0 := val[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z') || (c0 >= '0' && c0 <= '9')) {
		return false
	}
	for i := 1; i < len(val); i++ {
		c := val[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}
