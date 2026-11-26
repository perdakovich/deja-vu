package index

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/query"
	"github.com/vshulcz/deja-vu/internal/search"
)

func TestRegexMandatoryWordLiteralsExtraction(t *testing.T) {
	cases := []struct {
		pattern string
		want    []string
	}{
		{`store_bucket\.go`, []string{"store_bucket"}},
		{`^runtime error:\s+\d+`, []string{"runtime", "error"}},
		{`(foo_handler|bar_handler)`, []string{"_handler"}},
		{`(handler_alpha|handler_beta)`, []string{"handler_"}},
		{`(alpha|beta)`, nil},
		{`^\d+$`, nil},
		{`🔥`, nil},
		{`(ab|cd)`, nil},
		{`[`, nil},
		{`x*`, nil},
		{`(quokka)+`, []string{"quokka"}},
		{`утечка\s+пула`, []string{"утечка", "пула"}},
	}
	for _, tc := range cases {
		got := regexMandatoryWordLiterals(tc.pattern)
		if !slices.Equal(got, tc.want) {
			t.Errorf("regexMandatoryWordLiterals(%q) = %v, want %v", tc.pattern, got, tc.want)
		}
	}
}

func TestRegexPrefilterNarrowsCandidatesAndFallsBackSafely(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index.db")
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	var ss []model.Session
	for i := range 60 {
		at := now.Add(-time.Duration(i) * time.Minute)
		ss = append(ss, model.Session{
			Harness: "claude",
			ID:      fmt.Sprintf("filler-%03d", i),
			Project: "app",
			Started: at,
			Updated: at,
			Messages: []model.Message{
				{Role: "user", Text: fmt.Sprintf("ordinary session message %d", i), Time: at},
			},
		})
	}
	ss = append(ss,
		model.Session{
			Harness: "claude",
			ID:      "hit-literal",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "assistant", Text: "caught ERR_CONN_RESET_42 while dialing upstream", Time: now},
			},
		},
		model.Session{
			Harness: "claude",
			ID:      "hit-emoji",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "user", Text: "deploy went 🔥 in staging", Time: now},
			},
		},
		model.Session{
			Harness: "claude",
			ID:      "hit-digits",
			Project: "app",
			Started: now,
			Updated: now,
			Messages: []model.Message{
				{Role: "user", Text: "987654", Time: now},
			},
		},
	)
	writeTestStore(t, dir, ss...)

	var scanned int
	wholeLogScanned = func() { scanned++ }
	t.Cleanup(func() { wholeLogScanned = nil })

	// 1. Regex with mandatory >=3-rune literal avoids full records.bin scan.
	scanned = 0
	oLit := query.Options{Query: `err_conn_reset_\d+`, Regex: true}
	resLit, err := SearchDetailed(dir, oLit)
	if err != nil {
		t.Fatalf("SearchDetailed literal regex: %v", err)
	}
	if scanned != 0 {
		t.Fatalf("literal regex scanned %d full-log records, want 0 (postings prefilter)", scanned)
	}
	hitsLit, err := search.Run(resLit.Sessions, oLit)
	if err != nil || len(hitsLit) != 1 || hitsLit[0].Session.ID != "hit-literal" {
		t.Fatalf("literal regex hits = %+v, err = %v; want [hit-literal]", hitsLit, err)
	}

	// 2. Regex miss with mandatory literal short-circuits with 0 full-log scans.
	scanned = 0
	resMiss, err := SearchDetailed(dir, query.Options{Query: `nonexistent_token_\d+`, Regex: true})
	if err != nil {
		t.Fatalf("SearchDetailed miss regex: %v", err)
	}
	if scanned != 0 || len(resMiss.Sessions) != 0 {
		t.Fatalf("miss regex scanned=%d sessions=%d, want 0 and 0", scanned, len(resMiss.Sessions))
	}

	// 3. Emoji regex ("🔥") has no word literal -> safely falls back to full scan and finds hit-emoji.
	scanned = 0
	oEmoji := query.Options{Query: `🔥`, Regex: true}
	resEmoji, err := SearchDetailed(dir, oEmoji)
	if err != nil {
		t.Fatalf("SearchDetailed emoji regex: %v", err)
	}
	if scanned == 0 {
		t.Fatal("emoji regex should fall back to full scan")
	}
	hitsEmoji, err := search.Run(resEmoji.Sessions, oEmoji)
	if err != nil || len(hitsEmoji) != 1 || hitsEmoji[0].Session.ID != "hit-emoji" {
		t.Fatalf("emoji regex hits = %+v, err = %v; want [hit-emoji]", hitsEmoji, err)
	}

	// 4. Pure character-class/anchor regex (`^\d+$`) falls back to full scan and finds hit-digits.
	scanned = 0
	oDigits := query.Options{Query: `^\d+$`, Regex: true}
	resDigits, err := SearchDetailed(dir, oDigits)
	if err != nil {
		t.Fatalf("SearchDetailed digits regex: %v", err)
	}
	if scanned == 0 {
		t.Fatal("digits regex should fall back to full scan")
	}
	hitsDigits, err := search.Run(resDigits.Sessions, oDigits)
	if err != nil || len(hitsDigits) != 1 || hitsDigits[0].Session.ID != "hit-digits" {
		t.Fatalf("digits regex hits = %+v, err = %v; want [hit-digits]", hitsDigits, err)
	}
}
