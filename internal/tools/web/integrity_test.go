package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/capability"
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

func TestSearchClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", r.Header.Get("Authorization"))
		}
		var payload SearchRequest
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if payload.Query != "golang" || payload.MaxResults != DefaultMaxResults ||
			payload.Topic != DefaultTopic || payload.Depth != DefaultDepth {
			t.Errorf("unexpected payload defaults: %+v", payload)
		}
		_ = json.NewEncoder(w).Encode(SearchResponse{
			Answer:  "Go language",
			Results: []SearchHit{{Title: "Go", URL: "https://go.dev", Score: 0.9}},
		})
	}))
	defer srv.Close()

	client := &Client{APIKey: " test-key ", Endpoint: srv.URL, HTTP: srv.Client()}
	resp, err := client.Search(context.Background(), SearchRequest{Query: " golang ", IncludeAnswer: true})
	if err != nil || resp.Query != "golang" || resp.Answer != "Go language" || len(resp.Results) != 1 {
		t.Fatalf("Search() = (%+v, %v)", resp, err)
	}
	if _, err := (&Client{Endpoint: srv.URL}).Search(context.Background(), SearchRequest{Query: "q"}); err == nil {
		t.Fatal("Search without APIKey = nil, want error")
	}
	if _, err := client.Search(context.Background(), SearchRequest{Query: "  "}); err == nil {
		t.Fatal("Search with blank query = nil, want error")
	}
	failClient := &Client{APIKey: "test-key", Endpoint: srv.URL + "/fail", HTTP: srv.Client()}
	if _, err := failClient.Search(context.Background(), SearchRequest{Query: "golang"}); err == nil {
		t.Fatal("Search on 401 = nil, want error")
	}
}

func TestSearchToolContract(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(SearchResponse{
			Answer: "Go language", Results: []SearchHit{{Title: "Go", URL: "https://go.dev", Score: 0.9}},
		})
	}))
	defer srv.Close()
	client := &Client{APIKey: "test-key", Endpoint: srv.URL, HTTP: srv.Client()}
	out, err := NewSearchTool(client).Call(context.Background(), map[string]any{"query": "golang", "include_answer": true})
	if err != nil || out["answer"] != "Go language" {
		t.Fatalf("SearchTool.Call = (%v, %v)", out, err)
	}
	var te *capability.ToolError
	failClient := &Client{APIKey: "test-key", Endpoint: srv.URL + "/fail", HTTP: srv.Client()}
	if _, err := NewSearchTool(failClient).Call(context.Background(), map[string]any{"query": "golang"}); !errors.As(err, &te) || te.Code != capability.ErrAuth {
		t.Fatalf("SearchTool 401 err = %v, want ErrAuth", err)
	}
	if _, err := NewSearchTool(nil).Call(context.Background(), map[string]any{"query": "golang"}); !errors.As(err, &te) || te.Code != capability.ErrUnavailable {
		t.Fatalf("SearchTool nil err = %v, want ErrUnavailable", err)
	}
}
