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

func TestDispatchAndFindingIDs(t *testing.T) {
	d := ids.DispatchID("20261204T120000.000-claude")
	if !d.IsValid() || d.Stamp() != "20261204T120000.000" || d.Agent() != "claude" {
		t.Fatalf("DispatchID = (%q, %q, valid=%v)", d.Stamp(), d.Agent(), d.IsValid())
	}
	if bad := ids.DispatchID("bad-id"); bad.IsValid() || bad.Stamp() != "" || bad.Agent() != "" {
		t.Fatalf("invalid DispatchID leaked parts: %q", bad)
	}
	hop := d.Hop(1)
	if !hop.IsValid() || hop.Dispatch() != d || hop.N() != 1 || d.Hop(0).IsValid() {
		t.Fatalf("HopRef = %q (valid=%v)", hop, hop.IsValid())
	}
	if c := d.Contract(); !c.IsValid() || c.Dispatch() != d {
		t.Fatalf("ContractID = %q", c)
	}

	stage := ids.RunID("run-20261204T120000.000-0123ab").Order("R1").Stage("review")
	finding := ids.FindingID(string(stage) + "#codex-1-3")
	if !finding.IsValid() || finding.Stage() != stage || finding.Key().Step() != "codex" ||
		finding.Key().Round() != 1 || finding.Key().N() != 3 {
		t.Fatalf("FindingID parse failed: %q", finding)
	}
	if ids.FindingKey("codex-01-1").IsValid() {
		t.Fatal("leading-zero counter in FindingKey must be invalid")
	}
}

func TestCoordinationAndQueueRefs(t *testing.T) {
	msg := ids.ChatName("room-1").Message(5)
	if !msg.IsValid() || msg.Chat() != "room-1" || msg.Seq() != 5 || ids.ChatName("-bad").IsValid() {
		t.Fatalf("MessageID = %q", msg)
	}
	ask := ids.AskID("sess-1#ab12")
	if !ask.IsValid() || ask.Session() != "sess-1" || ids.AskID("sess-1#AB12").IsValid() {
		t.Fatalf("AskID = %q", ask)
	}

	q := ids.QueueRef("refs/land-queue/release/v1/00000000001234567890-lane_1")
	if !q.IsValid() || q.Target() != "release/v1" || q.Nanos() != "00000000001234567890" || q.Lane() != "lane_1" {
		t.Fatalf("QueueRef = (target=%q nanos=%q lane=%q valid=%v)", q.Target(), q.Nanos(), q.Lane(), q.IsValid())
	}
	if bad := ids.QueueRef("refs/land-queue/main/123-lane"); bad.IsValid() || bad.Target() != "" || bad.Lane() != "" {
		t.Fatalf("invalid QueueRef accepted: %q", bad)
	}
}
