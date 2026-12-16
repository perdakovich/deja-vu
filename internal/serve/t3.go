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
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/proc"
	"github.com/vshulcz/deja-vu/internal/sources"
)

const (
	envDejaT3Home           = "DEJA_T3_HOME"
	envT3CodeHome           = "T3CODE_HOME"
	envDejaT3StateDB        = "DEJA_T3_STATE_DB"
	envDejaT3Bin            = "DEJA_T3_BIN"
	envDejaT3DefaultProject = "DEJA_T3_DEFAULT_PROJECT"
	envDejaT3Provider       = "DEJA_T3_PROVIDER"
	envDejaT3Model          = "DEJA_T3_MODEL"

	t3LaunchTimeout = 30 * time.Second
)

var (
	t3ThreadIDPattern   = regexp.MustCompile(`^[A-Za-z0-9._:@%-]+$`)
	t3OptionKeyPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

type t3ProjectsCache struct {
	mu       sync.Mutex
	path     string
	stamp    string
	homeKey  string
	t3Key    string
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

func hasUnsafeControlRune(s string) bool {
	for _, r := range s {
		if r == 0 || r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return true
		}
		if (r >= 0x200b && r <= 0x200f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) || r == 0xfeff {
			return true
		}
	}
	return false
}

func validateT3FlagToken(field, raw string, allowSpaces bool) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	if hasUnsafeControlRune(v) {
		return "", fmt.Errorf("invalid %s: control characters are not allowed", field)
	}
	if strings.HasPrefix(v, "-") {
		return "", fmt.Errorf("invalid %s: value must not start with '-'", field)
	}
	if !allowSpaces {
		for _, r := range v {
			if unicode.IsSpace(r) {
				return "", fmt.Errorf("invalid %s: whitespace is not allowed", field)
			}
		}
	}
	return v, nil
}

func validateT3Option(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	if hasUnsafeControlRune(v) {
		return "", errors.New("invalid t3 option: control characters are not allowed")
	}
	k, val, ok := strings.Cut(v, "=")
	k = strings.TrimSpace(k)
	val = strings.TrimSpace(val)
	if !ok || k == "" || val == "" || !t3OptionKeyPattern.MatchString(k) {
		return "", fmt.Errorf("invalid t3 option %q (want key=value)", raw)
	}
	return k + "=" + val, nil
}

func validateT3LaunchRequestFields(t3Project, worktree, branch, provider, modelSlug, title string, options []string) error {
	if _, err := validateT3FlagToken("t3_project", t3Project, true); err != nil {
		return err
	}
	if _, err := validateT3FlagToken("t3_worktree", worktree, false); err != nil {
		return err
	}
	if _, err := validateT3FlagToken("t3_branch", branch, false); err != nil {
		return err
	}
	if _, err := validateT3FlagToken("t3_provider", provider, false); err != nil {
		return err
	}
	if _, err := validateT3FlagToken("t3_model", modelSlug, false); err != nil {
		return err
	}
	if t := strings.TrimSpace(title); t != "" && hasUnsafeControlRune(t) {
		return errors.New("invalid t3_title: control characters are not allowed")
	}
	for _, opt := range options {
		if _, err := validateT3Option(opt); err != nil {
			return err
		}
	}
	return nil
}

func sanitizeT3Title(raw string) string {
	clean := clipRunes(safeLine(raw), 96)
	if strings.HasPrefix(clean, "-") {
		clean = " " + clean
	}
	return clean
}

func filterT3ProjectsByPolicy(projects []T3Project) []T3Project {
	if len(projects) == 0 {
		return projects
	}
	pol := policy.Load()
	dirCache := make(map[string]string, len(projects))
	out := make([]T3Project, 0, len(projects))
	for _, p := range projects {
		title := strings.TrimSpace(p.Title)
		if !p.IsUmbrella && !p.IsScratch {
			if title != "" && (sources.ExcludedProject(title) || !pol.Allows(policy.ActivationSearch, title)) {
				continue
			}
		}
		if root := strings.TrimSpace(p.WorkspaceRoot); root != "" && !p.IsUmbrella && !p.IsScratch {
			if isTransmutePathBlocked(pol, title, root, dirCache) {
				continue
			}
		}
		out = append(out, p)
	}
	return out
}

func (c *t3ProjectsCache) load(dbPath, home, t3Home string) []T3Project {
	stamp, ok := sources.T3StateStamp(dbPath)
	if !ok {
		return nil
	}
	canonHome := canonicalDirPath(home)
	canonT3Home := canonicalDirPath(t3Home)

	c.mu.Lock()
	if c.path == dbPath && c.stamp == stamp && c.homeKey == canonHome && c.t3Key == canonT3Home {
		out := make([]T3Project, len(c.projects))
		copy(out, c.projects)
		c.mu.Unlock()
		return out
	}
	var fallback []T3Project
	if c.path == dbPath && c.homeKey == canonHome && c.t3Key == canonT3Home && len(c.projects) > 0 {
		fallback = make([]T3Project, len(c.projects))
		copy(fallback, c.projects)
	}
	c.mu.Unlock()

	// Run read-only SQLite subprocess outside c.mu so concurrent callers never stall.
	rows, err := sources.ReadT3Projects(dbPath)
	if err != nil {
		return fallback
	}

	t3Scratch := ""
	if canonT3Home != "" {
		t3Scratch = canonicalDirPath(filepath.Join(canonT3Home, "scratch"))
	} else if canonHome != "" {
		t3Scratch = canonicalDirPath(filepath.Join(canonHome, ".t3", "scratch"))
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
			ID:              id,
			Title:           title,
			WorkspaceRoot:   root,
			HasDefaultModel: strings.TrimSpace(r.DefaultModelSelection) != "",
			IsUmbrella:      isUmbrella,
			IsScratch:       isScratch,
		})
	}

	c.mu.Lock()
	c.path = dbPath
	c.stamp = stamp
	c.homeKey = canonHome
	c.t3Key = canonT3Home
	c.projects = projects
	out := make([]T3Project, len(projects))
	copy(out, projects)
	c.mu.Unlock()
	return out
}

// ListT3Projects reads registered projects from T3 Code's local statev2.sqlite
// read-only, filters them through the active policy/exclusion rules, and
// reports whether the `t3` CLI is available on this host.
func ListT3Projects() T3ProjectsResponse {
	home, _ := os.UserHomeDir()
	env := SanitizeDesktopEnv(os.Environ())
	return listT3ProjectsWith(env, home, lookPathInEnv)
}

func listT3ProjectsWith(env []string, home string, lookPath func(string, []string) (string, error)) T3ProjectsResponse {
	_, binErr := resolveT3Binary(env, home, lookPath)
	dbPath := t3StateDBPath(env, home)
	t3Home := t3HomeDir(env, home)
	projects := filterT3ProjectsByPolicy(defaultT3ProjectsCache.load(dbPath, home, t3Home))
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

func resolveT3ProjectArg(projects []T3Project, explicit, workDir, sessionProject, envDefault, home string, restrictToRegistered bool) (projectArg string, matched T3Project, err error) {
	// 1. Explicit override (--t3-project or UI selector).
	if exp := strings.TrimSpace(explicit); exp != "" {
		if _, verr := validateT3FlagToken("t3_project", exp, true); verr != nil {
			return "", T3Project{}, verr
		}
		if p, ok := matchT3Project(projects, exp); ok {
			return p.ID, p, nil
		}
		if restrictToRegistered {
			return "", T3Project{}, fmt.Errorf("unknown T3 project %q", exp)
		}
		if filepath.IsAbs(exp) {
			if fi, serr := os.Stat(exp); serr == nil && fi.IsDir() {
				cleanDir := filepath.Clean(exp)
				pol := policy.Load()
				if isTransmutePathBlocked(pol, filepath.Base(cleanDir), cleanDir, make(map[string]string, 2)) {
					return "", T3Project{}, fmt.Errorf("T3 project directory %q is withheld by policy", exp)
				}
				return cleanDir, T3Project{Title: filepath.Base(cleanDir), WorkspaceRoot: cleanDir}, nil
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

func pickRecentT3ModelSelection(rows []sources.T3ModelSelectionRow, projectID string) (string, string) {
	if len(rows) == 0 {
		return "", ""
	}
	isOrch := func(m string) bool {
		return strings.Contains(strings.ToLower(m), "orchestrator")
	}
	type cand struct {
		prov      string
		model     string
		sameProj  bool
		isUser    bool
		notOrch   bool
	}
	valid := make([]cand, 0, len(rows))
	for _, r := range rows {
		prov, perr := validateT3FlagToken("t3_provider", r.Provider, false)
		mod, merr := validateT3FlagToken("t3_model", r.Model, false)
		if perr != nil || merr != nil || prov == "" || mod == "" {
			continue
		}
		valid = append(valid, cand{
			prov:     prov,
			model:    mod,
			sameProj: projectID != "" && strings.EqualFold(strings.TrimSpace(r.ProjectID), projectID),
			isUser:   strings.EqualFold(strings.TrimSpace(r.CreatedBy), "user"),
			notOrch:  !isOrch(mod),
		})
	}
	if len(valid) == 0 {
		return "", ""
	}
	match := func(pred func(cand) bool) (string, string, bool) {
		for _, c := range valid {
			if pred(c) {
				return c.prov, c.model, true
			}
		}
		return "", "", false
	}
	for _, pred := range []func(cand) bool{
		func(c cand) bool { return c.sameProj && c.isUser && c.notOrch },
		func(c cand) bool { return c.sameProj && c.notOrch },
		func(c cand) bool { return c.isUser && c.notOrch },
		func(c cand) bool { return c.notOrch },
		func(c cand) bool { return c.sameProj },
		func(c cand) bool { return true },
	} {
		if p, m, ok := match(pred); ok {
			return p, m
		}
	}
	return "", ""
}

func resolveT3ModelSelection(cleanEnv []string, dbPath string, matchedProj T3Project, explicitProv, explicitModel string) (string, string) {
	prov, _ := validateT3FlagToken("t3_provider", explicitProv, false)
	mod, _ := validateT3FlagToken("t3_model", explicitModel, false)
	if prov != "" || mod != "" {
		return prov, mod
	}
	envProv, perr := validateT3FlagToken("t3_provider", envValue(cleanEnv, envDejaT3Provider), false)
	envMod, merr := validateT3FlagToken("t3_model", envValue(cleanEnv, envDejaT3Model), false)
	if perr == nil && merr == nil && envProv != "" && envMod != "" {
		return envProv, envMod
	}
	if matchedProj.HasDefaultModel {
		return "", ""
	}
	rows, err := sources.ReadT3RecentModelSelections(dbPath)
	if err != nil {
		return "", ""
	}
	return pickRecentT3ModelSelection(rows, matchedProj.ID)
}

func buildT3DeepLink(envID, threadID string) string {
	envID = strings.TrimSpace(envID)
	threadID = strings.TrimSpace(threadID)
	if envID == "" || threadID == "" {
		return ""
	}
	if !safeIDPattern.MatchString(envID) || !t3ThreadIDPattern.MatchString(threadID) {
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
	if err := validateT3LaunchRequestFields(spec.T3Project, spec.T3Worktree, spec.T3Branch, spec.T3Provider, spec.T3Model, spec.Title, spec.T3Options); err != nil {
		return OpenResponse{}, err
	}

	cleanEnv := SanitizeDesktopEnv(l.environ())
	home := strings.TrimSpace(l.homeDir())

	t3Bin, err := resolveT3Binary(cleanEnv, home, l.lookPath)
	if err != nil {
		return OpenResponse{}, err
	}

	t3Home := t3HomeDir(cleanEnv, home)
	dbPath := t3StateDBPath(cleanEnv, home)
	projects := filterT3ProjectsByPolicy(defaultT3ProjectsCache.load(dbPath, home, t3Home))
	envDefault := strings.TrimSpace(envValue(cleanEnv, envDejaT3DefaultProject))
	projectArg, matchedProj, err := resolveT3ProjectArg(projects, spec.T3Project, spec.WorkDir, spec.Project, envDefault, home, spec.RestrictT3ToRegistered)
	if err != nil {
		return OpenResponse{}, err
	}
	if _, verr := validateT3FlagToken("project", projectArg, true); verr != nil {
		return OpenResponse{}, verr
	}

	args := []string{"thread", "start", "--json"}
	if customHome := strings.TrimSpace(envValue(cleanEnv, envDejaT3Home)); customHome != "" {
		args = append(args, "--base-dir="+filepath.Clean(customHome))
	}
	if cleanTitle := sanitizeT3Title(spec.Title); cleanTitle != "" {
		args = append(args, "--title="+cleanTitle)
	}
	if !spec.ExplicitTitle {
		args = append(args, "--generate-title")
	}
	if wt, _ := validateT3FlagToken("t3_worktree", spec.T3Worktree, false); wt != "" {
		args = append(args, "--worktree="+wt)
	}
	if br, _ := validateT3FlagToken("t3_branch", spec.T3Branch, false); br != "" {
		args = append(args, "--branch="+br)
	}
	prov, mod := resolveT3ModelSelection(cleanEnv, dbPath, matchedProj, spec.T3Provider, spec.T3Model)
	if prov != "" {
		args = append(args, "--provider="+prov)
	}
	if mod != "" {
		args = append(args, "--model="+mod)
	}
	for _, rawOpt := range spec.T3Options {
		if opt, _ := validateT3Option(rawOpt); opt != "" {
			args = append(args, "--option="+opt)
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
