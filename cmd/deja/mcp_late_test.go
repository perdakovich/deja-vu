package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPLateLabelSupportsBatchQs(t *testing.T) {
	cases := []struct {
		params string
		want   string
	}{
		{
			params: `{"name":"deja","arguments":{"mode":"recall","qs":["wal","tide"]}}`,
			want:   `recall ["wal", "tide"]`,
		},
		{
			params: `{"name":"deja","arguments":{"mode":"recall","qs":["wal"]}}`,
			want:   `recall "wal"`,
		},
		{
			params: `{"name":"deja","arguments":{"mode":"recall","q":"primary","qs":["second","third"]}}`,
			want:   `recall ["primary", "second", "third"]`,
		},
		{
			params: `{"name":"deja","arguments":{"qs":["alpha","beta"]}}`,
			want:   `deja ["alpha", "beta"]`,
		},
		{
			params: `{"name":"deja","arguments":{"mode":"recall","qs":["","  "]}}`,
			want:   `recall`,
		},
	}
	for _, tc := range cases {
		if got := mcpLateLabel(rpcRequest{Params: json.RawMessage(tc.params)}); got != tc.want {
			t.Errorf("mcpLateLabel(%s) = %q, want %q", tc.params, got, tc.want)
		}
	}

	// Long batch list must remain bounded by clampEcho.
	longParams := `{"name":"deja","arguments":{"mode":"recall","qs":["` +
		strings.Repeat("alpha", 15) + `","` + strings.Repeat("beta", 15) + `","` + strings.Repeat("gamma", 15) + `"]}}`
	gotLong := mcpLateLabel(rpcRequest{Params: json.RawMessage(longParams)})
	if !strings.HasPrefix(gotLong, "recall [") || !strings.HasSuffix(gotLong, "]") {
		t.Fatalf("long qs label malformed: %q", gotLong)
	}
	if len([]rune(gotLong)) > 140 {
		t.Fatalf("long qs label too long (%d runes): %q", len([]rune(gotLong)), gotLong)
	}
}
