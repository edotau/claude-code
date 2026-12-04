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

func TestDispatchStatusTransitions(t *testing.T) {
	if status.DispatchRunning.Terminal() || !status.DispatchLost.Terminal() {
		t.Fatal("DispatchStatus.Terminal mismatch")
	}
	if !status.DispatchStatus("").CanMoveTo(status.DispatchRunning) || status.DispatchStatus("").CanMoveTo(status.DispatchOK) {
		t.Fatal("unwritten DispatchStatus may only move to running")
	}
	if !status.DispatchRunning.CanMoveTo(status.DispatchOK) || !status.DispatchRunning.CanMoveTo(status.DispatchLost) {
		t.Fatal("running dispatch should move to terminal statuses")
	}
	if !status.DispatchLost.CanMoveTo(status.DispatchOK) || !status.DispatchLost.CanMoveTo(status.DispatchFailed) {
		t.Fatal("lost dispatch should still accept ok or failed")
	}
	if status.DispatchLost.CanMoveTo(status.DispatchCanceled) || status.DispatchOK.CanMoveTo(status.DispatchFailed) {
		t.Fatal("invalid DispatchStatus transition accepted")
	}
}

func TestSeverityAndLifecyclePredicates(t *testing.T) {
	ordered := []status.Severity{status.SeverityLow, status.SeverityMedium, status.SeverityHigh, status.SeverityCritical}
	for i := 1; i < len(ordered); i++ {
		if ordered[i].Rank() <= ordered[i-1].Rank() || !ordered[i].AtLeast(ordered[i-1]) || ordered[i-1].AtLeast(ordered[i]) {
			t.Fatalf("Severity order broken between %q and %q", ordered[i-1], ordered[i])
		}
	}
	if status.Severity("UNKNOWN").IsValid() || status.Severity("UNKNOWN").AtLeast(status.SeverityLow) {
		t.Fatal("unknown Severity must not be valid or satisfy AtLeast")
	}

	if !status.HandbackDone.Done() || !status.HandbackWithConcerns.Done() || status.HandbackBlocked.Done() {
		t.Fatal("HandbackStatus.Done mismatch")
	}
	if !status.ContractClosed.Terminal() || status.ContractVerified.Terminal() {
		t.Fatal("ContractState.Terminal mismatch")
	}
	if !status.LandLanded.Terminal() || status.LandLanding.Terminal() || !status.JobPassed.Terminal() {
		t.Fatal("LandStatus/JobStatus.Terminal mismatch")
	}
}
