package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

func TestTwoStepVerbatimContextZoomMCPAndCLI(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	mdTable := "| Metric | Before | After |\n| --- | --- | --- |\n| p50 | 420ms | 18ms |\n| p99 | 1900ms | 64ms |"
	lines := []string{
		`{"type":"user","sessionId":"zoom-sess-01","cwd":"/work/alpha","timestamp":"2026-10-12T10:00:00Z","message":{"role":"user","content":"Benchmark helioscache latency table before and after rewrite"}}`,
		`{"type":"assistant","sessionId":"zoom-sess-01","cwd":"/work/alpha","timestamp":"2026-10-12T10:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Bash","input":{"command":"go test -bench=BenchmarkHeliosCache ./pkg/cache"}}]}}`,
		`{"type":"user","sessionId":"zoom-sess-01","cwd":"/work/alpha","timestamp":"2026-10-12T10:01:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":false,"content":"BenchmarkHeliosCache-8   100000   18240 ns/op   0 allocs/op"}]}}`,
		fmt.Sprintf(`{"type":"assistant","sessionId":"zoom-sess-01","cwd":"/work/alpha","timestamp":"2026-10-12T10:02:00Z","message":{"role":"assistant","content":%q}}`, "Measured helioscache results:\n"+mdTable),
		`{"type":"user","sessionId":"zoom-sess-01","cwd":"/work/alpha","timestamp":"2026-10-12T10:03:00Z","message":{"role":"user","content":"Lock in the helioscache rewrite and tag v0.4"}}`,
	}
	writeClaudeFixture(t, filepath.Join(proj, "zoom-sess-01.jsonl"), "zoom-sess-01", lines)
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// Stub spawned subagents (one allowed in work/alpha, one in work/beta).
	prevChildren := ChildrenOfSession
	t.Cleanup(func() { ChildrenOfSession = prevChildren })
	ChildrenOfSession = func(_ string, parentID string) ([]model.Session, error) {
		if parentID != "zoom-sess-01" {
			return nil, nil
		}
		return []model.Session{
			{ID: "child-alpha-01", Harness: "claude", Project: "work/alpha", Agent: "verifier"},
			{ID: "child-beta-02", Harness: "claude", Project: "work/beta", Agent: "secret-agent"},
		}, nil
	}

	// Step 1: Map mode (without offset) on MCP includes compressed digest + Turns hint + subagent lineage.
	mapOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"context","q":"zoom-sess-01"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mapOut, "Spawned subagents (2):") || !strings.Contains(mapOut, "verifier") {
		t.Errorf("map mode missing spawned subagent lineage hint:\n%s", mapOut)
	}
	if !strings.Contains(mapOut, "Turns:") || !strings.Contains(mapOut, "offset=K") {
		t.Errorf("map mode missing turn-coordinate zoom hint:\n%s", mapOut)
	}

	// Step 2: Verbatim mode (with offset) on MCP returns unclipped Markdown table & tool output <= 8 KB.
	mcpVerbatim, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"context","q":"zoom-sess-01","offset":1,"limit":4}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(mcpVerbatim) > verbatimContextBudget {
		t.Fatalf("MCP verbatim len = %d > %d", len(mcpVerbatim), verbatimContextBudget)
	}
	if !strings.Contains(mcpVerbatim, mdTable) {
		t.Errorf("MCP verbatim mode clipped or altered Markdown table:\n%s", mcpVerbatim)
	}
	if !strings.Contains(mcpVerbatim, "BenchmarkHeliosCache-8   100000   18240 ns/op   0 allocs/op") {
		t.Errorf("MCP verbatim mode clipped tool output:\n%s", mcpVerbatim)
	}
	if !strings.Contains(mcpVerbatim, "--- [T1]") {
		t.Errorf("MCP verbatim mode missing [T1] turn coordinate:\n%s", mcpVerbatim)
	}

	// Step 2 on CLI (`deja ctx --offset --limit --filter`) matches verbatim output.
	var cliOut, cliErr bytes.Buffer
	if err := runCtxIO(dir, "", []string{"zoom-sess-01", "--offset", "1", "--limit", "4"}, &cliOut, &cliErr); err != nil {
		t.Fatal(err)
	}
	if len(cliOut.String()) > verbatimContextBudget {
		t.Fatalf("CLI verbatim len = %d > %d", cliOut.Len(), verbatimContextBudget)
	}
	if !strings.Contains(cliOut.String(), mdTable) {
		t.Errorf("CLI verbatim mode clipped Markdown table:\n%s", cliOut.String())
	}

	// Filter by role ("command") and by text ("p99") preserve exact original turn coordinates.
	mcpFiltered, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"context","q":"zoom-sess-01","offset":0,"filter":"p99"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mcpFiltered, "| p99 | 1900ms | 64ms |") || strings.Contains(mcpFiltered, "--- [T0]") {
		t.Errorf("MCP filter=\"p99\" did not isolate the table turn:\n%s", mcpFiltered)
	}
	var cliFiltered, cliFilteredErr bytes.Buffer
	if err := runCtxIO(dir, "", []string{"zoom-sess-01", "--offset", "0", "--filter", "command"}, &cliFiltered, &cliFilteredErr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cliFiltered.String(), "go test -bench=BenchmarkHeliosCache") || strings.Contains(cliFiltered.String(), "| p99 |") {
		t.Errorf("CLI --filter command did not isolate command turn:\n%s", cliFiltered.String())
	}
}

func TestVerbatimContextNeverSlicesMarkdownTablesMidRow(t *testing.T) {
	// Case A: Multi-turn session exceeding 8 KB stops cleanly between turns.
	var multi model.Session
	multi.Harness = "claude"
	multi.Project = "work/alpha"
	multi.ID = "multi-table-01"
	for i := range 6 {
		var tbl strings.Builder
		fmt.Fprintf(&tbl, "Turn %d report:\n| row | key | value |\n| --- | --- | --- |\n", i)
		for r := range 45 {
			fmt.Fprintf(&tbl, "| %02d | metric_%d_%02d | val_%04d_ok |\n", r, i, r, i*100+r)
		}
		multi.Messages = append(multi.Messages, model.Message{Role: "assistant", Text: tbl.String()})
	}
	outA := renderVerbatimContextWindow("", multi, 0, 10, "", verbatimContextBudget, "")
	if len(outA) > verbatimContextBudget {
		t.Fatalf("multi-turn window len = %d > %d", len(outA), verbatimContextBudget)
	}
	if !strings.Contains(outA, "--- next: offset=") {
		t.Errorf("expected next offset footer when multi-turn window fills 8 KB:\n%s", outA[max(0, len(outA)-240):])
	}
	for line := range strings.SplitSeq(outA, "\n") {
		if strings.HasPrefix(line, "| ") && !strings.HasSuffix(line, " |") {
			t.Errorf("Markdown table row sliced mid-row in multi-turn window: %q", line)
		}
	}

	// Case B: Single giant 14 KB turn with Markdown table trims strictly on a line boundary.
	var bigTbl strings.Builder
	bigTbl.WriteString("| row | key | value |\n| --- | --- | --- |\n")
	for r := range 350 {
		fmt.Fprintf(&bigTbl, "| %03d | giant_metric_%03d | ok_value_%05d |\n", r, r, r)
	}
	single := model.Session{
		Harness:  "claude",
		Project:  "work/alpha",
		ID:       "giant-table-01",
		Messages: []model.Message{{Role: "tool-output", Text: bigTbl.String()}},
	}
	outB := renderVerbatimContextWindow("", single, 0, 1, "", verbatimContextBudget, "")
	if len(outB) > verbatimContextBudget {
		t.Fatalf("single giant turn len = %d > %d", len(outB), verbatimContextBudget)
	}
	if !strings.Contains(outB, "trimmed at line boundary") {
		t.Errorf("expected line-boundary trim notice on >8 KB single turn:\n%s", outB[max(0, len(outB)-240):])
	}
	for line := range strings.SplitSeq(outB, "\n") {
		if strings.HasPrefix(line, "| ") && !strings.HasSuffix(line, " |") {
			t.Errorf("Markdown table row sliced mid-row in giant turn: %q", line)
		}
	}
}

func TestVerbatimContextEnforcesClientProjectScope6071(t *testing.T) {
	hermeticEnv(t)
	alpha := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-alpha")
	beta := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-beta")
	if err := os.MkdirAll(alpha, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(beta, 0o755); err != nil {
		t.Fatal(err)
	}
	writeClaudeFixture(t, filepath.Join(alpha, "alpha-ctx-01.jsonl"), "alpha-ctx-01", []string{
		`{"type":"user","sessionId":"alpha-ctx-01","cwd":"/work/alpha","timestamp":"2026-10-12T10:00:00Z","message":{"role":"user","content":"alpha secret token check"}}`,
	})
	writeClaudeFixture(t, filepath.Join(beta, "beta-ctx-01.jsonl"), "beta-ctx-01", []string{
		`{"type":"user","sessionId":"beta-ctx-01","cwd":"/work/beta","timestamp":"2026-10-12T10:00:00Z","message":{"role":"user","content":"TOP_SECRET_BETA_PAYLOAD"}}`,
	})
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// Stub children to verify restricted client does not see beta child in alpha's lineage hint.
	prevChildren := ChildrenOfSession
	t.Cleanup(func() { ChildrenOfSession = prevChildren })
	ChildrenOfSession = func(_ string, parentID string) ([]model.Session, error) {
		if parentID != "alpha-ctx-01" {
			return nil, nil
		}
		return []model.Session{
			{ID: "child-alpha-99", Harness: "claude", Project: "work/alpha"},
			{ID: "child-beta-99", Harness: "claude", Project: "work/beta"},
		}, nil
	}

	polFile := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(polFile, []byte(`{"clients":{"restricted":{"access":"read","projects":["work/alpha"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polFile)
	t.Setenv("DEJA_CLIENT", "restricted")

	// MCP verbatim zoom on beta-ctx-01 by bare ID MUST be denied!
	out, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"context","q":"beta-ctx-01","offset":0}`))
	if err == nil {
		t.Fatalf("expected #6071 denial for MCP context(offset) on forbidden project session, got: %s", out)
	}
	if strings.Contains(out, "TOP_SECRET_BETA_PAYLOAD") {
		t.Fatalf("forbidden session leaked in MCP verbatim output")
	}

	// CLI verbatim zoom on beta-ctx-01 by bare ID MUST be denied!
	var cliOut, cliErr bytes.Buffer
	if err := runCtxIO(dir, "", []string{"beta-ctx-01", "--offset", "0"}, &cliOut, &cliErr); err == nil {
		t.Fatalf("expected #6071 denial for CLI ctx --offset on forbidden project session, got: %s", cliOut.String())
	}
	if strings.Contains(cliOut.String(), "TOP_SECRET_BETA_PAYLOAD") {
		t.Fatalf("forbidden session leaked in CLI verbatim output")
	}

	// Allowed alpha-ctx-01 succeeds AND hides beta child from lineage hint!
	alphaOut, err := callMCPTool(dir, "deja", json.RawMessage(`{"mode":"context","q":"alpha-ctx-01","offset":0}`))
	if err != nil {
		t.Fatalf("allowed alpha-ctx-01 failed: %v", err)
	}
	if !strings.Contains(alphaOut, "alpha secret token check") {
		t.Errorf("missing expected alpha turn content:\n%s", alphaOut)
	}
	if !strings.Contains(alphaOut, "child-al") || strings.Contains(alphaOut, "child-be") {
		t.Errorf("lineage hint failed #6071 child filtering:\n%s", alphaOut)
	}

	// CLI --raw on forbidden project MUST also be denied with 0 stdout bytes!
	var rawDenyOut, rawDenyErr bytes.Buffer
	if err := runCtxIO(dir, "", []string{"beta-ctx-01", "--offset", "0", "--raw"}, &rawDenyOut, &rawDenyErr); err == nil {
		t.Fatalf("expected #6071 denial for CLI ctx --raw on forbidden project, got: %s", rawDenyOut.String())
	}
	if rawDenyOut.Len() != 0 {
		t.Fatalf("forbidden --raw wrote bytes to stdout: %q", rawDenyOut.String())
	}
}

func TestCtxRawEmitsUnclippedHeaderlessPipeOutput(t *testing.T) {
	hermeticEnv(t)
	proj := filepath.Join(os.Getenv("DEJA_CLAUDE_ROOT"), "-work-raw")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	var bigReport strings.Builder
	bigReport.WriteString("# Full Review Report\n\n")
	for i := range 220 {
		fmt.Fprintf(&bigReport, "- Item %03d: verbatim line preserved without 8 KB clipping.\n", i)
	}
	bigReport.WriteString("END_MARKER_VERBATIM_100PCT")
	reportText := bigReport.String()
	if len(reportText) <= verbatimContextBudget {
		t.Fatalf("test fixture must exceed 8 KB verbatimContextBudget, got %d", len(reportText))
	}
	lines := []string{
		`{"type":"user","sessionId":"raw-pipe-01","cwd":"/work/raw","timestamp":"2026-10-12T10:00:00Z","message":{"role":"user","content":"Generate full deep-dive report"}}`,
		fmt.Sprintf(`{"type":"assistant","sessionId":"raw-pipe-01","cwd":"/work/raw","timestamp":"2026-10-12T10:01:00Z","message":{"role":"assistant","content":%q}}`, reportText),
		`{"type":"user","sessionId":"raw-pipe-01","cwd":"/work/raw","timestamp":"2026-10-12T10:02:00Z","message":{"role":"user","content":"secret token ghp_1234567890abcdefghijklmnop1234567890 here"}}`,
	}
	writeClaudeFixture(t, filepath.Join(proj, "raw-pipe-01.jsonl"), "raw-pipe-01", lines)
	dir := index.DefaultDir()
	if err := index.Ensure(dir, "", true, nil); err != nil {
		t.Fatal(err)
	}

	// 1. Single turn with --offset 1 --raw (no --limit): defaults to 1 turn, unclipped (>8 KB), zero headers/footers!
	var out1, err1 bytes.Buffer
	if err := runCtxIO(dir, "", []string{"raw-pipe-01", "--offset", "1", "--raw"}, &out1, &err1); err != nil {
		t.Fatalf("ctx --offset 1 --raw failed: %v (stderr=%s)", err, err1.String())
	}
	got1 := out1.String()
	if got1 != reportText+"\n" {
		t.Fatalf("ctx --raw altered or clipped turn: len(got)=%d want=%d head=%q tail=%q",
			len(got1), len(reportText)+1, got1[:min(80, len(got1))], got1[max(0, len(got1)-80):])
	}
	if strings.Contains(got1, "--- [T1]") || strings.Contains(got1, "# [claude]") || strings.Contains(got1, "trimmed at line boundary") {
		t.Fatalf("ctx --raw leaked wrapper framing into stdout")
	}

	// 2. Multi-turn with --offset 0 --limit 2 --raw joins turns with blank line and zero headers.
	var out2, err2 bytes.Buffer
	if err := runCtxIO(dir, "", []string{"raw-pipe-01", "--offset", "0", "--limit", "2", "--raw"}, &out2, &err2); err != nil {
		t.Fatalf("ctx --offset 0 --limit 2 --raw failed: %v", err)
	}
	if out2.String() != "Generate full deep-dive report\n\n"+reportText+"\n" {
		t.Fatalf("unexpected multi-turn --raw output len=%d", out2.Len())
	}

	// 3. Secrets are STILL redacted in --raw mode.
	var outSec, errSec bytes.Buffer
	if err := runCtxIO(dir, "", []string{"raw-pipe-01", "--offset", "2", "--raw"}, &outSec, &errSec); err != nil {
		t.Fatalf("ctx --offset 2 --raw failed: %v", err)
	}
	if strings.Contains(outSec.String(), "ghp_1234567890") {
		t.Fatalf("ctx --raw leaked unredacted secret: %q", outSec.String())
	}

	// 4. Out-of-range offset and unmatched filter return errors with 0 stdout bytes (pipe-safe).
	var outOOB, errOOB bytes.Buffer
	if err := runCtxIO(dir, "", []string{"raw-pipe-01", "--offset", "99", "--raw"}, &outOOB, &errOOB); err == nil {
		t.Fatalf("expected error on out-of-range --offset --raw")
	}
	if outOOB.Len() != 0 {
		t.Fatalf("out-of-range --raw wrote to stdout: %q", outOOB.String())
	}
	var outNoMatch, errNoMatch bytes.Buffer
	if err := runCtxIO(dir, "", []string{"raw-pipe-01", "--offset", "0", "--filter", "does-not-exist-xyz", "--raw"}, &outNoMatch, &errNoMatch); err == nil {
		t.Fatalf("expected error on unmatched --filter --raw")
	}
	if outNoMatch.Len() != 0 {
		t.Fatalf("unmatched --filter --raw wrote to stdout: %q", outNoMatch.String())
	}
}
