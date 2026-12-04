package registry

import (
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// Bind decides how one ability runs on one route; pure, and an unusable choice is reported, never substituted.
func (g *Registry) Bind(ability subagents.Ability, via subagents.Via, r route.Resolved) subagents.AbilityPlan {
	if via == "" {
		via = subagents.ViaHarness
	}
	plan := subagents.AbilityPlan{Ability: ability, Asked: via}
	switch {
	case !ability.IsValid():
		plan.Reason = fmt.Sprintf("unknown ability %q", ability)
	case via == subagents.ViaHarness:
		g.bindHarness(&plan, r)
	case via == subagents.ViaPi:
		g.bindPi(&plan, r)
	case via == subagents.ViaNative:
		g.bindNative(&plan, r.Agent, r)
	case route.AgentID(via).Valid():
		g.bindNative(&plan, route.AgentID(via), r)
	default:
		plan.Reason = fmt.Sprintf("unknown agent %q; %s", via, g.whoCan(ability, r))
	}
	return plan
}

func (g *Registry) bindPi(p *subagents.AbilityPlan, r route.Resolved) {
	if p.Ability != subagents.AbilityCodeMode && p.Ability != subagents.AbilityCodeOnly {
		p.Reason = fmt.Sprintf("pi provides code_mode/code_only only, not %s; %s", p.Ability, g.whoCan(p.Ability, r))
		return
	}
	g.bindHarness(p, r)
}

func (g *Registry) bindHarness(p *subagents.AbilityPlan, r route.Resolved) {
	if harnessCan(p.Ability, r) {
		p.Used, p.Applied = subagents.ViaHarness, true
		return
	}
	p.Reason = fmt.Sprintf("harness %s needs runner pi, route runner is %q; %s", p.Ability, r.Runner, g.whoCan(p.Ability, r))
}

func (g *Registry) bindNative(p *subagents.AbilityPlan, agent route.AgentID, r route.Resolved) {
	p.Agent = agent
	var first string
	for _, row := range g.rows[agent] {
		if row.Ability != p.Ability {
			continue
		}
		why := rowMisfit(row, r)
		if agent != r.Agent && row.Verified {
			why = "" // another agent runs on its own route, so this route's runner and directness do not apply
		}
		if why == "" {
			sw := row.Switch
			p.Used, p.Switch, p.Applied = subagents.ViaNative, &sw, true
			return
		}
		if first == "" {
			first = why
		}
	}
	if first == "" {
		first = "has no native " + string(p.Ability)
	}
	p.Reason = fmt.Sprintf("%s %s; %s", agent, first, g.whoCan(p.Ability, r))
}

// harnessCan reports whether the harness implementation fits the route.
func harnessCan(a subagents.Ability, r route.Resolved) bool {
	switch a {
	case subagents.AbilityFanOut:
		return true
	case subagents.AbilityCodeMode, subagents.AbilityCodeOnly:
		return r.Runner == route.RunnerPi
	}
	return false
}

// rowMisfit returns why a native row cannot bind on the route, or "" when it can.
func rowMisfit(row subagents.AbilityRow, r route.Resolved) string {
	switch {
	case !row.Verified:
		return "native " + string(row.Ability) + " is unverified"
	case len(row.Runners) > 0 && !slices.Contains(row.Runners, r.Runner):
		return fmt.Sprintf("native %s does not support runner %q", row.Ability, r.Runner)
	case row.DirectOnly && !r.Direct:
		return "native " + string(row.Ability) + " is direct-only and the route is not direct"
	}
	return ""
}

// whoCan names every implementation that would bind this ability on the route.
func (g *Registry) whoCan(a subagents.Ability, r route.Resolved) string {
	var names []string
	if harnessCan(a, r) {
		names = append(names, "harness")
	}
	for _, agent := range g.agents {
		for _, row := range g.rows[agent] {
			if row.Ability == a && rowMisfit(row, r) == "" {
				names = append(names, string(agent))
				break
			}
		}
	}
	if len(names) == 0 {
		return "no implementation fits this route"
	}
	return "can run it here: " + strings.Join(names, ", ")
}
