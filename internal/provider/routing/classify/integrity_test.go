package classify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestFastHeuristic(t *testing.T) {
	cases := []struct {
		task string
		want route.Tier
	}{
		{"", route.TierStandard},
		{"fix typo in readme", route.TierFast},
		{"implement webhook handler", route.TierStandard},
		{"fix deadlock", route.TierDeep},
		{"propose novel algorithm", route.TierFrontier},
	}
	for _, tc := range cases {
		if got := FastHeuristic(tc.task); got != tc.want {
			t.Errorf("FastHeuristic(%q) = %q; want %q", tc.task, got, tc.want)
		}
	}
}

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

func TestClassifierFailOpen(t *testing.T) {
	off := NewClassifier(nil).Classify(context.Background(), "fix typo")
	if off.By != "fast" || off.Tier != route.TierFast || len(off.Tried) != 2 || off.Tried[0].Outcome != "off" {
		t.Fatalf("Classify(nil jev) = %+v; want fast verdict with jev off", off)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			_, _ = w.Write([]byte(`{"tier":"frontier"}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	failClient, err := NewJevClient(srv.URL + "/fail")
	if err != nil {
		t.Fatal(err)
	}
	fallback := NewClassifier(failClient).Classify(context.Background(), "fix deadlock")
	if fallback.By != "fast" || fallback.Tier != route.TierDeep || fallback.Tried[0].Outcome != "unavailable" {
		t.Fatalf("Classify(failing jev) = %+v; want fail-open deep verdict", fallback)
	}
	okClient, err := NewJevClient(srv.URL + "/ok")
	if err != nil {
		t.Fatal(err)
	}
	jev := NewClassifier(okClient).Classify(context.Background(), "fix typo")
	if jev.By != "jev" || jev.Tier != route.TierFrontier || len(jev.Tried) != 1 || jev.Tried[0].Outcome != "ok" {
		t.Fatalf("Classify(ok jev) = %+v; want jev frontier verdict", jev)
	}
}
