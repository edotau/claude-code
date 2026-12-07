package graph_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
)

func TestQueryNormalized(t *testing.T) {
	impact := (graph.Query{Op: graph.OpImpact}).Normalized()
	if impact.Depth != 2 || impact.MinTier != graph.TierInferred || impact.Sync != graph.SyncAuto {
		t.Fatalf("impact defaults = %+v", impact)
	}
	if impact.MaxParts != 5 || impact.MaxPackages != 15 || impact.TargetLines != 1500 || impact.Limit != 200 {
		t.Fatalf("impact numeric defaults = %+v", impact)
	}

	callers := (graph.Query{Op: graph.OpCallers}).Normalized()
	if callers.Depth != 1 {
		t.Fatalf("callers default depth = %d, want 1", callers.Depth)
	}
	overlaps := (graph.Query{Op: graph.OpOverlaps}).Normalized()
	if overlaps.Depth != 0 {
		t.Fatalf("overlaps default depth = %d, want 0", overlaps.Depth)
	}

	orig := graph.Query{Op: graph.OpImpact, Depth: graph.Unbounded, Limit: graph.Unbounded, MinTier: graph.TierExact}
	norm := orig.Normalized()
	if norm.Depth != graph.Unbounded || norm.Limit != graph.Unbounded || norm.MinTier != graph.TierExact {
		t.Fatalf("Normalized overwrote explicit values: %+v", norm)
	}
	if orig.Sync != "" {
		t.Fatal("Normalized mutated receiver")
	}
}
