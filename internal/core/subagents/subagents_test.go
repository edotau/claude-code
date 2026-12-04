package subagents_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestTraceChildAndHandbackFooter(t *testing.T) {
	parent := subagents.Trace{
		Run:        ids.RunID("run-20261204T120000.000-a1b2c3"),
		Dispatch:   ids.DispatchID("20261204T120000.000-claude"),
		Lane:       ids.LaneName("core-tests"),
		TakeoverOf: ids.DispatchID("20261204T115900.000-codex"),
	}
	childID := ids.DispatchID("20261204T120100.000-gemini")
	child := parent.Child(childID)

	if child.Parent != parent.Dispatch || child.Dispatch != childID || child.TakeoverOf != "" {
		t.Fatalf("Trace.Child = %+v", child)
	}
	if child.Run != parent.Run || child.Lane != parent.Lane {
		t.Fatalf("Trace.Child lost run/lane: %+v", child)
	}
	if parent.Dispatch != "20261204T120000.000-claude" || parent.TakeoverOf == "" {
		t.Fatal("Trace.Child mutated parent receiver")
	}

	if got := (subagents.Handback{}).Footer(); got != "UNFIXED: none" {
		t.Fatalf("empty Handback.Footer() = %q", got)
	}
	hb := subagents.Handback{Unfixed: []string{"lint warning", "follow-up"}}
	if got := hb.Footer(); got != "UNFIXED: lint warning; follow-up" {
		t.Fatalf("Handback.Footer() = %q", got)
	}
}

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
	if !subagents.RoleReviewer.IsValid() || !subagents.RunPlan.IsValid() || !subagents.StageSkill.IsValid() ||
		!subagents.RestartRest.IsValid() || !subagents.EdgeStacked.IsValid() || !subagents.SourceComputed.IsValid() ||
		!subagents.ActorReaper.IsValid() || !subagents.ClaimLane.IsValid() || !subagents.MessageOverlap.IsValid() ||
		!subagents.FailureLaneGate.IsValid() || !subagents.LaneCollector.IsValid() || !subagents.EjectNewTests.IsValid() ||
		!subagents.ReviewFinal.IsValid() {
		t.Fatal("valid subagent enum rejected")
	}
	if subagents.BriefRole("x").IsValid() || subagents.ReviewPhase("x").IsValid() || subagents.EjectReason("x").IsValid() {
		t.Fatal("unknown subagent enum accepted")
	}
}

func TestJSONRedactsLaunchEnvAndStreamRaw(t *testing.T) {
	spec := subagents.LaunchSpec{
		Workdir: "/tmp/work",
		Prompt:  "check",
		Env:     []string{"API_KEY=super-secret-value"},
	}
	specRaw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("Marshal LaunchSpec failed: %v", err)
	}
	if strings.Contains(string(specRaw), "super-secret-value") {
		t.Fatalf("LaunchSpec JSON leaked Env: %s", specRaw)
	}

	msg := subagents.StreamMsg{Kind: subagents.StreamText, Text: "ok", Raw: []byte("raw-agent-secret")}
	msgRaw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("Marshal StreamMsg failed: %v", err)
	}
	if strings.Contains(string(msgRaw), "raw-agent-secret") {
		t.Fatalf("StreamMsg JSON leaked Raw: %s", msgRaw)
	}
}
