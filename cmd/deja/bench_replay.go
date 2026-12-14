package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/ospaths"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
)

const (
	replayPersistence = 0.5
	replayEvalDepth   = 10
	replayRankWindow  = 25
)

var (
	benchReplayFlags = []string{"--manifest", "--before", "--after", "--limit", "--json", "--diff", "--help", "-h"}

	replayHitIDRe = regexp.MustCompile(
		`·\s+([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|ses_[A-Za-z0-9_-]{8,}|[0-9a-f]{16}|deja-\d{4}-\d{2}-\d{2}-[A-Za-z0-9_-]+)\s+·`,
	)
	replayBatchHeaderRe = regexp.MustCompile(`^###\s+Q(\d+):\s+"([^"]+)"`)
)

type replayOptions struct {
	manifest string
	before   string
	after    string
	diffPath string
	limit    int
	jsonOut  bool
	showHelp bool
}

type replayCase struct {
	TS      string `json:"ts,omitempty"`
	Date    string `json:"date,omitempty"`
	ConvID  string `json:"conv_id,omitempty"`
	Project string `json:"project,omitempty"`
	Query   string `json:"query"`
	GoldID  string `json:"gold_id"`
}

type replayQueryResult struct {
	TS            string   `json:"ts,omitempty"`
	Date          string   `json:"date,omitempty"`
	ConvID        string   `json:"conv_id,omitempty"`
	Project       string   `json:"project,omitempty"`
	Query         string   `json:"query"`
	GoldID        string   `json:"gold_id"`
	Top3          []string `json:"top3"`
	GoldRank      int      `json:"gold_rank"`
	R1            float64  `json:"r1"`
	R3            float64  `json:"r3"`
	RR            float64  `json:"rr"`
	RBP50         float64  `json:"rbp50"`
	RBP50Residual float64  `json:"rbp50_residual"`
	EarlierR1     bool     `json:"earlier_r1,omitempty"`
	PurgedCount   int      `json:"purged_count"`
	LatencyMS     float64  `json:"latency_ms"`
}

type replayDiffEntry struct {
	Date           string   `json:"date,omitempty"`
	ConvID         string   `json:"conv_id,omitempty"`
	Project        string   `json:"project,omitempty"`
	Query          string   `json:"query"`
	GoldID         string   `json:"gold_id"`
	OldTop3        []string `json:"old_top3"`
	NewTop3        []string `json:"new_top3"`
	OldGoldRank    int      `json:"old_gold_rank"`
	NewGoldRank    int      `json:"new_gold_rank"`
	GoldRankDelta  string   `json:"gold_rank_delta"`
	OldRBP50       float64  `json:"old_rbp50"`
	NewRBP50       float64  `json:"new_rbp50"`
	RBP50Delta     float64  `json:"rbp50_delta"`
	OldLatencyMS   float64  `json:"old_latency_ms"`
	NewLatencyMS   float64  `json:"new_latency_ms"`
	LatencyDeltaMS float64  `json:"latency_delta_ms"`
}

type replayDiffReport struct {
	BaselinePath   string            `json:"baseline_path"`
	Compared       int               `json:"compared"`
	TiesIgnored    int               `json:"ties_ignored"`
	Changed        int               `json:"changed"`
	R1Delta        float64           `json:"r1_delta"`
	R3Delta        float64           `json:"r3_delta"`
	MRRDelta       float64           `json:"mrr_delta"`
	RBP50Delta     float64           `json:"rbp50_delta"`
	EarlierR1Delta float64           `json:"earlier_r1_delta"`
	P50DeltaMS     float64           `json:"p50_delta_ms"`
	P95DeltaMS     float64           `json:"p95_delta_ms"`
	Changes        []replayDiffEntry `json:"changes"`
}

type replayReport struct {
	Source        string              `json:"source"`
	Before        string              `json:"before,omitempty"`
	After         string              `json:"after,omitempty"`
	Queries       int                 `json:"queries"`
	R1            float64             `json:"r1"`
	R3            float64             `json:"r3"`
	MRR           float64             `json:"mrr"`
	RBP50         float64             `json:"rbp50"`
	RBP50Residual float64             `json:"rbp50_residual"`
	RBP50Interval [2]float64          `json:"rbp50_interval"`
	EarlierR1Rate float64             `json:"earlier_r1_rate"`
	P50MS         float64             `json:"p50_ms"`
	P95MS         float64             `json:"p95_ms"`
	Results       []replayQueryResult `json:"results"`
	Diff          *replayDiffReport   `json:"diff,omitempty"`
}

func runBenchReplay(args []string) error {
	opts, err := parseBenchReplayArgs(args)
	if err != nil {
		return err
	}
	if opts.showHelp {
		printBenchReplayHelp(os.Stdout)
		return nil
	}
	var cases []replayCase
	source := "auto-mined"
	if opts.manifest != "" {
		source = opts.manifest
		rawCases, loadErr := loadReplayManifest(opts.manifest)
		if loadErr != nil {
			return loadErr
		}
		cases = filterReplayCases(rawCases, opts.before, opts.after, opts.limit, false)
	} else {
		mined, mineErr := mineReplayCases(replayTranscriptRoots(), opts.before, opts.after, opts.limit)
		if mineErr != nil {
			return mineErr
		}
		cases = mined
	}
	if len(cases) == 0 {
		return errors.New("bench replay: no replay cases matched the input and date filters")
	}

	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	report, err := runReplayEvaluation(index.DefaultDir(), cwd, cases, source, opts)
	if err != nil {
		return err
	}

	if opts.diffPath != "" {
		baseline, loadErr := loadReplayBaseline(opts.diffPath)
		if loadErr != nil {
			return loadErr
		}
		diff := diffReplayReports(baseline, report, opts.diffPath)
		report.Diff = &diff
	}

	if opts.jsonOut {
		return json.NewEncoder(os.Stdout).Encode(report)
	}
	printReplayReport(os.Stdout, report)
	if report.Diff != nil {
		fmt.Fprintln(os.Stdout)
		printReplayDiffReport(os.Stdout, *report.Diff)
	}
	return nil
}

func parseBenchReplayArgs(args []string) (replayOptions, error) {
	var opts replayOptions
	args = splitKnownValueFlags(args, "--manifest", "--before", "--after", "--limit", "--diff")
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--help", "-h":
			opts.showHelp = true
		case "--json":
			opts.jsonOut = true
		case "--manifest":
			if i+1 >= len(args) {
				return replayOptions{}, errors.New("bench replay: --manifest requires a file path")
			}
			opts.manifest = args[i+1]
			i++
		case "--diff":
			if i+1 >= len(args) {
				return replayOptions{}, errors.New("bench replay: --diff requires a baseline JSON path")
			}
			opts.diffPath = args[i+1]
			i++
		case "--before":
			if i+1 >= len(args) {
				return replayOptions{}, errors.New("bench replay: --before requires YYYY-MM-DD")
			}
			if !validReplayDate(args[i+1]) {
				return replayOptions{}, fmt.Errorf("bench replay: --before must be YYYY-MM-DD, got %q", args[i+1])
			}
			opts.before = args[i+1]
			i++
		case "--after":
			if i+1 >= len(args) {
				return replayOptions{}, errors.New("bench replay: --after requires YYYY-MM-DD")
			}
			if !validReplayDate(args[i+1]) {
				return replayOptions{}, fmt.Errorf("bench replay: --after must be YYYY-MM-DD, got %q", args[i+1])
			}
			opts.after = args[i+1]
			i++
		case "--limit":
			if i+1 >= len(args) {
				return replayOptions{}, errors.New("bench replay: --limit requires a positive number")
			}
			n, parseErr := strconv.Atoi(args[i+1])
			if parseErr != nil || n <= 0 {
				return replayOptions{}, fmt.Errorf("bench replay: --limit needs a positive integer, got %q", args[i+1])
			}
			opts.limit = n
			i++
		default:
			if strings.HasPrefix(args[i], "-") {
				return replayOptions{}, unknownFlag("bench replay", args[i], benchReplayFlags)
			}
			return replayOptions{}, errors.New("bench replay: usage: deja bench replay [--manifest path.json] [--after YYYY-MM-DD] [--before YYYY-MM-DD] [--limit N] [--diff baseline.json] [--json]")
		}
	}
	if opts.after != "" && opts.before != "" && opts.after > opts.before {
		return replayOptions{}, fmt.Errorf("bench replay: --after (%s) cannot be later than --before (%s)", opts.after, opts.before)
	}
	return opts, nil
}

func printBenchReplayHelp(w io.Writer) {
	fmt.Fprintln(w, "deja bench replay — purged walk-forward real-trace recall benchmark")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  deja bench replay [--manifest <path.json>] [--after YYYY-MM-DD] [--before YYYY-MM-DD] [--limit N] [--diff <baseline.json>] [--json]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Flags:")
	fmt.Fprintln(w, "  --manifest <path>     JSON manifest of replay cases (auto-mines local Antigravity transcripts when omitted)")
	fmt.Fprintln(w, "  --after YYYY-MM-DD    Include only queries on or after this date")
	fmt.Fprintln(w, "  --before YYYY-MM-DD   Include only queries on or before this date")
	fmt.Fprintln(w, "  --limit N             Evaluate at most N queries")
	fmt.Fprintln(w, "  --diff <baseline>     Compare against a saved replay JSON report and print only top-3 changes")
	fmt.Fprintln(w, "  --json                Emit full JSON report (including per-query top-3 IDs)")
}

func validReplayDate(s string) bool {
	if len(s) != 10 {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func normalizeReplayDate(ts, date string) string {
	date = strings.TrimSpace(date)
	if validReplayDate(date) {
		return date
	}
	ts = strings.TrimSpace(ts)
	if len(ts) >= 10 && validReplayDate(ts[:10]) {
		return ts[:10]
	}
	if parsed, err := time.Parse(time.RFC3339, ts); err == nil {
		return parsed.UTC().Format("2006-01-02")
	}
	return ""
}

func loadReplayManifest(path string) ([]replayCase, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("bench replay: read manifest %s: %w", path, err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, fmt.Errorf("bench replay: manifest %s is empty", path)
	}
	var cases []replayCase
	if strings.HasPrefix(trimmed, "[") {
		if unmarshalErr := json.Unmarshal(raw, &cases); unmarshalErr != nil {
			return nil, fmt.Errorf("bench replay: parse manifest %s: %w", path, unmarshalErr)
		}
	} else {
		var wrapper struct {
			GoldPairs []replayCase `json:"gold_pairs"`
			Cases     []replayCase `json:"cases"`
			Queries   []replayCase `json:"queries"`
		}
		if unmarshalErr := json.Unmarshal(raw, &wrapper); unmarshalErr != nil {
			return nil, fmt.Errorf("bench replay: parse manifest %s: %w", path, unmarshalErr)
		}
		switch {
		case len(wrapper.GoldPairs) > 0:
			cases = wrapper.GoldPairs
		case len(wrapper.Cases) > 0:
			cases = wrapper.Cases
		case len(wrapper.Queries) > 0:
			cases = wrapper.Queries
		}
	}
	out := make([]replayCase, 0, len(cases))
	for _, c := range cases {
		c.Query = strings.TrimSpace(c.Query)
		c.GoldID = strings.TrimSpace(c.GoldID)
		c.ConvID = strings.TrimSpace(c.ConvID)
		c.Project = strings.TrimSpace(c.Project)
		c.Date = normalizeReplayDate(c.TS, c.Date)
		if c.Query == "" || c.GoldID == "" {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func filterReplayCases(cases []replayCase, before, after string, limit int, sortWalkForward bool) []replayCase {
	filtered := make([]replayCase, 0, len(cases))
	for _, c := range cases {
		c.Date = normalizeReplayDate(c.TS, c.Date)
		if after != "" && (c.Date == "" || c.Date < after) {
			continue
		}
		if before != "" && (c.Date == "" || c.Date > before) {
			continue
		}
		filtered = append(filtered, c)
	}
	if sortWalkForward {
		slices.SortFunc(filtered, func(a, b replayCase) int {
			if d := cmp.Compare(replaySortKey(a), replaySortKey(b)); d != 0 {
				return d
			}
			if d := cmp.Compare(a.ConvID, b.ConvID); d != 0 {
				return d
			}
			if d := cmp.Compare(a.Query, b.Query); d != 0 {
				return d
			}
			return cmp.Compare(a.GoldID, b.GoldID)
		})
		if limit > 0 && len(filtered) > limit {
			filtered = filtered[len(filtered)-limit:]
		}
		return filtered
	}
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[:limit]
	}
	return filtered
}

func replaySortKey(c replayCase) string {
	if c.TS != "" {
		return c.TS
	}
	return c.Date
}

func replayTranscriptRoots() []string {
	var roots []string
	seen := make(map[string]bool, 2)
	add := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if seen[clean] {
			return
		}
		seen[clean] = true
		roots = append(roots, clean)
	}
	if stateHome := ospaths.StateHome(); stateHome != "" {
		add(filepath.Join(stateHome, "agy-acp", "gemini_home", "antigravity-cli", "brain"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".gemini", "antigravity", "brain"))
	}
	return roots
}

func mineReplayCases(roots []string, before, after string, limit int) ([]replayCase, error) {
	pol := policy.Load()
	var paths []string
	for _, root := range roots {
		pattern := filepath.Join(root, "*", ".system_generated", "logs", "transcript.jsonl")
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, p := range matches {
			if pol.Ignored(p, "") {
				continue
			}
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	var all []replayCase
	seen := make(map[string]bool)
	for _, p := range paths {
		mined, err := mineTranscriptReplayCases(p)
		if err != nil {
			continue
		}
		for _, c := range mined {
			key := c.ConvID + "\x00" + c.Query + "\x00" + c.GoldID
			if seen[key] {
				continue
			}
			seen[key] = true
			all = append(all, c)
		}
	}
	return filterReplayCases(all, before, after, limit, true), nil
}

type minedRecallCall struct {
	ts      string
	project string
	queries []string
}

type minedShownHit struct {
	fullID  string
	ts      string
	project string
	query   string
}

type transcriptToolCall struct {
	Name      string         `json:"name"`
	Args      map[string]any `json:"args"`
	Arguments map[string]any `json:"arguments"`
}

type transcriptLine struct {
	CreatedAt string               `json:"created_at"`
	Content   string               `json:"content"`
	ToolCalls []transcriptToolCall `json:"tool_calls"`
}

func mineTranscriptReplayCases(path string) ([]replayCase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	convID := convIDFromTranscriptPath(path)
	reader := bufio.NewReaderSize(f, 64*1024)
	var recalls []minedRecallCall
	shown := make(map[string]minedShownHit)
	var out []replayCase

	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 && strings.Contains(string(line), "deja") {
			var entry transcriptLine
			if json.Unmarshal(line, &entry) == nil {
				if strings.Contains(entry.Content, "<deja-recall>") && len(recalls) > 0 {
					recordShownRecallIDs(entry.Content, recalls[len(recalls)-1], shown)
				}
				out = append(out, mineTranscriptToolCalls(entry, convID, &recalls, shown)...)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return out, readErr
		}
	}
	return out, nil
}

func convIDFromTranscriptPath(path string) string {
	logsDir := filepath.Dir(path)
	sysGenDir := filepath.Dir(logsDir)
	if filepath.Base(logsDir) == "logs" && filepath.Base(sysGenDir) == ".system_generated" {
		return filepath.Base(filepath.Dir(sysGenDir))
	}
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

func recordShownRecallIDs(content string, rec minedRecallCall, shown map[string]minedShownHit) {
	if len(rec.queries) == 0 {
		return
	}
	activeQuery := rec.queries[0]
	for line := range strings.SplitSeq(content, "\n") {
		if m := replayBatchHeaderRe.FindStringSubmatch(strings.TrimSpace(line)); len(m) == 3 {
			if idx, err := strconv.Atoi(m[1]); err == nil && idx >= 1 && idx <= len(rec.queries) {
				activeQuery = rec.queries[idx-1]
			} else if strings.TrimSpace(m[2]) != "" {
				activeQuery = strings.TrimSpace(m[2])
			}
			continue
		}
		for _, m := range replayHitIDRe.FindAllStringSubmatch(line, -1) {
			if len(m) < 2 {
				continue
			}
			sid := strings.TrimSpace(m[1])
			if sid == "" {
				continue
			}
			hit := minedShownHit{
				fullID:  sid,
				ts:      rec.ts,
				project: rec.project,
				query:   activeQuery,
			}
			shown[sid] = hit
			if len(sid) >= 8 {
				shown[sid[:8]] = hit
			}
		}
	}
}

func mineTranscriptToolCalls(entry transcriptLine, convID string, recalls *[]minedRecallCall, shown map[string]minedShownHit) []replayCase {
	var cases []replayCase
	for _, tc := range entry.ToolCalls {
		if tc.Name != "mcp_deja_deja" && tc.Name != "deja" {
			continue
		}
		rawArgs := tc.Args
		if len(rawArgs) == 0 {
			rawArgs = tc.Arguments
		}
		if len(rawArgs) == 0 {
			continue
		}
		mode := transcriptStringArg(rawArgs["mode"])
		switch mode {
		case "recall":
			qs := extractRecallQueries(rawArgs)
			if len(qs) > 0 {
				*recalls = append(*recalls, minedRecallCall{
					ts:      entry.CreatedAt,
					project: transcriptStringArg(rawArgs["project"]),
					queries: qs,
				})
			}
		case "context", "inspect":
			target := normalizeTargetSessionID(transcriptStringArg(rawArgs["q"]))
			if len(target) < 6 {
				continue
			}
			hit, ok := lookupShownHit(shown, target)
			if !ok {
				continue
			}
			if convID != "" && (hit.fullID == convID || strings.HasPrefix(convID, hit.fullID)) {
				continue
			}
			cases = append(cases, replayCase{
				TS:      hit.ts,
				Date:    normalizeReplayDate(hit.ts, ""),
				ConvID:  convID,
				Project: hit.project,
				Query:   hit.query,
				GoldID:  hit.fullID,
			})
		}
	}
	return cases
}

func lookupShownHit(shown map[string]minedShownHit, target string) (minedShownHit, bool) {
	if hit, ok := shown[target]; ok {
		return hit, true
	}
	if len(target) >= 8 {
		if hit, ok := shown[target[:8]]; ok && strings.HasPrefix(hit.fullID, target) {
			return hit, true
		}
	}
	for id, hit := range shown {
		if len(id) > 8 && strings.HasPrefix(id, target) {
			return hit, true
		}
	}
	return minedShownHit{}, false
}

func extractRecallQueries(rawArgs map[string]any) []string {
	var qs []string
	if q := strings.TrimSpace(transcriptStringArg(rawArgs["q"])); q != "" {
		qs = append(qs, q)
	}
	if rawQS, ok := rawArgs["qs"]; ok {
		qs = append(qs, transcriptStringSliceArg(rawQS)...)
	}
	return qs
}

func transcriptStringArg(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unquoted string
		if json.Unmarshal([]byte(s), &unquoted) == nil {
			return strings.TrimSpace(unquoted)
		}
	}
	return s
}

func transcriptStringSliceArg(v any) []string {
	switch tv := v.(type) {
	case []any:
		out := make([]string, 0, len(tv))
		for _, item := range tv {
			if s := transcriptStringArg(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		trimmed := strings.TrimSpace(tv)
		var arr []string
		if json.Unmarshal([]byte(trimmed), &arr) == nil {
			out := make([]string, 0, len(arr))
			for _, item := range arr {
				if s := strings.TrimSpace(item); s != "" {
					out = append(out, s)
				}
			}
			return out
		}
	}
	return nil
}

func normalizeTargetSessionID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if fields := strings.Fields(s); len(fields) > 0 {
		s = fields[0]
	}
	s = strings.TrimPrefix(s, "deja://session/")
	if _, after, ok := strings.Cut(s, ":"); ok && after != "" {
		s = after
	}
	return strings.TrimSpace(s)
}

func runReplayEvaluation(dir, cwd string, cases []replayCase, source string, opts replayOptions) (replayReport, error) {
	clientName := cliClientName()
	results := make([]replayQueryResult, 0, len(cases))
	latencies := make([]float64, 0, len(cases))

	var sumR1, sumR3, sumMRR, sumRBP, sumRes float64
	var earlierR1Count int

	for _, c := range cases {
		proj := strings.TrimSpace(c.Project)
		if proj == "" {
			proj = "*"
		}
		started := time.Now()
		ranked, err := rankRecallInWithActivationFor(dir, cwd, c.Query, "", proj, clientName, policy.ActivationMCP, replayRankWindow)
		if err != nil {
			return replayReport{}, fmt.Errorf("bench replay: query %q: %w", c.Query, err)
		}
		hits := ranked.hits
		attachLifecycles(dir, hits)
		demoteRejected(hits)
		latencyMS := roundMS(time.Since(started))

		qr := scoreReplayHits(hits, c, replayPersistence, replayEvalDepth)
		qr.LatencyMS = latencyMS
		results = append(results, qr)
		latencies = append(latencies, latencyMS)

		sumR1 += qr.R1
		sumR3 += qr.R3
		sumMRR += qr.RR
		sumRBP += qr.RBP50
		sumRes += qr.RBP50Residual
		if qr.EarlierR1 {
			earlierR1Count++
		}
	}

	slices.Sort(latencies)
	n := float64(len(results))
	rbp := roundMetric4(sumRBP / n)
	res := roundMetric4(sumRes / n)
	upper := roundMetric4(min(1.0, (sumRBP+sumRes)/n))

	return replayReport{
		Source:        source,
		Before:        opts.before,
		After:         opts.after,
		Queries:       len(results),
		R1:            roundMetric4(sumR1 / n),
		R3:            roundMetric4(sumR3 / n),
		MRR:           roundMetric4(sumMRR / n),
		RBP50:         rbp,
		RBP50Residual: res,
		RBP50Interval: [2]float64{rbp, upper},
		EarlierR1Rate: roundMetric4(float64(earlierR1Count) / n),
		P50MS:         percentileMS(latencies, 0.50),
		P95MS:         percentileMS(latencies, 0.95),
		Results:       results,
	}, nil
}

// purgeReplayHits applies López de Prado strict temporal & self purging:
// excludes the querying conversation itself and any candidate updated strictly
// after queryDate (YYYY-MM-DD, UTC).
func purgeReplayHits(hits []search.Hit, convID, queryDate string) ([]search.Hit, int) {
	kept := make([]search.Hit, 0, len(hits))
	purged := 0
	for _, h := range hits {
		if convID != "" && h.Session.ID == convID {
			purged++
			continue
		}
		if queryDate != "" && !h.Session.Updated.IsZero() && h.Session.Updated.UTC().Format("2006-01-02") > queryDate {
			purged++
			continue
		}
		kept = append(kept, h)
	}
	return kept, purged
}

// scoreReplayHits computes purged Recall@1, Recall@3, RR, and Moffat & Zobel
// (2008) Rank-Biased Precision (p=0.5) plus residual uncertainty over top-K.
func scoreReplayHits(hits []search.Hit, c replayCase, p float64, depth int) replayQueryResult {
	queryDate := normalizeReplayDate(c.TS, c.Date)
	purged, purgedCount := purgeReplayHits(hits, c.ConvID, queryDate)

	topN := min(3, len(purged))
	top3 := make([]string, topN)
	for i := range topN {
		top3[i] = purged[i].Session.ID
	}

	var r1, r3, rr, rbpBase, rbpRes float64
	goldRank := 0
	if len(purged) >= 1 && purged[0].Session.ID == c.GoldID {
		r1 = 1.0
	}
	for _, id := range top3 {
		if id == c.GoldID {
			r3 = 1.0
			break
		}
	}

	evalCount := min(depth, len(purged))
	for i := range evalCount {
		w := (1.0 - p) * math.Pow(p, float64(i))
		if purged[i].Session.ID == c.GoldID {
			if goldRank == 0 {
				goldRank = i + 1
				rr = 1.0 / float64(goldRank)
			}
			rbpBase += w
		} else {
			rbpRes += w
		}
	}
	rbpRes += math.Pow(p, float64(evalCount))

	earlierR1 := len(purged) >= 1 && purged[0].Superseded != ""

	return replayQueryResult{
		TS:            c.TS,
		Date:          queryDate,
		ConvID:        c.ConvID,
		Project:       c.Project,
		Query:         c.Query,
		GoldID:        c.GoldID,
		Top3:          top3,
		GoldRank:      goldRank,
		R1:            r1,
		R3:            r3,
		RR:            rr,
		RBP50:         rbpBase,
		RBP50Residual: rbpRes,
		EarlierR1:     earlierR1,
		PurgedCount:   purgedCount,
	}
}

func roundMetric4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func loadReplayBaseline(path string) (replayReport, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return replayReport{}, fmt.Errorf("bench replay: read baseline %s: %w", path, err)
	}
	var report replayReport
	if err = json.Unmarshal(raw, &report); err != nil {
		return replayReport{}, fmt.Errorf("bench replay: parse baseline %s: %w", path, err)
	}
	return report, nil
}

func replayResultKey(r replayQueryResult) string {
	return r.ConvID + "\x00" + r.Date + "\x00" + r.Project + "\x00" + r.Query + "\x00" + r.GoldID
}

func replayFallbackKey(r replayQueryResult) string {
	return r.Query + "\x00" + r.GoldID
}

// diffReplayReports implements McKeeman differential top-3 comparison:
// automatically collapses ties where old and new top-3 IDs match and emits
// only changed queries with rank, RBP@0.50, and latency deltas.
func diffReplayReports(baseline, current replayReport, baselinePath string) replayDiffReport {
	exactIndex := make(map[string][]replayQueryResult, len(baseline.Results))
	fallbackIndex := make(map[string][]replayQueryResult, len(baseline.Results))
	for _, r := range baseline.Results {
		ek := replayResultKey(r)
		exactIndex[ek] = append(exactIndex[ek], r)
		fk := replayFallbackKey(r)
		fallbackIndex[fk] = append(fallbackIndex[fk], r)
	}

	diff := replayDiffReport{
		BaselinePath:   baselinePath,
		R1Delta:        roundMetric4(current.R1 - baseline.R1),
		R3Delta:        roundMetric4(current.R3 - baseline.R3),
		MRRDelta:       roundMetric4(current.MRR - baseline.MRR),
		RBP50Delta:     roundMetric4(current.RBP50 - baseline.RBP50),
		EarlierR1Delta: roundMetric4(current.EarlierR1Rate - baseline.EarlierR1Rate),
		P50DeltaMS:     math.Round((current.P50MS-baseline.P50MS)*100) / 100,
		P95DeltaMS:     math.Round((current.P95MS-baseline.P95MS)*100) / 100,
		Changes:        []replayDiffEntry{},
	}

	popMatch := func(cur replayQueryResult) (replayQueryResult, bool) {
		ek := replayResultKey(cur)
		if list := exactIndex[ek]; len(list) > 0 {
			exactIndex[ek] = list[1:]
			return list[0], true
		}
		fk := replayFallbackKey(cur)
		if list := fallbackIndex[fk]; len(list) > 0 {
			fallbackIndex[fk] = list[1:]
			return list[0], true
		}
		return replayQueryResult{}, false
	}

	for _, cur := range current.Results {
		old, ok := popMatch(cur)
		if !ok {
			continue
		}
		diff.Compared++
		if slices.Equal(old.Top3, cur.Top3) {
			diff.TiesIgnored++
			continue
		}
		diff.Changed++
		oldTop3 := old.Top3
		if oldTop3 == nil {
			oldTop3 = []string{}
		}
		newTop3 := cur.Top3
		if newTop3 == nil {
			newTop3 = []string{}
		}
		diff.Changes = append(diff.Changes, replayDiffEntry{
			Date:           cur.Date,
			ConvID:         cur.ConvID,
			Project:        cur.Project,
			Query:          cur.Query,
			GoldID:         cur.GoldID,
			OldTop3:        oldTop3,
			NewTop3:        newTop3,
			OldGoldRank:    old.GoldRank,
			NewGoldRank:    cur.GoldRank,
			GoldRankDelta:  formatGoldRankDelta(old.GoldRank, cur.GoldRank),
			OldRBP50:       roundMetric4(old.RBP50),
			NewRBP50:       roundMetric4(cur.RBP50),
			RBP50Delta:     roundMetric4(cur.RBP50 - old.RBP50),
			OldLatencyMS:   old.LatencyMS,
			NewLatencyMS:   cur.LatencyMS,
			LatencyDeltaMS: math.Round((cur.LatencyMS-old.LatencyMS)*100) / 100,
		})
	}
	return diff
}

func formatGoldRankDelta(oldRank, newRank int) string {
	switch {
	case oldRank == newRank && oldRank == 0:
		return "same (miss)"
	case oldRank == newRank:
		return fmt.Sprintf("same (#%d)", oldRank)
	case oldRank == 0:
		return fmt.Sprintf("miss -> #%d", newRank)
	case newRank == 0:
		return fmt.Sprintf("#%d -> miss", oldRank)
	default:
		return fmt.Sprintf("#%d -> #%d", oldRank, newRank)
	}
}

func printReplayReport(w io.Writer, r replayReport) {
	fmt.Fprintf(w, "deja bench replay (purged walk-forward)\n")
	fmt.Fprintf(w, "  source: %s  queries: %d", r.Source, r.Queries)
	if r.After != "" {
		fmt.Fprintf(w, "  after: %s", r.After)
	}
	if r.Before != "" {
		fmt.Fprintf(w, "  before: %s", r.Before)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  R@1: %.4f  R@3: %.4f  MRR: %.4f  earlier@1: %.4f\n",
		r.R1, r.R3, r.MRR, r.EarlierR1Rate)
	fmt.Fprintf(w, "  RBP@0.50: %.4f  residual: %.4f  interval: [%.4f, %.4f]\n",
		r.RBP50, r.RBP50Residual, r.RBP50Interval[0], r.RBP50Interval[1])
	fmt.Fprintf(w, "  latency: p50 %.2f ms  p95 %.2f ms\n", r.P50MS, r.P95MS)
}

func printReplayDiffReport(w io.Writer, d replayDiffReport) {
	fmt.Fprintf(w, "differential top-3 vs %s\n", d.BaselinePath)
	fmt.Fprintf(w, "  compared: %d  changed: %d  ties ignored: %d\n", d.Compared, d.Changed, d.TiesIgnored)
	fmt.Fprintf(w, "  delta: R@1 %+.4f  R@3 %+.4f  MRR %+.4f  RBP@0.50 %+.4f  earlier@1 %+.4f  p50 %+.2f ms  p95 %+.2f ms\n",
		d.R1Delta, d.R3Delta, d.MRRDelta, d.RBP50Delta, d.EarlierR1Delta, d.P50DeltaMS, d.P95DeltaMS)
	if len(d.Changes) == 0 {
		fmt.Fprintf(w, "  no top-3 changes (all %d compared queries tied)\n", d.Compared)
		return
	}
	for i, ch := range d.Changes {
		fmt.Fprintf(w, "\n  [%d] %q (gold: %s", i+1, ch.Query, ch.GoldID)
		if ch.Project != "" {
			fmt.Fprintf(w, ", project: %s", ch.Project)
		}
		if ch.Date != "" {
			fmt.Fprintf(w, ", date: %s", ch.Date)
		}
		fmt.Fprintln(w, ")")
		fmt.Fprintf(w, "      old top-3: [%s]\n", strings.Join(ch.OldTop3, ", "))
		fmt.Fprintf(w, "      new top-3: [%s]\n", strings.Join(ch.NewTop3, ", "))
		fmt.Fprintf(w, "      gold_rank: %s  rbp50: %+.4f (%.4f -> %.4f)  latency: %+.2f ms (%.2f -> %.2f ms)\n",
			ch.GoldRankDelta, ch.RBP50Delta, ch.OldRBP50, ch.NewRBP50, ch.LatencyDeltaMS, ch.OldLatencyMS, ch.NewLatencyMS)
	}
}
