package subagents_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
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
