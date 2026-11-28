package search

import (
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/model"
)

func isSymbolName(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i, r := range s {
		if i == 0 && !unicode.IsLetter(r) && r != '_' {
			return false
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return true
}

func resolveSymbolLineRange(path, symbol string) (int, int, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() > 2<<20 {
		return 0, 0, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	lines := strings.Split(string(raw), "\n")
	startLine := -1
	for i, line := range lines {
		if lineDeclaresSymbol(line, symbol) {
			startLine = i + 1
			break
		}
	}
	if startLine < 0 {
		return 0, 0, false
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".py" {
		endLine := pythonSymbolEndLine(lines, startLine-1)
		return startLine, endLine, true
	}
	endLine := braceSymbolEndLine(lines, startLine-1)
	return startLine, endLine, true
}

func lineDeclaresSymbol(line, symbol string) bool {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "//") || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "/*") || strings.HasPrefix(s, "*") {
		return false
	}
	if vis, ok := stripRustVisibility(s); ok {
		for _, kw := range []string{
			"async unsafe fn ", "unsafe async fn ", "const unsafe fn ",
			"async fn ", "unsafe fn ", "const fn ", "fn ",
			"struct ", "enum ", "trait ", "type ", "const ", "static ",
		} {
			if strings.HasPrefix(vis, kw) {
				rest := strings.TrimSpace(vis[len(kw):])
				return hasLeadingIdent(rest, symbol)
			}
		}
	}
	for _, kw := range []string{
		"func ", "type ", "var ", "const ",
		"async def ", "def ", "class ",
		"export default function ", "export async function ", "export function ",
		"export class ", "export interface ", "export type ", "export const ",
		"async function ", "function ", "interface ",
		"async unsafe fn ", "unsafe async fn ", "const unsafe fn ",
		"async fn ", "unsafe fn ", "const fn ", "fn ",
		"struct ", "enum ", "trait ",
	} {
		if strings.HasPrefix(s, kw) {
			rest := strings.TrimSpace(s[len(kw):])
			if kw == "func " && strings.HasPrefix(rest, "(") {
				closeIdx := matchingParenIndex(rest)
				if closeIdx < 0 {
					return false
				}
				rest = strings.TrimSpace(rest[closeIdx+1:])
			}
			return hasLeadingIdent(rest, symbol)
		}
	}
	return false
}

// stripRustVisibility removes a leading Rust visibility modifier (`pub `,
// `pub(crate) `, `pub(super) `, `pub(self) `, or `pub(in path) `).
func stripRustVisibility(s string) (string, bool) {
	if !strings.HasPrefix(s, "pub") {
		return s, false
	}
	rest := s[3:]
	if strings.HasPrefix(rest, "(") {
		closeIdx := strings.IndexByte(rest, ')')
		if closeIdx < 0 {
			return s, false
		}
		rest = rest[closeIdx+1:]
	}
	if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return s, false
	}
	return strings.TrimLeft(rest, " \t"), true
}

// matchingParenIndex finds the closing `)` matching the leading `(` of s.
func matchingParenIndex(s string) int {
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func hasLeadingIdent(s, symbol string) bool {
	if !strings.HasPrefix(s, symbol) {
		return false
	}
	if len(s) == len(symbol) {
		return true
	}
	next, _ := utf8.DecodeRuneInString(s[len(symbol):])
	return !unicode.IsLetter(next) && !unicode.IsDigit(next) && next != '_'
}

type braceLexState uint8

const (
	lexNormal braceLexState = iota
	lexBlockComment
	lexRawString
	lexRustRawString
)

const braceHeaderMaxLines = 12

func braceSymbolEndLine(lines []string, startIdx int) int {
	if startIdx < 0 || startIdx >= len(lines) {
		return startIdx + 1
	}
	depth := 0
	opened := false
	parenDepth := 0
	angleDepth := 0
	state := lexNormal
	rustRawHashes := 0
	limit := min(len(lines), startIdx+400)
	headerLimit := min(limit, startIdx+braceHeaderMaxLines)

	for i := startIdx; i < limit; i++ {
		line := lines[i]
		topSemi := false
		seenAssign := false
		lastCodeIdx := -1

		for j := 0; j < len(line); {
			switch state {
			case lexBlockComment:
				end := strings.Index(line[j:], "*/")
				if end < 0 {
					j = len(line)
					continue
				}
				j += end + 2
				state = lexNormal
				continue

			case lexRawString:
				end := strings.IndexByte(line[j:], '`')
				if end < 0 {
					j = len(line)
					continue
				}
				j += end + 1
				state = lexNormal
				continue

			case lexRustRawString:
				end := findRustRawStringEnd(line, j, rustRawHashes)
				if end < 0 {
					j = len(line)
					continue
				}
				j = end
				state = lexNormal
				continue
			}

			ch := line[j]
			if ch == ' ' || ch == '\t' || ch == '\r' {
				j++
				continue
			}
			// Line comments: // ...
			if ch == '/' && j+1 < len(line) && line[j+1] == '/' {
				break
			}
			// Block comments: /* ... */
			if ch == '/' && j+1 < len(line) && line[j+1] == '*' {
				state = lexBlockComment
				j += 2
				continue
			}
			// Hash comments in Python/Shell/Ruby (# ...), preserving Rust
			// attributes (#[...], #![...]) and JS/TS private members (#foo()).
			if ch == '#' && isHashCommentStart(line, j) {
				break
			}
			// Rust raw strings: r#"..."#, br##"..."##, cr#"..."#
			if (ch == 'r' || ch == 'b' || ch == 'c') && (j == 0 || !isASCIIIdentByte(line[j-1])) {
				if nextIdx, hashes, ok := matchRustRawStringStart(line, j); ok {
					state = lexRustRawString
					rustRawHashes = hashes
					j = nextIdx
					lastCodeIdx = j - 1
					continue
				}
			}
			// Double-quoted string literal (same-line with \ escapes)
			if ch == '"' {
				j = scanDoubleQuoted(line, j)
				lastCodeIdx = j - 1
				continue
			}
			// Backtick raw string / template literal (multi-line)
			if ch == '`' {
				state = lexRawString
				j++
				lastCodeIdx = j - 1
				continue
			}
			// Single quote: char/rune literal, Rust lifetime/label, or single-quoted string
			if ch == '\'' {
				if nextIdx, ok := matchCharLiteral(line, j); ok {
					j = nextIdx
					lastCodeIdx = j - 1
					continue
				}
				if nextIdx, ok := matchRustLifetimeOrLabel(line, j); ok {
					j = nextIdx
					lastCodeIdx = j - 1
					continue
				}
				if nextIdx, ok := scanSingleQuotedSameLine(line, j); ok {
					j = nextIdx
					lastCodeIdx = j - 1
					continue
				}
				j++
				continue
			}

			lastCodeIdx = j
			switch ch {
			case '{':
				depth++
				opened = true
			case '}':
				depth--
				if opened && depth <= 0 {
					return i + 1
				}
			case '(':
				if !opened {
					parenDepth++
				}
			case ')':
				if !opened && parenDepth > 0 {
					parenDepth--
				}
			case '<':
				if !opened && !seenAssign && parenDepth == 0 && isGenericAngleOpen(line, j, angleDepth) {
					angleDepth++
				}
			case '>':
				if !opened && angleDepth > 0 && !(j > 0 && (line[j-1] == '-' || line[j-1] == '=')) {
					angleDepth--
				}
			case '=':
				if !opened && parenDepth == 0 && angleDepth == 0 && (j+1 >= len(line) || line[j+1] != '>') {
					seenAssign = true
				}
			case ';':
				if !opened && parenDepth == 0 && angleDepth == 0 {
					topSemi = true
				}
			}
			j++
		}

		if !opened {
			if topSemi {
				return i + 1
			}
			if parenDepth > 0 || angleDepth > 0 || state != lexNormal {
				if i+1 >= headerLimit {
					return startIdx + 1
				}
				continue
			}
			if i+1 < headerLimit && headerContinuesBeforeBrace(lines, i, lastCodeIdx, headerLimit) {
				continue
			}
			return i + 1
		}
	}
	return limit
}

func isASCIIIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isASCIIIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isHashCommentStart(line string, j int) bool {
	// Must be at start of trimmed line or preceded by whitespace.
	if j > 0 && line[j-1] != ' ' && line[j-1] != '\t' {
		return false
	}
	if j+1 >= len(line) {
		return true
	}
	next := line[j+1]
	// Rust attributes #[...] and #![...]
	if next == '[' || (next == '!' && j+2 < len(line) && line[j+2] == '[') {
		return false
	}
	// Explicit comment spacing or repeated ##
	if next == ' ' || next == '\t' || next == '#' {
		return true
	}
	// JS/TS private class field or method declaration: #ident( or #ident = or #ident;
	if isASCIIIdentStart(next) {
		k := j + 2
		for k < len(line) && isASCIIIdentByte(line[k]) {
			k++
		}
		for k < len(line) && (line[k] == ' ' || line[k] == '\t') {
			k++
		}
		if k < len(line) && (line[k] == '(' || line[k] == '=' || line[k] == ';') {
			return false
		}
	}
	return true
}

func matchRustRawStringStart(line string, j int) (int, int, bool) {
	p := j
	if line[p] == 'b' || line[p] == 'c' {
		p++
		if p >= len(line) || line[p] != 'r' {
			return 0, 0, false
		}
	}
	p++ // past 'r'
	hashes := 0
	for p < len(line) && line[p] == '#' {
		hashes++
		p++
	}
	if hashes == 0 || p >= len(line) || line[p] != '"' {
		return 0, 0, false
	}
	return p + 1, hashes, true
}

func findRustRawStringEnd(line string, j, hashes int) int {
	for p := j; p < len(line); p++ {
		if line[p] != '"' {
			continue
		}
		if p+1+hashes <= len(line) {
			ok := true
			for k := 0; k < hashes; k++ {
				if line[p+1+k] != '#' {
					ok = false
					break
				}
			}
			if ok {
				return p + 1 + hashes
			}
		}
	}
	return -1
}

func scanDoubleQuoted(line string, j int) int {
	for p := j + 1; p < len(line); p++ {
		if line[p] == '\\' {
			p++
			continue
		}
		if line[p] == '"' {
			return p + 1
		}
	}
	return len(line)
}

// matchCharLiteral matches empty ”, single-rune literals ('{', '}', 'a'), and
// escaped rune/char literals ('\'', '\\', '\n', '\x7b', '\u007b', '\u{7b}').
func matchCharLiteral(line string, j int) (int, bool) {
	if j+1 >= len(line) {
		return 0, false
	}
	if line[j+1] == '\'' {
		return j + 2, true
	}
	if line[j+1] == '\\' {
		p := j + 2
		if p >= len(line) {
			return 0, false
		}
		switch line[p] {
		case 'u':
			p++
			if p < len(line) && line[p] == '{' {
				// Rust unicode escape: '\u{7b}'
				end := strings.IndexByte(line[p:], '}')
				if end < 0 {
					return 0, false
				}
				p += end + 1
			} else {
				for k := 0; k < 4 && p < len(line); k++ {
					p++
				}
			}
		case 'U':
			p++
			for k := 0; k < 8 && p < len(line); k++ {
				p++
			}
		case 'x':
			p++
			for k := 0; k < 2 && p < len(line); k++ {
				p++
			}
		case '0', '1', '2', '3', '4', '5', '6', '7':
			for k := 0; k < 3 && p < len(line) && line[p] >= '0' && line[p] <= '7'; k++ {
				p++
			}
		default:
			_, sz := utf8.DecodeRuneInString(line[p:])
			p += sz
		}
		if p < len(line) && line[p] == '\'' {
			return p + 1, true
		}
		return 0, false
	}
	_, sz := utf8.DecodeRuneInString(line[j+1:])
	if j+1+sz < len(line) && line[j+1+sz] == '\'' {
		return j + 1 + sz + 1, true
	}
	return 0, false
}

// matchRustLifetimeOrLabel recognises Rust lifetimes ('a, 'static, '_) and loop
// labels ('outer: loop, break 'outer) so multiple lifetimes on one line such as
// `fn foo<'a, 'b>(x: &'a str, y: &'b str) -> &'a str {` are never paired into
// fake single-quoted strings.
func matchRustLifetimeOrLabel(line string, j int) (int, bool) {
	if j+1 >= len(line) || !isASCIIIdentStart(line[j+1]) {
		return 0, false
	}
	identEnd := j + 2
	for identEnd < len(line) && isASCIIIdentByte(line[identEnd]) {
		identEnd++
	}
	// Immediately closed ('foo') is a single-quoted string literal, not a lifetime.
	if identEnd < len(line) && line[identEnd] == '\'' {
		return 0, false
	}

	// Loop label definition: 'outer: loop / for / while / {
	if identEnd < len(line) && line[identEnd] == ':' {
		rest := strings.TrimLeft(line[identEnd+1:], " \t")
		if strings.HasPrefix(rest, "{") ||
			hasKeywordPrefix(rest, "loop") ||
			hasKeywordPrefix(rest, "for") ||
			hasKeywordPrefix(rest, "while") {
			return identEnd, true
		}
	}

	prevByte, prevWord := prevTokenBefore(line, j)
	if prevByte == '&' {
		return identEnd, true
	}
	if prevWord == "where" || prevWord == "break" || prevWord == "continue" {
		return identEnd, true
	}

	next := nextNonSpaceByte(line, identEnd)
	switch prevByte {
	case '<':
		if next == 0 || next == '>' || next == ',' || next == ':' || next == '+' {
			return identEnd, true
		}
	case ',':
		if next == 0 || next == '>' || next == ',' || next == ':' || next == '+' || next == ')' {
			return identEnd, true
		}
	case ':', '+':
		if next == 0 || next == '>' || next == ',' || next == '+' || next == ')' || next == ';' {
			return identEnd, true
		}
		if next == '{' && !hasUnescapedSingleQuote(line[identEnd:]) {
			return identEnd, true
		}
	}
	return 0, false
}

func hasKeywordPrefix(s, kw string) bool {
	if !strings.HasPrefix(s, kw) {
		return false
	}
	if len(s) == len(kw) {
		return true
	}
	return !isASCIIIdentByte(s[len(kw)])
}

func prevTokenBefore(line string, j int) (byte, string) {
	p := j - 1
	for p >= 0 && (line[p] == ' ' || line[p] == '\t') {
		p--
	}
	if p < 0 {
		return 0, ""
	}
	if isASCIIIdentByte(line[p]) {
		end := p + 1
		for p >= 0 && isASCIIIdentByte(line[p]) {
			p--
		}
		return line[end-1], line[p+1 : end]
	}
	return line[p], ""
}

func nextNonSpaceByte(line string, start int) byte {
	for p := start; p < len(line); p++ {
		if line[p] != ' ' && line[p] != '\t' && line[p] != '\r' {
			return line[p]
		}
	}
	return 0
}

func hasUnescapedSingleQuote(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '\'' {
			return true
		}
	}
	return false
}

func scanSingleQuotedSameLine(line string, j int) (int, bool) {
	for p := j + 1; p < len(line); p++ {
		if line[p] == '\\' {
			p++
			continue
		}
		if line[p] == '\'' {
			return p + 1, true
		}
	}
	return 0, false
}

func isGenericAngleOpen(line string, j, angleDepth int) bool {
	if angleDepth > 0 {
		return true
	}
	// Generic parameter list `<` attaches directly to an identifier or closing `)`/`]`
	// without preceding whitespace (e.g. `fn foo<T>`, `struct Bar<T>`), unlike
	// comparison `a < b`.
	if j == 0 {
		return false
	}
	prev := line[j-1]
	return isASCIIIdentByte(prev) || prev == ')' || prev == ']'
}

func headerContinuesBeforeBrace(lines []string, i, lastCodeIdx, headerLimit int) bool {
	if lastCodeIdx >= 0 {
		tail := strings.TrimSpace(lines[i][:lastCodeIdx+1])
		if strings.HasSuffix(tail, ",") ||
			strings.HasSuffix(tail, "->") ||
			strings.HasSuffix(tail, "=>") ||
			strings.HasSuffix(tail, "where") ||
			strings.HasSuffix(tail, "extends") ||
			strings.HasSuffix(tail, "implements") ||
			strings.HasSuffix(tail, "throws") {
			return true
		}
	}
	// Look ahead at the next non-blank, non-comment line inside the header window.
	for k := i + 1; k < headerLimit; k++ {
		next := strings.TrimSpace(lines[k])
		if next == "" || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "# ") {
			continue
		}
		return strings.HasPrefix(next, "{") ||
			hasKeywordPrefix(next, "where") ||
			hasKeywordPrefix(next, "extends") ||
			hasKeywordPrefix(next, "implements") ||
			hasKeywordPrefix(next, "throws") ||
			strings.HasPrefix(next, "->") ||
			strings.HasPrefix(next, "=>")
	}
	return false
}

func pythonSymbolEndLine(lines []string, startIdx int) int {
	baseIndent := leadingIndentWidth(lines[startIdx])
	endIdx := startIdx
	limit := min(len(lines), startIdx+400)
	for i := startIdx + 1; i < limit; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if leadingIndentWidth(lines[i]) <= baseIndent {
			break
		}
		endIdx = i
	}
	return endIdx + 1
}

func leadingIndentWidth(s string) int {
	w := 0
	for _, r := range s {
		switch r {
		case ' ':
			w++
		case '\t':
			w += 4
		default:
			return w
		}
	}
	return w
}

func sessionMentionsSymbol(s model.Session, symbol string) bool {
	want := strings.ToLower(symbol)
	if want == "" {
		return false
	}
	for _, m := range s.Messages {
		if strings.Contains(strings.ToLower(m.Text), want) {
			return true
		}
	}
	return false
}
