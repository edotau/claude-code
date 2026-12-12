package workflow_test

import (
	"context"
	"errors"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/workflow"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestGoroutinesOrchestratorChainingSkipOwnsAndEarlyExit(t *testing.T) {
	var seen []string
	orch := workflow.NewGoroutinesOrchestrator("gor-test", workflow.GoroutinesConfig[string]{
		Concurrency: 2,
		AfterTask: func(_ context.Context, res workflow.GoroutineTaskResult[string]) {
			if res.Status == status.WorkPassed {
				seen = append(seen, res.Key)
			}
		},
	},
		workflow.TaskFunc("a", func(_ context.Context, s string) (string, error) { return s + "->a", nil }),
		workflow.GoroutineTask[string]{
			Key:      "skip-me",
			After:    []string{"a"},
			When:     func(string) bool { return false },
			Workflow: workflow.FuncWorkflow("skip-me", func(_ context.Context, s string) (string, error) { return s + "->bad", nil }),
		},
		workflow.TaskFunc("b", func(_ context.Context, s string) (string, error) { return s + "->b", workflow.ErrEarlyExit }, "skip-me"),
		workflow.TaskFunc("c", func(_ context.Context, s string) (string, error) { return s + "->c", nil }, "b"),
	)
	got, err := orch.Dispatch(t.Context(), "start")
	if err != nil || got != "start->a->b" {
		t.Fatalf("GoroutinesOrchestrator.Dispatch = (%q, %v), want start->a->b", got, err)
	}
	if !slices.Equal(seen, []string{"a", "b"}) {
		t.Fatalf("AfterTask passed keys = %v, want [a b]", seen)
	}
}

func TestParallelOrchestratorSingleAndGoroutinesLanes(t *testing.T) {
	par := workflow.NewParallelOrchestrator("par-lanes", workflow.ParallelConfig[string]{
		Policy:      workflow.ParallelBestEffort,
		Concurrency: 3,
		Merge: func(base string, res []workflow.ParallelBranchResult[string]) (string, error) {
			var parts []string
			for _, r := range res {
				if r.Err == nil {
					parts = append(parts, r.Name+":"+r.State)
				}
			}
			return base + "|" + strings.Join(parts, ","), nil
		},
	},
		workflow.BranchFunc("single", func(_ context.Context, s string) (string, error) { return s + "+1", nil }),
		workflow.BranchGoroutines("lane-gor", workflow.GoroutinesConfig[string]{Concurrency: 2},
			workflow.TaskFunc("s1", func(_ context.Context, s string) (string, error) { return s + "+a", nil }),
			workflow.TaskFunc("s2", func(_ context.Context, s string) (string, error) { return s + "+b", nil }, "s1"),
		),
		workflow.BranchFunc("fail-branch", func(_ context.Context, _ string) (string, error) { return "", errors.New("boom") }),
	)
	got, err := par.Dispatch(t.Context(), "in")
	if err != nil || got != "in|single:in+1,lane-gor:in+a+b" {
		t.Fatalf("Parallel.Dispatch = (%q, %v)", got, err)
	}
	failFast := workflow.NewParallelOrchestrator("par-ff", workflow.ParallelConfig[string]{Policy: workflow.ParallelFailFast},
		workflow.BranchFunc("bad", func(_ context.Context, _ string) (string, error) { return "", errors.New("stop") }),
		workflow.BranchFunc("slow", func(ctx context.Context, s string) (string, error) {
			<-ctx.Done()
			return s, ctx.Err()
		}),
	)
	if _, err := failFast.Dispatch(t.Context(), "in"); err == nil {
		t.Fatal("ParallelFailFast returned nil error, want failure")
	}
}

func TestSubWorkflowNestingDepthStatsAndEvents(t *testing.T) {
	var events []workflow.StreamEvent
	var mu sync.Mutex
	leaf := workflow.NewGoroutinesSubWorkflow("leaf", workflow.GoroutinesConfig[int]{},
		workflow.TaskFunc("work", func(_ context.Context, n int) (int, error) { return n + 1, nil }),
	)
	parent := workflow.NewSubWorkflow("parent", leaf, workflow.WithSubWorkflowOnEvent[int](func(ev workflow.StreamEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}))
	out, err := parent.Dispatch(t.Context(), 10)
	if err != nil || out != 11 {
		t.Fatalf("SubWorkflow.Dispatch = (%d, %v), want 11", out, err)
	}
	if st := leaf.Stats(); st.ExecutionCount != 1 || st.Path != "parent/leaf" || st.Depth != 2 {
		t.Fatalf("leaf.Stats() = %+v", st)
	}
	if len(events) == 0 || !slices.Equal(events[0].Path, []string{"parent", "leaf"}) || events[0].Depth != 2 {
		t.Fatalf("enriched events = %+v", events)
	}
	capped := workflow.NewSubWorkflow("too-deep", leaf, workflow.WithSubWorkflowMaxDepth[int](1))
	if _, err := capped.Dispatch(workflow.WithNesting(t.Context(), []string{"root"}, 1), 0); err == nil {
		t.Fatal("expected max depth error")
	} else if _, ok := errors.AsType[*workflow.SubWorkflowError](err); !ok {
		t.Fatalf("err = %T, want *SubWorkflowError", err)
	}
}
