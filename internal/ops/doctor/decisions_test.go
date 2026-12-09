package doctor_test

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/proc"
)

func TestDecisionsUnreachableLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	got := doctor.Decisions("http://" + addr + "/v1/systemone").Run(t.Context())
	if len(got) != 2 {
		t.Fatalf("got %d findings %+v, want 2", len(got), got)
	}
	if got[0].Status != doctor.StatusOK || got[1].Status != doctor.StatusSkip {
		t.Fatalf("statuses = [%s, %s], want [ok, skip]; findings=%+v", got[0].Status, got[1].Status, got)
	}
	if !strings.Contains(got[0].Summary, "8 embedded System One contracts valid") {
		t.Fatalf("findings[0].Summary = %q, want 6 contracts valid", got[0].Summary)
	}
}

func TestDecisionsConsistentAcrossPermutation(t *testing.T) {
	var seenOrders [][]string
	srv := newDecisionTestServer(t, func(keys []string) string {
		seenOrders = append(seenOrders, keys)
		return "fast"
	})
	defer srv.Close()

	got := doctor.Decisions(srv.URL + "/v1/systemone").Run(t.Context())
	if len(got) != 2 {
		t.Fatalf("got %d findings %+v, want 2", len(got), got)
	}
	if got[0].Status != doctor.StatusOK || got[1].Status != doctor.StatusOK {
		t.Fatalf("statuses = [%s, %s], want [ok, ok]; findings=%+v", got[0].Status, got[1].Status, got)
	}
	if len(seenOrders) != 2 {
		t.Fatalf("saw %d Ask calls, want 2", len(seenOrders))
	}
	rev := slices.Clone(seenOrders[0])
	slices.Reverse(rev)
	if !slices.Equal(seenOrders[1], rev) {
		t.Fatalf("permuted order = %v, want reverse of %v", seenOrders[1], seenOrders[0])
	}
	if !strings.Contains(got[1].Summary, "consistent across option permutation") {
		t.Fatalf("findings[1].Summary = %q, want consistent across option permutation", got[1].Summary)
	}
}

func TestDecisionsFlippedOnPermutation(t *testing.T) {
	srv := newDecisionTestServer(t, func(keys []string) string {
		if len(keys) > 0 && keys[0] == "standard" {
			return "standard"
		}
		return "fast"
	})
	defer srv.Close()

	got := doctor.Decisions(srv.URL + "/v1/systemone").Run(t.Context())
	if len(got) != 2 {
		t.Fatalf("got %d findings %+v, want 2", len(got), got)
	}
	if got[0].Status != doctor.StatusOK || got[1].Status != doctor.StatusWarn {
		t.Fatalf("statuses = [%s, %s], want [ok, warn]; findings=%+v", got[0].Status, got[1].Status, got)
	}
	if !strings.Contains(got[1].Summary, "choice flipped on option permutation") {
		t.Fatalf("findings[1].Summary = %q, want choice flipped on option permutation", got[1].Summary)
	}
	if !strings.Contains(got[1].Summary, "fast") || !strings.Contains(got[1].Summary, "standard") {
		t.Fatalf("findings[1].Summary = %q, want both choices named", got[1].Summary)
	}
}

func TestDecisionsPausedDuringActiveTraining(t *testing.T) {
	var askHits atomic.Int32
	srv := newDecisionTestServer(t, func([]string) string {
		askHits.Add(1)
		return "fast"
	})
	defer srv.Close()

	stateDir := t.TempDir()
	holdPath := proc.TrainingHoldPath(stateDir)
	if _, err := proc.AcquireTrainingHold(holdPath, os.Getpid(), "open-jev-v11"); err != nil {
		t.Fatalf("AcquireTrainingHold: %v", err)
	}
	paused := doctor.DecisionsWithState(srv.URL+"/v1/systemone", stateDir).Run(t.Context())
	if len(paused) != 2 || paused[0].Status != doctor.StatusOK || paused[1].Status != doctor.StatusSkip {
		t.Fatalf("paused findings = %+v, want [ok, skip]", paused)
	}
	if !strings.Contains(paused[1].Summary, "paused for active training") || askHits.Load() != 0 {
		t.Fatalf("paused = (%q, hits=%d), want paused summary with 0 hits", paused[1].Summary, askHits.Load())
	}

	if _, err := proc.ReleaseTrainingHold(holdPath, os.Getpid()); err != nil {
		t.Fatalf("ReleaseTrainingHold: %v", err)
	}
	resumed := doctor.DecisionsWithState(srv.URL+"/v1/systemone", stateDir).Run(t.Context())
	if len(resumed) != 2 || resumed[0].Status != doctor.StatusOK || resumed[1].Status != doctor.StatusOK || askHits.Load() != 2 {
		t.Fatalf("resumed = (%+v, hits=%d), want [ok, ok] with 2 hits", resumed, askHits.Load())
	}
}

func newDecisionTestServer(t *testing.T, pick func(criteriaKeys []string) string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/health" {
			_, _ = w.Write([]byte(`{"status":"ok","model":"jev-test","method":"systemone"}`))
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/systemone" {
			http.NotFound(w, r)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var payload struct {
			Questions map[string]struct {
				Criteria jev.OrderedMap `json:"criteria"`
			} `json:"questions"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		choice := pick(payload.Questions["tier"].Criteria.Keys())
		probs := map[string]float64{"fast": 0.1, "standard": 0.1, "deep": 0.05, "frontier": 0.05}
		probs[choice] = 0.7
		resp := jev.Response{
			Model: "jev-test",
			Answers: map[string]jev.Answer{
				"tier": {
					Type:          "choice",
					Choice:        choice,
					Probabilities: probs,
					Confidence:    0.7,
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
}
