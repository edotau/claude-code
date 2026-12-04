// Package order schedules authored orders and persists their run-level transitions.
package order

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// DAG retains declaration order as the deterministic tie-breaker for every topological wave.
type DAG struct {
	orders []subagents.Order
	deps   map[ids.OrderKey][]ids.OrderKey
	edges  []subagents.Edge
}

// NewDAG combines after, overlap and indirect edges and rejects unknown references or cycles.
func NewDAG(orders []subagents.Order, edges ...subagents.Edge) (*DAG, error) {
	d := &DAG{orders: append([]subagents.Order(nil), orders...), deps: map[ids.OrderKey][]ids.OrderKey{}}
	for _, o := range orders {
		if _, exists := d.deps[o.Key]; exists || !o.Key.IsValid() {
			return nil, fmt.Errorf("invalid or duplicate order %q", o.Key)
		}
		d.deps[o.Key] = append([]ids.OrderKey(nil), o.After...)
	}
	d.addOwnershipEdges()
	if err := d.addEdges(edges); err != nil {
		return nil, err
	}
	if err := d.validateRefs(); err != nil {
		return nil, err
	}
	if _, err := d.Waves(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *DAG) addEdges(edges []subagents.Edge) error {
	for _, edge := range edges {
		d.edges = append(d.edges, edge)
		switch edge.Kind {
		case subagents.EdgeBlockedBy, subagents.EdgeOverlap, subagents.EdgeIndirect:
			to := ids.OrderKey(edge.To)
			if _, ok := d.deps[to]; !ok {
				return fmt.Errorf("edge names unknown order %q", to)
			}
			d.deps[to] = append(d.deps[to], ids.OrderKey(edge.From))
		}
	}
	return nil
}

func (d *DAG) addOwnershipEdges() {
	for i, o := range d.orders {
		for _, prior := range d.orders[:i] {
			evidence := overlapEvidence(prior.Owns, o.Owns)
			if len(evidence) == 0 {
				continue
			}
			d.deps[o.Key] = append(d.deps[o.Key], prior.Key)
			d.edges = append(d.edges, subagents.Edge{From: string(prior.Key), To: string(o.Key),
				Kind: subagents.EdgeOverlap, Source: subagents.SourceComputed, Evidence: evidence})
		}
	}
}

func overlapEvidence(a, b []string) []string {
	var out []string
	for _, first := range a {
		for _, second := range b {
			if PathsOverlap(first, second) {
				out = append(out, first+" / "+second)
			}
		}
	}
	return out
}

// Edges includes authored after relations and computed ownership serialization for run definitions.
func (d *DAG) Edges() []subagents.Edge {
	out := append([]subagents.Edge(nil), d.edges...)
	for _, o := range d.orders {
		for _, dep := range o.After {
			out = append(out, subagents.Edge{From: string(dep), To: string(o.Key), Kind: subagents.EdgeBlockedBy, Source: subagents.SourceAuthored})
		}
	}
	return out
}

func (d *DAG) validateRefs() error {
	for key, deps := range d.deps {
		for _, dep := range deps {
			if _, ok := d.deps[dep]; !ok {
				return fmt.Errorf("order %s: unknown dependency %q", key, dep)
			}
		}
	}
	return nil
}

// Waves computes Kahn levels; phase labels and runtime gates do not change the topology.
func (d *DAG) Waves() ([][]ids.OrderKey, error) {
	done := map[ids.OrderKey]bool{}
	var waves [][]ids.OrderKey
	for len(done) < len(d.orders) {
		var wave []ids.OrderKey
		for _, o := range d.orders {
			if !done[o.Key] && allDone(d.deps[o.Key], done) {
				wave = append(wave, o.Key)
			}
		}
		if len(wave) == 0 {
			return nil, fmt.Errorf("order dependency cycle among %d remaining orders", len(d.orders)-len(done))
		}
		for _, key := range wave {
			done[key] = true
		}
		waves = append(waves, wave)
	}
	return waves, nil
}

func allDone(deps []ids.OrderKey, done map[ids.OrderKey]bool) bool {
	for _, dep := range deps {
		if !done[dep] {
			return false
		}
	}
	return true
}

// ReadyOrders returns only unstarted work with passed dependencies and answered or dropped explicit gates.
func (d *DAG) ReadyOrders(states map[ids.OrderKey]status.WorkStatus, gates map[ids.GateKey]status.GateStatus) []subagents.Order {
	done := map[ids.OrderKey]bool{}
	for _, o := range d.orders {
		done[o.Key] = orderState(o, states) == status.WorkPassed
	}
	var out []subagents.Order
	for _, o := range d.orders {
		if !eligible(o, orderState(o, states), gates) {
			continue
		}
		if allDone(d.deps[o.Key], done) {
			out = append(out, o)
		}
	}
	return out
}

func eligible(o subagents.Order, s status.WorkStatus, gates map[ids.GateKey]status.GateStatus) bool {
	switch s {
	case status.WorkPending, status.WorkReady, status.WorkBlocked:
	default:
		return false
	}
	return o.Hold == "" && !o.Manual && !o.Inline && gatesReady(o.Gates, gates)
}

func orderState(o subagents.Order, states map[ids.OrderKey]status.WorkStatus) status.WorkStatus {
	if s := states[o.Key]; s != "" {
		return s
	}
	if o.Status != "" {
		return o.Status
	}
	return status.WorkPending
}

func gatesReady(keys []ids.GateKey, gates map[ids.GateKey]status.GateStatus) bool {
	for _, key := range keys {
		if gates[key] != status.GateAnswered && gates[key] != status.GateDropped {
			return false
		}
	}
	return true
}

// PathsOverlap is conservative for globs: their fixed directory prefixes must be disjoint.
func PathsOverlap(a, b string) bool {
	a, b = ownershipRoot(a), ownershipRoot(b)
	return a == "." || b == "." || a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func ownershipRoot(p string) string {
	p = filepath.ToSlash(filepath.Clean(p))
	if i := strings.IndexAny(p, "*?["); i >= 0 {
		prefix := p[:i]
		if trimmed, ok := strings.CutSuffix(prefix, "/"); ok {
			return trimmed
		}
		return filepath.ToSlash(filepath.Dir(prefix))
	}
	return strings.TrimSuffix(p, "/")
}
