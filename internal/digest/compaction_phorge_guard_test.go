package digest

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func TestExtractCarryPhorgeMonograms(t *testing.T) {
	t.Run("opens and carries T*/D*/P* across compactions", func(t *testing.T) {
		msgs := carryEv(
			"u", "check active Phorge items",
			"a", "T318 is still open and waiting for review.\nD42 needs review before landing.\nP105 is pending cleanup.",
		)
		got := ExtractCarry(msgs, nil)
		if len(got) != 3 {
			t.Fatalf("ExtractCarry got %d items (%+v), want 3", len(got), got)
		}
		keys := map[string]bool{}
		for _, item := range got {
			if item.Kind != carryOpen {
				t.Errorf("unexpected kind %q for %+v", item.Kind, item)
			}
			keys[item.Key] = true
		}
		for _, wantKey := range []string{"T318", "D42", "P105"} {
			if !keys[wantKey] {
				t.Errorf("missing carried Phorge key %q in %+v", wantKey, got)
			}
		}

		// Carry forward into next compaction when untouched; close D42 via moz-phab land.
		next := ExtractCarry(carryEv("u", "continue", "t", "$ moz-phab land D42"), got)
		nextKeys := map[string]bool{}
		for _, item := range next {
			nextKeys[item.Key] = true
		}
		if !nextKeys["T318"] || !nextKeys["P105"] || nextKeys["D42"] {
			t.Fatalf("after landing D42, got keys %v (%+v), want T318 and P105 only", nextKeys, next)
		}
	})

	t.Run("closes Phorge monograms via commands, assistant text, user text, and linked diffs", func(t *testing.T) {
		cases := []struct {
			name string
			msgs []model.Message
			prev []model.ContextCarry
			want []carryWant
		}{
			{
				name: "phabfive resolve command closes T318",
				msgs: carryEv("u", "go", "a", "T318 is still open: parser guard.", "t", "$ phabfive maniphest edit T318 --status=resolved"),
				want: nil,
			},
			{
				name: "phorgectl close command closes carried T318",
				msgs: carryEv("u", "go", "t", "$ phorgectl close T318"),
				prev: []model.ContextCarry{{Kind: carryOpen, Key: "T318", Text: "T318 is still open."}},
				want: nil,
			},
			{
				name: "moz-phab abandon closes D42",
				msgs: carryEv("u", "go", "a", "D42 in review for cache change.", "t", "$ moz-phab abandon D42"),
				want: nil,
			},
			{
				name: "assistant resolved text closes T318 while keeping D42",
				msgs: carryEv("u", "go", "a", "T318 is still open, D42 needs review.", "a", "T318 resolved."),
				want: []carryWant{{carryOpen, "T318 is still open, D42 needs review."}},
			},
			{
				name: "user closed T318 does not close GitHub #318",
				msgs: carryEv("u", "closed T318", "a", "Continuing."),
				prev: []model.ContextCarry{
					{Kind: carryOpen, Key: "T318", Text: "T318 is still open."},
					{Kind: carryOpen, Key: "#318", Text: "PR #318 ждёт ревью мейнтейнера."},
				},
				want: []carryWant{{carryOpen, "PR #318 ждёт ревью мейнтейнера."}},
			},
			{
				name: "D42 fixes T318 closes T318 when D42 lands",
				msgs: carryEv("u", "go", "a", "T318 is still open: needs guard.", "a", "D42 fixes T318.", "a", "D42 landed in main."),
				want: nil,
			},
			{
				name: "paired T318 and D42 closes T318 when D42 lands",
				msgs: carryEv("u", "go", "a", "Opened T318 and D42, needs review.", "t", "$ arc land D42"),
				want: nil,
			},
			{
				name: "parenthetical D42 (T318 + T319) closes both tasks when D42 lands",
				msgs: carryEv("u", "go", "a", "T318 is still open.", "a", "D42 (T318 + T319) needs review.", "a", "D42 landed."),
				want: nil,
			},
			{
				name: "recheck referencing T318 drops once T318 is resolved",
				msgs: carryEv("u", "go", "a", "Will recheck T318 tomorrow after deploy.", "a", "T318 resolved."),
				want: nil,
			},
			{
				name: "carried recheck for T3 does not falsely match T318",
				msgs: carryEv("u", "go", "a", "Working on T318 right now."),
				prev: []model.ContextCarry{{Kind: carryRecheck, Text: "Will recheck T3 tomorrow on staging."}},
				want: []carryWant{{carryRecheck, "Will recheck T3 tomorrow on staging."}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := carryGot(ExtractCarry(tc.msgs, tc.prev))
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("got %#v, want %#v", got, tc.want)
				}
			})
		}
	})

	t.Run("carryLine prepends truncated Phorge key", func(t *testing.T) {
		c := model.ContextCarry{
			Kind: carryOpen,
			Key:  "T318,D42",
			Text: strings.Repeat("long description detail ", 15) + "T318 and D42 waiting for review",
		}
		line := carryLine(c)
		if !strings.HasPrefix(line, "- [open] T318 D42 ") {
			t.Fatalf("carryLine = %q, want missing Phorge keys prepended", line)
		}
	})
}

func TestExtractCarryPhorgeExclusions(t *testing.T) {
	nonMatches := []struct {
		name string
		text string
	}{
		{"ISO timestamp full", "Event at 2026-12-13T14:17:13Z is still open for inspection."},
		{"bare clock T-time", "Window T14:17:13Z is pending sync."},
		{"short clock T-time", "Job T09:30 waiting on cron."},
		{"lowercase hex hash", "Commit deadbeef and a1b2c3d4 waiting for deploy."},
		{"0x hex literal", "Address 0xD42 is blocked on memory fence."},
		{"hex with suffix letter", "Token D42F is pending rotation."},
		{"hex with prefix digit", "Frame 3D42A is still open."},
		{"uppercase UUID segment", "Trace A1B2C3D4-D123-4567-89AB-CDEF01234567 is pending."},
		{"commit hash starting with D", "Investigating commit D123456 is still open."},
		{"priority P0", "P0 outage is still open."},
		{"priority P1", "P1 bug waiting for triage."},
		{"priority P2", "P2 cleanup is pending."},
		{"priority P3", "P3 polish deferred to backlog."},
		{"transmute turn suffix", "Fork gem01@T5 is pending verification."},
		{"historical reference task", "Fixed in task T318, remaining cleanup."},
		{"historical reference diff", "Added in diff D42, waiting on docs."},
	}
	for _, tc := range nonMatches {
		t.Run(tc.name, func(t *testing.T) {
			got := ExtractCarry(carryEv("u", "go", "a", tc.text), nil)
			for _, item := range got {
				if item.Kind == carryOpen {
					t.Errorf("%q unexpectedly opened carry item: %+v", tc.text, item)
				}
			}
		})
	}
}

func TestExtractCarryNewestFirstDeadEnds(t *testing.T) {
	t.Run("ignores trivial CLI typos and keeps newest substantive dead ends", func(t *testing.T) {
		msgs := []model.Message{
			{Role: "user", Text: "fix worker deadlock and cache contention"},
			// 6 old trivial CLI typos/syntax errors that must NOT burn dead-end slots.
			{Role: sources.RoleCommand, Text: "$ gti status → exit 127"},
			{Role: sources.RoleToolOutput, Text: "bash: gti: command not found"},
			{Role: sources.RoleCommand, Text: "$ go test -coumt=1 ./... → exit 2"},
			{Role: sources.RoleToolOutput, Text: "flag provided but not defined: -coumt"},
			{Role: sources.RoleCommand, Text: "$ rg --bogus foo → exit 2"},
			{Role: sources.RoleToolOutput, Text: "error: unknown flag --bogus"},
			{Role: sources.RoleCommand, Text: "$ bash -c 'if true' → exit 2"},
			{Role: sources.RoleToolOutput, Text: "bash: -c: line 1: syntax error near unexpected token `eof'"},
			{Role: sources.RoleCommand, Text: "$ cat nope.txt → exit 1"},
			{Role: sources.RoleToolOutput, Text: "cat: nope.txt: No such file or directory"},
			{Role: sources.RoleCommand, Text: "$ git commit --badopt → exit 129"},
			{Role: sources.RoleToolOutput, Text: "usage: git commit [<options>] [--] <pathspec>..."},
			// Substantive dead end 1: older explicit abandoned approach.
			{Role: "assistant", Text: "Abandoned the advisory file lock approach because NFS mounts stall fcntl."},
			// Substantive dead end 2: reverted edit.
			{Role: sources.RoleEdit, Text: "internal/pool/ring.go\n-old\n+new"},
			{Role: sources.RoleCommand, Text: "$ git checkout -- internal/pool/ring.go → exit 0"},
			// Substantive dead end 3: repeated non-trivial command failure (3x).
			{Role: sources.RoleCommand, Text: "$ go test ./internal/pool/... -run TestCheckout → exit 1"},
			{Role: sources.RoleToolOutput, Text: "--- FAIL: TestCheckout (0.04s)\npanic: send on closed channel"},
			{Role: sources.RoleCommand, Text: "$ go test ./internal/pool/... -run TestCheckout → exit 1"},
			{Role: sources.RoleToolOutput, Text: "--- FAIL: TestCheckout (0.05s)\npanic: send on closed channel"},
			{Role: sources.RoleCommand, Text: "$ go test ./internal/pool/... -run TestCheckout → exit 1"},
			{Role: sources.RoleToolOutput, Text: "--- FAIL: TestCheckout (0.03s)\npanic: send on closed channel"},
			// Substantive dead end 4 (newest): explicit dead-end conclusion.
			{Role: "assistant", Text: "Dead end: mmap ring buffer failed because MADV_DONTNEED invalidated shared pointers."},
		}

		got := ExtractCarry(msgs, nil)
		var verdicts []string
		for _, item := range got {
			if item.Kind == carryVerdictK {
				verdicts = append(verdicts, item.Text)
			}
		}
		if len(verdicts) != 4 {
			t.Fatalf("got %d verdict/dead-end carry items (%#v), want 4", len(verdicts), verdicts)
		}
		for _, v := range verdicts {
			for _, typo := range []string{"command not found", "-coumt", "--bogus", "syntax error", "nope.txt", "usage: git"} {
				if strings.Contains(v, typo) {
					t.Errorf("trivial CLI typo %q leaked into carry: %q", typo, v)
				}
			}
		}
		// Newest-first ordering check: mmap dead-end -> repeated 3x failure -> reverted ring.go -> older NFS lock.
		if !strings.Contains(verdicts[0], "mmap ring buffer") {
			t.Errorf("verdicts[0] = %q, want newest mmap dead-end first", verdicts[0])
		}
		if !strings.Contains(verdicts[1], "Repeated failure (3x)") || !strings.Contains(verdicts[1], "TestCheckout") {
			t.Errorf("verdicts[1] = %q, want repeated TestCheckout failure second", verdicts[1])
		}
		if !strings.Contains(verdicts[2], "Reverted edit to internal/pool/ring.go") {
			t.Errorf("verdicts[2] = %q, want reverted edit third", verdicts[2])
		}
		if !strings.Contains(verdicts[3], "advisory file lock") {
			t.Errorf("verdicts[3] = %q, want oldest substantive dead-end fourth", verdicts[3])
		}
	})

	t.Run("caps dead-end carry to newest 4 when >4 substantive dead ends exist", func(t *testing.T) {
		msgs := []model.Message{{Role: "user", Text: "investigate approaches"}}
		for i := 1; i <= 6; i++ {
			msgs = append(msgs, model.Message{
				Role: "assistant",
				Text: fmt.Sprintf("Dead end: approach #%d failed because worker queue stalled under load.", i),
			})
		}
		got := ExtractCarry(msgs, nil)
		var verdicts []string
		for _, item := range got {
			if item.Kind == carryVerdictK {
				verdicts = append(verdicts, item.Text)
			}
		}
		if len(verdicts) != carryMaxVerdicts {
			t.Fatalf("got %d verdicts, want %d: %#v", len(verdicts), carryMaxVerdicts, verdicts)
		}
		if !strings.Contains(verdicts[0], "approach #6") || !strings.Contains(verdicts[3], "approach #3") {
			t.Fatalf("expected newest 4 (#6..#3), got %#v", verdicts)
		}
	})

	t.Run("helper predicates cover edge cases cleanly", func(t *testing.T) {
		if !IsTrivialCLIError("flag provided but not defined: -foo") || !IsTrivialCLIError("bash: jq: command not found") {
			t.Error("expected trivial CLI errors to classify true")
		}
		if IsTrivialCLIError("--- FAIL: TestParser (0.01s)") || IsTrivialCLIError("panic: runtime error: nil pointer") {
			t.Error("substantive test/runtime failures must not classify as trivial CLI errors")
		}
		if IsExplicitDeadEnd("If the cache approach failed, we would switch.") ||
			IsExplicitDeadEnd("Did we abandon the cache approach?") ||
			IsExplicitDeadEnd("déjà vu: abandoned old parser — used it (deja:abc123)") {
			t.Error("conditional/question/deja citation must not classify as explicit dead end")
		}
		isRev, targets := RevertCommandTargets("$ jj restore internal/serve/cache.go")
		if !isRev || !reflect.DeepEqual(targets, []string{"internal/serve/cache.go"}) {
			t.Fatalf("RevertCommandTargets(jj restore) = (%v, %v), want (true, [internal/serve/cache.go])", isRev, targets)
		}
	})
}

func TestStandingRulesConditionalGuardsAndNumericConstraints(t *testing.T) {
	t.Run("extracts conditional guards and numeric/version/port constraints verbatim", func(t *testing.T) {
		cases := []string{
			"Keep kid header active UNLESS X-Client-Gen >= 2 is present.",
			"Allow requests ONLY IF payload <= 100 KB.",
			"Bind only to :8765 EXCEPT during local integration tests.",
			"Keep kid header active, except when X-Client-Gen >= 2 is present.",
			"Workers MUST NOT open > 100 connections on :8765.",
			"NEVER downgrade protobuf below 1.4.2.",
			"IF retry count >= 3, abort and return an error.",
			"Pin protobuf to 1.4.2.",
			"Keep batch size <= 100.",
		}
		for _, sentence := range cases {
			rules := ExtractStandingRules(rulesSession(sentence), nil)
			if len(rules) != 1 || rules[0].Text != sentence {
				t.Errorf("ExtractStandingRules(%q) = %+v, want exact verbatim single rule", sentence, rules)
			}
		}
	})

	t.Run("skips non-rule questions and casual prose with if/except/numbers", func(t *testing.T) {
		nonRules := []string{
			"I wonder if version 1.4.2 is installed?",
			"Let me know if you want to check :8765.",
			"Everything worked except one typo yesterday.",
			"Measured latency 0.9s on 48 tasks.",
			"We tested version 1.4.2 yesterday and saw 12 hits.",
		}
		for _, turn := range nonRules {
			if rules := ExtractStandingRules(rulesSession(turn), nil); len(rules) != 0 {
				t.Errorf("non-rule %q extracted unwanted rules: %+v", turn, rules)
			}
		}
	})

	t.Run("boosts conditional guards and numeric constraints ahead of generic prose over cap", func(t *testing.T) {
		turns := []string{
			"Always write clean commit messages for every change.",
			"Prefer small focused helpers in new packages.",
			"Make sure comments explain why rather than what.",
			"Always run formatting before pushing commits.",
			"Prefer table-driven tests for parser changes.",
			"Make sure docs stay aligned with CLI flags.",
			"Always check error returns explicitly.",
			"Prefer standard library helpers over third-party code.",
			"Always clean up temporary files after runs.",
			// Critical conditional guards & exact numeric/version/port constraints arriving AFTER 9 generic rules:
			"Keep kid header active UNLESS X-Client-Gen >= 2 is present.",
			"Workers MUST NOT open > 100 connections on :8765.",
			"ONLY IF retry count >= 3 should fallback engage on 1.4.2.",
			"Bind proxy on :8765 EXCEPT during local integration tests.",
		}
		rules := ExtractStandingRules(rulesSession(turns...), nil)
		if len(rules) > standingRulesMax {
			t.Fatalf("len(rules) = %d, want <= %d", len(rules), standingRulesMax)
		}
		texts := make([]string, len(rules))
		for i, r := range rules {
			texts[i] = r.Text
		}
		joined := strings.Join(texts, "\n")
		for _, mustKeep := range []string{
			"Keep kid header active UNLESS X-Client-Gen >= 2 is present.",
			"Workers MUST NOT open > 100 connections on :8765.",
			"ONLY IF retry count >= 3 should fallback engage on 1.4.2.",
			"Bind proxy on :8765 EXCEPT during local integration tests.",
		} {
			if !strings.Contains(joined, mustKeep) {
				t.Errorf("guard/numeric rule dropped under cap: missing %q in:\n%s", mustKeep, joined)
			}
		}
	})

	t.Run("render tight budget preserves conditional guards and numeric constraints first", func(t *testing.T) {
		now := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
		c := model.CompactionContext{
			Objective: model.ContextFact{Text: "Update relay auth headers."},
			Freshness: model.RepositoryFreshness{Head: "abc123456789", Branch: "main", WorktreeState: "clean", CheckedAt: now},
			Rules: []model.ContextFact{
				{Text: "Always write clean commit messages and keep helper names clear across packages."},
				{Text: "Prefer small focused functions and avoid unnecessary abstractions in new files."},
				{Text: "Make sure comments explain why rather than restating what the code already says."},
				{Text: "Keep kid header active UNLESS X-Client-Gen >= 2 is present on :8765 (v1.4.2)."},
			},
		}
		// Tight budget fits header + freshness + rules header + 1 rule, NOT all 4.
		out := RenderCompactionContext(c, 460)
		if !strings.Contains(out, "UNLESS X-Client-Gen >= 2") || !strings.Contains(out, ":8765") || !strings.Contains(out, "1.4.2") {
			t.Fatalf("tight render budget dropped conditional guard/numeric rule:\n%s", out)
		}
		if strings.Contains(out, "Always write clean commit messages") {
			t.Fatalf("generic rule should have been omitted before guard rule under tight budget:\n%s", out)
		}
	})
}
