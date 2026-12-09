package workflow_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/flow/workflow"
)

type sampleLoopState struct {
	Iteration int    `json:"iteration"`
	Remaining int    `json:"remaining"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
}

func TestLoopOrchestratorChainingPersistenceAndBounds(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "loop.json")
	hooks := workflow.LoopHooks[sampleLoopState]{
		IsDone:     func(s sampleLoopState) bool { return s.Remaining <= 0 },
		OnRunning:  func(s sampleLoopState, iter int) sampleLoopState { s.Iteration, s.Status = iter, "running"; return s },
		OnComplete: func(s sampleLoopState) sampleLoopState { s.Status = "completed"; return s },
		OnCancel: func(s sampleLoopState, err error) sampleLoopState {
			s.Status, s.Error = "canceled", err.Error()
			return s
		},
		OnFailed: func(s sampleLoopState, _ int, err error) sampleLoopState {
			s.Status, s.Error = "failed", err.Error()
			return s
		},
		OnMaxIterations: func(s sampleLoopState) sampleLoopState { s.Status = "max_iterations"; return s },
		Persist:         func(s sampleLoopState) error { return workflow.WriteStateJSON(statePath, s) },
	}

	orch := workflow.NewLoopOrchestrator("counter", 3, func(_ context.Context, s sampleLoopState) (sampleLoopState, error) {
		s.Remaining--
		return s, nil
	}, hooks)
	res := <-orch.StartAsync(t.Context(), sampleLoopState{Remaining: 2})
	if res.Err != nil || res.State.Status != "completed" || res.State.Iteration != 2 || res.State.Remaining != 0 {
		t.Fatalf("StartAsync = (%+v, %v), want completed at iter 2", res.State, res.Err)
	}
	loaded, ok, err := workflow.ReadStateJSON[sampleLoopState](statePath)
	if err != nil || !ok || loaded.Status != "completed" || loaded.Iteration != 2 {
		t.Fatalf("ReadStateJSON = (%+v, ok=%v, err=%v)", loaded, ok, err)
	}

	capped := workflow.NewLoopOrchestrator("cap", 2, func(_ context.Context, s sampleLoopState) (sampleLoopState, error) {
		return s, nil
	}, hooks)
	out, err := capped.Dispatch(t.Context(), sampleLoopState{Remaining: 5})
	if err != nil || out.Status != "max_iterations" || out.Iteration != 2 {
		t.Fatalf("capped Dispatch = (%+v, %v), want max_iterations at iter 2", out, err)
	}

	failing := workflow.NewLoopOrchestrator("fail", 3, func(_ context.Context, s sampleLoopState) (sampleLoopState, error) {
		return s, errors.New("boom")
	}, hooks)
	if st, err := failing.Dispatch(t.Context(), sampleLoopState{Remaining: 1}); err == nil || st.Status != "failed" {
		t.Fatalf("failing Dispatch = (%+v, %v), want failed error", st, err)
	}
	if loaded, ok, err := workflow.ReadStateJSON[sampleLoopState](statePath); err != nil || !ok || loaded.Status != "failed" {
		t.Fatalf("persisted failed state = (%+v, ok=%v, err=%v)", loaded, ok, err)
	}
}
