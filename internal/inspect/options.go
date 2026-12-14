package inspect

import (
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

// Options specifies what session and view to inspect.
type Options struct {
	Target      string   `json:"target"`
	View        string   `json:"view,omitempty"`
	Cursor      string   `json:"cursor,omitempty"`
	Limit       int      `json:"limit,omitempty"`
	Filter      string   `json:"filter,omitempty"`
	Role        string   `json:"role,omitempty"`
	Tool        string   `json:"tool,omitempty"`
	Fields      string   `json:"fields,omitempty"`
	Full        bool     `json:"full,omitempty"`
	MaxChars    int      `json:"maxChars,omitempty"`
	Activation  string   `json:"activation,omitempty"`
	ClientName  string   `json:"clientName,omitempty"`
	filterTerms []string `json:"-"`
}

// Completeness status values.
const (
	CompletenessComplete  = "complete"
	CompletenessTruncated = "truncated"
	CompletenessUnknown   = "unknown"
)

// TargetInfo describes the parsed and resolved session target.
type TargetInfo struct {
	Raw     string `json:"raw"`
	Harness string `json:"harness"`
	ID      string `json:"id"`
	Project string `json:"project,omitempty"`
}

// SourceCoverage records source resolution facts and depth.
type SourceCoverage struct {
	IndexFound  bool   `json:"indexFound"`
	LogFile     string `json:"logFile,omitempty"`
	TotalEvents int    `json:"totalEvents"`
}

// Response is the top-level inspect payload.
type Response struct {
	SchemaVersion  int              `json:"schema_version"`
	Target         TargetInfo       `json:"target"`
	View           string           `json:"view"`
	Completeness   string           `json:"completeness"`
	SourceCoverage SourceCoverage   `json:"sourceCoverage"`
	Cursor         string           `json:"cursor,omitempty"`
	NextCursor     string           `json:"nextCursor,omitempty"`
	Notice         string           `json:"notice,omitempty"`
	Session        *SessionView     `json:"session,omitempty"`
	Timeline       *TimelineView    `json:"timeline,omitempty"`
	Lineage        *LineageView     `json:"lineage,omitempty"`
	Resources      *ResourcesView   `json:"resources,omitempty"`
	Effects        *EffectsView     `json:"effects,omitempty"`
	Compactions    *CompactionsView `json:"compactions,omitempty"`
	Spine          *SpineView       `json:"spine,omitempty"`
	State          *StateView       `json:"state,omitempty"`
}

// SessionView holds structural session metadata and high-level activity totals.
type SessionView struct {
	ID             string        `json:"id"`
	Title          string        `json:"title,omitempty"`
	CreatedAt      time.Time     `json:"createdAt"`
	UpdatedAt      *time.Time    `json:"updatedAt,omitempty"`
	CWD            string        `json:"cwd,omitempty"`
	Project        string        `json:"project,omitempty"`
	ParentSession  string        `json:"parentSession,omitempty"`
	Kind           string        `json:"kind,omitempty"`
	AgentPreset    string        `json:"agentPreset,omitempty"`
	Model          *model.Model  `json:"model,omitempty"`
	Tokens         *model.Tokens `json:"tokens,omitempty"`
	Touched        []string      `json:"touched,omitempty"`
	TotalEvents    int           `json:"totalEvents"`
	TurnCount      int           `json:"turnCount"`
	ToolCallCount  int           `json:"toolCallCount"`
	ToolErrors     int           `json:"toolErrors,omitempty"`
	Compactions    int           `json:"compactions"`
	AvailableViews []string      `json:"availableViews,omitempty"`
}

// CompactionsView lists summary/compaction milestones inside a session.
type CompactionsView struct {
	SessionID   string            `json:"sessionId"`
	TotalCount  int               `json:"totalCount"`
	Compactions []CompactionEntry `json:"compactions"`
}

// CompactionEntry represents one summary/compaction checkpoint.
type CompactionEntry struct {
	Seq         int       `json:"seq"`
	Time        time.Time `json:"time"`
	SummaryText string    `json:"summaryText"`
}

// TimelineView is a paginated chronological slice of session events.
type TimelineView struct {
	Items      []TimelineItem `json:"items"`
	TotalCount int            `json:"totalCount"`
}

// TimelineItem is one event in the session timeline.
type TimelineItem struct {
	Seq     int       `json:"seq"`
	Type    string    `json:"type"`
	Time    time.Time `json:"time"`
	Role    string    `json:"role,omitempty"`
	Tool    string    `json:"tool,omitempty"`
	Summary string    `json:"summary,omitempty"`
}

// LineageView describes parent and child/subagent/swarm/artifact edges.
type LineageView struct {
	SessionID     string         `json:"sessionId"`
	ParentSession string         `json:"parentSession,omitempty"`
	Kind          string         `json:"kind,omitempty"`
	AgentPreset   string         `json:"agentPreset,omitempty"`
	TotalChildren int            `json:"totalChildren,omitempty"`
	Children      []ChildSession `json:"children"`
}

// ChildSession describes one child session spawned or forked from the target.
type ChildSession struct {
	ID      string    `json:"id"`
	Harness string    `json:"harness"`
	Project string    `json:"project,omitempty"`
	Title   string    `json:"title,omitempty"`
	Updated time.Time `json:"updated"`
	Kind    string    `json:"kind,omitempty"`
	Agent   string    `json:"agent,omitempty"`
}

// ResourcesView aggregates tools, commands, files, URLs, and observed errors.
type ResourcesView struct {
	Tools    []ToolUsage   `json:"tools,omitempty"`
	Commands []string      `json:"commands,omitempty"`
	Files    []string      `json:"files,omitempty"`
	URLs     []string      `json:"urls,omitempty"`
	Errors   []ResourceErr `json:"errors,omitempty"`
}

// ToolUsage records how many times a tool category or tool name was invoked.
type ToolUsage struct {
	Name  string `json:"name"`
	Calls int    `json:"calls"`
}

// ResourceErr records a notable error observed in the session trace.
type ResourceErr struct {
	Seq     int    `json:"seq"`
	Tool    string `json:"tool,omitempty"`
	Message string `json:"message"`
}

// EffectsView lists ordered tool, command, and file side-effect events.
type EffectsView struct {
	Items      []EffectItem `json:"items"`
	TotalCount int          `json:"totalCount"`
}

// EffectItem represents one recorded tool/mutation/command event.
type EffectItem struct {
	Tool    string    `json:"tool"`
	Stage   string    `json:"stage"`
	Seq     int       `json:"seq"`
	Time    time.Time `json:"time"`
	Target  string    `json:"target,omitempty"`
	Details string    `json:"details,omitempty"`
}

// SpineView presents clean prompt/answer dialogue turns without tool plumbing.
type SpineView struct {
	SessionID  string      `json:"sessionId"`
	TotalTurns int         `json:"totalTurns"`
	Turns      []SpineTurn `json:"turns"`
}

// SpineTurn pairs one prompt turn with its final assistant response.
type SpineTurn struct {
	Turn            int        `json:"turn"`
	Time            *time.Time `json:"time,omitempty"`
	UserPrompt      string     `json:"user"`
	UserSeq         int        `json:"userSeq,omitempty"`
	AssistantAnswer string     `json:"assistant"`
	AssistantSeq    int        `json:"assistantSeq,omitempty"`
	ToolCallCount   int        `json:"toolCallCount,omitempty"`
}

// StateView combines compaction checkpoints with the uncompacted live tail.
type StateView struct {
	SessionID      string            `json:"sessionId"`
	Compactions    []CompactionEntry `json:"compactions"`
	TotalCompacted int               `json:"totalCompacted"`
	LiveTail       []SpineTurn       `json:"liveTail"`
	TailStartsSeq  int               `json:"tailStartsSeq"`
	TotalTurns     int               `json:"totalTurns"`
}
