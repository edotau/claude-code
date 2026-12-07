package order_test

import (
	"slices"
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
