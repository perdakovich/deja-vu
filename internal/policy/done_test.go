package policy

import (
	"path/filepath"
	"testing"
	"time"
)

func TestDoneRoundTripAndCasePreservation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("DEJA_DONE_FILE", filepath.Join(tmp, "done.json"))

	if d := LoadDone(); len(d) != 0 {
		t.Fatalf("empty store loaded %v", d)
	}
	at := time.Date(2026, 12, 7, 15, 4, 5, 0, time.UTC)
	if err := MarkDone("Antigravity", "AbCd-1234", at); err != nil {
		t.Fatalf("MarkDone: %v", err)
	}
	d := LoadDone()
	if !d.Has("antigravity", "AbCd-1234") {
		t.Fatal("expected antigravity:AbCd-1234 to be marked done")
	}
	if d.Has("antigravity", "abcd-1234") {
		t.Fatal("session id case must be preserved")
	}
	gotAt, ok := d.At("ANTIGRAVITY", "AbCd-1234")
	if !ok || !gotAt.Equal(at) {
		t.Fatalf("At = (%v, %v), want (%v, true)", gotAt, ok, at)
	}

	had, err := UnmarkDone("antigravity", "AbCd-1234")
	if err != nil || !had {
		t.Fatalf("UnmarkDone = (%v, %v), want (true, nil)", had, err)
	}
	if LoadDone().Has("antigravity", "AbCd-1234") {
		t.Fatal("expected mark cleared after UnmarkDone")
	}
	had, err = UnmarkDone("antigravity", "AbCd-1234")
	if err != nil || had {
		t.Fatalf("second UnmarkDone = (%v, %v), want (false, nil)", had, err)
	}
}
