package sources

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/ospaths"
)

var (
	antigravityRequestTagRE = regexp.MustCompile(`[ \t]*\n?\s*(</?USER_REQUEST>)\s*`)
	// "Comments on artifact URI: file:///…/implementation_plan.md" and the
	// sentence under it, which is the IDE recording what the person clicked.
	antigravityArtifactCommentRE = regexp.MustCompile(`(?m)^Comments on artifact URI:.*$|^The user has (?:approved|rejected) this document\.$`)
	// Middle-truncation marker Antigravity writes into compact transcript.jsonl
	// steps when the full payload only lives in sibling transcript_full.jsonl.
	antigravityTruncatedMarkerRE = regexp.MustCompile(`<truncated \d+ bytes>`)
	// Role preamble T3 Code emits in delegated child sessions when a role is set.
	antigravityT3SubagentRoleRE = regexp.MustCompile(`(?i)^act as the [a-z0-9 _-]+ sub-?agent for this task\.$`)
)

var antigravityMetadataBlockTags = []string{
	"ADDITIONAL_METADATA",
	"USER_SETTINGS_CHANGE",
}

var antigravityT3WrapperTags = []string{
	"t3_code_instructions",
	"runtime_info",
	"pull_request_linking",
	"workspace_folders",
}

func canonicalAntigravityPath(p string) (string, os.FileInfo) {
	fi, err := os.Stat(p)
	if err != nil {
		return "", nil
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved), fi
	}
	return filepath.Clean(p), fi
}

func isSymlinkAntigravity(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func antigravityRawRoots() []string {
	if v := os.Getenv("DEJA_ANTIGRAVITY_ROOT"); v != "" {
		return []string{v}
	}
	var out []string
	addDir := func(p string) {
		if p == "" {
			return
		}
		if fi, statErr := os.Stat(p); statErr == nil && fi.IsDir() {
			out = append(out, p)
		}
	}
	if roots, err := filepath.Glob(filepath.Join(Home(), ".gemini", "antigravity*")); err == nil {
		for _, root := range roots {
			addDir(root)
		}
	}
	stateHome := ospaths.XDGStateHome()
	if stateHome == "" {
		if home := Home(); home != "" {
			stateHome = filepath.Join(home, ".local", "state")
		}
	}
	if stateHome != "" {
		addDir(filepath.Join(stateHome, "agy-acp", "gemini_home", "antigravity-cli"))
	}
	if dir := strings.TrimSpace(os.Getenv("AGY_ACP_GEMINI_DIR")); dir != "" {
		cliDir := filepath.Join(dir, "antigravity-cli")
		if fi, statErr := os.Stat(cliDir); statErr == nil && fi.IsDir() {
			out = append(out, cliDir)
		} else if brainFI, brainErr := os.Stat(filepath.Join(dir, "brain")); brainErr == nil && brainFI.IsDir() {
			addDir(dir)
		}
	}
	return out
}

func dedupeAntigravityFiles(paths []string) []string {
	if len(paths) <= 1 {
		return paths
	}
	seenCanon := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		canon, _ := canonicalAntigravityPath(p)
		if canon == "" {
			canon = filepath.Clean(p)
		}
		if _, ok := seenCanon[canon]; ok {
			continue
		}
		seenCanon[canon] = struct{}{}
		out = append(out, p)
	}
	return out
}

// AntigravityRoots lists the deduplicated Antigravity data dirs under
// ~/.gemini and isolated agy-acp stores ($XDG_STATE_HOME/agy-acp/gemini_home/
// antigravity-cli or $AGY_ACP_GEMINI_DIR), collapsing symlinked roots or
// symlinked brain/ directories onto their canonical non-symlinked target so
// shared stores are never walked twice.
func AntigravityRoots() []string {
	if v := os.Getenv("DEJA_ANTIGRAVITY_ROOT"); v != "" {
		return []string{v}
	}
	raw := antigravityRawRoots()
	if len(raw) <= 1 {
		return raw
	}
	type candidate struct {
		path       string
		canonRoot  string
		rootFI     os.FileInfo
		canonBrain string
		brainFI    os.FileInfo
		score      int
	}
	sameCanon := func(canonA string, fiA os.FileInfo, canonB string, fiB os.FileInfo) bool {
		if canonA == "" || canonB == "" {
			return false
		}
		if canonA == canonB {
			return true
		}
		return fiA != nil && fiB != nil && os.SameFile(fiA, fiB)
	}
	var kept []candidate
	for _, root := range raw {
		canonRoot, rootFI := canonicalAntigravityPath(root)
		brain := filepath.Join(root, "brain")
		var canonBrain string
		var brainFI os.FileInfo
		if fi, err := os.Stat(brain); err == nil && fi.IsDir() {
			canonBrain, brainFI = canonicalAntigravityPath(brain)
		}
		score := 0
		if !isSymlinkAntigravity(root) {
			score += 2
		}
		// Prefer a real non-symlink brain/ directory (e.g. antigravity-cli)
		// over a root whose brain/ is a symlink pointing at it (antigravity/brain).
		if canonBrain != "" && !isSymlinkAntigravity(brain) {
			score += 4
		}
		cand := candidate{
			path:       root,
			canonRoot:  canonRoot,
			rootFI:     rootFI,
			canonBrain: canonBrain,
			brainFI:    brainFI,
			score:      score,
		}
		dupIdx := -1
		for i, prev := range kept {
			if sameCanon(cand.canonRoot, cand.rootFI, prev.canonRoot, prev.rootFI) ||
				sameCanon(cand.canonBrain, cand.brainFI, prev.canonBrain, prev.brainFI) {
				dupIdx = i
				break
			}
		}
		if dupIdx >= 0 {
			if cand.score > kept[dupIdx].score {
				kept[dupIdx] = cand
			}
			continue
		}
		kept = append(kept, cand)
	}
	out := make([]string, len(kept))
	for i, c := range kept {
		out[i] = c.path
	}
	return out
}

// AntigravitySidecarFiles lists what an Antigravity store keeps beside the
// transcript deja reads: the full log, the chunk files it is written in, the
// message, step-output and background-task records, and the metadata beside a
// plan. Everything lives under `.system_generated`, so the row could say
// nothing about any of it until #3377.
func AntigravitySidecarFiles() []string {
	var out []string //nolint:prealloc // each root adds an unknown number of files
	for _, root := range AntigravityRoots() {
		out = append(out, walkFiles(root, func(p string) bool {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return false
			}
			parts := strings.Split(filepath.ToSlash(rel), "/")
			// Outside a conversation: the settings, the caches, the update
			// marker, the MCP and plugin files deja itself installs. Named one
			// by one — exempting everything outside brain/ swallowed a
			// transcript restored beside it, which is what this row exists to
			// find (review of #3377).
			if parts[0] != "brain" {
				switch parts[0] {
				case "cache", "mcp", "plugins", "plugin_data", "state", "updater", "tmp":
					return true
				}
				switch filepath.Base(p) {
				case "settings.json", "history.jsonl", "import_manifest.json":
					return true
				}
				return false
			}
			base := filepath.Base(p)
			dir := filepath.ToSlash(filepath.Dir(p))
			switch {
			case base == "read.json", base == "remember.json":
				return true
			case strings.HasSuffix(base, ".metadata.json"):
				return true
			case base == "transcript_full.jsonl":
				// Only when it is the second copy of a log deja does read: a
				// session whose only artefact is the full transcript has its
				// content nowhere else, and the row must say so.
				return fileExists(filepath.Join(filepath.Dir(p), "transcript.jsonl"))
			}
			// A conversation's scratch/ directory, internal teamwork prompts,
			// swarm metadata beside board.jsonl, spilled step outputs,
			// background task logs, and .system_generated/subagents/<child>.json
			// descriptors are not transcripts deja failed to read (#5765).
			if len(parts) >= 3 && parts[2] == "scratch" {
				return true
			}
			if len(parts) == 3 && strings.HasPrefix(base, "teamwork_prompt_") && strings.HasSuffix(base, ".md") {
				return true
			}
			if strings.HasSuffix(dir, "/.system_generated/swarm") && base != "board.jsonl" {
				return true
			}
			if len(parts) >= 5 && parts[2] == ".system_generated" && (parts[3] == "steps" || parts[3] == "tasks") {
				return true
			}
			return strings.Contains(dir, "/.system_generated/messages") ||
				strings.Contains(dir, "/.system_generated/subagents") ||
				strings.Contains(dir, "/logs/chunks/")
		})...)
	}
	return dedupeAntigravityFiles(out)
}

// AntigravitySubagentFile reports whether p is a spawned sub-agent's
// transcript, either recorded under another conversation's
// .system_generated/subagents directory (#5765) or opened by a T3 Code agent
// delegation / agent-to-agent dispatch.
func AntigravitySubagentFile(p string) bool {
	if filepath.Base(p) != "transcript.jsonl" {
		return false
	}
	parent, _, _ := antigravitySubagentInfo(p)
	if parent != "" {
		return true
	}
	return antigravityFileHasT3DelegatedLead(p)
}

// AntigravityTranscripts lists every Antigravity transcript.jsonl, leaving out
// sub-agent transcripts when DEJA_INCLUDE_SUBAGENTS=0.
func AntigravityTranscripts() []string {
	subagents := !SubagentsOff()
	var out []string
	for _, root := range AntigravityRoots() {
		matches, err := filepath.Glob(filepath.Join(root, "brain", "*", ".system_generated", "logs", "transcript.jsonl"))
		if err != nil {
			continue
		}
		for _, p := range keepRegular(matches) {
			if subagents || !AntigravitySubagentFile(p) {
				out = append(out, p)
			}
		}
	}
	return dedupeAntigravityFiles(out)
}

type antigravitySubagentMapEntry struct {
	at   time.Time
	byID map[string]string
}

var antigravitySubagentMapCache sync.Map

func antigravitySubagentDescriptor(root, id string) string {
	cacheable := flag.Lookup("test.v") == nil
	if cacheable {
		if v, ok := antigravitySubagentMapCache.Load(root); ok {
			if e, ok := v.(antigravitySubagentMapEntry); ok && time.Since(e.at) < 2*time.Second {
				return e.byID[id]
			}
		}
	}
	matches, err := filepath.Glob(filepath.Join(root, "brain", "*", ".system_generated", "subagents", "*.json"))
	if err != nil {
		return ""
	}
	byID := make(map[string]string, len(matches))
	for _, m := range matches {
		cid := strings.TrimSuffix(filepath.Base(m), ".json")
		p := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(m))))
		if cid == "" || p == "" || p == "." || p == cid {
			continue
		}
		if _, exists := byID[cid]; !exists {
			byID[cid] = m
		}
	}
	if cacheable {
		antigravitySubagentMapCache.Store(root, antigravitySubagentMapEntry{at: time.Now(), byID: byID})
	}
	return byID[id]
}

// antigravitySubagentInfo reads the parent conversation ID, descriptor name and
// workspace fallback from `<root>/brain/<parent>/.system_generated/subagents/<id>.json`.
func antigravitySubagentInfo(path string) (parent, agent, workspace string) {
	id := antigravitySessionID(path)
	if id == "" || id == "." || id == string(filepath.Separator) {
		return "", "", ""
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(path)))))
	m := antigravitySubagentDescriptor(root, id)
	if m == "" {
		return "", "", ""
	}
	parent = filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(m))))
	b, readErr := os.ReadFile(m)
	if readErr != nil {
		return parent, "", ""
	}
	var desc struct {
		SubagentDescriptor struct {
			TypeName string `json:"typeName"`
			Role     string `json:"role"`
		} `json:"subagentDescriptor"`
		WorkspaceURIs []string `json:"workspaceUris"`
	}
	if json.Unmarshal(b, &desc) != nil {
		return parent, "", ""
	}
	agent = strings.TrimSpace(desc.SubagentDescriptor.Role)
	if agent == "" {
		agent = strings.TrimSpace(desc.SubagentDescriptor.TypeName)
	}
	for _, uri := range desc.WorkspaceURIs {
		if w, ok := fileURIPath(uri); ok {
			workspace = w
			break
		}
	}
	return parent, agent, workspace
}

// AntigravityArtifactFiles lists sibling markdown artifacts under
// <root>/brain/<id>/*.md (plans, walkthroughs, task lists), skipping internal
// teamwork prompt dumps.
func AntigravityArtifactFiles() []string {
	var out []string
	for _, root := range AntigravityRoots() {
		matches, err := filepath.Glob(filepath.Join(root, "brain", "*", "*.md"))
		if err != nil {
			continue
		}
		for _, p := range keepRegular(matches) {
			if strings.HasPrefix(filepath.Base(p), "teamwork_prompt_") {
				continue
			}
			out = append(out, p)
		}
	}
	return dedupeAntigravityFiles(out)
}

// IsAntigravityArtifactFile reports whether p is a top-level markdown artifact
// inside an Antigravity conversation's brain/<id>/ directory.
func IsAntigravityArtifactFile(p string) bool {
	base := filepath.Base(p)
	if !strings.HasSuffix(base, ".md") || strings.HasPrefix(base, "teamwork_prompt_") {
		return false
	}
	for _, root := range antigravityRawRoots() {
		rel, err := filepath.Rel(root, p)
		if err != nil {
			continue
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 3 && parts[0] == "brain" && parts[1] != "" && parts[1] != "." && parts[2] == base {
			return true
		}
	}
	return false
}

func antigravityArtifactSidecar(p string) (int64, int64) {
	return sidecarStat(p + ".metadata.json")
}

// AntigravitySwarmBoardFiles lists canonical swarm message boards under
// <root>/brain/<id>/.system_generated/swarm/board.jsonl.
func AntigravitySwarmBoardFiles() []string {
	var out []string
	for _, root := range AntigravityRoots() {
		matches, err := filepath.Glob(filepath.Join(root, "brain", "*", ".system_generated", "swarm", "board.jsonl"))
		if err != nil {
			continue
		}
		out = append(out, keepRegular(matches)...)
	}
	return dedupeAntigravityFiles(out)
}

// IsAntigravitySwarmBoardFile reports whether p is an Antigravity swarm
// message board log.
func IsAntigravitySwarmBoardFile(p string) bool {
	if filepath.Base(p) != "board.jsonl" {
		return false
	}
	for _, root := range antigravityRawRoots() {
		rel, err := filepath.Rel(root, p)
		if err != nil {
			continue
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 5 && parts[0] == "brain" && parts[1] != "" && parts[1] != "." &&
			parts[2] == ".system_generated" && parts[3] == "swarm" && parts[4] == "board.jsonl" {
			return true
		}
	}
	return false
}

// AntigravityFiles lists every file deja indexes from Antigravity stores:
// conversation transcripts, brain/<id>/*.md artifacts, and canonical swarm
// message boards.
func AntigravityFiles() []string {
	out := AntigravityTranscripts()
	out = append(out, AntigravityArtifactFiles()...)
	out = append(out, AntigravitySwarmBoardFiles()...)
	return out
}

// LoadAntigravity reads every Antigravity session, artifact, and swarm board
// on this machine.
func LoadAntigravity() []model.Session {
	ss := parseFiles(AntigravityTranscripts(), ParseAntigravityFile)
	ss = append(ss, parseFiles(AntigravityArtifactFiles(), ParseAntigravityArtifactFile)...)
	ss = append(ss, parseFiles(AntigravitySwarmBoardFiles(), ParseAntigravitySwarmBoardFile)...)
	return ss
}

// ParseAntigravityFile reads one Antigravity transcript.
func ParseAntigravityFile(path string) ([]model.Session, error) {
	return ParseAntigravityFileFromOffset(path, 0)
}

// ParseAntigravityNewest probes an Antigravity transcript, artifact, or swarm
// board for doctor, stopping once the first conversational message is parsed so
// a multi-megabyte active session or subagent does not re-parse the whole file
// and its parent.
func ParseAntigravityNewest(path string) ([]model.Session, error) {
	if IsAntigravityArtifactFile(path) {
		return ParseAntigravityArtifactFile(path)
	}
	if IsAntigravitySwarmBoardFile(path) {
		return ParseAntigravitySwarmBoardFile(path)
	}
	id := antigravitySessionID(path)
	if id == "" || id == "." || id == string(filepath.Separator) {
		return nil, nil
	}
	s := model.Session{Harness: "antigravity", ID: id, Path: path}
	if parent, agent, _ := antigravitySubagentInfo(path); parent != "" {
		s.Kind = model.KindSubagent
		s.Parent = parent
		s.Agent = agent
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fullLog := newAntigravityFullLog(path)
	defer fullLog.Close()
	seenFirstUser := false
	err = scanJSONLReader("antigravity", f, func(m map[string]any) {
		if len(s.Messages) > 0 {
			return
		}
		switch str(m["source"]) {
		case "USER_EXPLICIT":
			fullLog.hydrate(m)
			if text := strings.TrimSpace(cleanAntigravityUserContent(str(m["content"]))); text != "" {
				if !seenFirstUser {
					seenFirstUser = true
					if s.Kind == "" && isAntigravityT3DelegatedPrompt(text) {
						s.Kind = model.KindSubagent
					}
				}
				s.Messages = append(s.Messages, model.Message{Role: "user", Text: text})
			}
		case "MODEL":
			fullLog.hydrate(m)
			calls, _ := antigravityToolCalls(m["tool_calls"], time.Time{})
			if len(calls) > 0 {
				s.Messages = append(s.Messages, calls[0])
				return
			}
			if text := strings.TrimSpace(str(m["content"])); text != "" {
				if step := antigravityStep(str(m["type"]), capParsedMessage(text), time.Time{}); len(step) > 0 {
					s.Messages = append(s.Messages, step[0])
				}
			}
		case "SYSTEM":
			if str(m["type"]) == "CHECKPOINT" {
				fullLog.hydrate(m)
				if text := antigravityCheckpointSummary(str(m["content"])); text != "" {
					s.Messages = append(s.Messages, model.Message{Role: RoleSummary, Text: capParsedMessage(text)})
				}
			}
		}
	})
	if len(s.Messages) == 0 {
		return nil, err
	}
	return []model.Session{s}, err
}

// ParseAntigravityFileFromOffset reads an Antigravity transcript from offset on.
func ParseAntigravityFileFromOffset(path string, offset int64) ([]model.Session, error) {
	return parseAntigravityWithOffset(path, offset, func(fn func(map[string]any)) error {
		return scanJSONLFromOffset(path, offset, fn)
	})
}

// parseAntigravityWith reads the records scan hands it as the transcript at
// path: the whole file, or the part a compaction left behind it.
func parseAntigravityWith(path string, scan func(func(map[string]any)) error) ([]model.Session, error) {
	return parseAntigravityWithOffset(path, 0, scan)
}

func parseAntigravityWithOffset(path string, offset int64, scan func(func(map[string]any)) error) ([]model.Session, error) {
	id := antigravitySessionID(path)
	if id == "" || id == "." || id == string(filepath.Separator) {
		return nil, nil
	}
	s := model.Session{Harness: "antigravity", ID: id, Project: antigravityProject(id), Path: path}
	parent, agent, subWorkspace := antigravitySubagentInfo(path)
	if parent != "" {
		s.Kind = model.KindSubagent
		s.Parent = parent
		s.Agent = agent
	}
	// Records already taken from a planner's tool_calls, so the step that
	// runs the call and names it again in its header is not a second run.
	fromCalls := map[model.Message]int{}
	// What a write_to_file call is about to write, by file, until the step
	// that ran it says it did (#4528).
	pendingWrites := map[string]string{}
	cwd := ""
	seenFirstUser := false
	fullLog := newAntigravityFullLog(path)
	defer fullLog.Close()
	if offset > 0 {
		var firstUser string
		cwd, firstUser, seenFirstUser = seedAntigravityBeforeWithFull(path, offset, fromCalls, pendingWrites, &s.Started, fullLog)
		if seenFirstUser && s.Kind == "" && isAntigravityT3DelegatedPrompt(firstUser) {
			s.Kind = model.KindSubagent
		}
	}
	// The commands the latest planner row asked for, where they sit, waiting
	// for the step that says how each ended. A step carries no call id, so
	// it answers the call it follows (#4530).
	var running []int
	asked := 0
	// Lazy hydration cache for sibling transcript_full.jsonl. Stays nil unless
	// a CHECKPOINT step in transcript.jsonl is actually truncated (zero I/O on
	// untruncated sessions).
	var fullCheckpoints *antigravityFullCheckpoints
	err := scan(func(m map[string]any) {
		var role string
		source, _ := m["source"].(string)
		switch source {
		case "USER_EXPLICIT":
			role = "user"
		case "MODEL":
			role = "assistant"
		case "SYSTEM":
			// A compaction writes a CHECKPOINT step whose content is the
			// summary of the steps before it, which stay in the file.
			if str(m["type"]) != "CHECKPOINT" {
				return
			}
			wasTruncated := antigravityCheckpointTruncated(m, str(m["content"]))
			fullLog.hydrate(m)
			rawContent := str(m["content"])
			if wasTruncated && strings.Contains(rawContent, "<truncated ") && antigravityTruncatedMarkerRE.MatchString(rawContent) {
				if fullCheckpoints == nil {
					fullCheckpoints = loadAntigravityFullCheckpoints(path)
				}
				if hydrated := fullCheckpoints.lookup(m); hydrated != "" {
					rawContent = hydrated
				}
			}
			if text := antigravityCheckpointSummary(rawContent); text != "" {
				t, _ := time.Parse(time.RFC3339Nano, str(m["created_at"]))
				if t.IsZero() {
					t = s.Started
				}
				s.Touch(t)
				s.Messages = append(s.Messages, model.Message{Role: RoleSummary, Text: capParsedMessage(text), Time: t})
			}
			return
		default:
			return
		}
		fullLog.hydrate(m)
		t, _ := time.Parse(time.RFC3339Nano, str(m["created_at"]))
		if t.IsZero() {
			t = s.Started
		}
		var calls []model.Message
		if role == "assistant" {
			antigravityTelemetry(&s, m)
			var c string
			calls, c = antigravityToolCalls(m["tool_calls"], t)
			if cwd == "" {
				cwd = c
			}
			if rawCalls, _ := m["tool_calls"].([]any); len(rawCalls) > 0 {
				for _, tc := range rawCalls {
					if cm, _ := tc.(map[string]any); cm != nil {
						s.AddToolCall(str(cm["name"]), false)
					}
				}
				// A planner row's steps follow it before the next row: a
				// write still waiting here is one whose step failed.
				clear(pendingWrites)
				antigravityNoteWrites(rawCalls, pendingWrites)
			}
		}
		text, _ := m["content"].(string)
		if role == "user" {
			text = cleanAntigravityUserContent(text)
			if strings.TrimSpace(text) != "" && !seenFirstUser {
				seenFirstUser = true
				if s.Kind == "" && isAntigravityT3DelegatedPrompt(text) {
					s.Kind = model.KindSubagent
				}
			}
		}
		if strings.TrimSpace(text) == "" && len(calls) == 0 {
			return
		}
		s.Touch(t)
		if str(m["type"]) == "PLANNER_RESPONSE" {
			running = nil
			asked = antigravityRunCalls(m["tool_calls"])
			for i, c := range calls {
				if c.Role == RoleCommand {
					running = append(running, len(s.Messages)+i)
				}
			}
			// The speech, when there is any, goes in ahead of the calls.
			if strings.TrimSpace(text) != "" {
				for i := range running {
					running[i]++
				}
			}
		}
		if strings.TrimSpace(text) == "" {
			s.Messages = append(s.Messages, antigravityTakeCalls(calls, fromCalls)...)
			return
		}
		text = capParsedMessage(text)
		// A step's kind decides what it is, not its source. Antigravity puts
		// prose and tool transcripts in the same MODEL stream, and reading
		// only the source made shell dumps into assistant speech: 333 of 369
		// MODEL rows on this machine, 90%, ranked as things the agent said.
		if role == "assistant" {
			if antigravityToolCallDenied(str(m["status"]), text) {
				s.Messages, running, asked = antigravityDropDeniedCall(s.Messages, running, asked)
				return
			}
			step := antigravityStep(str(m["type"]), text, t)
			own := -1
			for _, rec := range step {
				key := model.Message{Role: rec.Role, Text: rec.Text}
				if (rec.Role == RoleCommand || rec.Role == RoleFiles) && fromCalls[key] > 0 {
					fromCalls[key]--
					continue
				}
				if rec.Role == RoleCommand {
					own = len(s.Messages)
				}
				s.Messages = append(s.Messages, rec)
			}
			stepFailed := false
			if code, ok := antigravityExitCode(str(m["type"]), text); ok {
				if code != 0 {
					s.ToolErrors++
					stepFailed = true
				}
				running = antigravityStampExit(s.Messages, running, asked, own, antigravityField(text, "Task Description:"), code)
			}
			if !stepFailed && str(m["status"]) == "ERROR" && str(m["type"]) != "COMMAND_STATUS" {
				s.ToolErrors++
			}
			if str(m["type"]) == "CODE_ACTION" && str(m["status"]) == "DONE" {
				s.Messages = append(s.Messages, antigravityTakeWrite(text, step, pendingWrites, t)...)
			}
			s.Messages = append(s.Messages, antigravityTakeCalls(calls, fromCalls)...)
			return
		}
		s.Messages = append(s.Messages, model.Message{Role: role, Text: text, Time: t})
	})
	if len(s.Messages) == 0 {
		return nil, err
	}
	antigravityResolveProject(&s, path, cwd, subWorkspace, parent, offset > 0)
	return []model.Session{s}, err
}

// antigravityResumes reports whether the tail from offset can be appended
// without re-reading the file whole: a tool step before the tail's first
// PLANNER_RESPONSE that drops a denied call or stamps an exit code on a command
// emitted before offset requires the preceding planner row.
func antigravityResumes(path string, offset int64) bool {
	if offset <= 0 {
		return true
	}
	ok := true
	seenPlanner := false
	needsPlannerBefore := false
	_ = scanJSONLFromOffset(path, offset, func(m map[string]any) {
		if !ok || seenPlanner {
			return
		}
		if str(m["source"]) != "MODEL" {
			return
		}
		kind := str(m["type"])
		if kind == "PLANNER_RESPONSE" {
			seenPlanner = true
			return
		}
		needsPlannerBefore = true
		text := capParsedMessage(str(m["content"]))
		if antigravityToolCallDenied(str(m["status"]), text) {
			ok = false
			return
		}
		if IndexCommands() {
			if _, hasExit := antigravityExitCode(kind, text); hasExit {
				ok = false
			}
		}
	})
	if ok && needsPlannerBefore && offset > callWindow && !antigravityHasPlannerInWindow(path, offset) {
		return false
	}
	return ok
}

func antigravityHasPlannerInWindow(path string, offset int64) bool {
	return bytes.Contains(readAlignedWindowBefore(path, offset), []byte(`"PLANNER_RESPONSE"`))
}

func antigravityToolCallDenied(status, text string) bool {
	return status == "ERROR" && (strings.Contains(text, "Encountered error in tool execution: tool call denied") || strings.Contains(text, "Encountered error in step execution: tool call denied"))
}

func antigravityTelemetry(s *model.Session, m map[string]any) {
	extract := func(src map[string]any) {
		if src == nil {
			return
		}
		switch mv := src["model"].(type) {
		case string:
			if mv != "" {
				s.SetModel("", mv)
			}
		case map[string]any:
			prov := str(mv["provider"])
			id := str(mv["id"])
			if id == "" {
				id = str(mv["model"])
			}
			if id == "" {
				id = str(mv["model_id"])
			}
			s.SetModel(prov, id)
		}
		if mn := str(src["model_name"]); mn != "" {
			s.SetModel("", mn)
		}
		for _, k := range []string{"usage", "usage_metadata", "usageMetadata", "token_usage"} {
			if u, _ := src[k].(map[string]any); u != nil {
				applyUsageMap(s, u)
				break
			}
		}
	}
	extract(m)
	if meta, _ := m["metadata"].(map[string]any); meta != nil {
		extract(meta)
	}
}

const (
	antigravityFullSeekMinSize int64 = 1 << 20
	antigravityFullSeekStopGap int64 = 64 << 10
)

// antigravityFullLog streams transcript_full.jsonl beside transcript.jsonl,
// binary-seeking to the first needed step on files >= 1 MiB so incremental
// parses do not decode the full history (#6261).
type antigravityFullLog struct {
	path        string
	opened      bool
	missing     bool
	f           *os.File
	r           *bufio.Reader
	size        int64
	hasCur      bool
	curStep     int64
	curKind     string
	curFull     map[string]any
	hasLastWant bool
	lastWant    int64
	seeks       int
	bytesRead   int64
}

type antigravityCountReader struct {
	r io.Reader
	n *int64
}

func (c antigravityCountReader) Read(p []byte) (int, error) {
	k, err := c.r.Read(p)
	*c.n += int64(k)
	return k, err
}

func newAntigravityFullLog(transcriptPath string) *antigravityFullLog {
	if filepath.Base(transcriptPath) == "transcript_full.jsonl" {
		return nil
	}
	return &antigravityFullLog{
		path: filepath.Join(filepath.Dir(transcriptPath), "transcript_full.jsonl"),
	}
}

func (l *antigravityFullLog) Close() {
	if l == nil {
		return
	}
	if l.r != nil {
		l.r.Reset(nil)
		jsonlReaders.Put(l.r)
		l.r = nil
	}
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
}

func antigravityHydrateFields(m map[string]any) []string {
	if m == nil || m["step_index"] == nil || str(m["type"]) == "" {
		return nil
	}
	tf, _ := m["truncated_fields"].([]any)
	if len(tf) == 0 {
		return nil
	}
	skipContent := str(m["type"]) == "GENERIC" && str(m["source"]) == "MODEL" &&
		str(m["status"]) != "ERROR" && !IndexToolOutput() && !IndexToolPaths()
	var fields []string
	for _, raw := range tf {
		field, ok := raw.(string)
		if !ok || field == "" || field == "thinking" {
			continue
		}
		if field == "content" && skipContent {
			continue
		}
		fields = append(fields, field)
	}
	return fields
}

// antigravityLineStepIndex extracts the top-level integer "step_index" from
// one JSONL object line without allocating or being misled by nested fields.
func antigravityLineStepIndex(raw []byte) (int64, bool) {
	raw = trimBOM(bytes.TrimSpace(raw))
	if len(raw) == 0 || raw[0] != '{' {
		return 0, false
	}
	depth := 0
	expectKey := false
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '"':
			start := i + 1
			i = antigravityScanJSONStringEnd(raw, start)
			if i >= len(raw) {
				return 0, false
			}
			if depth == 1 && expectKey {
				key := raw[start:i]
				expectKey = false
				if bytes.Equal(key, []byte("step_index")) {
					return antigravityParseJSONInt(raw[i+1:])
				}
			}
		case '{':
			depth++
			expectKey = depth == 1
		case '[':
			depth++
			expectKey = false
		case '}', ']':
			depth--
			expectKey = false
			if depth <= 0 {
				return 0, false
			}
		case ',':
			expectKey = depth == 1
		}
	}
	return 0, false
}

func antigravityScanJSONStringEnd(raw []byte, i int) int {
	for ; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return len(raw)
}

func antigravityParseJSONInt(raw []byte) (int64, bool) {
	i := 0
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	if i >= len(raw) || raw[i] != ':' {
		return 0, false
	}
	i++
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	if i >= len(raw) || raw[i] < '0' || raw[i] > '9' {
		return 0, false
	}
	var n int64
	for ; i < len(raw) && raw[i] >= '0' && raw[i] <= '9'; i++ {
		n = n*10 + int64(raw[i]-'0')
	}
	return n, true
}

func antigravityReadRawLine(r *bufio.Reader) ([]byte, int, error) {
	frag, err := r.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		return frag, len(frag), err
	}
	var buf []byte
	buf = append(buf, frag...)
	total := len(frag)
	for errors.Is(err, bufio.ErrBufferFull) {
		frag, err = r.ReadSlice('\n')
		buf = append(buf, frag...)
		total += len(frag)
	}
	return buf, total, err
}

func probeAntigravityStep(r *bufio.Reader, pos int64) (int64, int64, bool) {
	for range 16 {
		line, n, err := antigravityReadRawLine(r)
		pos += int64(n)
		if len(line) > 0 {
			if step, ok := antigravityLineStepIndex(line); ok {
				return step, pos, true
			}
		}
		if err != nil {
			return 0, pos, false
		}
	}
	return 0, pos, false
}

func (l *antigravityFullLog) seekStart(wantStep int64) int64 {
	if l.size < antigravityFullSeekMinSize || wantStep <= 0 {
		return 0
	}
	// Probe with a 4 KiB buffer instead of jsonlReader()'s 1 MiB buffer so binary
	// search does not pre-read 1 MiB past EOF on every seek probe.
	r := bufio.NewReaderSize(nil, 4096)
	lo, hi := int64(0), l.size
	var best int64
	for hi-lo > antigravityFullSeekStopGap {
		mid := lo + (hi-lo)/2
		if _, err := l.f.Seek(mid, io.SeekStart); err != nil {
			return 0
		}
		r.Reset(antigravityCountReader{r: l.f, n: &l.bytesRead})
		l.seeks++
		_, n, _ := antigravityReadRawLine(r) // mid >= antigravityFullSeekStopGap/2 > 0; align to next line
		step, nextPos, ok := probeAntigravityStep(r, mid+int64(n))
		if !ok || step >= wantStep {
			hi = mid
			continue
		}
		best = nextPos
		lo = nextPos
	}
	return best
}

func (l *antigravityFullLog) positionAt(offset int64) bool {
	if _, err := l.f.Seek(offset, io.SeekStart); err != nil {
		return false
	}
	if l.r == nil {
		l.r = jsonlReader()
	}
	l.r.Reset(antigravityCountReader{r: l.f, n: &l.bytesRead})
	l.hasCur = false
	l.curFull = nil
	return true
}

func (l *antigravityFullLog) ensureReady(wantStep int64) bool {
	if !l.opened {
		l.opened = true
		f, err := os.Open(l.path)
		if err != nil {
			l.missing = true
			return false
		}
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			l.missing = true
			return false
		}
		l.f = f
		l.size = fi.Size()
		return l.positionAt(l.seekStart(wantStep))
	}
	if l.missing || l.f == nil {
		return false
	}
	if l.hasLastWant && wantStep < l.lastWant {
		return l.positionAt(l.seekStart(wantStep))
	}
	return true
}

func (l *antigravityFullLog) setCur(step int64, m map[string]any) {
	l.hasCur = true
	l.curStep = step
	l.curKind = str(m["type"])
	l.curFull = m
}

func (l *antigravityFullLog) advanceFromLine(res jsonLine, wantStep int64) bool {
	if res.long {
		if !res.ok || res.m == nil || res.m["step_index"] == nil {
			return false
		}
		l.setCur(int64Of(res.m["step_index"]), res.m)
		return true
	}
	step, ok := antigravityLineStepIndex(res.raw)
	if !ok || step < wantStep {
		return false
	}
	m, ok, _ := decodeJSONObjectLine(res.raw)
	if !ok {
		return false
	}
	l.setCur(step, m)
	return true
}

func (l *antigravityFullLog) find(wantStep int64, wantKind string) map[string]any {
	for {
		if l.hasCur {
			if l.curStep > wantStep {
				return nil
			}
			if l.curStep == wantStep && l.curKind == wantKind {
				return l.curFull
			}
			l.hasCur = false
			l.curFull = nil
		}
		res, err := readJSONLine(l.r)
		eof := err == nil || errors.Is(err, io.EOF)
		if !res.long && len(res.raw) == 0 && err != nil {
			return nil
		}
		if !l.advanceFromLine(res, wantStep) && !eof {
			return nil
		}
	}
}

func (l *antigravityFullLog) hydrate(m map[string]any) {
	if l == nil {
		return
	}
	fields := antigravityHydrateFields(m)
	if len(fields) == 0 {
		return
	}
	wantStep := int64Of(m["step_index"])
	if !l.ensureReady(wantStep) {
		return
	}
	l.lastWant = wantStep
	l.hasLastWant = true
	full := l.find(wantStep, str(m["type"]))
	if full == nil {
		return
	}
	for _, field := range fields {
		if val, exists := full[field]; exists {
			m[field] = val
		}
	}
}

// seedAntigravityBefore populates fromCalls, pendingWrites, cwd, and started
// from the latest PLANNER_RESPONSE before offset so tool execution steps at the
// start of an appended tail deduplicate against their planner row's calls.
func seedAntigravityBefore(path string, offset int64, fromCalls map[model.Message]int, pendingWrites map[string]string, started *time.Time) string {
	cwd, _, _ := seedAntigravityBeforeWithFull(path, offset, fromCalls, pendingWrites, started, nil)
	return cwd
}

func seedAntigravityBeforeWithFull(path string, offset int64, fromCalls map[model.Message]int, pendingWrites map[string]string, started *time.Time, fullLog *antigravityFullLog) (string, string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", false
	}
	defer func() { _ = f.Close() }()
	// Inspect the head before offset for the session start timestamp fallback and
	// the session's first non-empty user turn so incremental tail appends keep
	// T3 KindSubagent classification stable and never promote a human thread
	// that receives an agent-sent message in a later tail.
	firstStarted, firstUser, seenFirstUser := antigravityFirstUserBefore(f, path, offset, false)
	if !firstStarted.IsZero() {
		*started = firstStarted
	}
	buf := readAlignedWindowFrom(f, offset)
	if len(buf) == 0 {
		return "", firstUser, seenFirstUser
	}
	cwd := ""
	lines := bytes.Split(buf, []byte("\n"))
	lastPlanner := -1
	for i, line := range slices.Backward(lines) {
		if bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) {
			lastPlanner = i
			break
		}
	}
	if lastPlanner < 0 {
		return "", firstUser, seenFirstUser
	}
	for _, raw := range lines[lastPlanner:] {
		raw = bytes.TrimSpace(bytes.TrimPrefix(raw, []byte("\ufeff")))
		if len(raw) == 0 {
			continue
		}
		m := decodeJSONLine(raw)
		if m == nil || str(m["source"]) != "MODEL" {
			continue
		}
		fullLog.hydrate(m)
		calls, c := antigravityToolCalls(m["tool_calls"], time.Time{})
		if cwd == "" {
			cwd = c
		}
		if rawCalls, _ := m["tool_calls"].([]any); len(rawCalls) > 0 {
			clear(pendingWrites)
			antigravityNoteWrites(m["tool_calls"], pendingWrites)
		}
		text := capParsedMessage(str(m["content"]))
		if strings.TrimSpace(text) != "" {
			step := antigravityStep(str(m["type"]), text, time.Time{})
			for _, rec := range step {
				key := model.Message{Role: rec.Role, Text: rec.Text}
				if (rec.Role == RoleCommand || rec.Role == RoleFiles) && fromCalls[key] > 0 {
					fromCalls[key]--
				}
			}
			if str(m["type"]) == "CODE_ACTION" && str(m["status"]) == "DONE" {
				_ = antigravityTakeWrite(text, step, pendingWrites, time.Time{})
			}
		}
		antigravityTakeCalls(calls, fromCalls)
	}
	return cwd, firstUser, seenFirstUser
}

type antigravityT3SubagentCacheEntry struct {
	modNano int64
	size    int64
	isSub   bool
}

var antigravityT3SubagentCache sync.Map

func antigravityFileHasT3DelegatedLead(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	cacheable := flag.Lookup("test.v") == nil
	if cacheable {
		if v, ok := antigravityT3SubagentCache.Load(path); ok {
			if e, eOK := v.(antigravityT3SubagentCacheEntry); eOK && e.modNano == fi.ModTime().UnixNano() && e.size == fi.Size() {
				return e.isSub
			}
		}
	}
	f, openErr := os.Open(path)
	if openErr != nil {
		return false
	}
	_, firstUser, hasUser := antigravityFirstUserBefore(f, path, 0, true)
	_ = f.Close()
	isSub := hasUser && isAntigravityT3DelegatedPrompt(firstUser)
	if cacheable {
		antigravityT3SubagentCache.Store(path, antigravityT3SubagentCacheEntry{
			modNano: fi.ModTime().UnixNano(),
			size:    fi.Size(),
			isSub:   isSub,
		})
	}
	return isSub
}

func antigravityFirstUserBefore(f *os.File, transcriptPath string, maxOffset int64, stopOnModel bool) (time.Time, string, bool) {
	var rawRead int64
	r := jsonlReader()
	r.Reset(antigravityCountReader{r: f, n: &rawRead})
	defer func() {
		r.Reset(nil)
		jsonlReaders.Put(r)
	}()

	var headFull *antigravityFullLog
	defer func() {
		if headFull != nil {
			headFull.Close()
		}
	}()

	var started time.Time
	checkedFirstLine := false
	for {
		lineStart := rawRead - int64(r.Buffered())
		if maxOffset > 0 && lineStart >= maxOffset {
			return started, "", false
		}
		l, readErr := readJSONLine(r)
		if !l.long && len(l.raw) == 0 && readErr != nil {
			return started, "", false
		}
		isFirstLine := !checkedFirstLine
		checkedFirstLine = true
		if !isFirstLine && !stopOnModel && !l.long && !bytes.Contains(l.raw, []byte("USER_EXPLICIT")) {
			if readErr != nil {
				return started, "", false
			}
			continue
		}
		rec, recOK, _ := l.m, l.ok, l.empty
		if !l.long {
			rec, recOK, _ = decodeJSONObjectLine(l.raw)
		}
		if recOK {
			if isFirstLine {
				if ts, tsErr := time.Parse(time.RFC3339Nano, str(rec["created_at"])); tsErr == nil {
					started = ts
				}
			}
			src := str(rec["source"])
			if src == "USER_EXPLICIT" {
				if len(antigravityHydrateFields(rec)) > 0 {
					if headFull == nil {
						headFull = newAntigravityFullLog(transcriptPath)
					}
					headFull.hydrate(rec)
				}
				if cleaned := cleanAntigravityUserContent(str(rec["content"])); cleaned != "" {
					return started, cleaned, true
				}
			} else if stopOnModel && src == "MODEL" {
				return started, "", false
			}
		}
		if readErr != nil {
			return started, "", false
		}
	}
}

// isAntigravityT3DelegatedPrompt reports whether the cleaned body of a
// session's very first non-empty user turn carries a T3 Code agent-to-agent or
// delegated child task preamble rather than a human prompt.
func isAntigravityT3DelegatedPrompt(cleaned string) bool {
	trimmed := strings.TrimSpace(cleaned)
	if trimmed == "" {
		return false
	}
	firstLine, _, _ := strings.Cut(trimmed, "\n")
	firstLine = strings.TrimSpace(firstLine)
	low := strings.ToLower(firstLine)
	if strings.HasPrefix(low, "[t3 code:") &&
		(strings.HasSuffix(low, "]") || strings.Contains(low, "sent this message, not the user.]")) {
		return true
	}
	if strings.HasPrefix(low, "delegated task node:") || strings.HasPrefix(low, "[delegated task node:") {
		return true
	}
	return antigravityT3SubagentRoleRE.MatchString(firstLine)
}

func antigravityDropDeniedCall(msgs []model.Message, running []int, asked int) ([]model.Message, []int, int) {
	if len(running) == 0 {
		return msgs, running, asked
	}
	dropIdx := running[0]
	running = running[1:]
	if asked > 0 {
		asked--
	}
	if dropIdx >= 0 && dropIdx < len(msgs) {
		msgs = append(msgs[:dropIdx], msgs[dropIdx+1:]...)
		for i := range running {
			if running[i] > dropIdx {
				running[i]--
			}
		}
	}
	return msgs, running, asked
}

func antigravityResolveProject(s *model.Session, path, cwd, subWorkspace, parent string, fromOffset bool) {
	if p := projectFromPaths(s.Messages); !isHomeOrEmptyProject(p) {
		s.Project = p
		return
	}
	if !isHomeOrEmptyProject(s.Project) {
		if fromOffset && projectFromPaths(s.Messages) == "" {
			s.ProjectFromDir = true
		}
		return
	}
	if p := antigravityProjectFromFiles(s.Messages); p != "" {
		s.Project = p
		if fromOffset && projectFromPaths(s.Messages) == "" {
			s.ProjectFromDir = true
		}
		return
	}
	if s.Project == "-" || s.Project == "" {
		if cwd != "" {
			s.Project = projectName(cwd)
		} else if subWorkspace != "" {
			s.Project = projectName(subWorkspace)
		}
	}
	if isHomeOrEmptyProject(s.Project) && parent != "" {
		if pp := antigravityParentProject(path, parent); !isHomeOrEmptyProject(pp) {
			s.Project = pp
			return
		}
	}
	s.ProjectFromDir = true
}

func antigravitySessionID(path string) string {
	return filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(path))))
}

func cleanAntigravityUserContent(text string) string {
	// The IDE's own blocks can sit inside the request tag as well as beside it.
	// Match innermost closed pairs and skip inline backticked spans so an
	// unclosed tag or inline documentation mention never swallows user prose.
	for _, tag := range antigravityMetadataBlockTags {
		text = stripInnermostAntigravityBlocks(text, tag)
	}
	// The comment the IDE writes when a document is approved or rejected: it
	// stands above an empty <USER_REQUEST>, and taking the tag off only when it
	// opened the content indexed that comment as the person's words (#3326).
	text = antigravityArtifactCommentRE.ReplaceAllString(text, "")
	// The tags come off wherever they stand and whatever is around them stays:
	// a person can write above the tag, and a turn can carry two of them.
	text = stripOuterAntigravityRequestTags(text)
	return cleanAntigravityT3Envelope(strings.TrimSpace(text))
}

func isInlineBacktickedSpan(s string, start, end int) bool {
	return start > 0 && end < len(s) && s[start-1] == '`' && s[end] == '`'
}

func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func stripInnermostAntigravityBlocks(text, tag string) string {
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	if !strings.Contains(text, closeTag) {
		return text
	}
	searchFrom := 0
	for searchFrom < len(text) {
		relClose := strings.Index(text[searchFrom:], closeTag)
		if relClose < 0 {
			break
		}
		closeIdx := searchFrom + relClose
		closeEnd := closeIdx + len(closeTag)
		openIdx := strings.LastIndex(text[:closeIdx], openTag)
		if openIdx < 0 || isInlineBacktickedSpan(text, openIdx, closeEnd) {
			searchFrom = closeEnd
			continue
		}
		text = text[:openIdx] + text[closeEnd:]
		searchFrom = openIdx
	}
	return text
}

func stripOuterAntigravityRequestTags(text string) string {
	if !strings.Contains(text, "USER_REQUEST>") {
		return text
	}
	matches := antigravityRequestTagRE.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	cursor := 0
	for _, m := range matches {
		if isInlineBacktickedSpan(text, m[2], m[3]) {
			continue
		}
		b.WriteString(text[cursor:m[0]])
		b.WriteByte('\n')
		cursor = m[1]
	}
	if cursor == 0 {
		return text
	}
	b.WriteString(text[cursor:])
	return b.String()
}

func matchXMLOpenTagAt(s string, pos int, tag string) (int, bool) {
	if pos < 0 || len(s)-pos < len(tag)+2 || s[pos] != '<' || !strings.EqualFold(s[pos+1:pos+1+len(tag)], tag) {
		return 0, false
	}
	afterName := pos + 1 + len(tag)
	if s[afterName] == '>' {
		return afterName + 1, true
	}
	if !isASCIISpace(s[afterName]) {
		return 0, false
	}
	for j := afterName + 1; j < len(s); j++ {
		if s[j] == '<' {
			return 0, false
		}
		if s[j] == '>' {
			return j + 1, true
		}
	}
	return 0, false
}

func matchXMLCloseTagAt(s string, pos int, tag string) (int, bool) {
	if pos < 0 || len(s)-pos < len(tag)+3 || s[pos] != '<' || s[pos+1] != '/' || !strings.EqualFold(s[pos+2:pos+2+len(tag)], tag) {
		return 0, false
	}
	j := pos + 2 + len(tag)
	for j < len(s) && isASCIISpace(s[j]) {
		j++
	}
	if j < len(s) && s[j] == '>' {
		return j + 1, true
	}
	return 0, false
}

func findFirstUnbacktickedXMLCloseTag(s, tag string) (int, int, bool) {
	for i := 0; i < len(s); {
		rel := strings.IndexByte(s[i:], '<')
		if rel < 0 {
			return 0, 0, false
		}
		pos := i + rel
		if cEnd, ok := matchXMLCloseTagAt(s, pos, tag); ok && !isInlineBacktickedSpan(s, pos, cEnd) {
			return pos, cEnd, true
		}
		i = pos + 1
	}
	return 0, 0, false
}

func findLastUnbacktickedXMLOpenTag(s, tag string) (int, int, bool) {
	bestStart, bestEnd, found := 0, 0, false
	for i := 0; i < len(s); {
		rel := strings.IndexByte(s[i:], '<')
		if rel < 0 {
			break
		}
		pos := i + rel
		if oEnd, ok := matchXMLOpenTagAt(s, pos, tag); ok && !isInlineBacktickedSpan(s, pos, oEnd) {
			bestStart, bestEnd, found = pos, oEnd, true
			i = oEnd
			continue
		}
		i = pos + 1
	}
	return bestStart, bestEnd, found
}

func containsUnbacktickedXMLOpenTag(s, tag string) bool {
	_, _, ok := findLastUnbacktickedXMLOpenTag(s, tag)
	return ok
}

func containsUnbacktickedXMLCloseTag(s, tag string) bool {
	_, _, ok := findFirstUnbacktickedXMLCloseTag(s, tag)
	return ok
}

func matchTrailingXMLCloseTag(s, tag string) (int, bool) {
	if len(s) < len(tag)+3 || s[len(s)-1] != '>' {
		return 0, false
	}
	pos := strings.LastIndexByte(s, '<')
	if pos < 0 {
		return 0, false
	}
	if cEnd, ok := matchXMLCloseTagAt(s, pos, tag); ok && cEnd == len(s) {
		return pos, true
	}
	return 0, false
}

func peelLeadingAntigravityT3Block(s string) (string, bool) {
	for _, tag := range antigravityT3WrapperTags {
		openEnd, openOK := matchXMLOpenTagAt(s, 0, tag)
		if !openOK {
			continue
		}
		relCloseStart, relCloseEnd, closeOK := findFirstUnbacktickedXMLCloseTag(s[openEnd:], tag)
		if !closeOK {
			continue
		}
		inner := s[openEnd : openEnd+relCloseStart]
		if containsUnbacktickedXMLOpenTag(inner, tag) {
			continue
		}
		rest := s[openEnd+relCloseEnd:]
		j := 0
		for j < len(rest) && (rest[j] == ' ' || rest[j] == '\t') {
			j++
		}
		if j < len(rest) && rest[j] != '\n' && rest[j] != '\r' && rest[j] != '<' {
			continue
		}
		return strings.TrimSpace(rest), true
	}
	return s, false
}

func peelTrailingAntigravityT3Block(s string) (string, bool) {
	for _, tag := range antigravityT3WrapperTags {
		closeStart, closeOK := matchTrailingXMLCloseTag(s, tag)
		if !closeOK {
			continue
		}
		openStart, openEnd, openOK := findLastUnbacktickedXMLOpenTag(s[:closeStart], tag)
		if !openOK {
			continue
		}
		if containsUnbacktickedXMLCloseTag(s[openEnd:closeStart], tag) {
			continue
		}
		if openStart > 0 && s[openStart-1] != '>' {
			k := openStart - 1
			for k >= 0 && (s[k] == ' ' || s[k] == '\t') {
				k--
			}
			if k >= 0 && s[k] != '\n' && s[k] != '\r' {
				continue
			}
		}
		return strings.TrimSpace(s[:openStart]), true
	}
	return s, false
}

// cleanAntigravityT3Envelope peels closed outer T3 Code harness blocks
// (<t3_code_instructions>, <runtime_info>, <pull_request_linking>,
// <workspace_folders>) from the outer turn boundaries and unwraps the outer
// <user_request>...</user_request> envelope while preserving unclosed tags and
// inner prose mentioning those tags.
func cleanAntigravityT3Envelope(s string) string {
	if !strings.Contains(s, "<") {
		return s
	}
	peeled := false
	for s != "" {
		next, ok := peelLeadingAntigravityT3Block(s)
		if !ok {
			break
		}
		s = next
		peeled = true
	}
	for s != "" {
		next, ok := peelTrailingAntigravityT3Block(s)
		if !ok {
			break
		}
		s = next
		peeled = true
	}
	if openEnd, openOK := matchXMLOpenTagAt(s, 0, "user_request"); openOK {
		if closeStart, closeOK := matchTrailingXMLCloseTag(s, "user_request"); closeOK && closeStart >= openEnd {
			inner := s[openEnd:closeStart]
			if peeled || (!containsUnbacktickedXMLCloseTag(inner, "user_request") && !containsUnbacktickedXMLOpenTag(inner, "user_request")) {
				s = strings.TrimSpace(inner)
			}
		}
	}
	return s
}

// antigravityStep turns one MODEL step into the records it actually is.
//
// Only PLANNER_RESPONSE is the agent talking — 36 of 369 rows here. The rest
// are tool transcripts, and they carry the work in a readable header: a
// RUN_COMMAND names its command on a "Task Description:" line, VIEW_FILE and
// CODE_ACTION name their file. So the same change that stops shell output
// being ranked as speech also gives antigravity the file and command records
// the other harnesses with work records have.
func antigravityStep(kind, text string, t time.Time) []model.Message {
	if kind == "PLANNER_RESPONSE" || kind == "" {
		return []model.Message{{Role: "assistant", Text: text, Time: t}}
	}
	var out []model.Message
	switch kind {
	case "RUN_COMMAND", "GENERIC":
		if cmd := antigravityField(text, "Task Description:"); cmd != "" && IndexCommands() && worthIndexing(cmd) && !IsNonShellTaskDescription(cmd) {
			out = append(out, model.Message{Role: RoleCommand, Text: "$ " + cmd, Time: t})
		}
		if kind == "GENERIC" {
			if p := antigravityCLIEditPath(text); p != "" && IndexToolPaths() {
				out = append(out, model.Message{Role: RoleFiles, Text: p, Time: t})
			}
		}
	case "VIEW_FILE", "CODE_ACTION", "LIST_DIRECTORY":
		p := antigravityPath(text)
		if p != "" && IndexToolPaths() {
			out = append(out, model.Message{Role: RoleFiles, Text: p, Time: t})
		}
		// An edit tool writes the change as a diff block; the removed lines
		// are the span the other harnesses record as an edit (#3279).
		if p != "" && IndexEdits() {
			if span := antigravityRemovedLines(text); span != "" {
				out = append(out, model.Message{Role: RoleEdit, Text: p + "\n" + span, Time: t})
			}
		}
		// The added lines of the same block are the written side, which is what
		// attribution reads: a step that only adds lines has no removed side at
		// all (#3773).
		if p != "" && IndexWrites() {
			if rec := WroteRecord(p, antigravityAddedLines(text)); rec != "" {
				out = append(out, model.Message{Role: RoleWrote, Text: rec, Time: t})
			}
		}
	}
	if IndexToolOutput() {
		if body := antigravityBody(text); body != "" {
			if kind != "GENERIC" || !isAntigravitySwarmBoardEcho(text, body) {
				out = append(out, model.Message{Role: RoleToolOutput, Text: body, Time: t})
			}
		}
	}
	return out
}

type antigravityFullCheckpoints struct {
	byStep      map[int]string
	byCreatedAt map[string]string
}

func antigravityCheckpointTruncated(m map[string]any, content string) bool {
	switch tf := m["truncated_fields"].(type) {
	case []any:
		for _, item := range tf {
			if s, ok := item.(string); ok && s == "content" {
				return true
			}
		}
	case []string:
		if slices.Contains(tf, "content") {
			return true
		}
	}
	return strings.Contains(content, "<truncated ") && antigravityTruncatedMarkerRE.MatchString(content)
}

func antigravityStepIndex(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	}
	return 0, false
}

func loadAntigravityFullCheckpoints(transcriptPath string) *antigravityFullCheckpoints {
	c := &antigravityFullCheckpoints{}
	if filepath.Base(transcriptPath) != "transcript.jsonl" {
		return c
	}
	fullPath := filepath.Join(filepath.Dir(transcriptPath), "transcript_full.jsonl")
	_ = scanJSONLHinted(fullPath, 0, []byte(`"CHECKPOINT"`), func(m map[string]any) {
		if str(m["source"]) != "SYSTEM" || str(m["type"]) != "CHECKPOINT" {
			return
		}
		content := str(m["content"])
		if strings.TrimSpace(content) == "" {
			return
		}
		if idx, ok := antigravityStepIndex(m["step_index"]); ok {
			if c.byStep == nil {
				c.byStep = map[int]string{}
			}
			c.byStep[idx] = content
		}
		if ca := str(m["created_at"]); ca != "" {
			if c.byCreatedAt == nil {
				c.byCreatedAt = map[string]string{}
			}
			c.byCreatedAt[ca] = content
		}
	})
	return c
}

func (c *antigravityFullCheckpoints) lookup(m map[string]any) string {
	if c == nil {
		return ""
	}
	if idx, ok := antigravityStepIndex(m["step_index"]); ok {
		if content := c.byStep[idx]; content != "" {
			return content
		}
	}
	if ca := str(m["created_at"]); ca != "" {
		if content := c.byCreatedAt[ca]; content != "" {
			return content
		}
	}
	return ""
}

func jsonStartsWithKey(s, key string) bool {
	if !strings.HasPrefix(s, "{") {
		return false
	}
	rest := strings.TrimSpace(s[1:])
	return strings.HasPrefix(rest, `"`+key+`"`)
}

// isAntigravitySwarmBoardEcho reports whether a GENERIC step's body is a
// redundant read_board or swarm_wait tool result echoed into a worker or
// coordinator transcript. Canonical posts are indexed once from
// .system_generated/swarm/board.jsonl, so keeping every worker's read_board
// dumps would duplicate the entire board N times.
func isAntigravitySwarmBoardEcho(rawStep, body string) bool {
	if antigravityField(rawStep, "Task Description:") != "" ||
		antigravityCLIEditPath(rawStep) != "" {
		return false
	}
	if _, hasExit := antigravityExitCode("GENERIC", rawStep); hasExit {
		return false
	}
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return false
	}
	if tn := antigravityField(trimmed, "Tool Name:"); tn == "read_board" || tn == "swarm_wait" {
		return true
	}
	if strings.HasPrefix(trimmed, "Waiting for a message that calls on you by name") ||
		strings.HasPrefix(trimmed, "Waiting for board") ||
		strings.HasPrefix(trimmed, "Sleeping until another member of the swarm") {
		return true
	}
	candidate := trimmed
	if strings.HasPrefix(candidate, "The tool's output was truncated") ||
		strings.HasPrefix(candidate, "Tool output truncated") ||
		strings.HasPrefix(candidate, "[output truncated") {
		idx := strings.IndexByte(candidate, '{')
		if idx < 0 {
			return false
		}
		candidate = candidate[idx:]
	}
	if !strings.HasPrefix(candidate, "{") {
		return false
	}
	if (jsonStartsWithKey(candidate, "messages") || jsonStartsWithKey(candidate, "head")) &&
		strings.Contains(candidate, `"messages"`) &&
		(strings.Contains(candidate, `"head"`) || (strings.Contains(candidate, `"seq"`) && strings.Contains(candidate, `"agent"`))) {
		return true
	}
	if jsonStartsWithKey(candidate, "members") && strings.Contains(candidate, `"state"`) {
		return true
	}
	return false
}

// IsNonShellTaskDescription reports whether an Antigravity Task Description
// header names a scheduler or wait task rather than an interactive shell command.
func IsNonShellTaskDescription(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "$ ")))
	for _, prefix := range []string{"timer:", "cron:", "schedule:", "wait for "} {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}

// antigravityToolCalls reads the structured calls a planner row carries —
// the args the client hands its own PreToolUse hooks. The RUN_COMMAND step
// after a call does not always name the command, and without this the command
// was lost whenever it did not (#4358). The edit tools' diff stays with their
// CODE_ACTION step; the call gives only the file. Returns the first Cwd too.
func antigravityToolCalls(v any, t time.Time) ([]model.Message, string) {
	calls, _ := v.([]any)
	var out []model.Message
	cwd := ""
	for _, c := range calls {
		call, _ := c.(map[string]any)
		args, _ := call["args"].(map[string]any)
		if args == nil {
			continue
		}
		name := str(call["name"])
		switch {
		case name == "run_command" || (strings.HasPrefix(name, "mcp_") && (antigravityArg(args, "CommandLine") != "" || antigravityArg(args, "cmd") != "")):
			cmd := strings.TrimSpace(antigravityArg(args, "CommandLine"))
			if cmd == "" {
				cmd = strings.TrimSpace(antigravityArg(args, "cmd"))
			}
			if cwd == "" {
				cwd = antigravityArg(args, "Cwd")
				if cwd == "" {
					cwd = antigravityArg(args, "cwd")
				}
			}
			if cmd != "" && IndexCommands() && worthIndexing(cmd) {
				out = append(out, model.Message{Role: RoleCommand, Text: "$ " + cmd, Time: t})
			}
		case name == "view_file" || name == "replace_file_content" || name == "multi_replace_file_content" || name == "write_to_file" || name == "read_file" || name == "edit_file" || name == "write_file":
			p := antigravityArg(args, "AbsolutePath")
			if p == "" {
				p = antigravityArg(args, "TargetFile")
			}
			if p == "" {
				p = antigravityArg(args, "Path")
			}
			p = decodeURIPath(strings.TrimPrefix(p, "file://"))
			if p != "" && IndexToolPaths() {
				out = append(out, model.Message{Role: RoleFiles, Text: p, Time: t})
			}
			// Antigravity CLI (agy) edit_file and write_file record their GENERIC
			// step without a diff block or file path ("Made N replacement(s) in
			// <path>..." / "Created file."), so Target, Replacement, and Content
			// in tool_calls are the only record of what changed.
			switch name {
			case "edit_file":
				if p != "" && IndexEdits() {
					if span := strings.TrimSpace(antigravityArg(args, "Target")); span != "" {
						span = capEditSpan(span)
						out = append(out, model.Message{Role: RoleEdit, Text: p + "\n" + span, Time: t})
					}
				}
				if p != "" && IndexWrites() {
					if rec := WroteRecord(p, antigravityArg(args, "Replacement")); rec != "" {
						out = append(out, model.Message{Role: RoleWrote, Text: rec, Time: t})
					}
				}
			case "write_file":
				if p != "" && IndexWrites() {
					if rec := WroteRecord(p, antigravityArg(args, "Content")); rec != "" {
						out = append(out, model.Message{Role: RoleWrote, Text: rec, Time: t})
					}
				}
			}
		case strings.HasPrefix(name, "mcp_") && IndexToolPaths():
			if list, ok := args["paths"].([]any); ok {
				for _, item := range list {
					if s, ok := item.(string); ok {
						if p := decodeURIPath(strings.TrimPrefix(s, "file://")); p != "" {
							out = append(out, model.Message{Role: RoleFiles, Text: p, Time: t})
						}
					}
				}
			}
		}
	}
	return out, cwd
}

// antigravityExitCode reads how a command ended off the step that ran it: a
// header line "The command exited with code N.", above the step's Output:.
func antigravityExitCode(kind, text string) (int, bool) {
	if kind != "GENERIC" && kind != "RUN_COMMAND" {
		return 0, false
	}
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		// The header ends where the output starts, "Output:", "Command output:",
		// or the Stdout:/Stderr: pair; a line in the output is not the status.
		if line == "Output:" || line == "Command output:" || strings.HasPrefix(line, "Stdout:") || strings.HasPrefix(line, "Stderr:") {
			break
		}
		for _, prefix := range []string{"The command exited with code ", "Command exited with code "} {
			for _, suffix := range []string{".", ""} {
				if code, ok := statusCode(line, prefix, suffix); ok {
					return code, true
				}
			}
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			if _, rest, ok := strings.Cut(line, "exit="); ok {
				num := rest
				for i, r := range rest {
					if r == ' ' || r == ',' || r == '|' || r == ']' {
						num = rest[:i]
						break
					}
				}
				if num == "-1" {
					return 1, true
				}
				if code, ok := statusCode(num, "", ""); ok {
					return code, true
				}
			}
		}
	}
	return 0, false
}

// antigravityStampExit marks the command a step's exit belongs to: the one
// the step itself recorded, else the planner's call it names, else the
// planner's only call. With two calls and no name the code is left off
// rather than guessed, counting a call too trivial to record: its step would
// otherwise stamp the one that was. Returns the calls still waiting.
func antigravityStampExit(msgs []model.Message, running []int, asked, own int, named string, code int) []int {
	at := -1
	switch {
	case own >= 0:
		at = own
	case named != "":
		for k, i := range running {
			if msgs[i].Text == "$ "+named {
				at = i
				running = append(running[:k:k], running[k+1:]...)
				break
			}
		}
	case len(running) == 1 && asked == 1:
		at, running = running[0], nil
	}
	if at >= 0 && at < len(msgs) && !strings.Contains(msgs[at].Text, "  → exit ") {
		msgs[at].Text += fmt.Sprintf("  → exit %d", code)
	}
	return running
}

// antigravityRunCalls counts a planner row's command calls, recorded or not.
func antigravityRunCalls(v any) int {
	calls, _ := v.([]any)
	n := 0
	for _, c := range calls {
		call, _ := c.(map[string]any)
		name := str(call["name"])
		if name == "run_command" {
			n++
			continue
		}
		if strings.HasPrefix(name, "mcp_") {
			if args, _ := call["args"].(map[string]any); args != nil && (antigravityArg(args, "CommandLine") != "" || antigravityArg(args, "cmd") != "") {
				n++
			}
		}
	}
	return n
}

// antigravityNoteWrites keeps the content of the latest write_to_file call
// for each file it names. The CODE_ACTION step that runs the call says
// "Created file" and carries no diff block — 1 of 50 did on the store this was read off — so
// CodeContent is the only record of what the file was given (#4528).
func antigravityNoteWrites(v any, pending map[string]string) {
	calls, _ := v.([]any)
	for _, c := range calls {
		call, _ := c.(map[string]any)
		args, _ := call["args"].(map[string]any)
		if args == nil || str(call["name"]) != "write_to_file" {
			continue
		}
		p := decodeURIPath(strings.TrimPrefix(antigravityArg(args, "TargetFile"), "file://"))
		if p != "" {
			pending[p] = antigravityArg(args, "CodeContent")
		}
	}
}

// antigravityTakeWrite is the wrote record of a write_to_file call, once a
// finished CODE_ACTION step names its file. A step that failed names none, so
// a write that never happened is not recorded; one whose step had a diff
// block already gave its written side. The step answers the latest call for
// its file: an earlier one still waiting is a call whose step failed, and
// its content never reached the file.
func antigravityTakeWrite(text string, step []model.Message, pending map[string]string, t time.Time) []model.Message {
	// Only the step that created the file: a replace step on the same path
	// with no diff block did not run the write.
	if antigravityField(text, "Created file") == "" {
		return nil
	}
	p := antigravityPath(text)
	content, ok := pending[p]
	if !ok {
		return nil
	}
	delete(pending, p)
	for _, rec := range step {
		if rec.Role == RoleWrote {
			return nil
		}
	}
	if rec := WroteRecord(p, content); rec != "" && IndexWrites() {
		return []model.Message{{Role: RoleWrote, Text: rec, Time: t}}
	}
	return nil
}

// EditCall is a file edit or write extracted from a tool call, carrying both
// the target path and any old/new text arguments so pre/post-edit guards can
// inspect the actual edit payload.
type EditCall struct {
	ToolName  string
	FilePath  string
	OldString string
	NewString string
}

func isAntigravityExternalMCPTool(name string, suffixes ...string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if !strings.HasPrefix(lower, "mcp_") && !strings.HasPrefix(lower, "mcp__") {
		return false
	}
	if strings.HasPrefix(lower, "mcp_deja_") || strings.HasPrefix(lower, "mcp__deja__") || strings.HasPrefix(lower, "deja__") {
		return false
	}
	for _, suf := range suffixes {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

func isAntigravityTrackedFileTool(name string) bool {
	switch name {
	case "replace_file_content", "multi_replace_file_content", "write_to_file", "edit_file", "write_file", "read_file", "view_file", "read_many_files":
		return true
	}
	return isAntigravityExternalMCPTool(name, "_read", "_read_file", "_view_file", "_open", "_open_file", "_cat", "_get_file", "_edit", "_edit_file", "_write", "_write_file", "_create_file", "_replace", "_str_replace", "_patch", "_apply_patch", "_modify_file", "_update_file")
}

func antigravityStringSliceArg(args map[string]any, keys ...string) []string {
	for _, key := range keys {
		switch v := args[key].(type) {
		case []string:
			return slices.Clone(v)
		case []any:
			out := make([]string, 0, len(v))
			for _, item := range v {
				if s, ok := item.(string); ok {
					out = append(out, s)
				}
			}
			if len(out) > 0 {
				return out
			}
		case string:
			raw := antigravityArg(args, key)
			if strings.HasPrefix(strings.TrimSpace(raw), "[") {
				var out []string
				if json.Unmarshal([]byte(raw), &out) == nil && len(out) > 0 {
					return out
				}
			}
		}
	}
	return nil
}

// AntigravityEditCalls are the files a planner row's calls edit, create, or
// read before an edit, in call order, including target and replacement snippets
// when present.
func AntigravityEditCalls(toolCalls any) []EditCall {
	calls, _ := toolCalls.([]any)
	var out []EditCall
	for _, c := range calls {
		call, _ := c.(map[string]any)
		args, _ := call["args"].(map[string]any)
		name := str(call["name"])
		if !isAntigravityTrackedFileTool(name) {
			continue
		}
		p := firstNonEmpty(
			antigravityArg(args, "TargetFile"),
			antigravityArg(args, "AbsolutePath"),
			antigravityArg(args, "Path"),
			antigravityArg(args, "path"),
			antigravityArg(args, "file_path"),
			antigravityArg(args, "filePath"),
			antigravityArg(args, "target_file"),
			antigravityArg(args, "absolute_path"),
		)
		var paths []string
		if p != "" {
			paths = []string{p}
		} else {
			paths = antigravityStringSliceArg(args, "paths", "Paths")
		}
		oldS := firstNonEmpty(
			antigravityArg(args, "Target"),
			antigravityArg(args, "TargetContent"),
			antigravityArg(args, "OldString"),
			antigravityArg(args, "old_string"),
		)
		newS := firstNonEmpty(
			antigravityArg(args, "Replacement"),
			antigravityArg(args, "ReplacementContent"),
			antigravityArg(args, "CodeContent"),
			antigravityArg(args, "Content"),
			antigravityArg(args, "NewString"),
			antigravityArg(args, "new_string"),
		)
		if oldS == "" && newS == "" {
			if rawChunks := antigravityArg(args, "ReplacementChunks"); rawChunks != "" {
				var chunks []map[string]any
				if json.Unmarshal([]byte(rawChunks), &chunks) == nil {
					var olds, news []string
					for _, ch := range chunks {
						if o := strings.TrimSpace(str(ch["TargetContent"])); o != "" {
							olds = append(olds, o)
						}
						if n := strings.TrimSpace(str(ch["ReplacementContent"])); n != "" {
							news = append(news, n)
						}
					}
					oldS = strings.Join(olds, "\n")
					newS = strings.Join(news, "\n")
				}
			}
		}
		for _, rawP := range paths {
			cleanP := decodeURIPath(strings.TrimPrefix(strings.TrimSpace(rawP), "file://"))
			if cleanP == "" || IsAgentScratchPath(filepath.ToSlash(cleanP)) {
				continue
			}
			out = append(out, EditCall{ToolName: name, FilePath: cleanP, OldString: oldS, NewString: newS})
		}
	}
	return out
}

// AntigravityCommandCalls returns the command strings run by a planner row's
// built-in or external MCP shell tools.
func AntigravityCommandCalls(toolCalls any) []string {
	calls, _ := toolCalls.([]any)
	var out []string
	for _, c := range calls {
		call, _ := c.(map[string]any)
		args, _ := call["args"].(map[string]any)
		if args == nil {
			continue
		}
		name := str(call["name"])
		if name != "run_command" && !isAntigravityExternalMCPTool(name, "_cmd", "_exec", "_shell", "_command", "_run", "_run_command", "_execute", "_bash", "_terminal") {
			continue
		}
		cmd := firstNonEmpty(
			antigravityArg(args, "CommandLine"),
			antigravityArg(args, "command_line"),
			antigravityArg(args, "cmd"),
			antigravityArg(args, "command"),
			antigravityArg(args, "script"),
		)
		if strings.TrimSpace(cmd) != "" {
			out = append(out, cmd)
		}
	}
	return out
}

// antigravityArg reads one call argument. On disk each value is JSON in its
// own right — CommandLine is `"go test ./..."` with the quotes — so a value
// that decodes as a JSON string is that string; a bare one is taken as it is.
func antigravityArg(args map[string]any, key string) string {
	v := str(args[key])
	var decoded string
	if strings.HasPrefix(v, `"`) && json.Unmarshal([]byte(v), &decoded) == nil {
		return decoded
	}
	return v
}

// antigravityTakeCalls keeps the records from a row's calls and notes each,
// so the step that later names the same call adds nothing.
func antigravityTakeCalls(calls []model.Message, seen map[model.Message]int) []model.Message {
	for _, c := range calls {
		seen[model.Message{Role: c.Role, Text: c.Text}]++
	}
	return calls
}

// antigravityField reads a labelled line out of a step's header.
func antigravityField(text, label string) string {
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, label); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// antigravityEditSentence is how the edit tools name their file: "The
// following changes were made by the replace_file_content tool to: <path>."
// — a sentence, not a labelled line, so the label list never saw an edit
// (#3279).
var antigravityEditSentence = regexp.MustCompile(`changes were made by the \S+ tool to: (\S+?)\.?(?:\s|$)`)

// antigravityCLIEditSentence is how Antigravity CLI (agy) edit_file GENERIC
// steps name the edited file: "Made 1 replacement in /path/to/file starting at line 10".
var antigravityCLIEditSentence = regexp.MustCompile(`(?m)^Made \d+ replacements? in (.+?) starting at line \d+`)

func antigravityCLIEditPath(text string) string {
	if m := antigravityCLIEditSentence.FindStringSubmatch(text); m != nil {
		return decodeURIPath(strings.TrimPrefix(strings.Trim(strings.TrimSpace(m[1]), "`"), "file://"))
	}
	return ""
}

// antigravityAddedLines is the written side of the same block: its "+" lines,
// minus the "+++ b/x" header, which is not a line of the file.
func antigravityAddedLines(text string) string {
	var lines []string
	in := false
	for line := range strings.SplitSeq(text, "\n") {
		switch {
		case strings.HasPrefix(line, "[diff_block_start]"):
			in = true
		case strings.HasPrefix(line, "[diff_block_end]"):
			in = false
		case in && strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
			lines = append(lines, line[1:])
		}
	}
	return strings.Join(lines, "\n")
}

// antigravityRemovedLines is the span an edit took out: the "-" lines of the
// step's diff block, without the hunk headers, bounded like every edit span.
func antigravityRemovedLines(text string) string {
	var lines []string
	in := false
	for line := range strings.SplitSeq(text, "\n") {
		switch {
		case strings.HasPrefix(line, "[diff_block_start]"):
			in = true
		case strings.HasPrefix(line, "[diff_block_end]"):
			in = false
		case in && strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"):
			lines = append(lines, line[1:])
		}
	}
	span := strings.TrimSpace(strings.Join(lines, "\n"))
	return capEditSpan(span)
}

// antigravityPath pulls the file a step names, as a plain path: the transcript
// writes them as file:// URIs, sometimes in backticks.
func antigravityPath(text string) string {
	if m := antigravityEditSentence.FindStringSubmatch(text); m != nil {
		return decodeURIPath(strings.TrimPrefix(strings.Trim(m[1], "`"), "file://"))
	}
	if p := antigravityCLIEditPath(text); p != "" {
		return p
	}
	for _, label := range []string{"File Path:", "Created file", "Edited file", "Modified file"} {
		v := antigravityField(text, label)
		if v == "" {
			continue
		}
		v = strings.Trim(v, "`")
		if i := strings.Index(v, " "); i > 0 && strings.HasPrefix(v, "file://") {
			v = v[:i]
		}
		if p, ok := strings.CutPrefix(v, "file://"); ok {
			return decodeURIPath(strings.Trim(p, "`"))
		}
	}
	return ""
}

// decodeURIPath undoes the percent-encoding a file:// URI carries. The scheme
// is stripped textually above, which leaves `%20` where a space was — the same
// shape that put `/c%3A/Users/me/my%20app/main.go` into a Copilot Chat files
// record until #3498 parsed the URI instead of slicing it.
//
// Nothing on this machine exercises it: of 329 file:// URIs in its Antigravity
// transcripts, none is encoded, because no path here has a space in it. That is
// the blind spot #3505 is about, so the decode goes in on the writer's shape
// rather than on what one laptop happens to hold.
//
// A path that is not valid escaping — a literal `%` in a filename — is left as
// it is, because there the escape was never an escape.
func decodeURIPath(p string) string {
	if !strings.Contains(p, "%") {
		return p
	}
	decoded, err := url.PathUnescape(p)
	if err != nil {
		return p
	}
	// A decoded newline would split one path into two lines of a files record,
	// which is the guard copilotChatRefPath already has.
	if strings.ContainsAny(decoded, "\n\r") {
		return p
	}
	return decoded
}

// antigravityBody drops the timestamps every step opens with. Keeping them
// leaves records whose whole content is "Created At: … Completed At: …".
func antigravityBody(text string) string {
	lines := strings.Split(text, "\n")
	cut := 0
	for cut < len(lines) {
		l := strings.TrimSpace(lines[cut])
		if l == "" || strings.HasPrefix(l, "Created At:") || strings.HasPrefix(l, "Completed At:") {
			cut++
			continue
		}
		break
	}
	return strings.TrimSpace(strings.Join(lines[cut:], "\n"))
}

// antigravityProject resolves a conversation to the workspace it belongs to.
//
// The parser hardcoded "-" for every session, so antigravity was unreachable
// from any `--project` query — and the workspace was sitting in plain JSON in
// a directory deja already walks, no protobuf involved.
func antigravityProject(id string) string {
	fallback := ""
	for _, root := range antigravityRawRoots() {
		p := filepath.Join(root, "cache", "conversation_metadata.json")
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var doc struct {
			Conversations map[string]struct {
				Summary struct {
					WorkspaceURIs []string `json:"WorkspaceURIs"`
				} `json:"summary"`
			} `json:"conversations"`
		}
		if json.Unmarshal(b, &doc) != nil {
			continue
		}
		keys := make([]string, 0, len(doc.Conversations))
		for key := range doc.Conversations {
			if strings.HasPrefix(key, id) || strings.HasPrefix(id, key) {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		for _, key := range keys {
			for _, uri := range doc.Conversations[key].Summary.WorkspaceURIs {
				w, ok := fileURIPath(uri)
				if !ok {
					continue
				}
				proj := projectName(w)
				if !isHomeOrEmptyProject(proj) {
					return proj
				}
				if fallback == "" && proj != "" && proj != "-" {
					fallback = proj
				}
			}
		}
	}
	// conversation_metadata.json is written by the IDE. The CLI never appears
	// in it, so every `agy` session landed with no project — and a session
	// with no project is invisible to recall, which ranks within the project
	// the user is in. The CLI records the mapping in its own cache instead.
	for _, root := range AntigravityRoots() {
		b, err := os.ReadFile(filepath.Join(root, "cache", "last_conversations.json"))
		if err != nil {
			continue
		}
		var byWorkspace map[string]string
		if json.Unmarshal(b, &byWorkspace) != nil {
			continue
		}
		workspaces := make([]string, 0, len(byWorkspace))
		for workspace, conv := range byWorkspace {
			if workspace == "" {
				continue
			}
			if strings.HasPrefix(conv, id) || strings.HasPrefix(id, conv) {
				workspaces = append(workspaces, workspace)
			}
		}
		slices.Sort(workspaces)
		for _, workspace := range workspaces {
			proj := projectName(workspace)
			if !isHomeOrEmptyProject(proj) {
				return proj
			}
			if fallback == "" && proj != "" && proj != "-" {
				fallback = proj
			}
		}
	}
	if fallback != "" {
		return fallback
	}
	return "-"
}

// isAbsolutePath accepts both conventions, not the host's. A synced store
// holds whatever the machine that wrote it used. A leading `\` is rooted too:
// Windows reads \tmp\x against the current drive, never against a cwd.
func isAbsolutePath(p string) bool {
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	// C:\src or C:/src
	return len(p) > 2 && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

// resolveToolPath puts a tool call's path relative to the session's cwd onto
// that cwd, and leaves a rooted one as written. filepath.IsAbs is the host's
// rule, and on Windows it is false for /tmp/proj/retry.go, which then became
// \tmp\proj\tmp\proj\retry.go (#4438). A slash-rooted cwd is joined with
// slashes so the record reads the same whichever host indexed it.
func resolveToolPath(p, cwd string) string {
	if p == "" || cwd == "" || isAbsolutePath(p) {
		return p
	}
	if strings.HasPrefix(cwd, "/") {
		return path.Join(cwd, p)
	}
	return filepath.Join(cwd, p)
}

// slashed puts a path in one convention so the segment arithmetic below reads
// the same on either host. Go's own path handling accepts forward slashes on
// Windows, so nothing has to be converted back.
func slashed(p string) string { return strings.ReplaceAll(p, `\`, "/") }

// antigravityProjectFromFiles reads the project off the work itself.
//
// The CLI's cache holds only the newest conversation per workspace, so
// yesterday's sessions — the ones recall exists to surface — have no entry by
// the time they matter. The files a session opened do not expire: the deepest
// directory shared by all of them is the checkout it ran in.
func antigravityProjectFromFiles(messages []model.Message) string {
	if p := projectFromPaths(messages); p != "" {
		return p
	}
	var common []string
	for _, m := range messages {
		// Absolute either way round: a store synced from Windows holds
		// C:\src\main.go, and requiring a leading slash dropped every one of
		// those — on Windows itself, no CLI session would ever find its
		// project. Split on both separators for the same reason CrossBase
		// exists.
		if m.Role != RoleFiles {
			continue
		}
		for line := range strings.SplitSeq(m.Text, "\n") {
			line = CollapseWorktreePath(strings.TrimSpace(line))
			if !isAbsolutePath(line) || agentScratch(line) {
				continue
			}
			parts := strings.Split(path.Dir(slashed(line)), "/")
			if common == nil {
				common = parts
				continue
			}
			n := 0
			for n < len(common) && n < len(parts) && common[n] == parts[n] {
				n++
			}
			common = common[:n]
		}
	}
	// Three segments past the root is "/Users/<name>" — a home directory,
	// which names no project.
	if len(common) < 4 {
		return handoffProject(messages)
	}
	dir := strings.Join(common, "/")
	// A session that touched one file deep in a tree shares only that file's
	// own directory, which is a package and not the project. The checkout
	// above it is the answer whenever it is still on disk.
	for probe, depth := dir, len(common); depth >= 4; depth-- {
		if fi, err := os.Stat(filepath.Join(probe, ".git")); err == nil && (fi.IsDir() || fi.Mode().IsRegular()) {
			if fi.Mode().IsRegular() {
				probe = resolveGitWorktreeMainRoot(probe)
			}
			return cwdProjectName(probe)
		}
		probe = path.Dir(probe)
	}
	return cwdProjectName(dir)
}

var antigravityParentProjCache sync.Map // parentTranscript -> antigravityCachedProj

type antigravityCachedProj struct {
	modNano int64
	proj    string
}

func antigravityParentProject(path, parent string) string {
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(path)))))
	return antigravityTranscriptProject(root, parent)
}

func antigravityTranscriptProject(root, convID string) string {
	if pp := antigravityProject(convID); !isHomeOrEmptyProject(pp) {
		return pp
	}
	if root == "" || convID == "" || convID == "." {
		return ""
	}
	parentTranscript := filepath.Join(root, "brain", convID, ".system_generated", "logs", "transcript.jsonl")
	fi, err := os.Stat(parentTranscript)
	if err != nil {
		return ""
	}
	if v, ok := antigravityParentProjCache.Load(parentTranscript); ok {
		if c, ok := v.(antigravityCachedProj); ok && c.modNano == fi.ModTime().UnixNano() {
			return c.proj
		}
	}
	var msgs []model.Message
	parentFull := newAntigravityFullLog(parentTranscript)
	defer parentFull.Close()
	_ = scanJSONLFromOffset(parentTranscript, 0, func(m map[string]any) {
		switch str(m["source"]) {
		case "USER_EXPLICIT":
			parentFull.hydrate(m)
			if t := cleanAntigravityUserContent(str(m["content"])); t != "" {
				msgs = append(msgs, model.Message{Role: "user", Text: t})
			}
		case "MODEL":
			parentFull.hydrate(m)
			calls, _ := antigravityToolCalls(m["tool_calls"], time.Time{})
			msgs = append(msgs, calls...)
			if text := strings.TrimSpace(str(m["content"])); text != "" {
				msgs = append(msgs, antigravityStep(str(m["type"]), capParsedMessage(text), time.Time{})...)
			}
		}
	})
	proj := antigravityProjectFromFiles(msgs)
	antigravityParentProjCache.Store(parentTranscript, antigravityCachedProj{
		modNano: fi.ModTime().UnixNano(),
		proj:    proj,
	})
	return proj
}

func antigravityBrainRootAndID(p string) (root, convID string, ok bool) {
	cur := filepath.Dir(filepath.Clean(p))
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", false
		}
		if filepath.Base(parent) == "brain" {
			cid := filepath.Base(cur)
			if cid == "" || cid == "." || cid == string(filepath.Separator) {
				return "", "", false
			}
			return filepath.Dir(parent), cid, true
		}
		cur = parent
	}
}

func antigravityConversationProject(root, convID string, msgs []model.Message) string {
	if p := projectFromPaths(msgs); !isHomeOrEmptyProject(p) {
		return p
	}
	if p := antigravityProject(convID); !isHomeOrEmptyProject(p) {
		return p
	}
	if p := antigravityTranscriptProject(root, convID); !isHomeOrEmptyProject(p) {
		return p
	}
	if p := antigravityProjectFromFiles(msgs); !isHomeOrEmptyProject(p) {
		return p
	}
	if p := antigravityProject(convID); p != "" && p != "-" {
		return p
	}
	return "-"
}

func antigravityMarkdownHeading(body string) string {
	for line := range strings.SplitSeq(body, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "#") {
			h := strings.TrimSpace(strings.TrimLeft(t, "#"))
			if h != "" {
				return h
			}
		}
	}
	return ""
}

// ParseAntigravityArtifactFile reads a sibling brain/<id>/*.md artifact and
// optional *.metadata.json sidecar. Messages are emitted strictly as non-user
// roles ("assistant" for the markdown body so artifact edits do not trigger
// in-place compaction carryover, plus RoleSummary when metadata.json carries a
// summary) so agent-authored artifacts never poison standing-rule extraction or
// user-intent queries.
func ParseAntigravityArtifactFile(path string) ([]model.Session, error) {
	root, convID, ok := antigravityBrainRootAndID(path)
	if !ok {
		return nil, nil
	}
	base := filepath.Base(path)
	if strings.HasPrefix(base, "teamwork_prompt_") {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	body := strings.TrimSpace(string(raw))
	if body == "" {
		return nil, nil
	}
	var meta struct {
		Title     string `json:"title"`
		Summary   string `json:"summary"`
		UpdatedAt string `json:"updatedAt"`
	}
	if mb, mErr := os.ReadFile(path + ".metadata.json"); mErr == nil {
		_ = json.Unmarshal(mb, &meta)
	}
	var ts time.Time
	if meta.UpdatedAt != "" {
		if parsed, pErr := time.Parse(time.RFC3339Nano, meta.UpdatedAt); pErr == nil {
			ts = parsed
		} else if parsed, pErr := time.Parse(time.RFC3339, meta.UpdatedAt); pErr == nil {
			ts = parsed
		}
	}
	if ts.IsZero() {
		if fi, sErr := os.Stat(path); sErr == nil {
			ts = fi.ModTime().UTC()
		}
	}
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	title := strings.TrimSpace(meta.Title)
	if title == "" {
		title = antigravityMarkdownHeading(body)
	}
	if title == "" {
		title = stem
	}
	msgs := []model.Message{{
		Role: "assistant",
		Text: capParsedMessage(body),
		Time: ts,
	}}
	if summary := strings.TrimSpace(meta.Summary); summary != "" {
		msgs = append(msgs, model.Message{
			Role: RoleSummary,
			Text: capParsedMessage(summary),
			Time: ts,
		})
	}
	s := model.Session{
		Harness:  "antigravity",
		ID:       "artifact-" + convID + "-" + stem,
		Kind:     "artifact",
		Parent:   convID,
		Path:     path,
		Title:    "[artifact] " + title,
		Started:  ts,
		Updated:  ts,
		Messages: msgs,
	}
	s.Project = antigravityConversationProject(root, convID, s.Messages)
	return []model.Session{s}, nil
}

func parseAntigravityBoardTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	// Naive swarm board timestamps omit the offset and reflect the host's local
	// wall-clock timezone rather than UTC.
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	} {
		if t, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

func antigravitySwarmBoardTitle(boardPath, convID string) string {
	planPath := filepath.Join(filepath.Dir(boardPath), "plan.json")
	if b, err := os.ReadFile(planPath); err == nil {
		var plan struct {
			Goal struct {
				Title string `json:"title"`
			} `json:"goal"`
			Title string `json:"title"`
		}
		if json.Unmarshal(b, &plan) == nil {
			if t := strings.TrimSpace(plan.Goal.Title); t != "" {
				return "[swarm] " + t
			}
			if t := strings.TrimSpace(plan.Title); t != "" {
				return "[swarm] " + t
			}
		}
	}
	return "[swarm] " + convID
}

// ParseAntigravitySwarmBoardFile reads a canonical swarm message board
// (<root>/brain/<id>/.system_generated/swarm/board.jsonl) once, emitting every
// board post strictly as "assistant" (never "user").
func ParseAntigravitySwarmBoardFile(path string) ([]model.Session, error) {
	return ParseAntigravitySwarmBoardFileFromOffset(path, 0)
}

// ParseAntigravitySwarmBoardFileFromOffset incrementally parses appended posts
// from a canonical swarm message board starting at byte offset.
func ParseAntigravitySwarmBoardFileFromOffset(path string, offset int64) ([]model.Session, error) {
	root, convID, ok := antigravityBrainRootAndID(path)
	if !ok {
		return nil, nil
	}
	s := model.Session{
		Harness: "antigravity",
		ID:      "swarm-" + convID,
		Kind:    "swarm",
		Parent:  convID,
		Path:    path,
		Title:   antigravitySwarmBoardTitle(path, convID),
	}
	if offset > 0 {
		if f, err := os.Open(path); err == nil {
			r := jsonlReader()
			r.Reset(f)
			l, _ := readJSONLine(r)
			r.Reset(nil)
			jsonlReaders.Put(r)
			_ = f.Close()
			first, lok := l.m, l.ok
			if !l.long {
				first, lok, _ = decodeJSONObjectLine(l.raw)
			}
			if lok {
				if t := parseAntigravityBoardTime(str(first["time"])); !t.IsZero() {
					s.Started = t
				}
			}
		}
	}
	err := scanJSONLFromOffset(path, offset, func(m map[string]any) {
		text := strings.TrimSpace(str(m["text"]))
		if text == "" {
			return
		}
		t := parseAntigravityBoardTime(str(m["time"]))
		if t.IsZero() {
			t = s.Started
		}
		s.Touch(t)
		agent := strings.TrimSpace(str(m["agent"]))
		seq, hasSeq := antigravityStepIndex(m["seq"])
		var formatted string
		switch {
		case hasSeq && agent != "":
			formatted = fmt.Sprintf("[#%d @%s] %s", seq, agent, text)
		case agent != "":
			formatted = fmt.Sprintf("[@%s] %s", agent, text)
		case hasSeq:
			formatted = fmt.Sprintf("[#%d] %s", seq, text)
		default:
			formatted = text
		}
		s.Messages = append(s.Messages, model.Message{
			Role: "assistant",
			Text: capParsedMessage(formatted),
			Time: t,
		})
	})
	if len(s.Messages) == 0 {
		return nil, err
	}
	s.Project = antigravityConversationProject(root, convID, s.Messages)
	return []model.Session{s}, err
}
