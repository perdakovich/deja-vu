package ui

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

func TestAssetsContainEmbeddedBundle(t *testing.T) {
	assets := Assets()
	want := []string{"index.html", "app.css", "app.js"}
	for _, name := range want {
		data, err := fs.ReadFile(assets, name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		if len(data) == 0 {
			t.Fatalf("embedded %s is empty", name)
		}
	}
}

func TestHandlerServesAllRoutesAndHeaders(t *testing.T) {
	h := Handler()

	cases := []struct {
		path        string
		wantType    string
		wantSnippet string
	}{
		{path: "/", wantType: "text/html; charset=utf-8", wantSnippet: "<!doctype html>"},
		{path: "/index.html", wantType: "text/html; charset=utf-8", wantSnippet: `fill="#8787af"`},
		{path: "/app.css", wantType: "text/css; charset=utf-8", wantSnippet: "#0b0f10"},
		{path: "/app.js", wantType: "application/javascript; charset=utf-8", wantSnippet: "SPARKLINE_BINS"},
		{path: "/favicon.svg", wantType: "image/svg+xml", wantSnippet: `<svg xmlns="http://www.w3.org/2000/svg"`},
	}

	for _, tc := range cases {
		// GET request
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", tc.path, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != tc.wantType {
			t.Errorf("GET %s: Content-Type = %q, want %q", tc.path, got, tc.wantType)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("GET %s: Cache-Control = %q, want no-cache", tc.path, got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("GET %s: X-Content-Type-Options = %q, want nosniff", tc.path, got)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != CSP {
			t.Errorf("GET %s: CSP = %q, want %q", tc.path, got, CSP)
		}
		if !strings.Contains(rec.Body.String(), tc.wantSnippet) {
			t.Errorf("GET %s: body missing snippet %q", tc.path, tc.wantSnippet)
		}

		// HEAD request returns headers and zero body
		headReq := httptest.NewRequestWithContext(t.Context(), http.MethodHead, tc.path, nil)
		headRec := httptest.NewRecorder()
		h.ServeHTTP(headRec, headReq)
		if headRec.Code != http.StatusOK {
			t.Fatalf("HEAD %s: status = %d, want 200", tc.path, headRec.Code)
		}
		if headRec.Body.Len() != 0 {
			t.Errorf("HEAD %s: expected empty body, got %d bytes", tc.path, headRec.Body.Len())
		}
	}
}

func TestHandlerRejectsUnknownPathsAndUnsafeMethods(t *testing.T) {
	h := Handler()

	notFoundReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/does-not-exist", nil)
	notFoundRec := httptest.NewRecorder()
	h.ServeHTTP(notFoundRec, notFoundReq)
	if notFoundRec.Code != http.StatusNotFound {
		t.Errorf("GET /does-not-exist: status = %d, want 404", notFoundRec.Code)
	}

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		req := httptest.NewRequestWithContext(t.Context(), method, "/", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /: status = %d, want 405", method, rec.Code)
		}
		if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
			t.Errorf("%s /: Allow = %q, want GET, HEAD", method, allow)
		}
	}

	// Respects pre-populated outer CSP header when wrapped by server middleware.
	customCSP := "default-src 'self'"
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/app.css", nil)
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Security-Policy", customCSP)
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Security-Policy"); got != customCSP {
		t.Errorf("preset CSP overwritten: got %q, want %q", got, customCSP)
	}
}

func TestOfflineSovereigntyAndCSPHygiene(t *testing.T) {
	h := Handler()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	renderedHTML := rec.Body.String()

	if strings.Contains(renderedHTML, "{{MARK_") {
		t.Fatal("unreplaced {{MARK_*}} placeholder found in served HTML")
	}

	// Verify zero external URLs in HTML and CSS (100% offline capable).
	rawCSS, err := fs.ReadFile(Assets(), "app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	externalURL := regexp.MustCompile(`(?i)https?://`)
	// Strip SVG XML namespace declarations before scanning for external URLs.
	htmlWithoutSVGNS := strings.ReplaceAll(renderedHTML, "http://www.w3.org/2000/svg", "")
	if m := externalURL.FindString(htmlWithoutSVGNS); m != "" {
		t.Errorf("index.html contains external URL %q; UI must work 100%% offline", m)
	}
	if m := externalURL.FindString(string(rawCSS)); m != "" {
		t.Errorf("app.css contains external URL %q; UI must work 100%% offline", m)
	}

	// Verify zero inline event handlers (onclick=, onerror=, onload=, etc.) and zero inline scripts.
	inlineHandler := regexp.MustCompile(`(?i)\son[a-z]+\s*=`)
	if loc := inlineHandler.FindString(renderedHTML); loc != "" {
		t.Errorf("index.html contains inline event handler %q violating script-src 'self'", loc)
	}
	scriptTag := regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)</script>`)
	for _, match := range scriptTag.FindAllStringSubmatch(renderedHTML, -1) {
		if strings.TrimSpace(match[1]) != "" {
			t.Errorf("index.html contains inline script body %q violating script-src 'self'", match[1])
		}
	}
}

func TestXSSSafeDOMAPIsAntiSlopAndTokenDiscipline(t *testing.T) {
	assets := Assets()

	rawHTML, err := fs.ReadFile(assets, "index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	rawCSS, err := fs.ReadFile(assets, "app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	rawJS, err := fs.ReadFile(assets, "app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}

	html := string(rawHTML)
	css := string(rawCSS)
	js := string(rawJS)

	// 1. Marketing-template stamp ban across all UI assets.
	bannedTemplateWord := "hall" + "mark"
	for name, body := range map[string]string{
		"index.html": html,
		"app.css":    css,
		"app.js":     js,
	} {
		if strings.Contains(strings.ToLower(body), bannedTemplateWord) {
			t.Errorf("%s contains banned template reference %q", name, bannedTemplateWord)
		}
	}

	// 2. Enforce 100% DOM API rendering with zero HTML/code sink properties.
	bannedSinks := []string{
		".innerHTML",
		".outerHTML",
		"insertAdjacentHTML",
		"document.write",
		"eval(",
		"new Function(",
	}
	for _, sink := range bannedSinks {
		if strings.Contains(js, sink) {
			t.Errorf("app.js contains forbidden HTML/code sink %q; use createElement/textContent only", sink)
		}
	}

	// 3. Enforce sovereign vshulcz palette anchors in :root.
	cssCommentRe := regexp.MustCompile(`(?s)/\*.*?\*/`)
	cleanCSS := cssCommentRe.ReplaceAllString(css, "")
	for _, anchor := range []string{"#0b0f10", "#8787af", "#ff8700"} {
		if !strings.Contains(strings.ToLower(cleanCSS), anchor) {
			t.Errorf("app.css missing canonical deja palette anchor %q", anchor)
		}
	}

	// 4. Anti-slop dark-mode CSS bans: no box-shadow mud, no gradients, no transition: all.
	for _, bannedCSS := range []string{
		"box-shadow",
		"linear-gradient",
		"radial-gradient",
		"transition: all",
		"transition-all",
	} {
		if strings.Contains(strings.ToLower(cleanCSS), bannedCSS) {
			t.Errorf("app.css contains banned slop property/value %q", bannedCSS)
		}
	}

	// 5. Locked token discipline: zero raw #hex, rgb(), hsl(), or oklch() outside :root.
	_, rulesAfterRoot, ok := strings.Cut(cleanCSS, "}")
	if !ok {
		t.Fatal("app.css missing :root closing brace")
	}
	rawColor := regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b|\brgba?\(|\bhsla?\(|\boklch\(`)
	if hit := rawColor.FindString(rulesAfterRoot); hit != "" {
		t.Errorf("app.css contains mid-render raw color %q outside :root tokens", hit)
	}

	// 6. Interaction physics, browser history, & CSS-JS class contract guards.
	if !strings.Contains(cleanCSS, "data-kb-nav") {
		t.Error("app.css missing data-kb-nav keyboard hover-lock selector")
	}
	for _, requiredHTML := range []string{
		"tab-btn-topics",
		"view-topics",
		"topics-stream",
		"episodes-sort-group",
		"reader-open-btn",
		"reader-open-status",
		"open-status-slot",
		"reader-transmute-btn",
		"reader-t3-btn",
		"reader-split-t3-btn",
		"reader-t3-project",
		"split-preview-dialog",
		"split-seed-preview",
		"split-launch-t3-btn",
		"ctrl-select",
		"basket-synth-t3-btn",
		"graph-synth-t3-btn",
		"reader-point-btn",
		"reader-lens-bar",
		"reader-lens-panel",
		"basket-bar",
		"basket-point-btn",
		"graph-breadcrumbs",
		"graph-zoom-group",
		"graph-toggle-glue",
		"graph-synth-bar",
	} {
		if !strings.Contains(html, requiredHTML) {
			t.Errorf("index.html missing required Wave-3/4 element/class %q", requiredHTML)
		}
	}
	if strings.Contains(html, "—") {
		t.Error("index.html contains em-dash in UI chrome; use middot or plain punctuation")
	}
	if !strings.Contains(cleanCSS, ".open-status-slot") {
		t.Error("app.css missing .open-status-slot selector")
	}
	for _, requiredJS := range []string{
		"data-kb-nav",
		"pushState",
		"popstate",
		"X-Deja-Action",
		"/api/open",
		"/api/t3/projects",
		"/api/transmute/preview",
		"/api/topics",
		"topics_rail",
		"topicsLRU",
		"splitCarveAssistantSections",
		"renderRichBlocks",
		"cleanRecallDigestText",
		"activeEpisodeForOpen",
		"firstVisibleRowIndex",
		"[Thinking]",
		"Sources:",
		"preserveIndent",
		"buildCodeFenceNode",
		"/api/turn",
		"pinnedBasket",
		"transmute",
		"bucket",
		"/api/inspect",
		"related_episodes",
		"clipboard_copied",
		"disarmPointerCopyFallback",
		"putInspectCache",
	} {
		if !strings.Contains(js, requiredJS) {
			t.Errorf("app.js missing required interaction/API primitive %q", requiredJS)
		}
	}
	for _, sharedClass := range []string{
		"ep-row",
		"ep-meta-files",
		"ep-meta-shrink",
		"spark-svg",
		"spark-baseline",
		"spark-tick-hot",
		"row-act",
		"row-act-open",
		"ep-subagents-drawer",
		"turn-work-group",
		"turn-inline-fold",
		"is-current-mark",
		"md-em",
		"md-heading",
		"md-pre",
		"md-table",
		"md-list",
		"md-quote",
		"md-attachment",
		"recall-preview",
		"recall-id-link",
		"svg-node-dot",
		"svg-node-hollow",
		"topic-row",
		"topic-spark-svg",
		"topic-kind-tag",
		"topic-drift-tag",
		"facet-badge-auto",
		"facet-badge-drift",
		"turn-head-right",
		"turn-copy-btn",
		"turn-code-block",
		"code-copy-btn",
		"lens-tab",
		"lens-stage-badge",
		"svg-edge-citation",
		"svg-edge-glue",
		"svg-edge-foster",
		"svg-edge-merge",
		"svg-turn-capsule",
		"turn-fork-btn",
		"turn-fork-t3-btn",
		"row-act-t3",
		"row-act-split",
	} {
		if !strings.Contains(cleanCSS, "."+sharedClass) {
			t.Errorf("app.css missing shared v2/v3 selector .%s", sharedClass)
		}
		if !strings.Contains(js, sharedClass) {
			t.Errorf("app.js missing shared v2/v3 class %q", sharedClass)
		}
	}
}

func TestUIAppJSNodeSyntaxAndBehavioralSuite(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not in PATH")
	}

	checkCmd := exec.CommandContext(t.Context(), nodePath, "--check", "app.js")
	if out, err := checkCmd.CombinedOutput(); err != nil {
		t.Fatalf("node --check app.js failed: %v\n%s", err, out)
	}

	suiteCmd := exec.CommandContext(t.Context(), nodePath, "--test", "review_fixes.test.mjs")
	if out, err := suiteCmd.CombinedOutput(); err != nil {
		t.Fatalf("node --test review_fixes.test.mjs failed: %v\n%s", err, out)
	}
}
