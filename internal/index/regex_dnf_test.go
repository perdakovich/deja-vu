package index

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/query"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestRegexDNFAlternationPrefilterAndMixedQueryOps(t *testing.T) {
	// Ensure Go's prefix-factored `web(?:_socket_url|SocketUrl)` expands to full
	// branch tokens rather than collapsing to 3-rune `web`.
	gotBranches := regexPrefilterBranches(`web_socket_url|webSocketUrl`)
	wantBranches := [][]string{{"web_socket_url"}, {"websocketurl"}}
	if !reflect.DeepEqual(gotBranches, wantBranches) {
		t.Fatalf("regexPrefilterBranches(web_socket_url|webSocketUrl) = %v, want %v", gotBranches, wantBranches)
	}
	dir := filepath.Join(t.TempDir(), "index.db")
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	var ss []model.Session
	for i := range 50 {
		at := now.Add(-time.Duration(i) * time.Minute)
		ss = append(ss, model.Session{
			Harness: "claude",
			ID:      fmt.Sprintf("noise-%03d", i),
			Project: "app",
			Started: at,
			Updated: at,
			Messages: []model.Message{
				{Role: "user", Text: fmt.Sprintf("unrelated filler turn %d", i), Time: at},
			},
		})
	}
	ss = append(ss,
		model.Session{
			Harness: "deepseek",
			ID:      "bidi-snake",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "assistant", Text: "Firefox 155 returned web_socket_url=None on port 9222", Time: now},
			},
		},
		model.Session{
			Harness: "deepseek",
			ID:      "bidi-camel",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "assistant", Text: "Requested alwaysMatch.webSocketUrl=true in BiDi handshake", Time: now},
			},
		},
		model.Session{
			Harness: "antigravity",
			ID:      "apinet-whale",
			Project: "apinet",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "assistant", Text: "Customer burned $57.34 in 9 мин on apinet switching models", Time: now},
			},
		},
		model.Session{
			Harness: "antigravity",
			ID:      "apinet-summary",
			Project: "apinet",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "summary", Text: "Compacted digest: burned $57.34 in 9 мин on apinet", Time: now},
			},
		},
	)
	writeTestStore(t, dir, ss...)

	var scanned int
	wholeLogScanned = func() { scanned++ }
	t.Cleanup(func() { wholeLogScanned = nil })

	scanned = 0
	resAlt, err := SearchDetailed(dir, query.Options{Query: `web_socket_url|webSocketUrl`, Regex: true})
	if err != nil {
		t.Fatalf("SearchDetailed alternation: %v", err)
	}
	if scanned != 0 {
		t.Fatalf("alternation regex scanned %d full-log records, want 0 (DNF postings union)", scanned)
	}
	hitsAlt, err := search.Run(resAlt.Sessions, query.Options{Query: `web_socket_url|webSocketUrl`, Regex: true})
	if err != nil || len(hitsAlt) != 2 {
		t.Fatalf("alternation hits = %d (err=%v), want 2", len(hitsAlt), err)
	}

	// Mixed plain + re: alternation in recall mode (All: true, Activation: "mcp")
	// matches even when regex appears BEFORE plain term ("9 мин ... apinet"),
	// and respects #3384 (serving Role: "summary" only when role:summary is asked).
	ops := search.ParseQueryOps(`proj:* apinet re:9\s*min|9\s*мин`, now)
	oMix := query.Options{Query: ops.Query, Regex: ops.Regex, All: true, Activation: "mcp"}
	scanned = 0
	resMix, err := SearchDetailed(dir, oMix)
	if err != nil {
		t.Fatalf("SearchDetailed mixed: %v", err)
	}
	if scanned != 0 {
		t.Fatalf("mixed plain+re recall scanned %d full-log records, want 0", scanned)
	}
	hitsMix, err := search.Run(resMix.Sessions, oMix)
	if err != nil || len(hitsMix) != 1 || hitsMix[0].Session.ID != "apinet-whale" {
		t.Fatalf("mixed hits = %+v (err=%v), want [apinet-whale]", hitsMix, err)
	}

	opsSum := search.ParseQueryOps(`proj:* role:summary apinet re:9\s*min|9\s*мин`, now)
	oSum := query.Options{Query: opsSum.Query, Role: opsSum.Role, Regex: opsSum.Regex, All: true, Activation: "mcp"}
	scanned = 0
	resSum, err := SearchDetailed(dir, oSum)
	if err != nil {
		t.Fatalf("SearchDetailed mixed summary: %v", err)
	}
	if scanned != 0 {
		t.Fatalf("mixed summary plain+re recall scanned %d full-log records, want 0", scanned)
	}
	hitsSum, err := search.Run(resSum.Sessions, oSum)
	if err != nil || len(hitsSum) != 1 || hitsSum[0].Session.ID != "apinet-summary" {
		t.Fatalf("mixed summary hits = %+v (err=%v), want [apinet-summary]", hitsSum, err)
	}

	// Explicit CLI --all --re (Activation != "mcp") preserves full-log scan for unindexed spans.
	scanned = 0
	if _, err := SearchDetailed(dir, query.Options{Query: `web_socket_url|webSocketUrl`, Regex: true, All: true}); err != nil {
		t.Fatalf("SearchDetailed CLI --all: %v", err)
	}
	if scanned == 0 {
		t.Fatal("CLI --all --re should preserve full-log scan for unindexed edit/tool spans")
	}
}
