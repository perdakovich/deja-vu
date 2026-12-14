package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSearchAfterBeforeDateBoundsAndValidation(t *testing.T) {
	cwd := fixtureEnv(t)
	fixtureStore(t, map[string][]string{
		"d04":  {fixtureRow("d04", "user", "2026-10-04T23:59:59Z", cwd, "hyperbolic spline calibration")},
		"d05a": {fixtureRow("d05a", "user", "2026-10-05T00:00:00Z", cwd, "hyperbolic spline calibration")},
		"d05b": {fixtureRow("d05b", "user", "2026-10-05T22:45:12Z", cwd, "hyperbolic spline calibration")},
		"d06":  {fixtureRow("d06", "user", "2026-10-06T00:00:00Z", cwd, "hyperbolic spline calibration")},
	})

	idsFor := func(args ...string) []string {
		t.Helper()
		full := append([]string{"search", "--json", "--sort", "date"}, args...)
		m := runJSONObject(t, full...)
		rawHits, _ := m["hits"].([]any)
		out := make([]string, 0, len(rawHits))
		for _, rh := range rawHits {
			hm, _ := rh.(map[string]any)
			sm, _ := hm["session"].(map[string]any)
			id, _ := sm["id"].(string)
			out = append(out, id)
		}
		return out
	}

	// YYYY-MM-DD bounds include the entire named UTC day on both ends.
	got := idsFor("--after", "2026-10-05", "--before", "2026-10-05", "hyperbolic")
	if strings.Join(got, ",") != "d05b,d05a" {
		t.Fatalf("2026-10-05..2026-10-05 got %v, want [d05b d05a]", got)
	}

	// Equals form and RFC3339 precision work identically.
	gotRFC := idsFor("--after=2026-10-05T12:00:00Z", "--before=2026-10-06T00:00:00Z", "hyperbolic")
	if strings.Join(gotRFC, ",") != "d06,d05b" {
		t.Fatalf("RFC3339 window got %v, want [d06 d05b]", gotRFC)
	}

	// Validation rejects malformed dates and inverted --after > --before ranges.
	for _, bad := range [][]string{
		{"--after", "not-a-date", "hyperbolic"},
		{"--before", "2026-99-99", "hyperbolic"},
		{"--after", "2026-10-06", "--before", "2026-10-05", "hyperbolic"},
	} {
		if _, err := parseSearch(bad); err == nil {
			t.Errorf("parseSearch(%v) succeeded, want validation error", bad)
		}
	}
}

func TestSearchOffsetPaginationRankedAndByDate(t *testing.T) {
	cwd := fixtureEnv(t)
	sessions := map[string][]string{}
	for i := range 6 {
		id := fmt.Sprintf("pg%02d", i)
		ts := fmt.Sprintf("2026-10-%02dT10:00:00Z", i+1)
		// Vary term frequency so relevance order is deterministic too.
		body := strings.Repeat("quasiconvex ", i+1) + "manifold convergence"
		sessions[id] = []string{fixtureRow(id, "user", ts, cwd, body)}
	}
	fixtureStore(t, sessions)

	for _, sortMode := range []string{"relevance", "date"} {
		t.Run("sort="+sortMode, func(t *testing.T) {
			var allIDs []string
			seen := map[string]bool{}
			for page := range 4 {
				offset := page * 2
				m := runJSONObject(t, "search", "--json", "--sort", sortMode, "--limit", "2", "--offset", strconv.Itoa(offset), "quasiconvex")
				if tot, _ := m["total"].(float64); int(tot) != 6 {
					t.Fatalf("offset=%d total=%v, want 6", offset, m["total"])
				}
				capped, _ := m["capped"].(bool)
				wantLen := min(max(6-offset, 0), 2)
				wantCapped := wantLen < 6
				if capped != wantCapped {
					t.Errorf("offset=%d capped=%v, want %v", offset, capped, wantCapped)
				}
				rawHits, _ := m["hits"].([]any)
				if len(rawHits) != wantLen {
					t.Fatalf("offset=%d len(hits)=%d, want %d", offset, len(rawHits), wantLen)
				}
				for _, rh := range rawHits {
					hm, _ := rh.(map[string]any)
					sm, _ := hm["session"].(map[string]any)
					id, _ := sm["id"].(string)
					if seen[id] {
						t.Errorf("duplicate session %q across pages at offset=%d", id, offset)
					}
					seen[id] = true
					allIDs = append(allIDs, id)
				}
			}
			if len(allIDs) != 6 {
				t.Fatalf("paged union collected %d sessions (%v), want all 6", len(allIDs), allIDs)
			}
			if sortMode == "date" && (allIDs[0] != "pg05" || allIDs[5] != "pg00") {
				t.Errorf("date-sorted paged union = %v, want pg05..pg00", allIDs)
			}
		})
	}

	// Reject negative or non-integer --offset.
	for _, bad := range [][]string{
		{"--offset", "-1", "quasiconvex"},
		{"--offset", "abc", "quasiconvex"},
		{"--offset=-3", "quasiconvex"},
	} {
		if _, err := parseSearch(bad); err == nil {
			t.Errorf("parseSearch(%v) succeeded, want offset error", bad)
		}
	}
}

func TestSearchJSONSuppressesStderrAndSurfacesStale(t *testing.T) {
	cwd := fixtureEnv(t)
	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	sessions := map[string][]string{
		"future01": {fixtureRow("future01", "user", future, cwd, "idempotency fencepost serialization")},
	}
	for i := range 20 {
		id := fmt.Sprintf("cap%02d", i)
		ts := fmt.Sprintf("2026-09-%02dT10:00:00Z", (i%28)+1)
		sessions[id] = []string{fixtureRow(id, "user", ts, cwd, "idempotency fencepost serialization")}
	}
	fixtureStore(t, sessions)

	// Exact + capped + stamped-ahead future session, stemmed/close tier, and complete miss
	// must all emit zero bytes to stderr under --json.
	for _, query := range []string{
		"idempotency",
		"serializations",
		"nonexistent_xyzzy_token_99182",
	} {
		var out string
		stderr := captureStderr(t, func() {
			var err error
			out, err = captureRun(t, "search", "--json", "--limit", "3", query)
			if err != nil {
				t.Fatalf("search --json %q: %v", query, err)
			}
		})
		if stderr != "" {
			t.Errorf("search --json %q wrote prose to stderr:\n%s", query, stderr)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("search --json %q emitted invalid JSON: %v\n%s", query, err, out)
		}
		if _, hasStale := env["stale"]; hasStale {
			t.Errorf("fresh search --json %q unexpectedly set stale: %v", query, env["stale"])
		}
	}

	// Shrink one already-indexed transcript file so EnsureForSearchCoverage
	// deterministically defers the rewrite (`cov.Stale == true`): stderr must stay
	// completely empty while the JSON envelope surfaces `"stale": true`.
	var shrunk string
	err := filepath.WalkDir(os.Getenv("DEJA_CLAUDE_ROOT"), func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		if strings.HasSuffix(p, "cap00.jsonl") {
			shrunk = p
		}
		return nil
	})
	if err != nil || shrunk == "" {
		t.Fatalf("locate cap00.jsonl: path=%q err=%v", shrunk, err)
	}
	if tErr := os.Truncate(shrunk, 0); tErr != nil {
		t.Fatal(tErr)
	}

	var staleOut string
	staleStderr := captureStderr(t, func() {
		var runErr error
		staleOut, runErr = captureRun(t, "search", "--json", "idempotency")
		if runErr != nil {
			t.Fatalf("stale search --json: %v", runErr)
		}
	})
	if staleStderr != "" {
		t.Errorf("stale search --json wrote to stderr:\n%s", staleStderr)
	}
	var staleEnv map[string]any
	if staleErr := json.Unmarshal([]byte(staleOut), &staleEnv); staleErr != nil {
		t.Fatalf("stale search --json invalid JSON: %v\n%s", staleErr, staleOut)
	}
	if stale, _ := staleEnv["stale"].(bool); !stale {
		t.Errorf("stale search --json did not set stale=true: %s", staleOut)
	}
}
