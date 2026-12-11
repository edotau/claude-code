package workflow

import (
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// LoadRosterDir parses all agents/*.md definitions from agentsDir, returning nil when agentsDir is empty or missing.
func LoadRosterDir(agentsDir string) subagents.Roster {
	dir := strings.TrimSpace(agentsDir)
	if dir == "" {
		return nil
	}
	entries, _ := skilldoc.LoadRoster(dir)
	return subagents.Roster(entries)
}

// TierAbilities is the typed ability set declared on a pool tier (code_mode, fan_out, code_only, tools).
type TierAbilities struct {
	CodeMode bool `json:"code_mode,omitempty"`
	FanOut   bool `json:"fan_out,omitempty"`
	CodeOnly bool `json:"code_only,omitempty"`
	Tools    bool `json:"tools,omitempty"`
}

// ParseTierAbilities decodes JSON capability names (such as "code_mode", "fan_out") into a typed set.
func ParseTierAbilities(names []string) TierAbilities {
	var caps TierAbilities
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
func (c TierAbilities) AbilityPlans(runner route.Runner) []subagents.AbilityPlan {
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
func (c TierAbilities) ApplyToSpec(spec *subagents.LaunchSpec) {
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
