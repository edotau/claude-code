package classify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/jev"
)

func TestAgentSelectContractAndPermuteChoice(t *testing.T) {
	reg, err := jev.LoadRegistry(assets.DecisionDefaults())
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	contract, ok := reg.Contracts["agent_select"]
	if !ok {
		t.Fatal("missing agent_select contract in decisions/defaults.json")
	}
	q := contract.Questions["agent_type"]
	crit, _ := q.Criteria.(map[string]any)
	if q.Type != "choice" || len(crit) != 7 {
		t.Fatalf("agent_type question = %+v, want choice with 7 roster options", q)
	}
	permuted := jev.PermuteChoice(q)
	if permuted.Criteria == nil {
		t.Fatal("PermuteChoice returned nil criteria")
	}
}

func TestClassifyAgentGatesAndFailOpen(t *testing.T) {
	var reply jev.Response
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jev.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer srv.Close()

	cases := []struct {
		name     string
		resp     jev.Response
		wantType string
		wantAg   route.AgentID
		wantAcc  bool
		wantAdv  bool
	}{
		{"codex review", jev.Response{Answers: map[string]jev.Answer{
			"agent_type":       {Choice: "codex", Probabilities: map[string]float64{"codex": 0.86, "claude": 0.08}},
			"needs_specialist": {Noul: 0.91},
		}}, "codex", route.AgentCodex, true, true},
		{"Explore scout", jev.Response{Answers: map[string]jev.Answer{
			"agent_type":       {Choice: "Explore", Probabilities: map[string]float64{"Explore": 0.78, "claude": 0.14}},
			"needs_specialist": {Noul: 0.82},
		}}, "Explore", route.AgentClaude, true, false},
		{"low specialist", jev.Response{Answers: map[string]jev.Answer{
			"agent_type":       {Choice: "codex", Probabilities: map[string]float64{"codex": 0.85, "claude": 0.15}},
			"needs_specialist": {Noul: 0.25},
		}}, "codex", route.AgentCodex, false, false},
	}
	for _, tc := range cases {
		reply = tc.resp
		v, err := ClassifyAgent(context.Background(), srv.URL, time.Second, AgentRequest{Prompt: tc.name})
		if err != nil || v.AgentType != tc.wantType || v.Agent != tc.wantAg || v.Accepted != tc.wantAcc || v.Advisory != tc.wantAdv {
			t.Fatalf("%s: got (%+v, %v)", tc.name, v, err)
		}
	}
}
