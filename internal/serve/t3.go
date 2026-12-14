package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vshulcz/deja-vu/internal/proc"
	"github.com/vshulcz/deja-vu/internal/sources"
)

const (
	envDejaT3Home           = "DEJA_T3_HOME"
	envT3CodeHome           = "T3CODE_HOME"
	envDejaT3StateDB        = "DEJA_T3_STATE_DB"
	envDejaT3Bin            = "DEJA_T3_BIN"
	envDejaT3DefaultProject = "DEJA_T3_DEFAULT_PROJECT"

	t3LaunchTimeout = 30 * time.Second
)

type t3ProjectsCache struct {
	mu       sync.Mutex
	path     string
	stamp    string
	projects []T3Project
}

var defaultT3ProjectsCache t3ProjectsCache

func t3HomeDir(env []string, home string) string {
	for _, key := range []string{envDejaT3Home, envT3CodeHome} {
		if v := strings.TrimSpace(envValue(env, key)); v != "" {
			return filepath.Clean(v)
		}
	}
	if home == "" {
		home = strings.TrimSpace(envValue(env, "HOME"))
	}
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = strings.TrimSpace(h)
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(home), ".t3")
}

func t3StateDBPath(env []string, home string) string {
	if custom := strings.TrimSpace(envValue(env, envDejaT3StateDB)); custom != "" {
		return filepath.Clean(custom)
	}
	t3Home := t3HomeDir(env, home)
	if t3Home == "" {
		return ""
	}
	return filepath.Join(t3Home, "userdata", "statev2.sqlite")
}

func t3EnvironmentID(env []string, home string) string {
	t3Home := t3HomeDir(env, home)
	if t3Home == "" {
		return ""
	}
	p := filepath.Join(t3Home, "userdata", "environment-id")
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(raw))
	if id == "" || !safeIDPattern.MatchString(id) {
		return ""
	}
	return id
}

func resolveT3Binary(env []string, home string, lookPath func(string, []string) (string, error)) (string, error) {
	if raw := strings.TrimSpace(envValue(env, envDejaT3Bin)); raw != "" {
		if isDisabledOpenSetting(raw) {
			return "", errors.New("t3 launcher disabled via DEJA_T3_BIN")
		}
		if lookPath != nil {
			if resolved, err := lookPath(raw, env); err == nil && resolved != "" {
				return resolved, nil
			}
		}
		if isExecutableFile(raw) {
			return raw, nil
		}
		return "", fmt.Errorf("t3 binary %q not executable", raw)
	}
	if lookPath != nil {
		if resolved, err := lookPath("t3", env); err == nil && resolved != "" {
			return resolved, nil
		}
	}
	if t3Home := t3HomeDir(env, home); t3Home != "" {
		cand := filepath.Join(t3Home, "bin", "t3")
		if isExecutableFile(cand) {
			return cand, nil
		}
	}
	if home != "" {
		cand := filepath.Join(home, ".local", "bin", "t3")
		if isExecutableFile(cand) {
			return cand, nil
		}
	}
	return "", errors.New("t3 CLI not found in PATH (install T3 Code or set DEJA_T3_BIN)")
}

func canonicalDirPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	clean := filepath.Clean(trimmed)
	if rp, err := filepath.EvalSymlinks(clean); err == nil && rp != "" {
		return filepath.Clean(rp)
	}
	return clean
}

func (c *t3ProjectsCache) load(dbPath, home string) []T3Project {
	stamp, ok := sources.T3StateStamp(dbPath)
	if !ok {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.path == dbPath && c.stamp == stamp {
		out := make([]T3Project, len(c.projects))
		copy(out, c.projects)
		return out
	}

	rows, err := sources.ReadT3Projects(dbPath)
	if err != nil {
		return nil
	}
	canonHome := canonicalDirPath(home)
	t3Scratch := ""
	if home != "" {
		t3Scratch = canonicalDirPath(filepath.Join(home, ".t3", "scratch"))
	}

	projects := make([]T3Project, 0, len(rows))
	for _, r := range rows {
		id := strings.TrimSpace(r.ID)
		if id == "" {
			continue
		}
		title := strings.TrimSpace(r.Title)
		root := strings.TrimSpace(r.WorkspaceRoot)
		canonRoot := canonicalDirPath(root)
		isUmbrella := canonHome != "" && canonRoot != "" && canonRoot == canonHome
		isScratch := strings.EqualFold(title, "No project") ||
			(t3Scratch != "" && canonRoot != "" && canonRoot == t3Scratch) ||
			strings.HasSuffix(filepath.ToSlash(strings.ToLower(canonRoot)), "/.t3/scratch")
		projects = append(projects, T3Project{
			ID:            id,
			Title:         title,
			WorkspaceRoot: root,
			IsUmbrella:    isUmbrella,
			IsScratch:     isScratch,
		})
	}
	c.path = dbPath
	c.stamp = stamp
	c.projects = projects

	out := make([]T3Project, len(projects))
	copy(out, projects)
	return out
}

// ListT3Projects reads registered projects from T3 Code's local statev2.sqlite
// read-only and reports whether the `t3` CLI is available on this host.
func ListT3Projects() T3ProjectsResponse {
	home, _ := os.UserHomeDir()
	env := SanitizeDesktopEnv(os.Environ())
	return listT3ProjectsWith(env, home, lookPathInEnv)
}

func listT3ProjectsWith(env []string, home string, lookPath func(string, []string) (string, error)) T3ProjectsResponse {
	_, binErr := resolveT3Binary(env, home, lookPath)
	dbPath := t3StateDBPath(env, home)
	projects := defaultT3ProjectsCache.load(dbPath, home)
	if projects == nil {
		projects = []T3Project{}
	}
	envID := t3EnvironmentID(env, home)
	defaultProj, _ := pickDefaultT3Project(projects, strings.TrimSpace(envValue(env, envDejaT3DefaultProject)))
	return T3ProjectsResponse{
		Available:        binErr == nil,
		EnvironmentID:    envID,
		DefaultProjectID: defaultProj.ID,
		Projects:         projects,
	}
}

func pickDefaultT3Project(projects []T3Project, envDefault string) (T3Project, bool) {
	if envDefault != "" {
		if p, ok := matchT3Project(projects, envDefault); ok {
			return p, true
		}
	}
	// Prefer the user's umbrella project (e.g. `huuh` -> $HOME, which carries the
	// clean topics-* mounts & $topic skill) so project-less .crv research threads
	// land in a first-class workspace rather than an isolated empty scratch folder.
	for _, p := range projects {
		if p.IsUmbrella {
			return p, true
		}
	}
	for _, p := range projects {
		if p.IsScratch {
			return p, true
		}
	}
	if len(projects) > 0 {
		return projects[0], true
	}
	return T3Project{}, false
}

func matchT3Project(projects []T3Project, query string) (T3Project, bool) {
	q := strings.TrimSpace(query)
	if q == "" {
		return T3Project{}, false
	}
	for _, p := range projects {
		if p.ID == q {
			return p, true
		}
	}
	for _, p := range projects {
		if strings.EqualFold(strings.TrimSpace(p.Title), q) {
			return p, true
		}
	}
	canonQ := canonicalDirPath(q)
	if canonQ != "" {
		for _, p := range projects {
			if p.WorkspaceRoot != "" && canonicalDirPath(p.WorkspaceRoot) == canonQ {
				return p, true
			}
		}
	}
	return T3Project{}, false
}

func resolveT3ProjectArg(projects []T3Project, explicit, workDir, sessionProject, envDefault, home string) (projectArg string, matched T3Project, err error) {
	// 1. Explicit override (--t3-project or UI selector).
	if exp := strings.TrimSpace(explicit); exp != "" {
		if p, ok := matchT3Project(projects, exp); ok {
			return p.ID, p, nil
		}
		if filepath.IsAbs(exp) {
			if fi, serr := os.Stat(exp); serr == nil && fi.IsDir() {
				return filepath.Clean(exp), T3Project{Title: filepath.Base(exp), WorkspaceRoot: filepath.Clean(exp)}, nil
			}
		}
		if len(projects) > 0 {
			names := make([]string, 0, len(projects))
			for _, p := range projects {
				if p.Title != "" {
					names = append(names, p.Title)
				} else {
					names = append(names, p.ID)
				}
			}
			return "", T3Project{}, fmt.Errorf("unknown T3 project %q (registered: %s)", exp, strings.Join(names, ", "))
		}
		return exp, T3Project{Title: exp}, nil
	}

	// 2. Match coding session WorkDir against registered non-umbrella repo roots (deepest match wins).
	if wd := canonicalDirPath(workDir); wd != "" {
		var best T3Project
		bestLen := -1
		for _, p := range projects {
			if p.IsUmbrella || p.IsScratch || p.WorkspaceRoot == "" {
				continue
			}
			root := canonicalDirPath(p.WorkspaceRoot)
			if root == "" {
				continue
			}
			if wd == root || strings.HasPrefix(wd, root+string(filepath.Separator)) {
				if len(root) > bestLen {
					best = p
					bestLen = len(root)
				}
			}
		}
		if bestLen >= 0 {
			return best.ID, best, nil
		}
		// Match worktree paths like ~/.t3/worktrees/<repo>/... against project title.
		slashed := filepath.ToSlash(wd)
		if _, after, ok := strings.Cut(slashed, "/.t3/worktrees/"); ok {
			if repoName, _, _ := strings.Cut(after, "/"); repoName != "" {
				if p, found := matchT3Project(projects, repoName); found && !p.IsUmbrella && !p.IsScratch {
					return p.ID, p, nil
				}
			}
		}
	}

	// 3. Match session Project label against registered non-umbrella repo titles.
	if sp := strings.TrimSpace(sessionProject); sp != "" {
		cand := sp
		if strings.ContainsAny(cand, `/\`) {
			cand = filepath.Base(filepath.ToSlash(cand))
		}
		if p, ok := matchT3Project(projects, cand); ok && !p.IsUmbrella && !p.IsScratch {
			return p.ID, p, nil
		}
	}

	// 4. Default project: DEJA_T3_DEFAULT_PROJECT -> umbrella ($HOME / huuh) -> scratch (No project).
	if p, ok := pickDefaultT3Project(projects, envDefault); ok {
		return p.ID, p, nil
	}
	if wd := strings.TrimSpace(workDir); wd != "" {
		return wd, T3Project{Title: filepath.Base(wd), WorkspaceRoot: wd}, nil
	}
	if h := strings.TrimSpace(home); h != "" {
		return h, T3Project{Title: filepath.Base(h), WorkspaceRoot: h}, nil
	}
	return ".", T3Project{}, nil
}

type t3StartJSON struct {
	ThreadID  string `json:"threadId"`
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Title     string `json:"title"`
	Link      string `json:"link"`
	Thread    *struct {
		ThreadID  string `json:"threadId"`
		ID        string `json:"id"`
		ProjectID string `json:"projectId"`
		Title     string `json:"title"`
		Link      string `json:"link"`
	} `json:"thread"`
}

func parseT3StartOutput(raw []byte) (threadID, projectID, webLink, title string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", "", "", ""
	}
	var parsed t3StartJSON
	if err := json.Unmarshal(trimmed, &parsed); err == nil {
		threadID = strings.TrimSpace(parsed.ThreadID)
		if threadID == "" {
			threadID = strings.TrimSpace(parsed.ID)
		}
		projectID = strings.TrimSpace(parsed.ProjectID)
		webLink = strings.TrimSpace(parsed.Link)
		title = strings.TrimSpace(parsed.Title)
		if parsed.Thread != nil {
			if threadID == "" {
				threadID = strings.TrimSpace(parsed.Thread.ThreadID)
			}
			if threadID == "" {
				threadID = strings.TrimSpace(parsed.Thread.ID)
			}
			if projectID == "" {
				projectID = strings.TrimSpace(parsed.Thread.ProjectID)
			}
			if webLink == "" {
				webLink = strings.TrimSpace(parsed.Thread.Link)
			}
			if title == "" {
				title = strings.TrimSpace(parsed.Thread.Title)
			}
		}
		return threadID, projectID, webLink, title
	}
	// Plain-text fallback: `t3 thread start` prints the thread id on the last non-empty line.
	lines := strings.Split(string(trimmed), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		cand := strings.TrimSpace(lines[i])
		if cand == "" {
			continue
		}
		if fields := strings.Fields(cand); len(fields) > 0 {
			return fields[len(fields)-1], "", "", ""
		}
	}
	return "", "", "", ""
}

func buildT3DeepLink(envID, threadID string) string {
	envID = strings.TrimSpace(envID)
	threadID = strings.TrimSpace(threadID)
	if envID == "" || threadID == "" {
		return ""
	}
	return fmt.Sprintf("t3-thread://v2/%s/%s", envID, threadID)
}

func (l *DesktopLauncher) launchT3(ctx context.Context, spec LaunchSpec) (OpenResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(spec.Seed) == "" {
		return OpenResponse{}, errors.New("empty transmute seed for T3 launch")
	}
	cleanEnv := SanitizeDesktopEnv(l.environ())
	home := strings.TrimSpace(l.homeDir())

	t3Bin, err := resolveT3Binary(cleanEnv, home, l.lookPath)
	if err != nil {
		return OpenResponse{}, err
	}

	dbPath := t3StateDBPath(cleanEnv, home)
	projects := defaultT3ProjectsCache.load(dbPath, home)
	envDefault := strings.TrimSpace(envValue(cleanEnv, envDejaT3DefaultProject))
	projectArg, matchedProj, err := resolveT3ProjectArg(projects, spec.T3Project, spec.WorkDir, spec.Project, envDefault, home)
	if err != nil {
		return OpenResponse{}, err
	}

	args := []string{"thread", "start", "--json"}
	if customHome := strings.TrimSpace(envValue(cleanEnv, envDejaT3Home)); customHome != "" {
		args = append(args, "--base-dir", filepath.Clean(customHome))
	}
	cleanTitle := clipRunes(safeLine(spec.Title), 96)
	if cleanTitle != "" {
		args = append(args, "--title", cleanTitle)
	}
	if !spec.ExplicitTitle {
		args = append(args, "--generate-title")
	}
	if wt := strings.TrimSpace(spec.T3Worktree); wt != "" {
		args = append(args, "--worktree", wt)
	}
	if br := strings.TrimSpace(spec.T3Branch); br != "" {
		args = append(args, "--branch", br)
	}
	if prov := strings.TrimSpace(spec.T3Provider); prov != "" {
		args = append(args, "--provider", prov)
	}
	if mod := strings.TrimSpace(spec.T3Model); mod != "" {
		args = append(args, "--model", mod)
	}
	for _, opt := range spec.T3Options {
		if trimmed := strings.TrimSpace(opt); trimmed != "" {
			args = append(args, "--option", trimmed)
		}
	}
	args = append(args, projectArg, "-")

	runCtx, cancel := context.WithTimeout(ctx, t3LaunchTimeout)
	defer cancel()

	var stdout, stderr []byte
	if l.runT3 != nil {
		stdout, stderr, err = l.runT3(runCtx, t3Bin, args, spec.Seed, cleanEnv)
	} else {
		cmd := proc.CommandContext(runCtx, t3Bin, args...)
		cmd.Env = cleanEnv
		cmd.Stdin = strings.NewReader(spec.Seed)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err = cmd.Run()
		stdout = outBuf.Bytes()
		stderr = errBuf.Bytes()
	}
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(stdout))
		}
		if msg != "" {
			return OpenResponse{}, fmt.Errorf("t3 thread start failed: %s", clipRunes(safeLine(msg), 240))
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return OpenResponse{}, fmt.Errorf("t3 thread start exited %d", exitErr.ExitCode())
		}
		return OpenResponse{}, fmt.Errorf("t3 thread start: %w", err)
	}

	threadID, projectID, webLink, _ := parseT3StartOutput(stdout)
	if projectID == "" {
		projectID = matchedProj.ID
	}
	projLabel := strings.TrimSpace(matchedProj.Title)
	if projLabel == "" {
		projLabel = filepath.Base(projectArg)
	}
	envID := t3EnvironmentID(cleanEnv, home)
	t3Link := buildT3DeepLink(envID, threadID)

	label := "started in T3"
	if projLabel != "" && projLabel != "." {
		label = "started in T3 (" + projLabel + ")"
	}
	respWebURL := spec.WebURL
	if IsSafeHTTPURL(webLink) {
		respWebURL = webLink
	}
	return OpenResponse{
		OK:           true,
		Action:       "transmuted",
		Target:       "t3",
		Label:        label,
		Harness:      spec.Harness,
		ID:           spec.ID,
		ShortID:      spec.ShortID,
		ThreadID:     threadID,
		ProjectID:    projectID,
		ProjectTitle: projLabel,
		T3Link:       t3Link,
		SpinePath:    spec.SpinePath,
		PointerPath:  spec.PointerPath,
		URI:          spec.URI,
		WebURL:       respWebURL,
		Count:        spec.Count,
	}, nil
}
