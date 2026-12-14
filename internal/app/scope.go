package app

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
)

// QueryScopeInput describes raw caller inputs used to resolve project, harness,
// and live-session exclusions consistently across CLI and MCP read paths.
type QueryScopeInput struct {
	IndexDir           string
	CWD                string
	Project            string
	Harness            string
	AllProjects        bool
	RespectGlobalEnv   bool
	IncludeLiveLineage bool
	LiveLineageCut     func(indexDir string) (map[string]bool, map[string]time.Time)
	Activation         string
}

// QueryScope holds a normalized project, harness, and live-session filter.
type QueryScope struct {
	CWD             string
	ProjectDir      string
	ExplicitProject string
	Harness         string
	Activation      string
	Projects        []string
	ExcludeIDs      map[string]bool
	ExcludeUpTo     map[string]time.Time
	Global          bool
}

func appendUniqueScopeProject(dst []string, items ...string) []string {
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" || slices.Contains(dst, item) {
			continue
		}
		dst = append(dst, item)
	}
	return dst
}

func hasWindowsDrivePrefix(s string) bool {
	if len(s) < 3 {
		return false
	}
	c := s[0]
	isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	return isAlpha && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

func pathProjectCandidatesFromString(raw string) []string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	if hasWindowsDrivePrefix(cleaned) {
		cleaned = cleaned[2:]
	}
	cleaned = strings.TrimPrefix(cleaned, "//")
	var segs []string
	for part := range strings.SplitSeq(cleaned, "/") {
		part = strings.TrimSpace(part)
		if part == "" || part == "." {
			continue
		}
		segs = append(segs, part)
	}
	if len(segs) == 0 {
		return nil
	}
	var out []string
	if len(segs) >= 2 {
		out = append(out, segs[len(segs)-2]+"/"+segs[len(segs)-1])
	}
	out = append(out, segs[len(segs)-1])
	return out
}

// ResolveProjectInput resolves a raw project flag or path into a cleaned local
// directory (when path-like) and normalized candidate project scope names.
func ResolveProjectInput(project, fallbackCWD string) (string, []string) {
	project = strings.TrimSpace(project)
	if project == "" {
		return "", nil
	}
	fallbackCWD = strings.TrimSpace(fallbackCWD)
	expanded := project
	expandedHome := false
	if project == "~" || strings.HasPrefix(project, "~/") || strings.HasPrefix(project, "~\\") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if project == "~" {
				expanded = home
			} else {
				rel := strings.ReplaceAll(project[2:], "\\", "/")
				expanded = filepath.Join(home, filepath.FromSlash(rel))
			}
			expandedHome = true
		}
	}
	if hasWindowsDrivePrefix(expanded) || strings.HasPrefix(expanded, "\\\\") {
		var dir string
		var names []string
		if runtime.GOOS == "windows" || filepath.IsAbs(expanded) {
			dir = filepath.Clean(expanded)
			names = appendUniqueScopeProject(names, ProjectNamesForDir(dir)...)
		}
		names = appendUniqueScopeProject(names, pathProjectCandidatesFromString(expanded)...)
		if canon := sources.CanonicalProjectName(expanded); canon != "" && canon != "*" {
			names = appendUniqueScopeProject(names, canon)
		}
		names = appendUniqueScopeProject(names, expanded, project)
		return dir, names
	}
	isRelDot := expanded == "." || expanded == ".." ||
		strings.HasPrefix(expanded, "./") || strings.HasPrefix(expanded, "../") ||
		strings.HasPrefix(expanded, ".\\") || strings.HasPrefix(expanded, "..\\")
	isAbsFS := filepath.IsAbs(expanded) || strings.HasPrefix(expanded, "/")
	isExistingSubdir := false
	if !expandedHome && !isRelDot && !isAbsFS && fallbackCWD != "" && strings.ContainsAny(expanded, "/\\") {
		cand := filepath.Join(fallbackCWD, filepath.FromSlash(strings.ReplaceAll(expanded, "\\", "/")))
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			expanded = cand
			isExistingSubdir = true
		}
	}
	if !expandedHome && !isRelDot && !isAbsFS && !isExistingSubdir {
		names := []string{project}
		if strings.ContainsAny(project, `/\`) {
			if canon := sources.CanonicalProjectName(project); canon != "" && canon != "*" {
				names = appendUniqueScopeProject(names, canon)
			}
		}
		return "", names
	}
	if !filepath.IsAbs(expanded) && fallbackCWD != "" {
		expanded = filepath.Join(fallbackCWD, filepath.FromSlash(strings.ReplaceAll(expanded, "\\", "/")))
	}
	dir := filepath.Clean(expanded)
	names := ProjectNamesForDir(dir)
	if canon := sources.CanonicalProjectForDir(dir); canon != "" && canon != "*" {
		names = appendUniqueScopeProject(names, canon)
	}
	if !sources.IsUmbrellaRoot(dir) && !sources.IsGVFSPath(dir) {
		names = appendUniqueScopeProject(names, sources.ClaudeProjectName(dir), dir, project)
	}
	return dir, names
}

// NormalizeProjectName normalizes a raw project argument or directory path into
// the canonical project label when it resolves to a directory or structured
// project identifier.
func NormalizeProjectName(project, fallbackCWD string) string {
	project = strings.TrimSpace(project)
	if project == "" {
		return ""
	}
	if project == "*" {
		return "*"
	}
	if sources.IsGVFSPath(project) {
		return ""
	}
	dir, names := ResolveProjectInput(project, fallbackCWD)
	if dir != "" {
		if sources.IsGVFSPath(dir) {
			return ""
		}
		if sources.IsUmbrellaRoot(dir) {
			return "*"
		}
		if p := sources.CanonicalProjectForDir(dir); p != "" {
			return p
		}
		if sources.IsEphemeralTempPath(dir) {
			// Reject shallow temp scratch paths (/tmp/ai, /var/tmp/scratch, etc.)
			// even if they exist on disk, while allowing deeply nested existing
			// temp workspace directories (such as test fixtures under t.TempDir())
			// passed explicitly via --project to normalize to their basename.
			if rel, rerr := filepath.Rel(os.TempDir(), dir); rerr == nil &&
				!strings.HasPrefix(rel, "..") && strings.Count(filepath.ToSlash(rel), "/") >= 2 {
				if fi, serr := os.Stat(dir); serr == nil && fi.IsDir() {
					if base := filepath.Base(dir); base != "" && base != "." && base != string(filepath.Separator) {
						return base
					}
				}
			}
			return ""
		}
		if p := sources.ClaudeProjectName(dir); p != "" {
			return p
		}
		if len(names) > 0 {
			return names[0]
		}
	}
	if canon := sources.CanonicalProjectName(project); canon != "" {
		return canon
	}
	return project
}

// ProjectNamesForDir returns candidate project names ordered with the directory's
// human-facing label first. Umbrella roots return nil (unscoped).
func ProjectNamesForDir(cwd string) []string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" || sources.IsUmbrellaRoot(cwd) || sources.IsGVFSPath(cwd) {
		return nil
	}
	names := digest.ProjectNameCandidates(cwd)
	if canon := sources.CanonicalProjectForDir(cwd); canon != "" && canon != "*" {
		names = appendUniqueScopeProject(names, canon)
	}
	if label := digest.ProjectLabel(cwd); label != "" {
		names = append([]string{label}, slices.DeleteFunc(names, func(name string) bool { return name == label })...)
	}
	return names
}

// ResolveQueryScope normalizes project, harness, global-widening, and
// live-lineage filters from raw caller inputs.
func ResolveQueryScope(in QueryScopeInput) (QueryScope, error) {
	harness := strings.TrimSpace(in.Harness)
	if err := CheckHarness(&harness); err != nil {
		return QueryScope{}, err
	}
	project := strings.TrimSpace(in.Project)
	global := in.AllProjects || (in.RespectGlobalEnv && project == "" && os.Getenv("DEJA_RECALL_GLOBAL") == "1")
	if !global && project == "" && sources.IsUmbrellaRoot(in.CWD) {
		global = true
	}
	var projectDir string
	var projects []string
	if !global {
		if project != "" {
			projectDir, projects = ResolveProjectInput(project, in.CWD)
		} else {
			projects = ProjectNamesForDir(in.CWD)
			if len(projects) > 0 {
				projects = appendUniqueScopeProject(projects, "*")
			}
		}
	}
	scope := QueryScope{
		CWD:             in.CWD,
		ProjectDir:      projectDir,
		ExplicitProject: project,
		Harness:         harness,
		Activation:      in.Activation,
		Projects:        projects,
		Global:          global,
	}
	if in.IncludeLiveLineage && in.IndexDir != "" && in.LiveLineageCut != nil {
		scope.ExcludeIDs, scope.ExcludeUpTo = in.LiveLineageCut(in.IndexDir)
	}
	return scope, nil
}

// CanWidenToMachine reports whether an empty implicit project scope may fall back
// to machine-wide results without overriding an explicit project filter.
func (s QueryScope) CanWidenToMachine() bool {
	return !s.Global && s.ExplicitProject == "" && len(s.Projects) > 0
}

// Name returns a human-readable project label for headings and JSON output.
func (s QueryScope) Name() string {
	return ScopeName(s.Projects)
}

// MatchesProject reports whether recordProject belongs in the resolved scope.
func (s QueryScope) MatchesProject(recordProject string) bool {
	return ProjectMatches(recordProject, s.Projects)
}

// ApplyToSearch copies resolved project, harness, and live-lineage filters into o.
func (s QueryScope) ApplyToSearch(o *search.Options) {
	if o == nil {
		return
	}
	if s.Harness != "" {
		o.Harness = s.Harness
	}
	if len(s.Projects) > 0 {
		o.Projects = slices.Clone(s.Projects)
	}
	if len(s.ExcludeIDs) > 0 {
		o.ExcludeSessions = s.ExcludeIDs
	}
	if len(s.ExcludeUpTo) > 0 {
		o.ExcludeUpTo = s.ExcludeUpTo
	}
}

// ScopeName returns the primary display name for a scope slice, or "" for machine scope.
func ScopeName(scope []string) string {
	if len(scope) == 0 {
		return ""
	}
	return scope[0]
}

// ProjectMatches reports whether recordProject matches any normalized scope name
// case-insensitively, or returns true when projects is empty or recordProject is
// the global wildcard ("*").
func ProjectMatches(recordProject string, projects []string) bool {
	if len(projects) == 0 {
		return true
	}
	trimmed := strings.TrimSpace(recordProject)
	if trimmed == "*" {
		return true
	}
	low := strings.ToLower(trimmed)
	for _, name := range projects {
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "" && strings.Contains(low, name) {
			return true
		}
	}
	return false
}

var knownRoles = []string{
	"user", "assistant", "tool", sources.RoleToolOutput,
	sources.RoleFiles, sources.RoleCommand, sources.RoleEdit, sources.RoleSummary,
}

// KnownRoles returns a copy of all message roles accepted by `--role`.
func KnownRoles() []string {
	return slices.Clone(knownRoles)
}

// CheckHarness validates and canonicalizes a harness flag value (rewriting "notes" to "deja").
func CheckHarness(name *string) error {
	if name == nil {
		return nil
	}
	if *name == "notes" {
		*name = "deja"
	}
	if *name == "" || sources.IsKnownHarness(*name) {
		return nil
	}
	return fmt.Errorf("%q is not a harness deja knows — one of: %s", *name, strings.Join(sources.HarnessNames(), ", "))
}

// CheckRole validates a `--role` flag value against KnownRoles.
func CheckRole(role string) error {
	if role == "" {
		return nil
	}
	if slices.Contains(knownRoles, role) {
		return nil
	}
	return fmt.Errorf("%q is not a role deja knows — one of: %s", role, strings.Join(knownRoles, ", "))
}
