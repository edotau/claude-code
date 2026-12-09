package review

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestLoopOrchestratorCancelAndErrorPersistence(t *testing.T) {
	dir := t.TempDir()
	open := []subagents.Finding{
		{ID: "f-med", Severity: status.SeverityMedium, File: "a.go", Line: 4, Claim: "long func"},
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	orchCancel := NewLoopOrchestrator("review-fixer", 3, dir, func(_ context.Context, st LoopState) (LoopState, error) {
		t.Fatal("handler must not execute when context is already canceled")
		return st, nil
	})
	stCancel, err := orchCancel.Dispatch(canceledCtx, LoopState{PatchID: "patch-cancel", Lane: "review-fixes", Open: open})
	if !errors.Is(err, context.Canceled) || stCancel.Status != "canceled" {
		t.Fatalf("canceled Dispatch = (%+v, %v), want canceled + context.Canceled", stCancel, err)
	}
	loadedCancel, ok, rErr := ReadLoopState(dir, "patch-cancel")
	if rErr != nil || !ok || loadedCancel.Status != "canceled" || loadedCancel.Error == "" {
		t.Fatalf("persisted cancel state = (%+v, ok=%v, err=%v)", loadedCancel, ok, rErr)
	}

	orchFail := NewLoopOrchestrator("review-fixer", 3, dir, func(_ context.Context, _ LoopState) (LoopState, error) {
		return LoopState{}, errors.New("fix worker failed")
	})
	stFail, err := orchFail.Dispatch(t.Context(), LoopState{PatchID: "patch-fail", Lane: "review-fixes", Open: open})
	if err == nil || stFail.Status != "failed" {
		t.Fatalf("failing Dispatch = (%+v, %v), want failed error", stFail, err)
	}
	loadedFail, ok, rErr := ReadLoopState(dir, "patch-fail")
	if rErr != nil || !ok || loadedFail.Status != "failed" || !strings.Contains(loadedFail.Error, "fix worker failed") {
		t.Fatalf("persisted failed state = (%+v, ok=%v, err=%v)", loadedFail, ok, rErr)
	}
}
