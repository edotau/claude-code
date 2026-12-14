package status_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
)

func BenchmarkSeverityAtLeast(b *testing.B) {
	levels := []status.Severity{
		status.SeverityLow, status.SeverityMedium, status.SeverityHigh, status.SeverityCritical, "UNKNOWN",
	}
	b.ReportAllocs()
	for b.Loop() {
		for i, level := range levels {
			if level.AtLeast(status.SeverityMedium) != (i >= 1 && i <= 3) {
				b.Fatal("unexpected severity comparison")
			}
		}
	}
}

func BenchmarkWorkStatusCanMoveTo(b *testing.B) {
	states := []status.WorkStatus{
		status.WorkPending, status.WorkReady, status.WorkBlocked, status.WorkRunning,
		status.WorkPassed, status.WorkFailed, status.WorkStopped, status.WorkSkipped, status.WorkCanceled, "unknown",
	}
	b.ReportAllocs()
	for b.Loop() {
		for i, state := range states {
			if state.CanMoveTo(status.WorkCanceled) != (i < 4) {
				b.Fatal("unexpected cancellation transition")
			}
		}
	}
}

func BenchmarkDispatchStatusTerminal(b *testing.B) {
	states := []status.DispatchStatus{
		status.DispatchRunning, status.DispatchOK, status.DispatchFailed, status.DispatchCanceled, status.DispatchLost,
	}
	b.ReportAllocs()
	for b.Loop() {
		for i, state := range states {
			if state.Terminal() != (i > 0) {
				b.Fatal("unexpected terminal status")
			}
		}
	}
}
