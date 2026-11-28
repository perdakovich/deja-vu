package search

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBraceSymbolEndLineSkipsStringsRunesRawStringsAndComments(t *testing.T) {
	tests := []struct {
		name      string
		lines     []string
		startIdx  int
		wantEnd   int
	}{
		{
			name: "go switch with rune brace literals",
			lines: []string{
				"func declBodyBraceIndex(s string) int {",
				"\tfor i, r := range s {",
				"\t\tswitch r {",
				"\t\tcase '{':",
				"\t\t\treturn i",
				"\t\tcase '}':",
				"\t\t\treturn -1",
				"\t\tcase '\\'':",
				"\t\t\tcontinue",
				"\t\t}",
				"\t}",
				"\treturn -1",
				"}",
				"",
				"func nextFunc() {}",
			},
			startIdx: 0,
			wantEnd:  13,
		},
		{
			name: "double quoted strings with escaped quotes and unbalanced braces",
			lines: []string{
				`func fmtBraces() string {`,
				`	a := "unbalanced { in string"`,
				`	b := "escaped \" } quote { still in string"`,
				`	c := "trailing backslash \\"`,
				`	return a + b + c`,
				`}`,
				`func after() {}`,
			},
			startIdx: 0,
			wantEnd:  6,
		},
		{
			name: "multiline raw backtick string with unbalanced braces",
			lines: []string{
				"func template() string {",
				"\treturn `raw {",
				"\t\t}}}}} unbalanced across lines",
				"\t\t\\`",
				"}",
				"func unrelated() {}",
			},
			startIdx: 0,
			wantEnd:  5,
		},
		{
			name: "line comments and multiline block comments with braces",
			lines: []string{
				"func commented() int {",
				"\t// unbalanced } and } in line comment",
				"\t/* block { comment",
				"\t   with }}} and {{{ across lines",
				"\t*/",
				"\treturn 42 // trailing }",
				"}",
				"func next() {}",
			},
			startIdx: 0,
			wantEnd:  7,
		},
		{
			name: "rust multi-lifetime signature and body with char literals",
			lines: []string{
				"pub(crate) fn parse<'a, 'b>(x: &'a str, y: &'b str) -> &'a str {",
				"    let open = '{';",
				"    let close = '}';",
				"    let uni = '\\u{7b}';",
				"    let raw = r#\"unbalanced }}} in rust raw string",
				"        still raw {{{ \"#;",
				"    if x.is_empty() { y } else { x }",
				"}",
				"pub fn next() {}",
			},
			startIdx: 0,
			wantEnd:  8,
		},
		{
			name: "rust lifetime bounds and loop labels",
			lines: []string{
				"pub(super) fn scan<'a: 'b, 'b>(s: &'a str) -> &'b str where 'a: 'b {",
				"    'outer: loop {",
				"        if s.is_empty() {",
				"            break 'outer;",
				"        }",
				"        return s;",
				"    }",
				"    s",
				"}",
				"fn after() {}",
			},
			startIdx: 0,
			wantEnd:  9,
		},
		{
			name: "rust multiline signature with where clause and Allman brace",
			lines: []string{
				"pub(crate) async fn dispatch<'a, 'b, T>(",
				"    req: &'a str,",
				"    fallback: &'b str,",
				") -> Result<&'a str, T>",
				"where",
				"    T: Clone + 'static,",
				"{",
				"    let _ = (req, fallback);",
				"    Ok(req)",
				"}",
				"fn next() {}",
			},
			startIdx: 0,
			wantEnd:  10,
		},
		{
			name: "go multiline parameter signature",
			lines: []string{
				"func ProcessBatch(",
				"    ctx context.Context,",
				"    items []string,",
				") (int, error) {",
				"    return len(items), nil",
				"}",
				"func after() {}",
			},
			startIdx: 0,
			wantEnd:  6,
		},
		{
			name: "js single-quoted strings with braces and escaped apostrophes",
			lines: []string{
				"export function render(a, b) {",
				"    const s1 = 'hello {world}';",
				"    const s2 = 'it\\'s an unbalanced } brace';",
				"    const obj = { key: 'value {' };",
				"    const msg = fmt(a, 'second {');",
				"    return s1 + s2 + obj.key + msg;",
				"}",
				"export function next() {}",
			},
			startIdx: 0,
			wantEnd:  7,
		},
		{
			name: "js class with private #method",
			lines: []string{
				"export class Counter {",
				"    #count = 0;",
				"    #bump() {",
				"        this.#count++;",
				"    }",
				"}",
				"export class Next {}",
			},
			startIdx: 0,
			wantEnd:  6,
		},
		{
			name: "hash comments in shell or ruby style block",
			lines: []string{
				"function deploy() {",
				"    # comment with unbalanced }",
				"    echo ok # trailing }",
				"}",
				"function next() {}",
			},
			startIdx: 0,
			wantEnd:  4,
		},
		{
			name: "single-line declarations without braces stay single line",
			lines: []string{
				"var maxRetries = 5",
				"func next() {",
				"    return",
				"}",
			},
			startIdx: 0,
			wantEnd:  1,
		},
		{
			name: "comparison angle bracket in const does not bleed into next func",
			lines: []string{
				"const isSmall = a < b",
				"func next() {",
				"    return",
				"}",
			},
			startIdx: 0,
			wantEnd:  1,
		},
		{
			name: "semicolon terminated trait method declaration stays single line",
			lines: []string{
				"pub(crate) fn compute(&self, x: usize) -> usize;",
				"fn next() {",
				"}",
			},
			startIdx: 0,
			wantEnd:  1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := braceSymbolEndLine(tc.lines, tc.startIdx)
			if got != tc.wantEnd {
				t.Errorf("braceSymbolEndLine = %d, want %d", got, tc.wantEnd)
			}
		})
	}
}

func TestLineDeclaresSymbolRustVisibilityAndGoGenerics(t *testing.T) {
	tests := []struct {
		line   string
		symbol string
		want   bool
	}{
		// Rust visibility modifiers
		{"pub(crate) fn parse<'a, 'b>(s: &'a str) -> &'b str {", "parse", true},
		{"pub(super) fn helper() {", "helper", true},
		{"pub(crate) async fn fetch_all() {", "fetch_all", true},
		{"pub(super) async fn sync_state() {", "sync_state", true},
		{"pub(in crate::net) fn connect() {", "connect", true},
		{"pub(crate) struct Indexer<T> {", "Indexer", true},
		{"pub(crate) enum State {", "State", true},
		{"pub(crate) trait Store {", "Store", true},
		{"pub(super) struct Cache {", "Cache", true},
		{"pub(crate) unsafe fn raw_ptr() {", "raw_ptr", true},
		{"pub(crate) const fn limit() -> usize {", "limit", true},
		{"// pub(crate) fn commented_out() {", "commented_out", false},
		{"pub(crate) fn parse_other() {", "parse", false},

		// Go generic functions and generic receivers
		{"func Foo[T any](x T) T {", "Foo", true},
		{"func Map[K comparable, V any](m map[K]V) []K {", "Map", true},
		{"func (r *Repo[T]) Method(id string) error {", "Method", true},
		{"func (r *Repo[K, V]) Get(k K) (V, bool) {", "Get", true},
		{"func (r *Repo[func(int)]) Run() {", "Run", true},
		{"func (r *Repo[T]) MethodOther() {", "Method", false},
	}

	for _, tc := range tests {
		if got := lineDeclaresSymbol(tc.line, tc.symbol); got != tc.want {
			t.Errorf("lineDeclaresSymbol(%q, %q) = %v, want %v", tc.line, tc.symbol, got, tc.want)
		}
	}
}

func TestResolveSymbolLineRangeRustAndGoTrickyBodies(t *testing.T) {
	dir := t.TempDir()

	rsPath := filepath.Join(dir, "parser.rs")
	rsSrc := `use std::fmt;

pub(crate) fn parse<'a, 'b>(
    input: &'a str,
    fallback: &'b str,
) -> &'a str {
    let open = '{';
    let close = '}';
    let msg = "fake } brace in string";
    /* multi-line } comment
       with extra } braces */
    if input.is_empty() {
        fallback
    } else {
        input
    }
}

pub(super) struct NextStruct {
    field: usize,
}
`
	if err := os.WriteFile(rsPath, []byte(rsSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	start, end, ok := resolveSymbolLineRange(rsPath, "parse")
	if !ok || start != 3 || end != 17 {
		t.Fatalf("Rust parse range = (%d, %d, %v), want (3, 17, true)", start, end, ok)
	}
	start, end, ok = resolveSymbolLineRange(rsPath, "NextStruct")
	if !ok || start != 19 || end != 21 {
		t.Fatalf("Rust NextStruct range = (%d, %d, %v), want (19, 21, true)", start, end, ok)
	}

	goPath := filepath.Join(dir, "repo.go")
	goSrc := "package repo\n\nfunc (r *Repo[T]) Lookup(\n\tkey string,\n) (T, bool) {\n\tswitch key {\n\tcase \"{\":\n\t\tvar zero T\n\t\treturn zero, false\n\t}\n\tvar zero T\n\treturn zero, false\n}\n\nfunc Foo[T any](x T) T {\n\t_ = `raw {\\n} string`\n\treturn x\n}\n"
	if err := os.WriteFile(goPath, []byte(goSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	start, end, ok = resolveSymbolLineRange(goPath, "Lookup")
	if !ok || start != 3 || end != 13 {
		t.Fatalf("Go generic method Lookup range = (%d, %d, %v), want (3, 13, true)", start, end, ok)
	}
	start, end, ok = resolveSymbolLineRange(goPath, "Foo")
	if !ok || start != 15 || end != 18 {
		t.Fatalf("Go generic func Foo range = (%d, %d, %v), want (15, 18, true)", start, end, ok)
	}
}
