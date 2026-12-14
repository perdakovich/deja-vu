package query

import (
	"reflect"
	"slices"
	"sort"
	"testing"
	"time"
)

func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

func TestTokens(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"Hello, WORLD hello", []string{"hello", "world"}},
		{"  spaced   out  ", []string{"spaced", "out"}},
		{"a I x", nil}, // every token is a single rune, all dropped
		{"(rate) [limit].", []string{"rate", "limit"}},
		{"", nil},
		{"Dup dup DUP", []string{"dup"}}, // lowercase + dedupe
	}
	for _, c := range cases {
		got := Tokens(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("Tokens(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestTokensDropsShortAndDedupes(t *testing.T) {
	got := Tokens("go go a to")
	// "a" is one rune -> dropped; "go" deduped; "to" kept (2 runes).
	if !reflect.DeepEqual(got, []string{"go", "to"}) {
		t.Fatalf("Tokens = %v", got)
	}
}

func TestQueryPartsStripsStopWords(t *testing.T) {
	terms, phrases := QueryParts("the quick brown fox")
	if len(phrases) != 0 {
		t.Fatalf("phrases = %v, want none", phrases)
	}
	want := []string{"brown", "fox", "quick"}
	if !reflect.DeepEqual(sortedCopy(terms), want) {
		t.Fatalf("terms = %v, want %v", terms, want)
	}
}

func TestQueryPartsAllStopWordsKept(t *testing.T) {
	// When every term is a stop word, withoutStopWords keeps them rather than
	// returning nothing to search for.
	terms, _ := QueryParts("the and of")
	if len(terms) == 0 {
		t.Fatal("all-stopword query returned no terms")
	}
}

func TestQueryPartsPhrase(t *testing.T) {
	terms, phrases := QueryParts(`find "rate limit" bug`)
	if !reflect.DeepEqual(phrases, []string{"rate limit"}) {
		t.Fatalf("phrases = %v", phrases)
	}
	// The phrase's own words also join the term set.
	for _, w := range []string{"find", "bug", "rate", "limit"} {
		if !contains(terms, w) {
			t.Fatalf("terms %v missing %q", terms, w)
		}
	}
}

func TestQueryPartsEmptyPhraseIgnored(t *testing.T) {
	// A quote pair with no letter or digit is not a phrase.
	_, phrases := QueryParts(`alpha "   " beta`)
	if len(phrases) != 0 {
		t.Fatalf("phrases = %v, want none", phrases)
	}
}

func TestQueryPartsUnterminatedQuote(t *testing.T) {
	// An unfinished quote falls back to plain tokenisation, no phrases.
	terms, phrases := QueryParts(`foo "bar`)
	if len(phrases) != 0 {
		t.Fatalf("phrases = %v, want none", phrases)
	}
	if !contains(terms, "foo") || !contains(terms, "bar") {
		t.Fatalf("terms = %v, want foo and bar", terms)
	}
}

func TestMatchesQuery(t *testing.T) {
	if !MatchesQuery("The rate limiter fired again", "rate limiter") {
		t.Error("expected match on both terms")
	}
	if MatchesQuery("only the rate here", "rate limiter") {
		t.Error("missing term should not match")
	}
	if MatchesQuery("anything", "") {
		t.Error("empty query should match nothing")
	}
}

func TestMatchesPartsPhrase(t *testing.T) {
	if !MatchesParts("hit the rate limit today", nil, []string{"rate limit"}, nil) {
		t.Error("phrase present should match")
	}
	if MatchesParts("rate then limit", nil, []string{"rate limit"}, nil) {
		t.Error("split phrase should not match")
	}
}

func TestMatchesPartsVariants(t *testing.T) {
	variants := map[string][]string{"colour": {"color"}}
	if !MatchesParts("the color is red", []string{"colour"}, nil, variants) {
		t.Error("variant should satisfy the term")
	}
}

func TestMatchesPartsEmptyIsFalse(t *testing.T) {
	if MatchesParts("some text", nil, nil, nil) {
		t.Error("no terms and no phrases should not match")
	}
}

func TestIsStopWord(t *testing.T) {
	for _, w := range []string{"the", "and", "что", "делай"} {
		if !IsStopWord(w) {
			t.Errorf("%q should be a stop word", w)
		}
	}
	for _, w := range []string{"rate", "limiter", "deja"} {
		if IsStopWord(w) {
			t.Errorf("%q should not be a stop word", w)
		}
	}
}

func contains(s []string, v string) bool {
	return slices.Contains(s, v)
}

func TestOptionsClockHonoursNowAndDejaNowEnv(t *testing.T) {
	explicit := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	if got := (Options{Now: explicit}).Clock(); !got.Equal(explicit) {
		t.Fatalf("explicit Now = %v, want %v", got, explicit)
	}
	t.Setenv("DEJA_NOW", "2026-10-19T08:30:00Z")
	if got := (Options{}).Clock(); !got.Equal(time.Date(2026, 10, 19, 8, 30, 0, 0, time.UTC)) {
		t.Fatalf("RFC3339 DEJA_NOW = %v", got)
	}
	t.Setenv("DEJA_NOW", "2026-10-19")
	if got := (Options{}).Clock(); !got.Equal(time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("YYYY-MM-DD DEJA_NOW = %v", got)
	}
	t.Setenv("DEJA_NOW", "1760832000")
	if got := (Options{}).Clock(); got.Unix() != 1760832000 {
		t.Fatalf("unix DEJA_NOW = %v", got)
	}
	t.Setenv("DEJA_NOW", "not-a-timestamp")
	if got := (Options{}).Clock(); got.IsZero() {
		t.Fatal("invalid DEJA_NOW returned zero time")
	}
}

func TestProjectInScopeAndStrict(t *testing.T) {
	if ProjectInScope("acme/api", "") || LowerProjectInScope("acme/api", "") || ProjectInScopeStrict("acme/api", "") {
		t.Fatal("empty want matched")
	}
	if !ProjectInScope("Acme/API", "acme/api") {
		t.Fatal("exact match failed")
	}
	if ProjectInScope("acme/api", "api") {
		t.Fatal("bare basename matched local project")
	}
	if !ProjectInScope("imported:acme/api", "api") {
		t.Fatal("bare basename did not match imported project")
	}
	if !ProjectInScope("work/acme/api", "acme/api") {
		t.Fatal("multi-segment suffix did not match local project")
	}
	if !ProjectInScopeStrict("imported:acme/api", "acme/api") {
		t.Fatal("strict exact match failed")
	}
	if ProjectInScopeStrict("imported:acme/api", "api") {
		t.Fatal("strict mode allowed bare basename on imported project")
	}
	if !ProjectInScopeStrict("imported:work/acme/api", "acme/api") {
		t.Fatal("strict mode rejected multi-segment suffix")
	}
	if !EndsWithSegment(`work\acme\api`, "api") || EndsWithSegment("work/acme/api", "other") {
		t.Fatal("EndsWithSegment mismatch")
	}
}

// MatchesQuery applies the text-level part of the query. Index candidates
// use this too, so phrase verification is shared by every search frontend.
func MatchesQuery(text, q string) bool {
	terms, phrases := QueryParts(q)
	return MatchesParts(text, terms, phrases, nil)
}

func TestORClausesParsingAndSafety(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "simple_two_terms",
			in:   "foo OR bar",
			want: []string{"foo", "bar"},
		},
		{
			name: "quoted_phrases",
			in:   `"StoreRead" OR "ExcludedHarnesses"`,
			want: []string{`"StoreRead"`, `"ExcludedHarnesses"`},
		},
		{
			name: "multi_word_clauses",
			in:   `term1 OR term2 commonTerm`,
			want: []string{"term1", "term2 commonTerm"},
		},
		{
			name: "three_clauses",
			in:   `alpha OR beta OR gamma`,
			want: []string{"alpha", "beta", "gamma"},
		},
		{
			name: "paren_group_distribution",
			in:   `(StoreRead OR ExcludedHarnesses) policy`,
			want: []string{"StoreRead policy", "ExcludedHarnesses policy"},
		},
		{
			name: "trailing_paren_group",
			in:   `policy (StoreRead OR ExcludedHarnesses)`,
			want: []string{"policy StoreRead", "policy ExcludedHarnesses"},
		},
		{
			name: "apostrophes_not_quotes",
			in:   `user's OR admin's`,
			want: []string{"user's", "admin's"},
		},
		{
			name: "lowercase_or_in_prose_not_split",
			in:   `yes or no`,
			want: nil,
		},
		{
			name: "mixed_case_Or_not_split",
			in:   `foo Or bar`,
			want: nil,
		},
		{
			name: "quoted_OR_not_split",
			in:   `"foo OR bar"`,
			want: nil,
		},
		{
			name: "single_quoted_OR_not_split",
			in:   `'foo OR bar'`,
			want: nil,
		},
		{
			name: "backtick_OR_not_split",
			in:   "`foo OR bar`",
			want: nil,
		},
		{
			name: "word_containing_OR_not_split",
			in:   `ORDER BY created`,
			want: nil,
		},
		{
			name: "leading_OR_only_one_clause",
			in:   `OR foo`,
			want: nil,
		},
		{
			name: "trailing_OR_only_one_clause",
			in:   `foo OR`,
			want: nil,
		},
		{
			name: "duplicate_clauses_collapsed",
			in:   `StoreRead OR storeread`,
			want: nil,
		},
		{
			name: "stopword_only_branch_dropped",
			in:   `StoreRead OR the`,
			want: nil,
		},
		{
			name: "unclosed_quote_falls_back",
			in:   `foo OR "bar`,
			want: nil,
		},
		{
			name: "capped_at_maxORClauses",
			in:   `c1 OR c2 OR c3 OR c4 OR c5 OR c6 OR c7 OR c8 OR c9 OR c10`,
			want: []string{"c1", "c2", "c3", "c4", "c5", "c6", "c7", "c8"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SplitORClauses(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("SplitORClauses(%q) = %#v, want %#v", tc.in, got, tc.want)
			}
			wantDisj := len(tc.want) >= 2
			if IsDisjunction(tc.in) != wantDisj {
				t.Errorf("IsDisjunction(%q) = %v, want %v", tc.in, IsDisjunction(tc.in), wantDisj)
			}
		})
	}
}

func TestMatchesClauses(t *testing.T) {
	clauses := ORClauses(`"StoreRead" OR "ExcludedHarnesses"`)
	if len(clauses) != 2 {
		t.Fatalf("len(clauses) = %d, want 2", len(clauses))
	}
	if !MatchesClauses("calling StoreRead on snapshot", clauses, nil) {
		t.Error("expected first clause to match")
	}
	if !MatchesClauses("respecting ExcludedHarnesses config", clauses, nil) {
		t.Error("expected second clause to match")
	}
	if MatchesClauses("completely unrelated text", clauses, nil) {
		t.Error("unrelated text should not match")
	}
}
