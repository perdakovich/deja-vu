package search

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

func TestStripSnippetBoilerplateFastPathsAndEquivalence(t *testing.T) {
	cleanCode := "func drain(ch <-chan []byte) int { if len(ch) < 4 { return 0 }; return 1 }"
	if got := stripSnippetBoilerplate(cleanCode); got != cleanCode {
		t.Fatalf("clean code altered: got %q, want %q", got, cleanCode)
	}
	allocs := testing.AllocsPerRun(50, func() {
		if stripSnippetBoilerplate(cleanCode) != cleanCode {
			t.Fatal("mismatch")
		}
	})
	if allocs != 0 {
		t.Fatalf("clean code stripSnippetBoilerplate allocated %.1f times, want 0", allocs)
	}

	cases := []struct {
		name     string
		in       string
		wantHave string
		wantDrop string
	}{
		{
			name:     "closed system-reminder",
			in:       "keep alpha <system-reminder>secret hiddenblocktoken</system-reminder> keep beta",
			wantHave: "keep alpha",
			wantDrop: "hiddenblocktoken",
		},
		{
			name:     "bare harness tag",
			in:       "before <task-notification id=1> after",
			wantHave: "before",
			wantDrop: "task-notification",
		},
		{
			name:     "bracket dropped",
			in:       "hello [some output was dropped here] world",
			wantHave: "world",
			wantDrop: "dropped",
		},
		{
			name:     "tool truncated notice",
			in:       "line1\nThe tool's output was truncated after 8000 bytes\nline2",
			wantHave: "line2",
			wantDrop: "8000 bytes",
		},
		{
			name:     "task description prefix",
			in:       "Task Description: fix the retry loop",
			wantHave: "fix the retry loop",
			wantDrop: "Task Description",
		},
		{
			name:     "user_query unwrap",
			in:       "<user_query>real question</user_query>",
			wantHave: "real question",
			wantDrop: "user_query",
		},
	}
	for _, tc := range cases {
		got := stripSnippetBoilerplate(tc.in)
		if !strings.Contains(got, tc.wantHave) {
			t.Errorf("%s: got %q, missing %q", tc.name, got, tc.wantHave)
		}
		if strings.Contains(got, tc.wantDrop) {
			t.Errorf("%s: got %q, still contains %q", tc.name, got, tc.wantDrop)
		}
	}
}

func TestViewAsOfLargeSessionsLowAllocAndExactBehavior(t *testing.T) {
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	// Build realistic large transcript messages with Go code (`<`, `[`, `[]byte`)
	// that previously triggered 24 regex passes + 2× strings.ToLower per message × term.
	codeBlob := strings.Repeat("if len(buf) < cap(out) && ch <- []byte{1, 2, 3} { continue }\n", 80) // ~4.8 KB

	makeMsgs := func(extra string) []model.Message {
		msgs := make([]model.Message, 0, 65)
		for i := range 64 {
			role := "assistant"
			if i%4 == 0 {
				role = roleToolOutput
			}
			msgs = append(msgs, model.Message{
				Role: role,
				Text: fmt.Sprintf("turn %d: %s", i, codeBlob),
				Time: now.Add(-time.Duration(64-i) * time.Minute),
			})
		}
		if extra != "" {
			msgs = append(msgs, model.Message{Role: "assistant", Text: extra, Time: now})
		}
		return msgs
	}

	hits := make([]Hit, 0, 20)
	// Hit 0: older session with port=5432 and both query terms.
	hits = append(hits, Hit{
		Session: model.Session{
			ID:       "seed-old",
			Harness:  "claude",
			Project:  "deja-vu",
			Updated:  now.Add(-5 * time.Hour),
			Messages: makeMsgs("BuildTransmuteSeed sets maxTransmuteHeaderBytes=4096"),
		},
		Snippets: []string{"BuildTransmuteSeed sets maxTransmuteHeaderBytes=4096 in transmute"},
		Score:    10.0,
		LexRaw:   10.0,
		Count:    2,
	})
	// Hits 1..18: distractors holding only BuildTransmuteSeed (forcing stem fallback scan
	// for maxTransmuteHeaderBytes across all 64 large messages!).
	for i := 1; i <= 18; i++ {
		extra := "BuildTransmuteSeed notes"
		if i == 5 {
			// Verify boilerplate hiding still strips <system-reminder> blocks on stem scan.
			extra = "BuildTransmuteSeed <system-reminder>maxTransmuteHeaderBytes updated</system-reminder>"
		}
		hits = append(hits, Hit{
			Session: model.Session{
				ID:       fmt.Sprintf("distractor-%02d", i),
				Harness:  "claude",
				Project:  "deja-vu",
				Updated:  now.Add(-time.Duration(20-i) * time.Hour),
				Messages: makeMsgs(extra),
			},
			Snippets: []string{"BuildTransmuteSeed unrelated distractor"},
			Score:    float64(9.0 - float64(i)*0.1),
			LexRaw:   float64(9.0 - float64(i)*0.1),
			Count:    1,
		})
	}
	// Hit 19: newer superseder updating maxTransmuteHeaderBytes=8192.
	hits = append(hits, Hit{
		Session: model.Session{
			ID:       "seed-new",
			Harness:  "claude",
			Project:  "deja-vu",
			Updated:  now.Add(-10 * time.Minute),
			Messages: makeMsgs("BuildTransmuteSeed updated maxTransmuteHeaderBytes=8192"),
		},
		Snippets: []string{"BuildTransmuteSeed updated maxTransmuteHeaderBytes=8192 in transmute"},
		Score:    6.5,
		LexRaw:   6.5,
		Count:    1,
	})

	const q = "BuildTransmuteSeed maxTransmuteHeaderBytes"
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	start := time.Now()
	got := ViewAsOf(hits, q, now)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&mAfter)

	if got[0].Session.ID != "seed-new" {
		t.Fatalf("got[0] = %s, want seed-new promoted to rank 0", got[0].Session.ID)
	}
	var oldHit Hit
	for _, h := range got {
		if h.Session.ID == "seed-old" {
			oldHit = h
		}
	}
	if oldHit.SupersededBy != "seed-new" {
		t.Fatalf("seed-old SupersededBy = %q, want seed-new", oldHit.SupersededBy)
	}

	allocBytes := mAfter.TotalAlloc - mBefore.TotalAlloc
	t.Logf("ViewAsOf(20 hits × 65 × 4.8KB msgs): elapsed=%v alloc=%.2f MiB", elapsed, float64(allocBytes)/(1024*1024))
	if allocBytes > 10<<20 {
		t.Fatalf("ViewAsOf allocated %.2f MiB, want < 10 MiB (regression toward 6.3 GB blowup)", float64(allocBytes)/(1024*1024))
	}
}

func TestEvalHitQueryTermsBoilerplateAndStemParity(t *testing.T) {
	t.Parallel()
	// Stem of "relocated" is "relocat". Verify a stem ONLY inside a closed
	// <system-reminder> block is stripped and not falsely matched, while a real
	// inflected word in normal text IS matched.
	specs := buildQueryTermSpecs(viewAsOfQueryTerms("relocated"))
	if len(specs) != 1 || specs[0].stem == "" {
		t.Fatalf("unexpected specs: %+v", specs)
	}

	hidden := Hit{
		Session: model.Session{
			ID: "hidden",
			Messages: []model.Message{
				{Role: "user", Text: "nothing here <system-reminder>relocation details</system-reminder>"},
			},
		},
	}
	if m := evalHitQueryTerms(hidden, nil, specs); m["relocated"] {
		t.Fatal("stem inside <system-reminder> should have been stripped")
	}

	visible := Hit{
		Session: model.Session{
			ID: "visible",
			Messages: []model.Message{
				{Role: "user", Text: "she completed her RELOCATION yesterday"},
			},
		},
	}
	if m := evalHitQueryTerms(visible, nil, specs); !m["relocated"] {
		t.Fatal("uppercase inflected stem in visible text should match")
	}
}

func BenchmarkViewAsOfLargeSessions(b *testing.B) {
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	codeBlob := strings.Repeat("if len(buf) < cap(out) && ch <- []byte{1, 2, 3} { continue }\n", 60)
	msgs := make([]model.Message, 64)
	for i := range msgs {
		msgs[i] = model.Message{Role: "assistant", Text: codeBlob, Time: now}
	}
	hits := make([]Hit, 20)
	for i := range hits {
		hits[i] = Hit{
			Session: model.Session{
				ID:       fmt.Sprintf("s-%02d", i),
				Harness:  "claude",
				Project:  "deja-vu",
				Updated:  now.Add(-time.Duration(20-i) * time.Hour),
				Messages: msgs,
			},
			Snippets: []string{"BuildTransmuteSeed snippet"},
			Score:    float64(20 - i),
			LexRaw:   float64(20 - i),
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = ViewAsOf(hits, "BuildTransmuteSeed maxTransmuteHeaderBytes", now)
	}
}
