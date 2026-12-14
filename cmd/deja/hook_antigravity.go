package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vshulcz/deja-vu/internal/evidence"
	"github.com/vshulcz/deja-vu/internal/hookengine"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
)

// Antigravity 1.5.x runs SessionStart once at the start of a conversation and
// PreInvocation before every model call. Long-lived context (cold project
// digest, standing user rules, and compaction recovery packets) must be sent
// as persistent `systemMessage` steps so DefaultSerializer does not evict them
// after Step 1 (which previously caused Step-1 digest amnesia and a recurring
// +2,049-token trailing KV-cache chunk eviction). Transient mid-turn hints
// remain `ephemeralMessage` so they do not accumulate context bloat across
// marathon sessions.
type antigravityHookInput = hookengine.AntigravityEvent

// antigravitySystemMessage matches Antigravity's protojson contract:
// {"systemMessage":{"systemMessage":"...","metadata":{"user_markdown":"..."}}}.
type antigravitySystemMessage struct {
	SystemMessage string         `json:"systemMessage"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

type antigravityInjectStep struct {
	SystemMessage    *antigravitySystemMessage `json:"systemMessage,omitempty"`
	EphemeralMessage string                    `json:"ephemeralMessage,omitempty"`
}

type antigravityHookResponse struct {
	InjectSteps []antigravityInjectStep `json:"injectSteps,omitempty"`
}

func newAntigravitySystemStep(msg, userMarkdown string) antigravityInjectStep {
	sm := &antigravitySystemMessage{SystemMessage: msg}
	if md := strings.TrimSpace(userMarkdown); md != "" {
		sm.Metadata = map[string]any{"user_markdown": md}
	}
	return antigravityInjectStep{SystemMessage: sm}
}

func antigravityStepText(s antigravityInjectStep) string {
	if s.SystemMessage != nil {
		return s.SystemMessage.SystemMessage
	}
	return s.EphemeralMessage
}

func antigravityIsStandingRuleText(text string) bool {
	return strings.Contains(text, evidence.LabelUserRule) ||
		strings.Contains(text, "User standing rule (do not violate or re-suggest):")
}

func antigravityDigestBadge(sessions int, projects []string) string {
	if sessions <= 0 {
		return ""
	}
	label := ""
	for _, p := range projects {
		if p = strings.TrimSpace(p); p != "" {
			label = p
			break
		}
	}
	if label != "" {
		return fmt.Sprintf("**deja** recalled %d recent session%s for `%s`", sessions, pluralS(sessions), label)
	}
	return fmt.Sprintf("**deja** recalled %d recent session%s", sessions, pluralS(sessions))
}

func runHookAntigravity(dir string, stdin io.Reader, stdout io.Writer) error {
	// Bounded, like the other hooks: an unbounded decode waited for the host to
	// close the pipe, which cost 20 s per turn on a host that holds it (#846).
	payload := readHookPayload(stdin, hookStdinWait)
	input, decoded := hookengine.NormalizeAntigravityEvent(payload)
	// A payload deja could not read leaves invocationNum at 0, which reads as
	// the first call — so bounding the read without this would turn "once per
	// turn" into "before every model call" (#846).
	if !decoded {
		fmt.Fprintln(stdout, "{}")
		return nil
	}
	// The conversation is being written: its MCP recall must not answer with
	// it. The plugin's Stop hook drops the stamp when the turn ends.
	if !recallIsOff() {
		markSessionLive(dir, input.ConversationID)
	}
	// Antigravity runs the hook with the working directory set to the folder
	// holding hooks.json, not the user's project, so scoping recall by cwd
	// would silently recall nothing. The payload names the real workspace.
	// Decode the transcript tail once per invocation rather than re-reading and
	// re-unmarshaling up to 128 KB of JSONL four times across checkpoint,
	// failure, prompt, and edit checks.
	tailSteps := transcriptTailSteps(input.TranscriptPath)
	convFallback := ""
	if len(input.WorkspacePaths) == 0 {
		convFallback = workspaceFromConversation(input.TranscriptPath, input.ConversationID)
	}
	workspace, projectWorkspace := selectAntigravityWorkspaces(input.WorkspacePaths, input.EffectiveWorkspace(convFallback), tailSteps)
	agParentID := ""
	agParentTranscript := ""
	if input.ConversationID != "" {
		if parents := resolveAntigravityParentIDs(input.ConversationID, input.TranscriptPath, "antigravity", nil); len(parents) > 0 {
			agParentID = parents[0]
			agParentTranscript = antigravityParentTranscriptPath(input.TranscriptPath, agParentID)
			coordLinkParent(dir, input.ConversationID, agParentID, projectWorkspace)
		}
	}
	if !isSubagentTranscriptPath(input.TranscriptPath) {
		syncAntigravitySessionRules(dir, projectWorkspace, input.ConversationID, tailSteps)
	}
	coordRecordAntigravitySteps(dir, projectWorkspace, input.ConversationID, tailSteps)
	// A compaction throws away the blocks this conversation was shown while the
	// record of having sent them outlives them, so the memory it just lost is
	// the memory recall refuses to send again.
	forgetOnCheckpoint(dir, input.ConversationID, newestCheckpointFromSteps(tailSteps))
	// The compaction itself, caught up from the transcript the way Gemini's is:
	// the steps before the CHECKPOINT are still in the file, so the session is
	// captured as it stood then and the packet rides this invocation.
	compactionWS := projectWorkspace
	if compactionWS == "" {
		compactionWS = workspace
	}
	if compactionWS == "" {
		compactionWS = sources.Home()
	}
	recovery := antigravityCompactionPacket(dir, input, compactionWS)
	// Past the first invocation the digest is already in the transcript, and
	// the harness has no per-prompt event of its own — so this is where the
	// question gets answered. Silence is the usual result, and the prompt
	// path's dedupe keeps an answer to one per question rather than one per
	// model call.
	//
	// The count starts at zero and restarts on every turn (measured on
	// antigravity-cli 1.1.13: one two-turn conversation ran 0..21 and then 0
	// again). Reading it as 1-based put the digest in twice per turn, and
	// reading it as per-conversation put it in again on every turn of a
	// continued one — so the conversation's own ledger decides, and the
	// counter only says which call inside the turn we are on.
	if !input.IsSessionStart() && (input.InvocationNum > 0 || digestAlreadyInjected(dir, input.ConversationID)) {
		// A command that just failed is the more urgent memory, and it is only
		// reachable from here: PostToolUse is handed the error and its contract
		// allows no answer at all.
		failedOut := latestToolFailureFromSteps(tailSteps)
		if failedOut == "" && latestToolStepSucceededFromSteps(tailSteps) {
			coordResetFailStreak(dir, input.ConversationID, projectWorkspace)
		}
		block := antigravityFixPair(dir, failedOut,
			input.ConversationID, projectWorkspace)
		if block == "" {
			block = antigravityPromptBlockFrom(dir, input.PreferredPrompt(latestUserRequestFromSteps(tailSteps)),
				input.ConversationID, projectWorkspace, input.TranscriptPath, nil)
		}
		// The line the pre-tool hook gives before an edit, for the file the
		// last call edited: PreToolUse cannot say it here, so it rides the
		// next invocation with the edit's result.
		var steps []antigravityInjectStep
		if recovery != "" {
			steps = append(steps, newAntigravitySystemStep(recovery, "**deja** restored compaction recovery context"))
		}
		if agParentID != "" {
			if brief := coordSubagentBriefForStart(dir, input.ConversationID, agParentID, agParentTranscript, projectWorkspace); brief != "" {
				steps = append(steps, newAntigravitySystemStep(frameRecall(brief), "**deja** shared parent session context"))
			}
		}
		editCalls := latestEditCallsFromSteps(tailSteps)
		for _, c := range editCalls {
			if sources.IsCompactionEditTool(c.ToolName) {
				measureCompactionRecovery(dir, toolHookInput{
					SessionID:      input.ConversationID,
					TranscriptPath: input.TranscriptPath,
					CWD:            compactionWS,
					ToolName:       c.ToolName,
				})
				break
			}
		}
		if line := editFileCallLinesWithHarness(dir, editCalls, input.ConversationID, projectWorkspace, input.TranscriptPath, "antigravity"); line != "" {
			steps = append(steps, antigravityInjectStep{EphemeralMessage: line})
		}
		if failedOut == "" {
			if cmdLine := commandCallLinesWithHarness(dir, latestCommandCallsFromSteps(tailSteps), input.ConversationID, projectWorkspace, input.TranscriptPath, "antigravity"); cmdLine != "" {
				steps = append(steps, antigravityInjectStep{EphemeralMessage: cmdLine})
			}
			if searchLine := antigravitySearchWhisperBlock(dir, tailSteps, input.ConversationID, projectWorkspace); searchLine != "" {
				steps = append(steps, antigravityInjectStep{EphemeralMessage: searchLine})
			}
		}
		if planLine := antigravityPlanBlock(dir, tailSteps, input.ConversationID, projectWorkspace); planLine != "" {
			steps = append(steps, antigravityInjectStep{EphemeralMessage: planLine})
		}
		if block != "" {
			if antigravityIsStandingRuleText(block) {
				steps = append(steps, newAntigravitySystemStep(block, "**deja** pinned standing user rule"))
			} else {
				steps = append(steps, antigravityInjectStep{EphemeralMessage: block})
			}
		}
		steps = coalesceAntigravitySteps(steps)
		if len(steps) == 0 {
			fmt.Fprintln(stdout, "{}")
			return nil
		}
		b, err := json.Marshal(antigravityHookResponse{InjectSteps: steps})
		if err != nil {
			fmt.Fprintln(stdout, "{}")
			return nil //nolint:nilerr // a hook never fails the host
		}
		fmt.Fprintln(stdout, string(b))
		return nil
	}
	// The payload, and nothing written back into the environment: deja used to
	// export the workspace here, which carried this call's project into the
	// next one in the same process and decided nothing else (#2185).
	var steps []antigravityInjectStep
	if recovery != "" {
		steps = append(steps, newAntigravitySystemStep(recovery, "**deja** restored compaction recovery context"))
	}
	if agParentID != "" {
		if brief := coordSubagentBriefForStart(dir, input.ConversationID, agParentID, agParentTranscript, projectWorkspace); brief != "" {
			steps = append(steps, newAntigravitySystemStep(frameRecall(brief), "**deja** shared parent session context"))
		}
	}
	var self []string
	if input.ConversationID != "" {
		lineage, _ := askerLineageCutForHarness(dir, input.ConversationID, input.TranscriptPath, "antigravity")
		for id := range lineage {
			self = append(self, id)
		}
		self = append(self, antigravitySubagentIDs(input.TranscriptPath)...)
		sort.Strings(self)
	}
	digest, sessions, raw, _, _, ids, projects := cachedHookDigestFor(dir, projectWorkspace, self...)
	digest, _, projects = attachClaudeAutoMemory(dir, input.ConversationID, input.TranscriptPath, "antigravity", hookCWD(projectWorkspace), digest, projects)
	rememberDigestInjected(dir, input.ConversationID)
	if digest != "" {
		if len(ids) > 0 {
			rememberInjectedIDs(dir, input.ConversationID, ids...)
		}
		digest = frameRecall(startLead(antigravityLead) + digest)
		usage.RecordDigestPolicySessionsFrom(dir, usage.KindHook, digest, input.ConversationID, sessions, raw,
			policy.Load().Describe(policy.ActivationAuto), ids, projects)
		steps = append(steps, newAntigravitySystemStep(digest, antigravityDigestBadge(sessions, projects)))
	}
	if !input.IsSessionStart() {
		failedOut := latestToolFailureFromSteps(tailSteps)
		if failedOut == "" && latestToolStepSucceededFromSteps(tailSteps) {
			coordResetFailStreak(dir, input.ConversationID, projectWorkspace)
		}
		block := antigravityFixPair(dir, failedOut, input.ConversationID, projectWorkspace)
		if block == "" {
			block = antigravityPromptBlockFrom(dir, input.PreferredPrompt(latestUserRequestFromSteps(tailSteps)),
				input.ConversationID, projectWorkspace, input.TranscriptPath, ids)
		}
		hasPersistent := len(steps) > 0
		if planLine := antigravityPlanBlock(dir, tailSteps, input.ConversationID, projectWorkspace); planLine != "" {
			if hasPersistent {
				steps = append(steps, newAntigravitySystemStep(planLine, ""))
			} else {
				steps = append(steps, antigravityInjectStep{EphemeralMessage: planLine})
			}
		}
		if block != "" {
			if hasPersistent || antigravityIsStandingRuleText(block) {
				badge := ""
				if !hasPersistent {
					badge = "**deja** pinned standing user rule"
				}
				steps = append(steps, newAntigravitySystemStep(block, badge))
			} else {
				steps = append(steps, antigravityInjectStep{EphemeralMessage: block})
			}
		}
	}
	steps = coalesceAntigravitySteps(steps)
	if len(steps) == 0 {
		fmt.Fprintln(stdout, "{}")
		return nil
	}
	b, err := json.Marshal(antigravityHookResponse{InjectSteps: steps})
	if err != nil {
		fmt.Fprintln(stdout, "{}")
		return nil //nolint:nilerr // a hook never fails the host
	}
	fmt.Fprintln(stdout, string(b))
	return nil
}

// coalesceAntigravitySteps merges persistent systemMessage steps together (and
// transient ephemeralMessage steps together) so trust headers appear once per
// channel per invocation without collapsing persistent state into ephemeral.
func coalesceAntigravitySteps(steps []antigravityInjectStep) []antigravityInjectStep {
	var sysMsgs, ephMsgs, badges []string
	seenBadge := map[string]bool{}
	for _, s := range steps {
		if s.SystemMessage != nil {
			sysMsgs = append(sysMsgs, s.SystemMessage.SystemMessage)
			if md, _ := s.SystemMessage.Metadata["user_markdown"].(string); strings.TrimSpace(md) != "" {
				md = strings.TrimSpace(md)
				if !seenBadge[md] {
					seenBadge[md] = true
					badges = append(badges, md)
				}
			}
			continue
		}
		if s.EphemeralMessage != "" {
			ephMsgs = append(ephMsgs, s.EphemeralMessage)
		}
	}
	var out []antigravityInjectStep
	if merged := hookengine.CoalesceRecallMessages(sysMsgs); merged != "" {
		out = append(out, newAntigravitySystemStep(merged, strings.Join(badges, " · ")))
	}
	if merged := hookengine.CoalesceRecallMessages(ephMsgs); merged != "" {
		out = append(out, antigravityInjectStep{EphemeralMessage: merged})
	}
	return out
}

// antigravityCompactionPacket captures a compaction the transcript shows and
// hands back its recovery packet once, or "".
func antigravityCompactionPacket(dir string, input antigravityHookInput, workspace string) string {
	if input.ConversationID == "" || input.TranscriptPath == "" || workspace == "" {
		return ""
	}
	pre := precompactHookInput{SessionID: input.ConversationID, TranscriptPath: input.TranscriptPath, CWD: workspace}
	seenKey := onceDigestKey("compaction-seen:" + input.ConversationID)
	seenMap := loadSeen(dir).injected(seenKey)
	catchUpCompactionWith(dir, pre, func() (sources.CompactionTranscript, bool, error) {
		return sources.ReadAntigravityCompactionIfNew(input.TranscriptPath, input.ConversationID, workspace, func(fp string) bool {
			return seenMap["compaction-seen:"+shortHash(fp)]
		})
	})
	var out bytes.Buffer
	if delivered, _ := emitCompactionRecovery(dir, input.ConversationID, workspace, "PreInvocation", hookToolPlain, &out); !delivered {
		return ""
	}
	return strings.TrimSpace(out.String())
}

func antigravityParentTranscriptPath(childTranscript, parentID string) string {
	parentID = strings.TrimSpace(parentID)
	if parentID == "" || strings.ContainsAny(parentID, "/\\*?[") {
		return ""
	}
	var roots []string
	seen := map[string]bool{}
	addRoot := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		clean := filepath.Clean(r)
		if !seen[clean] {
			seen[clean] = true
			roots = append(roots, clean)
		}
	}
	slashTP := filepath.ToSlash(strings.TrimSpace(childTranscript))
	if idx := strings.Index(slashTP, "/brain/"); idx > 0 {
		addRoot(filepath.FromSlash(slashTP[:idx]))
	}
	for _, r := range sources.AntigravityRoots() {
		addRoot(r)
	}
	for _, root := range roots {
		cand := filepath.Join(root, "brain", parentID, ".system_generated", "logs", "transcript.jsonl")
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
	}
	return ""
}

func antigravitySubagentIDs(transcriptPath string) []string {
	if transcriptPath == "" {
		return nil
	}
	fi, err := os.Stat(transcriptPath)
	if err != nil || fi.Size() > 16<<20 {
		return nil
	}
	data, err := os.ReadFile(transcriptPath)
	if err != nil {
		return nil
	}
	var set = map[string]bool{}
	s := string(data)
	for {
		_, afterKey, ok := strings.Cut(s, "conversationId")
		if !ok {
			break
		}
		_, afterQ1, ok := strings.Cut(afterKey, "\"")
		if !ok {
			break
		}
		id, tail, ok := strings.Cut(afterQ1, "\"")
		if !ok {
			break
		}
		if len(id) >= 30 {
			set[id] = true
		}
		s = tail
	}
	var out []string
	for id := range set {
		out = append(out, id)
	}
	return out
}

const antigravityLead = "The sessions below are from this project's recent history. If any is relevant to what the user asks next, call the deja tool in \"context\" mode (or recall_context) with the session id printed beside it — an id is exact, a phrase is a guess — to pull the full details before acting. \nIf one of these helps, open your reply with that one line and nothing more about it: déjà vu: <what it said> — reusing it (deja:<session id>). If none helps, say nothing about them.\n"
