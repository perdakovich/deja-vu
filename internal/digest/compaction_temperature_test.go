package digest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/sources"
)

func TestCompactionFileTemperatureClassification(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	s := model.Session{
		ID:      "temp-1",
		Harness: "claude",
		Project: "deja-vu",
		Messages: []model.Message{
			{Role: "user", Text: "Classify compaction files by live git temperature", Time: at},
			{Role: sources.RoleFiles, Text: "docs/architecture.md", Time: at.Add(time.Minute)},
			{Role: sources.RoleToolOutput, Text: strings.Repeat("architecture detail\n", 400), Time: at.Add(time.Minute)},
			{Role: sources.RoleFiles, Text: "docs/architecture.md", Time: at.Add(2 * time.Minute)},
			{Role: sources.RoleFiles, Text: "pkg/hot.go", Time: at.Add(3 * time.Minute)},
			{Role: sources.RoleEdit, Text: "pkg/hot.go\n-old\n+new", Time: at.Add(4 * time.Minute)},
			{Role: sources.RoleEdit, Text: "pkg/clean.go\n-before\n+after", Time: at.Add(5 * time.Minute)},
			{Role: sources.RoleWrote, Text: "pkg/untracked.go\npackage pkg", Time: at.Add(6 * time.Minute)},
			// Read-only in transcript (e.g. modified via shell), but dirty in live git.
			{Role: sources.RoleFiles, Text: "pkg/bash_edited.go", Time: at.Add(7 * time.Minute)},
		},
	}

	c := ExtractCompactionContext(s, ExtractOptions{
		DirtyFiles: []string{"pkg/hot.go", "pkg/untracked.go", "pkg/bash_edited.go"},
	})
	rendered := RenderCompactionContext(c, 4096)

	for _, want := range []string{
		"Session files (HOT=dirty, clean=committed, [skip]=read-only)",
		"- [HOT] pkg/hot.go",
		"- [HOT] pkg/untracked.go",
		"- [HOT] pkg/bash_edited.go",
		"- [clean] pkg/clean.go",
		"- [skip] docs/architecture.md",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered packet missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "- [skip] pkg/hot.go") {
		t.Errorf("edited file must not also appear as [skip]:\n%s", rendered)
	}
	if strings.Contains(rendered, "- [skip] pkg/bash_edited.go") {
		t.Errorf("dirty file must be promoted to [HOT], not [skip]:\n%s", rendered)
	}
	// Verify HOT -> clean -> [skip] ordering so tight budgets retain HOT files first.
	hotIdx := strings.Index(rendered, "- [HOT] pkg/hot.go")
	cleanIdx := strings.Index(rendered, "- [clean] pkg/clean.go")
	skipIdx := strings.Index(rendered, "- [skip] docs/architecture.md")
	if hotIdx < 0 || cleanIdx < 0 || skipIdx < 0 || !(hotIdx < cleanIdx && cleanIdx < skipIdx) {
		t.Errorf("unexpected file temperature order (hot=%d clean=%d skip=%d):\n%s", hotIdx, cleanIdx, skipIdx, rendered)
	}
}

func TestCompactionReadOnlyTombstonePrioritization(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	largePath := filepath.Join(ws, "docs", "large_spec.md")
	if err := os.WriteFile(largePath, []byte(strings.Repeat("spec line\n", 800)), 0o644); err != nil {
		t.Fatal(err)
	}

	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	msgs := []model.Message{
		{Role: "user", Text: "Inspect reference files before editing", Time: at},
		{Role: sources.RoleFiles, Text: filepath.Join(ws, "docs"), Time: at.Add(time.Second)},
		{Role: sources.RoleFiles, Text: "/tmp/scratch/probe.go", Time: at.Add(2 * time.Second)},
		{Role: sources.RoleFiles, Text: largePath, Time: at.Add(3 * time.Second)},
		{Role: sources.RoleFiles, Text: "pkg/repeated.go", Time: at.Add(4 * time.Second)},
		{Role: sources.RoleFiles, Text: "pkg/repeated.go", Time: at.Add(5 * time.Second)},
		{Role: sources.RoleFiles, Text: "pkg/repeated.go", Time: at.Add(6 * time.Second)},
		{Role: sources.RoleFiles, Text: "pkg/large_output.go", Time: at.Add(7 * time.Second)},
		{Role: sources.RoleToolOutput, Text: strings.Repeat("x", largeReadFileBytes+512), Time: at.Add(7 * time.Second)},
	}
	for i := range 8 {
		msgs = append(msgs, model.Message{
			Role: sources.RoleFiles,
			Text: "pkg/small_" + string(rune('a'+i)) + ".go",
			Time: at.Add(time.Duration(10+i) * time.Second),
		})
	}
	msgs = append(msgs, model.Message{
		Role: sources.RoleEdit,
		Text: "pkg/active.go\n-a\n+b",
		Time: at.Add(time.Minute),
	})

	c := ExtractCompactionContext(model.Session{ID: "prio-1", Harness: "claude", Messages: msgs}, ExtractOptions{
		Workspace:  ws,
		DirtyFiles: []string{"pkg/active.go"},
	})
	var skipPaths []string
	for _, f := range c.Modified {
		if f.Provenance.Role == sources.RoleFiles {
			skipPaths = append(skipPaths, f.Text)
		}
	}
	if len(skipPaths) != defaultMaxSkipFiles {
		t.Fatalf("skip count = %d (%v), want capped at %d", len(skipPaths), skipPaths, defaultMaxSkipFiles)
	}
	joined := strings.Join(skipPaths, "\n")
	for _, want := range []string{"docs/large_spec.md", "pkg/repeated.go", "pkg/large_output.go"} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected prioritized read-only file %q in skip tombstones, got %v", want, skipPaths)
		}
	}
	for _, unwanted := range []string{"probe.go", "docs\n"} {
		if strings.Contains(joined+"\n", unwanted) {
			t.Errorf("throwaway or directory path %q leaked into skip tombstones: %v", unwanted, skipPaths)
		}
	}
}

func TestCompactionFileTemperatureBackwardCompatWithoutGitState(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	s := model.Session{
		ID:      "compat-1",
		Harness: "opencode",
		Messages: []model.Message{
			{Role: "user", Text: "Update handlers without git freshness", Time: at},
			{Role: sources.RoleEdit, Text: "pkg/a.go\n-old\n+new", Time: at.Add(time.Minute)},
			{Role: sources.RoleWrote, Text: "pkg/b.go\npackage pkg", Time: at.Add(2 * time.Minute)},
		},
	}

	c := ExtractCompactionContext(s, ExtractOptions{})
	if c.Freshness.WorktreeState != "" {
		t.Fatalf("WorktreeState = %q, want empty when DirtyFiles is nil", c.Freshness.WorktreeState)
	}
	rendered := RenderCompactionContext(c, 4096)
	if !strings.Contains(rendered, "Modified in this session\n- pkg/a.go [opencode:compat-1/edit") {
		t.Fatalf("legacy Modified section changed when git state is absent:\n%s", rendered)
	}
	if strings.Contains(rendered, "[HOT]") || strings.Contains(rendered, "[clean]") {
		t.Fatalf("unexpected temperature tags without git state:\n%s", rendered)
	}

	// Legacy opaque WorktreeState (no ;dirty= metadata) also stays backward compatible.
	c.Freshness = model.RepositoryFreshness{
		Head:          "0123456789abcdef",
		Branch:        "main",
		WorktreeState: "clean-digest",
	}
	renderedLegacy := RenderCompactionContext(c, 4096)
	if !strings.Contains(renderedLegacy, "Modified in this session\n- pkg/a.go [opencode:compat-1/edit") {
		t.Fatalf("legacy opaque WorktreeState broke Modified section:\n%s", renderedLegacy)
	}
}

func TestCompactionFileTemperaturePartialGitScanNeverFalselyMarksClean(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	s := model.Session{
		ID:      "partial-1",
		Harness: "claude",
		Messages: []model.Message{
			{Role: "user", Text: "Refactor storage layer", Time: at},
			{Role: sources.RoleEdit, Text: "pkg/hot.go\n-a\n+b", Time: at.Add(time.Minute)},
			{Role: sources.RoleEdit, Text: "pkg/maybe.go\n-c\n+d", Time: at.Add(2 * time.Minute)},
			{Role: sources.RoleFiles, Text: "docs/notes.md", Time: at.Add(3 * time.Minute)},
		},
	}
	c := ExtractCompactionContext(s, ExtractOptions{})
	c.Freshness = model.RepositoryFreshness{
		Head:          "0123456789abcdef",
		Branch:        "main",
		WorktreeState: FormatWorktreeState("deadbeef", true, []string{"pkg/hot.go"}, false),
		Error:         "Repository fingerprint is partial; validate files and tests before reusing conclusions.",
	}
	rendered := RenderCompactionContext(c, 4096)
	if !strings.Contains(rendered, "Repository fingerprint is partial") {
		t.Errorf("partial fingerprint warning lost:\n%s", rendered)
	}
	if !strings.Contains(rendered, "- [HOT] pkg/hot.go") {
		t.Errorf("known dirty file should still be marked [HOT] on partial scan:\n%s", rendered)
	}
	if strings.Contains(rendered, "[clean] pkg/maybe.go") {
		t.Errorf("unlisted edited file must not be marked [clean] on partial scan:\n%s", rendered)
	}
	if !strings.Contains(rendered, "- pkg/maybe.go") {
		t.Errorf("unverified edited file should still be listed:\n%s", rendered)
	}
	if !strings.Contains(rendered, "- [skip] docs/notes.md") {
		t.Errorf("read-only file should remain [skip]:\n%s", rendered)
	}
}

func TestWorktreeStateRoundTripAndRedactionTruncation(t *testing.T) {
	t.Parallel()

	clean := FormatWorktreeState("abcd1234", false, nil, true)
	dirty, known, complete := ParseWorktreeState(clean)
	if !known || !complete || len(dirty) != 0 {
		t.Fatalf("clean state parsed as dirty=%v known=%t complete=%t (raw=%q)", dirty, known, complete, clean)
	}

	encoded := FormatWorktreeState("abcd1234", false, []string{"b.go", "./a.go", "b.go", `dir\c.go`}, true)
	dirty, known, complete = ParseWorktreeState(encoded)
	if !known || !complete || !dirty["a.go"] || !dirty["b.go"] || !dirty["dir/c.go"] || len(dirty) != 3 {
		t.Fatalf("dirty state round-trip mismatch: dirty=%v known=%t complete=%t (raw=%q)", dirty, known, complete, encoded)
	}

	// Legacy strings have known=false.
	for _, legacy := range []string{"", "clean-digest", "partial:deadbeef"} {
		d, k, comp := ParseWorktreeState(legacy)
		if k || comp || len(d) != 0 {
			t.Errorf("legacy %q unexpectedly parsed: dirty=%v known=%t complete=%t", legacy, d, k, comp)
		}
	}

	// Adversarial oversized WorktreeState is bounded and downgraded to incomplete.
	var huge []string
	for i := range 200 {
		huge = append(huge, "pkg/very/long/directory/name/file_"+strings.Repeat("x", 16)+string(rune('a'+i%26))+".go")
	}
	rawHuge := "abcd1234;dirty=" + strings.Join(huge, "\t")
	redacted := RedactCompactionContext(model.CompactionContext{
		Freshness: model.RepositoryFreshness{WorktreeState: rawHuge},
	})
	if len(redacted.Freshness.WorktreeState) > maxWorktreeStateBytes {
		t.Fatalf("WorktreeState exceeded bound: %d > %d", len(redacted.Freshness.WorktreeState), maxWorktreeStateBytes)
	}
	_, known, complete = ParseWorktreeState(redacted.Freshness.WorktreeState)
	if !known || complete {
		t.Fatalf("truncated WorktreeState must be known=true, complete=false; got known=%t complete=%t (%q)",
			known, complete, redacted.Freshness.WorktreeState)
	}
}

func TestBoundCompactionContextDropsSkipBeforeCleanBeforeHot(t *testing.T) {
	t.Parallel()
	state := FormatWorktreeState("abcd", false, []string{"pkg/hot.go"}, true)
	files := []model.ContextFact{
		{Text: "pkg/clean.go", Provenance: model.ContextRef{SessionID: "s", Harness: "claude", Role: sources.RoleEdit}},
		{Text: "pkg/hot.go", Provenance: model.ContextRef{SessionID: "s", Harness: "claude", Role: sources.RoleEdit}},
		{Text: "docs/skip1.md", Provenance: model.ContextRef{SessionID: "s", Harness: "claude", Role: sources.RoleFiles}},
		{Text: "docs/skip2.md", Provenance: model.ContextRef{SessionID: "s", Harness: "claude", Role: sources.RoleFiles}},
	}
	after1 := dropLowestPriorityFile(append([]model.ContextFact(nil), files...), state)
	if len(after1) != 3 || after1[2].Text != "docs/skip1.md" {
		t.Fatalf("first drop should evict lowest-priority skip file, got %#v", after1)
	}
	after2 := dropLowestPriorityFile(append([]model.ContextFact(nil), after1...), state)
	if len(after2) != 2 || after2[0].Text != "pkg/clean.go" || after2[1].Text != "pkg/hot.go" {
		t.Fatalf("second drop should evict remaining skip file, got %#v", after2)
	}
	after3 := dropLowestPriorityFile(append([]model.ContextFact(nil), after2...), state)
	if len(after3) != 1 || after3[0].Text != "pkg/hot.go" {
		t.Fatalf("third drop should evict clean file and keep HOT file, got %#v", after3)
	}
}

func TestSyntheticPromptFilteringObjectiveAndGoal(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	t.Run("skips synthetic turns for both Goal and Latest request", func(t *testing.T) {
		t.Parallel()
		s := model.Session{
			ID:      "synth-mixed",
			Harness: "antigravity",
			Messages: []model.Message{
				{Role: "user", Text: `[T3 Code: the agent in T3 thread "aaa" sent this message, not the user.]` + "\n\nBootstrapping worker", Time: at},
				{Role: "user", Text: "<SYSTEM_MESSAGE>\nSessionStart hook initialized.\n</SYSTEM_MESSAGE>", Time: at.Add(time.Second)},
				{Role: "user", Text: "Implement compaction file temperature across digest and hook", Time: at.Add(2 * time.Second)},
				{Role: "assistant", Text: "Starting implementation.", Time: at.Add(3 * time.Second)},
				{Role: "user", Text: "Now add synthetic prompt filtering and unit tests", Time: at.Add(4 * time.Second)},
				{Role: "assistant", Text: "Working on tests.", Time: at.Add(5 * time.Second)},
				{Role: "user", Text: `[T3 Code: the agent in T3 thread "fb0bd09c" sent this message, not the user.]` + "\n\nChild task status update", Time: at.Add(6 * time.Second)},
				{Role: "user", Text: "Delegated task node: worker-2 finished running go test", Time: at.Add(7 * time.Second)},
				{Role: "user", Text: "The following is a <SYSTEM_MESSAGE> not actually sent by the user.\n<SYSTEM_MESSAGE>cron tick</SYSTEM_MESSAGE>", Time: at.Add(8 * time.Second)},
				{Role: "user", Text: "<deja-recall>\nRecalled history from previous session.\n</deja-recall>", Time: at.Add(9 * time.Second)},
				{Role: "user", Text: "<t3_code_instructions>\nMode: Default\n</t3_code_instructions>\n\n<user_request>\n[T3 Code: peer thread pinged you]\n</user_request>", Time: at.Add(10 * time.Second)},
			},
		}

		c := ExtractCompactionContext(s, ExtractOptions{})
		if c.Goal.Text != "Implement compaction file temperature across digest and hook" {
			t.Errorf("Goal = %q, want first human prompt", c.Goal.Text)
		}
		if c.Objective.Text != "Now add synthetic prompt filtering and unit tests" {
			t.Errorf("Objective = %q, want latest human prompt", c.Objective.Text)
		}
		rendered := RenderCompactionContext(c, 4096)
		if !strings.Contains(rendered, "Session started with: Implement compaction file temperature") ||
			!strings.Contains(rendered, "Latest request before compaction: Now add synthetic prompt filtering and unit tests") {
			t.Errorf("rendered objective/goal did not preserve human prompts:\n%s", rendered)
		}
	})

	t.Run("falls back gracefully when all turns are synthetic delegated prompts", func(t *testing.T) {
		t.Parallel()
		s := model.Session{
			ID:      "synth-only-t3",
			Harness: "antigravity",
			Messages: []model.Message{
				{Role: "user", Text: "<t3_code_instructions>\nDefault mode\n</t3_code_instructions>\n\n<user_request>\n[T3 Code: the agent in T3 thread \"fb0bd09c\" sent this message, not the user.]\n\nImplement ticket T318 in this worktree.\n</user_request>", Time: at},
				{Role: "assistant", Text: "Decision: implemented file temperature classification.", Time: at.Add(time.Minute)},
			},
		}
		c := ExtractCompactionContext(s, ExtractOptions{})
		if !strings.Contains(c.Objective.Text, "Implement ticket T318 in this worktree.") {
			t.Fatalf("expected graceful fallback to delegated T3 prompt, got Objective=%q", c.Objective.Text)
		}

		sNode := model.Session{
			ID:      "synth-only-node",
			Harness: "claude",
			Messages: []model.Message{
				{Role: "user", Text: "Delegated task node: audit compaction_render.go for regressions", Time: at},
			},
		}
		cNode := ExtractCompactionContext(sNode, ExtractOptions{})
		if !strings.Contains(cNode.Objective.Text, "audit compaction_render.go for regressions") {
			t.Fatalf("expected graceful fallback to delegated node prompt, got Objective=%q", cNode.Objective.Text)
		}
	})

	t.Run("pure system or recall plumbing falls back cleanly without polluting objective", func(t *testing.T) {
		t.Parallel()
		s := model.Session{
			ID:      "synth-plumbing-only",
			Harness: "claude",
			Messages: []model.Message{
				{Role: "user", Text: "<SYSTEM_MESSAGE>\nSessionStart hook ran.\n</SYSTEM_MESSAGE>", Time: at},
				{Role: "user", Text: "<deja-recall>\nRecalled history.\n</deja-recall>", Time: at.Add(time.Second)},
			},
		}
		c := ExtractCompactionContext(s, ExtractOptions{})
		if c.Objective.Text != "" || c.Goal.Text != "" {
			t.Fatalf("expected empty objective/goal for pure system plumbing, got Goal=%q Objective=%q", c.Goal.Text, c.Objective.Text)
		}
	})

	t.Run("does not false-positive on human turns discussing synthetic tags", func(t *testing.T) {
		t.Parallel()
		for _, human := range []string{
			"Filter <SYSTEM_MESSAGE> and <deja-recall> in compaction_objective.go",
			"Why did [T3 Code: ...] leak into the objective?",
			"Make sure Delegated task node: prefixes are ignored when a human prompt exists.",
		} {
			if notARequest(human) {
				t.Errorf("notARequest(%q) = true, want false for human request mentioning synthetic marker", human)
			}
		}
		for _, synthetic := range []string{
			`[T3 Code: the agent in T3 thread "abc" sent this message, not the user.]`,
			"Delegated task node: worker-1 finished",
			"[Delegated task node: worker-1 finished]",
			"<SYSTEM_MESSAGE>\nhook output\n</SYSTEM_MESSAGE>",
			"The following is a <SYSTEM_MESSAGE> not actually sent by the user.",
			"<deja-recall>\nrecalled text\n</deja-recall>",
		} {
			if !notARequest(synthetic) {
				t.Errorf("notARequest(%q) = false, want true for synthetic notification", synthetic)
			}
		}
	})
}
