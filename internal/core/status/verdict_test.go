package status_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
)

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
