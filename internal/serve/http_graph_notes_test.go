package serve

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/model"
	"github.com/vshulcz/deja-vu/internal/serve/ui"
	"github.com/vshulcz/deja-vu/internal/sources"
	"github.com/vshulcz/deja-vu/internal/usage"
)

func TestValidateBind(t *testing.T) {
	if err := ValidateBind("127.0.0.1:8071", ""); err != nil {
		t.Fatalf("loopback IPv4 rejected: %v", err)
	}
	if err := ValidateBind("localhost:0", ""); err != nil {
		t.Fatalf("localhost rejected: %v", err)
	}
	if err := ValidateBind("[::1]:8071", ""); err != nil {
		t.Fatalf("loopback IPv6 rejected: %v", err)
	}
	if err := ValidateBind("bad-addr", ""); err == nil {
		t.Fatal("invalid addr accepted")
	}
	if err := ValidateBind("0.0.0.0:8071", ""); err == nil {
		t.Fatal("non-loopback without token accepted")
	}
	if err := ValidateBind("0.0.0.0:8071", "tok123"); err != nil {
		t.Fatalf("non-loopback with token rejected: %v", err)
	}
}

func TestGraphNotesAndHTTPHandlerSecurity(t *testing.T) {
	tmp, indexDir, claudeRoot := hermeticServeEnv(t)
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

	// Two sessions in Projects/apinet touching the same file within 2 days -> continuation edge!
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "g1.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "g1", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.AddDate(0, 0, -3).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Refactor apinet router.go"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "g1", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.AddDate(0, 0, -3).Add(time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu1", "name": "Edit", "input": map[string]any{
						"file_path": "/home/dev/Projects/apinet/router.go", "old_string": "x", "new_string": "y",
					}},
				},
			},
		}),
	})
	writeJSONLLines(t, filepath.Join(claudeRoot, "-home-dev-Projects-apinet", "g2.jsonl"), []string{
		mustJSON(t, map[string]any{
			"type": "user", "sessionId": "g2", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.AddDate(0, 0, -1).Format(time.RFC3339),
			"message":   map[string]any{"role": "user", "content": "Add tests for apinet router.go"},
		}),
		mustJSON(t, map[string]any{
			"type": "assistant", "sessionId": "g2", "cwd": "/home/dev/Projects/apinet",
			"timestamp": now.AddDate(0, 0, -1).Add(time.Minute).Format(time.RFC3339),
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "tu2", "name": "Edit", "input": map[string]any{
						"file_path": "/home/dev/Projects/apinet/router.go", "old_string": "y", "new_string": "z",
					}},
				},
			},
		}),
	})

	// Add a promoted note & recall snapshot for /api/notes.
	if err := sources.AppendPromotedSourced("Projects/apinet", "Keep SSE unbuffered", "proxy_buffering off for SSE", "claude:g1", model.LifecycleAccepted, []string{"nginx"}, now.AddDate(0, 0, -2), now); err != nil {
		t.Fatalf("AppendPromotedSourced: %v", err)
	}
	if err := index.Ensure(indexDir, "", true, nil); err != nil {
		t.Fatalf("index.Ensure: %v", err)
	}
	usage.RecordDigestFrom(indexDir, "prompt", "recalled router.go fix", "", 2, 240, []string{"apinet"}, []string{"Projects/apinet"}, []string{"g1"})

	// Add a matching 5C topic card.
	topicsDir := filepath.Join(tmp, "topics")
	if err := os.MkdirAll(topicsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicsDir, "apinet.md"), []byte("# TOPIC: apinet\nTopic: apinet\nDomain: infra\nUpdated: 2026-11-20T00:00:00Z\n## 1. Context (C1)\nGateway.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(Config{
		IndexDir:  indexDir,
		TopicsDir: topicsDir,
		ReadOnly:  true,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Verify Graph output directly.
	gr := eng.Graph(GraphRequest{Days: 30, MaxLanes: 5, MaxNodes: 50})
	if len(gr.Lanes) == 0 || len(gr.Nodes) < 2 {
		t.Fatalf("graph lanes=%d nodes=%d", len(gr.Lanes), len(gr.Nodes))
	}
	if gr.Lanes[0].TopicSlug != "apinet" {
		t.Errorf("lane TopicSlug = %q, want apinet", gr.Lanes[0].TopicSlug)
	}
	hasContinuation := false
	for _, edge := range gr.Edges {
		if edge.Kind == "continuation" {
			hasContinuation = true
		}
	}
	if !hasContinuation {
		t.Errorf("expected continuation edge between g1 and g2, got edges=%#v", gr.Edges)
	}

	// Verify HTTP handler (loopback mode).
	h := NewHandler(eng, "")
	ts := httptest.NewServer(h)
	defer ts.Close()

	// Helper to send HTTP requests with context.
	doReq := func(method, urlStr, host, origin, auth string) (*http.Response, []byte) {
		t.Helper()
		req, reqErr := http.NewRequestWithContext(t.Context(), method, urlStr, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		if host != "" {
			req.Host = host
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, doErr := ts.Client().Do(req)
		if doErr != nil {
			t.Fatal(doErr)
		}
		defer func() { _ = resp.Body.Close() }()
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			t.Fatal(readErr)
		}
		return resp, body
	}

	// 1. Method guard (POST -> 405).
	resp, _ := doReq(http.MethodPost, ts.URL+"/api/meta", "", "", "")
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST status=%d allow=%q", resp.StatusCode, resp.Header.Get("Allow"))
	}

	// 2. DNS rebinding guard (Host: evil.com -> 403).
	resp, _ = doReq(http.MethodGet, ts.URL+"/api/meta", "evil.com:8071", "", "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Host status=%d, want 403", resp.StatusCode)
	}

	// 3. Cross-origin & non-HTTP(S) scheme guards (Origin: https://evil.com & file://localhost -> 403).
	resp, _ = doReq(http.MethodGet, ts.URL+"/api/meta", "", "https://evil.com", "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Origin status=%d, want 403", resp.StatusCode)
	}
	resp, _ = doReq(http.MethodGet, ts.URL+"/api/meta", "", "file://localhost/evil.html", "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("file://localhost Origin status=%d, want 403", resp.StatusCode)
	}

	// 4. Loopback Origin + security headers + /api/meta payload.
	resp, body := doReq(http.MethodGet, ts.URL+"/api/meta", "", "https://127.0.0.1:41997", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/meta status=%d body=%s", resp.StatusCode, string(body))
	}
	if resp.Header.Get("Content-Security-Policy") != ui.CSP {
		t.Errorf("CSP mismatch: %q", resp.Header.Get("Content-Security-Policy"))
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers = %v", resp.Header)
	}
	var meta MetaResponse
	if err := json.Unmarshal(body, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.TotalSessions < 2 || !meta.ReadOnly {
		t.Fatalf("meta = %#v", meta)
	}

	// 5. /api/search, /api/session, /api/graph, /api/notes, /api/unknown.
	resp, body = doReq(http.MethodGet, ts.URL+"/api/search?q=apinet&limit=10&offset=0", "", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/search status=%d", resp.StatusCode)
	}
	var sr SearchResponse
	if err := json.Unmarshal(body, &sr); err != nil {
		t.Fatal(err)
	}
	if sr.Topic == nil || sr.Topic.Slug != "apinet" || len(sr.Episodes) < 2 {
		t.Fatalf("search resp = %#v", sr)
	}

	resp, _ = doReq(http.MethodGet, ts.URL+"/api/session", "", "", "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("/api/session missing id status=%d, want 400", resp.StatusCode)
	}
	resp, _ = doReq(http.MethodGet, ts.URL+"/api/session?harness=claude&id=missing", "", "", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/api/session missing status=%d, want 404", resp.StatusCode)
	}
	resp, body = doReq(http.MethodGet, ts.URL+"/api/session?harness=claude&id=g1&q=router", "", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/session g1 status=%d body=%s", resp.StatusCode, string(body))
	}

	resp, body = doReq(http.MethodGet, ts.URL+"/api/graph?q=apinet&days=30&max_lanes=5&max_nodes=50", "", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/graph status=%d", resp.StatusCode)
	}
	var gResp GraphResponse
	if err := json.Unmarshal(body, &gResp); err != nil {
		t.Fatal(err)
	}
	if len(gResp.Nodes) < 2 || gResp.Zoom != "l1" {
		t.Fatalf("/api/graph nodes=%d zoom=%q", len(gResp.Nodes), gResp.Zoom)
	}

	resp, body = doReq(http.MethodGet, ts.URL+"/api/graph?zoom=l0&days=30", "", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/graph?zoom=l0 status=%d", resp.StatusCode)
	}
	var gL0 GraphResponse
	if err := json.Unmarshal(body, &gL0); err != nil {
		t.Fatal(err)
	}
	if gL0.Zoom != "l0" || len(gL0.Lanes) == 0 {
		t.Fatalf("/api/graph?zoom=l0 resp=%#v", gL0)
	}

	resp, body = doReq(http.MethodGet, ts.URL+"/api/graph?zoom=l2&focus_harness=claude&focus_id=g1&focus_lane=repo:apinet", "", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/graph?zoom=l2 status=%d", resp.StatusCode)
	}
	var gL2 GraphResponse
	if err := json.Unmarshal(body, &gL2); err != nil {
		t.Fatal(err)
	}
	if gL2.Zoom != "l2" || gL2.FocusID != "g1" || len(gL2.Turns) == 0 {
		t.Fatalf("/api/graph?zoom=l2 resp=%#v", gL2)
	}

	resp, body = doReq(http.MethodGet, ts.URL+"/api/notes", "", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/notes status=%d", resp.StatusCode)
	}
	var nr NotesRecallsResponse
	if err := json.Unmarshal(body, &nr); err != nil {
		t.Fatal(err)
	}
	if nr.TotalNotes == 0 || nr.TotalRecalls == 0 {
		t.Fatalf("notes=%d recalls=%d", nr.TotalNotes, nr.TotalRecalls)
	}

	resp, _ = doReq(http.MethodGet, ts.URL+"/api/unknown", "", "", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/api/unknown status=%d, want 404", resp.StatusCode)
	}

	// 6. Static UI routes and unknown path 404.
	for _, p := range []string{"/", "/index.html", "/app.css", "/app.js", "/favicon.svg"} {
		rUI, _ := doReq(http.MethodGet, ts.URL+p, "", "", "")
		if rUI.StatusCode != http.StatusOK {
			t.Errorf("GET %s status=%d, want 200", p, rUI.StatusCode)
		}
	}
	resp, _ = doReq(http.MethodGet, ts.URL+"/nope.txt", "", "", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("/nope.txt status=%d, want 404", resp.StatusCode)
	}

	// 7. Token-protected handler mode + HEAD + bad origin + host without port.
	tsAuth := httptest.NewServer(NewHandler(eng, "super-secret-serve-tok"))
	defer tsAuth.Close()

	reqNoAuth, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, tsAuth.URL+"/api/meta", nil)
	if reqErr != nil {
		t.Fatal(reqErr)
	}
	rUnauth, err := tsAuth.Client().Do(reqNoAuth)
	if err != nil {
		t.Fatal(err)
	}
	_ = rUnauth.Body.Close()
	if rUnauth.StatusCode != http.StatusUnauthorized || rUnauth.Header.Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("unauth status=%d header=%q", rUnauth.StatusCode, rUnauth.Header.Get("WWW-Authenticate"))
	}

	reqOK, reqErr := http.NewRequestWithContext(t.Context(), http.MethodHead, tsAuth.URL+"/api/meta", nil)
	if reqErr != nil {
		t.Fatal(reqErr)
	}
	reqOK.Header.Set("Authorization", "Bearer super-secret-serve-tok")
	rOK, err := tsAuth.Client().Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	headBody, readErr := io.ReadAll(rOK.Body)
	_ = rOK.Body.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if rOK.StatusCode != http.StatusOK || len(headBody) != 0 || rOK.Header.Get("Content-Length") == "" {
		t.Fatalf("valid bearer HEAD status=%d bodyLen=%d cl=%q", rOK.StatusCode, len(headBody), rOK.Header.Get("Content-Length"))
	}

	// Exercise Graph bounds, lineage edges, harness-lane fallback, and clipNoteBody.
	grDefaults := eng.Graph(GraphRequest{Days: 0, MaxLanes: 0, MaxNodes: 0})
	if len(grDefaults.Nodes) < 2 {
		t.Fatalf("default Graph nodes = %d", len(grDefaults.Nodes))
	}
	grCapped := eng.Graph(GraphRequest{Days: 9999, MaxLanes: 1, MaxNodes: 1, Query: "nonexistent-free-text"})
	if len(grCapped.Nodes) != 0 {
		t.Fatalf("unmatched graph query nodes = %d", len(grCapped.Nodes))
	}
	grMaxNodeCap := eng.Graph(GraphRequest{Days: 30, MaxLanes: 99, MaxNodes: 1})
	if len(grMaxNodeCap.Nodes) != 1 {
		t.Fatalf("MaxNodes=1 returned %d", len(grMaxNodeCap.Nodes))
	}

	// laneIDForEntry must strictly emit repo: / topic: / repo:unscoped (never harness:*).
	topicSnap := &catalogSnapshot{
		topics: []parsedTopic{{slug: "apinet", aliases: []string{"apinet"}}},
	}
	if got := laneIDForEntry(&catalogEntry{meta: index.SessionMeta{Harness: "Codex"}, titleLow: "apinet fix"}, topicSnap); got != "topic:apinet" {
		t.Fatalf("topic fallback lane = %q, want topic:apinet", got)
	}
	if got := laneIDForEntry(&catalogEntry{meta: index.SessionMeta{Harness: "Codex"}}, topicSnap); got != unscopedLaneID {
		t.Fatalf("unscoped fallback lane = %q, want %q", got, unscopedLaneID)
	}
	if !parseQueryBool("true") || parseQueryBool("0") {
		t.Fatal("parseQueryBool failed")
	}
	if hostFromHostPort("localhost") != "localhost" {
		t.Fatal("hostFromHostPort without port failed")
	}
	bigNote := make([]byte, maxNoteBodyBytes+100)
	for i := range bigNote {
		bigNote[i] = 'x'
	}
	if clipped := clipNoteBody(string(bigNote)); len(clipped) > maxNoteBodyBytes+4 {
		t.Fatalf("clipNoteBody len=%d", len(clipped))
	}
}

func TestGraphLineageEdgesAndPolicySnapshotWithheld(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	e1 := buildCatalogEntry(index.SessionMeta{ID: "p1", Harness: "claude", Project: "Projects/apinet", Updated: now.Add(-2 * time.Hour), SessionWatermark: index.SessionWatermark{Opening: 42, Words: 20000}}, index.SessionFact{})
	e1.primaryRepo = "apinet"
	e2 := buildCatalogEntry(index.SessionMeta{ID: "c1", Harness: "claude", Project: "Projects/apinet", Updated: now.Add(-time.Hour), Parent: "p1", Kind: model.KindFork, SessionWatermark: index.SessionWatermark{Opening: 42}}, index.SessionFact{})
	e2.primaryRepo = "apinet"
	e2.parentKey = e1.key
	ordered := []*catalogEntry{e1, e2}
	entryLane := map[string]string{e1.key: "repo:apinet", e2.key: "repo:apinet"}
	byKey := map[string]*catalogEntry{e1.key: e1, e2.key: e2}
	idByKey := map[string]string{e1.key: "p1", e2.key: "c1"}
	edges := buildGraphEdges(ordered, entryLane, byKey, idByKey)
	if len(edges) == 0 || edges[0].Kind != "lineage" {
		t.Fatalf("edges = %#v, want lineage", edges)
	}
	if episodeWeight(e1) != 100 {
		t.Fatalf("episodeWeight cap = %d, want 100", episodeWeight(e1))
	}

	// Test snapshotWithheld both with Projects and legacy digest fallback.
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	polPath := filepath.Join(tmp, "pol.json")
	if err := os.WriteFile(polPath, []byte(`{"activations":{"search":{"imported":false}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEJA_POLICY_FILE", polPath)
	t.Setenv("DEJA_NOTES_FILE", filepath.Join(tmp, "notes.jsonl"))
	if err := sources.AppendPromotedSourced("imported:team/secret", "Title", "Body", "claude:imp1", model.LifecycleAccepted, nil, now, now); err != nil {
		t.Fatal(err)
	}
	eng := &Engine{
		cfg: Config{IndexDir: tmp, Now: func() time.Time { return now }, Resume: DefaultResumeResolver},
		snap: &catalogSnapshot{
			hiddenProjects: map[string]bool{"imported:team/secret": true},
			policyRule:     "search: local-only",
			entries: []*catalogEntry{
				buildCatalogEntry(index.SessionMeta{
					ID: "sync-note-1", Harness: "deja", Project: "Projects/apinet",
					Title: "Synced decision", Lifecycle: model.LifecycleAccepted,
					LifecycleNote: "Use read-only relay", Updated: now,
				}, index.SessionFact{}),
			},
		},
	}
	usage.RecordDigestFrom(tmp, "prompt", "digest mentioning imported:team/secret", "", 1, 80, nil, nil, nil)
	usage.RecordDigestFrom(tmp, "prompt", "digest with explicit imported project", "", 1, 80, nil, []string{"imported:team/secret"}, nil)
	nr := eng.NotesAndRecalls()
	if nr.NotesWithheld != 1 || nr.RecallsWithheld != 2 || nr.TotalNotes != 1 {
		t.Fatalf("NotesAndRecalls policy filtering = notes:%d withheld:%d recallsWithheld:%d", nr.TotalNotes, nr.NotesWithheld, nr.RecallsWithheld)
	}
}
