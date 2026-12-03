//go:build unix

package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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
	mode := "ok"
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
				mu.Lock()
				curMode := mode
				mu.Unlock()

				switch curMode {
				case "rpc_error":
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","error":{"message":"daemon busy"}}` + "\n"))
					return
				case "bad_id":
					_, _ = c.Write([]byte(`{"id":"wrong-id","result":{"agents":[]}}` + "\n"))
					return
				case "hang":
					time.Sleep(400 * time.Millisecond)
					return
				}

				switch req.Method {
				case "agent.list":
					switch curMode {
					case "mismatch_harness":
						_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"agents":[{"agent":"","pane_id":" w5:pC ","agent_session":{"agent":"codex","kind":"id","value":"shared-id-1"}}]}}` + "\n"))
					case "fallback_session_agent":
						_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"agents":[{"agent":"","pane_id":" w5:pC ","agent_session":{"agent":"agy","kind":"id","value":"a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f"}}]}}` + "\n"))
					default:
						_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"agents":[{"agent":"agy","pane_id":" w5:pC ","agent_session":{"agent":"agy","kind":"id","value":"a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f"}}]}}` + "\n"))
					}
				case "agent.focus":
					mu.Lock()
					focusedTarget, _ = req.Params["target"].(string)
					mu.Unlock()
					if curMode == "focus_false" {
						_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"ok":false}}` + "\n"))
						return
					}
					_, _ = c.Write([]byte(`{"id":"` + req.ID + `","result":{"ok":true}}` + "\n"))
				}
			}(conn)
		}
	}()

	var spawned int
	var lastArgs []string
	launcher := &DesktopLauncher{
		lookPath: func(bin string, _ []string) (string, error) { return "/usr/bin/" + bin, nil },
		startCmd: func(cmd *exec.Cmd) (int, error) {
			spawned++
			lastArgs = append([]string(nil), cmd.Args...)
			return 9999, nil
		},
		environ:     func() []string { return []string{"PATH=/usr/bin"} },
		homeDir:     func() string { return "/tmp" },
		herdrSocket: func() string { return sockPath },
		goos:        "linux",
	}

	baseSpec := LaunchSpec{
		Harness: "antigravity",
		ID:      "swarm-a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f",
		ShortID: "a70dbb4b",
		Target:  "terminal",
		Argv:    []string{"agy", "-r", "a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f"},
	}

	// 1. Live match via agent_session.agent fallback + trimmed PaneID -> focuses w5:pC, 0 st spawns.
	mu.Lock()
	mode = "fallback_session_agent"
	mu.Unlock()
	resp, err := launcher.Launch(t.Context(), baseSpec)
	if err != nil {
		t.Fatalf("Launch failed: %v", err)
	}
	if spawned != 0 || resp.Action != "focused" || resp.PaneID != "w5:pC" || resp.Label != "focused Herdr pane" {
		t.Fatalf("expected trimmed Herdr focus with 0 spawns, got spawned=%d resp=%+v", spawned, resp)
	}
	mu.Lock()
	gotFocus := focusedTarget
	mu.Unlock()
	if gotFocus != "w5:pC" {
		t.Fatalf("focusedTarget = %q, want trimmed w5:pC", gotFocus)
	}

	// 2. target: "transmute" MUST NOT focus existing Herdr pane (always spawns st).
	mu.Lock()
	mode = "ok"
	focusedTarget = ""
	mu.Unlock()
	trResp, err := launcher.Launch(t.Context(), LaunchSpec{
		Harness: "antigravity",
		ID:      "a70dbb4b-5bb1-499e-b98e-c4ae3b8afe7f",
		ShortID: "a70dbb4b",
		Target:  "transmute",
		Argv:    []string{"agy", "-i", "seed"},
	})
	if err != nil || spawned != 1 || trResp.Action != "transmuted" || trResp.Target != "transmute" {
		t.Fatalf("transmute unexpectedly focused Herdr or failed: spawned=%d resp=%+v err=%v", spawned, trResp, err)
	}
	mu.Lock()
	if focusedTarget != "" {
		t.Fatalf("transmute called agent.focus(%q)", focusedTarget)
	}
	mu.Unlock()

	// 3. target: "bucket-lf" exempts lf from wrapthrone and sets bucket-lf label.
	lfResp, err := launcher.Launch(t.Context(), LaunchSpec{
		Harness: "gemini-web",
		ID:      "gem1",
		ShortID: "gem1",
		Target:  "bucket-lf",
		Argv:    []string{"lf", "/tmp"},
	})
	if err != nil || lfResp.Target != "bucket-lf" || lfResp.Label != "opened bucket in lf" {
		t.Fatalf("bucket-lf launch mismatch: resp=%+v err=%v", lfResp, err)
	}
	for _, a := range lastArgs {
		if strings.Contains(a, "wrapthrone") {
			t.Fatalf("bucket-lf wrapped lf in wrapthrone: %v", lastArgs)
		}
	}

	// 4. Negative fallbacks: RPC error, bad response ID, focus ok:false, harness mismatch, tight context deadline.
	for _, negMode := range []string{"rpc_error", "bad_id", "focus_false"} {
		mu.Lock()
		mode = negMode
		mu.Unlock()
		before := spawned
		r, lerr := launcher.Launch(t.Context(), baseSpec)
		if lerr != nil || r.Action != "spawned" || spawned != before+1 {
			t.Fatalf("mode %s should fall back to st: spawned=%d->%d resp=%+v err=%v", negMode, before, spawned, r, lerr)
		}
	}

	mu.Lock()
	mode = "mismatch_harness"
	mu.Unlock()
	before := spawned
	rMis, err := launcher.Launch(t.Context(), LaunchSpec{
		Harness: "claude",
		ID:      "shared-id-1",
		ShortID: "shared-i",
		Target:  "terminal",
		Argv:    []string{"claude", "--resume", "shared-id-1"},
	})
	if err != nil || rMis.Action != "spawned" || spawned != before+1 {
		t.Fatalf("harness mismatch should fall back to st: resp=%+v err=%v", rMis, err)
	}

	mu.Lock()
	mode = "hang"
	mu.Unlock()
	shortCtx, cancel := context.WithTimeout(t.Context(), 35*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	before = spawned
	rHang, err := launcher.Launch(shortCtx, baseSpec)
	if err != nil || rHang.Action != "spawned" || spawned != before+1 || time.Since(t0) > 250*time.Millisecond {
		t.Fatalf("clamped ctx deadline fallback failed: elapsed=%v resp=%+v err=%v", time.Since(t0), rHang, err)
	}

	// 5. Socket path discovery: ModeSocket check rejects regular file, honors real socket, honors off, handles dead socket.
	regFile := filepath.Join(t.TempDir(), "not-a-socket")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_HERDR_SOCK", regFile)
	if got := defaultHerdrSocketPath(); got != "" {
		t.Fatalf("defaultHerdrSocketPath accepted regular file: %q", got)
	}
	t.Setenv("DEJA_HERDR_SOCK", sockPath)
	if got := defaultHerdrSocketPath(); got != sockPath {
		t.Fatalf("defaultHerdrSocketPath = %q, want %q", got, sockPath)
	}
	t.Setenv("DEJA_HERDR_SOCK", "off")
	if got := defaultHerdrSocketPath(); got != "" {
		t.Fatalf("defaultHerdrSocketPath(off) = %q, want empty", got)
	}

	deadSock := filepath.Join(t.TempDir(), "dead.sock")
	deadLn, err := net.Listen("unix", deadSock)
	if err != nil {
		t.Fatal(err)
	}
	_ = deadLn.Close()
	launcher.herdrSocket = func() string { return deadSock }
	before = spawned
	if rDead, derr := launcher.Launch(t.Context(), baseSpec); derr != nil || rDead.Action != "spawned" || spawned != before+1 {
		t.Fatalf("dead socket fallback failed: resp=%+v err=%v", rDead, derr)
	}
}
