package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWikiTopicCardFileTouchOutOfRepoCWDDedupeAndFallbacks(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	homeCWD := filepath.Join(tmp, "home")
	proj := filepath.Join(tmp, "Projects", "beanp")
	for _, sub := range []string{
		homeCWD,
		filepath.Join(proj, ".git"),
		filepath.Join(proj, "wiki", "topics"),
		filepath.Join(proj, "src", "agyctl", "ui"),
		filepath.Join(proj, "src", "agy_acp"),
		filepath.Join(proj, "src", "gb"),
	} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	agyctlCard := `# TOPIC: agyctl

## 1. Context (C1)
Pool manager and failover proxy.

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Read-Only Subcommand Zero-Side-Effect Rule**: Open SQLite strictly with ?mode=ro and never create state.db when absent.
2. **Semantic Color Restraint (` + "`ui/dashboard.py`" + `)**: Reserve red strictly for fault tags (` + "`TOS 403`" + `) and use cyan or purple on safe recovery actions.
3. **Verification Gate**: Run unittest and pytest with isolated HOME.
`
	agyAcpCard := `# TOPIC: agy-acp

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Mechanically Enforced Open Seam & DAG**: Keep stdlib-only imports and acyclic 4-module DAG.
2. **Error Code -32002 Reserved**: Upstream uses -32002 for unknown sessionId.
3. **OAuth Atomic Copy Isolation**: Always copy tokens atomically with 0600 permissions.
4. **Verification Gate**: Run make test-agy-acp.
`
	browserCard := `# TOPIC: browser

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Token & Output Ceiling**: Keep JSON stdout within the 4 KB envelope and summary under 145 tokens.

## 4. Connections & Canonical Pointers (C4)
- **Subsystem Root & Entry Points**: [src/gb/](file://` + filepath.ToSlash(proj) + `/src/gb), [gb.py](file://` + filepath.ToSlash(proj) + `/src/gb/gb.py)
`
	foreignCard := `# TOPIC: foreign

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Wrong Foreign Rule**: Must never match another repository's src/gb path.

## 4. Connections & Canonical Pointers (C4)
- **Subsystem Root**: [src/gb/](file:///other/foreign-repo/src/gb)
`

	cards := map[string]string{
		"agyctl.md":  agyctlCard,
		"agy-acp.md": agyAcpCard,
		"browser.md": browserCard,
		"foreign.md": foreignCard,
	}
	for name, content := range cards {
		if err := os.WriteFile(filepath.Join(proj, "wiki", "topics", name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	dashPy := filepath.Join(proj, "src", "agyctl", "ui", "dashboard.py")
	acpCliPy := filepath.Join(proj, "src", "agy_acp", "cli.py")
	acpEvalPy := filepath.Join(proj, "src", "agy_acp", "eval_client.py")
	acpEvalTestPy := filepath.Join(proj, "src", "agy_acp", "test_eval_client.py")
	gbPy := filepath.Join(proj, "src", "gb", "gb.py")
	topicFile := filepath.Join(proj, "wiki", "topics", "agyctl.md")

	files := map[string]string{
		dashPy:        "def render_dashboard():\n    return 'ok'\n",
		acpCliPy:      "def main():\n    return 0\n",
		acpEvalPy:     "def run_eval_turn():\n    return True\n",
		acpEvalTestPy: "def test_run_eval_turn():\n    assert run_eval_turn()\n",
		gbPy:          "def snap_page():\n    return {}\n",
	}
	for p, body := range files {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := captureRun(t, "index"); err != nil {
		t.Fatal(err)
	}

	// 1. Out-of-repo cwd ($HOME) touching src/agyctl/ui/dashboard.py surfaces the file-matched C3 invariant.
	readDash := fmt.Sprintf(`{"hook_event_name":"PostToolUse","tool_name":"read_file","tool_input":{"file_path":%q},"session_id":"sess-topic-1","cwd":%q}`, dashPy, homeCWD)
	out1 := toolHookRun(t, readDash)
	if !strings.Contains(out1, "in wiki/topics/agyctl.md: [C3] Semantic Color Restraint") || !strings.Contains(out1, "TOS 403") {
		t.Fatalf("expected file-matched C3 invariant from wiki/topics/agyctl.md, got:\n%s", out1)
	}

	// 2. Repeating the read in the same session deduplicates the file-matched C3 invariant, falling back once to subsystem C3 overview, then silence.
	out2 := toolHookRun(t, readDash)
	if strings.Contains(out2, "TOS 403") {
		t.Fatalf("expected file-matched C3 invariant to deduplicate on second read, got:\n%s", out2)
	}
	out3 := toolHookRun(t, readDash)
	if out3 != "" {
		t.Fatalf("expected third read after specific + overview C3 facts to stay silent, got:\n%s", out3)
	}

	// 3. Underscore-to-hyphen slug (src/agy_acp -> wiki/topics/agy-acp.md) surfaces overview once and preserves sibling test target on second file (#3603).
	editCli := fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Edit","tool_input":{"file_path":%q,"old_string":"return 0","new_string":"return 1"},"session_id":"sess-topic-1","cwd":%q}`, acpCliPy, homeCWD)
	acpOut1 := toolHookRun(t, editCli)
	if !strings.Contains(acpOut1, "in wiki/topics/agy-acp.md: [C3]") || !strings.Contains(acpOut1, "Error Code -32002 Reserved") {
		t.Fatalf("expected underscore-to-hyphen C3 overview for src/agy_acp, got:\n%s", acpOut1)
	}

	editEval := fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Edit","tool_input":{"file_path":%q,"old_string":"return True","new_string":"return False"},"session_id":"sess-topic-1","cwd":%q}`, acpEvalPy, homeCWD)
	acpOut2 := toolHookRun(t, editEval)
	if strings.Contains(acpOut2, "in wiki/topics/agy-acp.md: [C3]") {
		t.Fatalf("expected subsystem C3 overview to fire at most once per session across sibling files, got:\n%s", acpOut2)
	}
	if !strings.Contains(acpOut2, "test_eval_client.py") {
		t.Fatalf("expected deduplicated C3 overview to yield cleanly to eval_client.py sibling test target, got:\n%s", acpOut2)
	}

	// 4. C4 Connections fallback resolves src/gb/gb.py -> wiki/topics/browser.md and ignores foreign repo links.
	readGb := fmt.Sprintf(`{"hook_event_name":"PostToolUse","tool_name":"read_file","tool_input":{"file_path":%q},"session_id":"sess-topic-1","cwd":%q}`, gbPy, homeCWD)
	gbOut := toolHookRun(t, readGb)
	if !strings.Contains(gbOut, "in wiki/topics/browser.md: [C3] Token") || !strings.Contains(gbOut, "4 KB envelope") || strings.Contains(gbOut, "Wrong Foreign Rule") {
		t.Fatalf("expected C4 Connections match on wiki/topics/browser.md without foreign false match, got:\n%s", gbOut)
	}

	// 5. Self-match guard: reading wiki/topics/agyctl.md itself emits nothing.
	readTopic := fmt.Sprintf(`{"hook_event_name":"PostToolUse","tool_name":"read_file","tool_input":{"file_path":%q},"session_id":"sess-topic-2","cwd":%q}`, topicFile, proj)
	if topicOut := toolHookRun(t, readTopic); topicOut != "" {
		t.Fatalf("expected reading wiki/topics/agyctl.md itself to stay silent, got:\n%s", topicOut)
	}

	// 6. Claude Code PreToolUse Read surfaces wiki/topics guardrail before designing an edit.
	claudeRead := fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-claude-read","cwd":%q}`, dashPy, homeCWD)
	claudeOut := toolHookRun(t, claudeRead)
	if !strings.Contains(claudeOut, "in wiki/topics/agyctl.md: [C3] Semantic Color Restraint") {
		t.Fatalf("expected PreToolUse Read to surface wiki/topics C3 guardrail, got:\n%s", claudeOut)
	}
}

func TestWikiTopicBoardTildeC4PromptDedupeAndOrientIndex(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	homeDir := filepath.Join(tmp, "home")
	proj := filepath.Join(homeDir, "Projects", "beanp")
	unrelatedRepo := filepath.Join(homeDir, "Projects", "other-service")
	for _, sub := range []string{
		filepath.Join(proj, ".git"),
		filepath.Join(proj, ".deja"),
		filepath.Join(proj, "wiki", "topics"),
		filepath.Join(proj, "src", "gb"),
		filepath.Join(proj, "src", "computer-use", "gb_desktop"),
		filepath.Join(unrelatedRepo, ".git"),
	} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	for raw, want := range map[string]string{
		"Topic: x\nBoard: #gb\n\n## 1. Context\n":                "#gb",
		"Topic: x\nboard: gb-desktop\n\n## 1. Context\n":         "#gb-desktop",
		"Topic: x\nBoard: `#foundry`\n\n## 1. Context\n":         "#foundry",
		"Topic: x\nBoard: #<board_slug>\n\n## 1. Context\n":      "",
		"Topic: x\nBoard: none\n\n## 1. Context\nBoard: #late\n": "",
		"Topic: x\n\n## 1. Context\nBoard: #in-body\n":           "",
	} {
		if got := parseWikiTopicBoard(raw); got != want {
			t.Fatalf("parseWikiTopicBoard(%q) = %q, want %q", raw, got, want)
		}
	}

	tailWithSuffix := " — in wiki/topics/browser.md [Board: #gb]: [C3] Token Ceiling — test target: pytest"
	wantStripped := " — in wiki/topics/browser.md [Board: #gb]: [C3] Token Ceiling"
	if got := stripTopicFactSuffix(tailWithSuffix); got != wantStripped {
		t.Fatalf("stripTopicFactSuffix = %q, want %q", got, wantStripped)
	}
	promptVariant := "topic wiki/topics/browser.md [Board: #gb]: [C3] Token Ceiling"
	if dedupeFact("gb.py"+tailWithSuffix) != dedupeFact(promptVariant) {
		t.Fatalf("dedupeFact mismatch between file and prompt lines: %q vs %q",
			dedupeFact("gb.py"+tailWithSuffix), dedupeFact(promptVariant))
	}

	cards := map[string]string{
		"_TEMPLATE.md": "# TOPIC: <topic_name>\nTopic: <topic_name>\nBoard: #<board_slug>\n\n## 3. Constraints (C3)\n1. **Ignore**: Template.\n",
		"browser.md": `# TOPIC: browser

Topic: browser
Domain: browser
Board: #gb
Aliases: marionette

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Token & Output Ceiling**: Keep JSON stdout within the 4 KB envelope.

## 4. Connections & Canonical Pointers (C4)
- **Subsystem Root**: ` + "`~/Projects/beanp/src/gb`" + `
`,
		"gb-desktop.md": `# TOPIC: gb-desktop

Topic: gb-desktop
Domain: computer-use/x11
Board: gb-desktop

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Mechanical AST Boundary Lock**: Rules B1-B4 enforced by make test-computer-use.
2. **XI2 Master Hygiene**: Auto-detach Agent XI2 masters after 2.5s idle.

## 4. Connections & Canonical Pointers (C4)
- **Source Root**: ` + "`~/Projects/beanp/src/computer-use`" + `
`,
		"ltg.md": `# TOPIC: ltg

Topic: ltg
Domain: browser/memory-governance
Board: #ltg

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Never Block Rungs 4/5**: ltg.sock bridge calls are strictly async.
2. **Popup Close Ordering**: Verify post-redirect DOM readiness before closing popups.

## 4. Connections & Canonical Pointers (C4)
- **Extension Source**: ` + "`~/Projects/ltg-desktop/extension/`" + `
`,
		"phorge.md": `# TOPIC: phorge

Topic: phorge
Domain: foundry
Board: ` + "`#foundry`" + `

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Turn-0 Topic-to-Board Routing**: Run phorge-topic <topic> to inspect open tickets.
2. **LAN Proxy Bypass**: Always pass --noproxy '*' on 192.168.1.133:3003.
`,
		"guard.md": `# TOPIC: guard

Topic: guard
Board: #gb

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Ambient Sentry Only**: Never block browser input loop.
`,
		"foreign-tilde.md": `# TOPIC: foreign-tilde

Topic: foreign-tilde
Board: #foreign

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Foreign Tilde Rule**: Must never match ~/Projects/beanp/src/computer-use.

## 4. Connections & Canonical Pointers (C4)
- **Source Root**: ` + "`~/Projects/foreign-repo/src/computer-use`" + `
`,
	}
	for name, content := range cards {
		if err := os.WriteFile(filepath.Join(proj, "wiki", "topics", name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	gbPy := filepath.Join(proj, "src", "gb", "gb.py")
	cuCliPy := filepath.Join(proj, "src", "computer-use", "gb_desktop", "cli.py")
	for p, body := range map[string]string{
		gbPy:    "def snap():\n    return {}\n",
		cuCliPy: "def main():\n    return 0\n",
	} {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	memLine := `{"id":"rule-1","kind":"rule","text":"Use trash-put instead of rm.","date":"2026-12-01"}` + "\n"
	if err := os.WriteFile(filepath.Join(proj, ".deja", "memory.jsonl"), []byte(memLine), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := captureRun(t, "index"); err != nil {
		t.Fatal(err)
	}

	promptRun := func(sessID, cwd, text string) string {
		t.Helper()
		payload := fmt.Sprintf(`{"prompt":%q,"session_id":%q,"cwd":%q}`, text, sessID, cwd)
		var out strings.Builder
		if err := runHookPrompt(dir, strings.NewReader(payload), &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}

	readGb := fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-board-file","cwd":%q}`, gbPy, homeDir)
	gbOut := toolHookRun(t, readGb)
	if !strings.Contains(gbOut, "in wiki/topics/browser.md [Board: #gb]: [C3] Token") {
		t.Fatalf("expected [Board: #gb] on wiki/topics/browser.md file touch, got:\n%s", gbOut)
	}

	readCU := fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-board-file","cwd":%q}`, cuCliPy, homeDir)
	cuOut := toolHookRun(t, readCU)
	if !strings.Contains(cuOut, "in wiki/topics/gb-desktop.md [Board: #gb-desktop]: [C3] Mechanical AST Boundary Lock") ||
		strings.Contains(cuOut, "Foreign Tilde Rule") {
		t.Fatalf("expected ~/ C4 match on wiki/topics/gb-desktop.md [Board: #gb-desktop], got:\n%s", cuOut)
	}

	ltgPromptOut := promptRun("sess-ltg-turn0", proj, "топик ltg погнали")
	if !strings.Contains(ltgPromptOut, "topic wiki/topics/ltg.md [Board: #ltg]: [C3] Never Block Rungs 4/5; Popup Close Ordering") {
		t.Fatalf("expected Turn-0 ltg topic orientation, got:\n%s", ltgPromptOut)
	}
	if second := promptRun("sess-ltg-turn0", proj, "топик ltg погнали"); strings.Contains(second, "wiki/topics/ltg.md") {
		t.Fatalf("expected repeated Turn-0 ltg prompt in same session to deduplicate, got:\n%s", second)
	}

	phorgePromptOut := promptRun("sess-phorge-turn0", homeDir, "топик phorge погнали")
	if !strings.Contains(phorgePromptOut, "topic wiki/topics/phorge.md [Board: #foundry]: [C3] Turn-0 Topic-to-Board Routing; LAN Proxy Bypass") {
		t.Fatalf("expected Turn-0 phorge topic orientation from $HOME fallback, got:\n%s", phorgePromptOut)
	}

	cuPromptOut := promptRun("sess-shared-dedupe", proj, "topic gb-desktop")
	if !strings.Contains(cuPromptOut, "topic wiki/topics/gb-desktop.md [Board: #gb-desktop]: [C3] Mechanical AST Boundary Lock; XI2 Master Hygiene") {
		t.Fatalf("expected Turn-0 gb-desktop topic orientation, got:\n%s", cuPromptOut)
	}
	readCUAfterPrompt := fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-shared-dedupe","cwd":%q}`, cuCliPy, proj)
	if afterOut := toolHookRun(t, readCUAfterPrompt); strings.Contains(afterOut, "wiki/topics/gb-desktop.md") {
		t.Fatalf("expected file touch after Turn-0 prompt orientation to skip duplicate C3 overview, got:\n%s", afterOut)
	}

	if fp := promptRun("sess-fp-1", proj, "add a nil guard before dereferencing the pointer"); strings.Contains(fp, "wiki/topics/") {
		t.Fatalf("unexpected false-positive topic card on ordinary prose:\n%s", fp)
	}
	if fpRepo := promptRun("sess-fp-2", unrelatedRepo, "check marionette timeout in tests"); strings.Contains(fpRepo, "wiki/topics/") {
		t.Fatalf("unexpected cross-repo leakage in unrelated repository without topic cue:\n%s", fpRepo)
	}
	if cuedGuard := promptRun("sess-cued-guard", proj, "топик guard погнали"); !strings.Contains(cuedGuard, "topic wiki/topics/guard.md [Board: #gb]: [C3] Ambient Sentry Only") {
		t.Fatalf("expected explicit 'топик guard' cue to surface guard.md, got:\n%s", cuedGuard)
	}

	var orientBuf, errBuf strings.Builder
	if err := runOrientIO(dir, proj, nil, &orientBuf, &errBuf); err != nil {
		t.Fatalf("runOrientIO failed: %v", err)
	}
	orientOut := orientBuf.String()
	for _, want := range []string{
		"wiki/topics/ index:",
		"browser [Board: #gb]",
		"gb-desktop [Board: #gb-desktop]",
		"ltg [Board: #ltg]",
		"phorge [Board: #foundry]",
	} {
		if !strings.Contains(orientOut, want) {
			t.Errorf("orient output missing %q:\n%s", want, orientOut)
		}
	}
	if strings.Contains(orientOut, "_TEMPLATE") {
		t.Errorf("orient output leaked _TEMPLATE.md:\n%s", orientOut)
	}
}
