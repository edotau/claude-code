package order_test

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/order"
)

func TestDAGWavesOverlapAndReady(t *testing.T) {
	orders := []subagents.Order{
		{Key: "a", Owns: []string{"pkg/x"}},
		{Key: "b", Owns: []string{"pkg/x/sub"}},
		{Key: "c", After: []ids.OrderKey{"a"}, Gates: []ids.GateKey{"g1"}},
	}
	dag, err := order.NewDAG(orders)
	if err != nil {
		t.Fatal(err)
	}
	waves, err := dag.Waves()
	if err != nil || len(waves) != 2 || !slices.Equal(waves[0], []ids.OrderKey{"a"}) || !slices.Equal(waves[1], []ids.OrderKey{"b", "c"}) {
		t.Fatalf("Waves = %v, %v", waves, err)
	}
	ready := dag.ReadyOrders(map[ids.OrderKey]status.WorkStatus{"a": status.WorkPassed}, map[ids.GateKey]status.GateStatus{"g1": status.GateOpen})
	if len(ready) != 1 || ready[0].Key != "b" {
		t.Fatalf("ReadyOrders with open gate = %+v", ready)
	}
	ready = dag.ReadyOrders(map[ids.OrderKey]status.WorkStatus{"a": status.WorkPassed}, map[ids.GateKey]status.GateStatus{"g1": status.GateAnswered})
	if len(ready) != 2 {
		t.Fatalf("ReadyOrders with answered gate = %+v", ready)
	}
	if _, err := order.NewDAG([]subagents.Order{{Key: "x", After: []ids.OrderKey{"y"}}, {Key: "y", After: []ids.OrderKey{"x"}}}); err == nil {
		t.Fatal("NewDAG accepted dependency cycle")
	}
	if _, err := order.NewDAG([]subagents.Order{{Key: "x", After: []ids.OrderKey{"missing"}}}); err == nil {
		t.Fatal("NewDAG accepted unknown dependency")
	}
}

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

type stubExecutor func(context.Context, subagents.LaunchSpec) (subagents.Completion, error)

func (f stubExecutor) RunStep(ctx context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return f(ctx, spec)
}

func TestSchedulerAndRunStore(t *testing.T) {
	runID := ids.RunID("run-20261204T120000.000-abcdef")
	store, err := order.NewRunStore(t.TempDir(), runID)
	if err != nil {
		t.Fatal(err)
	}
	var seq atomic.Int32
	var executed []ids.OrderKey
	sched := &order.Scheduler{
		Store:       store,
		Concurrency: 2,
		BuildStep: func(_ context.Context, _ subagents.Order, _ subagents.Stage, _ subagents.StepDef, tr subagents.Trace) (subagents.LaunchSpec, error) {
			tr.Dispatch = ids.DispatchID(fmt.Sprintf("20261204T120000.%03d-claude", seq.Add(1)))
			return subagents.LaunchSpec{Trace: tr}, nil
		},
		Executor: stubExecutor(func(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
			executed = append(executed, spec.Trace.Order.Key())
			return subagents.Completion{
				Trace:    spec.Trace,
				Status:   status.DispatchOK,
				Handback: &subagents.Handback{Status: status.HandbackDone, Summary: "ok"},
			}, nil
		}),
	}
	run := subagents.Run{
		ID: runID,
		Orders: []subagents.Order{
			{Key: "a", Stages: []subagents.Stage{{Key: "work", Kind: subagents.StageSkill}}},
			{Key: "b", After: []ids.OrderKey{"a"}, Stages: []subagents.Stage{{Key: "work", Kind: subagents.StageSkill}}},
		},
	}
	out, err := sched.Run(t.Context(), run)
	if err != nil || out.Nodes[string(runID)] != status.WorkPassed || !slices.Equal(executed, []ids.OrderKey{"a", "b"}) {
		t.Fatalf("Scheduler.Run = %+v, executed=%v, err=%v", out.Nodes, executed, err)
	}
}
