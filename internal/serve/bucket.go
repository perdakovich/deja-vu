package serve

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vshulcz/deja-vu/internal/cliarg"
	"github.com/vshulcz/deja-vu/internal/digest"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/proc"
	"github.com/vshulcz/deja-vu/internal/sources"
)

const (
	maxBucketIDs         = 64
	sqliteMagicHeader    = "SQLite format 3\x00"
	clipboardCopyTimeout = 1500 * time.Millisecond
)

var (
	allowedBucketExts = map[string]bool{
		".crv":   true,
		".jsonl": true,
		".json":  true,
		".md":    true,
	}

	sharedMultiSessionBasenames = map[string]bool{
		"history.jsonl":       true,
		"notes.jsonl":         true,
		"memory.jsonl":        true,
		"session_index.jsonl": true,
		"sessions.json":       true,
		"projects.json":       true,
		"manifest.json":       true,
		"state.json":          true,
		"summary.json":        true,
		"opencode.db":         true,
		"kilo.db":             true,
		"mimo.db":             true,
		"grok.db":             true,
		"store.db":            true,
		"state.vscdb":         true,
	}

	genericTranscriptBasenames = map[string]bool{
		"transcript.jsonl":      true,
		"transcript_full.jsonl": true,
		"board.jsonl":           true,
		"updates.jsonl":         true,
		"session.json":          true,
		"chat.json":             true,
	}
)

// isLivePolicyWithheld re-checks live policy.Load() synchronously (including
// resolved symlink targets) so policy updates and parent-symlink swaps take
// effect immediately before async snapshot reloads complete, returning 404
// with zero oracle.
func isLivePolicyWithheld(harness, project, rawPath, resolvedPath string) bool {
	if sources.HarnessExcluded(harness) {
		return true
	}
	pol := policy.Load()
	if !pol.Allows(policy.ActivationSearch, project) {
		return true
	}
	rawPath = strings.TrimSpace(rawPath)
	if rawPath != "" {
		if pol.Ignored(rawPath, project) {
			return true
		}
		if resolvedPath == "" {
			if r, err := filepath.EvalSymlinks(rawPath); err == nil {
				resolvedPath = filepath.Clean(r)
			}
		}
	}
	if resolvedPath != "" && resolvedPath != rawPath && pol.Ignored(resolvedPath, project) {
		return true
	}
	return false
}

// FilePathToURI converts an absolute local filesystem path into an RFC 8089
// file:// URI with percent-encoded spaces, '#', '?', '%', and UTF-8 bytes.
func FilePathToURI(p string) string {
	slashPath := filepath.ToSlash(p)
	if runtime.GOOS == "windows" && !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	u := url.URL{
		Scheme: "file",
		Path:   slashPath,
	}
	return u.String()
}

func checkBucketPathLexical(project, p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || !utf8.ValidString(p) {
		return "", errors.New("session has no local transcript file")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("transcript path contains control characters")
		}
	}
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) {
		return "", errors.New("transcript path must be absolute")
	}
	slashClean := filepath.ToSlash(clean)
	for _, sysPrefix := range []string{"/proc/", "/sys/", "/dev/", "/etc/"} {
		if strings.HasPrefix(slashClean, sysPrefix) || slashClean == strings.TrimSuffix(sysPrefix, "/") {
			return "", errors.New("system or virtual filesystem path cannot be bucketed")
		}
	}
	if strings.EqualFold(strings.TrimSpace(project), "history") || sources.IsPromptLog(clean) {
		return "", errors.New("shared prompt history log cannot be bucketed")
	}
	base := strings.ToLower(filepath.Base(clean))
	if base == "" || base == "." || base == "/" || strings.HasPrefix(base, ".") {
		return "", errors.New("hidden or multi-session history file cannot be bucketed")
	}
	if sharedMultiSessionBasenames[base] {
		return "", fmt.Errorf("shared multi-session store %q cannot be bucketed", base)
	}
	ext := strings.ToLower(filepath.Ext(base))
	if !allowedBucketExts[ext] {
		return "", fmt.Errorf("unsupported transcript file type %q for bucket pointer", ext)
	}
	return clean, nil
}

// isBucketableCatalogPathFast performs the fast lexical + non-following Lstat
// regular-file precheck during catalog load (avoiding open()/read() storms on
// thousands of entries); full ValidateBucketTranscriptPath runs lazily on the
// paginated EpisodeSummary slice and SessionWithFocus.
func isBucketableCatalogPathFast(project, rawPath string) bool {
	clean, err := checkBucketPathLexical(project, rawPath)
	if err != nil {
		return false
	}
	lfi, err := os.Lstat(clean)
	if err != nil || !lfi.Mode().IsRegular() {
		return false
	}
	return true
}

// ValidateBucketTranscriptPath verifies that rawPath is an existing regular
// single-session transcript file (never a leaf symlink, directory, FIFO,
// device, shared history log, or SQLite database).
func ValidateBucketTranscriptPath(project, rawPath string) (cleanPath, resolvedPath string, err error) {
	clean, err := checkBucketPathLexical(project, rawPath)
	if err != nil {
		return "", "", err
	}
	lfi, err := os.Lstat(clean)
	if err != nil {
		return "", "", errors.New("transcript file is missing on disk")
	}
	if !lfi.Mode().IsRegular() {
		return "", "", errors.New("transcript path is not a regular file")
	}

	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", "", errors.New("transcript path could not be resolved")
	}
	if _, err := checkBucketPathLexical(project, resolved); err != nil {
		return "", "", err
	}
	fi, err := os.Stat(resolved)
	if err != nil || !fi.Mode().IsRegular() {
		return "", "", errors.New("resolved transcript path is not a regular file")
	}

	f, err := os.Open(resolved)
	if err != nil {
		return "", "", errors.New("transcript file is not readable")
	}
	var hdr [16]byte
	n, _ := io.ReadFull(f, hdr[:])
	_ = f.Close()
	if n == len(sqliteMagicHeader) && string(hdr[:]) == sqliteMagicHeader {
		return "", "", errors.New("shared SQLite database cannot be bucketed")
	}

	return clean, resolved, nil
}

type bucketCandidate struct {
	ent          *catalogEntry
	cleanPath    string
	resolvedPath string
}

func parseOpenTargetSelector(defaultHarness, raw string) (harness, id string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false
	}
	h, rest := cliarg.SplitSelector(raw)
	if h != "" && rest != "" {
		if !safeIDPattern.MatchString(h) || !safeIDPattern.MatchString(rest) {
			return "", "", false
		}
		return h, rest, true
	}
	if !safeIDPattern.MatchString(raw) {
		return "", "", false
	}
	return defaultHarness, raw, true
}

func (e *Engine) openBucket(ctx context.Context, snap *catalogSnapshot, req OpenRequest, target string) (OpenResponse, int, error) {
	defaultHarness := strings.TrimSpace(req.Harness)
	if defaultHarness != "" && !safeIDPattern.MatchString(defaultHarness) {
		return OpenResponse{}, http.StatusBadRequest, errors.New("invalid harness")
	}
	if len(req.IDs)+len(req.Items) > maxBucketIDs {
		return OpenResponse{}, http.StatusBadRequest, fmt.Errorf("too many session ids (max %d)", maxBucketIDs)
	}

	type selPair struct {
		harness string
		id      string
	}
	var requested []selPair
	if trimmedID := strings.TrimSpace(req.ID); trimmedID != "" {
		h, id, ok := parseOpenTargetSelector(defaultHarness, trimmedID)
		if !ok {
			return OpenResponse{}, http.StatusBadRequest, errors.New("invalid session id")
		}
		requested = append(requested, selPair{harness: h, id: id})
	}
	for _, rawItem := range req.IDs {
		h, id, ok := parseOpenTargetSelector(defaultHarness, rawItem)
		if !ok {
			return OpenResponse{}, http.StatusBadRequest, errors.New("invalid session id")
		}
		requested = append(requested, selPair{harness: h, id: id})
	}
	for _, item := range req.Items {
		itemHarness := strings.TrimSpace(item.Harness)
		if itemHarness == "" {
			itemHarness = defaultHarness
		}
		if itemHarness != "" && !safeIDPattern.MatchString(itemHarness) {
			return OpenResponse{}, http.StatusBadRequest, errors.New("invalid harness")
		}
		h, id, ok := parseOpenTargetSelector(itemHarness, item.ID)
		if !ok {
			return OpenResponse{}, http.StatusBadRequest, errors.New("invalid session id")
		}
		requested = append(requested, selPair{harness: h, id: id})
	}
	if len(requested) == 0 {
		return OpenResponse{}, http.StatusBadRequest, errors.New("invalid session id")
	}
	if len(requested) > maxBucketIDs {
		return OpenResponse{}, http.StatusBadRequest, fmt.Errorf("too many session ids (max %d)", maxBucketIDs)
	}

	seenKeys := make(map[string]bool, len(requested))
	seenResolved := make(map[string]bool, len(requested))
	candidates := make([]bucketCandidate, 0, len(requested))
	var firstEnt *catalogEntry

	for _, sel := range requested {
		ent := findCatalogEntry(snap, sel.harness, sel.id)
		if ent == nil || isLivePolicyWithheld(ent.meta.Harness, ent.meta.Project, ent.meta.Path, "") {
			return OpenResponse{}, http.StatusNotFound, errors.New("session not found")
		}
		if firstEnt == nil {
			firstEnt = ent
		}
		if seenKeys[ent.key] {
			continue
		}
		seenKeys[ent.key] = true

		if ent.meta.IsImported() {
			return OpenResponse{}, http.StatusUnprocessableEntity, errors.New("session was synced from another machine and cannot be bucketed locally")
		}
		if ent.isNote {
			return OpenResponse{}, http.StatusUnprocessableEntity, errors.New("promoted notes cannot be bucketed as raw transcripts")
		}
		cleanPath, resolvedPath, verr := ValidateBucketTranscriptPath(ent.meta.Project, ent.meta.Path)
		if verr != nil {
			return OpenResponse{}, http.StatusUnprocessableEntity, verr
		}
		if isLivePolicyWithheld(ent.meta.Harness, ent.meta.Project, cleanPath, resolvedPath) {
			return OpenResponse{}, http.StatusNotFound, errors.New("session not found")
		}
		if seenResolved[resolvedPath] {
			continue
		}
		seenResolved[resolvedPath] = true
		candidates = append(candidates, bucketCandidate{
			ent:          ent,
			cleanPath:    cleanPath,
			resolvedPath: resolvedPath,
		})
	}

	if len(candidates) == 0 || firstEnt == nil {
		return OpenResponse{}, http.StatusUnprocessableEntity, errors.New("no bucketable transcript files")
	}

	var (
		pointerPath string
		stagingDir  string
		stagedLinks []string
		mode        string
		uri         string
		uriList     string
		label       string
	)
	cleanupStaging := func() {
		if stagingDir == "" {
			return
		}
		for _, p := range stagedLinks {
			_ = os.Remove(p)
		}
		_ = os.Remove(stagingDir)
	}
	if len(candidates) == 1 {
		pointerPath = candidates[0].cleanPath
		mode = "direct"
		uri = FilePathToURI(pointerPath)
		uriList = uri + "\r\n"
		label = "pointed to " + filepath.Base(pointerPath)
	} else {
		var serr error
		stagingDir, stagedLinks, serr = createGorgeSymlinkBasket(e.now(), candidates)
		if serr != nil {
			return OpenResponse{}, http.StatusInternalServerError, fmt.Errorf("stage bucket failed: %w", serr)
		}
		pointerPath = stagingDir
		mode = "symlink"
		uri = FilePathToURI(stagingDir)
		var ub strings.Builder
		for _, linkPath := range stagedLinks {
			ub.WriteString(FilePathToURI(linkPath))
			ub.WriteString("\r\n")
		}
		uriList = ub.String()
		label = fmt.Sprintf("staged %d transcripts in %s", len(stagedLinks), filepath.Base(stagingDir))
	}

	launcher := e.cfg.Launcher
	if launcher == nil {
		launcher = NewDesktopLauncher()
	}

	if target == "bucket-lf" {
		workDir := pointerPath
		title := fmt.Sprintf("deja: lf (%d files)", len(candidates))
		if mode == "direct" {
			workDir = filepath.Dir(pointerPath)
			title = "deja: lf " + firstEnt.shortID
		}
		resp, err := launcher.Launch(ctx, LaunchSpec{
			Harness:     firstEnt.meta.Harness,
			ID:          firstEnt.meta.ID,
			ShortID:     firstEnt.shortID,
			Target:      "bucket-lf",
			WorkDir:     workDir,
			Argv:        []string{"lf", pointerPath},
			Title:       title,
			PointerPath: pointerPath,
			URI:         uri,
			Count:       len(candidates),
		})
		if err != nil {
			cleanupStaging()
			return OpenResponse{}, http.StatusBadGateway, fmt.Errorf("launch failed: %w", err)
		}
		resp.OK = true
		resp.Target = "bucket-lf"
		resp.Mode = mode
		resp.Path = pointerPath
		resp.PointerPath = pointerPath
		resp.StagingDir = stagingDir
		resp.URI = uri
		resp.Count = len(candidates)
		resp.Harness = firstEnt.meta.Harness
		resp.ID = firstEnt.meta.ID
		resp.ShortID = firstEnt.shortID
		return resp, http.StatusOK, nil
	}

	spec := LaunchSpec{
		Harness:           firstEnt.meta.Harness,
		ID:                firstEnt.meta.ID,
		ShortID:           firstEnt.shortID,
		Target:            "bucket",
		PointerPath:       pointerPath,
		URI:               uri,
		URIList:           uriList,
		Count:             len(candidates),
		SkipHostClipboard: isRemoteOpenContext(ctx),
	}

	resp, err := launcher.Launch(ctx, spec)
	if err != nil {
		cleanupStaging()
		return OpenResponse{}, http.StatusBadGateway, fmt.Errorf("launch failed: %w", err)
	}
	resp.OK = true
	resp.Action = "bucketed"
	resp.Target = "bucket"
	if resp.Label == "" {
		resp.Label = label
	}
	resp.Harness = firstEnt.meta.Harness
	resp.ID = firstEnt.meta.ID
	resp.ShortID = firstEnt.shortID
	resp.Mode = mode
	resp.Path = pointerPath
	resp.PointerPath = pointerPath
	resp.StagingDir = stagingDir
	resp.URI = uri
	resp.Count = len(candidates)
	return resp, http.StatusOK, nil
}

func bucketTmpBaseDir() string {
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat("/tmp"); err == nil && fi.IsDir() {
			return "/tmp"
		}
	}
	return os.TempDir()
}

func createGorgeSymlinkBasket(now time.Time, items []bucketCandidate) (string, []string, error) {
	baseDir := bucketTmpBaseDir()
	ts := now.Local().Format("20060102_150405")

	var stagingDir string
	for range 16 {
		var rnd [2]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return "", nil, err
		}
		cand := filepath.Join(baseDir, fmt.Sprintf("gorge_%s_%s", ts, hex.EncodeToString(rnd[:])))
		err := os.Mkdir(cand, 0o700)
		if err == nil {
			if cerr := os.Chmod(cand, 0o700); cerr != nil {
				_ = os.Remove(cand)
				return "", nil, cerr
			}
			stagingDir = cand
			break
		}
		if !os.IsExist(err) {
			return "", nil, err
		}
	}
	if stagingDir == "" {
		return "", nil, errors.New("unable to allocate unique /tmp/gorge_* directory")
	}

	usedNames := make(map[string]bool, len(items))
	staged := make([]string, 0, len(items))
	cleanup := func() {
		for _, p := range staged {
			_ = os.Remove(p)
		}
		_ = os.Remove(stagingDir)
	}

	for _, item := range items {
		destName := chooseStagedBucketFilename(item, usedNames)
		destPath := filepath.Join(stagingDir, destName)
		if err := os.Symlink(item.resolvedPath, destPath); err != nil {
			cleanup()
			return "", nil, err
		}
		staged = append(staged, destPath)
	}
	return stagingDir, staged, nil
}

func chooseStagedBucketFilename(item bucketCandidate, used map[string]bool) string {
	base := filepath.Base(item.cleanPath)
	lowBase := strings.ToLower(base)
	if genericTranscriptBasenames[lowBase] {
		short := sanitizeBucketToken(digest.Short(item.ent.meta.ID))
		h := sanitizeBucketToken(item.ent.meta.Harness)
		if h != "" && short != "" {
			base = h + "-" + short + "-" + base
		} else if short != "" {
			base = short + "-" + base
		}
	}
	if !used[base] {
		used[base] = true
		return base
	}
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for idx := 2; ; idx++ {
		cand := fmt.Sprintf("%s-%d%s", stem, idx, ext)
		if !used[cand] {
			used[cand] = true
			return cand
		}
	}
}

func sanitizeBucketToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (l *DesktopLauncher) launchBucket(spec LaunchSpec) (OpenResponse, error) {
	if strings.TrimSpace(spec.PointerPath) == "" || strings.TrimSpace(spec.URI) == "" {
		return OpenResponse{}, errors.New("empty bucket pointer")
	}
	copied := false
	if !spec.SkipHostClipboard {
		cleanEnv := SanitizeDesktopEnv(l.environ())
		copyFn := l.copyBucket
		if copyFn == nil {
			copyFn = defaultCopyBucketClipboard
		}
		copied = copyFn(l.goos, spec.URIList, spec.PointerPath, cleanEnv)
	}
	return OpenResponse{
		OK:              true,
		Action:          "bucketed",
		Target:          "bucket",
		Harness:         spec.Harness,
		ID:              spec.ID,
		ShortID:         spec.ShortID,
		PointerPath:     spec.PointerPath,
		URI:             spec.URI,
		Count:           spec.Count,
		ClipboardCopied: copied,
	}, nil
}

// defaultCopyBucketClipboard copies text/uri-list to the Wayland or X11
// clipboard using /dev/null stdout/stderr file descriptors so X11 selection
// daemons (such as xclip's forked child) can never hold Go pipes open.
func defaultCopyBucketClipboard(goos, uriList, pointerPath string, env []string) bool {
	if uriList == "" {
		return false
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer func() { _ = devNull.Close() }()

	runCopy := func(bin string, args []string, input string, runEnv []string) bool {
		resolvedBin, lookErr := lookPathInEnv(bin, runEnv)
		if lookErr != nil || resolvedBin == "" {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), clipboardCopyTimeout)
		defer cancel()
		cmd := proc.CommandContext(ctx, resolvedBin, args...)
		cmd.Env = runEnv
		cmd.Stdin = strings.NewReader(input)
		cmd.Stdout = devNull
		cmd.Stderr = devNull
		return cmd.Run() == nil
	}

	if goos == "darwin" {
		return runCopy("pbcopy", nil, pointerPath, env)
	}
	if goos == "windows" {
		return false
	}

	// Only invoke wl-copy when an active Wayland compositor is actually present.
	if envValue(env, "WAYLAND_DISPLAY") != "" {
		if runCopy("wl-copy", []string{"-t", "text/uri-list"}, uriList, env) {
			return true
		}
	}

	disp := strings.TrimSpace(envValue(env, "DISPLAY"))
	if disp == "" {
		return false
	}
	if runCopy("xclip", []string{"-i", "-selection", "clipboard", "-t", "text/uri-list"}, uriList, env) {
		// Also populate X11 PRIMARY with the plain filesystem path so Shift+Insert
		// in st/herdr pastes the path without clobbering CLIPBOARD's text/uri-list.
		if pointerPath != "" {
			_ = runCopy("xclip", []string{"-i", "-selection", "primary"}, pointerPath, env)
		}
		return true
	}
	return false
}
