// Package serve implements the local HTTP search, Booru facet catalog, lineage
// collapse, topic drift detector, and swimlane graph engine for `deja serve`.
package serve

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/inspect"
	"github.com/vshulcz/deja-vu/internal/redact"
	"github.com/vshulcz/deja-vu/internal/search"
)

// ResumeResolver maps a session's harness, id, and path to a copyable CLI
// resume command and an optional local web URL (for example Antigravity Web).
type ResumeResolver func(harness, id, path string) (cliCmd string, webURL string)

const maxTransmuteHeaderBytes = 4096

// OpenItem identifies one session in a batch POST /api/open request.
type OpenItem struct {
	Harness string `json:"harness"`           // optional if id unique; if set, must match safeIDPattern
	ID      string `json:"id"`                // required; must match safeIDPattern
	AtTurn  int    `json:"at_turn,omitempty"` // optional 1-based turn cutoff for transmute fork/merge
}

// OpenRequest is the wire payload for POST /api/open.
type OpenRequest struct {
	Harness    string     `json:"harness"`               // optional if id unique; if set, must match safeIDPattern
	ID         string     `json:"id"`                    // required unless target=="bucket"|"bucket-lf"|"transmute" with non-empty ids/items
	IDs        []string   `json:"ids,omitempty"`         // optional multi-session basket ("<id>" or "<harness>:<id>")
	Items      []OpenItem `json:"items,omitempty"`       // optional multi-session basket ({harness, id, at_turn} items from web UI)
	Target     string     `json:"target"`                // ""|"auto" (default), "terminal", "browser", "agy-web", "transmute", "bucket", "bucket-lf"
	To         string     `json:"to,omitempty"`          // optional target agent for target=="transmute" (defaults to "antigravity", or "t3" when launcher=="t3")
	AtTurn     int        `json:"at_turn,omitempty"`     // optional 1-based turn cutoff for target=="transmute"
	Goal       string     `json:"goal,omitempty"`        // optional next-task directive for target=="transmute"
	Launcher   string     `json:"launcher,omitempty"`    // optional "auto" (default), "herdr", "terminal", or "t3"
	Fresh      bool       `json:"fresh,omitempty"`       // allow same-harness whole-session fresh handoff when true
	Mode       string     `json:"mode,omitempty"`        // optional ""|"auto" (default), "research", or "code"
	T3Project  string     `json:"t3_project,omitempty"`  // optional T3 project id, title, or workspace path for launcher=="t3"
	T3Worktree string     `json:"t3_worktree,omitempty"` // optional git ref for `t3 thread start --worktree`
	T3Branch   string     `json:"t3_branch,omitempty"`   // optional branch name for `t3 thread start --branch`
	T3Provider string     `json:"t3_provider,omitempty"` // optional provider instance id for `t3 thread start --provider`
	T3Model    string     `json:"t3_model,omitempty"`    // optional model slug for `t3 thread start --model`
	T3Title    string     `json:"t3_title,omitempty"`    // optional explicit thread title for `t3 thread start --title`
}

// OpenResponse is the wire payload returned by POST /api/open.
type OpenResponse struct {
	OK              bool   `json:"ok"`
	Action          string `json:"action"` // "spawned" | "focused" | "opened" | "transmuted" | "bucketed"
	Target          string `json:"target"` // "terminal" | "browser" | "agy-web" | "transmute" | "herdr" | "t3" | "bucket" | "bucket-lf"
	Label           string `json:"label"`
	Harness         string `json:"harness"`
	ID              string `json:"id"`
	ShortID         string `json:"short_id"`
	PaneID          string `json:"pane_id,omitempty"`
	TabID           string `json:"tab_id,omitempty"`
	WorkspaceID     string `json:"workspace_id,omitempty"`
	ThreadID        string `json:"thread_id,omitempty"`
	ProjectID       string `json:"project_id,omitempty"`
	ProjectTitle    string `json:"project_title,omitempty"`
	T3Link          string `json:"t3_link,omitempty"`
	SpinePath       string `json:"spine_path,omitempty"`
	WebURL          string `json:"web_url,omitempty"`
	Container       string `json:"container,omitempty"`
	Mode            string `json:"mode,omitempty"` // "direct" | "symlink" for bucket targets
	Path            string `json:"path,omitempty"` // alias of pointer_path for POST /api/open callers
	PointerPath     string `json:"pointer_path,omitempty"`
	StagingDir      string `json:"staging_dir,omitempty"` // /tmp/gorge_* dir when Mode == "symlink"
	URI             string `json:"uri,omitempty"`
	Count           int    `json:"count,omitempty"`
	ClipboardCopied bool   `json:"clipboard_copied,omitempty"`
}

// LaunchSpec holds validated, server-resolved launch parameters handed to a Launcher.
type LaunchSpec struct {
	Harness           string
	ID                string
	ShortID           string
	Target            string   // resolved: "terminal" | "browser" | "agy-web" | "transmute" | "bucket"
	Launcher          string   // ""|"auto" (default), "herdr", "terminal", or "t3"
	WorkDir           string   // validated existing absolute dir (or "")
	Project           string   // optional session project label for T3 project matching
	Argv              []string // raw argv without shell interpolation (for terminal / st)
	AgentKind         string   // Herdr agent.start kind ("agy", "claude", "codex", etc.)
	AgentArgs         []string // Herdr agent.start args without leading executable name
	Seed              string   // continuation seed delivered via stdin for launcher=="t3"
	Title             string   // terminal window title or T3 initial thread title
	ExplicitTitle     bool     // true when caller explicitly set --title / t3_title
	T3Project         string   // optional explicit T3 project id, title, or workspace path
	T3Worktree        string   // optional `t3 thread start --worktree` ref
	T3Branch          string   // optional `t3 thread start --branch` name
	T3Provider        string   // optional `t3 thread start --provider`
	T3Model                string   // optional `t3 thread start --model`
	T3Options              []string // optional repeatable `t3 thread start --option k=v`
	RestrictT3ToRegistered bool     // true on HTTP /api/open to forbid arbitrary host dirs
	SpinePath              string   // optional 0600 lossless spine file path for target=="transmute"
	WebURL            string   // validated http/https URL
	Container         string   // optional Firefox cookieStoreId
	PointerPath       string   // validated canonical file or /tmp/gorge_* basket dir for target=="bucket"
	URI               string   // RFC 8089 file:// URI for target=="bucket"
	URIList           string   // CRLF-delimited file:// URIs for X11/Wayland text/uri-list clipboard
	Count             int      // number of staged/pointed files for target=="bucket"
	SkipHostClipboard bool     // true for non-loopback DEJA_SERVE_TOKEN HTTP requests
}

// T3Project describes one registered project in T3 Code's local state.
// WorkspaceRoot is retained server-side for directory matching and omitted from
// HTTP JSON responses so local host paths are never exposed over /api/t3/projects.
type T3Project struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	WorkspaceRoot   string `json:"-"`
	HasDefaultModel bool   `json:"-"`
	IsUmbrella      bool   `json:"is_umbrella,omitempty"`
	IsScratch       bool   `json:"is_scratch,omitempty"`
}

// T3ProjectsResponse is the wire payload for GET /api/t3/projects.
type T3ProjectsResponse struct {
	Available        bool        `json:"available"`
	EnvironmentID    string      `json:"environment_id,omitempty"`
	DefaultProjectID string      `json:"default_project_id,omitempty"`
	Projects         []T3Project `json:"projects"`
}

// Launcher executes a server-resolved LaunchSpec on the local desktop.
type Launcher interface {
	Launch(ctx context.Context, spec LaunchSpec) (OpenResponse, error)
}

// OpenInfo describes how a session can be opened natively in a terminal or browser.
type OpenInfo struct {
	OpenKind  string // "terminal" | "browser" | ""
	OpenLabel string // e.g. "st · agy", "Firefox · gemini-web"
	ResumeCmd string
	WebURL    string
	TermURI   string
	WorkDir   string
	Argv      []string
	Container string
	ErrReason string
}

// OpenResolver maps a session's harness, id, and path to its native open metadata.
type OpenResolver func(harness, id, path string) OpenInfo

// Config configures a serve Engine.
type Config struct {
	IndexDir        string           // defaults to index.DefaultDir()
	TopicsDir       string           // optional directory of Markdown 5C topic cards
	TopicsDirPinned bool             // true when caller explicitly pinned TopicsDir (e.g. --topics-dir flag)
	FacetsConfig    string           // optional JSON file with aliases/implies rules
	ReadOnly        bool             // never rebuild or mutate the on-disk index
	AllowBootLocked bool             // start with purged 423 snapshot if vault is locked at boot
	Token           string           // optional DEJA_SERVE_TOKEN for non-loopback bind
	Resume          ResumeResolver   // optional; falls back to DefaultResumeResolver
	Open            OpenResolver     // optional; falls back to DefaultOpenResolver
	Launcher        Launcher         // optional; defaults to NewDesktopLauncher()
	Now             func() time.Time // optional clock for deterministic tests
	OnReload        func()           // optional hook invoked after ReloadIfStale swaps a snapshot
}

// SearchRequest holds parameters for Engine.Search.
type SearchRequest struct {
	Query          string
	Sort           string // "relevance" (default) or "date"
	Limit          int    // default 30, max 200
	Offset         int
	IncludeSpawned bool
	AsOf           string // optional temporal cutoff (YYYY-MM-DD, RFC3339, or relative)
}

// GraphRequest holds parameters for Engine.Graph.
type GraphRequest struct {
	Query          string
	Days           int // default 90
	MaxLanes       int // default 10
	MaxNodes       int // default 180
	IncludeSpawned bool
	Zoom           string // ""|"l1" (default), "l0" (macro domains), "l2" (micro session turn/compaction DAG)
	FocusLane      string // optional lane filter ("domain:<slug>", "topic:<slug>", "repo:<slug>")
	FocusHarness   string // optional harness hint for Zoom=="l2"
	FocusID        string // target session ID for Zoom=="l2"
}

// MetaResponse is the wire payload for GET /api/meta.
type MetaResponse struct {
	TotalSessions     int               `json:"total_sessions"`
	VisibleEpisodes   int               `json:"visible_episodes"`
	CollapsedSpawned  int               `json:"collapsed_spawned"`
	Harnesses         int               `json:"harnesses"`
	HarnessColors     map[string]string `json:"harness_colors"`
	DateStart         string            `json:"date_start"`
	DateEnd           string            `json:"date_end"`
	PreservedSessions int               `json:"preserved_sessions"`
	TotalNotes        int               `json:"total_notes"`
	TotalRecalls      int               `json:"total_recalls"`
	PolicyWithheld    int               `json:"policy_withheld"`
	PolicyRule        string            `json:"policy_rule"`
	ReadOnly          bool              `json:"read_only"`
	TopicsAvailable   []string          `json:"topics_available"`
	TopicsRail        []TopicRailItem   `json:"topics_rail,omitempty"`
	IndexStamp        string            `json:"index_stamp"`
}

// TopicsRequest holds parameters for Engine.Topics (GET /api/topics).
type TopicsRequest struct {
	Query          string
	Kind           string // ""|"all" (default), "emergent" (alias "auto"), "curated" (alias "5c"), "drifted"
	Sort           string // ""|"activity" (default), "count", "drift", "recent"
	IncludeSpawned bool
}

// TopicsResponse is the wire payload for GET /api/topics.
type TopicsResponse struct {
	Query           string         `json:"query"`
	Kind            string         `json:"kind"`
	Sort            string         `json:"sort"`
	ElapsedMs       float64        `json:"elapsed_ms"`
	Total           int            `json:"total"`
	CuratedCount    int            `json:"curated_count"`
	EmergentCount   int            `json:"emergent_count"`
	DriftedCount    int            `json:"drifted_count"`
	CoveredEpisodes int            `json:"covered_episodes"`
	VisibleEpisodes int            `json:"visible_episodes"`
	Topics          []TopicSummary `json:"topics"`
}

// TopicSummary is one curated 5C or emergent auto-discovered topic row.
type TopicSummary struct {
	Slug             string         `json:"slug"`
	Title            string         `json:"title"`
	Kind             string         `json:"kind"`                        // "curated" | "emergent"
	Domain           string         `json:"domain,omitempty"`            // e.g. "infra", "code", "research", or 5C Domain
	Board            string         `json:"board,omitempty"`             // normalized Phorge board tag, e.g. "#gb"
	Query            string         `json:"query"`                       // always "+topic:<slug>"
	Summary          string         `json:"summary"`                     // 1-line C1 summary or newest settled exemplar
	LatestConclusion string         `json:"latest_conclusion,omitempty"` // newest substantive meta.Settled
	EpisodeCount     int            `json:"episode_count"`
	UniqueThreads    int            `json:"unique_threads"`
	Recent7d         int            `json:"recent_7d"`
	Recent30d        int            `json:"recent_30d"`
	DriftCount       int            `json:"drift_count"`
	CuratedUpdated   string         `json:"curated_updated,omitempty"`
	LastActive       string         `json:"last_active"`
	RelativeTime     string         `json:"relative_time"`
	BurstLevel       int            `json:"burst_level"` // Kleinberg 3-state: 0=dormant, 1=steady, 2=burst
	ActivityScore    float64        `json:"activity_score"`
	Bins             []int          `json:"bins"` // len==12 weekly bins ending at now
	Repos            []string       `json:"repos"`
	Hosts            []string       `json:"hosts"`
	Harnesses        []string       `json:"harnesses"`
	SubsumedTags     []string       `json:"subsumed_tags"`
	SignatureTerms   []string       `json:"signature_terms"`
	TopFiles         []string       `json:"top_files"`
	TopCommands      []string       `json:"top_commands"`
	DriftEpisodes    []DriftEpisode `json:"drift_episodes,omitempty"`
}

// TopicRailItem is a compact curated or emergent topic entry for the facet rail.
type TopicRailItem struct {
	Slug       string `json:"slug"`
	Kind       string `json:"kind"` // "curated" | "emergent"
	Count      int    `json:"count"`
	DriftCount int    `json:"drift_count"`
	BurstLevel int    `json:"burst_level"`
	Query      string `json:"query"` // "+topic:<slug>"
}

// SearchResponse is the wire payload for GET /api/search.
type SearchResponse struct {
	Query            string                   `json:"query"`
	FreeText         string                   `json:"free_text"`
	Terms            []string                 `json:"terms"`
	ActiveFacets     []ActiveFacet            `json:"active_facets"`
	Since            string                   `json:"since"`
	AsOf             string                   `json:"as_of,omitempty"`
	Sort             string                   `json:"sort"`
	IncludeSpawned   bool                     `json:"include_spawned"`
	ElapsedMs        float64                  `json:"elapsed_ms"`
	Total            int                      `json:"total"`
	TotalUncollapsed int                      `json:"total_uncollapsed"`
	PolicyWithheld   int                      `json:"policy_withheld"`
	PolicyRule       string                   `json:"policy_rule"`
	Topic            *TopicCard               `json:"topic,omitempty"`
	Facets           map[string][]FacetBucket `json:"facets"`
	Episodes         []EpisodeSummary         `json:"episodes"`
}

// ActiveFacet describes one parsed Booru facet filter token from a query.
type ActiveFacet struct {
	Namespace string `json:"namespace"`
	Value     string `json:"value"`
	Negated   bool   `json:"negated"`
	Token     string `json:"token"`
}

// FacetBucket is one live count row in the Booru facet rail.
type FacetBucket struct {
	Value   string `json:"value"`
	Count   int    `json:"count"`
	Active  bool   `json:"active"`
	Negated bool   `json:"negated"`
}

// TopicCard is a pinned 5C or emergent topic summary with drift tracking.
type TopicCard struct {
	Slug          string         `json:"slug"`
	Title         string         `json:"title"`
	Kind          string         `json:"kind,omitempty"`
	Domain        string         `json:"domain"`
	Board         string         `json:"board,omitempty"`
	Updated       string         `json:"updated"`
	EpisodeCount  int            `json:"episode_count,omitempty"`
	C1Summary     string         `json:"c1_summary"`
	C3Invariants  []string       `json:"c3_invariants"`
	C4Pointers    []string       `json:"c4_pointers"`
	SubsumedTags  []string       `json:"subsumed_tags,omitempty"`
	DriftCount    int            `json:"drift_count"`
	DriftEpisodes []DriftEpisode `json:"drift_episodes"`
}

// DriftEpisode is a compact reference to an episode newer than a topic card.
type DriftEpisode struct {
	ID      string `json:"id"`
	ShortID string `json:"short_id"`
	Harness string `json:"harness"`
	Title   string `json:"title"`
	Updated string `json:"updated"`
}

// EpisodeSummary is one search result card returned by GET /api/search.
type EpisodeSummary struct {
	ID             string         `json:"id"`
	ShortID        string         `json:"short_id"`
	Harness        string         `json:"harness"`
	HarnessColor   string         `json:"harness_color"`
	Project        string         `json:"project"`
	Title          string         `json:"title"`
	RawTitle       string         `json:"raw_title,omitempty"`
	Conclusion     string         `json:"conclusion,omitempty"`
	Started        string         `json:"started"`
	Updated        string         `json:"updated"`
	RelativeTime   string         `json:"relative_time"`
	Score          float64        `json:"score"`
	ScoreReasons   []string       `json:"score_reasons"`
	IsSpawned      bool           `json:"is_spawned"`
	IsPreserved    bool           `json:"is_preserved"`
	IsNote         bool           `json:"is_note"`
	Lifecycle      string         `json:"lifecycle"`
	Words          int            `json:"words"`
	TotalTurns     int            `json:"total_turns"`
	TouchedFiles   []string       `json:"touched_files"`
	TouchedMore    int            `json:"touched_more"`
	Commands       []string       `json:"commands"`
	Facets         []string       `json:"facets"`
	ChildCount     int            `json:"child_count"`
	Children       []ChildSummary `json:"children"`
	Snippets       []Snippet      `json:"snippets"`
	ToolMatchCount int            `json:"tool_match_count"`
	TurnHits       []TurnHit      `json:"turn_hits"`
	ResumeCmd      string         `json:"resume_cmd"`
	WebURL         string         `json:"web_url"`
	OpenKind       string         `json:"open_kind,omitempty"`
	OpenLabel      string         `json:"open_label,omitempty"`
	TermURI        string         `json:"term_uri,omitempty"`
	CanBucket      bool           `json:"can_bucket"`
	CanTransmute   bool           `json:"can_transmute"`
	CanFork        bool           `json:"can_fork"`
	HasSourceFile  bool           `json:"has_source_file"`
	SourceKind     string         `json:"source_kind,omitempty"`
	ReusedCount    int            `json:"reused_count,omitempty"`
	CitedByCount   int            `json:"cited_by_count,omitempty"`
	TrailCount     int            `json:"trail_count,omitempty"`
	SharedFrom     string         `json:"shared_from,omitempty"`
}

// ChildSummary is a compact collapsed subagent or worker summary.
type ChildSummary struct {
	ID      string `json:"id"`
	ShortID string `json:"short_id"`
	Harness string `json:"harness"`
	Agent   string `json:"agent"`
	Title   string `json:"title"`
	Updated string `json:"updated"`
	Kind    string `json:"kind"`
}

// ParentSummary is a compact reference to a session's parent episode.
type ParentSummary struct {
	ID      string `json:"id"`
	ShortID string `json:"short_id"`
	Harness string `json:"harness"`
	Title   string `json:"title"`
}

// Snippet is a redacted KWIC dialogue excerpt with UTF-16 highlight ranges.
type Snippet struct {
	TurnIndex  int      `json:"turn_index"`
	Role       string   `json:"role"`
	Text       string   `json:"text"`
	Highlights [][2]int `json:"highlights"`
}

// TurnHit marks a matching turn position for the Turn-Heat Sparkline.
type TurnHit struct {
	TurnIndex  int     `json:"turn_index"`
	TotalTurns int     `json:"total_turns"`
	Role       string  `json:"role"`
	Score      float64 `json:"score"`
	IsDialogue bool    `json:"is_dialogue"`
}

// SessionResponse is the wire payload for GET /api/session.
type SessionResponse struct {
	ID                   string           `json:"id"`
	ShortID              string           `json:"short_id"`
	Harness              string           `json:"harness"`
	HarnessColor         string           `json:"harness_color"`
	Project              string           `json:"project"`
	Title                string           `json:"title"`
	RawTitle             string           `json:"raw_title,omitempty"`
	Started              string           `json:"started"`
	Updated              string           `json:"updated"`
	Words                int              `json:"words"`
	TouchedFiles         []string         `json:"touched_files"`
	Commands             []string         `json:"commands"`
	Facets               []string         `json:"facets"`
	ResumeCmd            string           `json:"resume_cmd"`
	WebURL               string           `json:"web_url"`
	OpenKind             string           `json:"open_kind,omitempty"`
	OpenLabel            string           `json:"open_label,omitempty"`
	TermURI              string           `json:"term_uri,omitempty"`
	CanBucket            bool             `json:"can_bucket"`
	CanTransmute         bool             `json:"can_transmute"`
	CanFork              bool             `json:"can_fork"`
	IsNote               bool             `json:"is_note"`
	Lifecycle            string           `json:"lifecycle,omitempty"`
	HasSourceFile        bool             `json:"has_source_file"`
	SourceKind           string           `json:"source_kind,omitempty"`
	Parent               *ParentSummary   `json:"parent,omitempty"`
	Children             []ChildSummary   `json:"children"`
	MessagesTotal        int              `json:"messages_total"`
	MessagesCapped       bool             `json:"messages_capped"`
	BestMatchedTurn      int              `json:"best_matched_turn,omitempty"`
	MatchedTurns         []int            `json:"matched_turns"`
	DialogueMatchedTurns []int            `json:"dialogue_matched_turns"`
	Messages             []SessionMessage `json:"messages"`
	ReusedCount          int              `json:"reused_count,omitempty"`
	CitedByCount         int              `json:"cited_by_count,omitempty"`
	TrailCount           int              `json:"trail_count,omitempty"`
	SharedFrom           string           `json:"shared_from,omitempty"`
	RelatedEpisodes      []RelatedEpisode `json:"related_episodes,omitempty"`
	Glue                 []RelatedEpisode `json:"glue,omitempty"`
}

// SessionMessage is one redacted turn returned in SessionResponse.
type SessionMessage struct {
	TurnIndex  int      `json:"turn_index"`
	SpineTurn  int      `json:"spine_turn,omitempty"`
	Role       string   `json:"role"`
	Text       string   `json:"text"`
	Time       string   `json:"time"`
	IsWork     bool     `json:"is_work"`
	IsMatch    bool     `json:"is_match"`
	Truncated  bool     `json:"truncated,omitempty"`
	RawBytes   int      `json:"raw_bytes,omitempty"`
	Highlights [][2]int `json:"highlights"`
}

// TurnResponse is the wire payload for GET /api/turn returning one unclipped
// redacted turn (<= 4 MiB ceiling) for lossless 1-click copy.
type TurnResponse struct {
	ID         string   `json:"id"`
	Harness    string   `json:"harness"`
	TurnIndex  int      `json:"turn_index"`
	Role       string   `json:"role"`
	Text       string   `json:"text"`
	Time       string   `json:"time"`
	IsWork     bool     `json:"is_work"`
	Truncated  bool     `json:"truncated,omitempty"`
	RawBytes   int      `json:"raw_bytes"`
	Highlights [][2]int `json:"highlights,omitempty"`
}

// RelatedEpisode represents one Memex / Glue cross-session associative or causal trail link.
type RelatedEpisode struct {
	Kind         string   `json:"kind"` // "cited_by" | "cites" | "file_before" | "file_after" | "shared_from" | "fork" | "co_open"
	ID           string   `json:"id"`
	ShortID      string   `json:"short_id"`
	Harness      string   `json:"harness"`
	HarnessColor string   `json:"harness_color"`
	Project      string   `json:"project,omitempty"`
	Title        string   `json:"title"`
	Updated      string   `json:"updated,omitempty"`
	RelativeTime string   `json:"relative_time,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	Note         string   `json:"note,omitempty"`
	SharedFiles  []string `json:"shared_files,omitempty"`
	TurnIndex    int      `json:"turn_index,omitempty"`
	Count        int      `json:"count,omitempty"`
}

// CitationItem represents a resolved or inline deja:<id> / conversation://<id> citation.
type CitationItem struct {
	Target    string `json:"target"`
	ID        string `json:"id,omitempty"`
	ShortID   string `json:"short_id,omitempty"`
	Harness   string `json:"harness,omitempty"`
	Title     string `json:"title,omitempty"`
	Direction string `json:"direction,omitempty"` // "cites" | "cited_by"
	Seq       *int   `json:"seq,omitempty"`
	Note      string `json:"note,omitempty"`
}

// InspectAPIResponse wraps inspect.Response with scrubbed local paths and
// Memex Glue / citation trails for GET /api/inspect.
type InspectAPIResponse struct {
	inspect.Response
	ReusedCount     int              `json:"reused_count,omitempty"`
	CitedByCount    int              `json:"cited_by_count,omitempty"`
	SharedFrom      string           `json:"shared_from,omitempty"`
	RelatedEpisodes []RelatedEpisode `json:"related_episodes,omitempty"`
	Glue            []RelatedEpisode `json:"glue,omitempty"`
	Citations       []CitationItem   `json:"citations,omitempty"`
}

// GraphBreadcrumb represents one clickable zoom ancestor in the graph breadcrumb bar.
type GraphBreadcrumb struct {
	Zoom         string `json:"zoom"`                    // "l0" | "l1" | "l2"
	Label        string `json:"label"`                   // display label
	FocusLane    string `json:"focus_lane,omitempty"`    // optional lane scope
	FocusHarness string `json:"focus_harness,omitempty"` // optional harness scope
	FocusID      string `json:"focus_id,omitempty"`      // optional session scope
}

// GraphTurnChild describes a child subagent or forked/transmuted session branching off a specific turn.
type GraphTurnChild struct {
	ID      string `json:"id"`
	ShortID string `json:"short_id"`
	Harness string `json:"harness"`
	Title   string `json:"title"`
	Kind    string `json:"kind"` // "subagent" | "fork" | "transmute" | "merge"
}

// GraphTurnNode represents one turn or compaction checkpoint in the L2 session DAG.
type GraphTurnNode struct {
	Turn        int              `json:"turn"`                  // 1-based spine turn index (0 for standalone compaction node)
	UserSeq     int              `json:"user_seq,omitempty"`    // 0-based raw transcript message index for ?focus= jumps
	NodeID      string           `json:"node_id"`               // "t:1" or "c:1"
	Kind        string           `json:"kind"`                  // "turn" | "compaction"
	Time        string           `json:"time,omitempty"`        // RFC3339 timestamp if recorded
	UserText    string           `json:"user_text,omitempty"`   // redacted, clipped user prompt preview
	AssistText  string           `json:"assist_text,omitempty"` // redacted, thinking-stripped assistant answer preview
	Summary     string           `json:"summary,omitempty"`     // redacted compaction checkpoint preview
	ToolCalls   int              `json:"tool_calls,omitempty"`
	HasEdits    bool             `json:"has_edits,omitempty"`
	HadError    bool             `json:"had_error,omitempty"`
	EditedFiles []string         `json:"edited_files,omitempty"`
	Forks       []GraphTurnChild `json:"forks,omitempty"`
}

// GraphResponse is the wire payload for GET /api/graph.
type GraphResponse struct {
	Zoom            string            `json:"zoom,omitempty"` // "l0" | "l1" | "l2"
	FocusLane       string            `json:"focus_lane,omitempty"`
	FocusHarness    string            `json:"focus_harness,omitempty"`
	FocusID         string            `json:"focus_id,omitempty"`
	FocusShortID    string            `json:"focus_short_id,omitempty"`
	FocusTitle      string            `json:"focus_title,omitempty"`
	FocusProject    string            `json:"focus_project,omitempty"`
	CanTransmute    bool              `json:"can_transmute,omitempty"`
	Breadcrumbs     []GraphBreadcrumb `json:"breadcrumbs,omitempty"`
	DateStart       string            `json:"date_start"`
	DateEnd         string            `json:"date_end"`
	Lanes           []GraphLane       `json:"lanes"`
	Nodes           []GraphNode       `json:"nodes"`
	Edges           []GraphEdge       `json:"edges"`
	Turns           []GraphTurnNode   `json:"turns,omitempty"`
	TotalTurns      int               `json:"total_turns,omitempty"`
	CompactionCount int               `json:"compaction_count,omitempty"`
}

// GraphLane is one horizontal swimlane row in the interactive SVG timeline.
type GraphLane struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Count      int    `json:"count"`
	TopicSlug  string `json:"topic_slug"`
	Domain     string `json:"domain,omitempty"`
	Board      string `json:"board,omitempty"`
	ForkCount  int    `json:"fork_count,omitempty"`
	MergeCount int    `json:"merge_count,omitempty"`
	Bins       []int  `json:"bins"`
}

// GraphNode is one episode (L1) or domain cluster (L0) plotted onto a swimlane.
type GraphNode struct {
	ID           string `json:"id"`
	ShortID      string `json:"short_id"`
	Harness      string `json:"harness"`
	HarnessColor string `json:"harness_color"`
	Lane         string `json:"lane"`
	Title        string `json:"title"`
	Updated      string `json:"updated"`
	Day          string `json:"day"`
	Weight       int    `json:"weight"`
	ChildCount   int    `json:"child_count"`
	TouchedCount int    `json:"touched_count"`
	HasEdits     bool   `json:"has_edits"`
	TurnCount    int    `json:"turn_count,omitempty"`
	TransmuteOp  string `json:"transmute_op,omitempty"` // ""|"handoff"|"fork"|"merge"
	ParentCount  int    `json:"parent_count,omitempty"`
	RevCount     int    `json:"rev_count,omitempty"` // collapsed 1-turn edit-fork revisions
	CanTransmute bool   `json:"can_transmute,omitempty"`
	Subtrack     int    `json:"subtrack,omitempty"`
}

// GraphEdge connects related episodes (L1), domains (L0), or turns (L2).
type GraphEdge struct {
	FromID   string `json:"from_id"`
	ToID     string `json:"to_id"`
	Kind     string `json:"kind"`                // "lineage", "foster", "merge", "continuation", "citation", or "glue"
	FromTurn int    `json:"from_turn,omitempty"` // 1-based source turn anchor when forked/transmuted at @T<N>
	Causal   bool   `json:"causal,omitempty"`    // true for hard causal edges (lineage/foster/merge), false for associative
	Op       string `json:"op,omitempty"`        // "fork" | "handoff" | "merge" | "subagent" | "prefix_fork"
	Weight   int    `json:"weight,omitempty"`    // cross-domain bridge count at L0
}

// NotesRecallsResponse is the wire payload for GET /api/notes.
type NotesRecallsResponse struct {
	Notes           []NoteItem   `json:"notes"`
	TotalNotes      int          `json:"total_notes"`
	NotesWithheld   int          `json:"notes_withheld"`
	Recalls         []RecallItem `json:"recalls"`
	TotalRecalls    int          `json:"total_recalls"`
	RecallsWithheld int          `json:"recalls_withheld"`
	PolicyRule      string       `json:"policy_rule"`
}

// NoteItem is one redacted promoted or synced decision note.
type NoteItem struct {
	Project string   `json:"project"`
	State   string   `json:"state"`
	Title   string   `json:"title"`
	Text    string   `json:"text"`
	Tags    []string `json:"tags"`
	At      string   `json:"at"`
}

// RecallItem is one redacted recall injection snapshot.
type RecallItem struct {
	Time     string   `json:"time"`
	Kind     string   `json:"kind"`
	Sessions int      `json:"sessions"`
	Bytes    int      `json:"bytes"`
	Policy   string   `json:"policy"`
	Terms    []string `json:"terms"`
	Digest   string   `json:"digest"`
}

var (
	safeIDPattern             = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	antigravityUUIDPrefix     = regexp.MustCompile(`^artifact-([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})(?:-|$)`)
	antigravitySwarmUUIDExact = regexp.MustCompile(`^swarm-([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})(?:-|$)`)

	ruLoginPassPairRE = regexp.MustCompile(`(?i)((?:^|[^\p{L}\p{N}_])(?:логин\p{L}*|почт\p{L}*|email|e-mail|юзер\p{L}*|пользовател\p{L}*)[\s*_` + "`" + `]*(?:\+|и|/|&|,)[\s*_` + "`" + `]*парол\p{L}*[\s*_` + "`" + `]*[:=—-][\s*_` + "`" + `]*)((?:[` + "`" + `"']?[^\s,;/` + "`" + `"']+[` + "`" + `"']?\s*/\s*[` + "`" + `"']?[^\s,;` + "`" + `]+[` + "`" + `"']?)|[^\n,;-]+)`)
	ruLoginPassBareRE = regexp.MustCompile(`(?i)((?:^|[^\p{L}\p{N}_])(?:логин\p{L}*|почт\p{L}*|email|e-mail)\s*(?:\+|и|/|&|,)\s*парол\p{L}*\s+)([` + "`" + `"']?[A-Za-z0-9._@+-]{2,64}[` + "`" + `"']?\s*/\s*[^\s,;]+)`)
	ruPassAssignRE    = regexp.MustCompile(`(?i)((?:^|[^\p{L}\p{N}_])парол(?:ь|я|ю|ем|ём|е)[\s*_` + "`" + `]*[:=—-][\s*_` + "`" + `]*)([^\s,;]+(?:\s*/\s*[^\s,;]+)?)`)
	enCredAssignRE    = regexp.MustCompile(`(?i)(\b(?:password|passwd|passcode|api[_-]?key|client[_-]?secret|access[_-]?secret|secret[_-]?key|secret)\s*[:=]\s*)([^\s,;]+)`)
	enLoginPassPairRE = regexp.MustCompile(`(?i)(\b(?:login|user(?:name)?)\s*[:=]\s*\S+\s+pass(?:word|wd|code)?\s*[:=]\s*)([^\s,;]+)`)
	loginSlashPairRE  = regexp.MustCompile(`(?i)((?:^|[^\p{L}\p{N}_])(?:вход|login|logins|cred(?:ential)?s?|auth(?:entication)?|учетк\p{L}*|учётк\p{L}*)[^\n:=\[]{0,48}[:=—-][\s*_` + "`" + `]*)([` + "`" + `"']?(?:[A-Za-z0-9._@+-]{2,64}|\[redacted[^\]]*\])[` + "`" + `"']?\s*/\s*[^\s,;]+)`)
	spacedSecretTokRE = regexp.MustCompile(`(?i)((?:^|[^\p{L}\p{N}_])(?:токен\p{L}*|парол(?:ь|я|ю|ем|ём|е)|секрет\p{L}*|token|password|passwd|secret)\s+)([A-Za-z0-9/+=._-]{10,})`)
	urlUserPassRE     = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]{1,64}:)([^/\s@]{1,128})(@)`)
)

var benignCredPlaceholders = map[string]bool{
	"true": true, "false": true, "null": true, "nil": true, "none": true,
	"empty": true, "required": true, "optional": true, "string": true,
	"bool": true, "boolean": true, "int": true, "integer": true,
	"env": true, "stdin": true, "unset": true, "disabled": true, "enabled": true,
	"masked": true, "redacted": true, "hidden": true,
}

// NormalizeAntigravityID extracts the parent 36-char conversation UUID when id
// is an indexed Antigravity artifact ("artifact-<uuid>-<slug>") or swarm worker
// ("swarm-<uuid>") key.
func NormalizeAntigravityID(id string) string {
	id = strings.TrimSpace(id)
	if m := antigravityUUIDPrefix.FindStringSubmatch(id); len(m) == 2 {
		return m[1]
	}
	if m := antigravitySwarmUUIDExact.FindStringSubmatch(id); len(m) == 2 {
		return m[1]
	}
	if rest, ok := strings.CutPrefix(id, "swarm-"); ok && rest != "" {
		return rest
	}
	return id
}

// DefaultResumeResolver provides a safe fallback CLI resume command and local
// web URL when Config.Resume is nil. Unsafe or empty IDs return empty strings
// so untrusted characters can never enter a copyable shell command or URL.
func DefaultResumeResolver(harness, id, _ string) (cliCmd, webURL string) {
	id = strings.TrimSpace(id)
	if id == "" || !safeIDPattern.MatchString(id) {
		return "", ""
	}
	shortID := digest.Short(id)
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "antigravity":
		convID := NormalizeAntigravityID(id)
		return "agy -r " + convID, "https://127.0.0.1:41997/?cascadeId=" + convID
	case "claude":
		return "claude --resume " + id, ""
	case "codex":
		return "codex resume " + id, ""
	case "opencode":
		return "opencode -s " + id, ""
	case "gemini":
		return "gemini --resume " + id, ""
	case "cursor":
		return "cursor-agent --resume " + id, ""
	default:
		return "deja resume " + shortID, ""
	}
}

func isAlreadyRedactedValue(val string) bool {
	low := strings.ToLower(strings.TrimSpace(val))
	low = strings.TrimRight(low, ".,;:!?)")
	if strings.HasPrefix(low, "[redacted") {
		end := strings.IndexByte(low, ']')
		return end >= 0 && strings.TrimSpace(low[end+1:]) == ""
	}
	if strings.HasPrefix(low, "<redacted") {
		end := strings.IndexByte(low, '>')
		return end >= 0 && strings.TrimSpace(low[end+1:]) == ""
	}
	return false
}

func scrubRegexSecretValue(re *regexp.Regexp, s string, allowBenign bool) string {
	return re.ReplaceAllStringFunc(s, func(match string) string {
		sub := re.FindStringSubmatchIndex(match)
		if len(sub) < 6 {
			return match
		}
		prefix := match[sub[2]:sub[3]]
		val := match[sub[4]:sub[5]]
		if isAlreadyRedactedValue(val) {
			return match
		}
		if allowBenign {
			clean := strings.ToLower(strings.Trim(strings.TrimSpace(val), `"'`+"`"+`,.;:()[]{}`))
			if clean == "" || benignCredPlaceholders[clean] {
				return match
			}
		}
		return prefix + "[REDACTED]"
	})
}

func isOpaqueSecretToken(val string) bool {
	s := strings.TrimRight(strings.TrimSpace(val), ".,;:!?)")
	if len(s) < 10 {
		return false
	}
	letters, digits, hexChars := 0, 0, 0
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
			hexChars++
		case (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			letters++
			hexChars++
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			letters++
		}
	}
	if hexChars == len(s) && digits > 0 && letters > 0 {
		return true
	}
	return digits >= 2 && letters >= 3
}

func isInvisibleRedactRune(r rune) bool {
	switch {
	case r == '\n' || r == '\t':
		return false
	case r == '\r' || r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
		return true
	case r == '\u00ad' || r == '\u200b' || r == '\u200c' || r == '\u2060' || r == '\ufeff':
		return true
	case r == '\u200e' || r == '\u200f' || r == '\u061c' ||
		(r >= '\u202a' && r <= '\u202e') ||
		(r >= '\u2066' && r <= '\u2069'):
		return true
	case r >= '\U000e0000' && r <= '\U000e007f':
		return true
	default:
		return false
	}
}

func stripInvisibleRedactRunes(s string) string {
	if s == "" {
		return ""
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	s = redact.StripEscapes(s)
	if !strings.ContainsFunc(s, isInvisibleRedactRune) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if !isInvisibleRedactRune(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func redactMask(s string) string {
	if s == "" {
		return ""
	}
	s = stripInvisibleRedactRunes(s)
	out, _ := redact.Text(s)
	out = urlUserPassRE.ReplaceAllStringFunc(out, func(match string) string {
		sub := urlUserPassRE.FindStringSubmatchIndex(match)
		if len(sub) < 8 {
			return match
		}
		val := match[sub[4]:sub[5]]
		if isAlreadyRedactedValue(val) {
			return match
		}
		return match[sub[2]:sub[3]] + "[REDACTED]" + match[sub[6]:sub[7]]
	})
	out = scrubRegexSecretValue(ruLoginPassPairRE, out, false)
	out = scrubRegexSecretValue(ruLoginPassBareRE, out, false)
	out = scrubRegexSecretValue(enLoginPassPairRE, out, true)
	out = scrubRegexSecretValue(loginSlashPairRE, out, false)
	out = scrubRegexSecretValue(ruPassAssignRE, out, true)
	out = scrubRegexSecretValue(enCredAssignRE, out, true)
	out = spacedSecretTokRE.ReplaceAllStringFunc(out, func(match string) string {
		sub := spacedSecretTokRE.FindStringSubmatchIndex(match)
		if len(sub) < 6 {
			return match
		}
		prefix := match[sub[2]:sub[3]]
		val := match[sub[4]:sub[5]]
		if isAlreadyRedactedValue(val) || !isOpaqueSecretToken(val) {
			return match
		}
		trail := ""
		trimmed := strings.TrimRight(val, ".,;:!?)")
		if len(trimmed) < len(val) {
			trail = val[len(trimmed):]
		}
		return prefix + "[REDACTED]" + trail
	})
	return out
}

func safeLine(s string) string { return search.SafeLine(redactMask(s)) }

func safePath(s string) string { return search.SafePath(redactMask(s)) }

func safeSessionID(s string) string { return search.SafePath(s) }

func safeText(s string) string { return search.SafeText(redactMask(s)) }

func safeNoteTitle(s string) string { return search.SafeNoteTitle(redactMask(s)) }

func clipRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:maxRunes])) + "…"
}

func formatRFC3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func formatDay(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("2006-01-02")
}
