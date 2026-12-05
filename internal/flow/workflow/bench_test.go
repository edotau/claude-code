package workflow_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

func BenchmarkDAG(b *testing.B) {
	noop := func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
		return map[string]any{"ok": true}, nil
	}
	doc, handlers := workflow.DAG("bench-dag",
		workflow.Step{Key: "a", Handler: noop},
		workflow.Step{Key: "b", Handler: noop},
		workflow.Step{Key: "c", Handler: noop, Needs: []string{"a"}},
		workflow.Step{Key: "d", Handler: noop, Needs: []string{"a", "b"}},
		workflow.Step{Key: "e", Handler: noop, Needs: []string{"c", "d"}},
	)
	eng := &workflow.Engine{Builtins: handlers, Concurrency: 4}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rep, err := eng.Run(ctx, doc, nil, nil)
		if err != nil || rep.Status != status.WorkPassed {
			b.Fatalf("Run: %+v, %v", rep, err)
		}
	}
}

func BenchmarkFanOut(b *testing.B) {
	items := make([]workflow.Slice, 8)
	for i := range items {
		items[i] = workflow.Slice{Key: fmt.Sprintf("w%d", i)}
	}
	doc := &skilldoc.Doc{
		Name: "bench-fanout",
		Stages: []skilldoc.Stage{{
			Key: "fan", Kind: skilldoc.StageFanOut, ReadOnly: true, Over: "inputs.items",
			Steps: []skilldoc.Stage{{Key: "work", Kind: skilldoc.StageBuiltin, Use: "noop"}},
		}},
	}
	eng := &workflow.Engine{
		Base:        subagents.LaunchSpec{Workdir: b.TempDir()},
		Concurrency: 4,
		Builtins: map[string]workflow.Handler{
			"noop": func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
	}
	ctx := b.Context()
	vars := workflow.Vars{"items": items}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rep, err := eng.Run(ctx, doc, vars, nil)
		if err != nil || rep.Status != status.WorkPassed {
			b.Fatalf("FanOut: %+v, %v", rep, err)
		}
	}
}

func BenchmarkStreamTextOnly(b *testing.B) {
	noop := func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
		return map[string]any{"msg": "payload", "items": []any{1.0, 2.0, 3.0}}, nil
	}
	doc, handlers := workflow.Sequential("bench-stream",
		workflow.Step{Key: "s1", Handler: noop},
		workflow.Step{Key: "s2", Handler: noop},
		workflow.Step{Key: "s3", Handler: noop},
	)
	eng := &workflow.Engine{Builtins: handlers}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		stream := eng.RunStream(ctx, doc, nil, nil, workflow.WithTextOnly(), workflow.WithBufferSize(16))
		for range stream.Chunks() {
		}
		if _, err := stream.Wait(); err != nil {
			b.Fatalf("RunStream: %v", err)
		}
	}
}

func BenchmarkFailFastCancel(b *testing.B) {
	doc, h := workflow.Parallel("bench-ff", workflow.ParallelFailFast,
		workflow.Step{Key: "fail", Handler: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return nil, errors.New("boom")
		}},
		workflow.Step{Key: "wait", Handler: func(ctx context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
	)
	eng := &workflow.Engine{Builtins: h, Concurrency: 2, ParallelPolicy: workflow.ParallelFailFast}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := eng.Run(ctx, doc, nil, nil); err == nil {
			b.Fatal("expected fail-fast error")
		}
	}
}

type benchDeltaExec struct {
	chunks int
}

func (e benchDeltaExec) RunStep(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return subagents.Completion{Trace: spec.Trace, Status: status.DispatchOK, Answer: `{"status":"DONE"}`}, nil
}

func (e benchDeltaExec) RunStepStream(
	_ context.Context, spec subagents.LaunchSpec, onMsg func(subagents.StreamMsg),
) (subagents.Completion, error) {
	for range e.chunks {
		if onMsg != nil {
			onMsg(subagents.StreamMsg{Kind: subagents.StreamText, Text: "tok "})
		}
	}
	return subagents.Completion{Trace: spec.Trace, Status: status.DispatchOK, Answer: `{"status":"DONE"}`}, nil
}

func BenchmarkStreamSink(b *testing.B) {
	ctx := b.Context()
	base := subagents.LaunchSpec{
		Workdir: b.TempDir(),
		Route: route.Resolved{
			Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "bench",
			Login: route.ProviderAnthropic.Login("bench"), Model: "bench-model",
			Wire: route.WireAnthropic, Runner: route.RunnerPi, Surface: route.SurfaceDirect, Direct: true,
		},
	}
	doc, _ := workflow.Sequential("bench-sink", workflow.AgentStep("a1", "prompt"))
	eng := &workflow.Engine{Base: base}
	exec := benchDeltaExec{chunks: 64}
	b.Run("DeltaCoalescing", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			s := eng.RunStream(ctx, doc, nil, exec, workflow.WithBufferSize(4))
			deltas := 0
			for ev := range s.Chunks() {
				if ev.Kind == workflow.EventStageDelta {
					deltas++
				}
			}
			if rep, err := s.Wait(); err != nil || rep.Status != status.WorkPassed || deltas == 0 {
				b.Fatalf("Wait: status=%s deltas=%d err=%v", rep.Status, deltas, err)
			}
		}
	})
	b.Run("FullBufferNoReader", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			s := eng.RunStream(ctx, doc, nil, exec, workflow.WithBufferSize(1))
			if rep, err := s.Wait(); err != nil || rep.Status != status.WorkPassed {
				b.Fatalf("Wait: status=%s err=%v", rep.Status, err)
			}
		}
	})
}
