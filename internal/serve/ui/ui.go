// Package ui embeds and serves the self-contained web interface for deja serve.
package ui

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
	"sync"

	"github.com/vshulcz/deja-vu/internal/mark"
)

// CSP is the Content-Security-Policy header enforced across UI and API responses.
// All scripts, styles, and vector assets are served locally with zero external CDNs,
// while allowing loopback sidecar embedding (for example agy-web on 127.0.0.1).
const CSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'self' https://127.0.0.1:* https://localhost:* http://127.0.0.1:* http://localhost:*"

//go:embed index.html app.css app.js
var embeddedFS embed.FS

//go:embed index.html
var rawIndexHTML string

//go:embed app.css
var rawAppCSS []byte

//go:embed app.js
var rawAppJS []byte

type compiledBundle struct {
	indexHTML  []byte
	appCSS     []byte
	appJS      []byte
	faviconSVG []byte
}

var loadBundle = sync.OnceValue(func() compiledBundle {
	replacer := strings.NewReplacer(
		"{{MARK_READY}}", markPathsSVG(mark.Ready),
		"{{MARK_NOTHING}}", markPathsSVG(mark.Nothing),
		"{{MARK_ASLEEP}}", markPathsSVG(mark.Asleep),
	)
	renderedHTML := []byte(replacer.Replace(rawIndexHTML))
	favicon := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 22" shape-rendering="crispEdges">` + markPathsSVG(mark.Ready) + `</svg>`)

	return compiledBundle{
		indexHTML:  renderedHTML,
		appCSS:     rawAppCSS,
		appJS:      rawAppJS,
		faviconSVG: favicon,
	}
})

func markPathsSVG(m mark.Mood) string {
	paths := mark.Paths(m, 0, 0, 1, nil)
	var b strings.Builder
	for _, p := range paths {
		b.WriteString(`<path fill="`)
		b.WriteString(p.Fill)
		b.WriteString(`" d="`)
		b.WriteString(p.D)
		b.WriteString(`"/>`)
	}
	return b.String()
}

// Assets returns the raw embedded filesystem containing index.html, app.css, and app.js.
func Assets() fs.FS {
	return embeddedFS
}

// Handler returns an http.Handler serving the embedded UI shell, stylesheet,
// script, and pixel-crisp SVG favicon under strict offline security headers.
func Handler() http.Handler {
	b := loadBundle()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var contentType string
		var payload []byte

		switch r.URL.Path {
		case "/", "/index.html":
			contentType = "text/html; charset=utf-8"
			payload = b.indexHTML
		case "/app.css":
			contentType = "text/css; charset=utf-8"
			payload = b.appCSS
		case "/app.js":
			contentType = "application/javascript; charset=utf-8"
			payload = b.appJS
		case "/favicon.svg":
			contentType = "image/svg+xml"
			payload = b.faviconSVG
		default:
			http.NotFound(w, r)
			return
		}

		h := w.Header()
		h.Set("Content-Type", contentType)
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Content-Type-Options", "nosniff")
		if h.Get("Content-Security-Policy") == "" {
			h.Set("Content-Security-Policy", CSP)
		}
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(payload)
		}
	})
}
