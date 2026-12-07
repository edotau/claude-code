package ids_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
)

func TestPlanRunOrderStepChain(t *testing.T) {
	plan := ids.PlanID("2026-12-04-core-tests")
	if !plan.IsValid() || plan.Date() != "2026-12-04" || plan.Slug() != "core-tests" {
		t.Fatalf("PlanID = (%q, %q, valid=%v)", plan.Date(), plan.Slug(), plan.IsValid())
	}
	if bad := ids.PlanID("2026-12-04--bad"); bad.IsValid() || bad.Date() != "" || bad.Slug() != "" {
		t.Fatalf("invalid PlanID accepted: %q", bad)
	}

	gate := plan.Gate("D12")
	if !gate.IsValid() || gate.Plan() != plan || gate.Key() != "D12" || ids.GateKey("D").IsValid() {
		t.Fatalf("GateID = %q (valid=%v)", gate, gate.IsValid())
	}
	if lane := plan.Lane("1.2a"); !lane.IsValid() || lane != "core-tests-1.2a" {
		t.Fatalf("PlanID.Lane = %q (valid=%v)", lane, lane.IsValid())
	}

	for _, okKey := range []ids.OrderKey{"1.2", "1.2a", "R3", "cleanup-1"} {
		if !okKey.IsValid() {
			t.Errorf("OrderKey(%q) should be valid", okKey)
		}
	}
	for _, badKey := range []ids.OrderKey{"", "1.", "1.2ab", "R", "Upper"} {
		if badKey.IsValid() {
			t.Errorf("OrderKey(%q) should be invalid", badKey)
		}
	}

	run := ids.RunID("run-20261204T120000.123-a1b2c3")
	if !run.IsValid() || run.Stamp() != "20261204T120000.123" || ids.RunID("run-20261204T120000.123-A1B2C3").IsValid() {
		t.Fatalf("RunID validation failed for %q", run)
	}
	step := run.Order("1.2a").Stage("review").Step(2, ids.StepMain)
	if !step.IsValid() || step.Round() != 2 || step.Key() != ids.StepMain || step.Stage().Order().Run() != run {
		t.Fatalf("StepID chain broken: %q", step)
	}
	if run.Order("1.2a").Stage("review").Step(0, ids.StepMain).IsValid() {
		t.Fatal("round 0 StepID must be invalid")
	}
}
