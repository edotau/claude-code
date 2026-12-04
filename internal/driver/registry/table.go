// Package registry holds the built drivers by agent and runner and binds abilities to a route.
package registry

import (
	"fmt"
	"sort"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

type key struct {
	agent  route.AgentID
	runner route.Runner
}

// Registry is immutable after New; it imports no driver package, so callers pass built drivers.
type Registry struct {
	byKey  map[key]subagents.Driver
	agents []route.AgentID
	rows   map[route.AgentID][]subagents.AbilityRow
}

// AgentRows is one agent's native ability rows, the data behind an abilities listing.
type AgentRows struct {
	Agent route.AgentID          `json:"agent"`
	Rows  []subagents.AbilityRow `json:"rows"`
}

// New indexes drivers by agent and runner; two drivers for one agent and runner are an error.
func New(drivers ...subagents.Driver) (*Registry, error) {
	g := &Registry{byKey: map[key]subagents.Driver{}, rows: map[route.AgentID][]subagents.AbilityRow{}}
	for _, d := range drivers {
		if d == nil {
			return nil, fmt.Errorf("registry: nil driver")
		}
		agent := d.Agent()
		if _, seen := g.rows[agent]; !seen {
			g.agents = append(g.agents, agent)
		}
		g.rows[agent] = append(g.rows[agent], d.Abilities()...)
		for _, runner := range d.Runners() {
			k := key{agent, runner}
			if _, dup := g.byKey[k]; dup {
				return nil, fmt.Errorf("registry: duplicate driver for agent %q runner %q", agent, runner)
			}
			g.byKey[k] = d
		}
	}
	sort.Slice(g.agents, func(i, j int) bool { return g.agents[i] < g.agents[j] })
	return g, nil
}

// Lookup returns the driver registered for the agent and runner.
func (g *Registry) Lookup(agent route.AgentID, runner route.Runner) (subagents.Driver, bool) {
	d, ok := g.byKey[key{agent, runner}]
	return d, ok
}

// Agents lists registered agents in name order.
func (g *Registry) Agents() []route.AgentID {
	return append([]route.AgentID(nil), g.agents...)
}

// Abilities lists every agent's native rows in agent order.
func (g *Registry) Abilities() []AgentRows {
	out := make([]AgentRows, 0, len(g.agents))
	for _, a := range g.agents {
		out = append(out, AgentRows{Agent: a, Rows: append([]subagents.AbilityRow(nil), g.rows[a]...)})
	}
	return out
}
