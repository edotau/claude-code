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

func TestLinesRendersAgentTypeOrFallsBackToRouteAgent(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 10, 0, time.UTC)
	runID := ids.RunID("20261208T120000.000-plan")
	explore := &subagents.Dispatch{
		ID:        "20261208T120000.000-claude",
		Status:    status.DispatchOK,
		Time:      now.Add(-2 * time.Second),
		Trace:     subagents.Trace{Run: runID},
		AgentType: "Explore",
		Route:     route.Resolved{Agent: route.AgentClaude, Model: "haiku", Provider: route.ProviderAnthropic, Profile: "p1"},
	}
	fallback := &subagents.Dispatch{
		ID:     "20261208T120001.000-claude",
		Status: status.DispatchOK,
		Time:   now.Add(-1 * time.Second),
		Trace:  subagents.Trace{Run: runID},
		Route:  route.Resolved{Agent: route.AgentClaude, Model: "sonnet", Provider: route.ProviderAnthropic, Profile: "p1"},
	}
	tr := Build(ReadResult{Records: []Record{
		{File: "explore.json", Dispatch: explore},
		{File: "fallback.json", Dispatch: fallback},
	}})
	lines := Lines(tr, View{Now: now})
	byID := map[ids.DispatchID]string{}
	for _, line := range lines {
		if line.ID != "" {
			byID[line.ID] = line.Text
		}
	}
	gotExplore, ok := byID[explore.ID]
	if !ok {
		t.Fatalf("missing line for %s in %+v", explore.ID, lines)
	}
	if !strings.Contains(gotExplore, "Explore") || strings.Contains(gotExplore, "claude") {
		t.Fatalf("expected lead agent Explore without claude fallback, got %q", gotExplore)
	}
	gotFallback, ok := byID[fallback.ID]
	if !ok {
		t.Fatalf("missing line for %s in %+v", fallback.ID, lines)
	}
	if !strings.Contains(gotFallback, "claude") {
		t.Fatalf("expected lead agent fallback claude, got %q", gotFallback)
	}
}
