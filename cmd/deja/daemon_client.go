package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultDaemonAddr  = "127.0.0.1:8788"
	envDejaNoDaemon    = "DEJA_NO_DAEMON"
	envDejaDaemonAddr  = "DEJA_DAEMON_ADDR"
	headerDejaIndexDir = "X-Deja-Index-Dir"
	daemonDialTimeout  = 120 * time.Millisecond
	daemonCallTimeout  = 15 * time.Second
)

type daemonCLIRequest struct {
	Command  string   `json:"command"`
	Args     []string `json:"args"`
	CWD      string   `json:"cwd"`
	IndexDir string   `json:"index_dir"`
	Stdin    string   `json:"stdin,omitempty"`
}

type daemonCLIResponse struct {
	Stdout string `json:"stdout,omitempty"`
	Stderr string `json:"stderr,omitempty"`
	Error  string `json:"error,omitempty"`
}

// canonicalIndexDir normalizes an index directory path (clean, absolute,
// symlink-resolved when possible) so client and daemon compare the exact same
// physical index location and isolated sandboxes can never match a host daemon.
func canonicalIndexDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	dir = filepath.Clean(dir)
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(resolved)
	}
	// If the leaf directory does not exist yet, resolve its parent so symlinked
	// parents like /tmp -> /private/tmp still canonicalize identically.
	parent := filepath.Dir(dir)
	if parent != dir {
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			return filepath.Clean(filepath.Join(resolved, filepath.Base(dir)))
		}
	}
	return dir
}

func daemonAddr() string {
	if v := strings.TrimSpace(os.Getenv(envDejaDaemonAddr)); v != "" {
		return v
	}
	return defaultDaemonAddr
}

// daemonEnvOverrideActive reports whether process-local policy, client, or
// visibility override env vars are set that a shared warm daemon would not
// observe. Index location isolation is enforced separately via exact
// canonical X-Deja-Index-Dir verification on both server and client.
func daemonEnvOverrideActive() bool {
	for _, key := range []string{
		"DEJA_POLICY_FILE",
		"DEJA_STORES",
		"DEJA_EXCLUDE_HARNESSES",
		"DEJA_EXCLUDE_PROJECTS",
		"DEJA_NOW",
		"DEJA_CLIENT",
		"DEJA_CLIENT_TOKEN",
		"DEJA_SOURCE_INSTANCE",
		"DEJA_VAULT_PASSPHRASE",
		"DEJA_RECALL_GLOBAL",
		"DEJA_NO_AUTO_INDEX",
	} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

func daemonBypassedFor(command string, args []string) bool {
	if strings.TrimSpace(os.Getenv(envDejaNoDaemon)) == "1" {
		return true
	}
	if daemonEnvOverrideActive() {
		return true
	}
	if command == "blame" {
		for _, a := range args {
			if a == "--git-note" || a == "--attribution" {
				return true
			}
		}
	}
	return false
}

// tryDaemonCLI attempts to run a read-only CLI command through a running warm
// loopback daemon (`POST /cli`) when and only when:
//   - DEJA_NO_DAEMON != "1" and no process-specific override env vars are set
//   - the daemon's reported X-Deja-Index-Dir matches canonicalIndexDir(dir)
//     EXACTLY (enforcing strict sandbox isolation so tests/benchmarks never hit
//     a host daemon pointing at a different index).
//
// It uses an explicit http.Transport with Proxy: nil and a 120 ms dial timeout
// so ambient HTTP_PROXY settings never intercept loopback probes and an absent
// daemon falls back to local execution almost instantaneously.
func tryDaemonCLI(dir, cwd, command string, args []string, stdin string, stdout, stderr io.Writer) (bool, error) {
	if daemonBypassedFor(command, args) {
		return false, nil
	}
	wantDir := canonicalIndexDir(dir)
	if wantDir == "" {
		return false, nil
	}
	addr := daemonAddr()
	if !isLoopbackHost(hostFromHostPort(addr)) {
		return false, nil
	}

	payload, err := json.Marshal(daemonCLIRequest{
		Command:  command,
		Args:     args,
		CWD:      cwd,
		IndexDir: wantDir,
		Stdin:    stdin,
	})
	if err != nil {
		return false, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), daemonCallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/cli", bytes.NewReader(payload))
	if err != nil {
		return false, nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(headerDejaIndexDir, wantDir)
	if tok := strings.TrimSpace(os.Getenv("DEJA_MCP_TOKEN")); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	dialer := &net.Dialer{Timeout: daemonDialTimeout}
	tr := &http.Transport{
		Proxy:             nil,
		DialContext:       dialer.DialContext,
		DisableKeepAlives: true,
	}
	client := &http.Client{Transport: tr, Timeout: daemonCallTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return false, nil
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return false, nil
	}
	gotDir := canonicalIndexDir(resp.Header.Get(headerDejaIndexDir))
	if gotDir == "" || gotDir != wantDir {
		return false, nil
	}

	var res daemonCLIResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, mcpMaxFrame)).Decode(&res); err != nil {
		return false, nil
	}
	if res.Stderr != "" && stderr != nil {
		_, _ = io.WriteString(stderr, res.Stderr)
	}
	if res.Stdout != "" && stdout != nil {
		_, _ = io.WriteString(stdout, res.Stdout)
	}
	if res.Error != "" {
		return true, errors.New(res.Error)
	}
	return true, nil
}
