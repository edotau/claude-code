package pick

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

func validEntry(e reach.ReachEntry) bool {
	return e.Agent.Valid() && e.Provider.Valid() && e.Profile.Valid() && e.Model.Valid() &&
		e.Wire.Valid() && e.Runner.Valid() && e.Exposure.Valid()
}

func matches(e reach.ReachEntry, pin table.Pin) bool {
	return (pin.Agent == "" || pin.Agent == e.Agent) &&
		(pin.Provider == "" || pin.Provider == e.Provider) &&
		(pin.Profile == "" || pin.Profile == e.Profile) &&
		(pin.Model == "" || pin.Model == e.Model) && matchesRunner(e.Runner, pin.Runner)
}

func matchesRunner(actual, requested route.Runner) bool {
	return requested == "" || requested == route.RunnerAuto || requested == actual
}

func (p *planner) health(e reach.ReachEntry) (string, string) {
	if !validEntry(e) {
		return "row", "inventory cell contains invalid coordinates, wire, concrete runner or exposure"
	}
	if p.ask.Direct && e.Exposure == reach.ExposureProxy {
		return "surface", "direct was requested, but this inventory cell is a proxy route"
	}
	login := e.Provider.Login(e.Profile)
	if gate, reason := p.inventoryHealth(e); gate != "" {
		return gate, reason
	}
	if available, until := p.quota.Available(login, e.Model, p.in.Now); !available {
		return "quota", "observed cooldown until " + until.Format(time.RFC3339Nano)
	}
	if n := p.slots.InFlight(login); n >= p.slots.Cap {
		return "slots", fmt.Sprintf("login %s has %d/%d slots in flight", login, n, p.slots.Cap)
	}
	return "", ""
}

func (p *planner) inventoryHealth(e reach.ReachEntry) (string, string) {
	login := e.Provider.Login(e.Profile)
	state := p.in.Inventory.Logins[login]
	if gate, reason := loginHealth(state, p.in.Now); gate != "" {
		return gate, reason
	}
	if gate, reason := observedHealth(state.Models[e.Model], p.in.Now); gate != "" {
		return gate, "model: " + reason
	}
	if gate, reason := observedHealth(state.Routes[e.RouteID()], p.in.Now); gate != "" {
		return gate, "route: " + reason
	}
	for _, model := range p.in.Inventory.Served[login] {
		if model.ID == e.Model && !model.Ready {
			return "unserved", fmt.Sprintf("model %q is listed but not ready (%s)", e.Model, model.State)
		}
	}
	return "", ""
}

func loginHealth(state reach.LoginState, now time.Time) (string, string) {
	switch state.Health {
	case reach.HealthNeedsLogin, reach.HealthExpired, reach.HealthError, reach.HealthUnconfigured:
		return "login", fmt.Sprintf("login %s is %s", state.Login, state.Health)
	}
	if !state.ExpiresAt.IsZero() && !state.ExpiresAt.After(now) {
		return "login", fmt.Sprintf("login %s expired at %s", state.Login, state.ExpiresAt.Format(time.RFC3339Nano))
	}
	return "", ""
}

func observedHealth(state reach.RouteState, now time.Time) (string, string) {
	if state.CooldownUntil.After(now) {
		return "held", fmt.Sprintf("%s; held until %s", state.Reason, state.CooldownUntil.Format(time.RFC3339Nano))
	}
	// An expired temporary hold is not a permanent unhealthy mark. Absent observations prove neither state.
	if state.CooldownUntil.IsZero() && !state.Healthy &&
		(!state.UpdatedAt.IsZero() || state.Reason != "" || state.StatusCode != 0) {
		return "available", fmt.Sprintf("unhealthy observation: %s (HTTP %d)", state.Reason, state.StatusCode)
	}
	return "", ""
}

func (p *planner) tierRank(e reach.ReachEntry) (int, route.Effort, bool) {
	for i, entry := range p.entries {
		pin := table.Pin{Agent: entry.Agent, Provider: entry.Provider, Model: p.canonical(entry.Model), Runner: entry.Runner}
		if matches(e, pin) {
			return i, entry.Effort, true
		}
	}
	if len(p.entries) != 0 {
		return 0, "", false
	}
	meta, ok := p.in.Catalog.Lookup(e.Model)
	return 0, "", ok && meta.Tier == p.ask.Tier
}

// Fallbacks can use other agents/providers for a model even when the primary table names only one provider.
func (p *planner) fallbackTierRank(e reach.ReachEntry) (int, route.Effort, bool) {
	if rank, effort, ok := p.tierRank(e); ok {
		return rank, effort, true
	}
	if e.Model == p.primary.Model {
		return len(p.entries), p.primary.Effort, true
	}
	meta, ok := p.in.Catalog.Lookup(e.Model)
	return len(p.entries), "", ok && meta.Tier == p.ask.Tier
}

func (p *planner) inPool(e reach.ReachEntry) bool {
	switch p.ask.Pool {
	case route.PoolAuto:
		return true
	case route.PoolDatabricks:
		return e.Provider == route.ProviderDatabricks
	case route.PoolNative:
		return slices.Contains([]route.ProviderID{route.ProviderAnthropic, route.ProviderOpenAI, route.ProviderGoogle}, e.Provider)
	case route.PoolHybrid:
		return slices.Contains([]route.AgentID{route.AgentOpencode, route.AgentCopilot}, e.Agent)
	case route.PoolClaude:
		provider := slices.Contains([]route.ProviderID{route.ProviderAnthropic, route.ProviderDatabricks}, e.Provider)
		return provider && p.family(e) == "claude"
	}
	return false
}

func (p *planner) family(e reach.ReachEntry) string {
	if meta, ok := p.in.Catalog.Lookup(e.Model); ok {
		return meta.Family
	}
	for _, model := range p.in.Inventory.Served[e.Provider.Login(e.Profile)] {
		if model.ID == e.Model && model.Family != "" {
			return model.Family
		}
	}
	if strings.HasPrefix(string(e.Model), "claude-") || strings.HasPrefix(string(e.Model), "databricks-claude-") {
		return "claude"
	}
	return ""
}

func resolve(c candidate, tier route.Tier) route.Resolved {
	e := c.entry
	surface := route.SurfaceDirect
	if e.Provider == route.ProviderDatabricks {
		surface = route.SurfaceServing
	} else if e.Runner == route.RunnerCLI || e.Runner == route.RunnerServe {
		surface = route.SurfaceCLI
	}
	if e.Exposure == reach.ExposureProxy {
		surface = route.SurfaceProxy
	}
	return route.Resolved{Agent: e.Agent, Provider: e.Provider, Profile: e.Profile,
		Login: e.Provider.Login(e.Profile), Model: e.Model, Wire: e.Wire, Runner: e.Runner,
		Surface: surface, Tier: tier, Effort: c.effort, Exposure: string(e.Exposure),
		ViaProxy: e.Exposure == reach.ExposureProxy, Direct: e.Exposure == reach.ExposureRealCredential,
	}
}

func (p *planner) explainMissing() {
	if p.primary.Model != "" {
		p.missing(p.primary, "requested route or agent pin")
	} else {
		for _, entry := range p.entries {
			pin := table.Pin{Agent: entry.Agent, Provider: entry.Provider, Model: p.canonical(entry.Model), Runner: entry.Runner}
			p.missing(pin, "tier/pool table entry")
		}
	}
	if p.ask.Fallback != route.FallbackNone {
		p.explainMissingFallbacks()
	}
	for _, unavailable := range p.in.Inventory.Unavailable {
		p.plan.Skipped = append(p.plan.Skipped, route.SkipReason{Agent: unavailable.Agent, Gate: "inventory",
			Reason: fmt.Sprintf("%s/%s/%s/%s: %s", unavailable.Agent, unavailable.Provider,
				unavailable.Profile, unavailable.Model, unavailable.Reason)})
	}
}

func (p *planner) explainMissingFallbacks() {
	pins := p.in.Table.Fallbacks(p.ask.Agent)
	if pin, ok := p.in.Table.Pin(p.ask.Agent); ok {
		pins = append(pins, pin)
	}
	if p.ask.Fallback != route.FallbackPin {
		pins = append(pins, p.in.Table.Pins()...)
	}
	for _, pin := range pins {
		pin.Model = p.canonical(pin.Model)
		p.missing(pin, "agent pin or record fallback")
	}
}

func (p *planner) missing(pin table.Pin, source string) {
	for _, entry := range p.in.Inventory.Entries {
		if matches(entry, pin) {
			return
		}
	}
	p.plan.Skipped = append(p.plan.Skipped, route.SkipReason{Agent: pin.Agent, Gate: "row",
		Reason: fmt.Sprintf("%s %s/%s/%s/%s (runner %s) has no cell in the closed inventory",
			source, pin.Agent, pin.Provider, pin.Profile, pin.Model, pin.Runner)})
}
