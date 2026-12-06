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
