package classify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
		{strings.Repeat("a", 1600), route.TierStandard},
		{strings.Repeat("a", 8001), route.TierDeep},
	}
	for _, tc := range cases {
		if got := FastHeuristic(tc.task); got != tc.want {
			t.Errorf("FastHeuristic(%d chars) = %q; want %q", len(tc.task), got, tc.want)
		}
	}
}

func newClassifierTestServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write(systemOneResponse("frontier",
				map[string]float64{"fast": 0.02, "standard": 0.03, "deep": 0.10, "frontier": 0.85},
				0.85, map[string]float64{"ambiguous_design": 0.80, "mechanical_edit": 0.05}))
		case "/low":
			_, _ = w.Write(systemOneResponse("fast",
				map[string]float64{"fast": 0.45, "standard": 0.40, "deep": 0.10, "frontier": 0.05},
				0.45, map[string]float64{"mechanical_edit": 0.40, "ambiguous_design": 0.35}))
		case "/deep-composite":
			_, _ = w.Write(systemOneResponse("standard",
				map[string]float64{"fast": 0.10, "standard": 0.50, "deep": 0.35, "frontier": 0.05},
				0.50, map[string]float64{"subtle_bug_or_concurrency": 0.80}))
		case "/fast-composite":
			_, _ = w.Write(systemOneResponse("standard",
				map[string]float64{"fast": 0.40, "standard": 0.50, "deep": 0.08, "frontier": 0.02},
				0.50, map[string]float64{"mechanical_edit": 0.90, "subtle_bug_or_concurrency": 0.05}))
		case "/slow":
			select {
			case <-time.After(150 * time.Millisecond):
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
}

func TestClassifierFailOpen(t *testing.T) {
	off := NewClassifier(nil).Classify(context.Background(), "fix typo")
	if off.By != "fast" || off.Tier != route.TierFast || len(off.Tried) != 2 || off.Tried[0].Outcome != "off" {
		t.Fatalf("Classify(nil jev) = %+v; want fast verdict with jev off", off)
	}
	srv := newClassifierTestServer()
	defer srv.Close()

	failClient, err := NewJevClient(srv.URL + "/fail")
	if err != nil {
		t.Fatal(err)
	}
	fallback := NewClassifier(failClient).Classify(context.Background(), "fix deadlock")
	if fallback.By != "fast" || fallback.Tier != route.TierDeep || fallback.Tried[0].Outcome != "unavailable" {
		t.Fatalf("Classify(failing jev) = %+v; want fail-open deep verdict", fallback)
	}

	slowClient, err := NewJevClientWithTimeout(srv.URL+"/slow", 30*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	timedOut := NewClassifier(slowClient).Classify(context.Background(), "fix typo")
	if timedOut.By != "fast" || timedOut.Tier != route.TierFast || timedOut.Tried[0].Outcome != "unavailable" {
		t.Fatalf("Classify(timeout jev) = %+v; want fail-open fast verdict", timedOut)
	}
}

func TestClassifierVerdictsAndDiagnostics(t *testing.T) {
	srv := newClassifierTestServer()
	defer srv.Close()

	okClient, err := NewJevClient(srv.URL + "/ok")
	if err != nil {
		t.Fatal(err)
	}
	jevVerdict := NewClassifier(okClient).Classify(context.Background(), "fix typo")
	if jevVerdict.By != "jev" || jevVerdict.Tier != route.TierFrontier || jevVerdict.TopProb != 0.85 {
		t.Fatalf("Classify(ok jev) = %+v; want jev frontier verdict", jevVerdict)
	}
	raw, err := json.Marshal(jevVerdict)
	if err != nil {
		t.Fatalf("json.Marshal(Verdict) error = %v", err)
	}
	var decoded Verdict
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Features["ambiguous_design"] != 0.80 {
		t.Fatalf("JSON round-trip = %+v, err=%v", decoded, err)
	}

	lowClient, err := NewJevClient(srv.URL + "/low")
	if err != nil {
		t.Fatal(err)
	}
	low := NewClassifier(lowClient).Classify(context.Background(), "implement webhook handler")
	if low.By != "fast" || low.Tier != route.TierStandard || low.Tried[0].Outcome != "low_confidence" || low.Confidence != 0.45 {
		t.Fatalf("Classify(low confidence) = %+v; want low_confidence fallback", low)
	}
}

func TestClassifierCompositeOverrides(t *testing.T) {
	srv := newClassifierTestServer()
	defer srv.Close()

	deepClient, err := NewJevClient(srv.URL + "/deep-composite")
	if err != nil {
		t.Fatal(err)
	}
	if deep := NewClassifier(deepClient).Classify(context.Background(), "edit"); deep.By != "jev" || deep.Tier != route.TierDeep {
		t.Fatalf("Classify(deep composite) = %+v; want jev deep verdict", deep)
	}
	fastClient, err := NewJevClient(srv.URL + "/fast-composite")
	if err != nil {
		t.Fatal(err)
	}
	if fast := NewClassifier(fastClient).Classify(context.Background(), "refactor this module"); fast.By != "jev" || fast.Tier != route.TierFast {
		t.Fatalf("Classify(fast composite) = %+v; want jev fast verdict", fast)
	}
}
