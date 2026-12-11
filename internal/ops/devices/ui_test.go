package devices_test

import (
	"github.com/edotau/claude-code/internal/ops/devices"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestServeHTTPAssetsAndHeaders(t *testing.T) {
	cases := []struct {
		path        string
		contentType string
	}{
		{"/", "text/html; charset=utf-8"},
		{"/pair", "text/html; charset=utf-8"},
		{"/app.css", "text/css; charset=utf-8"},
		{"/app.js", "text/javascript; charset=utf-8"},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		devices.ServePage(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		res := rec.Result()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", tc.path, res.StatusCode)
		}
		if got := res.Header.Get("Content-Type"); got != tc.contentType {
			t.Fatalf("GET %s Content-Type = %q, want %q", tc.path, got, tc.contentType)
		}
		if res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET %s missing security/cache headers: %v", tc.path, res.Header)
		}
		if rec.Body.Len() == 0 || res.Header.Get("Content-Length") != strconv.Itoa(rec.Body.Len()) {
			t.Fatalf("GET %s body len=%d, Content-Length=%q", tc.path, rec.Body.Len(), res.Header.Get("Content-Length"))
		}
	}

	headRec := httptest.NewRecorder()
	devices.ServePage(headRec, httptest.NewRequest(http.MethodHead, "/", nil))
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 || headRec.Header().Get("Content-Length") == "" {
		t.Fatalf("HEAD / = (code=%d, len=%d, cl=%q)", headRec.Code, headRec.Body.Len(), headRec.Header().Get("Content-Length"))
	}
}

func TestServeHTTPMethodAndNotFound(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		rec := httptest.NewRecorder()
		devices.ServePage(rec, httptest.NewRequest(method, "/", nil))
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("%s / = (code=%d, allow=%q), want 405 GET, HEAD", method, rec.Code, rec.Header().Get("Allow"))
		}
	}
	for _, path := range []string{"/missing", "/../etc/passwd"} {
		rec := httptest.NewRecorder()
		devices.ServePage(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", path, rec.Code)
		}
	}
}
