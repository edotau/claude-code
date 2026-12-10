package spawn_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/spawn"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/proc"
)

func newJevHandler(t *testing.T, fn http.HandlerFunc) event.HookHandler {
	t.Helper()
	srv := httptest.NewServer(fn)
	t.Cleanup(srv.Close)
	client, err := jev.NewClient(srv.URL+"/v1/systemone", 100*time.Millisecond)
	if err != nil {
		t.Fatalf("jev.NewClient: %v", err)
	}
	return spawn.New(spawn.Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Jev:    client,
	})
}

func writeJevNoulResponse(t *testing.T, w http.ResponseWriter, scores map[string]float64) {
	t.Helper()
	answers := make(map[string]jev.Answer, len(scores))
	for k, v := range scores {
		answers[k] = jev.Answer{Type: "noul", Noul: v}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(jev.Response{Model: "jev-test", Answers: answers}); err != nil {
		t.Fatalf("encode response: %v", err)
	}
}

func TestSpawnHandbackVerifyNilClient(t *testing.T) {
	h := spawn.New(spawn.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	dec, err := h.Handle(context.Background(), event.HookInput{
		Event:                event.SubagentStop,
		Prompt:               "Implement feature X.",
		LastAssistantMessage: "Implemented feature X.\nUNFIXED: none",
	})
	if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
		t.Fatalf("nil Jev client = (%+v, %v), want empty allow", dec, err)
	}
}

type jevVerifyCase struct {
	name         string
	scores       map[string]float64
	wantAction   event.HookAction
	wantContains []string
}

func TestSpawnHandbackVerifyOutcomes(t *testing.T) {
	cases := []jevVerifyCase{
		{
			name:         "supported handback",
			scores:       map[string]float64{"claims_done": 0.9, "evidence_supports_claim": 0.9, "requirements_covered": 0.9},
			wantAction:   event.ActionAllow,
			wantContains: nil,
		},
		{
			name:         "not claiming done",
			scores:       map[string]float64{"claims_done": 0.1, "evidence_supports_claim": 0.1, "requirements_covered": 0.1},
			wantAction:   event.ActionAllow,
			wantContains: nil,
		},
		{
			name:         "unsupported done claim",
			scores:       map[string]float64{"claims_done": 0.95, "evidence_supports_claim": 0.2, "requirements_covered": 0.8},
			wantAction:   event.ActionContext,
			wantContains: []string{"risk=0.80", "evidence_supports_claim=0.20", "This does not prevent stopping."},
		},
		{
			name:         "missing requirements coverage",
			scores:       map[string]float64{"claims_done": 0.95, "evidence_supports_claim": 0.9, "requirements_covered": 0.2},
			wantAction:   event.ActionContext,
			wantContains: []string{"risk=0.80", "requirements_covered=0.20", "This does not prevent stopping."},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runJevVerifyCase(t, tc)
		})
	}
}

func runJevVerifyCase(t *testing.T, tc jevVerifyCase) {
	t.Helper()
	var gotReq jev.Request
	h := newJevHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		writeJevNoulResponse(t, w, tc.scores)
	})
	dec, err := h.Handle(context.Background(), event.HookInput{
		Event:                event.SubagentStop,
		Prompt:               "Implement X and run tests.",
		LastAssistantMessage: "Done.\nUNFIXED: none",
	})
	if err != nil || dec.Action != tc.wantAction {
		t.Fatalf("Handle() = (%+v, %v), want action %s", dec, err, tc.wantAction)
	}
	if tc.wantAction == event.ActionAllow && dec.AdditionalContext != "" {
		t.Fatalf("expected empty advisory, got %q", dec.AdditionalContext)
	}
	for _, sub := range tc.wantContains {
		if !strings.Contains(dec.AdditionalContext, sub) {
			t.Fatalf("advisory %q missing %q", dec.AdditionalContext, sub)
		}
	}
	if len(gotReq.Questions) != 3 {
		t.Fatalf("sent %d questions, want 3", len(gotReq.Questions))
	}
}

func TestSpawnHandbackVerifyFailOpen(t *testing.T) {
	t.Run("http 500 fails open", func(t *testing.T) {
		h := newJevHandler(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})
		dec, err := h.Handle(context.Background(), event.HookInput{
			Event:                event.SubagentStop,
			Prompt:               "Do work",
			LastAssistantMessage: "Done.\nUNFIXED: none",
		})
		if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
			t.Fatalf("http 500 = (%+v, %v), want empty allow", dec, err)
		}
	})

	t.Run("timeout fails open", func(t *testing.T) {
		h := newJevHandler(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusOK)
		})
		dec, err := h.Handle(context.Background(), event.HookInput{
			Event:                event.SubagentStop,
			Prompt:               "Do work",
			LastAssistantMessage: "Done.\nUNFIXED: none",
		})
		if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
			t.Fatalf("timeout = (%+v, %v), want empty allow", dec, err)
		}
	})
}

func TestSpawnHandbackVerifyTruncatesAndJoins(t *testing.T) {
	var gotState map[string]map[string]any
	h := newJevHandler(t, func(w http.ResponseWriter, r *http.Request) {
		var raw struct {
			State map[string]map[string]any `json:"state"`
		}
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		gotState = raw.State
		writeJevNoulResponse(t, w, map[string]float64{
			"claims_done":             0.95,
			"evidence_supports_claim": 0.2,
			"requirements_covered":    0.8,
		})
	})
	dec, err := h.Handle(context.Background(), event.HookInput{
		Event:                event.SubagentStop,
		Prompt:               strings.Repeat("é", 1600),
		LastAssistantMessage: strings.Repeat("語", 2600),
	})
	if err != nil || dec.Action != event.ActionContext {
		t.Fatalf("Handle() = (%+v, %v), want ActionContext", dec, err)
	}
	lines := strings.Split(dec.AdditionalContext, "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "UNFIXED:") || !strings.Contains(lines[1], "risk=0.80") {
		t.Fatalf("unexpected combined advisory: %q", dec.AdditionalContext)
	}
	gotPrompt, _ := gotState["brief"]["requirements"].(string)
	gotSummary, _ := gotState["handback"]["summary"].(string)
	if !utf8.ValidString(gotPrompt) || utf8.RuneCountInString(gotPrompt) != 1500 {
		t.Fatalf("prompt runes = %d (valid=%v), want 1500", utf8.RuneCountInString(gotPrompt), utf8.ValidString(gotPrompt))
	}
	if !utf8.ValidString(gotSummary) || utf8.RuneCountInString(gotSummary) != 2500 {
		t.Fatalf("summary runes = %d (valid=%v), want 2500", utf8.RuneCountInString(gotSummary), utf8.ValidString(gotSummary))
	}
}

func TestSpawnHandbackVerifySkipsStopEvent(t *testing.T) {
	called := false
	h := newJevHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		called = true
		writeJevNoulResponse(t, w, map[string]float64{
			"claims_done":             0.95,
			"evidence_supports_claim": 0.1,
			"requirements_covered":    0.1,
		})
	})
	dec, err := h.Handle(context.Background(), event.HookInput{
		Event:                event.Stop,
		Prompt:               "Do work",
		LastAssistantMessage: "Done.\nUNFIXED: none",
	})
	if err != nil || dec.Action != event.ActionAllow || called {
		t.Fatalf("Stop = (%+v, %v, called=%v), want silent allow without calling Jev", dec, err, called)
	}
}

func TestSpawnOptInFromStateDirPausesDuringTraining(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		writeJevNoulResponse(t, w, map[string]float64{
			"claims_done":             0.95,
			"evidence_supports_claim": 0.1,
			"requirements_covered":    0.1,
		})
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	if _, err := proc.WriteJevOptIn(stateDir, true, srv.URL+"/v1/systemone", nil); err != nil {
		t.Fatalf("WriteJevOptIn: %v", err)
	}
	holdPath := proc.TrainingHoldPath(stateDir)
	if _, err := proc.AcquireTrainingHold(holdPath, os.Getpid(), "v11"); err != nil {
		t.Fatalf("AcquireTrainingHold: %v", err)
	}
	h := spawn.New(spawn.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), StateDir: stateDir})
	in := event.HookInput{
		Event:                event.SubagentStop,
		Prompt:               "Implement feature X.",
		LastAssistantMessage: "Done.\nUNFIXED: none",
	}
	if _, err := h.Handle(context.Background(), in); err != nil {
		t.Fatalf("Handle(held): %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("hits during training hold = %d, want 0", hits.Load())
	}
	if _, err := proc.ReleaseTrainingHold(holdPath, os.Getpid()); err != nil {
		t.Fatalf("ReleaseTrainingHold: %v", err)
	}
	dec, err := h.Handle(context.Background(), in)
	if err != nil || hits.Load() == 0 || dec.Action != event.ActionContext {
		t.Fatalf("Handle(live) = (%+v, %v, hits=%d), want Jev advisory", dec, err, hits.Load())
	}
}
