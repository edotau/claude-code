package workflow_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/workflow"
)

type nonBlockingDeltaExec struct {
	deltasDone chan struct{}
	count      int
}

func (e nonBlockingDeltaExec) RunStep(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return subagents.Completion{Trace: spec.Trace, Status: status.DispatchOK, Answer: `{"status":"DONE"}`}, nil
}

func (e nonBlockingDeltaExec) RunStepStream(
	_ context.Context, spec subagents.LaunchSpec, onMsg func(subagents.StreamMsg),
) (subagents.Completion, error) {
	for i := range e.count {
		onMsg(subagents.StreamMsg{Kind: subagents.StreamText, Text: fmt.Sprintf("%d,", i)})
	}
	close(e.deltasDone)
	return subagents.Completion{Trace: spec.Trace, Status: status.DispatchOK, Answer: `{"status":"DONE"}`}, nil
}

func TestStreamDeltaCoalescesNonBlockingUnderBackpressure(t *testing.T) {
	base := subagents.LaunchSpec{
		Workdir: t.TempDir(),
		Route: route.Resolved{
			Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "test",
			Login: route.ProviderAnthropic.Login("test"), Model: "test-model",
			Wire: route.WireAnthropic, Runner: route.RunnerPi, Surface: route.SurfaceDirect, Direct: true,
		},
	}
	exec := nonBlockingDeltaExec{deltasDone: make(chan struct{}), count: 100}
	doc, _ := workflow.Sequential("bp", workflow.AgentStep("a", "burst"))
	stream := (&workflow.Engine{Base: base}).RunStream(t.Context(), doc, nil, exec, workflow.WithBufferSize(1))
	// Producer must finish all 100 deltas before consumer reads a single event from Chunks().
	<-exec.deltasDone
	var combined strings.Builder
	var sawDone bool
	for ev := range stream.Chunks() {
		if ev.Kind == workflow.EventStageDelta {
			combined.WriteString(ev.Delta)
		}
		if ev.Kind == workflow.EventWorkflowDone {
			sawDone = true
		}
	}
	var want strings.Builder
	for i := range exec.count {
		fmt.Fprintf(&want, "%d,", i)
	}
	if rep, err := stream.Wait(); err != nil || rep.Status != status.WorkPassed || !sawDone || combined.String() != want.String() {
		t.Fatalf("backpressure stream = (%+v, %v) done=%v textMatch=%v", rep, err, sawDone, combined.String() == want.String())
	}
}
