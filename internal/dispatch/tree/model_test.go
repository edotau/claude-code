package tree

import (
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestBuildHierarchyCyclesAndFormat(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 10, 0, time.UTC)
	runA := ids.RunID("20261204T120000.000-plan")
	root := &subagents.Dispatch{
		ID: "20261204T120000.000-claude", Status: status.DispatchRunning, Time: now.Add(-2 * time.Second),
		Trace: subagents.Trace{Run: runA},
		Route: route.Resolved{Agent: route.AgentClaude, Model: "bad\nmodel", Provider: route.ProviderAnthropic, Profile: "p1"},
	}
	child := &subagents.Dispatch{
		ID: "20261204T120001.000-codex", Status: status.DispatchOK, Time: now, DurationMS: 500,
		Trace: subagents.Trace{Run: runA, Parent: root.ID},
	}
	cyc1 := &subagents.Dispatch{ID: "20261204T120002.000-a", Status: status.DispatchOK, Trace: subagents.Trace{Parent: "20261204T120003.000-b"}}
	cyc2 := &subagents.Dispatch{ID: "20261204T120003.000-b", Status: status.DispatchOK, Trace: subagents.Trace{Parent: cyc1.ID}}
	tr := Build(ReadResult{Records: []Record{
		{File: "root.json", Dispatch: root}, {File: "child.json", Dispatch: child},
		{File: "c1.json", Dispatch: cyc1}, {File: "c2.json", Dispatch: cyc2},
	}})
	if len(tr.Groups) != 2 || len(tr.Issues) == 0 {
		t.Fatalf("Build = (%d groups, %d issues), want 2 groups and cycle issue", len(tr.Groups), len(tr.Issues))
	}
	if len(tr.Groups[0].Roots) == 0 {
		t.Fatalf("expected root in first group: %+v", tr.Groups)
	}
	text := Render(tr, View{Now: now})
	if !strings.Contains(text, "bad_model") || !strings.Contains(text, "2s") {
		t.Fatalf("Render did not sanitize model or compute running duration:\n%s", text)
	}
}
