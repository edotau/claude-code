package classify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestJevClientValidationAndClassify(t *testing.T) {
	badEndpoints := []string{
		"https://127.0.0.1:11401/classify",
		"http://example.com/classify",
		"http://user@127.0.0.1:11401/classify",
		"http://127.0.0.1:11401/classify#frag",
	}
	for _, ep := range badEndpoints {
		if _, err := NewJevClient(ep); err == nil {
			t.Errorf("NewJevClient(%q) = nil; want error", ep)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte(`{"tier":"deep"}`))
		case "/bad":
			_, _ = w.Write([]byte(`{"tier":"unknown"}`))
		case "/conflict":
			_, _ = w.Write([]byte(`{"tier":"fast","pick":"deep"}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	okClient, err := NewJevClient(srv.URL + "/ok")
	if err != nil {
		t.Fatalf("NewJevClient(ok) error = %v", err)
	}
	if tier, err := okClient.Classify(context.Background(), "fix typo"); err != nil || tier != route.TierDeep {
		t.Fatalf("Classify(/ok) = %q, %v; want %q, nil", tier, err, route.TierDeep)
	}
	for _, path := range []string{"/bad", "/conflict", "/err"} {
		client, err := NewJevClient(srv.URL + path)
		if err != nil {
			t.Fatalf("NewJevClient(%s) error = %v", path, err)
		}
		if _, err := client.Classify(context.Background(), "task"); err == nil {
			t.Errorf("Classify(%s) = nil; want error", path)
		}
	}
}
