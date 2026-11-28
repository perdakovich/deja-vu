package index

import (
	"slices"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

func TestIsDejaCommandCoversEnvWrappersAndIgnoresArgs(t *testing.T) {
	wantTrue := []string{
		"deja show s1",
		"NO_PROXY=127.0.0.1,localhost GO_TEST=1 /home/huuh/.local/bin/deja search foo",
		"cd /work/repo && timeout 10s rtk deja ctx --project deja-vu",
		"sudo env FOO=1 deja fix --help",
		"agy-mcp call deja search_sessions",
		"python3 /home/huuh/bin/agy-mcp.py call deja ctx",
		"go run ./cmd/deja recall foo",
	}
	for _, cmd := range wantTrue {
		if !isDejaCommand(cmd) {
			t.Errorf("isDejaCommand(%q) = false, want true", cmd)
		}
	}

	wantFalse := []string{
		`grep -rn "deja" --include=*.go .`,
		"cd /home/huuh/Projects/deja-vu && go test ./...",
		`echo "deja vu"`,
		"agy-mcp call other_server list",
		"go test ./internal/index",
	}
	for _, cmd := range wantFalse {
		if isDejaCommand(cmd) {
			t.Errorf("isDejaCommand(%q) = true, want false", cmd)
		}
	}
}

func TestFixPairsRejectsDejaSelfEchoAsFailureAndRemedy(t *testing.T) {
	now := time.Now()
	// Non-env output from a deja invocation must never mine errors inside it.
	selfEcho := []model.Message{
		{Role: roleCommand, Text: "NO_PROXY=127.0.0.1 cd /repo && /usr/local/bin/deja search realBrokenSym", Time: now},
		{Role: roleToolOutput, Text: "undefined: realBrokenSym", Time: now.Add(time.Second)},
		{Role: roleCommand, Text: "brew services start foo && echo realBrokenSym", Time: now.Add(2 * time.Second)},
		{Role: roleToolOutput, Text: "started", Time: now.Add(3 * time.Second)},
	}
	if pairs := fixPairsIn(selfEcho, "antigravity:s1", "p"); len(pairs) != 0 {
		t.Fatalf("mined from deja self-echo output: %+v", pairs)
	}

	// deja as a remedy command must be skipped in favor of the actual fix.
	remedySkip := []model.Message{
		{Role: roleCommand, Text: "psql -c 'select 1'", Time: now},
		{Role: roleToolOutput, Text: "psql: connection refused on port 5432", Time: now.Add(time.Second)},
		{Role: roleCommand, Text: "agy-mcp call deja recall psql", Time: now.Add(2 * time.Second)},
		{Role: roleToolOutput, Text: "no results", Time: now.Add(3 * time.Second)},
		{Role: roleCommand, Text: "brew services start postgresql", Time: now.Add(4 * time.Second)},
		{Role: roleToolOutput, Text: "started postgresql", Time: now.Add(5 * time.Second)},
	}
	pairs := fixPairsIn(remedySkip, "antigravity:s2", "p")
	if len(pairs) != 1 || pairs[0].Command != "brew services start postgresql" {
		t.Fatalf("deja remedy handling = %+v, want brew services start postgresql", pairs)
	}
}

func TestFixPairsRejectsNonRepairViewersButKeepsShellRepair(t *testing.T) {
	now := time.Now()
	for _, viewer := range []string{
		"git status --short",
		"rg FooBar internal/",
		"sed -n '1,20p' main.go",
		"cat main.go",
	} {
		ms := []model.Message{
			{Role: roleCommand, Text: "go build ./...", Time: now},
			{Role: roleToolOutput, Text: "undefined: FooBar", Time: now.Add(time.Second)},
			{Role: roleCommand, Text: viewer, Time: now.Add(2 * time.Second)},
			{Role: roleToolOutput, Text: "ok", Time: now.Add(3 * time.Second)},
		}
		if pairs := fixPairsIn(ms, "claude:s1", "p"); len(pairs) != 0 {
			t.Fatalf("viewer %q was mined as remedy: %+v", viewer, pairs)
		}
	}

	// Synthetic repeated viewer pairs in judgeFixes must be dropped and never confirmed.
	p1 := FixPair{Sig: 1, Error: "psql: connection refused", Command: "git status --short", Key: "claude:s1"}
	p2 := FixPair{Sig: 1, Error: "psql: connection refused", Command: "git status --short", Key: "claude:s2"}
	if repetitionConfirms(p1) {
		t.Fatalf("repetitionConfirms(git status) = true, want false")
	}
	if judged := judgeFixes([]FixPair{p1, p2}); len(judged) != 0 {
		t.Fatalf("judgeFixes kept poisoned viewer pairs: %+v", judged)
	}

	// Control: repaired shell syntax on a viewer command (`grep --include=*.go`) stays mined and served.
	dir := t.TempDir()
	repaired := model.Session{
		Harness: "claude", ID: "grep-repair",
		Messages: []model.Message{
			{Role: roleCommand, Text: `grep -rn "deja" --include=*.go .`, Time: now},
			{Role: roleToolOutput, Text: "zsh:1: no matches found: --include=*.go", Time: now.Add(time.Second)},
			{Role: roleCommand, Text: `grep -rn "deja" --include=\*.go .`, Time: now.Add(2 * time.Second)},
			{Role: roleToolOutput, Text: "cmd/deja/main.go:1:package main", Time: now.Add(3 * time.Second)},
		},
	}
	buildFixes(dir, []model.Session{repaired}, func(s model.Session) string { return s.Harness + ":" + s.ID })
	served := FixesFor(dir, "zsh:1: no matches found: --include=*.go", 3, nil)
	if len(served) != 1 || !served[0].Repaired {
		t.Fatalf("repaired grep command was dropped: %+v", ReadFixes(dir))
	}
}

func TestFixPairsSkipsAntigravityBoilerplateLines(t *testing.T) {
	for _, noise := range []string{
		"Task Description: Error: failing build check",
		"The tool's output was truncated due to being too long.",
		"Created At: 2026-11-28T05:00:00Z Error: ignored",
		"Completed At: 2026-11-28T05:00:01Z panic: ignored",
	} {
		if LooksLikeError(noise) {
			t.Errorf("LooksLikeError(%q) = true, want false", noise)
		}
	}

	mixed := "Created At: 2026-11-28T05:00:00Z\n" +
		"Completed At: 2026-11-28T05:00:01Z\n" +
		"Task Description: Error: boilerplate wrapper\n" +
		"The tool's output was truncated because Error: noise\n" +
		"undefined: realBrokenSymbol\n"
	line, _, ok := firstFrictionLine(mixed)
	if !ok || line != "undefined: realBrokenSymbol" {
		t.Fatalf("firstFrictionLine = (%q, %v), want %q", line, ok, "undefined: realBrokenSymbol")
	}
}

func TestMergeFixesPurgesLegacyPoisonedRawAndServedRows(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	valid := FixPair{
		Sig:     frictionHash("zsh:1: no matches found: --include=*.go"),
		Error:   "zsh:1: no matches found: --include=*.go",
		Command: `grep -rn "deja" --include=\*.go .`,
		Failed:  `grep -rn "deja" --include=*.go .`,
		Repaired: true,
		Key:     "claude:valid",
		When:    now,
	}
	stale := []FixPair{
		valid,
		{Sig: 11, Error: "undefined: Foo", Command: "deja recall Foo", Key: "antigravity:s1", When: now},
		{Sig: 12, Error: "undefined: Bar", Command: "git status --short", Key: "antigravity:s2", When: now},
		{Sig: 13, Error: "Task Description: Error: step noise", Command: "go build ./...", Key: "antigravity:s3", When: now},
		{Sig: 14, Error: "The tool's output was truncated due to being too long.", Command: "go build ./...", Key: "antigravity:s4", When: now},
	}
	writeFixTables(dir, stale)

	live := map[string]bool{
		"claude:valid":   true,
		"antigravity:s1": true,
		"antigravity:s2": true,
		"antigravity:s3": true,
		"antigravity:s4": true,
	}
	mergeFixes(dir, dir, live, nil, nil)

	got := ReadFixes(dir)
	if len(got) != 1 || got[0].Key != "claude:valid" {
		t.Fatalf("ReadFixes after mergeFixes = %+v, want only claude:valid", got)
	}
	raw, ok := readFixRaw(dir)
	if !ok || slices.ContainsFunc(raw, poisonedFixPair) {
		t.Fatalf("readFixRaw still contains poisoned pairs: %+v", raw)
	}
}
