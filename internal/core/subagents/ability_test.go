package subagents_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestViaAndSubagentEnums(t *testing.T) {
	for _, v := range []subagents.Via{subagents.ViaHarness, subagents.ViaNative, subagents.ViaPi, subagents.Via(route.AgentClaude)} {
		if !v.IsValid() {
			t.Errorf("Via(%q) should be valid", v)
		}
	}
	if subagents.Via("").IsValid() || subagents.Via("bogus").IsValid() {
		t.Fatal("empty or unknown Via should be invalid")
	}
	if !subagents.AbilityFanOut.IsValid() || subagents.Ability("bad").IsValid() {
		t.Fatal("Ability.IsValid mismatch")
	}
	if !subagents.RoleReviewer.IsValid() || !subagents.RunPlan.IsValid() ||
		!subagents.EdgeStacked.IsValid() || !subagents.SourceComputed.IsValid() ||
		!subagents.ActorReaper.IsValid() || !subagents.ClaimLane.IsValid() || !subagents.MessageOverlap.IsValid() ||
		!subagents.FailureLaneGate.IsValid() || !subagents.LaneCollector.IsValid() || !subagents.EjectNewTests.IsValid() ||
		!subagents.ReviewFinal.IsValid() {
		t.Fatal("valid subagent enum rejected")
	}
	if subagents.BriefRole("x").IsValid() || subagents.ReviewPhase("x").IsValid() || subagents.EjectReason("x").IsValid() {
		t.Fatal("unknown subagent enum accepted")
	}
}
