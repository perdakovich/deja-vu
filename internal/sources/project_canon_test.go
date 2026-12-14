package sources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/model"
)

func TestCanonicalProjectNameAndForDir(t *testing.T) {
	home := filepath.Join(t.TempDir(), "alice")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DEJA_UMBRELLA_ROOTS", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	// Create real workspace directories, including a hyphenated repo and a symlink.
	beanpDir := filepath.Join(home, "Projects", "beanp")
	dejaDir := filepath.Join(home, "src", "github.com", "example-org", "deja-vu")
	homelabReal := filepath.Join(home, "source", "homelab-infra")
	for _, d := range []string{beanpDir, dejaDir, homelabReal} {
		if err := os.MkdirAll(filepath.Join(d, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	homelabLink := filepath.Join(home, "Projects", "homelab")
	if runtime.GOOS != "windows" {
		if err := os.Symlink(homelabReal, homelabLink); err != nil {
			t.Fatal(err)
		}
	}

	// Create a live linked worktree under ~/.t3/worktrees/deja-vu/t3-live123.
	liveWT := filepath.Join(home, ".t3", "worktrees", "deja-vu", "t3-live123")
	makeLinkedWorktreeFixture(t, dejaDir, liveWT, "t3-live123", false, true, false)

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"global wildcard", "*", "*"},
		{"empty", "", ""},
		{"gvfs raw", "/run/user/1000/gvfs/sftp:host=files.example,user=root/srv/app", ""},
		{"gvfs encoded", "projects/run-user-1000-gvfs-sftp-host-files.example", ""},
		{"gvfs proto", "gvfs/sftp:host=files.example", ""},
		{"ephemeral tmp", "/tmp/ai", ""},
		{"ephemeral var tmp", "/var/tmp/scratch", ""},
		{"ephemeral short tmp/ai", "tmp/ai", ""},
		{"home umbrella path", home, ""},
		{"home umbrella tilde", "~", ""},
		{"home umbrella parent/base", "home/alice", ""},
		{"abs beanp", beanpDir, "beanp"},
		{"tilde beanp", "~/Projects/beanp", "beanp"},
		{"rel Projects/beanp", "Projects/beanp", "beanp"},
		{"rel source/beanp", "source/beanp", "beanp"},
		{"abs deja-vu", dejaDir, "deja-vu"},
		{"hyphenated mis-split deja/vu", "deja/vu", "deja-vu"},
		{"live t3 worktree", liveWT, "deja-vu"},
		{"synthetic t3 worktree", filepath.Join(home, ".t3", "worktrees", "deja-vu", "t3-deadbeef"), "deja-vu"},
		{"synthetic claude worktree", filepath.Join(home, "Projects", "deja-vu", ".claude", "worktrees", "agent-1"), "deja-vu"},
		{"synthetic deja-wt", filepath.Join(home, "Projects", "beanp", ".deja-wt", "exp-2"), "beanp"},
		{"synthetic gemini worktree", filepath.Join(home, ".gemini", "antigravity-cli", "worktrees", "beanp", "wt-9"), "beanp"},
		{"rel source/homelab-infra", "source/homelab-infra", "homelab-infra"},
		{"windows path", `C:\Users\alice\work\my-repo`, "my-repo"},
		{"plain label", "beanp", "beanp"},
		{"file URI", "file://" + filepath.ToSlash(beanpDir), "beanp"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CanonicalProjectName(tc.in); got != tc.want {
				t.Fatalf("CanonicalProjectName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	if runtime.GOOS != "windows" {
		if got := CanonicalProjectForDir(homelabLink); got != "homelab-infra" {
			t.Fatalf("CanonicalProjectForDir(symlink %q) = %q, want homelab-infra", homelabLink, got)
		}
		if got := CanonicalProjectName("Projects/homelab"); got != "homelab-infra" {
			t.Fatalf("CanonicalProjectName(Projects/homelab symlink) = %q, want homelab-infra", got)
		}
	}

	// Alias override must win over canonical basename.
	aliasDir := filepath.Dir(ProjectAliasPath())
	if err := os.MkdirAll(aliasDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ProjectAliasPath(), []byte(beanpDir+" = bean-custom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := CanonicalProjectForDir(beanpDir); got != "bean-custom" {
		t.Fatalf("CanonicalProjectForDir with alias = %q, want bean-custom", got)
	}
}

func TestIsUmbrellaRoot(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "alice")
	extra := filepath.Join(base, "umbrella-ws")
	child := filepath.Join(extra, "beanp")
	for _, d := range []string{home, extra, child} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DEJA_UMBRELLA_ROOTS", extra)

	if !IsUmbrellaRoot(home) {
		t.Fatalf("IsUmbrellaRoot($HOME without .git) = false, want true")
	}
	if !IsUmbrellaRoot("~") {
		t.Fatalf("IsUmbrellaRoot(~) = false, want true")
	}
	if !IsUmbrellaRoot(extra) {
		t.Fatalf("IsUmbrellaRoot(DEJA_UMBRELLA_ROOTS entry) = false, want true")
	}
	if IsUmbrellaRoot(child) {
		t.Fatalf("IsUmbrellaRoot(child repo %q) = true, want false", child)
	}

	if runtime.GOOS != "windows" {
		sym := filepath.Join(base, "umbrella-link")
		if err := os.Symlink(extra, sym); err != nil {
			t.Fatal(err)
		}
		if !IsUmbrellaRoot(sym) {
			t.Fatalf("IsUmbrellaRoot(symlink to umbrella) = false, want true")
		}
	}

	// When $HOME contains a .git directory, $HOME is no longer an automatic umbrella root
	// unless explicitly listed in DEJA_UMBRELLA_ROOTS.
	if err := os.MkdirAll(filepath.Join(home, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if IsUmbrellaRoot(home) {
		t.Fatalf("IsUmbrellaRoot($HOME with .git) = true, want false")
	}
	t.Setenv("DEJA_UMBRELLA_ROOTS", home+string(os.PathListSeparator)+extra)
	if !IsUmbrellaRoot(home) {
		t.Fatalf("IsUmbrellaRoot($HOME explicitly in DEJA_UMBRELLA_ROOTS) = false, want true")
	}
}

func TestClaudeGVFSAndT3WorktreeCollapse(t *testing.T) {
	home := filepath.Join(t.TempDir(), "alice")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DEJA_UMBRELLA_ROOTS", "")

	// GVFS sanitization in both CWD and encoded Claude folder decoding.
	for _, gvfs := range []string{
		"/run/user/1000/gvfs/sftp:host=files.example,user=root/srv/app",
		"gvfs/sftp:host=files.example",
	} {
		if got := CWDProjectName(gvfs); got != "" {
			t.Errorf("CWDProjectName(%q) = %q, want empty", gvfs, got)
		}
	}
	for _, enc := range []string{
		"-run-user-1000-gvfs-sftp-host-files.example-user-root-srv-app",
		"projects/run-user-1000-gvfs-sftp-host-files.example",
	} {
		if got := decodeProjectBase(enc); got != "" {
			t.Errorf("decodeProjectBase(%q) = %q, want empty", enc, got)
		}
	}

	// .t3/worktrees/<repo>/* raw and encoded collapse.
	if got := CWDProjectName("/home/alice/.t3/worktrees/deja-vu/t3-deadbeef1234"); got != "deja-vu" {
		t.Errorf("CWDProjectName(.t3 worktree) = %q, want deja-vu", got)
	}
	if got := decodeProjectBase("-home-alice--t3-worktrees-deja-vu-t3-deadbeef1234"); got != "deja-vu" {
		t.Errorf("decodeProjectBase(encoded .t3 worktree) = %q, want deja-vu", got)
	}
	if got := decodeProjectBase("-home-alice--gemini-antigravity-cli-worktrees-beanp-wt-42"); got != "beanp" {
		t.Errorf("decodeProjectBase(encoded .gemini worktree) = %q, want beanp", got)
	}
}

func TestTidyNotesFileIdempotentAndPreservesFields(t *testing.T) {
	home := filepath.Join(t.TempDir(), "alice")
	dejaRepo := filepath.Join(home, "Projects", "deja-vu")
	if err := os.MkdirAll(filepath.Join(dejaRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DEJA_UMBRELLA_ROOTS", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	notesPath := filepath.Join(home, "notes.jsonl")
	encLine1 := "enc:v1:dGVzdC1lbmNyeXB0ZWQtcGF5bG9hZA=="
	encLine2 := "deja:v1:dGVzdC1lbmNyeXB0ZWQtcGF5bG9hZA=="
	lines := []string{
		`{"ts":"2026-11-01T10:00:00.123456Z","project":"` + filepath.ToSlash(filepath.Join(home, "Projects", "beanp")) + `","text":"keep beanp clean","tags":["ops"]}`,
		`{"ts":"2026-11-02T10:00:00Z","project":"Projects/beanp","text":"same beanp"}`,
		`{"ts":"2026-11-03T10:00:00Z","project":"source/beanp","text":"another beanp"}`,
		`{"ts":"2026-11-04T10:00:00Z","project":"deja/vu","text":"hyphenated repo","kind":"promoted","session":"claude:s1","state":"accepted","title":"decision","src_ts":"2026-11-03T09:00:00Z"}`,
		`{"ts":"2026-11-05T10:00:00Z","project":"/home/alice/.t3/worktrees/deja-vu/t3-abc123","text":"from worktree"}`,
		`{"ts":"2026-11-06T10:00:00Z","project":"projects/run-user-1000-gvfs-sftp-host-files.example","text":"from gvfs"}`,
		`{"ts":"2026-11-07T10:00:00Z","project":"alice","text":"from home umbrella"}`,
		`{"ts":"2026-11-08T10:00:00Z","project":"home/alice","text":"from home/alice"}`,
		`{"ts":"2026-11-09T10:00:00Z","project":"beanp","text":"already clean"}`,
		encLine1,
		encLine2,
	}
	origBody := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(notesPath, []byte(origBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// Dry run must report changes without touching the file.
	dry, err := TidyNotesFile(notesPath, true)
	if err != nil {
		t.Fatalf("TidyNotesFile(dryRun=true): %v", err)
	}
	if dry.TotalLines != len(lines) || dry.Changed != 8 || dry.Encrypted != 2 || dry.BackupPath != "" {
		t.Fatalf("dry report = %+v, want TotalLines=%d Changed=8 Encrypted=2 BackupPath=''", dry, len(lines))
	}
	afterDry, err := os.ReadFile(notesPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterDry) != origBody {
		t.Fatal("dryRun modified notes.jsonl")
	}

	// Real run rewrites atomically and writes a backup.
	rep, err := TidyNotesFile(notesPath, false)
	if err != nil {
		t.Fatalf("TidyNotesFile(dryRun=false): %v", err)
	}
	if rep.Changed != 8 || rep.BackupPath == "" {
		t.Fatalf("real report = %+v, want Changed=8 with BackupPath", rep)
	}
	bakBytes, err := os.ReadFile(rep.BackupPath)
	if err != nil || string(bakBytes) != origBody {
		t.Fatalf("backup mismatch: err=%v len=%d", err, len(bakBytes))
	}

	// Inspect rewritten lines.
	rewrittenBytes, err := os.ReadFile(notesPath)
	if err != nil {
		t.Fatal(err)
	}
	gotLines := strings.Split(strings.TrimSuffix(string(rewrittenBytes), "\n"), "\n")
	if len(gotLines) != len(lines) {
		t.Fatalf("rewritten line count = %d, want %d", len(gotLines), len(lines))
	}
	if gotLines[len(gotLines)-2] != encLine1 || gotLines[len(gotLines)-1] != encLine2 {
		t.Fatalf("encrypted lines altered: got %q, %q", gotLines[len(gotLines)-2], gotLines[len(gotLines)-1])
	}

	wantProjects := []string{"beanp", "beanp", "beanp", "deja-vu", "deja-vu", "*", "*", "*", "beanp"}
	for i, wantProj := range wantProjects {
		var m map[string]any
		if uerr := json.Unmarshal([]byte(gotLines[i]), &m); uerr != nil {
			t.Fatalf("line %d invalid JSON: %v\n%s", i+1, uerr, gotLines[i])
		}
		if gotProj, _ := m["project"].(string); gotProj != wantProj {
			t.Errorf("line %d project = %q, want %q (line=%s)", i+1, gotProj, wantProj, gotLines[i])
		}
	}
	// Verify promoted note fields survived intact.
	var promoted map[string]any
	if err = json.Unmarshal([]byte(gotLines[3]), &promoted); err != nil {
		t.Fatal(err)
	}
	if promoted["ts"] != "2026-11-04T10:00:00Z" || promoted["kind"] != "promoted" ||
		promoted["session"] != "claude:s1" || promoted["state"] != "accepted" ||
		promoted["src_ts"] != "2026-11-03T09:00:00Z" {
		t.Fatalf("promoted fields altered: %+v", promoted)
	}

	// Second run must be 100% idempotent (0 changes, no new backup).
	second, err := TidyNotesFile(notesPath, false)
	if err != nil {
		t.Fatalf("second TidyNotesFile: %v", err)
	}
	if second.Changed != 0 || second.BackupPath != "" {
		t.Fatalf("second run was not idempotent: %+v", second)
	}
}

func TestCanonicalProjectNamePreservesOriginsNamespacesAndGVFSRepo(t *testing.T) {
	imp := model.ImportedPrefix + "peer/Projects/app"
	if got := CanonicalProjectName(imp); got != imp {
		t.Errorf("CanonicalProjectName(%q) = %q, want %q (must preserve imported origin)", imp, got, imp)
	}
	rep := model.RepoOriginPrefix + "org/Projects/app"
	if got := CanonicalProjectName(rep); got != rep {
		t.Errorf("CanonicalProjectName(%q) = %q, want %q (must preserve repo origin)", rep, got, rep)
	}
	if got := CanonicalProjectName("clients/acme/api"); got != "clients/acme/api" {
		t.Errorf("CanonicalProjectName(clients/acme/api) = %q, want clients/acme/api", got)
	}
	if got := CanonicalProjectName("clients/beta/api"); got != "clients/beta/api" {
		t.Errorf("CanonicalProjectName(clients/beta/api) = %q, want clients/beta/api", got)
	}
	if IsGVFSPath("/home/alice/Projects/gvfs") {
		t.Error("IsGVFSPath rejected legitimate repo named gvfs")
	}
	if !IsGVFSPath("/run/user/1000/gvfs/sftp:host=files.example/opt/app") {
		t.Error("IsGVFSPath missed /run/user/1000/gvfs mount")
	}
}
