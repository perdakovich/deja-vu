package serve

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/vshulcz/deja-vu/internal/serve/ui"
)

// ValidateBind checks that addr is a valid host:port and refuses non-loopback
// binds unless DEJA_SERVE_TOKEN is set.
func ValidateBind(addr, token string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil || strings.TrimSpace(port) == "" {
		return fmt.Errorf("serve: invalid --addr listen address %q (want host:port, for example 127.0.0.1:8071)", addr)
	}
	if !isLoopbackHost(host) && strings.TrimSpace(token) == "" {
		return fmt.Errorf("serve: refusing to listen on non-loopback address %q without DEJA_SERVE_TOKEN set (use 127.0.0.1:%s for local access)", addr, port)
	}
	return nil
}

// NewHandler returns an http.Handler serving the /api/* endpoints and the
// embedded Web UI with loopback DNS-rebinding, Origin, Bearer token, and CSP
// protections matching cmd/deja/mcp_http.go.
func NewHandler(e *Engine, token string) http.Handler {
	tok := strings.TrimSpace(token)
	uiHandler := ui.Handler()

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		p := r.URL.Path
		if p == "/api/open" {
			w.Header().Set("Cache-Control", "no-store")
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed", r.Method == http.MethodHead)
				return
			}
			if !allowedOpenRequest(w, r, tok) {
				return
			}
			handleOpenAPI(w, r, e)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			if strings.HasPrefix(p, "/api/") {
				w.Header().Set("Cache-Control", "no-store")
				writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed", r.Method == http.MethodHead)
			} else {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}
		if !allowedRequest(w, r, tok) {
			return
		}

		if strings.HasPrefix(p, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
			handleAPI(w, r, e, p)
			return
		}
		switch p {
		case "/", "/index.html", "/app.css", "/app.js", "/favicon.svg":
			uiHandler.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func allowedOpenRequest(w http.ResponseWriter, r *http.Request, token string) bool {
	if !allowedRequest(w, r, token) {
		return false
	}
	if strings.TrimSpace(r.Header.Get("X-Deja-Action")) != "open" {
		writeJSONError(w, http.StatusForbidden, "missing X-Deja-Action: open header", false)
		return false
	}
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
		writeJSONError(w, http.StatusForbidden, "cross-site request forbidden", false)
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		// allowedRequest already verified Origin parses cleanly as http(s) on loopback.
		u, _ := url.Parse(origin)
		reqPort := ""
		if _, p, err := net.SplitHostPort(strings.TrimSpace(r.Host)); err == nil {
			reqPort = p
		}
		originPort := u.Port()
		if originPort == "" {
			if u.Scheme == "https" {
				originPort = "443"
			} else {
				originPort = "80"
			}
		}
		if reqPort != "" && originPort != reqPort {
			writeJSONError(w, http.StatusForbidden, "forbidden origin", false)
			return false
		}
	}
	return true
}

func handleOpenAPI(w http.ResponseWriter, r *http.Request, e *Engine) {
	if err := e.TriggerReloadIfStaleAsync(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "reload failed", false)
		return
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
	dec.DisallowUnknownFields()
	var req OpenRequest
	if err := dec.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body", false)
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body", false)
		return
	}
	resp, status, err := e.Open(r.Context(), req)
	if err != nil {
		writeJSONError(w, status, err.Error(), false)
		return
	}
	writeJSON(w, http.StatusOK, resp, false)
}

func setSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", ui.CSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Deja-Serve", "1")
}

func allowedRequest(w http.ResponseWriter, r *http.Request, token string) bool {
	isAPI := strings.HasPrefix(r.URL.Path, "/api/")
	isHead := r.Method == http.MethodHead
	respondErr := func(status int, msg string) {
		if isAPI {
			w.Header().Set("Cache-Control", "no-store")
			writeJSONError(w, status, msg, isHead)
		} else {
			http.Error(w, msg, status)
		}
	}
	if token != "" {
		got, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
		got = strings.TrimSpace(got)
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			respondErr(http.StatusUnauthorized, "unauthorized")
			return false
		}
	} else if !isLoopbackHost(hostFromHostPort(r.Host)) {
		respondErr(http.StatusForbidden, "forbidden host")
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !isLoopbackHost(u.Hostname()) {
			respondErr(http.StatusForbidden, "forbidden origin")
			return false
		}
	}
	return true
}

func handleAPI(w http.ResponseWriter, r *http.Request, e *Engine, p string) {
	isHead := r.Method == http.MethodHead
	if err := e.TriggerReloadIfStaleAsync(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "reload failed", isHead)
		return
	}
	q := r.URL.Query()
	switch p {
	case "/api/meta":
		writeJSON(w, http.StatusOK, e.Meta(), isHead)
	case "/api/search":
		req := SearchRequest{
			Query:          q.Get("q"),
			Sort:           q.Get("sort"),
			Limit:          parseQueryInt(q.Get("limit")),
			Offset:         parseQueryInt(q.Get("offset")),
			IncludeSpawned: parseQueryBool(q.Get("include_spawned")),
			AsOf:           q.Get("as_of"),
		}
		writeJSON(w, http.StatusOK, e.Search(req), isHead)
	case "/api/session":
		id := strings.TrimSpace(q.Get("id"))
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, "missing id parameter", isHead)
			return
		}
		focusTurn := parseOptionalTurnIndex(q.Get("focus"))
		sess, ok, err := e.SessionWithFocus(q.Get("harness"), id, q.Get("q"), focusTurn)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "session read failed", isHead)
			return
		}
		if !ok {
			writeJSONError(w, http.StatusNotFound, "session not found", isHead)
			return
		}
		writeJSON(w, http.StatusOK, sess, isHead)
	case "/api/graph":
		req := GraphRequest{
			Query:          q.Get("q"),
			Days:           parseQueryInt(q.Get("days")),
			MaxLanes:       parseQueryInt(q.Get("max_lanes")),
			MaxNodes:       parseQueryInt(q.Get("max_nodes")),
			IncludeSpawned: parseQueryBool(q.Get("include_spawned")),
		}
		writeJSON(w, http.StatusOK, e.Graph(req), isHead)
	case "/api/notes":
		writeJSON(w, http.StatusOK, e.NotesAndRecalls(), isHead)
	case "/api/topics":
		req := TopicsRequest{
			Query:          q.Get("q"),
			Kind:           q.Get("kind"),
			Sort:           q.Get("sort"),
			IncludeSpawned: parseQueryBool(q.Get("include_spawned")),
		}
		writeJSON(w, http.StatusOK, e.Topics(req), isHead)
	default:
		writeJSONError(w, http.StatusNotFound, "not found", isHead)
	}
}

type apiError struct {
	Error string `json:"error"`
}

func writeJSONError(w http.ResponseWriter, status int, msg string, isHead bool) {
	writeJSON(w, status, apiError{Error: msg}, isHead)
}

func writeJSON(w http.ResponseWriter, status int, payload any, isHead bool) {
	b, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "encode error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	if !isHead {
		_, _ = w.Write(b)
	}
}

func parseQueryInt(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

func parseOptionalTurnIndex(s string) int {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return -1
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

func parseQueryBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.Trim(host, "[]"))
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func hostFromHostPort(hostport string) string {
	h := strings.TrimSpace(hostport)
	if host, _, err := net.SplitHostPort(h); err == nil {
		return host
	}
	return strings.Trim(h, "[]")
}
