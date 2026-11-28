package sources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/model"
)

func TestParseCarveAiModeNestedContainersAndSources(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bb9aa9d83616c76c-minecraft-horizon.crv")
	body := `---yaml
id: "ai-mode:bb9aa9d83616c76c"
chat_id: "bb9aa9d83616c76c"
title: "minecraft horizon"
generator: "gorge:ai-mode@1"
account: "user@example.com"
created_at: "2026-11-24T02:07:28.833989Z"
updated_at: "2026-11-24T09:53:31.786986"
tags:
  - "ai-mode"
  - "rich-enriched"
---

{#turn-t_1 .ai-mode-turn turn-id="t_1" turn-num=1 date="2026-11-24T02:07:28.833989Z" attachments="[{\"kind\":\"answer_image\"}]"}
::: turn [#1 id="t_1"]
::: user
minecraft horizon
:::

::: thoughts "Thinking"
secret internal reasoning should be skipped by default
:::

::: model
*Horizon* is a Rust reimplementation.

::: >
Quoted block inside model must NOT close model early!
:::

And here is a code fence containing colons:

` + "```carve" + `
:::
::: user
literal fence inside code
:::
` + "```" + `

Trailing sentence after nested containers.
:::

::: sources
- [Horizon](https://playhorizon.dev/) ` + "`(playhorizon.dev)`" + ` — Rust MC
:::

::: media
- ![img.jpg](attachments/img.jpg)
:::
:::
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	ss, err := ParseAiModeFile(path)
	if err != nil {
		t.Fatalf("ParseAiModeFile: %v", err)
	}
	if len(ss) != 1 {
		t.Fatalf("sessions = %d, want 1", len(ss))
	}
	s := ss[0]
	// ai-mode is a flat archive harness without workspace attribution; only
	// Harness identifies it, never a synthetic Project matching Harness.
	if s.Harness != "ai-mode" || s.ID != "bb9aa9d83616c76c" || s.Project != "" {
		t.Fatalf("header = (%q, %q, %q), want (ai-mode, bb9aa9d83616c76c, \"\")", s.Harness, s.ID, s.Project)
	}
	if s.Title != "minecraft horizon" {
		t.Fatalf("title = %q, want %q", s.Title, "minecraft horizon")
	}
	if len(s.Messages) != 2 {
		t.Fatalf("messages = %d, want 2: %+v", len(s.Messages), s.Messages)
	}
	if s.Messages[0].Role != model.RoleUser || s.Messages[0].Text != "minecraft horizon" {
		t.Fatalf("msg[0] = %+v", s.Messages[0])
	}
	ans := s.Messages[1].Text
	if s.Messages[1].Role != model.RoleAssistant {
		t.Fatalf("msg[1].Role = %q, want assistant", s.Messages[1].Role)
	}
	if strings.Contains(ans, "secret internal reasoning") {
		t.Errorf("thoughts leaked into assistant text by default: %q", ans)
	}
	for _, want := range []string{
		"Quoted block inside model must NOT close model early!",
		"literal fence inside code",
		"Trailing sentence after nested containers.",
		"playhorizon.dev",
	} {
		if !strings.Contains(ans, want) {
			t.Errorf("assistant text missing %q:\n%s", want, ans)
		}
	}
	if strings.Contains(ans, "attachments/img.jpg") {
		t.Errorf("media block leaked into assistant text: %q", ans)
	}

	// Opt-in thoughts via DEJA_CARVE_THOUGHTS=1.
	t.Setenv("DEJA_CARVE_THOUGHTS", "1")
	ss2, err := ParseAiModeFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ss2[0].Messages[1].Text, "secret internal reasoning") {
		t.Errorf("expected thoughts when DEJA_CARVE_THOUGHTS=1")
	}
}

func TestParseCarveGeminiWebBranchAndHorizontalRuleInUser(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "31771a80939e79a6-branch.crv")
	body := `---yaml
id: "gemini:31771a80939e79a6"
chat_id: "31771a80939e79a6"
title: "Branched chat"
generator: "gorge:gemini@1"
branched_from: "f826bbb999cd84ac@r_ba7003a3a39a4f14"
created_at: "2026-09-10T05:55:45.544Z"
updated_at: "2026-11-22T21:42:09.659335"
---

{#turn-1 .gemini-turn turn-id="1" turn-num=1 date="2026-09-10T08:54:58+03:00"}
::: turn [#1 id="1"]
::: user
---

Hello after thematic break
:::

::: model
Hi back!
:::
:::
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	ss, err := ParseGeminiWebFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 1 {
		t.Fatalf("sessions = %d, want 1", len(ss))
	}
	s := ss[0]
	if s.Harness != "gemini-web" || s.ID != "31771a80939e79a6" || s.Project != "" {
		t.Fatalf("got (%q, %q, %q), want (gemini-web, 31771a80939e79a6, \"\")", s.Harness, s.ID, s.Project)
	}
	if s.Kind != model.KindFork || s.Parent != "f826bbb999cd84ac" {
		t.Fatalf("lineage = (%q, %q), want (fork, f826bbb999cd84ac)", s.Kind, s.Parent)
	}
	if len(s.Messages) != 2 || !strings.Contains(s.Messages[0].Text, "Hello after thematic break") {
		t.Fatalf("messages = %+v", s.Messages)
	}
	if s.Started.IsZero() || s.Updated.IsZero() {
		t.Fatalf("zero timestamps: started=%v updated=%v", s.Started, s.Updated)
	}
	// updated_at (offline recompile stamp on Nov 22) must NOT overwrite the
	// actual Sep 10 conversation timeline when turn/created timestamps exist.
	if s.Updated.Month() != 9 || s.Updated.Day() != 10 {
		t.Fatalf("Updated = %v, want Sep 10 (not offline recompile updated_at)", s.Updated)
	}
}

func TestCarveDiscoverySkipsAttachmentsAndAutomatedAndDedupes(t *testing.T) {
	root := t.TempDir()
	aiDir := filepath.Join(root, "ai-mode")
	gemDir := filepath.Join(root, "gemini")
	wikiDir := filepath.Join(root, "wiki")
	for _, d := range []string{
		aiDir,
		filepath.Join(aiDir, "attachments"),
		gemDir,
		filepath.Join(gemDir, ".automated"),
		wikiDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	write := func(p, content string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	turnDoc := "---yaml\nid: \"x\"\ntitle: \"T\"\n---\n::: turn\n::: user\nhi\n:::\n::: model\nok\n:::\n:::\n"
	write(filepath.Join(aiDir, "a1.crv"), turnDoc)
	write(filepath.Join(aiDir, "attachments", "att.crv"), turnDoc)
	write(filepath.Join(gemDir, "g1.crv"), turnDoc)
	write(filepath.Join(gemDir, ".automated", "eval.crv"), turnDoc)
	write(filepath.Join(wikiDir, "note.crv"), "---yaml\ntitle: \"Wiki Note\"\n---\n# Wiki Note\n\nPlain Carve note body.\n")

	t.Setenv("DEJA_AIMODE_ROOT", aiDir)
	t.Setenv("DEJA_GEMINI_WEB_ROOT", gemDir)
	// Point DEJA_CARVE_ROOTS at the parent directory holding all three:
	// ai-mode and gemini must NOT be double-indexed under carve!
	t.Setenv("DEJA_CARVE_ROOTS", root)

	if got := AiModeFiles(); len(got) != 1 || filepath.Base(got[0]) != "a1.crv" {
		t.Fatalf("AiModeFiles = %v, want [a1.crv]", got)
	}
	if got := GeminiWebFiles(); len(got) != 1 || filepath.Base(got[0]) != "g1.crv" {
		t.Fatalf("GeminiWebFiles = %v, want [g1.crv]", got)
	}
	if got := CarveFiles(); len(got) != 1 || filepath.Base(got[0]) != "note.crv" {
		t.Fatalf("CarveFiles = %v, want [note.crv] only", got)
	}

	// Plain non-turn .crv note fallback works.
	ss, err := ParseCarveFile(filepath.Join(wikiDir, "note.crv"))
	if err != nil || len(ss) != 1 {
		t.Fatalf("ParseCarveFile = (%v, %v)", ss, err)
	}
	if ss[0].Harness != "carve" || ss[0].Project != "wiki" || ss[0].Title != "Wiki Note" {
		t.Fatalf("plain carve session = %+v", ss[0])
	}
	if !strings.Contains(ss[0].Messages[0].Text, "Plain Carve note body.") {
		t.Fatalf("plain carve body = %q", ss[0].Messages[0].Text)
	}
}

func TestCarveAiModeAndGeminiWebFlatVsNestedProject(t *testing.T) {
	base := t.TempDir()
	aiRoot := filepath.Join(base, "ai-mode")
	aiSub := filepath.Join(aiRoot, "alpha-app")
	gemRoot := filepath.Join(base, "gemini")
	gemAuto := filepath.Join(gemRoot, ".automated")
	gemSub := filepath.Join(gemRoot, "beta-app")
	for _, d := range []string{aiSub, gemAuto, gemSub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DEJA_AIMODE_ROOT", aiRoot)
	t.Setenv("DEJA_GEMINI_WEB_ROOT", gemRoot)

	doc := "---yaml\nid: \"s1\"\ntitle: \"T\"\ngenerator: \"gorge:gemini@1\"\n---\n::: turn\n::: user\nhi\n:::\n::: model\nok\n:::\n:::\n"
	write := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	aiFlat := filepath.Join(aiRoot, "flat.crv")
	aiNested := filepath.Join(aiSub, "nested.crv")
	gemFlat := filepath.Join(gemRoot, "flat.crv")
	gemHidden := filepath.Join(gemAuto, "auto.crv")
	gemNested := filepath.Join(gemSub, "nested.crv")
	for _, p := range []string{aiFlat, aiNested, gemFlat, gemHidden, gemNested} {
		write(p)
	}

	check := func(parse func(string) ([]model.Session, error), path, wantHarness, wantProj string) {
		t.Helper()
		ss, err := parse(path)
		if err != nil || len(ss) != 1 {
			t.Fatalf("%s -> (%v, %v)", path, ss, err)
		}
		if ss[0].Harness != wantHarness || ss[0].Project != wantProj {
			t.Fatalf("%s -> Harness=%q Project=%q, want (%q, %q)", path, ss[0].Harness, ss[0].Project, wantHarness, wantProj)
		}
	}
	check(ParseAiModeFile, aiFlat, "ai-mode", "")
	check(ParseAiModeFile, aiNested, "ai-mode", "alpha-app")
	check(ParseGeminiWebFile, gemFlat, "gemini-web", "")
	check(ParseGeminiWebFile, gemHidden, "gemini-web", "")
	check(ParseGeminiWebFile, gemNested, "gemini-web", "beta-app")
}
