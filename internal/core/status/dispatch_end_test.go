package status_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
)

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
