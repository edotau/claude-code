package workflow_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/flow/workflow"
)

func TestSequentialOrchestratorStateChainingSkipAndEarlyExit(t *testing.T) {
	var hooks []string
	seq := workflow.NewSequentialOrchestrator("seq-test",
		workflow.StepFunc("a", func(_ context.Context, s string) (string, error) { return s + "->a", nil }),
		workflow.SequentialStep[string]{
			Name: "skip-me",
			When: func(string) bool { return false },
			Run:  func(_ context.Context, s string) (string, error) { return s + "->bad", nil },
		},
		workflow.StepFunc("b", func(_ context.Context, s string) (string, error) { return s + "->b", workflow.ErrEarlyExit }),
		workflow.StepFunc("c", func(_ context.Context, s string) (string, error) { return s + "->c", nil }),
	).WithHooks(workflow.SequentialHooks[string]{
		AfterStep: func(_ context.Context, step string, _ int, _ string, _ time.Duration, _ error) {
			hooks = append(hooks, step)
		},
	})
	got, err := seq.Dispatch(t.Context(), "start")
	if err != nil || got != "start->a->b" {
		t.Fatalf("Sequential.Dispatch = (%q, %v), want start->a->b", got, err)
	}
	if !slices.Equal(hooks, []string{"a", "b"}) {
		t.Fatalf("AfterStep hooks = %v, want [a b]", hooks)
	}
}

func TestParallelOrchestratorSingleAndSequentialLanes(t *testing.T) {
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
		workflow.BranchSequential("lane-seq",
			workflow.StepFunc("s1", func(_ context.Context, s string) (string, error) { return s + "+a", nil }),
			workflow.StepFunc("s2", func(_ context.Context, s string) (string, error) { return s + "+b", nil }),
		),
		workflow.BranchFunc("fail-branch", func(_ context.Context, _ string) (string, error) { return "", errors.New("boom") }),
	)
	got, err := par.Dispatch(t.Context(), "in")
	if err != nil || got != "in|single:in+1,lane-seq:in+a+b" {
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
	leaf := workflow.NewSequentialSubWorkflow("leaf",
		workflow.StepFunc("work", func(_ context.Context, n int) (int, error) { return n + 1, nil }),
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

func TestGoroutinesOrchestratorBackfillsSlotsWithoutWaveBarrier(t *testing.T) {
	slowStarted, releaseSlow := make(chan struct{}), make(chan struct{})
	var cFinishedBeforeSlow, slowDone atomic.Bool
	seqLaneC := workflow.NewSequentialOrchestrator("lane-c",
		workflow.StepFunc("c1", func(_ context.Context, s string) (string, error) { return s + "c1", nil }),
		workflow.StepFunc("c2", func(_ context.Context, s string) (string, error) {
			cFinishedBeforeSlow.Store(!slowDone.Load())
			return s + "->c2", nil
		}),
	)
	sched := workflow.NewGoroutinesOrchestrator("mixed-slots", workflow.GoroutinesConfig[string]{
		MaxSlots: 2,
		Merge: func(_ context.Context, cur string, f workflow.GoroutineTaskOutcome[string]) (string, error) {
			return cur + "|" + f.Key, nil
		},
	},
		workflow.GoroutineTask[string]{
			Key:      "fast-a",
			Workflow: workflow.FuncWorkflow("fast-a", func(_ context.Context, s string) (string, error) { <-slowStarted; return s, nil }),
		},
		workflow.GoroutineTask[string]{
			Key: "slow-b",
			Workflow: workflow.FuncWorkflow("slow-b", func(_ context.Context, s string) (string, error) {
				close(slowStarted)
				<-releaseSlow
				slowDone.Store(true)
				return s, nil
			}),
		},
		workflow.GoroutineTask[string]{
			Key: "seq-c", After: []string{"fast-a"}, Workflow: seqLaneC,
			Route: func(_ context.Context, _ string, _ string) (workflow.RouteDecision[string], error) {
				close(releaseSlow)
				return workflow.RouteDecision[string]{}, nil
			},
		},
	)
	_, rep, err := sched.DispatchReport(t.Context(), "init")
	if err != nil || rep.Status != status.WorkPassed || rep.TasksPassed != 3 || rep.SlotPeak != 2 || !cFinishedBeforeSlow.Load() {
		t.Fatalf("DispatchReport = (%+v, %v), beforeSlow=%v", rep, err, cFinishedBeforeSlow.Load())
	}
}

func TestGoroutinesOrchestratorOwnsRouteSpawnAndCriticalPath(t *testing.T) {
	verifyOwnsAndDynamicRoute(t)
	verifyCriticalPathOrder(t)
}

func ownsGuardWorkflow(key string, active *atomic.Int32, overlap *atomic.Bool, record func(string)) workflow.Workflow[string] {
	return workflow.FuncWorkflow(key, func(_ context.Context, s string) (string, error) {
		if active.Add(1) > 1 {
			overlap.Store(true)
		}
		time.Sleep(5 * time.Millisecond)
		active.Add(-1)
		record(key)
		return s, nil
	})
}

func verifyOwnsAndDynamicRoute(t *testing.T) {
	t.Helper()
	var ownsActive atomic.Int32
	var ownsOverlap atomic.Bool
	var ran []string
	var mu sync.Mutex
	record := func(k string) { mu.Lock(); ran = append(ran, k); mu.Unlock() }
	sched := workflow.NewGoroutinesOrchestrator("route-owns", workflow.GoroutinesConfig[string]{
		MaxSlots: 3,
		Merge: func(_ context.Context, cur string, f workflow.GoroutineTaskOutcome[string]) (string, error) {
			return cur + "," + f.Key, nil
		},
	},
		workflow.GoroutineTask[string]{
			Key: "router", Inline: true, RouteTargets: []string{"branch-a", "branch-b"},
			Workflow: workflow.FuncWorkflow("router", func(_ context.Context, s string) (string, error) { record("router"); return s, nil }),
			Route: func(_ context.Context, _ string, _ string) (workflow.RouteDecision[string], error) {
				return workflow.RouteDecision[string]{
					Next:  []string{"branch-a"},
					Spawn: []workflow.GoroutineTask[string]{{Key: "spawned", Owns: []string{"internal/a/**"}, Workflow: ownsGuardWorkflow("spawned", &ownsActive, &ownsOverlap, record)}},
				}, nil
			},
		},
		workflow.GoroutineTask[string]{Key: "branch-a", After: []string{"router"}, Owns: []string{"internal/a/file.go"}, Workflow: ownsGuardWorkflow("branch-a", &ownsActive, &ownsOverlap, record)},
		workflow.GoroutineTask[string]{Key: "branch-b", After: []string{"router"}, Workflow: workflow.FuncWorkflow("branch-b", func(_ context.Context, s string) (string, error) { record("branch-b"); return s, nil })},
		workflow.GoroutineTask[string]{
			Key: "join", After: []string{"branch-a", "branch-b"}, Wait: workflow.WaitSpec[string]{Mode: workflow.WaitAll, AllowSkipped: true},
			Workflow: workflow.FuncWorkflow("join", func(_ context.Context, s string) (string, error) { record("join"); return s, nil }),
		},
	)
	_, rep, err := sched.DispatchReport(t.Context(), "go")
	if err != nil || rep.TasksPassed != 4 || rep.TasksSkipped != 1 || ownsOverlap.Load() ||
		slices.Contains(ran, "branch-b") || !slices.Contains(ran, "spawned") || !slices.Contains(ran, "join") {
		t.Fatalf("route/owns report = (%+v, %v), overlap=%v ran=%v", rep, err, ownsOverlap.Load(), ran)
	}
}

func verifyCriticalPathOrder(t *testing.T) {
	t.Helper()
	var order []string
	add := func(k string) workflow.Workflow[string] {
		return workflow.FuncWorkflow(k, func(_ context.Context, s string) (string, error) {
			order = append(order, k)
			return s, nil
		})
	}
	sched := workflow.NewGoroutinesOrchestrator("crit", workflow.GoroutinesConfig[string]{MaxSlots: 1},
		workflow.GoroutineTask[string]{Key: "leaf-early", Workflow: add("leaf-early")},
		workflow.GoroutineTask[string]{Key: "chain-root", Workflow: add("chain-root")},
		workflow.GoroutineTask[string]{Key: "chain-mid", After: []string{"chain-root"}, Workflow: add("chain-mid")},
		workflow.GoroutineTask[string]{Key: "chain-end", After: []string{"chain-mid"}, Workflow: add("chain-end")},
	)
	if _, err := sched.Dispatch(t.Context(), ""); err != nil {
		t.Fatalf("crit Dispatch error: %v", err)
	}
	if len(order) != 4 || order[0] != "chain-root" {
		t.Fatalf("critical path order = %v, want chain-root first", order)
	}
	router := workflow.NewRouteOrchestrator("pick", func(_ context.Context, s string) (string, error) { return s, nil },
		map[string]workflow.Workflow[string]{"fast": add("fast")}).WithFallback(add("fallback"))
	if _, err := router.Dispatch(t.Context(), "unknown"); err != nil {
		t.Fatalf("RouteOrchestrator fallback error: %v", err)
	}
}
