package query

import (
	"testing"
	"time"
)

func TestCutRecordKeepsOutUpToTheCut(t *testing.T) {
	at := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	o := Options{ExcludeUpTo: map[string]time.Time{"a": at}}
	for _, c := range []struct {
		id   string
		t    time.Time
		want bool
	}{
		{"a", at.Add(-time.Second), true},
		{"a", at, true},
		{"a", time.Time{}, true},
		{"a", at.Add(time.Second), false},
		{"b", at, false},
	} {
		if got := o.CutRecord(c.id, c.t); got != c.want {
			t.Errorf("CutRecord(%q, %v) = %v, want %v", c.id, c.t, got, c.want)
		}
	}
}

func TestTimeMatches(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	day := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)

	if !(Options{}).TimeMatches(time.Time{}) {
		t.Error("unfiltered TimeMatches(zero) = false, want true")
	}
	if !(Options{}).TimeMatches(day) {
		t.Error("unfiltered TimeMatches(day) = false, want true")
	}

	sinceOpt := Options{Since: 10 * 24 * time.Hour, Now: now}
	if sinceOpt.TimeMatches(time.Time{}) {
		t.Error("Since TimeMatches(zero) = true, want false")
	}
	if sinceOpt.TimeMatches(now.Add(-11 * 24 * time.Hour)) {
		t.Error("Since matched older timestamp")
	}
	if !sinceOpt.TimeMatches(day) {
		t.Error("Since missed in-range timestamp")
	}

	windowOpt := Options{
		After:  time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC),
		Before: time.Date(2026, 10, 15, 23, 59, 59, 0, time.UTC),
	}
	if windowOpt.TimeMatches(time.Time{}) {
		t.Error("Before/After TimeMatches(zero) = true, want false")
	}
	if windowOpt.TimeMatches(time.Date(2026, 10, 4, 23, 0, 0, 0, time.UTC)) {
		t.Error("After matched earlier timestamp")
	}
	if windowOpt.TimeMatches(time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)) {
		t.Error("Before matched later timestamp")
	}
	if !windowOpt.TimeMatches(day) {
		t.Error("After/Before missed in-range timestamp")
	}

	beforeOnly := Options{Before: time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)}
	if beforeOnly.TimeMatches(time.Time{}) {
		t.Error("Before-only TimeMatches(zero) = true, want false")
	}
}
