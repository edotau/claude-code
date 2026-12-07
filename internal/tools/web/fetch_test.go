package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStripHTML(t *testing.T) {
	raw := `<html><head><title>Head</title><style>p{color:red}</style></head>
<body><!-- hidden --><h1>Hello &amp; Welcome</h1><script>alert(1)</script><p>Line   one</p><p>Line two</p></body></html>`
	got := StripHTML(raw)
	want := "Hello & Welcome\n\nLine one\n\nLine two"
	if got != want {
		t.Fatalf("StripHTML() = %q, want %q", got, want)
	}
}

func TestFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><title>Docs &amp; Guide</title></head><body><p>Body text</p></body></html>`))
		case "/big":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(strings.Repeat("a", 64)))
		case "/bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte{0x00, 0x01})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	page, err := Fetch(context.Background(), srv.Client(), srv.URL+"/html", 0)
	if err != nil || page.Title != "Docs & Guide" || page.Content != "Body text" || page.Truncated {
		t.Fatalf("Fetch(/html) = (%+v, %v)", page, err)
	}
	trunc, err := Fetch(context.Background(), srv.Client(), srv.URL+"/big", 16)
	if err != nil || !trunc.Truncated || len(trunc.Content) != 16 {
		t.Fatalf("Fetch(/big) = (%+v, %v), want truncated 16 bytes", trunc, err)
	}
	if _, err := Fetch(context.Background(), srv.Client(), srv.URL+"/bin", 0); err == nil {
		t.Fatal("Fetch(/bin) = nil, want unsupported content type error")
	}
	if p, err := Fetch(context.Background(), srv.Client(), srv.URL+"/err", 0); err == nil || p.StatusCode != 500 {
		t.Fatalf("Fetch(/err) = (%+v, %v), want status 500 error", p, err)
	}
	if _, err := Fetch(context.Background(), srv.Client(), "ftp://example.com/file", 0); err == nil {
		t.Fatal("Fetch(ftp) = nil, want scheme validation error")
	}
}
