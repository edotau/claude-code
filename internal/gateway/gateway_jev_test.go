package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/provider/routing/classify"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

func TestClassifyTaskTierSkipsWhenJevOmitted(t *testing.T) {
	if jevClassifyTimeout != 800*time.Millisecond {
		t.Fatalf("jevClassifyTimeout = %v, want %v", jevClassifyTimeout, 800*time.Millisecond)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	tbl, err := table.LoadJSON([]byte(`{"schema":1,"classifier":["fast"]}`))
	if err != nil {
		t.Fatalf("table.LoadJSON: %v", err)
	}
	got := classifyTaskTier(context.Background(), tbl, srv.URL+"/v1/systemone", "fix typo", false)
	if got != "" || calls.Load() != 0 {
		t.Fatalf("classifyTaskTier(no jev) = (%q, calls=%d), want (\"\", 0)", got, calls.Load())
	}
}

func TestClassifyTaskTierHighConfidenceDeep(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("request path = %q, want /v1/systemone", r.URL.Path)
		}
		resp := jev.Response{
			Model: "jev-9b",
			Answers: map[string]jev.Answer{
				"tier": {
					Type:          "choice",
					Choice:        "deep",
					Probabilities: map[string]float64{"fast": 0.02, "standard": 0.05, "deep": 0.90, "frontier": 0.03},
					Confidence:    0.90,
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	tbl, err := table.LoadJSON([]byte(`{"schema":1,"classifier":["jev","fast"]}`))
	if err != nil {
		t.Fatalf("table.LoadJSON: %v", err)
	}
	got := classifyTaskTier(context.Background(), tbl, srv.URL+"/v1/systemone", "implement helper", false)
	if got != route.TierDeep || calls.Load() != 1 {
		t.Fatalf("classifyTaskTier(high-conf deep) = (%q, calls=%d), want (%q, 1)", got, calls.Load(), route.TierDeep)
	}
}

func TestClassifyTaskTierFailOpenOn503(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	tbl, err := table.LoadJSON([]byte(`{"schema":1,"classifier":["jev","fast"]}`))
	if err != nil {
		t.Fatalf("table.LoadJSON: %v", err)
	}
	const task = "fix typo"
	got := classifyTaskTier(context.Background(), tbl, srv.URL+"/v1/systemone", task, false)
	want := classify.FastHeuristic(task)
	if got != want || calls.Load() != 1 {
		t.Fatalf("classifyTaskTier(503) = (%q, calls=%d), want (%q, 1)", got, calls.Load(), want)
	}
}

func TestClassifyTaskTierRespectsRoutingOptIn(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	tbl, err := table.LoadJSON([]byte(`{"schema":1,"classifier":["jev","fast"]}`))
	if err != nil {
		t.Fatalf("table.LoadJSON: %v", err)
	}
	if got := classifyTaskTier(context.Background(), tbl, "", "implement helper", false); got != "" {
		t.Fatalf("classifyTaskTier(no opt-in) = %q, want empty", got)
	}
}

func TestNormalizeMagnitudeQwen4(t *testing.T) {
	id, fam := normalizeMagnitudeModel("hf:unsloth/Qwen4-35B-A3B-GGUF/UD-Q6_K_XL/Qwen4-35B-A3B-UD-Q6_K_XL-00001-of-00002.gguf")
	if id != "qwen4-35b-a3b" || fam != "qwen" {
		t.Fatalf("normalizeMagnitudeModel(qwen4) = (%q, %q), want (qwen4-35b-a3b, qwen)", id, fam)
	}
}

func TestMergeSharedIDsPrefersLargestLocalBuild(t *testing.T) {
	got := mergeSharedIDs([]reach.ServedModel{
		{ID: "qwen4-35b-a3b", Served: "local:qwen4-35b-a3b-magq-25gb-iq2_m:1af80c9eec4f"},
		{ID: "qwen4-35b-a3b", Served: "local:qwen4-35b-a3b-magq-31gb-iq2_m:9bdcf0a2b489"},
		{ID: "qwen4-35b-a3b", Served: "local:qwen4-35b-a3b-magq-27gb-iq2_s:a8f871c0fdf5"},
	})
	if len(got) != 1 || got[0].Served != "local:qwen4-35b-a3b-magq-31gb-iq2_m:9bdcf0a2b489" {
		t.Fatalf("mergeSharedIDs = %+v, want single 31gb Served ID", got)
	}
}
