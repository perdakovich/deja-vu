package main

import (
	"fmt"
	"os"
	"os/exec"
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

func TestWikiTopicCardCrossRepoFallbackAndAntiLeakage(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	sharedDir := filepath.Join(tmp, "shared-topics")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envTopicCardsDir, sharedDir)

	sharedCards := map[string]string{
		"deja.md": `# TOPIC: deja

Topic: deja
Board: #deja

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Redaction Order**: Strip invisible runes in ` + "`cmd/deja/daemon.go`" + ` before masking secrets.
2. **Policy Gate**: Thread explicit clientName through every MCP entrypoint.
`,
		"phasma.md": `# TOPIC: phasma

Topic: phasma
Board: #phasma

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Static GeoHub Law**: Never mutate EU-Par-GeoHub when rotating donors in ` + "`smartsub/phasma_smart_sub.py`" + `.
`,
		"homelab.md": `# TOPIC: homelab

Topic: homelab
Board: #infra
Aliases: homelab-infra, korol-config

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Systemd Reload Discipline**: Always validate unit files before daemon-reload.
`,
		"apinet.md": `# TOPIC: apinet

Topic: apinet
Board: #apinet

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Proxy-Bypass Guard**: Pass --noproxy '*' for local LAN endpoints.
`,
		"browser.md": `# TOPIC: browser

Topic: browser
Board: #gb

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Token Ceiling**: Keep stdout under 4 KB.

## 4. Connections & Canonical Pointers (C4)
- **Subsystem Root**: ` + "`~/Projects/beanp/src/gb`" + `
`,
	}
	for name, body := range sharedCards {
		if err := os.WriteFile(filepath.Join(sharedDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	makeRepoFile := func(repoName, rel, body string) (string, string) {
		t.Helper()
		repoRoot := filepath.Join(tmp, "repos", repoName)
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return repoRoot, full
	}

	dejaRoot, dejaFile := makeRepoFile("deja-vu", "cmd/deja/daemon.go", "package main\n")
	phasmaRoot, phasmaFile := makeRepoFile("phasma-infra", "smartsub/phasma_smart_sub.py", "def run():\n    return 0\n")
	korolRoot, korolFile := makeRepoFile("korol-config", "systemd/korol.service", "[Unit]\nDescription=korol\n")
	apinetRoot, apinetFile := makeRepoFile("apinet-ops", "scripts/apinet_watchdog.py", "def check():\n    return True\n")
	unrelatedRoot, unrelatedFile := makeRepoFile("unrelated-service", "cmd/main.go", "package main\n")

	// 1. deja-vu -> deja.md via DEJA_TOPIC_CARDS_DIR.
	outDeja := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-xrepo-1","cwd":%q}`, dejaFile, dejaRoot))
	if !strings.Contains(outDeja, "in wiki/topics/deja.md [Board: #deja]: [C3] Redaction Order") {
		t.Fatalf("expected deja-vu to match deja.md from DEJA_TOPIC_CARDS_DIR, got:\n%s", outDeja)
	}

	// 2. phasma-infra -> phasma.md.
	outPhasma := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-xrepo-2","cwd":%q}`, phasmaFile, phasmaRoot))
	if !strings.Contains(outPhasma, "in wiki/topics/phasma.md [Board: #phasma]: [C3] Static GeoHub Law") {
		t.Fatalf("expected phasma-infra to match phasma.md, got:\n%s", outPhasma)
	}

	// 3. korol-config -> homelab.md via Aliases.
	outKorol := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-xrepo-3","cwd":%q}`, korolFile, korolRoot))
	if !strings.Contains(outKorol, "in wiki/topics/homelab.md [Board: #infra]: [C3] Systemd Reload Discipline") {
		t.Fatalf("expected korol-config to match homelab.md via alias, got:\n%s", outKorol)
	}

	// 4. apinet-ops -> apinet.md.
	outApinet := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-xrepo-4","cwd":%q}`, apinetFile, apinetRoot))
	if !strings.Contains(outApinet, "in wiki/topics/apinet.md [Board: #apinet]: [C3] Proxy-Bypass Guard") {
		t.Fatalf("expected apinet-ops to match apinet.md, got:\n%s", outApinet)
	}

	// 5. Unrelated repository must not leak any shared card.
	if outUnrelated := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-xrepo-5","cwd":%q}`, unrelatedFile, unrelatedRoot)); strings.Contains(outUnrelated, "wiki/topics/") {
		t.Fatalf("unrelated repo leaked a shared topic card:\n%s", outUnrelated)
	}

	// 6. Explicit disable via DEJA_TOPIC_CARDS_DIR=off silences fallback.
	t.Setenv(envTopicCardsDir, "off")
	if outOff := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-xrepo-off","cwd":%q}`, dejaFile, dejaRoot)); strings.Contains(outOff, "wiki/topics/") {
		t.Fatalf("DEJA_TOPIC_CARDS_DIR=off should silence fallback, got:\n%s", outOff)
	}

	// 7. Default HOME fallback order: ~/Projects/beanp/wiki/topics over ~/src/<host>/<org>/beanp/wiki/topics.
	t.Setenv(envTopicCardsDir, "")
	if err := os.Unsetenv(envTopicCardsDir); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envTopicsDir, "")
	if err := os.Unsetenv(envTopicsDir); err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(tmp, "home")
	forgeTopics := filepath.Join(homeDir, "src", "forge.example", "source", "beanp", "wiki", "topics")
	if err := os.MkdirAll(forgeTopics, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forgeTopics, "deja.md"), []byte(sharedCards["deja.md"]), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveSharedTopicCardsDir(); got != forgeTopics {
		t.Fatalf("resolveSharedTopicCardsDir() = %q, want %q", got, forgeTopics)
	}
	projectsTopics := filepath.Join(homeDir, "Projects", "beanp", "wiki", "topics")
	if err := os.MkdirAll(projectsTopics, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := resolveSharedTopicCardsDir(); got != projectsTopics {
		t.Fatalf("resolveSharedTopicCardsDir() should prefer Projects/beanp over src/forge.example, got %q want %q", got, projectsTopics)
	}
}

func TestWikiTopicCardGitStalenessWarning(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available in PATH")
	}
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	sharedDir := filepath.Join(tmp, "shared-topics")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envTopicCardsDir, sharedDir)

	repo := filepath.Join(tmp, "repos", "deja-vu")
	daemonFile := filepath.Join(repo, "cmd", "deja", "daemon.go")
	otherFile := filepath.Join(repo, "cmd", "deja", "other.go")
	if err := os.MkdirAll(filepath.Dir(daemonFile), 0o755); err != nil {
		t.Fatal(err)
	}

	gitRun := func(date string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_AUTHOR_DATE="+date,
			"GIT_COMMITTER_DATE="+date,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}

	gitRun("2026-12-09T10:00:00Z", "init")
	if err := os.WriteFile(daemonFile, []byte("package main\nfunc runDaemon() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherFile, []byte("package main\nfunc other() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("2026-12-09T10:00:00Z", "add", ".")
	gitRun("2026-12-09T10:00:00Z", "commit", "-m", "initial")

	const cardUpdated = "2026-12-09T12:00:00Z"
	dejaCard := `# TOPIC: deja

Topic: deja
Board: #deja
Updated: ` + cardUpdated + `

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Single-Process RCU Daemon**: Keep ` + "`cmd/deja/daemon.go`" + ` panic-isolated.

## 4. Connections & Canonical Pointers (C4)
- **Repository Root**: [` + filepath.ToSlash(repo) + `](file://` + filepath.ToSlash(repo) + `)
- **Daemon Entry**: [` + "`cmd/deja/daemon.go`" + `](file://` + filepath.ToSlash(daemonFile) + `)
`
	if err := os.WriteFile(filepath.Join(sharedDir, "deja.md"), []byte(dejaCard), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Fresh card (commit at 10:00Z <= Updated 12:00Z): no staleness tag.
	freshOut := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-stale-1","cwd":%q}`, daemonFile, repo))
	if !strings.Contains(freshOut, "in wiki/topics/deja.md [Board: #deja]: [C3] Single-Process RCU Daemon") {
		t.Fatalf("expected deja.md C3 injection, got:\n%s", freshOut)
	}
	if strings.Contains(freshOut, "[stale:") {
		t.Fatalf("fresh card must not emit staleness warning, got:\n%s", freshOut)
	}

	// 2. Commit after Updated touching only an unanchored file: still no staleness tag.
	if err := os.WriteFile(otherFile, []byte("package main\nfunc other() { _ = 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("2026-12-10T10:00:00Z", "add", "cmd/deja/other.go")
	gitRun("2026-12-10T10:00:00Z", "commit", "-m", "touch unanchored file")

	unanchoredOut := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-stale-2","cwd":%q}`, daemonFile, repo))
	if strings.Contains(unanchoredOut, "[stale:") {
		t.Fatalf("unanchored file commit must not trigger staleness warning, got:\n%s", unanchoredOut)
	}

	// 3. Commit after Updated touching anchored cmd/deja/daemon.go: appends concise staleness tag.
	if err := os.WriteFile(daemonFile, []byte("package main\nfunc runDaemon() { _ = 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("2026-12-11T15:30:00Z", "add", "cmd/deja/daemon.go")
	gitRun("2026-12-11T15:30:00Z", "commit", "-m", "update daemon")

	staleOut := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-stale-3","cwd":%q}`, daemonFile, repo))
	wantTag := "[stale: cmd/deja/daemon.go changed since " + cardUpdated + "]"
	if !strings.Contains(staleOut, wantTag) {
		t.Fatalf("expected staleness warning %q, got:\n%s", wantTag, staleOut)
	}

	// 4. stripTopicFactSuffix / dedupeFact ignore the trailing [stale: ...] tag.
	staleTail := " — in wiki/topics/deja.md [Board: #deja]: [C3] Single-Process RCU Daemon " + wantTag
	cleanTail := " — in wiki/topics/deja.md [Board: #deja]: [C3] Single-Process RCU Daemon"
	if got := stripTopicFactSuffix(staleTail); got != cleanTail {
		t.Fatalf("stripTopicFactSuffix(stale) = %q, want %q", got, cleanTail)
	}
	if dedupeFact("daemon.go"+staleTail) != dedupeFact("topic wiki/topics/deja.md [Board: #deja]: [C3] Single-Process RCU Daemon") {
		t.Fatalf("dedupeFact mismatch with staleness suffix")
	}

	// 5. Non-git directory is a clean best-effort no-op.
	nonGitDir := filepath.Join(tmp, "plain-dir")
	if err := os.MkdirAll(nonGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if tag := wikiTopicStalenessTag(nonGitDir, nonGitDir, dejaCard, "cmd/deja/daemon.go"); tag != "" {
		t.Fatalf("non-git dir must produce empty staleness tag, got %q", tag)
	}
}

func TestWikiTopicCardMultiDirSiblingDiscoveryAndPolicyGates(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)

	sep := string(os.PathListSeparator)
	promptRun := func(sessID, cwd, text string) string {
		t.Helper()
		payload := fmt.Sprintf(`{"prompt":%q,"session_id":%q,"cwd":%q}`, text, sessID, cwd)
		var out strings.Builder
		if err := runHookPrompt(dir, strings.NewReader(payload), &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	makeRepoFile := func(baseDir, repoName, rel, body string) (string, string) {
		t.Helper()
		repoRoot := filepath.Join(baseDir, repoName)
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return repoRoot, full
	}

	// (a) filepath.SplitList multi-dir DEJA_TOPIC_CARDS_DIR & DEJA_TOPICS_DIR (first dir wins on duplicate slug).
	dir1 := filepath.Join(tmp, "split-dir-1")
	dir2 := filepath.Join(tmp, "split-dir-2")
	for _, d := range []string{dir1, dir2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	apinetDir1 := `# TOPIC: apinet

Topic: apinet
Board: #apinet

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Primary Dir1 Apinet Rule**: Validate upstream mTLS in ` + "`cmd/relay/main.go`" + `.
`
	apinetDir2 := `# TOPIC: apinet

Topic: apinet
Board: #apinet-old

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Shadowed Dir2 Apinet Rule**: Obsolete fallback rule in ` + "`cmd/relay/main.go`" + `.
`
	phasmaDir2 := `# TOPIC: phasma

Topic: phasma
Board: #phasma

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **MultiDir Phasma Rule**: Never mutate GeoHub in ` + "`smartsub/sub.py`" + `.
`
	if err := os.WriteFile(filepath.Join(dir1, "apinet.md"), []byte(apinetDir1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "apinet.md"), []byte(apinetDir2), 0o644); err != nil {
		t.Fatal(err)
	}
	phasmaCardFile := filepath.Join(dir2, "phasma.md")
	if err := os.WriteFile(phasmaCardFile, []byte(phasmaDir2), 0o644); err != nil {
		t.Fatal(err)
	}

	envRepos := filepath.Join(tmp, "env-repos")
	apinetEnvRoot, apinetEnvFile := makeRepoFile(envRepos, "apinet-core", "cmd/relay/main.go", "package main\n")
	phasmaEnvRoot, phasmaEnvFile := makeRepoFile(envRepos, "phasma-core", "smartsub/sub.py", "def run():\n    return 0\n")

	multiEnv := dir1 + sep + "  " + dir2 + "  " + sep + "off"
	t.Setenv(envTopicCardsDir, multiEnv)

	outEnvApinet := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-mdir-1","cwd":%q}`, apinetEnvFile, apinetEnvRoot))
	if !strings.Contains(outEnvApinet, "Primary Dir1 Apinet Rule") || strings.Contains(outEnvApinet, "Shadowed Dir2 Apinet Rule") {
		t.Fatalf("expected dir1 to win duplicate apinet.md in DEJA_TOPIC_CARDS_DIR, got:\n%s", outEnvApinet)
	}
	outEnvPhasma := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-mdir-2","cwd":%q}`, phasmaEnvFile, phasmaEnvRoot))
	if !strings.Contains(outEnvPhasma, "in wiki/topics/phasma.md [Board: #phasma]: [C3] MultiDir Phasma Rule") {
		t.Fatalf("expected phasma.md from second DEJA_TOPIC_CARDS_DIR entry, got:\n%s", outEnvPhasma)
	}
	if promptPhasma := promptRun("sess-mdir-p1", phasmaEnvRoot, "топик phasma"); !strings.Contains(promptPhasma, "topic wiki/topics/phasma.md [Board: #phasma]: [C3] MultiDir Phasma Rule") {
		t.Fatalf("expected prompt hook to resolve phasma.md from second DEJA_TOPIC_CARDS_DIR entry, got:\n%s", promptPhasma)
	}
	// Self-match guard when reading a card inside the second configured DEJA_TOPIC_CARDS_DIR directory.
	if selfOut := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-mdir-self","cwd":%q}`, phasmaCardFile, phasmaEnvRoot)); selfOut != "" {
		t.Fatalf("expected self-match guard on DEJA_TOPIC_CARDS_DIR card read, got:\n%s", selfOut)
	}

	// Verify DEJA_TOPICS_DIR also supports filepath.SplitList when DEJA_TOPIC_CARDS_DIR is unset.
	if err := os.Unsetenv(envTopicCardsDir); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envTopicsDir, multiEnv)
	outTopicsEnvPhasma := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-mdir-3","cwd":%q}`, phasmaEnvFile, phasmaEnvRoot))
	if !strings.Contains(outTopicsEnvPhasma, "MultiDir Phasma Rule") {
		t.Fatalf("expected DEJA_TOPICS_DIR multi-dir fallback to resolve phasma.md, got:\n%s", outTopicsEnvPhasma)
	}
	if err := os.Unsetenv(envTopicsDir); err != nil {
		t.Fatal(err)
	}

	// (b) Sibling-repo filepath.Dir(activeRepoRoot)/*/wiki/topics cross-repo resolution without env vars or ~/Projects.
	forgeOrg := filepath.Join(tmp, "custom-src", "forge-host", "team")
	sibApinetCore, sibRelayFile := makeRepoFile(forgeOrg, "apinet-core", "cmd/relay/main.go", "package main\n")
	sibApinetOps, sibCardFile := makeRepoFile(forgeOrg, "apinet-ops", "wiki/topics/apinet.md", `# TOPIC: apinet

Topic: apinet
Board: #apinet

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Sibling Apinet Ops Guard**: Keep `+"`cmd/relay/main.go`"+` zero-downtime during reload.
`)
	_ = sibApinetOps
	sibBillingRoot, sibBillingFile := makeRepoFile(forgeOrg, "billing-service", "cmd/server/main.go", "package main\n")

	sibFileOut := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-sib-1","cwd":%q}`, sibRelayFile, sibApinetCore))
	if !strings.Contains(sibFileOut, "in wiki/topics/apinet.md [Board: #apinet]: [C3] Sibling Apinet Ops Guard") {
		t.Fatalf("expected apinet-core file touch to discover sibling apinet-ops/wiki/topics/apinet.md, got:\n%s", sibFileOut)
	}
	sibPromptOut := promptRun("sess-sib-p1", sibApinetCore, "топик apinet")
	if !strings.Contains(sibPromptOut, "topic wiki/topics/apinet.md [Board: #apinet]: [C3] Sibling Apinet Ops Guard") {
		t.Fatalf("expected apinet-core prompt hook to discover sibling apinet-ops/wiki/topics/apinet.md, got:\n%s", sibPromptOut)
	}
	// Cross-repo self-match guard: reading apinet-ops/wiki/topics/apinet.md from cwd=apinet-core stays silent.
	if sibSelf := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-sib-self","cwd":%q}`, sibCardFile, sibApinetCore)); sibSelf != "" {
		t.Fatalf("expected cross-repo self-match guard on sibling wiki/topics/apinet.md, got:\n%s", sibSelf)
	}
	// Unrelated sibling repo must not leak apinet.md.
	if leakOut := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-sib-leak","cwd":%q}`, sibBillingFile, sibBillingRoot)); strings.Contains(leakOut, "wiki/topics/") {
		t.Fatalf("unrelated sibling repo leaked apinet.md:\n%s", leakOut)
	}

	// In-repo <activeRepoRoot>/wiki/topics takes precedence over sibling dirs while still falling back for unmigrated/sibling cards.
	localTopics := filepath.Join(sibApinetCore, "wiki", "topics")
	if err := os.MkdirAll(localTopics, 0o755); err != nil {
		t.Fatal(err)
	}
	localRelayCard := `# TOPIC: relay

Topic: relay
Board: #apinet-local

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **In-Repo Relay Queue Law**: Bound queue capacity in ` + "`cmd/relay/queue.go`" + `.
`
	if err := os.WriteFile(filepath.Join(localTopics, "relay.md"), []byte(localRelayCard), 0o644); err != nil {
		t.Fatal(err)
	}
	localQueueFile := filepath.Join(sibApinetCore, "cmd", "relay", "queue.go")
	if err := os.WriteFile(localQueueFile, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inRepoOut := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-sib-inrepo","cwd":%q}`, localQueueFile, sibApinetCore))
	if !strings.Contains(inRepoOut, "in wiki/topics/relay.md [Board: #apinet-local]: [C3] In-Repo Relay Queue Law") {
		t.Fatalf("expected in-repo wiki/topics/relay.md to take precedence, got:\n%s", inRepoOut)
	}
	fallbackPromptOut := promptRun("sess-sib-fb-prompt", sibApinetCore, "топик apinet")
	if !strings.Contains(fallbackPromptOut, "topic wiki/topics/apinet.md [Board: #apinet]: [C3] Sibling Apinet Ops Guard") {
		t.Fatalf("expected prompt hook to fall back to sibling apinet-ops even when in-repo wiki/topics exists, got:\n%s", fallbackPromptOut)
	}

	// (c) Policy gate blocking an ignored sibling repo's topics dir (and symlinked ignored vault).
	sibPhasmaCore, sibPhasmaFile := makeRepoFile(forgeOrg, "phasma-core", "cmd/node/main.go", "package main\n")
	_, _ = makeRepoFile(forgeOrg, "phasma-ops", "wiki/topics/phasma.md", `# TOPIC: phasma

Topic: phasma
Board: #phasma

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Private Phasma Sibling Rule**: Rotate donor keys atomically in `+"`cmd/node/main.go`"+`.
`)
	allowedBefore := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-pol-before","cwd":%q}`, sibPhasmaFile, sibPhasmaCore))
	if !strings.Contains(allowedBefore, "Private Phasma Sibling Rule") {
		t.Fatalf("expected phasma-ops sibling card before policy ignore, got:\n%s", allowedBefore)
	}

	// Same-named card in an earlier alphabetical sibling (apinet-core/wiki/topics/relay.md)
	// that does NOT match zeta-core must not poison seenCards and shadow zeta-ops/wiki/topics/relay.md.
	sibZetaCore, sibZetaRelayFile := makeRepoFile(forgeOrg, "zeta-core", "cmd/relay/queue.go", "package main\n")
	_, _ = makeRepoFile(forgeOrg, "zeta-ops", "wiki/topics/relay.md", `# TOPIC: relay

Topic: relay
Board: #zeta-relay

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Zeta Relay Law**: Preserve relay ordering in `+"`cmd/relay/queue.go`"+`.

## 4. Connections & Canonical Pointers (C4)
- [queue.go](file://`+filepath.ToSlash(sibZetaRelayFile)+`)
`)
	relayCrossOut := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-seen-cards-relay","cwd":%q}`, sibZetaRelayFile, sibZetaCore))
	if !strings.Contains(relayCrossOut, "Zeta Relay Law") {
		t.Fatalf("earlier non-matching sibling relay.md poisoned seenCards for zeta-core:\n%s", relayCrossOut)
	}

	policyPath := filepath.Join(tmp, "policy.json")
	if err := os.WriteFile(policyPath, []byte(`{"ignore":["*phasma-ops*","*secret-vault*"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", policyPath)

	if blockedFile := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-pol-after-file","cwd":%q}`, sibPhasmaFile, sibPhasmaCore)); strings.Contains(blockedFile, "wiki/topics/") {
		t.Fatalf("policy ignore failed to block ignored sibling repo phasma-ops on file touch:\n%s", blockedFile)
	}
	if blockedPrompt := promptRun("sess-pol-after-prompt", sibPhasmaCore, "топик phasma"); strings.Contains(blockedPrompt, "wiki/topics/") {
		t.Fatalf("policy ignore failed to block ignored sibling repo phasma-ops on prompt hook:\n%s", blockedPrompt)
	}

	// Symlinked sibling topics dir pointing into an ignored vault must also be blocked.
	vaultTopics := filepath.Join(tmp, "secret-vault", "topics")
	if err := os.MkdirAll(vaultTopics, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultTopics, "korol.md"), []byte("# TOPIC: korol\nTopic: korol\nBoard: #infra\n\n## 3. Constraints (C3)\n1. **Vault Secret Rule**: Must stay blocked.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sibKorolCore, sibKorolFile := makeRepoFile(forgeOrg, "korol-core", "cmd/agent/main.go", "package main\n")
	sibKorolOps := filepath.Join(forgeOrg, "korol-ops")
	if err := os.MkdirAll(filepath.Join(sibKorolOps, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sibKorolOps, "wiki"), 0o755); err != nil {
		t.Fatal(err)
	}
	if symlinkErr := os.Symlink(vaultTopics, filepath.Join(sibKorolOps, "wiki", "topics")); symlinkErr == nil {
		if blockedSymFile := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-pol-sym-file","cwd":%q}`, sibKorolFile, sibKorolCore)); strings.Contains(blockedSymFile, "wiki/topics/") {
			t.Fatalf("symlink ignore gate failed to block symlinked vault topics on file touch:\n%s", blockedSymFile)
		}
		if blockedSymPrompt := promptRun("sess-pol-sym-prompt", sibKorolCore, "топик korol"); strings.Contains(blockedSymPrompt, "wiki/topics/") {
			t.Fatalf("symlink ignore gate failed to block symlinked vault topics on prompt hook:\n%s", blockedSymPrompt)
		}
	}
}

func TestWikiTopicCardConfiguredRootsLocalPriorityUmbrellaAndDoctor(t *testing.T) {
	tmp := hermeticEnv(t)
	dir := filepath.Join(tmp, "index.db")
	t.Setenv("DEJA_INDEX_DIR", dir)
	unsetTestEnv(t, envTopicCardsDir, envTopicsDir, envUmbrellaRoots)

	home := os.Getenv("HOME")
	externalBase := filepath.Join(tmp, "external-roots")
	beanpTopics := filepath.Join(externalBase, "beanp", "wiki", "topics")
	homelabTopics := filepath.Join(externalBase, "homelab-infra", "wiki", "topics")
	apinetTopics := filepath.Join(externalBase, "apinet-ops", "wiki", "topics")
	for _, d := range []string{beanpTopics, homelabTopics, apinetTopics} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	writeCard := func(topicsDir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(topicsDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeCard(beanpTopics, "deja.md", `# TOPIC: deja

Topic: deja
Board: #deja

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Configured Root Deja Rule**: Always preserve shadow-free vet in `+"`cmd/deja/daemon.go`"+`.
`)
	writeCard(homelabTopics, "homelab.md", `# TOPIC: homelab

Topic: homelab
Board: #infra
Aliases: homelab-infra, korol-config

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Configured Root Homelab Rule**: Validate systemd units before reload in `+"`systemd/korol.service`"+`.
`)
	writeCard(apinetTopics, "apinet.md", `# TOPIC: apinet

Topic: apinet
Board: #apinet

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Configured Root Apinet Rule**: Keep zero-downtime reload in `+"`cmd/gateway/main.go`"+`.
`)

	// Create repos outside externalBase so only [topics] roots can find these cards.
	workBase := filepath.Join(tmp, "work-repos")
	makeRepoFile := func(repoName, rel, body string) (string, string) {
		t.Helper()
		repoRoot := filepath.Join(workBase, repoName)
		full := filepath.Join(repoRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return repoRoot, full
	}

	dejaRoot, dejaFile := makeRepoFile("deja-vu", "cmd/deja/daemon.go", "package main\n")
	korolRoot, korolFile := makeRepoFile("korol-config", "systemd/korol.service", "[Unit]\n")
	apinetRoot, apinetGatewayFile := makeRepoFile("apinet-core", "cmd/gateway/main.go", "package main\n")
	apinetLocalRelayFile := filepath.Join(apinetRoot, "cmd", "relay", "queue.go")
	if err := os.MkdirAll(filepath.Dir(apinetLocalRelayFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(apinetLocalRelayFile, []byte("package relay\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	apinetLocalTopics := filepath.Join(apinetRoot, "wiki", "topics")
	if err := os.MkdirAll(apinetLocalTopics, 0o755); err != nil {
		t.Fatal(err)
	}
	writeCard(apinetLocalTopics, "relay.md", `# TOPIC: relay

Topic: relay
Board: #apinet-local

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Local Priority Relay Rule**: Cap queue size in `+"`cmd/relay/queue.go`"+`.
`)
	// Shadowed relay.md in configured root must lose to local apinet-core/wiki/topics/relay.md.
	writeCard(apinetTopics, "relay.md", `# TOPIC: relay

Topic: relay
Board: #apinet-remote

## 3. Constraints & Non-Negotiable Invariants (C3)
1. **Remote Shadowed Relay Rule**: Should never beat local repo wiki/topics.
`)

	// Symlink to apinetLocalTopics inside configured roots verifies canonical/SameFile dedupe.
	apinetLocalLink := filepath.Join(tmp, "apinet-local-topics-link")
	_ = os.Symlink(apinetLocalTopics, apinetLocalLink)

	cfgPath := filepath.Join(tmp, "config.toml")
	cfgSrc := fmt.Sprintf(`
[topics]
roots = [
  %q,
  %q,
  %q,
  %q,
  %q,
]

[workspace]
umbrella_roots = [%q]
`, filepath.ToSlash(beanpTopics), filepath.ToSlash(homelabTopics), filepath.ToSlash(apinetTopics), filepath.ToSlash(apinetLocalTopics), filepath.ToSlash(apinetLocalLink), filepath.ToSlash(workBase))
	if err := os.WriteFile(cfgPath, []byte(cfgSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_CONFIG_FILE", cfgPath)

	// Doctor config report recognizes topics.roots and workspace.umbrella_roots with zero unknown keys.
	docCfg := collectDoctorConfig()
	if docCfg == nil || !docCfg.Valid || len(docCfg.Unknown) != 0 {
		t.Fatalf("unexpected doctor config report: %+v", docCfg)
	}
	joinedKeys := strings.Join(docCfg.Keys, ",")
	if !strings.Contains(joinedKeys, "topics.roots") || !strings.Contains(joinedKeys, "workspace.umbrella_roots") {
		t.Fatalf("doctor config keys = %v, want topics.roots and workspace.umbrella_roots", docCfg.Keys)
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

	// 1. deja-vu (no local wiki/topics/) resolves beanp/wiki/topics/deja.md via [topics] roots.
	if out := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-cfg-1","cwd":%q}`, dejaFile, dejaRoot)); !strings.Contains(out, "Configured Root Deja Rule") {
		t.Fatalf("deja-vu failed to load deja.md from [topics] roots:\n%s", out)
	}

	// 2. korol-config (no local wiki/topics/) resolves homelab-infra/wiki/topics/homelab.md via [topics] roots.
	if out := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-cfg-2","cwd":%q}`, korolFile, korolRoot)); !strings.Contains(out, "Configured Root Homelab Rule") {
		t.Fatalf("korol-config failed to load homelab.md from [topics] roots:\n%s", out)
	}

	// 3. apinet-core (HAS local wiki/topics/) gives local relay.md highest priority AND still finds configured apinet.md.
	if out := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-cfg-3a","cwd":%q}`, apinetLocalRelayFile, apinetRoot)); !strings.Contains(out, "Local Priority Relay Rule") || strings.Contains(out, "Remote Shadowed Relay Rule") {
		t.Fatalf("expected local relay.md to beat configured root:\n%s", out)
	}
	if out := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-cfg-3b","cwd":%q}`, apinetGatewayFile, apinetRoot)); !strings.Contains(out, "Configured Root Apinet Rule") {
		t.Fatalf("expected apinet-core to still resolve apinet.md from configured [topics] roots:\n%s", out)
	}
	// Verify resolveSharedTopicCardsDirs deduplicates local wiki/topics and its symlink.
	for _, shared := range resolveSharedTopicCardsDirs(apinetRoot) {
		if filepath.Clean(shared) == filepath.Clean(apinetLocalTopics) || filepath.Clean(shared) == filepath.Clean(apinetLocalLink) {
			t.Fatalf("resolveSharedTopicCardsDirs did not deduplicate local wiki/topics: %q", shared)
		}
	}

	// 4. Umbrella dir ($HOME, no .git) resolves cards from all three configured roots.
	if out := promptRun("sess-umb-1", home, "топик deja"); !strings.Contains(out, "Configured Root Deja Rule") {
		t.Fatalf("umbrella $HOME prompt failed to resolve deja.md:\n%s", out)
	}
	if out := promptRun("sess-umb-2", home, "топик homelab"); !strings.Contains(out, "Configured Root Homelab Rule") {
		t.Fatalf("umbrella $HOME prompt failed to resolve homelab.md:\n%s", out)
	}
	if out := promptRun("sess-umb-3", home, "топик apinet"); !strings.Contains(out, "Configured Root Apinet Rule") {
		t.Fatalf("umbrella $HOME prompt failed to resolve apinet.md:\n%s", out)
	}

	// 5. Explicit disable DEJA_TOPICS_DIR=off and DEJA_TOPIC_CARDS_DIR=off silence configured roots.
	t.Setenv(envTopicsDir, "off")
	if out := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-cfg-off1","cwd":%q}`, dejaFile, dejaRoot)); strings.Contains(out, "wiki/topics/") {
		t.Fatalf("DEJA_TOPICS_DIR=off should silence configured [topics] roots:\n%s", out)
	}
	if err := os.Unsetenv(envTopicsDir); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envTopicCardsDir, "off")
	if out := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-cfg-off2","cwd":%q}`, dejaFile, dejaRoot)); strings.Contains(out, "wiki/topics/") {
		t.Fatalf("DEJA_TOPIC_CARDS_DIR=off should silence configured [topics] roots:\n%s", out)
	}
	if err := os.Unsetenv(envTopicCardsDir); err != nil {
		t.Fatal(err)
	}

	// 6. Umbrella discovery via [workspace] umbrella_roots when [topics] roots is omitted.
	umbCfgPath := filepath.Join(tmp, "umbrella-only.toml")
	if err := os.WriteFile(umbCfgPath, []byte(fmt.Sprintf("[workspace]\numbrella_roots = [%q]\n", filepath.ToSlash(externalBase))), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_CONFIG_FILE", umbCfgPath)
	if out := toolHookRun(t, fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":%q},"session_id":"sess-cfg-umb","cwd":%q}`, dejaFile, dejaRoot)); !strings.Contains(out, "Configured Root Deja Rule") {
		t.Fatalf("expected [workspace] umbrella_roots fallback to discover externalBase/beanp/wiki/topics/deja.md:\n%s", out)
	}
}
