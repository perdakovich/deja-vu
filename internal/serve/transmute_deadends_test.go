package serve

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/policy"
)

func TestTransmuteDeadEndLedgerNewestFirstAndSubstantive(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("DEJA_TRANSMUTE_DIR", filepath.Join(tmp, "transmute"))
	now := time.Date(2026, 12, 13, 19, 0, 0, 0, time.UTC)

	t.Run("skips oldest trivial CLI typos and promotes newest substantive dead ends", func(t *testing.T) {
		sess := model.Session{
			Harness: "claude",
			ID:      "deadend-prio-01",
			Project: tmp,
			Started: now,
			Updated: now.Add(20 * time.Minute),
			Messages: []model.Message{
				{Role: model.RoleUser, Text: "Fix cache deadlock and ring wraparound", Time: now},
				// 6 old trivial CLI typos / syntax mistakes at the start of the session.
				{Role: model.RoleCommand, Text: "$ gti status → exit 127", Time: now.Add(1 * time.Minute)},
				{Role: model.RoleToolOutput, Text: "bash: gti: command not found", Time: now.Add(1 * time.Minute)},
				{Role: model.RoleCommand, Text: "$ go test -coumt=1 ./... → exit 2", Time: now.Add(2 * time.Minute)},
				{Role: model.RoleToolOutput, Text: "flag provided but not defined: -coumt", Time: now.Add(2 * time.Minute)},
				{Role: model.RoleCommand, Text: "$ rg --badflag foo → exit 2", Time: now.Add(3 * time.Minute)},
				{Role: model.RoleToolOutput, Text: "error: unknown flag --badflag", Time: now.Add(3 * time.Minute)},
				{Role: model.RoleCommand, Text: "$ bash -c 'if true' → exit 2", Time: now.Add(4 * time.Minute)},
				{Role: model.RoleToolOutput, Text: "bash: -c: line 1: syntax error near unexpected token `eof'", Time: now.Add(4 * time.Minute)},
				{Role: model.RoleCommand, Text: "$ cat missing.txt → exit 1", Time: now.Add(5 * time.Minute)},
				{Role: model.RoleToolOutput, Text: "cat: missing.txt: No such file or directory", Time: now.Add(5 * time.Minute)},
				{Role: model.RoleCommand, Text: "$ git commit --nope → exit 129", Time: now.Add(6 * time.Minute)},
				{Role: model.RoleToolOutput, Text: "usage: git commit [<options>] [--] <pathspec>...", Time: now.Add(6 * time.Minute)},
				// Older substantive single failure -> fix (Tier 2).
				{Role: model.RoleCommand, Text: "$ go test ./internal/cache -run TestEvict", Time: now.Add(8 * time.Minute)},
				{Role: model.RoleToolOutput, Text: "FAIL: TestEvict: expected 2 items, got 3", Time: now.Add(8 * time.Minute)},
				{Role: model.RoleAssistant, Text: "Adjusted eviction boundary in cache.go.", Time: now.Add(9 * time.Minute)},
				// Substantive reverted edit (Tier 3).
				{Role: model.RoleEdit, Text: "internal/pool/ring.go\n-old\n+new", Time: now.Add(11 * time.Minute)},
				{Role: model.RoleCommand, Text: "$ git restore internal/pool/ring.go → exit 0", Time: now.Add(12 * time.Minute)},
				{Role: model.RoleAssistant, Text: "Reverted ring.go because atomic wraparound raced under -race.", Time: now.Add(13 * time.Minute)},
				// Repeated command failure (Tier 3, collapsed into x3 at newest failure).
				{Role: model.RoleCommand, Text: "$ go test ./internal/pool -run TestRingWrap", Time: now.Add(14 * time.Minute)},
				{Role: model.RoleToolOutput, Text: "--- FAIL: TestRingWrap: deadlock detected", Time: now.Add(14 * time.Minute)},
				{Role: model.RoleCommand, Text: "$ go test ./internal/pool -run TestRingWrap", Time: now.Add(15 * time.Minute)},
				{Role: model.RoleToolOutput, Text: "--- FAIL: TestRingWrap: deadlock detected", Time: now.Add(15 * time.Minute)},
				{Role: model.RoleCommand, Text: "$ go test ./internal/pool -run TestRingWrap", Time: now.Add(16 * time.Minute)},
				{Role: model.RoleToolOutput, Text: "--- FAIL: TestRingWrap: deadlock detected", Time: now.Add(16 * time.Minute)},
				// Newest explicit dead-end conclusion (Tier 3).
				{Role: model.RoleAssistant, Text: "Dead end: lock-free ring buffer failed because ABA corruption under 8 workers.", Time: now.Add(17 * time.Minute)},
				// User conditional guard constraint (Tier 2).
				{Role: model.RoleUser, Text: "Workers MUST NOT open > 100 connections on :8765 unless version >= 1.4.2", Time: now.Add(18 * time.Minute)},
				{Role: model.RoleAssistant, Text: "Switched to bounded sharded channel.", Time: now.Add(19 * time.Minute)},
			},
		}

		sources, pol, dirCache, err := collectTransmuteSources(sess, TransmuteOptions{Target: "antigravity"}, true)
		if err != nil {
			t.Fatalf("collectTransmuteSources: %v", err)
		}
		entries := extractDeadEndLedger(pol, dirCache, sources, 6)
		if len(entries) < 4 {
			t.Fatalf("expected >= 4 substantive dead-end entries, got %d: %#v", len(entries), entries)
		}
		joined := strings.Join(entries, "\n")
		for _, typo := range []string{"command not found", "-coumt", "--badflag", "syntax error", "missing.txt", "usage: git"} {
			if strings.Contains(joined, typo) {
				t.Errorf("trivial CLI typo %q leaked into dead-end ledger:\n%s", typo, joined)
			}
		}
		for _, want := range []string{
			"[dead-end]",
			"ABA corruption",
			"[repeated x3]",
			"TestRingWrap",
			"[reverted]",
			"internal/pool/ring.go",
			"[constraint]",
			":8765",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("dead-end ledger missing %q:\n%s", want, joined)
			}
		}
		// Newest Tier-3 dead end (ABA corruption) must appear ahead of older repeated/reverted/Tier-2 entries.
		idxABA := strings.Index(joined, "ABA corruption")
		idxRep := strings.Index(joined, "[repeated x3]")
		idxRev := strings.Index(joined, "[reverted]")
		idxTier2 := strings.Index(joined, "TestEvict")
		if !(idxABA < idxRep && idxRep < idxRev) {
			t.Errorf("expected newest-first order inside Tier 3 (ABA < repeated < reverted):\n%s", joined)
		}
		if idxTier2 >= 0 && idxTier2 < idxRev {
			t.Errorf("expected Tier 3 dead ends before Tier 2 single err->fix:\n%s", joined)
		}

		// Also verify WriteTransmuteSpineFile renders the substantive dead-end ledger without typos.
		spinePath, err := WriteTransmuteSpineFile(sess, TransmuteOptions{Target: "antigravity"})
		if err != nil {
			t.Fatalf("WriteTransmuteSpineFile: %v", err)
		}
		rawDoc, err := os.ReadFile(spinePath)
		if err != nil {
			t.Fatal(err)
		}
		doc := string(rawDoc)
		ledgerStart := strings.Index(doc, "## Dead Ends & Constraints Ledger")
		ledgerEnd := strings.Index(doc, transmuteQuoteOpen)
		if ledgerStart < 0 || ledgerEnd <= ledgerStart {
			t.Fatalf("missing dead-end ledger section in spine:\n%s", doc)
		}
		ledgerSection := doc[ledgerStart:ledgerEnd]
		if strings.Contains(ledgerSection, "-coumt") || !strings.Contains(ledgerSection, "ABA corruption") {
			t.Fatalf("unexpected ledger section:\n%s", ledgerSection)
		}
	})

	t.Run("keeps newest 6 substantive failures instead of oldest 6", func(t *testing.T) {
		msgs := []model.Message{{Role: model.RoleUser, Text: "run all integration suites", Time: now}}
		for i := 1; i <= 8; i++ {
			msgs = append(msgs,
				model.Message{Role: model.RoleCommand, Text: fmt.Sprintf("$ go test ./pkg/mod%d -run TestSuite%d", i, i), Time: now.Add(time.Duration(i) * time.Minute)},
				model.Message{Role: model.RoleToolOutput, Text: fmt.Sprintf("FAIL: TestSuite%d: mismatch %d", i, i), Time: now.Add(time.Duration(i)*time.Minute + 5*time.Second)},
				model.Message{Role: model.RoleAssistant, Text: fmt.Sprintf("Patched mod%d.", i), Time: now.Add(time.Duration(i)*time.Minute + 10*time.Second)},
			)
		}
		sess := model.Session{Harness: "claude", ID: "newest-6", Project: tmp, Updated: now.Add(15 * time.Minute), Messages: msgs}
		sources, pol, dirCache, err := collectTransmuteSources(sess, TransmuteOptions{Target: "antigravity"}, true)
		if err != nil {
			t.Fatalf("collectTransmuteSources: %v", err)
		}
		entries := extractDeadEndLedger(pol, dirCache, sources, 6)
		if len(entries) != 6 {
			t.Fatalf("got %d entries, want 6: %#v", len(entries), entries)
		}
		if !strings.Contains(entries[0], "TestSuite8") || !strings.Contains(entries[5], "TestSuite3") {
			t.Fatalf("expected newest-first TestSuite8..TestSuite3, got:\n%s", strings.Join(entries, "\n"))
		}
		joined := strings.Join(entries, "\n")
		if strings.Contains(joined, "TestSuite1") || strings.Contains(joined, "TestSuite2") {
			t.Fatalf("oldest failures leaked past newest-6 cap:\n%s", joined)
		}
	})

	t.Run("policy scrubs blocked paths in reverted edits", func(t *testing.T) {
		polFile := filepath.Join(tmp, "pol.json")
		if err := os.WriteFile(polFile, []byte(`{"ignore":["*secret-vault*"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DEJA_POLICY_FILE", polFile)
		_ = policy.Load()

		sess := model.Session{
			Harness: "claude",
			ID:      "revert-scrub-01",
			Project: "Projects/public",
			Updated: now,
			Messages: []model.Message{
				{Role: model.RoleUser, Text: "test revert scrubbing", Time: now},
				{Role: model.RoleEdit, Text: "/home/dev/secret-vault/keys.env\n-a\n+b", Time: now.Add(time.Second)},
				{Role: model.RoleCommand, Text: "$ git checkout -- /home/dev/secret-vault/keys.env → exit 0", Time: now.Add(2 * time.Second)},
				{Role: model.RoleAssistant, Text: "Done.", Time: now.Add(3 * time.Second)},
			},
		}
		sources, pol, dirCache, err := collectTransmuteSources(sess, TransmuteOptions{Target: "antigravity"}, true)
		if err != nil {
			t.Fatalf("collectTransmuteSources: %v", err)
		}
		entries := extractDeadEndLedger(pol, dirCache, sources, 6)
		joined := strings.Join(entries, "\n")
		if strings.Contains(joined, "secret-vault") || strings.Contains(joined, "keys.env") {
			t.Fatalf("blocked vault path leaked into dead-end ledger:\n%s", joined)
		}
	})
}
