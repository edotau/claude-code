package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
)

func TestProgressCountsStreamPastChunkAndLongLines(t *testing.T) {
	old := progressChunk
	progressChunk = 16
	defer func() { progressChunk = old }()
	ev := strings.Repeat(`{"type":"tool_use"}`+"\n", 50) // marks straddle every 16-byte chunk
	if n, err := countToolEvents(strings.NewReader(ev)); err != nil || n != 50 {
		t.Fatalf("tool events = %d, %v; want 50", n, err)
	}
	log := "▸ step: a done\n▸ step: " + strings.Repeat("x", 100) + " done\n" + strings.Repeat("y", 100) + " done\n▸ step: b\n"
	if n, err := countDoneSteps(strings.NewReader(log)); err != nil || n != 2 {
		t.Fatalf("done steps = %d, %v; want 2", n, err)
	}
}

// A no-stream agent with live usage is alive: its tokens show instead of "no live signal".
func TestProgressOfActivitySeen(t *testing.T) {
	r := Record{ID: "x", Agent: "copilot", Time: time.Now().Add(-time.Hour), Status: "running",
		Activity: &Activity{Usage: wire.Usage{InputTokens: 1500, OutputTokens: 20}}}
	if got := ProgressOf(r, time.Now()).Line(80); !strings.Contains(got, "↑1.5k ↓20") || strings.Contains(got, "no live") {
		t.Errorf("line = %q", got)
	}
}
