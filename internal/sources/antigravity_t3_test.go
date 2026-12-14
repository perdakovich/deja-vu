package sources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/model"
)

func wrapT3TurnContent(innerPrompt string, withWorkspaceFolders bool) string {
	var b strings.Builder
	b.WriteString("<USER_REQUEST>\n")
	b.WriteString("<t3_code_instructions>\n")
	b.WriteString("## T3 Code interaction mode: Default\n\n")
	b.WriteString("Prefer making reasonable assumptions and carrying out the user's request. ")
	b.WriteString("If `sudo -n <cmd>` needs a password, run `sudo -S -p '' <cmd> < \"$file\"`.\n")
	b.WriteString("</t3_code_instructions>\n\n")
	b.WriteString("<user_request>\n")
	b.WriteString(innerPrompt)
	b.WriteString("\n</user_request>")
	b.WriteString("<runtime_info>In case you're asked: you are running in T3 Code through the acpRegistry harness, as gemini-4-neon. Link files as [http.ts:42](/abs/path/http.ts:42).</runtime_info>\n\n")
	b.WriteString("<pull_request_linking>\n")
	b.WriteString("Link each PR you create: PR <full URL>, head <SHA>, checks and reviews <state>.\n")
	b.WriteString("</pull_request_linking>\n")
	if withWorkspaceFolders {
		b.WriteString("\n<workspace_folders>\n")
		b.WriteString("- Your working directory: /home/me\n")
		b.WriteString("- deja-vu (Git repository): /home/me/Projects/deja-vu\n")
		b.WriteString("</workspace_folders>\n")
	}
	b.WriteString("</USER_REQUEST>\n")
	b.WriteString("<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-14T03:37:30+03:00.\n</ADDITIONAL_METADATA>\n")
	b.WriteString("<USER_SETTINGS_CHANGE>\nThe user changed setting `Model Selection` from None to Gemini 4 Neon (High).\n</USER_SETTINGS_CHANGE>")
	return b.String()
}

func marshalAntigravityLine(t *testing.T, rec map[string]any) string {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCleanAntigravityUserContentT3WrappersAndSafety(t *testing.T) {
	t.Run("strips full T3 outer envelope and unwraps user_request", func(t *testing.T) {
		want := "fix the flaky timeout in internal/search/bm25.go"
		got := cleanAntigravityUserContent(wrapT3TurnContent(want, true))
		if got != want {
			t.Fatalf("cleanAntigravityUserContent() = %q, want %q", got, want)
		}
	})

	t.Run("preserves inner mentions and unclosed inner tags inside T3 user_request", func(t *testing.T) {
		// Mirrors real sessions da37ec6c and 2fd40fc2 where the prompt inside
		// <user_request> discusses T3/Antigravity wrapper tags (both unclosed
		// and closed/backticked) before the real outer trailing wrappers.
		inner := strings.Join([]string{
			"Why does T3 wrap every turn with (<t3_code_instructions>, <runtime_info>, <pull_request_linking>, and <workspace_folders>)?",
			"- Strip `<t3_code_instructions>...</t3_code_instructions>`",
			"- Unwrap `<user_request>...</user_request>`",
			"- Strip `<runtime_info>...</runtime_info>` and `<pull_request_linking>...</pull_request_linking>`",
			"- Check `<USER_REQUEST>` and `<ADDITIONAL_METADATA>...</ADDITIONAL_METADATA>` too!",
			"",
			"<t3_context version=\"1\">",
			"<context kind=\"image\" id=\"image_1\">name: shot.png</context>",
			"</t3_context>",
		}, "\n")
		got := cleanAntigravityUserContent(wrapT3TurnContent(inner, true))
		if got != inner {
			t.Fatalf("cleanAntigravityUserContent() mangled inner prompt:\ngot:\n%s\n\nwant:\n%s", got, inner)
		}
	})

	t.Run("unwraps standalone user_request without mangling sibling blocks", func(t *testing.T) {
		if got := cleanAntigravityUserContent("<user_request>\nship the fix\n</user_request>"); got != "ship the fix" {
			t.Errorf("standalone <user_request> = %q, want %q", got, "ship the fix")
		}
		sibling := "<user_request>first</user_request> and <user_request>second</user_request>"
		if got := cleanAntigravityUserContent(sibling); got != sibling {
			t.Errorf("sibling <user_request> spans = %q, want %q unchanged", got, sibling)
		}
		unclosedLead := "<user_request> is an opening tag, see <user_request>body</user_request>"
		if got := cleanAntigravityUserContent(unclosedLead); got != unclosedLead {
			t.Errorf("unclosed lead <user_request> = %q, want %q unchanged", got, unclosedLead)
		}
	})

	t.Run("unclosed tags never eat the user prompt", func(t *testing.T) {
		cases := []struct {
			name         string
			in           string
			mustContain  []string
			mustNotMatch []string
		}{
			{
				name:        "unclosed t3_code_instructions",
				in:          "<USER_REQUEST>\n<t3_code_instructions>\nMode: Default\n\nplease keep this real user request\n</USER_REQUEST>",
				mustContain: []string{"please keep this real user request"},
			},
			{
				name:        "unclosed user_request after closed t3_code_instructions",
				in:          "<USER_REQUEST>\n<t3_code_instructions>\nMode: Default\n</t3_code_instructions>\n\n<user_request>\nkeep the body when closing tag is missing\n</USER_REQUEST>",
				mustContain: []string{"keep the body when closing tag is missing"},
				mustNotMatch: []string{
					"Mode: Default",
				},
			},
			{
				name:        "unclosed runtime_info and pull_request_linking",
				in:          "<USER_REQUEST>\ninvestigate why <runtime_info> and <pull_request_linking> leaked into output\n</USER_REQUEST>",
				mustContain: []string{"investigate why <runtime_info> and <pull_request_linking> leaked into output"},
			},
			{
				name:         "unclosed ADDITIONAL_METADATA in prose before real trailing metadata block",
				in:           "<USER_REQUEST>\nwhy is <ADDITIONAL_METADATA> appended after the prompt?\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-14T03:37:30+03:00.\n</ADDITIONAL_METADATA>",
				mustContain:  []string{"why is <ADDITIONAL_METADATA> appended after the prompt?"},
				mustNotMatch: []string{"2026-12-14T03:37:30"},
			},
			{
				name:        "inline prose tags not matching outer wrapper shape stay intact",
				in:          "<USER_REQUEST>\nThe tag <runtime_info>example</runtime_info> is documented alongside <pull_request_linking>example</pull_request_linking>\n</USER_REQUEST>",
				mustContain: []string{"The tag <runtime_info>example</runtime_info> is documented alongside <pull_request_linking>example</pull_request_linking>"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := cleanAntigravityUserContent(tc.in)
				for _, wantSub := range tc.mustContain {
					if !strings.Contains(got, wantSub) {
						t.Errorf("cleanAntigravityUserContent(%q) = %q, missing %q", tc.in, got, wantSub)
					}
				}
				for _, forbidden := range tc.mustNotMatch {
					if strings.Contains(got, forbidden) {
						t.Errorf("cleanAntigravityUserContent(%q) = %q, unexpectedly kept %q", tc.in, got, forbidden)
					}
				}
			})
		}
	})
}

func TestParseAntigravityT3DelegatedVsHumanSessions(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", root)
	t.Setenv("DEJA_INCLUDE_SUBAGENTS", "1")

	writeSession := func(convID string, compactSteps, fullSteps []map[string]any) string {
		t.Helper()
		logsDir := filepath.Join(root, "brain", convID, ".system_generated", "logs")
		if err := os.MkdirAll(logsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		compactPath := filepath.Join(logsDir, "transcript.jsonl")
		cLines := make([]string, 0, len(compactSteps))
		for _, rec := range compactSteps {
			cLines = append(cLines, marshalAntigravityLine(t, rec))
		}
		if err := os.WriteFile(compactPath, []byte(strings.Join(cLines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if len(fullSteps) > 0 {
			fullPath := filepath.Join(logsDir, "transcript_full.jsonl")
			fLines := make([]string, 0, len(fullSteps))
			for _, rec := range fullSteps {
				fLines = append(fLines, marshalAntigravityLine(t, rec))
			}
			if err := os.WriteFile(fullPath, []byte(strings.Join(fLines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return compactPath
	}

	// 1. T3 delegate_task subagent (modeled after live 4780c337) where compact
	// transcript.jsonl middle-truncates <t3_code_instructions>...</user_request>
	// and sibling transcript_full.jsonl holds the full T3 envelope.
	delegatePrompt := "[T3 Code: the agent in T3 thread \"mcp:launch:0a80accc2b93c7d7\" sent this message, not the user.]\n\n" +
		"Act as the review sub-agent for this task.\n\n" +
		"Perform a cold-context review of commit 2b869703a."
	delegateFullContent := wrapT3TurnContent(delegatePrompt, false)
	delegateCompactContent := "<USER_REQUEST>\n<t3_code_instructions>\n## T3 Code interaction mode: Default\n<truncated 7160 bytes>\ncommit 2b869703a.\n</user_request><runtime_info>running in T3</runtime_info>\n</USER_REQUEST>"

	delegatePath := writeSession("4780c337-7003-4ac9-ad7c-5cab43596aaf",
		[]map[string]any{
			{
				"step_index":       0,
				"source":           "USER_EXPLICIT",
				"type":             "USER_INPUT",
				"created_at":       "2026-12-14T01:47:36Z",
				"truncated_fields": []string{"content"},
				"content":          delegateCompactContent,
			},
			{
				"step_index": 1,
				"source":     "MODEL",
				"type":       "PLANNER_RESPONSE",
				"created_at": "2026-12-14T01:48:00Z",
				"content":    "APPROVE: commit 2b869703a is clean.",
			},
		},
		[]map[string]any{
			{
				"step_index": 0,
				"source":     "USER_EXPLICIT",
				"type":       "USER_INPUT",
				"created_at": "2026-12-14T01:47:36Z",
				"content":    delegateFullContent,
			},
			{
				"step_index": 1,
				"source":     "MODEL",
				"type":       "PLANNER_RESPONSE",
				"created_at": "2026-12-14T01:48:00Z",
				"content":    "APPROVE: commit 2b869703a is clean.",
			},
		},
	)

	// 2. T3 agent-launched worker without "Act as the ... sub-agent" line
	// (modeled after live 2219dacb).
	workerPrompt := "[T3 Code: the agent in T3 thread \"mcp:launch:0a80accc2b93c7d7\" sent this message, not the user.]\n\n" +
		"Implement Phorge T334 in this isolated deja-vu worktree."
	workerFollowup := "[T3 Code: the agent in T3 thread \"mcp:launch:0a80accc2b93c7d7\" sent this message, not the user.]\n\n" +
		"Address review item #1."
	workerPath := writeSession("2219dacb-c6d0-47c6-b2cb-3a3fcca5ded2",
		[]map[string]any{
			{
				"step_index": 0,
				"source":     "USER_EXPLICIT",
				"type":       "USER_INPUT",
				"created_at": "2026-12-14T00:43:08Z",
				"content":    wrapT3TurnContent(workerPrompt, false),
			},
			{
				"step_index": 1,
				"source":     "MODEL",
				"type":       "PLANNER_RESPONSE",
				"created_at": "2026-12-14T00:44:00Z",
				"content":    "Implemented T334.",
			},
			{
				"step_index": 2,
				"source":     "USER_EXPLICIT",
				"type":       "USER_INPUT",
				"created_at": "2026-12-14T00:45:00Z",
				"content":    wrapT3TurnContent(workerFollowup, false),
			},
		},
		nil,
	)

	// 3. T3 delegated child session that ALSO has a native Antigravity subagent
	// descriptor: s.Parent and s.Agent from antigravitySubagentInfo must stay intact.
	nativeParentDir := filepath.Join(root, "brain", "native-parent-conv", ".system_generated", "subagents")
	if err := os.MkdirAll(nativeParentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nativeChildID := "native-t3-child"
	nativeDesc := `{"conversationId":"native-t3-child","subagentDescriptor":{"typeName":"self","role":"Disjoint Worker"},"workspaceUris":["file:///Users/me/coding/deja-vu"]}`
	if err := os.WriteFile(filepath.Join(nativeParentDir, nativeChildID+".json"), []byte(nativeDesc), 0o600); err != nil {
		t.Fatal(err)
	}
	nativeChildPath := writeSession(nativeChildID,
		[]map[string]any{
			{
				"step_index": 0,
				"source":     "USER_EXPLICIT",
				"type":       "USER_INPUT",
				"created_at": "2026-12-14T02:00:00Z",
				"content":    wrapT3TurnContent("Act as the implementation sub-agent for this task.\n\nFix parser.", false),
			},
			{
				"step_index": 1,
				"source":     "MODEL",
				"type":       "PLANNER_RESPONSE",
				"created_at": "2026-12-14T02:01:00Z",
				"content":    "Done.",
			},
		},
		nil,
	)

	// 4. Real human T3 thread that LATER receives both a t3_thread_send
	// "[T3 Code: ...]" message and a "Delegated task node:..." completion
	// (modeled after live da37ec6c / bdba05f6). MUST remain human (Kind == "").
	humanOpening := "why do i get asked for inhibit system sleep when t3 code starts agy-acp?"
	humanLaterAgentSend := "[T3 Code: the agent in T3 thread \"fb0bd09c-5764-4422-9107-efaa46ea04d9\" sent this message, not the user.]\n\nPeer status update from worker."
	humanLaterDelegatedDone := "Delegated task node:delegated-task:1 (Wave 1 audit) in child thread thread:delegated-task:1 [completed]:\nAll checks green."
	humanPath := writeSession("da37ec6c-d98e-47fd-b951-2e50388ac6e8",
		[]map[string]any{
			{
				"step_index":       0,
				"source":           "USER_EXPLICIT",
				"type":             "USER_INPUT",
				"created_at":       "2026-12-13T14:12:49Z",
				"truncated_fields": []string{"content"},
				"content":          "<USER_REQUEST>\n<t3_code_instructions>\nMode: Default\n<truncated 6000 bytes>\n</user_request>\n</USER_REQUEST>",
			},
			{
				"step_index": 1,
				"source":     "MODEL",
				"type":       "PLANNER_RESPONSE",
				"created_at": "2026-12-13T14:13:00Z",
				"content":    "Electron acquires a powerSaveBlocker lock.",
			},
			{
				"step_index": 2,
				"source":     "USER_EXPLICIT",
				"type":       "USER_INPUT",
				"created_at": "2026-12-13T14:20:00Z",
				"content":    wrapT3TurnContent(humanLaterAgentSend, true),
			},
			{
				"step_index": 3,
				"source":     "USER_EXPLICIT",
				"type":       "USER_INPUT",
				"created_at": "2026-12-13T14:25:00Z",
				"content":    wrapT3TurnContent(humanLaterDelegatedDone, true),
			},
		},
		[]map[string]any{
			{
				"step_index": 0,
				"source":     "USER_EXPLICIT",
				"type":       "USER_INPUT",
				"created_at": "2026-12-13T14:12:49Z",
				"content":    wrapT3TurnContent(humanOpening, true),
			},
		},
	)

	// 5. Human thread asking ABOUT "[T3 Code: ...]" on turn 0 — must NOT false-positive.
	humanQuestionAboutBanner := "[T3 Code: ...] why does this prefix show up in my transcript?"
	humanBannerQuestionPath := writeSession("human-banner-question",
		[]map[string]any{
			{
				"step_index": 0,
				"source":     "USER_EXPLICIT",
				"type":       "USER_INPUT",
				"created_at": "2026-12-14T03:00:00Z",
				"content":    wrapT3TurnContent(humanQuestionAboutBanner, false),
			},
		},
		nil,
	)

	// Verify delegatePath (ParseAntigravityFile + ParseAntigravityNewest + AntigravitySubagentFile).
	if !AntigravitySubagentFile(delegatePath) {
		t.Errorf("AntigravitySubagentFile(delegatePath) = false, want true")
	}
	delSS, err := ParseAntigravityFile(delegatePath)
	if err != nil || len(delSS) != 1 {
		t.Fatalf("ParseAntigravityFile(delegatePath) = %v, len=%d", err, len(delSS))
	}
	if delSS[0].Kind != model.KindSubagent || delSS[0].Parent != "" {
		t.Errorf("delegate session meta = kind=%q parent=%q, want kind=%q parent=\"\"", delSS[0].Kind, delSS[0].Parent, model.KindSubagent)
	}
	if delSS[0].Messages[0].Text != delegatePrompt {
		t.Errorf("delegate Messages[0].Text = %q, want %q", delSS[0].Messages[0].Text, delegatePrompt)
	}
	delNewest, err := ParseAntigravityNewest(delegatePath)
	if err != nil || len(delNewest) != 1 {
		t.Fatalf("ParseAntigravityNewest(delegatePath) = %v, len=%d", err, len(delNewest))
	}
	if delNewest[0].Kind != model.KindSubagent || delNewest[0].Messages[0].Text != delegatePrompt {
		t.Errorf("ParseAntigravityNewest(delegatePath) = kind=%q text=%q, want kind=%q text=%q",
			delNewest[0].Kind, delNewest[0].Messages[0].Text, model.KindSubagent, delegatePrompt)
	}

	// Verify workerPath (2219dacb shape).
	if !AntigravitySubagentFile(workerPath) {
		t.Errorf("AntigravitySubagentFile(workerPath) = false, want true")
	}
	workSS, err := ParseAntigravityFile(workerPath)
	if err != nil || len(workSS) != 1 {
		t.Fatalf("ParseAntigravityFile(workerPath) = %v, len=%d", err, len(workSS))
	}
	if workSS[0].Kind != model.KindSubagent {
		t.Errorf("worker session Kind = %q, want %q", workSS[0].Kind, model.KindSubagent)
	}
	if workSS[0].Messages[0].Text != workerPrompt || workSS[0].Messages[2].Text != workerFollowup {
		t.Errorf("worker user turns = [%q, %q], want [%q, %q]",
			workSS[0].Messages[0].Text, workSS[0].Messages[2].Text, workerPrompt, workerFollowup)
	}
	workNewest, err := ParseAntigravityNewest(workerPath)
	if err != nil || len(workNewest) != 1 || workNewest[0].Kind != model.KindSubagent || workNewest[0].Messages[0].Text != workerPrompt {
		t.Errorf("ParseAntigravityNewest(workerPath) = %+v, err=%v", workNewest, err)
	}

	// Verify nativeChildPath preserves s.Parent and s.Agent from antigravitySubagentInfo.
	natSS, err := ParseAntigravityFile(nativeChildPath)
	if err != nil || len(natSS) != 1 {
		t.Fatalf("ParseAntigravityFile(nativeChildPath) = %v, len=%d", err, len(natSS))
	}
	if natSS[0].Kind != model.KindSubagent || natSS[0].Parent != "native-parent-conv" || natSS[0].Agent != "Disjoint Worker" {
		t.Errorf("native+T3 child meta = kind=%q parent=%q agent=%q, want subagent / native-parent-conv / Disjoint Worker",
			natSS[0].Kind, natSS[0].Parent, natSS[0].Agent)
	}
	natNewest, err := ParseAntigravityNewest(nativeChildPath)
	if err != nil || len(natNewest) != 1 || natNewest[0].Kind != model.KindSubagent || natNewest[0].Parent != "native-parent-conv" {
		t.Errorf("ParseAntigravityNewest(nativeChildPath) = %+v, err=%v", natNewest, err)
	}

	// Verify real human thread receiving later t3_thread_send & Delegated task messages stays human.
	if AntigravitySubagentFile(humanPath) {
		t.Errorf("AntigravitySubagentFile(humanPath) = true, want false")
	}
	humSS, err := ParseAntigravityFile(humanPath)
	if err != nil || len(humSS) != 1 {
		t.Fatalf("ParseAntigravityFile(humanPath) = %v, len=%d", err, len(humSS))
	}
	if humSS[0].Kind != "" || humSS[0].IsSpawned() {
		t.Errorf("human T3 session Kind = %q (IsSpawned=%v), want empty human kind", humSS[0].Kind, humSS[0].IsSpawned())
	}
	if humSS[0].Messages[0].Text != humanOpening || humSS[0].Messages[2].Text != humanLaterAgentSend || humSS[0].Messages[3].Text != humanLaterDelegatedDone {
		t.Errorf("human T3 messages = %+v", humSS[0].Messages)
	}
	humNewest, err := ParseAntigravityNewest(humanPath)
	if err != nil || len(humNewest) != 1 || humNewest[0].Kind != "" || humNewest[0].Messages[0].Text != humanOpening {
		t.Errorf("ParseAntigravityNewest(humanPath) = %+v, err=%v", humNewest, err)
	}

	// Verify human thread asking about "[T3 Code: ...]" stays human.
	if AntigravitySubagentFile(humanBannerQuestionPath) {
		t.Errorf("AntigravitySubagentFile(humanBannerQuestionPath) = true, want false")
	}
	hbqSS, err := ParseAntigravityFile(humanBannerQuestionPath)
	if err != nil || len(hbqSS) != 1 || hbqSS[0].Kind != "" || hbqSS[0].Messages[0].Text != humanQuestionAboutBanner {
		t.Errorf("ParseAntigravityFile(humanBannerQuestionPath) = %+v, err=%v", hbqSS, err)
	}

	// Verify DEJA_INCLUDE_SUBAGENTS=0 keeps only the two human T3 transcripts.
	t.Setenv("DEJA_INCLUDE_SUBAGENTS", "0")
	listed := AntigravityTranscripts()
	if !slices.Contains(listed, humanPath) || !slices.Contains(listed, humanBannerQuestionPath) {
		t.Errorf("DEJA_INCLUDE_SUBAGENTS=0 dropped human T3 transcripts: %v", listed)
	}
	for _, subP := range []string{delegatePath, workerPath, nativeChildPath} {
		if slices.Contains(listed, subP) {
			t.Errorf("DEJA_INCLUDE_SUBAGENTS=0 kept subagent transcript %q: %v", subP, listed)
		}
	}
}

func TestParseAntigravityFromOffsetT3KindSubagentAndHumanStability(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DEJA_ANTIGRAVITY_ROOT", root)

	// Case A: T3 delegated session (truncated step 0 hydrated from transcript_full.jsonl)
	// receives an incremental tail with only MODEL responses -> must retain KindSubagent.
	subLogs := filepath.Join(root, "brain", "t3-sub-offset", ".system_generated", "logs")
	if err := os.MkdirAll(subLogs, 0o755); err != nil {
		t.Fatal(err)
	}
	subCompactPath := filepath.Join(subLogs, "transcript.jsonl")
	subFullPath := filepath.Join(subLogs, "transcript_full.jsonl")
	subPrompt := "[T3 Code: the agent in T3 thread \"mcp:launch:fe985df6\" sent this message, not the user.]\n\nAct as the implementation sub-agent for this task.\n\nImplement T360."

	subPrefix := marshalAntigravityLine(t, map[string]any{
		"step_index":       0,
		"source":           "USER_EXPLICIT",
		"type":             "USER_INPUT",
		"created_at":       "2026-12-14T03:37:30Z",
		"truncated_fields": []string{"content"},
		"content":          "<USER_REQUEST>\n<t3_code_instructions>\nMode: Default\n<truncated 5000 bytes>\n</USER_REQUEST>",
	}) + "\n" + marshalAntigravityLine(t, map[string]any{
		"step_index": 1,
		"source":     "MODEL",
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-14T03:37:35Z",
		"content":    "Inspecting transcripts.",
	}) + "\n"
	subTail := marshalAntigravityLine(t, map[string]any{
		"step_index": 2,
		"source":     "MODEL",
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-14T03:38:00Z",
		"content":    "All tests green.",
	}) + "\n"
	subFull := marshalAntigravityLine(t, map[string]any{
		"step_index": 0,
		"source":     "USER_EXPLICIT",
		"type":       "USER_INPUT",
		"created_at": "2026-12-14T03:37:30Z",
		"content":    wrapT3TurnContent(subPrompt, false),
	}) + "\n"
	if err := os.WriteFile(subCompactPath, []byte(subPrefix+subTail), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subFullPath, []byte(subFull), 0o600); err != nil {
		t.Fatal(err)
	}

	subTailSS, err := ParseAntigravityFileFromOffset(subCompactPath, int64(len(subPrefix)))
	if err != nil || len(subTailSS) != 1 {
		t.Fatalf("ParseAntigravityFileFromOffset(subagent) = %v, len=%d", err, len(subTailSS))
	}
	if subTailSS[0].Kind != model.KindSubagent {
		t.Fatalf("subagent incremental tail Kind = %q, want %q", subTailSS[0].Kind, model.KindSubagent)
	}
	if len(subTailSS[0].Messages) != 1 || subTailSS[0].Messages[0].Text != "All tests green." {
		t.Fatalf("subagent incremental tail messages = %+v", subTailSS[0].Messages)
	}

	// Case B: Real human T3 session receives an agent-sent t3_thread_send message
	// as the VERY FIRST record of the incremental tail (offset > 0) -> MUST stay human (Kind == "").
	humLogs := filepath.Join(root, "brain", "t3-human-offset", ".system_generated", "logs")
	if err := os.MkdirAll(humLogs, 0o755); err != nil {
		t.Fatal(err)
	}
	humPath := filepath.Join(humLogs, "transcript.jsonl")
	humPrefix := marshalAntigravityLine(t, map[string]any{
		"step_index": 0,
		"source":     "USER_EXPLICIT",
		"type":       "USER_INPUT",
		"created_at": "2026-12-14T01:00:00Z",
		"content":    wrapT3TurnContent("lets set up a god thread for wave 2", true),
	}) + "\n" + marshalAntigravityLine(t, map[string]any{
		"step_index": 1,
		"source":     "MODEL",
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-14T01:00:10Z",
		"content":    "Ready.",
	}) + "\n"
	laterAgentMsg := "[T3 Code: the agent in T3 thread \"mcp:launch:5edce716\" sent this message, not the user.]\n\nCross-lineage check complete."
	humTail := marshalAntigravityLine(t, map[string]any{
		"step_index": 2,
		"source":     "USER_EXPLICIT",
		"type":       "USER_INPUT",
		"created_at": "2026-12-14T01:05:00Z",
		"content":    wrapT3TurnContent(laterAgentMsg, true),
	}) + "\n" + marshalAntigravityLine(t, map[string]any{
		"step_index": 3,
		"source":     "MODEL",
		"type":       "PLANNER_RESPONSE",
		"created_at": "2026-12-14T01:05:10Z",
		"content":    "Acknowledged.",
	}) + "\n"
	if err := os.WriteFile(humPath, []byte(humPrefix+humTail), 0o600); err != nil {
		t.Fatal(err)
	}

	humTailSS, err := ParseAntigravityFileFromOffset(humPath, int64(len(humPrefix)))
	if err != nil || len(humTailSS) != 1 {
		t.Fatalf("ParseAntigravityFileFromOffset(human) = %v, len=%d", err, len(humTailSS))
	}
	if humTailSS[0].Kind != "" || humTailSS[0].IsSpawned() {
		t.Fatalf("human incremental tail Kind = %q (IsSpawned=%v), want empty human kind", humTailSS[0].Kind, humTailSS[0].IsSpawned())
	}
	if humTailSS[0].Messages[0].Text != laterAgentMsg {
		t.Fatalf("human incremental tail user text = %q, want %q", humTailSS[0].Messages[0].Text, laterAgentMsg)
	}
}
