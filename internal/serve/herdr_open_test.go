//go:build unix

package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

func TestHerdrLivePaneFocusPrefersRunningPaneWithoutSpawningSt(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "herdr.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var focusedTarget string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req struct {
					ID     string         `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if err := json.Unmarshal(line, &req); err != nil {
					return
				}
				switch req.Method {
				case "agent.list":
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"agents":[{"agent":"agy","pane_id":"w5:pC","agent_session":{"agent":"agy","kind":"id","value":"a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f"}}]}}` + "\n"))
				case "agent.focus":
					mu.Lock()
					focusedTarget, _ = req.Params["target"].(string)
					mu.Unlock()
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"ok":true}}` + "\n"))
				}
			}(conn)
		}
	}()

	spawned := 0
	launcher := &DesktopLauncher{
		lookPath:    func(bin string, _ []string) (string, error) { return "/usr/bin/" + bin, nil },
		startCmd:    func(_ *exec.Cmd) (int, error) { spawned++; return 9999, nil },
		environ:     func() []string { return []string{"PATH=/usr/bin"} },
		homeDir:     func() string { return "/tmp" },
		herdrSocket: func() string { return sockPath },
		goos:        "linux",
	}

	resp, err := launcher.Launch(context.Background(), LaunchSpec{
		Harness: "antigravity",
		ID:      "swarm-a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f",
		ShortID: "a70dbb4b",
		Target:  "terminal",
		Argv:    []string{"agy", "-r", "a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f"},
	})
	if err != nil {
		t.Fatalf("Launch failed: %v", err)
	}
	if spawned != 0 {
		t.Fatalf("expected 0 st spawns when Herdr pane matched, got %d", spawned)
	}
	if resp.Action != "focused" || resp.PaneID != "w5:pC" || resp.Label != "focused Herdr pane" {
		t.Fatalf("unexpected focus response: %+v", resp)
	}
	mu.Lock()
	gotFocus := focusedTarget
	mu.Unlock()
	if gotFocus != "w5:pC" {
		t.Fatalf("focusedTarget = %q, want w5:pC", gotFocus)
	}
}
