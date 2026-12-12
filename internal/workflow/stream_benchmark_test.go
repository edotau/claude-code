package workflow_test

import (
	"context"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/workflow"
)

func BenchmarkStreamTextOnly(b *testing.B) {
	noop := func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
		return map[string]any{"msg": "payload", "items": []any{1.0, 2.0, 3.0}}, nil
	}
	doc, handlers := workflow.DAG("bench-stream",
		workflow.DocStep{Key: "s1", Handler: noop},
		workflow.DocStep{Key: "s2", Needs: []string{"s1"}, Handler: noop},
		workflow.DocStep{Key: "s3", Needs: []string{"s2"}, Handler: noop},
	)
	eng := &workflow.Engine{Builtins: handlers}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		stream := eng.RunStream(ctx, doc, nil, nil, workflow.WithTextOnly(), workflow.WithBufferSize(16))
		for range stream.Chunks() {
		}
		if _, err := stream.Wait(); err != nil {
			b.Fatalf("RunStream: %v", err)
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
	doc, _ := workflow.DAG("bench-sink", workflow.AgentStep("a1", "prompt"))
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
