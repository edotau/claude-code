package workflow

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// AgentConfig is one pool tier as a workflow stage reads it: roster agent type, route, capabilities and worker bounds.
type AgentConfig struct {
	AgentType      string            `json:"agent_type"`
	Role           route.PoolRole    `json:"role,omitempty"`
	Route          route.Overlay     `json:"route,omitzero"`
	Capabilities   AgentCapabilities `json:"capabilities,omitzero"`
	WarmWorkers    int               `json:"warm_workers,omitempty"`
	MaxWorkers     int               `json:"max_workers,omitempty"`
	IdleTTL        time.Duration     `json:"idle_ttl,omitempty"`
	SpreadProfiles bool              `json:"spread_profiles,omitempty"`
}

// AgentConfigFromTier adapts a JSON-backed route.TierPoolSpec into an AgentConfig for workflow execution.
func AgentConfigFromTier(role route.PoolRole, spec route.TierPoolSpec) AgentConfig {
	return AgentConfig{
		AgentType:      strings.TrimSpace(spec.AgentType),
		Role:           role,
		Route:          spec.EffectiveOverlay(route.Overlay{}),
		Capabilities:   ParseCapabilities(spec.Capabilities),
		WarmWorkers:    spec.WarmWorkers,
		MaxWorkers:     spec.MaxWorkers,
		IdleTTL:        spec.IdleTTL(),
		SpreadProfiles: spec.SpreadProfiles,
	}
}

// PoolFromTopology returns the middle-coordinator and leaf-worker AgentConfigs of a PoolTopology.
func PoolFromTopology(topo route.PoolTopology) (middle AgentConfig, leaf AgentConfig) {
	return AgentConfigFromTier(route.PoolRoleMiddle, topo.Middle),
		AgentConfigFromTier(route.PoolRoleLeaf, topo.Leaf)
}

// AgentCapabilities is the typed form of a pool tier's capability names.
type AgentCapabilities struct {
	CodeMode bool `json:"code_mode,omitempty"`
	FanOut   bool `json:"fan_out,omitempty"`
	CodeOnly bool `json:"code_only,omitempty"`
	Tools    bool `json:"tools,omitempty"`
}

// ParseCapabilities decodes JSON capability names (such as "code_mode", "fan_out") into a typed capability set.
func ParseCapabilities(names []string) AgentCapabilities {
	var caps AgentCapabilities
	for _, raw := range names {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case string(subagents.AbilityCodeMode), "codemode":
			caps.CodeMode = true
			caps.Tools = true
		case string(subagents.AbilityFanOut), "fanout":
			caps.FanOut = true
			caps.Tools = true
		case string(subagents.AbilityCodeOnly), "codeonly":
			caps.CodeOnly = true
			caps.Tools = true
		case "tools":
			caps.Tools = true
		}
	}
	return caps
}

// AbilityPlans are the harness plans of c on runner: fan_out fits any route, the code abilities need runner pi.
func (c AgentCapabilities) AbilityPlans(runner route.Runner) []subagents.AbilityPlan {
	var plans []subagents.AbilityPlan
	add := func(ab subagents.Ability, fits bool) {
		p := subagents.AbilityPlan{Ability: ab, Asked: subagents.ViaHarness}
		if fits {
			p.Used, p.Applied = subagents.ViaHarness, true
		} else {
			p.Reason = fmt.Sprintf("harness %s needs runner pi; the route's is %s", ab, runner)
		}
		plans = append(plans, p)
	}
	if c.CodeMode {
		add(subagents.AbilityCodeMode, runner == route.RunnerPi)
	}
	if c.FanOut {
		add(subagents.AbilityFanOut, true)
	}
	if c.CodeOnly {
		add(subagents.AbilityCodeOnly, runner == route.RunnerPi)
	}
	return plans
}

// ApplyToSpec merges c's tools and abilities onto spec, whose route is resolved; an ability already declared stays.
func (c AgentCapabilities) ApplyToSpec(spec *subagents.LaunchSpec) {
	if spec == nil {
		return
	}
	if c.Tools {
		spec.Tools = true
	}
	for _, plan := range c.AbilityPlans(spec.Route.Runner) {
		if !slices.ContainsFunc(spec.Abilities, func(p subagents.AbilityPlan) bool { return p.Ability == plan.Ability }) {
			// Clip first: spec is a shallow copy of the engine's base, and stages running at once share its array.
			spec.Abilities = append(slices.Clip(spec.Abilities), plan)
		}
	}
}
