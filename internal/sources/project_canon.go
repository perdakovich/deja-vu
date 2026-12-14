package sources

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/vshulcz/deja-vu/internal/atomicfile"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/vault"
)

// TidyChange records a single project normalization performed (or planned) on a
// notes.jsonl line by TidyNotesFile.
type TidyChange struct {
	Line int    `json:"line"`
	From string `json:"from"`
	To   string `json:"to"`
}

// TidyReport summarizes a TidyNotesFile run.
type TidyReport struct {
	Path       string         `json:"path"`
	DryRun     bool           `json:"dry_run"`
	TotalLines int            `json:"total_lines"`
	Changed    int            `json:"changed"`
	Unchanged  int            `json:"unchanged"`
	Skipped    int            `json:"skipped"`
	Encrypted  int            `json:"encrypted"`
	BackupPath string         `json:"backup_path,omitempty"`
	Rewrites   map[string]int `json:"rewrites,omitempty"`
	Changes    []TidyChange   `json:"changes,omitempty"`
}

// workspaceContainers are parent directory names that group independent repos
// rather than forming part of a hyphenated repo name.
var workspaceContainers = map[string]bool{
	"projects":   true,
	"source":     true,
	"src":        true,
	"work":       true,
	"repos":      true,
	"code":       true,
	"dev":        true,
	"goprojects": true,
	"workspace":  true,
	"workspaces": true,
	"home":       true,
	"users":      true,
}

var workspaceSearchDirs = []string{
	"Projects",
	"projects",
	"source",
	"src",
	"work",
	"repos",
	"code",
	"dev",
	"goprojects",
}

// IsGVFSPath reports whether raw names a GVFS mount or an encoded GVFS folder
// name (e.g. /run/user/1000/gvfs/..., projects/run-user-1000-gvfs-..., or
// gvfs/sftp:...).
func IsGVFSPath(raw string) bool {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/"))
	if s == "" {
		return false
	}
	if (strings.Contains(s, "/run/user/") || strings.HasPrefix(s, "run/user/")) && strings.Contains(s, "/gvfs") {
		return true
	}
	if strings.Contains(s, "run-user-") && strings.Contains(s, "-gvfs") {
		return true
	}
	if strings.HasPrefix(s, "gvfs/sftp:") || strings.HasPrefix(s, "gvfs/smb") ||
		strings.Contains(s, "/gvfs/sftp:") || strings.Contains(s, "/gvfs/smb") ||
		strings.Contains(s, "gvfs-sftp") {
		return true
	}
	return false
}

// IsEphemeralTempPath reports whether raw points into an ephemeral temporary
// directory (/tmp/*, /var/tmp/*, tmp/ai, etc.) that should not become a
// durable project bucket. Paths strictly under Home() are exempt so hermetic
// tests with HOME inside os.TempDir() keep working normally.
func IsEphemeralTempPath(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if p, ok := fileURIPath(s); ok {
		s = p
	}
	home := filepath.Clean(Home())
	if home != "" && home != "." && filepath.IsAbs(s) && inTempDir(home) {
		if isStrictlyUnderHome(s, home) {
			return false
		}
	}
	low := strings.ToLower(strings.ReplaceAll(s, `\`, "/"))
	if low == "tmp" || low == "var/tmp" || strings.HasPrefix(low, "tmp/") || strings.HasPrefix(low, "var/tmp/") {
		return true
	}
	for _, prefix := range []string{"/tmp", "/var/tmp", "/private/tmp", "/private/var/tmp"} {
		if low == prefix || strings.HasPrefix(low, prefix+"/") {
			return true
		}
	}
	if filepath.IsAbs(s) && inTempDir(s) {
		return true
	}
	return false
}

func isStrictlyUnderHome(p, home string) bool {
	clean := filepath.Clean(p)
	if !samePathFold(clean, home) && pathUnder(clean, home) {
		return true
	}
	evalHome, herr := filepath.EvalSymlinks(home)
	if herr == nil && evalHome != "" {
		if !samePathFold(clean, evalHome) && pathUnder(clean, evalHome) {
			return true
		}
		if evalP, perr := filepath.EvalSymlinks(clean); perr == nil {
			if !samePathFold(evalP, evalHome) && pathUnder(evalP, evalHome) {
				return true
			}
		}
	}
	return false
}

// UmbrellaRoots returns the configured umbrella workspace roots.
// By default, $HOME is always an umbrella root when $HOME does not contain a
// .git directory or file. Additional roots may be configured via
// DEJA_UMBRELLA_ROOTS (separated by os.PathListSeparator).
func UmbrellaRoots() []string {
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		p = expandTilde(p)
		clean := filepath.Clean(p)
		if clean == "" || clean == "." {
			return
		}
		for _, existing := range out {
			if samePathFold(existing, clean) {
				return
			}
		}
		out = append(out, clean)
	}

	if home := strings.TrimSpace(Home()); home != "" {
		cleanHome := filepath.Clean(home)
		if _, err := os.Stat(filepath.Join(cleanHome, ".git")); err != nil {
			add(cleanHome)
		}
	}

	if raw := os.Getenv("DEJA_UMBRELLA_ROOTS"); raw != "" {
		for _, entry := range filepath.SplitList(raw) {
			add(entry)
		}
	}
	return out
}

// IsUmbrellaRoot reports whether dir matches any umbrella workspace root
// ($HOME when it is not a git repo, or any path listed in DEJA_UMBRELLA_ROOTS),
// after tilde expansion and symlink resolution.
func IsUmbrellaRoot(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	if p, ok := fileURIPath(dir); ok {
		dir = p
	}
	dir = expandTilde(dir)
	clean := filepath.Clean(dir)
	if clean == "" || clean == "." {
		return false
	}
	evalClean, evalErr := filepath.EvalSymlinks(clean)
	for _, root := range UmbrellaRoots() {
		if samePathFold(clean, root) {
			return true
		}
		if evalErr == nil && samePathFold(evalClean, root) {
			return true
		}
		if evalRoot, rerr := filepath.EvalSymlinks(root); rerr == nil {
			if samePathFold(clean, evalRoot) {
				return true
			}
			if evalErr == nil && samePathFold(evalClean, evalRoot) {
				return true
			}
		}
	}
	return false
}

func samePathFold(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func isFilesystemRootPath(p string) bool {
	clean := filepath.Clean(strings.TrimSpace(p))
	if clean == "" || clean == "." || clean == "/" || clean == string(filepath.Separator) {
		return true
	}
	return filepath.Dir(clean) == clean
}

func hasWindowsDrivePath(s string) bool {
	if len(s) < 3 {
		return false
	}
	c := s[0]
	isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	return isAlpha && s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

// CanonicalProjectForDir resolves a filesystem directory path (real or
// synthetic) into its canonical project name:
//   - rejects GVFS mounts, ephemeral temp directories, filesystem roots, and
//     umbrella roots (returning "");
//   - expands ~/, resolves symlinks on disk, and collapses live or synthetic
//     git worktrees back to the main repository name;
//   - honors ProjectAliasFor when configured;
//   - returns the clean canonical repository/project basename.
func CanonicalProjectForDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if p, ok := fileURIPath(dir); ok {
		dir = p
	}
	dir = expandTilde(dir)
	if IsGVFSPath(dir) || IsEphemeralTempPath(dir) {
		return ""
	}
	if name, ok := ProjectAliasFor(dir); ok {
		return name
	}
	if IsUmbrellaRoot(dir) {
		return ""
	}

	// Preserve cross-platform slash parsing for Windows drive/UNC paths on non-Windows.
	if runtime.GOOS != "windows" && (hasWindowsDrivePath(dir) || strings.HasPrefix(dir, `\\`)) {
		if repo, collapsed, ok := collapseSyntheticWorktree(dir); ok {
			if collapsed != "" {
				if name, aok := ProjectAliasFor(collapsed); aok {
					return name
				}
			}
			return repo
		}
		if root, ok := ChatWorkspaceRoot(dir); ok {
			dir = root
		}
		return cleanPathBasename(dir)
	}

	clean := filepath.Clean(dir)
	if isFilesystemRootPath(clean) || IsUmbrellaRoot(clean) {
		return ""
	}

	evalDir := clean
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		evalDir = filepath.Clean(resolved)
		if IsGVFSPath(evalDir) || IsEphemeralTempPath(evalDir) || isFilesystemRootPath(evalDir) || IsUmbrellaRoot(evalDir) {
			return ""
		}
		if name, ok := ProjectAliasFor(evalDir); ok {
			return name
		}
	}

	if root := canonicalGitRoot(evalDir); root != "" {
		if name, ok := ProjectAliasFor(root); ok {
			return name
		}
		return cleanPathBasename(root)
	}

	if repo, collapsed, ok := collapseSyntheticWorktree(evalDir); ok {
		if collapsed != "" {
			if name, aok := ProjectAliasFor(collapsed); aok {
				return name
			}
		}
		return repo
	}

	if root, ok := ChatWorkspaceRoot(evalDir); ok {
		evalDir = root
		if name, aok := ProjectAliasFor(evalDir); aok {
			return name
		}
	}

	return cleanPathBasename(evalDir)
}

// CanonicalProjectName normalizes a raw project label, relative parent/base
// identifier, or filesystem path into a single canonical project identifier.
// Returns "*" for "*", and "" for GVFS mounts, ephemeral temp directories, and
// umbrella roots.
func CanonicalProjectName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if raw == "*" {
		return "*"
	}
	if strings.HasPrefix(raw, model.ImportedPrefix) || strings.HasPrefix(raw, model.RepoOriginPrefix) {
		return raw
	}
	if IsGVFSPath(raw) || IsEphemeralTempPath(raw) {
		return ""
	}
	if p, ok := fileURIPath(raw); ok {
		return CanonicalProjectForDir(p)
	}
	if raw == "~" || strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) ||
		strings.HasPrefix(raw, "/") || filepath.IsAbs(raw) ||
		hasWindowsDrivePath(raw) || strings.HasPrefix(raw, `\\`) {
		return CanonicalProjectForDir(raw)
	}

	// Claude-encoded worktree directory names passed directly.
	if strings.HasPrefix(raw, "-") {
		if repo, ok := decodeHomeWorktreeBase(raw); ok {
			return repo
		}
		if i := findEncodedWorktreeMarker(raw); i > 0 {
			if dec := decodeProjectBase(raw[:i]); dec != "" {
				return CanonicalProjectName(dec)
			}
		}
	}

	if !strings.ContainsAny(raw, `/\`) {
		return raw
	}

	slashedRaw := strings.ReplaceAll(raw, `\`, "/")
	segs := splitNonEmptyPathSegs(slashedRaw)
	if len(segs) == 0 {
		return ""
	}

	if repo, collapsed, ok := collapseSyntheticWorktree("/" + strings.Join(segs, "/")); ok {
		if collapsed != "" {
			if resolved, rok := resolveRelativeSegsDir(splitNonEmptyPathSegs(collapsed)); rok {
				if c := CanonicalProjectForDir(resolved); c != "" {
					return c
				}
			}
		}
		return repo
	}

	if len(segs) == 2 {
		// Recognize home/<user> or Users/<user> when it refers to an umbrella $HOME.
		if (strings.EqualFold(segs[0], "home") || strings.EqualFold(segs[0], "users")) && segs[1] != "" {
			if home := Home(); home != "" && strings.EqualFold(segs[1], filepath.Base(home)) && IsUmbrellaRoot(home) {
				return ""
			}
			if IsUmbrellaRoot(filepath.Join(string(filepath.Separator), segs[0], segs[1])) {
				return ""
			}
		}
		// Resolve relative parent/base (e.g. Projects/homelab symlinked to homelab-infra).
		if resolved, ok := resolveRelativeSegsDir(segs); ok {
			if c := CanonicalProjectForDir(resolved); c != "" {
				return c
			}
		}
		// Recover hyphenated repo names mis-split into a/b (e.g. deja/vu -> deja-vu).
		if !workspaceContainers[strings.ToLower(segs[0])] {
			hyphen := segs[0] + "-" + segs[1]
			if resolved, ok := resolveKnownRepoByName(hyphen); ok {
				if c := CanonicalProjectForDir(resolved); c != "" {
					return c
				}
				return hyphen
			}
			if aliasMatch := matchAliasByName(hyphen); aliasMatch != "" {
				return aliasMatch
			}
			// Preserve explicit non-container namespaces (e.g. org/repo, clients/acme,
			// proj/p) so project-scoped filters and forget --project stay exact.
			return segs[0] + "/" + segs[1]
		}
		return segs[1]
	}

	if resolved, ok := resolveRelativeSegsDir(segs); ok {
		if c := CanonicalProjectForDir(resolved); c != "" {
			return c
		}
	}
	if workspaceContainers[strings.ToLower(segs[0])] {
		return segs[len(segs)-1]
	}
	return strings.Join(segs, "/")
}

// canonicalGitRoot walks up from dir looking for .git, collapsing linked
// worktrees back to their main checkout root and resolving symlinks. Returns
// "" when dir is not inside a git repo or the repo root is an umbrella root.
func canonicalGitRoot(dir string) string {
	for d := dir; d != "" && d != "."; {
		if IsUmbrellaRoot(d) {
			return ""
		}
		if fi, err := os.Stat(filepath.Join(d, ".git")); err == nil && (fi.IsDir() || fi.Mode().IsRegular()) {
			root := d
			if fi.Mode().IsRegular() {
				root = resolveGitWorktreeMainRoot(d)
			}
			if resolved, rerr := filepath.EvalSymlinks(root); rerr == nil && resolved != "" {
				root = filepath.Clean(resolved)
			}
			if IsUmbrellaRoot(root) || isFilesystemRootPath(root) {
				return ""
			}
			return root
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return ""
}

// collapseSyntheticWorktree extracts the repository name (and, when available,
// the collapsed repository path) from known worktree directory layouts even
// after the worktree has been removed from disk.
func collapseSyntheticWorktree(p string) (repoName, collapsedPath string, ok bool) {
	slashedPath := strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	if slashedPath == "" {
		return "", "", false
	}
	hasLeadingSlash := strings.HasPrefix(slashedPath, "/")
	drive := ""
	rest := slashedPath
	if hasWindowsDrivePath(rest) {
		drive = rest[:2]
		rest = rest[2:]
	}
	segs := splitNonEmptyPathSegs(rest)
	if len(segs) < 3 {
		return "", "", false
	}

	rebuildPrefix := func(prefixSegs []string) string {
		if len(prefixSegs) == 0 {
			return ""
		}
		joined := strings.Join(prefixSegs, "/")
		if drive != "" {
			return drive + "/" + joined
		}
		if hasLeadingSlash {
			return "/" + joined
		}
		return joined
	}

	// 1. .../.t3/worktrees/<repo>[/<wt>...]
	for i := range len(segs) - 2 {
		if segs[i] == ".t3" && segs[i+1] == "worktrees" && segs[i+2] != "" {
			return segs[i+2], "", true
		}
	}

	// 2. .../.gemini/antigravity-cli/worktrees/<repo>[/<wt>...]
	for i := range len(segs) - 3 {
		if segs[i] == ".gemini" && segs[i+1] == "antigravity-cli" && segs[i+2] == "worktrees" && segs[i+3] != "" {
			if i > 0 && !isHomeRootSegs(segs[:i]) && len(segs) == i+4 && !workspaceContainers[strings.ToLower(segs[i-1])] {
				return segs[i-1], rebuildPrefix(segs[:i]), true
			}
			return segs[i+3], "", true
		}
	}

	// 3. <repo>/.<dotdir>/worktrees/<wt>[/...] (e.g. /.claude/worktrees/*)
	for i := 1; i < len(segs)-1; i++ {
		if isWorktreeDotDir(segs[i]) && segs[i+1] == "worktrees" && !isHomeRootSegs(segs[:i]) {
			return segs[i-1], rebuildPrefix(segs[:i]), true
		}
	}

	// 4. <repo>/.deja-wt/<wt>[/...]
	for i := 1; i < len(segs); i++ {
		if segs[i] == ".deja-wt" && !isHomeRootSegs(segs[:i]) && !workspaceContainers[strings.ToLower(segs[i-1])] {
			return segs[i-1], rebuildPrefix(segs[:i]), true
		}
	}

	return "", "", false
}

// decodeHomeWorktreeBase decodes Claude-encoded folder names for home-hosted
// worktree trees such as -home-alice--t3-worktrees-deja-vu-t3-deadbeef and
// -home-alice--gemini-antigravity-cli-worktrees-beanp-wt1.
func decodeHomeWorktreeBase(base string) (string, bool) {
	markers := []struct {
		encoded string
		relDir  []string
	}{
		{encoded: "--t3-worktrees-", relDir: []string{".t3", "worktrees"}},
		{encoded: "--gemini-antigravity-cli-worktrees-", relDir: []string{".gemini", "antigravity-cli", "worktrees"}},
	}
	for _, m := range markers {
		idx := strings.Index(base, m.encoded)
		if idx < 0 {
			continue
		}
		rest := base[idx+len(m.encoded):]
		if rest == "" {
			continue
		}
		// 1. Live directory on disk: resolve full encoded path first.
		if resolved := resolveEncodedPath(base); resolved != "" {
			if name, ok := ProjectAliasFor(resolved); ok {
				return name, true
			}
			if repo, _, ok := collapseSyntheticWorktree(resolved); ok && repo != "" {
				return repo, true
			}
		}
		// 2. Parent worktrees/<repo> directory still exists on disk.
		if prefix := base[:idx]; prefix != "" {
			if resolvedPrefix := resolveEncodedPath(prefix); resolvedPrefix != "" {
				wtRoot := filepath.Join(append([]string{resolvedPrefix}, m.relDir...)...)
				if repo := matchEncodedDirPrefix(wtRoot, rest); repo != "" {
					return repo, true
				}
			}
		}
		// 3. Explicit worktree id markers (t3-<hex>, wt-<id>, worktree-<id>).
		for _, sep := range []string{"-t3-", "-wt-", "-worktree-"} {
			if j := strings.Index(rest, sep); j > 0 {
				return rest[:j], true
			}
		}
		// 4. Match a known repository prefix on disk.
		if repo := matchKnownEncodedRepoPrefix(rest); repo != "" {
			return repo, true
		}
		// 5. Drop trailing worktree segment when present.
		if last := strings.LastIndexByte(rest, '-'); last > 0 {
			return rest[:last], true
		}
		return rest, true
	}
	return "", false
}

func matchEncodedDirPrefix(dir, encodedRest string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best := ""
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		enc := claudeEncodePath(e.Name())
		if enc == "" {
			continue
		}
		if encodedRest == enc || strings.HasPrefix(encodedRest, enc+"-") {
			if len(e.Name()) > len(best) {
				best = e.Name()
			}
		}
	}
	return best
}

func matchKnownEncodedRepoPrefix(encodedRest string) string {
	best := ""
	for _, root := range candidateWorkspaceRoots() {
		if m := matchEncodedDirPrefix(root, encodedRest); len(m) > len(best) {
			best = m
		}
		for _, sub := range workspaceSearchDirs {
			if m := matchEncodedDirPrefix(filepath.Join(root, sub), encodedRest); len(m) > len(best) {
				best = m
			}
		}
	}
	return best
}

func candidateWorkspaceRoots() []string {
	var roots []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		for _, r := range roots {
			if samePathFold(r, clean) {
				return
			}
		}
		roots = append(roots, clean)
	}
	add(Home())
	for _, u := range UmbrellaRoots() {
		add(u)
	}
	return roots
}

func resolveRelativeSegsDir(segs []string) (string, bool) {
	if len(segs) == 0 {
		return "", false
	}
	rel := filepath.Join(segs...)
	for _, root := range candidateWorkspaceRoots() {
		cand := filepath.Join(root, rel)
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			return cand, true
		}
	}
	return "", false
}

func resolveKnownRepoByName(name string) (string, bool) {
	if name == "" || strings.ContainsAny(name, `/\`) {
		return "", false
	}
	for _, root := range candidateWorkspaceRoots() {
		if cand := filepath.Join(root, name); dirExistsStat(cand) {
			return cand, true
		}
		if cand := filepath.Join(root, ".t3", "worktrees", name); dirExistsStat(cand) {
			return cand, true
		}
		for _, sub := range workspaceSearchDirs {
			base := filepath.Join(root, sub)
			if cand := filepath.Join(base, name); dirExistsStat(cand) {
				return cand, true
			}
		}
		// Bounded check for ~/src/<host>/<org>/<repo> layout (e.g. github.com/org/deja-vu).
		srcDir := filepath.Join(root, "src")
		hosts, err := os.ReadDir(srcDir)
		if err != nil {
			continue
		}
		for i, h := range hosts {
			if i >= 16 || !h.IsDir() {
				continue
			}
			hostDir := filepath.Join(srcDir, h.Name())
			if cand := filepath.Join(hostDir, name); dirExistsStat(cand) {
				return cand, true
			}
			orgs, oerr := os.ReadDir(hostDir)
			if oerr != nil {
				continue
			}
			for j, o := range orgs {
				if j >= 64 || !o.IsDir() {
					continue
				}
				if cand := filepath.Join(hostDir, o.Name(), name); dirExistsStat(cand) {
					return cand, true
				}
			}
		}
	}
	return "", false
}

func matchAliasByName(name string) string {
	for _, a := range loadProjectAliases() {
		if strings.EqualFold(a.name, name) {
			return a.name
		}
		if strings.EqualFold(filepath.Base(a.root), name) {
			return a.name
		}
	}
	return ""
}

func dirExistsStat(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func splitNonEmptyPathSegs(slashed string) []string {
	var out []string
	for part := range strings.SplitSeq(slashed, "/") {
		part = strings.TrimSpace(part)
		if part == "" || part == "." {
			continue
		}
		out = append(out, part)
	}
	return out
}

func cleanPathBasename(p string) string {
	slashed := strings.ReplaceAll(strings.TrimSpace(p), `\`, "/")
	if hasWindowsDrivePath(slashed) {
		slashed = slashed[2:]
	}
	segs := splitNonEmptyPathSegs(slashed)
	if len(segs) == 0 {
		return ""
	}
	last := segs[len(segs)-1]
	if isDriveSegment(last) {
		return ""
	}
	return last
}

// isUmbrellaNoteProject reports whether a stored note's project string names
// an umbrella root (such as bare "<username>" or "home/<username>" when $HOME
// is an umbrella root, or an explicit DEJA_UMBRELLA_ROOTS entry).
func isUmbrellaNoteProject(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if s == "~" {
		return IsUmbrellaRoot(Home())
	}
	if IsUmbrellaRoot(s) {
		return true
	}
	if home := strings.TrimSpace(Home()); home != "" && IsUmbrellaRoot(home) {
		homeBase := filepath.Base(filepath.Clean(home))
		if homeBase != "" && homeBase != "." && homeBase != "/" {
			if strings.EqualFold(s, homeBase) {
				return true
			}
			sl := strings.ReplaceAll(s, `\`, "/")
			if strings.EqualFold(sl, "home/"+homeBase) || strings.EqualFold(sl, "users/"+homeBase) {
				return true
			}
		}
	}
	for _, root := range UmbrellaRoots() {
		if parentBase := plainCWDProjectName(root); parentBase != "" && strings.EqualFold(strings.ReplaceAll(s, `\`, "/"), parentBase) {
			return true
		}
	}
	return false
}

func canonicalNoteProject(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "*" {
		return trimmed
	}
	if IsGVFSPath(trimmed) || IsEphemeralTempPath(trimmed) || isUmbrellaNoteProject(trimmed) {
		return "*"
	}
	canon := CanonicalProjectName(trimmed)
	if canon == "" {
		return "*"
	}
	return canon
}

// TidyNotesFile normalizes the "project" field of every plaintext JSONL record
// in path using CanonicalProjectName / umbrella rules while preserving all
// other fields (ts, text, tags, kind, session, state, title, src_ts, extra
// keys) and any encrypted deja:v1: lines verbatim.
//
// When dryRun is false and at least one line changes, it verifies line count
// and JSON integrity, writes a timestamped backup beside path, and atomically
// swaps the rewritten file into place. Re-running TidyNotesFile on an already
// tidied file is a no-op (Changed == 0).
func TidyNotesFile(path string, dryRun bool) (TidyReport, error) {
	if strings.TrimSpace(path) == "" {
		path = NotesFile()
	}
	report := TidyReport{
		Path:   path,
		DryRun: dryRun,
	}

	info, lerr := os.Lstat(path)
	if lerr != nil {
		if errors.Is(lerr, fs.ErrNotExist) {
			return report, nil
		}
		return report, lerr
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return report, errors.New("notes file is a symlink")
	}

	orig, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return report, nil
		}
		return report, err
	}

	rewrites := map[string]int{}
	rawLines := strings.Split(string(orig), "\n")
	// Drop a single trailing empty element produced by the final newline.
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}

	outLines := make([]string, 0, len(rawLines))
	for i, line := range rawLines {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lineNum := i + 1
		report.TotalLines++

		if isEncryptedNoteLine(trimmed) {
			report.Encrypted++
			report.Unchanged++
			outLines = append(outLines, line)
			continue
		}

		var obj map[string]json.RawMessage
		if uerr := json.Unmarshal([]byte(trimmed), &obj); uerr != nil || obj == nil {
			report.Skipped++
			outLines = append(outLines, line)
			continue
		}
		rawProj, hasProj := obj["project"]
		if !hasProj {
			report.Skipped++
			outLines = append(outLines, line)
			continue
		}
		var oldProj string
		if perr := json.Unmarshal(rawProj, &oldProj); perr != nil {
			report.Skipped++
			outLines = append(outLines, line)
			continue
		}

		newProj := canonicalNoteProject(oldProj)
		if newProj == oldProj {
			report.Unchanged++
			outLines = append(outLines, line)
			continue
		}

		encodedProj, merr := json.Marshal(newProj)
		if merr != nil {
			return report, fmt.Errorf("tidy-notes: encode project on line %d: %w", lineNum, merr)
		}
		obj["project"] = encodedProj

		updatedLine, lerr2 := marshalOrderedNoteObject(obj)
		if lerr2 != nil {
			return report, fmt.Errorf("tidy-notes: encode record on line %d: %w", lineNum, lerr2)
		}
		if bytes.ContainsAny(updatedLine, "\r\n") || !json.Valid(updatedLine) {
			return report, fmt.Errorf("tidy-notes: integrity check failed on line %d", lineNum)
		}

		report.Changed++
		rewrites[oldProj+" -> "+newProj]++
		report.Changes = append(report.Changes, TidyChange{
			Line: lineNum,
			From: oldProj,
			To:   newProj,
		})
		outLines = append(outLines, string(updatedLine))
	}

	if len(rewrites) > 0 {
		report.Rewrites = rewrites
	}

	if report.Changed == 0 || dryRun {
		return report, nil
	}

	// Pre-swap integrity verification: exact line count + valid JSON for every
	// non-encrypted, non-skipped record.
	if len(outLines) != report.TotalLines {
		return report, fmt.Errorf("tidy-notes: line count mismatch before swap (got %d, want %d)", len(outLines), report.TotalLines)
	}
	for idx, outLine := range outLines {
		t := strings.TrimSpace(outLine)
		if isEncryptedNoteLine(t) {
			continue
		}
		// Only lines that were valid JSON (or rewritten) are checked; malformed
		// skipped lines were preserved verbatim and counted in report.Skipped.
		var check map[string]json.RawMessage
		if json.Unmarshal([]byte(t), &check) != nil && report.Skipped == 0 {
			return report, fmt.Errorf("tidy-notes: output line %d failed JSON integrity check", idx+1)
		}
	}

	perm := info.Mode().Perm()
	if perm == 0 {
		perm = 0o600
	}

	backupPath := path + ".bak-" + time.Now().UTC().Format("20060102T150405.000000000Z")
	if berr := atomicfile.WriteSync(backupPath, orig, perm); berr != nil {
		return report, fmt.Errorf("tidy-notes: write backup %s: %w", backupPath, berr)
	}
	report.BackupPath = backupPath

	var buf bytes.Buffer
	for _, outLine := range outLines {
		buf.WriteString(outLine)
		buf.WriteByte('\n')
	}
	if werr := atomicfile.WriteSync(path, buf.Bytes(), perm); werr != nil {
		return report, fmt.Errorf("tidy-notes: atomic rewrite %s: %w", path, werr)
	}
	return report, nil
}

func isEncryptedNoteLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, vault.NoteLinePrefix) || strings.HasPrefix(trimmed, "deja:v1:")
}

// noteFieldOrder preserves the canonical field order of notes.jsonl records
// while keeping every unknown key sorted deterministically after them.
var noteFieldOrder = []string{"ts", "project", "text", "kind", "session", "state", "title", "tags", "src_ts"}

func marshalOrderedNoteObject(obj map[string]json.RawMessage) ([]byte, error) {
	keys := make([]string, 0, len(obj))
	seen := make(map[string]bool, len(noteFieldOrder))
	for _, k := range noteFieldOrder {
		if _, ok := obj[k]; ok {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	var extra []string
	for k := range obj {
		if !seen[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	keys = append(keys, extra...)

	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		var compact bytes.Buffer
		if cerr := json.Compact(&compact, obj[k]); cerr != nil {
			return nil, cerr
		}
		buf.Write(compact.Bytes())
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}
