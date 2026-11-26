package sources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseCarveFileRecoversFromUnclosedFenceAtTurnAnchor(t *testing.T) {
	crv := `---
id: "gemini:test-fence-recovery"
title: "Fence recovery check"
created_at: "2026-11-25T10:00:00Z"
updated_at: "2026-11-25T10:05:00Z"
---

{#turn-1 date="2026-11-25T10:00:00Z"}
::: turn [#1 id="t1"]
:::: user
Show me an example markdown snippet with an unclosed fence.
::::
:::: model
Here is an unclosed code block example:
` + "```markdown\n" + `some example line that never closes
::::
:::

{#turn-2 date="2026-11-25T10:05:00Z"}
::: turn [#2 id="t2"]
:::: user
EverMemOS uses graphs and structured memory benchmarks?
::::
:::: model
Yes, EverMemOS combines episodic and semantic memory layers.
::::
:::
`
	p := filepath.Join(t.TempDir(), "test-fence-recovery.crv")
	if err := os.WriteFile(p, []byte(crv), 0o644); err != nil {
		t.Fatal(err)
	}
	ss, err := ParseGeminiWebFile(p)
	if err != nil {
		t.Fatalf("ParseGeminiWebFile: %v", err)
	}
	if len(ss) != 1 {
		t.Fatalf("got %d sessions, want 1", len(ss))
	}
	foundTurn2User := false
	foundTurn2Model := false
	for _, m := range ss[0].Messages {
		if m.Role == "user" && strings.Contains(m.Text, "EverMemOS uses graphs") {
			foundTurn2User = true
		}
		if m.Role == "assistant" && strings.Contains(m.Text, "episodic and semantic memory layers") {
			foundTurn2Model = true
		}
	}
	if !foundTurn2User || !foundTurn2Model {
		t.Fatalf("turn 2 swallowed by unclosed fence in turn 1: messages=%+v", ss[0].Messages)
	}
}
