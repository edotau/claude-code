package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// Canonical roster agent types defined under agents/<name>.md.
const (
	AgentTypeClaude   = "claude"
	AgentTypeCodex    = "codex"
	AgentTypeCopilot  = "copilot"
	AgentTypeGemini   = "gemini"
	AgentTypeOpencode = "opencode"
	AgentTypeExplore  = "Explore"
	AgentTypePlan     = "Plan"
)

// RouteResolver resolves a provider/agent/runner route.Overlay into a concrete route.Resolved target.
type RouteResolver func(context.Context, route.Overlay) (route.Resolved, error)

// RoleConfig unifies a roster agent definition (agents/*.md), pool tier, provider overlay, and runner options.
type RoleConfig struct {
	AgentType        string                `json:"agent_type"`
	Description      string                `json:"description,omitempty"`
	SystemPrompt     string                `json:"system_prompt,omitempty"`
	Role             route.PoolRole        `json:"role,omitempty"`
	Route            route.Overlay         `json:"route,omitzero"`
	AvailableRunners []route.Runner        `json:"available_runners,omitempty"`
	Capabilities     RoleCapabilities      `json:"capabilities,omitzero"`
	Uses             []string              `json:"uses,omitempty"`
	AllowedTools     []string              `json:"allowed_tools,omitempty"`
	DisallowedTools  []string              `json:"disallowed_tools,omitempty"`
	ReadOnly         bool                  `json:"read_only,omitempty"`
	OmitClaudeMd     bool                  `json:"omit_claude_md,omitempty"`
	MaxTurns         int                   `json:"max_turns,omitempty"`
	WarmWorkers      int                   `json:"warm_workers,omitempty"`
	MaxWorkers       int                   `json:"max_workers,omitempty"`
	IdleTTL          time.Duration         `json:"idle_ttl,omitempty"`
	SpreadProfiles   bool                  `json:"spread_profiles,omitempty"`
	Roster           subagents.RosterEntry `json:"-"`
}

// SupportedRunners lists the concrete runners registered for agentType / agent across drivers and the Pi runner.
func SupportedRunners(agentType string, agent route.AgentID) []route.Runner {
	eff := effectiveAgentID(agentType, agent)
	switch eff {
	case route.AgentCopilot:
		return []route.Runner{route.RunnerSDK, route.RunnerCLI, route.RunnerPi}
	case route.AgentOpencode:
		return []route.Runner{route.RunnerServe, route.RunnerCLI, route.RunnerPi}
	default:
		return []route.Runner{route.RunnerCLI, route.RunnerPi}
	}
}

func effectiveAgentID(agentType string, agent route.AgentID) route.AgentID {
	if agent.Valid() {
		return agent
	}
	lower := strings.ToLower(strings.TrimSpace(agentType))
	if ag := route.AgentID(lower); ag.Valid() {
		return ag
	}
	return route.AgentClaude
}

// SupportsRunner reports whether r is empty, auto, direct HTTP, or one of c's supported concrete runners.
func (c RoleConfig) SupportsRunner(r route.Runner) bool {
	if r == "" || r == route.RunnerAuto || r == route.RunnerHTTP {
		return true
	}
	if !r.Valid() {
		return false
	}
	runners := c.AvailableRunners
	if len(runners) == 0 {
		runners = SupportedRunners(c.AgentType, c.Route.Agent)
	}
	return slices.Contains(runners, r)
}

// WithOverlay returns a copy of c with delta merged over c.Route and AvailableRunners refreshed for any agent change.
func (c RoleConfig) WithOverlay(delta route.Overlay) RoleConfig {
	c.Route = MergeOverlay(c.Route, delta)
	if delta.Agent != "" || len(c.AvailableRunners) == 0 {
		c.AvailableRunners = SupportedRunners(c.AgentType, c.Route.Agent)
	}
	return c
}

// WithRunner returns a copy of c pinned to runner r, rejecting unsupported concrete runners for c's agent.
func (c RoleConfig) WithRunner(r route.Runner) (RoleConfig, error) {
	if !c.SupportsRunner(r) {
		return c, fmt.Errorf("workflow: agent %q does not support runner %q", cmp.Or(c.AgentType, string(c.Route.Agent)), r)
	}
	c.Route.Runner = r
	return c, nil
}

// MergeOverlay merges delta fields over base without consulting ambient environment variables.
func MergeOverlay(base, delta route.Overlay) route.Overlay {
	out := base
	if delta.Agent != "" {
		out.Agent = delta.Agent
	}
	if delta.Provider != "" {
		out.Provider = delta.Provider
	}
	if delta.Profile != "" {
		out.Profile = delta.Profile
	}
	if delta.Model != "" {
		out.Model = delta.Model
	}
	if delta.Runner != "" {
		out.Runner = delta.Runner
	}
	if delta.Tier != "" {
		out.Tier = delta.Tier
	}
	if delta.Effort != "" {
		out.Effort = delta.Effort
	}
	if delta.Pool != "" {
		out.Pool = delta.Pool
	}
	if delta.Fallback != "" {
		out.Fallback = delta.Fallback
	}
	if delta.Direct {
		out.Direct = true
	}
	if len(delta.Env) > 0 {
		out.Env = maps.Clone(base.Env)
		if out.Env == nil {
			out.Env = make(map[string]string, len(delta.Env))
		}
		maps.Copy(out.Env, delta.Env)
	}
	return out
}

// RoleConfigFromTier adapts a JSON-backed route.TierPoolSpec into an RoleConfig for workflow execution.
func RoleConfigFromTier(role route.PoolRole, spec route.TierPoolSpec) RoleConfig {
	ov := spec.EffectiveOverlay(route.Overlay{})
	agType := strings.TrimSpace(spec.AgentType)
	return RoleConfig{
		AgentType:        agType,
		Role:             role,
		Route:            ov,
		AvailableRunners: SupportedRunners(agType, ov.Agent),
		Capabilities:     ParseCapabilities(spec.Capabilities),
		WarmWorkers:      spec.WarmWorkers,
		MaxWorkers:       spec.MaxWorkers,
		IdleTTL:          spec.IdleTTL(),
		SpreadProfiles:   spec.SpreadProfiles,
	}
}

// RoleConfigFromRoster adapts one agents/<name>.md roster definition into an RoleConfig with runner options.
func RoleConfigFromRoster(entry subagents.RosterEntry) RoleConfig {
	name := strings.TrimSpace(entry.Name)
	ov := route.Overlay{}
	if ag := route.AgentID(strings.ToLower(name)); ag.Valid() {
		ov.Agent = ag
	} else if strings.EqualFold(name, AgentTypeExplore) || strings.EqualFold(name, AgentTypePlan) {
		ov.Agent = route.AgentClaude
	}
	if entry.Model != "" && !entry.OmitClaudeMd && !strings.EqualFold(strings.TrimSpace(entry.Model), "inherit") {
		ov.Model = route.ModelID(entry.Model)
	}
	if entry.Provider != "" {
		ov.Provider = route.ProviderID(entry.Provider)
	}
	if entry.Pool != "" {
		ov.Pool = route.Pool(entry.Pool)
	}
	readOnly := entry.EffectiveReadOnly() || strings.EqualFold(name, AgentTypePlan)
	var allowed, disallowed []string
	var maxTurns int
	if !entry.OmitClaudeMd {
		allowed = slices.Clone(entry.Tools)
		disallowed = slices.Clone(entry.DisallowedTools)
		maxTurns = entry.MaxTurns
	}
	return RoleConfig{
		AgentType:        name,
		Description:      entry.GetDescription(),
		SystemPrompt:     entry.LeafSystemPrompt(),
		Route:            ov,
		AvailableRunners: SupportedRunners(name, ov.Agent),
		Uses:             slices.Clone(entry.Uses),
		AllowedTools:     allowed,
		DisallowedTools:  disallowed,
		ReadOnly:         readOnly,
		OmitClaudeMd:     entry.OmitClaudeMd,
		MaxTurns:         maxTurns,
		Roster:           entry,
	}
}

// LoadRosterDir parses all agents/*.md definitions from agentsDir, returning nil when agentsDir is empty or missing.
func LoadRosterDir(agentsDir string) subagents.Roster {
	dir := strings.TrimSpace(agentsDir)
	if dir == "" {
		return nil
	}
	entries, _ := skilldoc.LoadRoster(dir)
	return subagents.Roster(entries)
}

// ResolveRoleConfig combines pool tier, roster entry (agents/*.md), base overlay, and stage overlay into one config.
func ResolveRoleConfig(
	roster subagents.Roster, pool *route.PoolTopology, agentType string, role route.PoolRole,
	base, stage route.Overlay,
) RoleConfig {
	ov := MergeOverlay(base, stage)
	cfg := RoleConfig{AgentType: strings.TrimSpace(agentType), Role: role, Route: ov}
	if pool != nil && role != "" {
		if tier := pool.Tier(role); tier.Valid() {
			tierCfg := RoleConfigFromTier(role, tier)
			cfg = tierCfg
			cfg.Route = tier.EffectiveOverlay(ov)
			if strings.TrimSpace(agentType) != "" {
				cfg.AgentType = strings.TrimSpace(agentType)
			}
		}
	}
	if entry, ok := lookupRosterEntry(roster, cfg.AgentType, string(ov.Agent), string(stage.Agent)); ok {
		cfg = mergeRosterIntoConfig(cfg, entry)
	}
	if cfg.Route.Agent == "" {
		if ag := route.AgentID(strings.ToLower(cfg.AgentType)); ag.Valid() {
			cfg.Route.Agent = ag
		} else if strings.EqualFold(cfg.AgentType, AgentTypeExplore) || strings.EqualFold(cfg.AgentType, AgentTypePlan) {
			cfg.Route.Agent = route.AgentClaude
		}
	}
	cfg.AgentType = cmp.Or(cfg.AgentType, string(cfg.Route.Agent))
	cfg.AvailableRunners = SupportedRunners(cfg.AgentType, cfg.Route.Agent)
	return cfg
}

func lookupRosterEntry(roster subagents.Roster, keys ...string) (subagents.RosterEntry, bool) {
	for _, key := range keys {
		if entry, ok := roster.Lookup(key); ok {
			return entry, true
		}
	}
	return subagents.RosterEntry{}, false
}

func mergeRosterIntoConfig(cfg RoleConfig, entry subagents.RosterEntry) RoleConfig {
	rc := RoleConfigFromRoster(entry)
	cfg.AgentType = cmp.Or(cfg.AgentType, rc.AgentType)
	cfg.Description = cmp.Or(cfg.Description, rc.Description)
	cfg.SystemPrompt = cmp.Or(cfg.SystemPrompt, rc.SystemPrompt)
	cfg.OmitClaudeMd = rc.OmitClaudeMd
	cfg.MaxTurns = cmp.Or(cfg.MaxTurns, rc.MaxTurns)
	cfg.ReadOnly = cfg.ReadOnly || rc.ReadOnly
	if cfg.Roster.Name == "" {
		cfg.Roster = entry
	}
	if len(cfg.Uses) == 0 && len(rc.Uses) > 0 {
		cfg.Uses = rc.Uses
	}
	if len(cfg.AllowedTools) == 0 && len(rc.AllowedTools) > 0 {
		cfg.AllowedTools = rc.AllowedTools
	}
	if len(cfg.DisallowedTools) == 0 && len(rc.DisallowedTools) > 0 {
		cfg.DisallowedTools = rc.DisallowedTools
	}
	if cfg.Route.Agent == "" {
		cfg.Route.Agent = rc.Route.Agent
	}
	if cfg.Role == "" && cfg.Route.Model == "" && rc.Route.Model != "" {
		cfg.Route.Model = rc.Route.Model
	}
	if cfg.Route.Provider == "" {
		cfg.Route.Provider = rc.Route.Provider
	}
	if cfg.Route.Pool == "" {
		cfg.Route.Pool = rc.Route.Pool
	}
	return cfg
}

// PoolFromTopology returns the middle-coordinator and leaf-worker RoleConfigs of a PoolTopology.
func PoolFromTopology(topo route.PoolTopology) (middle RoleConfig, leaf RoleConfig) {
	return RoleConfigFromTier(route.PoolRoleMiddle, topo.Middle),
		RoleConfigFromTier(route.PoolRoleLeaf, topo.Leaf)
}

// RoleCapabilities is the typed form of a pool tier's capability names.
type RoleCapabilities struct {
	CodeMode bool `json:"code_mode,omitempty"`
	FanOut   bool `json:"fan_out,omitempty"`
	CodeOnly bool `json:"code_only,omitempty"`
	Tools    bool `json:"tools,omitempty"`
}

// ParseCapabilities decodes JSON capability names (such as "code_mode", "fan_out") into a typed capability set.
func ParseCapabilities(names []string) RoleCapabilities {
	var caps RoleCapabilities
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
func (c RoleCapabilities) AbilityPlans(runner route.Runner) []subagents.AbilityPlan {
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
func (c RoleCapabilities) ApplyToSpec(spec *subagents.LaunchSpec) {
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

// RoleRuntime holds the injected roster, pool topology, route resolver, and step executor shared across Go workflows.
type RoleRuntime struct {
	Base      subagents.LaunchSpec
	Roster    subagents.Roster
	AgentsDir string
	Pool      *route.PoolTopology
	Resolve   RouteResolver
	Exec      Executor
	Logger    *logx.Logger
}

// RoleCall describes one typed agent invocation executed through RoleRuntime.
type RoleCall struct {
	Key          string
	Config       RoleConfig
	Prompt       string
	SystemPrompt string
	Workdir      string
	Owns         []string
	ReadOnly     bool
	OutputSchema []byte
}

// EffectiveRoster returns rt.Roster or loads agents/*.md from rt.AgentsDir when Roster is empty.
func (rt RoleRuntime) EffectiveRoster() subagents.Roster {
	if len(rt.Roster) > 0 {
		return rt.Roster
	}
	return LoadRosterDir(rt.AgentsDir)
}

// ResolveConfig merges pool, roster, and overlay defaults into an RoleConfig bound to this runtime.
func (rt RoleRuntime) ResolveConfig(agentType string, role route.PoolRole, overlay route.Overlay) RoleConfig {
	return ResolveRoleConfig(rt.EffectiveRoster(), rt.Pool, agentType, role, route.Overlay{}, overlay)
}

// PrepareSpec resolves call.Config's route and runner options into a concrete subagents.LaunchSpec.
func (rt RoleRuntime) PrepareSpec(ctx context.Context, call RoleCall) (subagents.LaunchSpec, error) {
	cfg := call.Config
	if !cfg.Route.Valid() {
		return subagents.LaunchSpec{}, errors.New("workflow: invalid agent route overlay")
	}
	if !cfg.SupportsRunner(cfg.Route.Runner) {
		return subagents.LaunchSpec{}, fmt.Errorf("workflow: agent %q does not support runner %q", cfg.AgentType, cfg.Route.Runner)
	}
	spec := rt.Base
	spec.Workdir = cmp.Or(call.Workdir, spec.Workdir)
	spec.Prompt = call.Prompt
	spec.SystemPrompt = cmp.Or(call.SystemPrompt, spec.SystemPrompt, cfg.SystemPrompt)
	spec.OutputSchema = slices.Clone(call.OutputSchema)
	cfg.Roster.ApplyToLaunchSpec(&spec, subagents.RunModeDispatch, rt.EffectiveRoster(), cfg.Role != "" || len(call.OutputSchema) > 0)
	if len(spec.AllowedTools) == 0 && len(cfg.AllowedTools) > 0 {
		spec.AllowedTools = slices.Clone(cfg.AllowedTools)
	}
	if len(spec.DisallowedTools) == 0 && len(cfg.DisallowedTools) > 0 {
		spec.DisallowedTools = slices.Clone(cfg.DisallowedTools)
	}
	spec.MaxTurns = cmp.Or(spec.MaxTurns, cfg.MaxTurns)
	spec.ReadOnly = spec.ReadOnly || cfg.ReadOnly || call.ReadOnly
	resolved, err := rt.resolveCallRoute(ctx, cfg.Route)
	if err != nil {
		return spec, err
	}
	spec.Route = resolved
	cfg.Capabilities.ApplyToSpec(&spec)
	spec.AgentType = cmp.Or(strings.TrimSpace(cfg.AgentType), spec.AgentType, string(spec.Route.Agent))
	spec.Tools = spec.Tools || len(cfg.Uses) > 0 || len(call.Owns) > 0
	if trace, ok := TraceFromContext(ctx); ok && spec.Trace.Run == "" {
		spec.Trace = trace
	}
	spec.Trace = stageTrace(spec.Trace, cmp.Or(call.Key, spec.AgentType), nil)
	spec.Trace.Dispatch = dispatchID(spec.Route.Agent)
	return spec, nil
}

func (rt RoleRuntime) resolveCallRoute(ctx context.Context, ov route.Overlay) (route.Resolved, error) {
	if rt.Resolve != nil {
		if ov.Runner == "" && ov.Agent != route.AgentOpencode {
			ov.Runner = route.RunnerPi
		}
		resolved, err := rt.Resolve(ctx, ov)
		if err == nil && !resolved.Valid() {
			err = errors.New("workflow: route resolver returned an incomplete route")
		}
		return resolved, err
	}
	if !rt.Base.Route.Valid() {
		return route.Resolved{}, errors.New("workflow: agent dispatch requires a resolved launch route or resolver")
	}
	return rt.Base.Route, matchRoute(ov, rt.Base.Route)
}

// DispatchCall resolves call into a LaunchSpec, honors any context limiter, and invokes rt.Exec.
func (rt RoleRuntime) DispatchCall(ctx context.Context, call RoleCall) (subagents.Completion, error) {
	if rt.Exec == nil {
		return subagents.Completion{}, errors.New("workflow: agent dispatch requires an executor")
	}
	spec, err := rt.PrepareSpec(ctx, call)
	if err != nil {
		return subagents.Completion{}, err
	}
	if acquire := LimiterFromContext(ctx); acquire != nil {
		release, err := acquire(ctx)
		if err != nil {
			return subagents.Completion{}, err
		}
		defer release()
	}
	if emit := EventEmitterFromContext(ctx); emit != nil {
		if sse, ok := rt.Exec.(subagents.StreamStepExecutor); ok {
			key, model := cmp.Or(call.Key, spec.AgentType), spec.Route.DisplayModel()
			return sse.RunStepStream(ctx, spec, func(msg subagents.StreamMsg) {
				if msg.Kind == subagents.StreamText && msg.Text != "" {
					path, depth := NestingFromContext(ctx)
					emit(StreamEvent{
						Kind: EventStageDelta, Stage: key, AgentType: spec.AgentType,
						Runner: string(spec.Route.Runner), Model: model, Path: path, Depth: depth,
						Delta: msg.Text, At: msg.Timestamp,
					})
				}
			})
		}
	}
	return rt.Exec.RunStep(ctx, spec)
}
