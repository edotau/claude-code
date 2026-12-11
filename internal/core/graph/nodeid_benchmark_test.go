package graph_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
)

var benchNodeIDs = []graph.NodeID{
	"mod:github.com/edotau/claude-code",
	"pkg:internal/core/route",
	"ext:encoding/json",
	"file:internal/core/route/resolved.go",
	"sym:internal/core/route.Resolved.Complete",
}

func BenchmarkNodeIDIsValidAndParts(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		for _, id := range benchNodeIDs {
			if !id.IsValid() || id.Kind() == "" || id.Value() == "" {
				b.Fatalf("invalid node id %q", id)
			}
		}
	}
}
