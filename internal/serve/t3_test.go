package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
)

func TestResearchModeTransmuteSeedForCrvAndT3(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("DEJA_TRANSMUTE_DIR", filepath.Join(tmp, "transmute"))

	t0 := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	longMSTK := "https://www.google.com/?udm=50&mstk=" + strings.Repeat("AUtExfBNI4aUSwPP", 20) + "&q=void+systemd+musl"
	obfuscatedToken := "ghp_0123456789\u200babcdefghij\rklmnopqrstuvwxyzAB"

	sess := model.Session{
		Harness: "ai-mode",
		ID:      "02202fb041b40ef8",
		Title:   "void linux systemd musl",
		Started: t0,
		Updated: t0.Add(15 * time.Minute),
		Messages: []model.Message{
			{Role: model.RoleUser, Text: "void linux systemd musl", Time: t0},
			{
				Role: model.RoleAssistant,
				Text: "<details><summary>Deep Research thinking process</summary>\nHIDDEN_DEEP_RESEARCH_TRACE\n</details>\n\n" +
					"b;placeholder1b;_5YIea-yQHML_7_UP3puR2Ao_170;571;\n" +
					"Void Linux uses runit and ships glibc and musl branches.\n\n" +
					"Sources:\n" +
					"- [Void Handbook: musl](https://docs.voidlinux.org/installation/musl.html) `(docs.voidlinux.org)` — musl is a lightweight libc...\n" +
					"- [YouTube Video](https://www.youtube.com/watch?v=rRFIlBIYCBY) `(youtube.com)` — video transcript...\n",
				Time: t0.Add(time.Minute),
			},
			{Role: model.RoleUser, Text: "systemd 259 added musl support recently, check token " + obfuscatedToken, Time: t0.Add(5 * time.Minute)},
			{
				Role: model.RoleAssistant,
				Text: "Yes, upstream systemd 259 added experimental `-Dlibc=musl` support, though Void keeps runit.\n\n" +
					"Are you planning a desktop VM experiment or an embedded musl image?\n\n" +
					"Sources:\n" +
					"- [make systemd more musl friendly · Issue #37779](https://github.com/systemd/systemd/issues/37779) `(github.com)` — richfelker commented...\n" +
					"- [Void Handbook: musl](https://docs.voidlinux.org/installation/musl.html) `(docs.voidlinux.org)` — duplicate link...\n" +
					"- [Google Search Redirect](https://www.google.com/search?q=void+musl)\n",
				Time: t0.Add(6 * time.Minute),
			},
		},
	}

	opts := TransmuteOptions{
		Target: "t3",
		WebURL: longMSTK,
	}
	spinePath, err := WriteTransmuteSpineFile(sess, opts)
	if err != nil {
		t.Fatalf("WriteTransmuteSpineFile: %v", err)
	}
	opts.SpinePath = spinePath

	seed := BuildTransmuteSeed(sess, opts)
	if !strings.HasPrefix(seed, "[deja-transmute: v2 op=handoff src=ai-mode:02202fb041b40ef8 to=t3]\n") {
		t.Fatalf("unexpected provenance header:\n%s", seed)
	}
	for _, want := range []string{
		"You are continuing a ai-mode research thread (ai-mode:02202fb041b40ef8",
		"in T3 Code.",
		"Full dialogue spine (lossless): @" + spinePath,
		"## Recent Turns",
		"## Open Questions & Decisions",
		"Are you planning a desktop VM experiment or an embedded musl image?",
		"## Key Sources",
		"https://github.com/systemd/systemd/issues/37779",
		"https://docs.voidlinux.org/installation/musl.html",
		"Synthesize the current research state in 3-5 crisp bullets",
	} {
		if !strings.Contains(seed, want) {
			t.Errorf("T3 research seed missing %q:\n%s", want, seed)
		}
	}
	for _, bad := range []string{
		"HIDDEN_DEEP_RESEARCH_TRACE",
		"placeholder1b",
		"mstk=AUtExfBNI4aUSwPP", // 400B AI-mode URL must stay in @spine.md, not inline seed
		"https://www.google.com/search?q=void+musl",
		"ghp_0123456789abcdefghijklmnopqrstuvwxyzAB",
		"Confirm you have this context in 1-2 lines and wait",
		"Touched files:",
	} {
		if strings.Contains(seed, bad) {
			t.Errorf("T3 research seed leaked %q:\n%s", bad, seed)
		}
	}
	// Deduplicated: docs.voidlinux.org appears only once in Key Sources, ranked after github.com.
	if strings.Count(seed, "https://docs.voidlinux.org/installation/musl.html") != 1 {
		t.Errorf("expected deduplicated docs.voidlinux.org link, got:\n%s", seed)
	}
	if strings.Index(seed, "github.com/systemd/systemd/issues/37779") > strings.Index(seed, "youtube.com/watch") {
		t.Errorf("expected github.com ranked above youtube.com in Key Sources:\n%s", seed)
	}

	// Lossless @spine.md retains the canonical Google AI-Mode URL AND deduplicated Key Sources.
	spineRaw, err := os.ReadFile(spinePath)
	if err != nil {
		t.Fatal(err)
	}
	spineDoc := string(spineRaw)
	if !strings.Contains(spineDoc, "Source URL: "+longMSTK) {
		t.Errorf("spine doc missing full canonical AI-mode Source URL")
	}
	if !strings.Contains(spineDoc, "## Key Sources") {
		t.Errorf("spine doc missing Key Sources section")
	}
	if strings.Contains(spineDoc, "HIDDEN_DEEP_RESEARCH_TRACE") {
		t.Errorf("spine doc leaked Deep Research thinking block")
	}
}

func TestResolveT3ProjectArgHierarchyAndFallbacks(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repoReal := filepath.Join(tmp, "src", "deja-vu")
	repoSymlink := filepath.Join(home, "Projects", "deja-vu")
	scratch := filepath.Join(home, ".t3", "scratch")
	for _, d := range []string{home, repoReal, filepath.Dir(repoSymlink), scratch} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink(repoReal, repoSymlink)

	projects := []T3Project{
		{ID: "proj-huuh", Title: "huuh", WorkspaceRoot: home, IsUmbrella: true},
		{ID: "proj-deja", Title: "deja-vu", WorkspaceRoot: repoReal},
		{ID: "proj-scratch", Title: "No project", WorkspaceRoot: scratch, IsScratch: true},
	}

	// 1. Symlinked WorkDir resolves to non-umbrella repo project, not umbrella.
	arg, proj, err := resolveT3ProjectArg(projects, "", repoSymlink, "", "", home, false)
	if err != nil || arg != "proj-deja" || proj.Title != "deja-vu" {
		t.Fatalf("symlink workDir resolved (%q, %+v, %v), want proj-deja", arg, proj, err)
	}

	// 2. Worktree path resolves to repo project by name.
	wtPath := filepath.Join(home, ".t3", "worktrees", "deja-vu", "t3-deadbeef")
	arg, proj, err = resolveT3ProjectArg(projects, "", wtPath, "", "", home, false)
	if err != nil || arg != "proj-deja" {
		t.Fatalf("worktree path resolved (%q, %+v, %v), want proj-deja", arg, proj, err)
	}

	// 3. Flat .crv session (no workDir, no project) defaults to umbrella project (`huuh`).
	arg, proj, err = resolveT3ProjectArg(projects, "", "", "", "", home, false)
	if err != nil || arg != "proj-huuh" || proj.Title != "huuh" {
		t.Fatalf("flat .crv resolved (%q, %+v, %v), want umbrella proj-huuh", arg, proj, err)
	}

	// 4. DEJA_T3_DEFAULT_PROJECT overrides umbrella fallback.
	arg, proj, err = resolveT3ProjectArg(projects, "", "", "", "No project", home, false)
	if err != nil || arg != "proj-scratch" {
		t.Fatalf("env default resolved (%q, %+v, %v), want proj-scratch", arg, proj, err)
	}

	// 5. Explicit override by title wins over WorkDir.
	arg, proj, err = resolveT3ProjectArg(projects, "No project", repoReal, "deja-vu", "", home, false)
	if err != nil || arg != "proj-scratch" {
		t.Fatalf("explicit override resolved (%q, %+v, %v), want proj-scratch", arg, proj, err)
	}

	// 6. Unknown explicit project returns helpful error listing registered names on CLI,
	//    and refuses arbitrary existing host directories when restrictToRegistered is true (HTTP).
	if _, _, err := resolveT3ProjectArg(projects, "nonexistent", "", "", "", home, false); err == nil || !strings.Contains(err.Error(), "deja-vu") {
		t.Fatalf("expected error naming registered projects, got %v", err)
	}
	if _, _, err := resolveT3ProjectArg(projects, tmp, "", "", "", home, true); err == nil || strings.Contains(err.Error(), "deja-vu") {
		t.Fatalf("expected HTTP restrictToRegistered refusal without listing projects, got %v", err)
	}
	if _, _, err := resolveT3ProjectArg(projects, "--output-schema=/etc/passwd", "", "", "", home, false); err == nil {
		t.Fatalf("expected leading-dash flag injection refusal")
	}
}

func TestDesktopLauncherLaunchT3AndHTTPProjectsAPI(t *testing.T) {
	tmp := t.TempDir()
	t3Home := filepath.Join(tmp, ".t3")
	userData := filepath.Join(t3Home, "userdata")
	if err := os.MkdirAll(userData, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userData, "environment-id"), []byte("env-test-1234\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotBin string
	var gotArgs []string
	var gotStdin string
	launcher := &DesktopLauncher{
		lookPath: func(bin string, _ []string) (string, error) {
			if bin == "t3" {
				return "/fake/bin/t3", nil
			}
			return "", os.ErrNotExist
		},
		environ: func() []string {
			return []string{"HOME=" + tmp, "DEJA_T3_HOME=" + t3Home, "PATH=/fake/bin"}
		},
		homeDir: func() string { return tmp },
		runT3: func(_ context.Context, bin string, args []string, stdin string, _ []string) ([]byte, []byte, error) {
			gotBin = bin
			gotArgs = append([]string(nil), args...)
			gotStdin = stdin
			return []byte(`{"threadId":"thr-999","projectId":"proj-1","link":"https://app.t3.codes/threads/env-test-1234/thr-999"}`), nil, nil
		},
	}

	resp, err := launcher.Launch(context.Background(), LaunchSpec{
		Harness:    "ai-mode",
		ID:         "02202fb041b40ef8",
		ShortID:    "02202fb0",
		Target:     "transmute",
		Launcher:   "t3",
		Seed:       "[deja-transmute: v2 op=handoff src=ai-mode:02202fb041b40ef8 to=t3]\nhello research",
		Title:      "void linux systemd musl",
		T3Worktree: "main",
		T3Branch:   "exp/void-musl",
		T3Provider: "agy-acp",
		T3Model:    "gemini-4-neon",
	})
	if err != nil {
		t.Fatalf("Launch(t3): %v", err)
	}
	if gotBin != "/fake/bin/t3" {
		t.Fatalf("gotBin = %q, want /fake/bin/t3", gotBin)
	}
	joined := strings.Join(gotArgs, " ")
	for _, want := range []string{
		"thread start --json",
		"--base-dir=" + t3Home,
		"--title=void linux systemd musl",
		"--generate-title",
		"--worktree=main",
		"--branch=exp/void-musl",
		"--provider=agy-acp",
		"--model=gemini-4-neon",
		" -",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("t3 argv %q missing %q", joined, want)
		}
	}
	if !strings.Contains(gotStdin, "hello research") {
		t.Errorf("expected seed on stdin, got %q", gotStdin)
	}
	if !resp.OK || resp.Target != "t3" || resp.ThreadID != "thr-999" || resp.T3Link != "t3-thread://v2/env-test-1234/thr-999" {
		t.Fatalf("unexpected Launch(t3) response: %+v", resp)
	}
	if resp.WebURL != "https://app.t3.codes/threads/env-test-1234/thr-999" {
		t.Errorf("WebURL = %q, want app.t3.codes link", resp.WebURL)
	}

	// Verify HTTP /api/open with launcher:"t3" + GET /api/t3/projects using a real .crv file.
	srvTmp, idxDir, _ := hermeticServeEnv(t)
	aiRoot := filepath.Join(srvTmp, "gorge", "ai-mode")
	if err := os.MkdirAll(aiRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_AIMODE_ROOT", aiRoot)
	t.Setenv("DEJA_TRANSMUTE_DIR", filepath.Join(srvTmp, "transmute"))
	now := time.Now().Add(-5 * time.Minute).UTC()
	crvPath := filepath.Join(aiRoot, "02202fb041b40ef8-void.crv")
	crvBody := "---yaml\n" +
		"id: \"ai-mode:02202fb041b40ef8\"\n" +
		"chat_id: \"02202fb041b40ef8\"\n" +
		"title: \"void linux systemd musl\"\n" +
		"created_at: \"" + now.Format(time.RFC3339) + "\"\n" +
		"---\n" +
		"{#turn-1 date=\"" + now.Format(time.RFC3339) + "\"}\n" +
		"::: turn\n" +
		"::: user\n" +
		"void linux systemd musl\n" +
		":::\n" +
		"::: model\n" +
		"Void uses runit.\n" +
		":::\n" +
		"::: sources\n" +
		"- [Void Handbook](https://docs.voidlinux.org/) `(docs.voidlinux.org)` — handbook\n" +
		":::\n" +
		":::\n"
	if err := os.WriteFile(crvPath, []byte(crvBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := index.Ensure(idxDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}

	eng, err := NewEngine(Config{
		IndexDir: idxDir,
		Launcher: launcher,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	h := NewHandler(eng, "")

	t.Setenv("DEJA_T3_HOME", t3Home)
	projReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/t3/projects", nil)
	projReq.Host = "127.0.0.1:8071"
	projReq.RemoteAddr = "127.0.0.1:54321"
	projRec := httptest.NewRecorder()
	h.ServeHTTP(projRec, projReq)
	if projRec.Code != http.StatusOK {
		t.Fatalf("GET /api/t3/projects status = %d: %s", projRec.Code, projRec.Body.String())
	}
	var projResp T3ProjectsResponse
	if err := json.Unmarshal(projRec.Body.Bytes(), &projResp); err != nil {
		t.Fatalf("decode /api/t3/projects: %v", err)
	}
	if projResp.EnvironmentID != "env-test-1234" {
		t.Errorf("EnvironmentID = %q, want env-test-1234", projResp.EnvironmentID)
	}

	openBody := `{"harness":"ai-mode","id":"02202fb041b40ef8","target":"transmute","launcher":"t3","goal":"Write a comparison matrix"}`
	openReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/open", bytes.NewBufferString(openBody))
	openReq.Host = "127.0.0.1:8071"
	openReq.RemoteAddr = "127.0.0.1:54321"
	openReq.Header.Set("Content-Type", "application/json")
	openReq.Header.Set("X-Deja-Action", "open")
	openRec := httptest.NewRecorder()
	h.ServeHTTP(openRec, openReq)
	if openRec.Code != http.StatusOK {
		t.Fatalf("POST /api/open(t3) status = %d: %s", openRec.Code, openRec.Body.String())
	}
	var openResp OpenResponse
	if err := json.Unmarshal(openRec.Body.Bytes(), &openResp); err != nil {
		t.Fatalf("decode /api/open(t3): %v", err)
	}
	if !openResp.OK || openResp.Target != "t3" || openResp.ThreadID != "thr-999" || openResp.T3Link == "" {
		t.Fatalf("unexpected HTTP /api/open(t3) response: %+v", openResp)
	}
	if !strings.Contains(gotStdin, "Goal: Write a comparison matrix") || !strings.Contains(gotStdin, "## Key Sources") {
		t.Errorf("HTTP transmute(t3) stdin seed missing Goal or Key Sources:\n%s", gotStdin)
	}

	// Verify workspace_root is never serialized in /api/t3/projects JSON.
	if strings.Contains(projRec.Body.String(), "workspace_root") {
		t.Errorf("GET /api/t3/projects must not expose workspace_root: %s", projRec.Body.String())
	}

	// Verify remote non-loopback client gets available:false from /api/t3/projects and 403 on launcher:"t3".
	remoteHandler := NewHandler(eng, "tok-secret")
	remProjReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/t3/projects", nil)
	remProjReq.Host = "10.0.0.5:8071"
	remProjReq.RemoteAddr = "10.0.0.99:54321"
	remProjReq.Header.Set("Authorization", "Bearer tok-secret")
	remProjRec := httptest.NewRecorder()
	remoteHandler.ServeHTTP(remProjRec, remProjReq)
	if remProjRec.Code != http.StatusOK {
		t.Fatalf("remote GET /api/t3/projects status = %d", remProjRec.Code)
	}
	var remProjResp T3ProjectsResponse
	if err := json.Unmarshal(remProjRec.Body.Bytes(), &remProjResp); err != nil {
		t.Fatalf("decode remote /api/t3/projects: %v", err)
	}
	if remProjResp.Available || len(remProjResp.Projects) != 0 || remProjResp.EnvironmentID != "" {
		t.Errorf("remote /api/t3/projects leaked host T3 state: %+v", remProjResp)
	}

	remOpenReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/open", bytes.NewBufferString(openBody))
	remOpenReq.Host = "10.0.0.5:8071"
	remOpenReq.RemoteAddr = "10.0.0.99:54321"
	remOpenReq.Header.Set("Authorization", "Bearer tok-secret")
	remOpenReq.Header.Set("Content-Type", "application/json")
	remOpenReq.Header.Set("X-Deja-Action", "open")
	remOpenRec := httptest.NewRecorder()
	remoteHandler.ServeHTTP(remOpenRec, remOpenReq)
	if remOpenRec.Code != http.StatusForbidden {
		t.Errorf("remote POST /api/open(t3) status = %d, want 403: %s", remOpenRec.Code, remOpenRec.Body.String())
	}

	// Verify flag injection in HTTP POST /api/open(t3) returns 400.
	badFlagReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/open", bytes.NewBufferString(
		`{"harness":"ai-mode","id":"02202fb041b40ef8","target":"transmute","launcher":"t3","t3_worktree":"--evil"}`,
	))
	badFlagReq.Host = "127.0.0.1:8071"
	badFlagReq.RemoteAddr = "127.0.0.1:54321"
	badFlagReq.Header.Set("Content-Type", "application/json")
	badFlagReq.Header.Set("X-Deja-Action", "open")
	badFlagRec := httptest.NewRecorder()
	h.ServeHTTP(badFlagRec, badFlagReq)
	if badFlagRec.Code != http.StatusBadRequest {
		t.Errorf("flag-injection POST /api/open(t3) status = %d, want 400: %s", badFlagRec.Code, badFlagRec.Body.String())
	}

	// Verify buildT3DeepLink accepts colon thread IDs (mcp:launch:...) and rejects unsafe tokens.
	if got := buildT3DeepLink("env-1", "mcp:launch:deadbeef"); got != "t3-thread://v2/env-1/mcp:launch:deadbeef" {
		t.Errorf("buildT3DeepLink valid colon id = %q", got)
	}
	if got := buildT3DeepLink("env-1", "bad thread\nid"); got != "" {
		t.Errorf("buildT3DeepLink accepted unsafe threadID: %q", got)
	}
}

func TestLaunchT3AutoResolvesRecentModelSelectionWhenProjectHasNoDefault(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not in PATH")
	}
	tmp := t.TempDir()
	t3Home := filepath.Join(tmp, ".t3")
	userData := filepath.Join(t3Home, "userdata")
	if err := os.MkdirAll(userData, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(userData, "statev2.sqlite")
	sql := `
CREATE TABLE projection_projects (
  project_id TEXT PRIMARY KEY,
  title TEXT NOT NULL,
  workspace_root TEXT NOT NULL,
  default_model_selection_json TEXT,
  deleted_at TEXT
);
CREATE TABLE orchestration_v2_projection_threads (
  thread_id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  default_provider TEXT NOT NULL,
  provider_instance_id TEXT,
  updated_at TEXT NOT NULL,
  deleted_at TEXT,
  payload_json TEXT NOT NULL
);
INSERT INTO projection_projects VALUES ('proj-null', 'umbrella', '` + tmp + `', NULL, NULL);
INSERT INTO projection_projects VALUES ('proj-set', 'deja-vu', '` + filepath.Join(tmp, "deja-vu") + `', '{"provider":"codex","model":"gpt-5"}', NULL);
INSERT INTO orchestration_v2_projection_threads VALUES ('t-sub', 'proj-null', 'acpRegistry', 'agy-acp', '2026-12-16T16:40:00Z', NULL, '{"createdBy":"agent","lineage":{"relationshipToParent":"subagent"},"modelSelection":{"model":"sub-model"}}');
INSERT INTO orchestration_v2_projection_threads VALUES ('t-orch', 'proj-null', 'acpRegistry', 'agy-acp', '2026-12-16T16:35:00Z', NULL, '{"createdBy":"user","modelSelection":{"model":"gemini-pro-orchestrator-neon"}}');
INSERT INTO orchestration_v2_projection_threads VALUES ('t-user', 'proj-null', 'acpRegistry', 'agy-acp', '2026-12-16T16:30:00Z', NULL, '{"createdBy":"user","modelSelection":{"model":"gemini-4-neon"}}');
`
	cmd := exec.Command("sqlite3", dbPath, sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 seed: %v: %s", err, out)
	}

	var gotArgs []string
	launcher := &DesktopLauncher{
		lookPath: func(bin string, _ []string) (string, error) {
			if bin == "t3" {
				return "/fake/bin/t3", nil
			}
			return "", os.ErrNotExist
		},
		environ: func() []string { return []string{"HOME=" + tmp, "DEJA_T3_HOME=" + t3Home, "PATH=/fake/bin"} },
		homeDir: func() string { return tmp },
		runT3: func(_ context.Context, _ string, args []string, _ string, _ []string) ([]byte, []byte, error) {
			gotArgs = append([]string(nil), args...)
			return []byte(`{"threadId":"thr-auto-1","projectId":"proj-null"}`), nil, nil
		},
	}

	// 1. Project with NULL default_model_selection_json inherits recent non-orchestrator user model.
	if _, err := launcher.Launch(context.Background(), LaunchSpec{
		Harness:   "ai-mode",
		ID:        "abc12345",
		Target:    "transmute",
		Launcher:  "t3",
		T3Project: "proj-null",
		Seed:      "seed body",
		Title:     "auto model test",
	}); err != nil {
		t.Fatalf("Launch(proj-null): %v", err)
	}
	joined := strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "--provider=agy-acp") || !strings.Contains(joined, "--model=gemini-4-neon") {
		t.Errorf("expected auto-resolved --provider=agy-acp --model=gemini-4-neon, got %q", joined)
	}

	// 2. Project WITH default_model_selection_json does not force --provider/--model.
	gotArgs = nil
	if _, err := launcher.Launch(context.Background(), LaunchSpec{
		Harness:   "ai-mode",
		ID:        "abc12345",
		Target:    "transmute",
		Launcher:  "t3",
		T3Project: "proj-set",
		Seed:      "seed body",
		Title:     "default set test",
	}); err != nil {
		t.Fatalf("Launch(proj-set): %v", err)
	}
	joined = strings.Join(gotArgs, " ")
	if strings.Contains(joined, "--provider=") || strings.Contains(joined, "--model=") {
		t.Errorf("project with default model should not force --provider/--model, got %q", joined)
	}

	// 3. Env override DEJA_T3_PROVIDER + DEJA_T3_MODEL takes precedence over auto-resolved fallback.
	launcher.environ = func() []string {
		return []string{"HOME=" + tmp, "DEJA_T3_HOME=" + t3Home, "PATH=/fake/bin", "DEJA_T3_PROVIDER=codex", "DEJA_T3_MODEL=gpt-5.4"}
	}
	gotArgs = nil
	if _, err := launcher.Launch(context.Background(), LaunchSpec{
		Harness:   "ai-mode",
		ID:        "abc12345",
		Target:    "transmute",
		Launcher:  "t3",
		T3Project: "proj-null",
		Seed:      "seed body",
		Title:     "env override test",
	}); err != nil {
		t.Fatalf("Launch(env override): %v", err)
	}
	joined = strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "--provider=codex") || !strings.Contains(joined, "--model=gpt-5.4") {
		t.Errorf("expected env override --provider=codex --model=gpt-5.4, got %q", joined)
	}
}
