package review

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

type stubOverlapQuerier struct {
	calls    atomic.Int32
	overlaps []graph.Overlap
	err      error
}

func (s *stubOverlapQuerier) Query(_ context.Context, _ graph.Query) (graph.Result, error) {
	s.calls.Add(1)
	if s.err != nil {
		return graph.Result{}, s.err
	}
	return graph.Result{Overlaps: s.overlaps}, nil
}

func TestSplitFindingsWithOverlapDefaultOffSkipsGraph(t *testing.T) {
	q := &stubOverlapQuerier{}
	findings := []subagents.Finding{
		{ID: "f-med", Severity: status.SeverityMedium, Resolution: status.ResolutionOpen, File: "pkg/a.go", Line: 10, Claim: "cleanup"},
	}
	split := SplitFindingsWithOverlap(t.Context(), OverlapInput{
		Enabled:   false,
		Repo:      "/repo",
		Findings:  findings,
		Bar:       status.SeverityMedium,
		NextFiles: []string{"pkg/a.go"},
		Querier:   q,
	})
	if q.calls.Load() != 0 || len(split.Blocking) != 0 || len(split.Promoted) != 0 || len(split.Async) != 1 {
		t.Fatalf("Enabled=false split = (%+v, calls=%d), want 0 calls, 0 blocking, 1 async", split, q.calls.Load())
	}
}

func TestSplitFindingsWithOverlapDirectAndGraphPromotion(t *testing.T) {
	q := &stubOverlapQuerier{
		overlaps: []graph.Overlap{
			{FromTask: "next", ToTask: "file:pkg/dep.go", Reason: graph.EdgeImports, Tier: graph.TierExact},
		},
	}
	findings := []subagents.Finding{
		{ID: "f-high", Severity: status.SeverityHigh, Resolution: status.ResolutionOpen, File: "pkg/z.go", Line: 1, Claim: "nil bug"},
		{ID: "f-direct", Severity: status.SeverityMedium, Resolution: status.ResolutionOpen, File: "pkg/next.go", Line: 5, Claim: "style"},
		{ID: "f-graph", Severity: status.SeverityMedium, Resolution: status.ResolutionOpen, File: "pkg/dep.go", Line: 9, Claim: "helper"},
		{ID: "f-disjoint", Severity: status.SeverityMedium, Resolution: status.ResolutionOpen, File: "pkg/other.go", Line: 12, Claim: "naming"},
	}
	split := SplitFindingsWithOverlap(t.Context(), OverlapInput{
		Enabled:   true,
		Repo:      "/repo",
		Findings:  findings,
		Bar:       status.SeverityMedium,
		NextFiles: []string{"pkg/next.go"},
		Querier:   q,
	})
	if q.calls.Load() != 1 || len(split.Blocking) != 3 || len(split.Promoted) != 2 || len(split.Async) != 1 {
		t.Fatalf("Enabled=true split = (blocking=%d promoted=%d async=%d calls=%d), want 3/2/1/1",
			len(split.Blocking), len(split.Promoted), len(split.Async), q.calls.Load())
	}
	if split.Async[0].ID != "f-disjoint" || len(split.OverlappingFiles) != 2 || len(split.Overlaps) != 1 {
		t.Fatalf("unexpected split details: async=%+v files=%v overlaps=%+v", split.Async, split.OverlappingFiles, split.Overlaps)
	}

	// Querier errors fail open while still preserving direct file intersection.
	errQ := &stubOverlapQuerier{err: errors.New("graph unavailable")}
	failOpen := SplitFindingsWithOverlap(t.Context(), OverlapInput{
		Enabled:   true,
		Repo:      "/repo",
		Findings:  findings,
		Bar:       status.SeverityMedium,
		NextFiles: []string{"pkg/next.go"},
		Querier:   errQ,
	})
	if len(failOpen.Promoted) != 1 || failOpen.Promoted[0].ID != "f-direct" || len(failOpen.Async) != 2 {
		t.Fatalf("fail-open split = (promoted=%+v, async=%+v), want only direct match promoted", failOpen.Promoted, failOpen.Async)
	}
}
