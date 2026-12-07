package status_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
)

func TestWorkStatusTransitions(t *testing.T) {
	if !status.WorkReady.IsValid() || status.WorkReady.Terminal() || status.WorkReady.Logged() {
		t.Fatal("WorkReady must be valid, non-terminal, and never logged")
	}
	if !status.WorkRunning.Logged() || !status.WorkPassed.Terminal() {
		t.Fatal("WorkRunning/WorkPassed predicates mismatch")
	}

	allowed := [][2]status.WorkStatus{
		{status.WorkPending, status.WorkReady},
		{status.WorkPending, status.WorkBlocked},
		{status.WorkPending, status.WorkCanceled},
		{status.WorkBlocked, status.WorkPending},
		{status.WorkReady, status.WorkRunning},
		{status.WorkRunning, status.WorkPassed},
		{status.WorkRunning, status.WorkFailed},
		{status.WorkRunning, status.WorkCanceled},
		{status.WorkFailed, status.WorkRunning},
		{status.WorkPassed, status.WorkPending},
	}
	for _, edge := range allowed {
		if !edge[0].CanMoveTo(edge[1]) {
			t.Errorf("WorkStatus %q -> %q should be allowed", edge[0], edge[1])
		}
	}

	denied := [][2]status.WorkStatus{
		{status.WorkPending, status.WorkRunning},
		{status.WorkPassed, status.WorkCanceled},
		{status.WorkCanceled, status.WorkRunning},
		{status.WorkStatus("bogus"), status.WorkCanceled},
	}
	for _, edge := range denied {
		if edge[0].CanMoveTo(edge[1]) {
			t.Errorf("WorkStatus %q -> %q should be denied", edge[0], edge[1])
		}
	}
}
