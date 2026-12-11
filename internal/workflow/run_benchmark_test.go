package workflow_test

import (
	"context"
	"errors"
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
