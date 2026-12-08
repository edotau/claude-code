package classify

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/jev"
)

func systemOneResponse(tier string, probs map[string]float64, conf float64, nouls map[string]float64) []byte {
	answers := map[string]jev.Answer{
		"tier": {
			Type:          "choice",
			Choice:        tier,
			Probabilities: probs,
			Confidence:    conf,
		},
	}
	for k, p := range nouls {
		answers[k] = jev.Answer{Type: "noul", Noul: p}
	}
	raw, _ := json.Marshal(jev.Response{Model: "jev-2b", Answers: answers})
	return raw
}

func TestJevClientValidationAndNil(t *testing.T) {
	badEndpoints := []string{
		"https://127.0.0.1:11401/v1/systemone",
		"http://example.com/v1/systemone",
		"http://user@127.0.0.1:11401/v1/systemone",
		"http://127.0.0.1:11401/v1/systemone#frag",
	}
	for _, ep := range badEndpoints {
		if _, err := NewJevClient(ep); err == nil {
			t.Errorf("NewJevClient(%q) = nil; want error", ep)
		}
	}
	if _, err := NewJevClient(""); err != nil {
		t.Fatalf("NewJevClient(\"\") error = %v", err)
	}
	if _, err := NewJevClientWithTimeout("", 100*time.Millisecond); err != nil {
		t.Fatalf("NewJevClientWithTimeout(\"\", 100ms) error = %v", err)
	}
	var nilClient *JevClient
	if _, err := nilClient.ClassifyDetailed(context.Background(), "task"); err == nil {
		t.Error("nil JevClient.ClassifyDetailed = nil; want error")
	}
	if _, err := nilClient.Classify(context.Background(), "task"); err == nil {
		t.Error("nil JevClient.Classify = nil; want error")
	}
}

func TestJevClientBatchedRequestAndHighConfidence(t *testing.T) {
	var seenReq jev.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&seenReq); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		nouls := map[string]float64{"multi_package_arch": 0.2, "subtle_bug_or_concurrency": 0.1,
			"ambiguous_design": 0.15, "high_blast_radius": 0.1, "mechanical_edit": 0.05}
		probs := map[string]float64{"fast": 0.05, "standard": 0.85, "deep": 0.08, "frontier": 0.02}
		_, _ = w.Write(systemOneResponse("standard", probs, 0.85, nouls))
	}))
	defer srv.Close()

	client, err := NewJevClient(srv.URL + "/v1/systemone")
	if err != nil {
		t.Fatalf("NewJevClient error = %v", err)
	}
	verdict, err := client.ClassifyDetailed(context.Background(), "add json flag")
	if err != nil || !verdict.Accepted || verdict.Tier != route.TierStandard || verdict.TopProb != 0.85 {
		t.Fatalf("ClassifyDetailed = %+v, err=%v", verdict, err)
	}
	if math.Abs(verdict.Margin-(0.85/0.08)) > 1e-9 {
		t.Errorf("Margin=%v; want %v", verdict.Margin, 0.85/0.08)
	}
	assertRoutingRequestShape(t, seenReq, "add json flag")
	if tier, err := client.Classify(context.Background(), "add json flag"); err != nil || tier != route.TierStandard {
		t.Fatalf("Classify = %q, %v; want %q, nil", tier, err, route.TierStandard)
	}
}

func assertRoutingRequestShape(t *testing.T, req jev.Request, task string) {
	t.Helper()
	state, ok := req.State.(map[string]any)
	if !ok || state["task"] != task || state["prompt"] != task {
		t.Errorf("request state = %#v; want task and prompt set", req.State)
	}
	for _, qid := range append([]string{"tier"}, routingFeatureNames...) {
		if _, ok := req.Questions[qid]; !ok {
			t.Errorf("request missing question %q", qid)
		}
	}
}

type gateCase struct {
	name     string
	payload  []byte
	wantTier route.Tier
	wantAcc  bool
	wantErr  bool
}

func routingGateCases() []gateCase {
	return []gateCase{
		{"low_confidence", systemOneResponse("standard",
			map[string]float64{"fast": 0.10, "standard": 0.75, "deep": 0.10, "frontier": 0.05}, 0.75,
			map[string]float64{"mechanical_edit": 0.2}), route.TierStandard, false, false},
		{"composite_deep_subtle_bug", systemOneResponse("standard",
			map[string]float64{"fast": 0.05, "standard": 0.55, "deep": 0.35, "frontier": 0.05}, 0.55,
			map[string]float64{"subtle_bug_or_concurrency": 0.75}), route.TierDeep, true, false},
		{"composite_deep_weighted", systemOneResponse("standard",
			map[string]float64{"fast": 0.10, "standard": 0.50, "deep": 0.35, "frontier": 0.05}, 0.50,
			map[string]float64{"multi_package_arch": 0.80, "high_blast_radius": 0.70, "ambiguous_design": 0.60, "subtle_bug_or_concurrency": 0.20}),
			route.TierDeep, true, false},
		{"composite_deep_preserves_frontier", systemOneResponse("frontier",
			map[string]float64{"fast": 0.05, "standard": 0.10, "deep": 0.25, "frontier": 0.60}, 0.60,
			map[string]float64{"subtle_bug_or_concurrency": 0.85}), route.TierFrontier, true, false},
		{"composite_deep_overrides_frontier", systemOneResponse("frontier",
			map[string]float64{"fast": 0.10, "standard": 0.25, "deep": 0.25, "frontier": 0.40}, 0.40,
			map[string]float64{"subtle_bug_or_concurrency": 0.85}), route.TierDeep, true, false},
		{"composite_fast_selection", systemOneResponse("standard",
			map[string]float64{"fast": 0.40, "standard": 0.50, "deep": 0.08, "frontier": 0.02}, 0.50,
			map[string]float64{"mechanical_edit": 0.90, "subtle_bug_or_concurrency": 0.10}), route.TierFast, true, false},
		{"composite_fast_blocked_by_deep", systemOneResponse("standard",
			map[string]float64{"fast": 0.40, "standard": 0.50, "deep": 0.08, "frontier": 0.02}, 0.50,
			map[string]float64{"mechanical_edit": 1.0, "subtle_bug_or_concurrency": 0.30}), route.TierStandard, false, false},
		{"invalid_tier_rejected", systemOneResponse("unknown", map[string]float64{"unknown": 0.9}, 0.9, nil), "", false, true},
		{"missing_tier_rejected", []byte(`{"model":"jev-2b","answers":{"mechanical_edit":{"type":"noul","noul":0.9}}}`), "", false, true},
	}
}

func TestJevClientGatesAndFallbacks(t *testing.T) {
	for _, tc := range routingGateCases() {
		t.Run(tc.name, func(t *testing.T) { runRoutingGateCase(t, tc) })
	}
}

func runRoutingGateCase(t *testing.T, tc gateCase) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(tc.payload)
	}))
	defer srv.Close()
	client, err := NewJevClient(srv.URL)
	if err != nil {
		t.Fatalf("NewJevClient error = %v", err)
	}
	v, err := client.ClassifyDetailed(context.Background(), "task")
	if tc.wantErr {
		if err == nil {
			t.Fatalf("ClassifyDetailed = %+v, nil; want error", v)
		}
		return
	}
	if err != nil || v.Accepted != tc.wantAcc || v.Tier != tc.wantTier {
		t.Fatalf("ClassifyDetailed = %+v, err=%v; want Accepted=%v Tier=%q", v, err, tc.wantAcc, tc.wantTier)
	}
	tier, clsErr := client.Classify(context.Background(), "task")
	if tc.wantAcc && (clsErr != nil || tier != tc.wantTier) {
		t.Fatalf("Classify = %q, %v; want %q, nil", tier, clsErr, tc.wantTier)
	}
	if !tc.wantAcc && clsErr == nil {
		t.Fatalf("Classify = %q, nil; want below-threshold error", tier)
	}
}

func TestJevClientErrorsAndTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			select {
			case <-time.After(200 * time.Millisecond):
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	errClient, err := NewJevClient(srv.URL + "/err")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := errClient.ClassifyDetailed(context.Background(), "task"); err == nil {
		t.Error("ClassifyDetailed(/err) = nil; want error")
	}

	slowClient, err := NewJevClientWithTimeout(srv.URL+"/slow", 40*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := slowClient.ClassifyDetailed(context.Background(), "task"); err == nil {
		t.Error("ClassifyDetailed(/slow) = nil; want timeout error")
	}
}
