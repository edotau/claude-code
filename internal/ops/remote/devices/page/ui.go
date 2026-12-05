// Package page embeds the credential-free, read-only mobile status view.
package page

import (
	_ "embed"
	"net/http"
	"strconv"
)

//go:embed page.html
var page string

//go:embed style.css
var style string

//go:embed app.js
var script string

// ServeHTTP serves only fixed assets; it never reads the filesystem or interpolates host state.
// The listener performs Tailscale admission before calling it.
func ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "read-only assets", http.StatusMethodNotAllowed)
		return
	}
	var content, mediaType string
	switch r.URL.Path {
	case "/", "/pair":
		content, mediaType = page, "text/html; charset=utf-8"
	case "/app.css":
		content, mediaType = style, "text/css; charset=utf-8"
	case "/app.js":
		content, mediaType = script, "text/javascript; charset=utf-8"
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(content))
	}
}
