package registry

import (
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// CodeModeTarget pairs a selected code-mode vendor (claude, pi, or opencode) with its route target and plan.
type CodeModeTarget struct {
	Vendor string                `json:"vendor"`
	Agent  route.AgentID         `json:"agent,omitempty"`
	Runner route.Runner          `json:"runner,omitempty"`
	Plan   subagents.AbilityPlan `json:"plan"`
}

// CodeModeVendors returns the three vendors that support code mode in canonical preference order.
func CodeModeVendors() []string {
	return []string{"claude", "pi", "opencode"}
}

// MapCodeMode maps a code-mode request to one of the three supporting vendors: claude, pi, or opencode.
// An empty or "auto" vendor prefers the route's own vendor first, then falls back in deterministic order.
func (g *Registry) MapCodeMode(vendor string, mode subagents.Ability, r route.Resolved) CodeModeTarget {
	if mode == "" {
		mode = subagents.AbilityCodeMode
	}
	if mode != subagents.AbilityCodeMode && mode != subagents.AbilityCodeOnly {
		return CodeModeTarget{
			Vendor: vendor,
			Plan: subagents.AbilityPlan{
				Ability: mode,
				Asked:   subagents.Via(vendor),
				Reason:  fmt.Sprintf("%q is not a code-mode ability (want code_mode or code_only)", mode),
			},
		}
	}
	v := strings.ToLower(strings.TrimSpace(vendor))
	if v == "" || v == "auto" {
		return g.mapCodeModeAuto(mode, r)
	}
	return g.mapCodeModeVendor(v, mode, r)
}

func (g *Registry) mapCodeModeAuto(mode subagents.Ability, r route.Resolved) CodeModeTarget {
	order := preferredCodeModeOrder(r)
	var first CodeModeTarget
	for i, v := range order {
		cand := g.mapCodeModeVendor(v, mode, r)
		if i == 0 {
			first = cand
		}
		if cand.Plan.Applied {
			return cand
		}
	}
	return first
}

func preferredCodeModeOrder(r route.Resolved) []string {
	switch {
	case r.Runner == route.RunnerPi:
		return []string{"pi", "opencode", "claude"}
	case r.Agent == route.AgentOpencode:
		return []string{"opencode", "pi", "claude"}
	case r.Agent == route.AgentClaude && r.Direct:
		return []string{"claude", "pi", "opencode"}
	default:
		return []string{"pi", "opencode", "claude"}
	}
}

func (g *Registry) mapCodeModeVendor(vendor string, mode subagents.Ability, r route.Resolved) CodeModeTarget {
	switch vendor {
	case "pi":
		plan := g.Bind(mode, subagents.ViaPi, r)
		return CodeModeTarget{Vendor: "pi", Agent: r.Agent, Runner: route.RunnerPi, Plan: plan}
	case "claude":
		plan := g.Bind(mode, subagents.Via(route.AgentClaude), r)
		return CodeModeTarget{Vendor: "claude", Agent: route.AgentClaude, Runner: route.RunnerCLI, Plan: plan}
	case "opencode":
		runner := r.Runner
		if runner != route.RunnerServe && runner != route.RunnerCLI {
			runner = route.RunnerServe
		}
		plan := g.Bind(mode, subagents.Via(route.AgentOpencode), r)
		return CodeModeTarget{Vendor: "opencode", Agent: route.AgentOpencode, Runner: runner, Plan: plan}
	default:
		return CodeModeTarget{
			Vendor: vendor,
			Plan: subagents.AbilityPlan{
				Ability: mode,
				Asked:   subagents.Via(vendor),
				Reason:  fmt.Sprintf("unknown code_mode vendor %q (want claude, pi, or opencode)", vendor),
			},
		}
	}
}
