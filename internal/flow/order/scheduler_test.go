package order_test

import (
	"context"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/order"
)

func TestCompletionStatus(t *testing.T) {
	open := 1
	cases := []struct {
		name string
		comp subagents.Completion
		err  error
		want status.WorkStatus
	}{
		{"canceled", subagents.Completion{Status: status.DispatchCanceled}, nil, status.WorkCanceled},
		{"deadline", subagents.Completion{}, context.DeadlineExceeded, status.WorkStopped},
		{"open-findings", subagents.Completion{Status: status.DispatchOK, FindingsOpen: &open, Handback: &subagents.Handback{Status: status.HandbackDone}}, nil, status.WorkFailed},
		{"missing-handback", subagents.Completion{Status: status.DispatchOK}, nil, status.WorkStopped},
		{"passed", subagents.Completion{Status: status.DispatchOK, Handback: &subagents.Handback{Status: status.HandbackDone}}, nil, status.WorkPassed},
	}
	for _, tc := range cases {
		if got := order.CompletionStatus(tc.comp, tc.err); got != tc.want {
			t.Errorf("%s: CompletionStatus = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestSchedulerAndRunStore(t *testing.T) {
	runID := ids.RunID("run-20261204T120000.000-abcdef")
	store, err := order.NewRunStore(t.TempDir(), runID)
	if err != nil {
		t.Fatal(err)
	}
	var executed []ids.OrderKey
	sched := &order.Scheduler{
		Store:       store,
		Concurrency: 2,
		RunOrder: func(_ context.Context, _ subagents.Order, tr subagents.Trace) (subagents.Completion, error) {
			executed = append(executed, tr.Order.Key())
			return subagents.Completion{
				Trace:    tr,
				Status:   status.DispatchOK,
				Handback: &subagents.Handback{Status: status.HandbackDone, Summary: "ok"},
			}, nil
		},
	}
	run := subagents.Run{
		ID: runID,
		Orders: []subagents.Order{
			{Key: "a"},
			{Key: "b", After: []ids.OrderKey{"a"}},
		},
	}
	out, err := sched.Run(t.Context(), run)
	if err != nil || out.Nodes[string(runID)] != status.WorkPassed || !slices.Equal(executed, []ids.OrderKey{"a", "b"}) {
		t.Fatalf("Scheduler.Run = %+v, executed=%v, err=%v", out.Nodes, executed, err)
	}
	verifyReadyQueueAndBoundedAcquire(t)
}

func verifyReadyQueueAndBoundedAcquire(t *testing.T) {
	t.Helper()
	runID := ids.RunID("run-20261204T120001.000-fedcba")
	store, err := order.NewRunStore(t.TempDir(), runID)
	if err != nil {
		t.Fatal(err)
	}
	slowStarted, releaseSlow := make(chan struct{}), make(chan struct{})
	sched := &order.Scheduler{
		Store:       store,
		Concurrency: 2,
		RunOrder: func(_ context.Context, _ subagents.Order, tr subagents.Trace) (subagents.Completion, error) {
			switch tr.Order.Key() {
			case "slow":
				close(slowStarted)
				<-releaseSlow
			case "after-fast":
				// Unblocking slow only after after-fast starts proves no wave barrier held it behind slow.
				<-slowStarted
				close(releaseSlow)
			}
			return subagents.Completion{
				Trace: tr, Status: status.DispatchOK, Handback: &subagents.Handback{Status: status.HandbackDone},
			}, nil
		},
	}
	run := subagents.Run{
		ID: runID,
		Orders: []subagents.Order{
			{Key: "slow"},
			{Key: "fast"},
			{Key: "after-fast", After: []ids.OrderKey{"fast"}},
		},
	}
	out, err := sched.Run(t.Context(), run)
	if err != nil || out.Nodes[string(runID)] != status.WorkPassed {
		t.Fatalf("ready-queue Scheduler.Run = %+v, err=%v", out.Nodes, err)
	}
	verifyBoundedAcquireAndStream(t)
}

type stubStreamExec struct {
	msg subagents.StreamMsg
}

func (s stubStreamExec) RunStep(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return subagents.Completion{Trace: spec.Trace, Status: status.DispatchOK}, nil
}

func (s stubStreamExec) RunStepStream(
	_ context.Context, spec subagents.LaunchSpec, onMsg func(subagents.StreamMsg),
) (subagents.Completion, error) {
	if onMsg != nil {
		onMsg(s.msg)
	}
	return subagents.Completion{Trace: spec.Trace, Status: status.DispatchOK}, nil
}

func verifyBoundedAcquireAndStream(t *testing.T) {
	t.Helper()
	bounded := &order.BoundedExecutor{
		Executor:    stubStreamExec{msg: subagents.StreamMsg{Kind: subagents.StreamText, Text: "chunk"}},
		Concurrency: 1,
	}
	release, err := bounded.Acquire(t.Context())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := bounded.Acquire(canceledCtx); err == nil {
		t.Fatal("Acquire succeeded with canceled ctx while slot held")
	}
	release()
	var got string
	if _, err := bounded.RunStepStream(t.Context(), subagents.LaunchSpec{}, func(m subagents.StreamMsg) {
		got = m.Text
	}); err != nil || got != "chunk" {
		t.Fatalf("RunStepStream = (%q, %v), want chunk", got, err)
	}
}
