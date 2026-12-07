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
