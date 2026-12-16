package workflow_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/workflow"
)

func BenchmarkDAG(b *testing.B) {
	noop := func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
		return map[string]any{"ok": true}, nil
	}
	doc, handlers := workflow.DAG("bench-dag",
		workflow.DocStep{Key: "a", Handler: noop},
		workflow.DocStep{Key: "b", Handler: noop},
		workflow.DocStep{Key: "c", Handler: noop, Needs: []string{"a"}},
		workflow.DocStep{Key: "d", Handler: noop, Needs: []string{"a", "b"}},
		workflow.DocStep{Key: "e", Handler: noop, Needs: []string{"c", "d"}},
	)
	eng := &workflow.Engine{Builtins: handlers, Concurrency: 4}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		rep, err := eng.Run(ctx, doc, nil, nil)
		if err != nil || rep.Status != status.WorkPassed {
			b.Fatalf("Run: %+v, %v", rep, err)
		}
	}
}

func BenchmarkFailFastCancel(b *testing.B) {
	doc, h := workflow.Parallel("bench-ff", workflow.ParallelFailFast,
		workflow.DocStep{Key: "fail", Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return nil, errors.New("boom")
		}},
		workflow.DocStep{Key: "wait", Handler: func(ctx context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
	)
	eng := &workflow.Engine{Builtins: h, Concurrency: 2, ParallelPolicy: workflow.ParallelFailFast}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := eng.Run(ctx, doc, nil, nil); err == nil {
			b.Fatal("expected fail-fast error")
		}
	}
}

func BenchmarkGoroutinesOrchestrator(b *testing.B) {
	noop := func(_ context.Context, s int) (int, error) { return s + 1, nil }
	orch := workflow.NewGoroutinesOrchestrator("bench-gor", workflow.GoroutinesConfig[int]{
		Concurrency: 4,
		Fold:        func(live int, done workflow.GoroutineTaskResult[int]) (int, error) { return live + done.State, nil },
	},
		workflow.TaskFunc("a", noop),
		workflow.TaskFunc("b", noop),
		workflow.TaskFunc("c", noop, "a"),
		workflow.TaskFunc("d", noop, "a", "b"),
		workflow.TaskFunc("e", noop, "c", "d"),
	)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if out, err := orch.Dispatch(ctx, 1); err != nil || out <= 0 {
			b.Fatalf("GoroutinesOrchestrator: %d, %v", out, err)
		}
	}
}

func BenchmarkConcurrentAgent(b *testing.B) {
	noop := func(_ context.Context, _ workflow.ConcurrentTaskInput) (any, error) { return 1, nil }
	agent := workflow.NewConcurrentAgent("bench-concurrent", workflow.ConcurrentAgentConfig{Concurrency: 4},
		workflow.ConcurrentFuncTask("a", noop),
		workflow.ConcurrentFuncTask("b", noop),
		workflow.ConcurrentFuncTask("c", noop, "a"),
		workflow.ConcurrentFuncTask("d", noop, "a", "b"),
		workflow.ConcurrentFuncTask("e", noop, "c", "d"),
	)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		st, err := agent.Execute(ctx, nil)
		if err != nil || len(st.Outputs) != 5 {
			b.Fatalf("ConcurrentAgent: %+v, %v", st, err)
		}
	}
}

func BenchmarkDispatchScale(b *testing.B) {
	for _, size := range []int{32, 256, 1024, 4096} {
		for _, width := range []int{1, 8, size} {
			b.Run(fmt.Sprintf("nodes=%d/width=%d", size, width), func(b *testing.B) {
				benchDispatchGraph(b, size, width)
			})
		}
	}
}

func benchDispatchGraph(b *testing.B, size, width int) {
	tasks := make([]workflow.GoroutineTask[int], size)
	increment := func(_ context.Context, n int) (int, error) { return n + 1, nil }
	for i := range tasks {
		tasks[i] = workflow.TaskFunc(fmt.Sprintf("task%d", i), increment)
		if i >= width {
			tasks[i].After = []string{tasks[i-width].Key}
		}
	}
	cfg := workflow.GoroutinesConfig[int]{
		Concurrency: 4,
		Fold:        func(n int, _ workflow.GoroutineTaskResult[int]) (int, error) { return n + 1, nil },
	}
	orch := workflow.NewGoroutinesOrchestrator("scale", cfg, tasks...)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if n, err := orch.Dispatch(ctx, 0); err != nil || n != size {
			b.Fatalf("completed %d/%d tasks: %v", n, size, err)
		}
	}
}
