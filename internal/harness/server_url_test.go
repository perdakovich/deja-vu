package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONMCPSpecPreservesStreamableHTTPServerURL(t *testing.T) {
	t.Run("json_preserves_serverUrl_and_unwires_cleanly", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "mcp_config.json")
		initial := `{
  "mcpServers": {
    "deja": {
      "serverUrl": "http://127.0.0.1:8788/mcp",
      "headers": {
        "X-Custom": "1"
      }
    }
  }
}
`
		if err := os.WriteFile(p, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		spec := &JSONMCPSpec{
			HarnessName: "antigravity",
			Path:        p,
			BlockKey:    "mcpServers",
			EntryKey:    "deja",
			Entry:       map[string]any{"command": "/usr/local/bin/deja", "args": []string{"mcp"}},
		}
		wres, err := spec.Wire()
		if err != nil {
			t.Fatalf("Wire: %v", err)
		}
		if !wres.PreservedServerURL {
			t.Fatalf("PreservedServerURL = false, want true")
		}
		if wres.Action != ActionUnchanged {
			t.Fatalf("Action = %q, want %q", wres.Action, ActionUnchanged)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Servers map[string]map[string]any `json:"mcpServers"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		entry := doc.Servers["deja"]
		if entry["serverUrl"] != "http://127.0.0.1:8788/mcp" {
			t.Fatalf("serverUrl clobbered: %+v", entry)
		}
		if _, hasCmd := entry["command"]; hasCmd {
			t.Fatalf("stdio command injected onto serverUrl entry: %+v", entry)
		}
		if _, hasArgs := entry["args"]; hasArgs {
			t.Fatalf("stdio args injected onto serverUrl entry: %+v", entry)
		}

		pres, err := spec.Probe()
		if err != nil {
			t.Fatalf("Probe: %v", err)
		}
		if !pres.Wired {
			t.Fatalf("Probe.Wired = false for serverUrl entry")
		}

		ures, err := spec.Unwire()
		if err != nil {
			t.Fatalf("Unwire: %v", err)
		}
		if ures.Action != ActionUpdated {
			t.Fatalf("Unwire Action = %q, want updated", ures.Action)
		}
		after, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(after), "serverUrl") {
			t.Fatalf("deja serverUrl entry survived Unwire: %s", after)
		}
	})

	t.Run("jsonc_preserves_https_serverUrl_and_disabled_flag", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "mcp_config.jsonc")
		initial := `{
  // Streamable HTTP daemon
  "mcpServers": {
    "deja": {
      "serverUrl": "https://deja.internal/mcp",
      "disabled": true
    }
  }
}
`
		if err := os.WriteFile(p, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		spec := &JSONMCPSpec{
			HarnessName: "antigravity",
			Path:        p,
			BlockKey:    "mcpServers",
			EntryKey:    "deja",
			Entry:       map[string]any{"command": "/bin/deja", "args": []string{"mcp"}},
		}
		wres, err := spec.Wire()
		if err != nil {
			t.Fatalf("Wire(jsonc): %v", err)
		}
		if !wres.PreservedServerURL || !wres.PreservedDisabled {
			t.Fatalf("got PreservedServerURL=%v PreservedDisabled=%v, want true/true", wres.PreservedServerURL, wres.PreservedDisabled)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "https://deja.internal/mcp") || strings.Contains(string(raw), "/bin/deja") {
			t.Fatalf("JSONC serverUrl was overwritten: %s", raw)
		}
	})
}
