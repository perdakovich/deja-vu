package search

import (
	"strings"
	"testing"
	"time"
)

func TestParseQueryOpsAllOperators(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)

	ops := ParseQueryOps(`role:command since:7d session:01a00feb proj:deja-vu harness:claude go test -race`, now)
	if !ops.HasOps {
		t.Fatal("expected HasOps=true")
	}
	if ops.Role != "command" {
		t.Errorf("Role = %q, want command", ops.Role)
	}
	if ops.Since != 7*24*time.Hour || ops.SinceRaw != "7d" {
		t.Errorf("Since = (%v, %q), want (168h, 7d)", ops.Since, ops.SinceRaw)
	}
	if ops.Session != "01a00feb" {
		t.Errorf("Session = %q, want 01a00feb", ops.Session)
	}
	if ops.Project != "deja-vu" || ops.AllProjects {
		t.Errorf("Project = (%q, all=%v), want (deja-vu, false)", ops.Project, ops.AllProjects)
	}
	if ops.Harness != "claude" {
		t.Errorf("Harness = %q, want claude", ops.Harness)
	}
	if ops.Query != "go test -race" {
		t.Errorf("Query = %q, want %q", ops.Query, "go test -race")
	}

	// Aliases: after:, regex:, project:*, case-insensitive keys.
	ops2 := ParseQueryOps(`AFTER:2026-10-01 project:* REGEX:"err_[0-9]+ timeout" ROLE:Edit`, now)
	if ops2.Role != "edit" {
		t.Errorf("Role = %q, want edit", ops2.Role)
	}
	if !ops2.AllProjects || ops2.Project != "" {
		t.Errorf("project:* => Project=%q AllProjects=%v, want empty/true", ops2.Project, ops2.AllProjects)
	}
	if !ops2.Regex || ops2.Query != "err_[0-9]+ timeout" {
		t.Errorf("Regex=(%v, %q), want (true, err_[0-9]+ timeout)", ops2.Regex, ops2.Query)
	}
	wantSince := now.Sub(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	if ops2.Since != wantSince {
		t.Errorf("after:2026-10-01 Since = %v, want %v", ops2.Since, wantSince)
	}

	// Hours and weeks durations + quoted project name + backslash-led regex.
	ops3 := ParseQueryOps(`since:24h proj:"my service" re:panic:\s+nil`, now)
	if ops3.Since != 24*time.Hour {
		t.Errorf("since:24h = %v, want 24h", ops3.Since)
	}
	if ops3.Project != "my service" {
		t.Errorf("proj = %q, want %q", ops3.Project, "my service")
	}
	if !ops3.Regex || ops3.Query != `panic:\s+nil` {
		t.Errorf("re = (%v, %q), want (true, panic:\\s+nil)", ops3.Regex, ops3.Query)
	}

	opsRegexEsc := ParseQueryOps(`role:command re:\d{4}-\d{2}-\d{2}`, now)
	if !opsRegexEsc.Regex || opsRegexEsc.Role != "command" || opsRegexEsc.Query != `\d{4}-\d{2}-\d{2}` {
		t.Errorf("backslash-led regex = %+v", opsRegexEsc)
	}

	// Future date stays active (>= 1ns), never drops to 0.
	opsFuture := ParseQueryOps(`after:2099-01-01 pool`, now)
	if opsFuture.Since <= 0 || opsFuture.Query != "pool" {
		t.Errorf("future date Since=%v Query=%q, want >0 and pool", opsFuture.Since, opsFuture.Query)
	}
}

func TestParseQueryOpsProtectsLiteralsCodeAndURLs(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		in   string
	}{
		{name: "double_quoted_op", in: `"role:command" "since:7d" "proj:*" "topic:foo"`},
		{name: "single_quoted_op", in: `'role:edit' 'session:abc' 'topic:bar'`},
		{name: "backtick_topic_op", in: "`topic:deja` `topic:deja-vu`"},
		{name: "urls", in: `http://127.0.0.1:8090/v1 https://example.com/a file:///tmp/x session://foo topic://deja`},
		{name: "host_port", in: `127.0.0.1:8090 localhost:8788 [::1]:8788`},
		{name: "cpp_rust_double_colon", in: `std::role::foo role::command session::id proj::bar topic::deja`},
		{name: "go_struct_tags_backtick", in: "`json:\"role:command\"` `yaml:\"since:7d\"`"},
		{name: "go_struct_tags_bare", in: `json:"role:command" db:"session:abc"`},
		{name: "windows_paths", in: `C:\Users\dev\role:test D:/work/project`},
		{name: "unknown_role_in_rbac", in: `role:admin role:owner`},
		{name: "invalid_since_text", in: `since:yesterday after:nil since:-5d since:0d`},
		{name: "empty_values", in: `role: since: proj: re: session: harness: topic:`},
		{name: "invalid_topic_tokens", in: `topic:-bad topic:_bad topic:a/b topic:foo.bar topic:foo:bar`},
		{name: "oversized_topic_token", in: "topic:" + strings.Repeat("a", 65)},
		{name: "qualified_identifiers", in: `cfg.role:command pkg/proj:foo cfg.topic:deja`},
		{name: "unclosed_quote_value", in: `re:"unclosed`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops := ParseQueryOps(tc.in, now)
			if ops.HasOps {
				t.Errorf("ParseQueryOps(%q) falsely parsed op: %+v", tc.in, ops)
			}
			if ops.Query != tc.in {
				t.Errorf("ParseQueryOps(%q).Query = %q, want %q", tc.in, ops.Query, tc.in)
			}
		})
	}
}

func TestQueryOpsApplyToOptionsRespectsExplicitFlags(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	ops := ParseQueryOps(`role:command since:7d proj:inline harness:codex session:s1 retry`, now)

	// Empty options inherit all inline ops.
	o := Options{}
	ops.ApplyToOptions(&o)
	if o.Query != "retry" || o.Role != "command" || o.Since != 7*24*time.Hour || o.Project != "inline" || o.Harness != "codex" || o.Session != "s1" {
		t.Fatalf("ApplyToOptions into empty = %+v", o)
	}

	// Explicit flags win over inline ops.
	o2 := Options{Role: "edit", Since: 24 * time.Hour, Project: "explicit", Harness: "claude", Session: "s2"}
	ops.ApplyToOptions(&o2)
	if o2.Query != "retry" || o2.Role != "edit" || o2.Since != 24*time.Hour || o2.Project != "explicit" || o2.Harness != "claude" || o2.Session != "s2" {
		t.Fatalf("ApplyToOptions clobbered explicit flags: %+v", o2)
	}
}

func TestParseQueryOpsPreservesMultibyteUTF8Runes(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	// Multi-byte UTF-8 runes containing continuation bytes 0xA0 (U+00A0 NBSP) or
	// 0x85 (U+0085 NEL) — e.g. Cyrillic 'Р' (D0 A0), 'Ѕ' (D0 85), Latin 'Å' (C3 85),
	// 'à' (C3 A0), CJK '造' (E9 80 A0) — must decode as full runes and never split mid-rune.
	cases := []struct {
		raw      string
		wantQ    string
		wantRole string
		wantAll  bool
	}{
		{
			raw:      "role:command Работа над ошибкой",
			wantQ:    "Работа над ошибкой",
			wantRole: "command",
		},
		{
			raw:      "Å role:user",
			wantQ:    "Å",
			wantRole: "user",
		},
		{
			raw:   "Ångström à la carte Ѕ",
			wantQ: "Ångström à la carte Ѕ",
		},
		{
			raw:     "构造 proj:*",
			wantQ:   "构造",
			wantAll: true,
		},
		{
			raw:      "role:edit\u00a0Работа",
			wantQ:    "Работа",
			wantRole: "edit",
		},
	}
	for _, tc := range cases {
		got := ParseQueryOps(tc.raw, now)
		if got.Query != tc.wantQ || got.Role != tc.wantRole || got.AllProjects != tc.wantAll {
			t.Errorf("ParseQueryOps(%q) = {Query:%q Role:%q AllProjects:%v}, want {Query:%q Role:%q AllProjects:%v}",
				tc.raw, got.Query, got.Role, got.AllProjects, tc.wantQ, tc.wantRole, tc.wantAll)
		}
	}
}

func TestParseQueryOpsTopicOperatorAndCrossRepoWidening(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		raw         string
		wantTopic   string
		wantQuery   string
		wantProj    string
		wantAllProj bool
	}{
		{
			name:        "bare_topic",
			raw:         "topic:deja",
			wantTopic:   "deja",
			wantQuery:   "",
			wantAllProj: true,
		},
		{
			name:        "topic_hyphenated_with_query",
			raw:         "topic:deja-vu strongLexical rerank",
			wantTopic:   "deja-vu",
			wantQuery:   "strongLexical rerank",
			wantAllProj: true,
		},
		{
			name:        "topic_god_thread_and_uppercase",
			raw:         "TOPIC:Browser tab focus",
			wantTopic:   "browser",
			wantQuery:   "tab focus",
			wantAllProj: true,
		},
		{
			name:        "topic_underscore_and_max_64_chars",
			raw:         "topic:god_thread " + "extra",
			wantTopic:   "god_thread",
			wantQuery:   "extra",
			wantAllProj: true,
		},
		{
			name:        "topic_max_length_64",
			raw:         "topic:" + strings.Repeat("x", 64),
			wantTopic:   strings.Repeat("x", 64),
			wantQuery:   "",
			wantAllProj: true,
		},
		{
			name:        "explicit_proj_after_topic_honored",
			raw:         "topic:deja proj:beanp strongLexical",
			wantTopic:   "deja",
			wantQuery:   "strongLexical",
			wantProj:    "beanp",
			wantAllProj: false,
		},
		{
			name:        "explicit_proj_before_topic_honored",
			raw:         "project:beanp topic:deja strongLexical",
			wantTopic:   "deja",
			wantQuery:   "strongLexical",
			wantProj:    "beanp",
			wantAllProj: false,
		},
		{
			name:        "explicit_proj_star_with_topic",
			raw:         "proj:* topic:god-thread",
			wantTopic:   "god-thread",
			wantQuery:   "",
			wantProj:    "",
			wantAllProj: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops := ParseQueryOps(tc.raw, now)
			if !ops.HasOps {
				t.Fatalf("ParseQueryOps(%q): expected HasOps=true", tc.raw)
			}
			if ops.Topic != tc.wantTopic {
				t.Errorf("Topic = %q, want %q", ops.Topic, tc.wantTopic)
			}
			if ops.Query != tc.wantQuery {
				t.Errorf("Query = %q, want %q", ops.Query, tc.wantQuery)
			}
			if ops.Project != tc.wantProj {
				t.Errorf("Project = %q, want %q", ops.Project, tc.wantProj)
			}
			if ops.AllProjects != tc.wantAllProj {
				t.Errorf("AllProjects = %v, want %v", ops.AllProjects, tc.wantAllProj)
			}
		})
	}

	// ApplyToOptions copies Topic and respects explicit Topic/Project flags.
	ops := ParseQueryOps("topic:deja rerank", now)
	var o Options
	ops.ApplyToOptions(&o)
	if o.Topic != "deja" || o.Query != "rerank" {
		t.Fatalf("ApplyToOptions = %+v, want Topic=deja Query=rerank", o)
	}
	oExplicit := Options{Topic: "browser", Project: "beanp"}
	ops.ApplyToOptions(&oExplicit)
	if oExplicit.Topic != "browser" || oExplicit.Project != "beanp" {
		t.Fatalf("ApplyToOptions clobbered explicit fields: %+v", oExplicit)
	}
}

func TestParseQueryOpsPreservesORDisjunctionsWithOperators(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	ops := ParseQueryOps(`proj:deja-vu role:dialogue since:7d harness:claude "StoreRead" OR "ExcludedHarnesses"`, now)
	if !ops.HasOps || ops.Project != "deja-vu" || ops.Role != "dialogue" || ops.Harness != "claude" || ops.Since != 7*24*time.Hour {
		t.Fatalf("ParseQueryOps ops = %+v", ops)
	}
	if ops.Query != `"StoreRead" OR "ExcludedHarnesses"` {
		t.Fatalf("Query = %q, want %q", ops.Query, `"StoreRead" OR "ExcludedHarnesses"`)
	}

	opsTopic := ParseQueryOps(`topic:deja (StoreRead OR ExcludedHarnesses) policy`, now)
	if !opsTopic.HasOps || opsTopic.Topic != "deja" || !opsTopic.AllProjects {
		t.Fatalf("topic OR ops = %+v", opsTopic)
	}
	if opsTopic.Query != `(StoreRead OR ExcludedHarnesses) policy` {
		t.Fatalf("topic OR Query = %q", opsTopic.Query)
	}
}
