package serve

import (
	"bytes"
	"compress/gzip"
	"context"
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
	"sync"

	"github.com/vshulcz/deja-vu/internal/serve/ui"
	"github.com/vshulcz/deja-vu/internal/vault"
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

const maxOpenRequestBodyBytes = 32768

type openRemoteClientKey struct{}

func isRemoteOpenContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(openRemoteClientKey{}).(bool)
	return v
}

func handleOpenAPI(w http.ResponseWriter, r *http.Request, e *Engine) {
	if dek, err := vault.CheckUnlocked(e.cfg.IndexDir); err != nil {
		e.purgeForVaultLock()
		writeJSONError(w, http.StatusLocked, "vault is locked", false)
		return
	} else if len(dek) > 0 {
		clear(dek)
	}
	if err := e.TriggerReloadIfStaleAsync(); err != nil {
		if errors.Is(err, vault.ErrLocked) || errors.Is(err, vault.ErrKeyUnavailable) {
			e.purgeForVaultLock()
			writeJSONError(w, http.StatusLocked, "vault is locked", false)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "reload failed", false)
		return
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxOpenRequestBodyBytes))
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
	ctx := r.Context()
	if rem := strings.TrimSpace(r.RemoteAddr); rem != "" && !isLoopbackHost(hostFromHostPort(rem)) {
		ctx = context.WithValue(ctx, openRemoteClientKey{}, true)
	}
	resp, status, err := e.Open(ctx, req)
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
	if dek, err := vault.CheckUnlocked(e.cfg.IndexDir); err != nil {
		e.purgeForVaultLock()
		writeJSONError(w, http.StatusLocked, "vault is locked", isHead)
		return
	} else if len(dek) > 0 {
		clear(dek)
	}
	if err := e.TriggerReloadIfStaleAsync(); err != nil {
		if errors.Is(err, vault.ErrLocked) || errors.Is(err, vault.ErrKeyUnavailable) {
			e.purgeForVaultLock()
			writeJSONError(w, http.StatusLocked, "vault is locked", isHead)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "reload failed", isHead)
		return
	}
	q := r.URL.Query()
	switch p {
	case "/api/meta":
		writeJSONRequest(w, r, http.StatusOK, e.Meta(), isHead)
	case "/api/search":
		req := SearchRequest{
			Query:          q.Get("q"),
			Sort:           q.Get("sort"),
			Limit:          parseQueryInt(q.Get("limit")),
			Offset:         parseQueryInt(q.Get("offset")),
			IncludeSpawned: parseQueryBool(q.Get("include_spawned")),
			AsOf:           q.Get("as_of"),
		}
		resp := e.SearchContext(r.Context(), req)
		if r.Context().Err() != nil {
			return
		}
		writeJSONRequest(w, r, http.StatusOK, resp, isHead)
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
		writeJSONRequest(w, r, http.StatusOK, sess, isHead)
	case "/api/turn", "/api/session/turn":
		id := strings.TrimSpace(q.Get("id"))
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, "missing id parameter", isHead)
			return
		}
		turnRaw := strings.TrimSpace(q.Get("turn"))
		if turnRaw == "" {
			turnRaw = strings.TrimSpace(q.Get("seq"))
		}
		if turnRaw == "" {
			writeJSONError(w, http.StatusBadRequest, "missing turn parameter", isHead)
			return
		}
		turnIdx, err := strconv.Atoi(turnRaw)
		if err != nil || turnIdx < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid turn parameter", isHead)
			return
		}
		turnResp, ok, err := e.TurnWithQuery(q.Get("harness"), id, turnIdx, q.Get("q"))
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "turn read failed", isHead)
			return
		}
		if !ok {
			writeJSONError(w, http.StatusNotFound, "turn not found", isHead)
			return
		}
		writeJSONRequest(w, r, http.StatusOK, turnResp, isHead)
	case "/api/inspect":
		limitVal := 0
		if rawLim := strings.TrimSpace(q.Get("limit")); rawLim != "" {
			parsed, err := strconv.Atoi(rawLim)
			if err != nil || parsed < 0 {
				writeJSONError(w, http.StatusBadRequest, "invalid limit parameter", isHead)
				return
			}
			limitVal = min(parsed, maxInspectLimit)
		}
		req := InspectRequest{
			Target:  q.Get("target"),
			Harness: q.Get("harness"),
			ID:      q.Get("id"),
			View:    q.Get("view"),
			Cursor:  q.Get("cursor"),
			Limit:   limitVal,
			Filter:  q.Get("filter"),
			Role:    q.Get("role"),
			Tool:    q.Get("tool"),
			Fields:  q.Get("fields"),
		}
		resp, status, err := e.Inspect(req)
		if err != nil {
			writeJSONError(w, status, err.Error(), isHead)
			return
		}
		writeJSONRequest(w, r, http.StatusOK, resp, isHead)
	case "/api/graph":
		req := GraphRequest{
			Query:          q.Get("q"),
			Days:           parseQueryInt(q.Get("days")),
			MaxLanes:       parseQueryInt(q.Get("max_lanes")),
			MaxNodes:       parseQueryInt(q.Get("max_nodes")),
			IncludeSpawned: parseQueryBool(q.Get("include_spawned")),
			Zoom:           q.Get("zoom"),
			FocusLane:      q.Get("focus_lane"),
			FocusHarness:   q.Get("focus_harness"),
			FocusID:        q.Get("focus_id"),
		}
		writeJSONRequest(w, r, http.StatusOK, e.Graph(req), isHead)
	case "/api/notes":
		writeJSONRequest(w, r, http.StatusOK, e.NotesAndRecalls(), isHead)
	case "/api/topics":
		req := TopicsRequest{
			Query:          q.Get("q"),
			Kind:           q.Get("kind"),
			Sort:           q.Get("sort"),
			IncludeSpawned: parseQueryBool(q.Get("include_spawned")),
		}
		writeJSONRequest(w, r, http.StatusOK, e.Topics(req), isHead)
	case "/api/t3/projects":
		if rem := strings.TrimSpace(r.RemoteAddr); rem != "" && !isLoopbackHost(hostFromHostPort(rem)) {
			writeJSONRequest(w, r, http.StatusOK, T3ProjectsResponse{Available: false, Projects: []T3Project{}}, isHead)
			return
		}
		writeJSONRequest(w, r, http.StatusOK, ListT3Projects(), isHead)
	case "/api/transmute/preview":
		id := strings.TrimSpace(q.Get("id"))
		if id == "" {
			writeJSONError(w, http.StatusBadRequest, "missing id parameter", isHead)
			return
		}
		atTurn := 0
		if rawTurn := strings.TrimSpace(q.Get("at_turn")); rawTurn != "" {
			parsed, err := strconv.Atoi(rawTurn)
			if err != nil || parsed < 0 {
				writeJSONError(w, http.StatusBadRequest, "invalid at_turn parameter", isHead)
				return
			}
			atTurn = parsed
		}
		isRemote := false
		if rem := strings.TrimSpace(r.RemoteAddr); rem != "" && !isLoopbackHost(hostFromHostPort(rem)) {
			isRemote = true
		}
		prevReq := TransmutePreviewRequest{
			Harness: q.Get("harness"),
			ID:      id,
			To:      q.Get("to"),
			Mode:    q.Get("mode"),
			AtTurn:  atTurn,
			Goal:    q.Get("goal"),
			Remote:  isRemote,
		}
		resp, status, err := e.PreviewTransmute(prevReq)
		if err != nil {
			writeJSONError(w, status, err.Error(), isHead)
			return
		}
		writeJSONRequest(w, r, http.StatusOK, resp, isHead)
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

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

func acceptsGzip(hdr string) bool {
	if hdr == "" {
		return false
	}
	gzipAllowed := false
	gzipRejected := false
	starAllowed := false
	for part := range strings.SplitSeq(hdr, ",") {
		enc, params, hasParams := strings.Cut(part, ";")
		enc = strings.TrimSpace(enc)
		if !strings.EqualFold(enc, "gzip") && enc != "*" {
			continue
		}
		q := 1.0
		valid := true
		if hasParams {
			for param := range strings.SplitSeq(params, ";") {
				k, v, ok := strings.Cut(param, "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
					continue
				}
				parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err != nil || parsed < 0 || parsed > 1 {
					valid = false
					break
				}
				q = parsed
			}
		}
		if !valid {
			continue
		}
		if strings.EqualFold(enc, "gzip") {
			if q == 0 {
				gzipRejected = true
				gzipAllowed = false
			} else if !gzipRejected {
				gzipAllowed = true
			}
		} else if enc == "*" {
			starAllowed = q > 0
		}
	}
	return gzipAllowed || (starAllowed && !gzipRejected)
}

func writeJSON(w http.ResponseWriter, status int, payload any, isHead bool) {
	writeJSONRequest(w, nil, status, payload, isHead)
}

func writeJSONRequest(w http.ResponseWriter, r *http.Request, status int, payload any, isHead bool) {
	b, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "encode error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if !isHead && r != nil && len(b) >= 2048 {
		w.Header().Add("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Get("Accept-Encoding")) {
			var gzBuf bytes.Buffer
			gz := gzipWriterPool.Get().(*gzip.Writer)
			gz.Reset(&gzBuf)
			_, werr := gz.Write(b)
			cerr := gz.Close()
			gzipWriterPool.Put(gz)
			if werr == nil && cerr == nil && gzBuf.Len() < len(b) {
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Content-Length", strconv.Itoa(gzBuf.Len()))
				w.WriteHeader(status)
				_, _ = w.Write(gzBuf.Bytes())
				return
			}
		}
	}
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
