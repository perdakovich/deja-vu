package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/atomicfile"
	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/usage"
)

// policyStatusLine names which paths a trust rule switches off, for the one
// line that is always on screen. Silence is wrong when the reader's own
// searches are withheld, and "activates nothing" is wrong when only the
// automatic path is (#1012, #1102).
func policyStatusLine() string {
	pol := policy.Load()
	off := make([]string, 0, 3)
	for _, a := range []string{policy.ActivationAuto, policy.ActivationSearch, policy.ActivationMCP} {
		if pol.Describe(a) == "nothing activates" {
			off = append(off, a)
		}
	}
	switch len(off) {
	case 0:
		return ""
	case 3:
		return "deja · off here · the trust policy activates nothing (`deja doctor`)"
	default:
		return "deja · " + strings.Join(off, "+") + " off · the trust policy (`deja doctor`)"
	}
}

const defaultStatuslineBudget = 450 * time.Millisecond

func statuslineBudget() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("DEJA_STATUSLINE_TIMEOUT")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil {
			return d
		}
		if ms, err := strconv.Atoi(raw); err == nil {
			return time.Duration(ms) * time.Millisecond
		}
	}
	if testing.Testing() {
		return 0
	}
	return defaultStatuslineBudget
}

func statuslineCacheDir(dir string) string {
	return strings.TrimSuffix(dir, string(filepath.Separator)) + ".slcache"
}

func statuslineCacheKey(in transcriptSource) string {
	sid := strings.TrimSpace(in.SessionID)
	if sid == "" {
		sid = strings.TrimSpace(in.KimiSessionID)
	}
	if sid == "" && strings.TrimSpace(in.TranscriptPath) != "" {
		sid = strings.TrimSuffix(filepath.Base(strings.TrimSpace(in.TranscriptPath)), ".jsonl")
	}
	sid = sanitizeStatuslineKey(sid)
	if col := strings.TrimSpace(os.Getenv("COLUMNS")); col != "" {
		return fmt.Sprintf("%s_c%d.txt", sid, statuslineWidthFor(in))
	}
	w := in.Width
	if w < 0 {
		w = 0
	}
	return fmt.Sprintf("%s_%d.txt", sid, w)
}

func sanitizeStatuslineKey(s string) string {
	if s == "" || s[0] == '.' || len(s) > 96 {
		return "default"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return "default"
		}
	}
	return s
}

func statuslineCachePath(dir string, in transcriptSource) string {
	return filepath.Join(statuslineCacheDir(dir), statuslineCacheKey(in))
}

func statuslineStatSig(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return "-"
	}
	return strconv.FormatInt(fi.Size(), 10) + ":" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
}

func statuslineFingerprint(dir string) string {
	base := strings.TrimSuffix(dir, string(filepath.Separator))
	today := time.Now().Format("2006-01-02")
	policyPath := policy.Path()
	policySig := "-"
	if policyPath != "" {
		policySig = policyPath + "=" + statuslineStatSig(policyPath)
	}
	return strings.Join([]string{
		today,
		statuslineStatSig(filepath.Join(dir, "manifest.gob")),
		statuslineStatSig(usage.Path(dir)),
		statuslineStatSig(base + ".injections.jsonl"),
		policySig,
		os.Getenv("DEJA_AUTORECALL_LOCAL_ONLY"),
	}, "|")
}

func readStatuslineCache(dir string, in transcriptSource) (fp, line string, ok bool) {
	b, err := os.ReadFile(statuslineCachePath(dir, in))
	if err != nil {
		return "", "", false
	}
	s := string(b)
	hdr, rest, found := strings.Cut(s, "\n")
	if !found {
		return "", "", false
	}
	rest = strings.TrimRight(rest, "\r\n")
	if rest == "" {
		return "", "", false
	}
	return hdr, rest, true
}

func writeStatuslineCache(dir string, in transcriptSource, fp, line string) {
	if line == "" || os.Getenv("DEJA_STATUSLINE_NOCACHE") != "" {
		return
	}
	p := statuslineCachePath(dir, in)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return
	}
	_ = atomicfile.Write(p, []byte(fp+"\n"+line+"\n"), 0o600)
}

// runStatusline prints one line for a status bar: how much memory deja served
// to agents today, and what earlier sessions decided about the file this one
// is working on. It must stay fast and quiet — no lock, no fork, no record
// read — because status bars call it constantly. Since #581 it does read the
// manifest: measured at 2 ms cold on a 1149-session store, and it is one file
// rather than the log.
func runStatusline(dir string, stdin io.Reader, stdout io.Writer) error {
	in := readStatuslineInput(stdin)
	budget := statuslineBudget()
	if budget <= 0 {
		fmt.Fprint(stdout, renderStatusline(dir, in))
		return nil
	}
	ch := make(chan string, 1)
	go func() {
		ch <- renderStatusline(dir, in)
	}()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case line := <-ch:
		fmt.Fprint(stdout, line)
	case <-timer.C:
		if _, cached, ok := readStatuslineCache(dir, in); ok {
			fmt.Fprint(stdout, cached)
		}
	}
	return nil
}

func renderStatusline(dir string, in transcriptSource) string {
	// A first build takes a while and runs detached. The status bar is the
	// one surface the user is already looking at, so the build reports there
	// instead of leaving them to wonder why recall is quiet.
	if st := readWarmupStatus(dir); st != nil {
		return fmt.Sprintf("deja %s %s", warmupBar(st), st.progress())
	}
	// A build asked for moments ago has not published progress yet, and until
	// it does this said "no recalls yet today" — a normal day, while the index
	// on disk is one this build cannot read (#879).
	if warmupJustRequested(dir) {
		// Requiring a manifest here left the very minute after install — the
		// first build, no index yet — reading "no recalls yet today", a normal
		// quiet day (#925). The same guard #909 took off the hook.
		if index.HasManifest(dir) {
			return "deja · rebuilding the index · recall is quiet until it finishes"
		}
		return "deja · indexing your history · recall starts when it finishes"
	}
	fp := statuslineFingerprint(dir)
	if os.Getenv("DEJA_STATUSLINE_NOCACHE") == "" {
		if cachedFP, cachedLine, ok := readStatuslineCache(dir, in); ok && cachedFP == fp {
			return cachedLine
		}
	}
	line := computeStatusline(dir, in)
	writeStatuslineCache(dir, in, fp, line)
	return line
}

func computeStatusline(dir string, in transcriptSource) string {
	// A rule that activates nothing turns memory off everywhere, and the line
	// people always have on screen read the same as an ordinary quiet day:
	// "no recalls yet today" is true and says nothing about why it will stay
	// true (#1012).
	// Name the path that is off rather than generalising one rule to all of
	// them: an `auto` rule said "activates nothing" while search and MCP still
	// answered, and a `search` rule said nothing at all (#1102).
	if line := policyStatusLine(); line != "" {
		return withFileMemory(dir, in, line)
	}
	// One read for the whole line: it renders on every prompt, and two passes
	// over the log can also straddle a write and print numbers that were never
	// true together (#2224).
	n := usage.StatusCounters(dir)
	recalls, bytes, injected := n.Recalls, n.Bytes, n.Injected
	// An index that cannot answer on a machine that has history to answer
	// from: a cleared cache, a directory someone moved, a volume not mounted,
	// or a store the last build left damaged. Recall answers nothing until it
	// is rebuilt, and this line — the surface somebody is already watching —
	// read as an ordinary quiet day (#2419). The history is what separates it
	// from a fresh install, where there is nothing to index and the session
	// start already says so (#2407).
	if indexNeedsRebuild(dir) && !noAgentHistoryFound() {
		return withFileMemory(dir, in, "deja · the index cannot answer · recall is quiet until `deja index` rebuilds it")
	}
	if recalls == 0 {
		// Injections are not recalls, but they are the whole day for someone
		// who lives on auto-recall: saying "0 B injected" while memory has
		// been arriving since morning is the kind of untrue line #1403 is
		// about.
		if injected > 0 {
			line := fmt.Sprintf("deja · no recalls yet today · %s injected", humanBytes(int64(injected)))
			if raw := n.RawToday; raw/int64(injected) >= 2 {
				line += fmt.Sprintf(" · ~%d× less than replaying", raw/int64(injected))
			}
			return withFileMemory(dir, in, line)
		}
		if wr, wb := n.WeekRecalls, n.WeekBytes; wr > 0 {
			// The line below this one already branches at one; this one said
			// "1 agent recalls" all day, on the surface the reader looks at
			// most (#1600).
			return withFileMemory(dir, in, fmt.Sprintf("deja · quiet today · %d agent recall%s, %s re-used this week",
				wr, pluralS(wr), humanBytes(int64(wb))))
		}
		return withFileMemory(dir, in, "deja · no recalls yet today · 0 B injected")
	}
	noun := "recalls"
	if recalls == 1 {
		noun = "recall"
	}
	line := fmt.Sprintf("deja · %d %s · %s ctx today · %s injected", recalls, noun, humanBytes(int64(bytes)), humanBytes(int64(injected)))
	if raw := n.ServedRawToday; bytes > 0 && raw/int64(bytes) >= 2 {
		line += fmt.Sprintf(" · ~%d× less than replaying", raw/int64(bytes))
	}
	return withFileMemory(dir, in, line)
}

// warmupBar draws the build as a bar rather than a bare percentage: a status
// line is read at a glance, and a moving bar reads as progress where a number
// reads as noise. Width is fixed so the line does not jitter between frames.
func warmupBar(st *warmupStatus) string {
	const width = 10
	filled := 0
	if st.Total > 0 {
		filled = min(width*st.Done/st.Total, width)
	}
	return "▕" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "▏"
}

// pipedStdin reports whether anything was actually piped in. An interactive
// terminal has not, and reading it would block until the user typed.
func pipedStdin(r io.Reader) bool {
	if f, ok := r.(*os.File); ok {
		if fi, err := f.Stat(); err != nil || fi.Mode()&os.ModeCharDevice != 0 {
			return false
		}
	}
	return true
}
