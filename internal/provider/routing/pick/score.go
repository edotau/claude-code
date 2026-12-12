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
	if p.in.Training != "" && e.Provider == route.ProviderMagnitude {
		return "training", "local compute reserved for active training (" + p.in.Training + ")"
	}
	login := e.Provider.Login(e.Profile)
	if gate, reason := p.inventoryHealth(e); gate != "" {
		return gate, reason
	}
	if gate, reason := p.quotaHealth(login, e); gate != "" {
		return gate, reason
	}
	if n := p.slots.InFlight(login); n >= p.slots.Cap {
		return "slots", fmt.Sprintf("login %s has %d/%d slots in flight", login, n, p.slots.Cap)
	}
	return "", ""
}

func (p *planner) quotaHealth(login route.LoginID, e reach.ReachEntry) (string, string) {
	if available, until := p.quota.Available(login, e.Model, p.in.Now); !available {
		return "quota", "observed cooldown until " + until.Format(time.RFC3339Nano)
	}
	if e.Provider.IsDatabricksWorkspace() &&
		!strings.HasPrefix(string(e.Model), "databricks-") &&
		!strings.HasPrefix(string(e.Model), "system.ai.") {
		for _, alt := range []route.ModelID{"databricks-" + e.Model, "system.ai." + e.Model} {
			if available, until := p.quota.Available(login, alt, p.in.Now); !available {
				return "quota", "observed cooldown until " + until.Format(time.RFC3339Nano)
			}
		}
	}
	return "", ""
}

func (p *planner) inventoryHealth(e reach.ReachEntry) (string, string) {
	login := e.Provider.Login(e.Profile)
	state := p.in.Inventory.Logins[login]
	if gate, reason := loginHealth(login, state, p.in.Now); gate != "" {
		return gate, reason
	}
	if gate, reason := modelObservedHealth(e, state, p.in.Now); gate != "" {
		return gate, "model: " + reason
	}
	if gate, reason := observedHealth(state.Routes[e.RouteID()], p.in.Now); gate != "" {
		return gate, "route: " + reason
	}
	return servedHealth(e, login, p.in.Inventory.Served)
}

func modelObservedHealth(e reach.ReachEntry, state reach.LoginState, now time.Time) (string, string) {
	if gate, reason := observedHealth(state.Models[e.Model], now); gate != "" {
		return gate, reason
	}
	if e.Provider.IsDatabricksWorkspace() &&
		!strings.HasPrefix(string(e.Model), "databricks-") &&
		!strings.HasPrefix(string(e.Model), "system.ai.") {
		for _, alt := range []route.ModelID{"databricks-" + e.Model, "system.ai." + e.Model} {
			if gate, reason := observedHealth(state.Models[alt], now); gate != "" {
				return gate, reason
			}
		}
	}
	return "", ""
}

func servedHealth(e reach.ReachEntry, login route.LoginID, served map[route.LoginID][]reach.ServedModel) (string, string) {
	listing, listed := served[login]
	if !listed {
		return "", ""
	}
	readyCount := 0
	var notReady *reach.ServedModel
	for i := range listing {
		m := listing[i]
		if m.Ready {
			readyCount++
		}
		if !servedMatches(e.Provider, m.ID, e.Model) && m.Served != e.Model {
			continue
		}
		if !m.Chat() {
			return "unserved", fmt.Sprintf("model %q is listed with task %q, which is not a chat endpoint", e.Model, m.Task)
		}
		if m.Ready {
			return "", ""
		}
		if notReady == nil {
			notReady = &listing[i]
		}
	}
	if notReady != nil {
		return "unserved", fmt.Sprintf("model %q is listed but not ready (%s)", e.Model, notReady.State)
	}
	if readyCount == 0 {
		return "unserved", fmt.Sprintf("login %s has zero ready models", login)
	}
	return "unserved", fmt.Sprintf("model %q is not listed on %s", e.Model, login)
}

func servedMatches(provider route.ProviderID, servedID, model route.ModelID) bool {
	if servedID == model {
		return true
	}
	if !provider.IsDatabricksWorkspace() {
		return false
	}
	plain := strings.TrimPrefix(strings.TrimPrefix(string(servedID), "databricks-"), "system.ai.")
	return plain == string(model)
}

func hasReadyServed(provider route.ProviderID, listing []reach.ServedModel, model route.ModelID) bool {
	for _, m := range listing {
		if m.Ready && (servedMatches(provider, m.ID, model) || m.Served == model) {
			return true
		}
	}
	return false
}

// readiness ranks proven-ready logins (0) ahead of unprobed/cold logins (1).
func (p *planner) readiness(e reach.ReachEntry) int {
	login := e.Provider.Login(e.Profile)
	state := p.in.Inventory.Logins[login]
	if e.Verified || state.Health == reach.HealthOK || hasReadyServed(e.Provider, p.in.Inventory.Served[login], e.Model) {
		return 0
	}
	return 1
}

func loginHealth(login route.LoginID, state reach.LoginState, now time.Time) (string, string) {
	id := state.Login
	if id == "" {
		id = login
	}
	switch {
	case state.Health == "", state.Health == reach.HealthOK, state.Health == reach.HealthUnknown:
	// A login error mark ends with inventory's condemn hold, so the login is tried again without a manual check.
	case state.Health == reach.HealthError && now.Sub(state.UpdatedAt) >= reach.CondemnHold:
	default:
		return "login", fmt.Sprintf("login %s is %s", id, state.Health)
	}
	if !state.ExpiresAt.IsZero() && !state.ExpiresAt.After(now) {
		return "login", fmt.Sprintf("login %s expired at %s", id, state.ExpiresAt.Format(time.RFC3339Nano))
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
		pin := table.Pin{
			Agent: entry.Agent, Provider: entry.Provider, Profile: entry.Profile,
			Model: p.canonical(entry.Model), Runner: entry.Runner,
		}
		if d, ok := p.defaultRunner(e.Agent, e.Provider, pin.Model); ok && pin.Runner != "" {
			pin.Runner = d // the tier row's place belongs to the cell's default runner
		}
		if matches(e, pin) {
			return i, entry.Effort, true
		}
	}
	for i, entry := range p.entries {
		pin := table.Pin{Agent: entry.Agent, Provider: entry.Provider, Model: p.canonical(entry.Model)}
		if matches(e, pin) {
			return len(p.entries) + i, entry.Effort, true
		}
	}
	meta, ok := p.in.Catalog.Lookup(e.Model)
	return 2 * len(p.entries), "", ok && meta.Tier == p.ask.Tier
}

// Fallbacks can use other agents/providers for a model even when the primary table names only one provider.
func (p *planner) fallbackTierRank(e reach.ReachEntry) (int, route.Effort, bool) {
	if rank, effort, ok := p.tierRank(e); ok {
		return rank, effort, true
	}
	if e.Model == p.primary.Model || (len(p.plan.Hops) > 0 && e.Model == p.plan.Hops[0].Route.Model) {
		return 2*len(p.entries) + 1, p.primary.Effort, true
	}
	return 0, "", false
}

func (p *planner) poolEntries() []table.TierEntry {
	raw := p.in.Table.Entries(p.ask.Tier, p.ask.Pool)
	if p.ask.Pool == route.PoolAuto || len(raw) == 0 {
		return raw
	}
	var filtered []table.TierEntry
	for _, entry := range raw {
		pin := table.Pin{Agent: entry.Agent, Provider: entry.Provider, Model: p.canonical(entry.Model)}
		if p.pinInPool(pin) {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func (p *planner) pinInPool(pin table.Pin) bool {
	return p.coordsInPool(pin.Agent, pin.Provider, "", pin.Model)
}

func (p *planner) inPool(e reach.ReachEntry) bool {
	return p.coordsInPool(e.Agent, e.Provider, e.Profile, e.Model)
}

func (p *planner) coordsInPool(
	agent route.AgentID, provider route.ProviderID, profile route.ProfileID, model route.ModelID,
) bool {
	switch p.ask.Pool {
	case route.PoolAuto:
		if provider == route.ProviderAIGateway {
			return p.in.Overlay.Provider == route.ProviderAIGateway || p.in.Overlay.Profile != "" ||
				(agent == route.AgentGemini && p.modelFamily(provider, profile, model) == "gemini")
		}
		return true
	case route.PoolDatabricks:
		if provider == route.ProviderAIGateway {
			return agent == route.AgentGemini && p.modelFamily(provider, profile, model) == "gemini"
		}
		return provider == route.ProviderDatabricks
	case route.PoolAIGateway:
		return provider == route.ProviderAIGateway
	case route.PoolNative:
		return slices.Contains([]route.ProviderID{route.ProviderAnthropic, route.ProviderOpenAI, route.ProviderGoogle}, provider)
	case route.PoolHybrid:
		okAgent := slices.Contains([]route.AgentID{route.AgentOpencode, route.AgentCopilot}, agent)
		okProv := provider == "" || provider == route.ProviderDatabricks ||
			provider == route.ProviderGitHub || provider == route.ProviderMagnitude
		return okAgent && okProv
	case route.PoolClaude:
		ok := slices.Contains([]route.ProviderID{route.ProviderAnthropic, route.ProviderDatabricks}, provider)
		return ok && p.modelFamily(provider, profile, model) == "claude"
	case route.PoolManual:
		return true
	}
	return false
}

func (p *planner) modelFamily(provider route.ProviderID, profile route.ProfileID, model route.ModelID) string {
	if meta, ok := p.in.Catalog.Lookup(model); ok {
		return meta.Family
	}
	if provider != "" && profile != "" {
		for _, sm := range p.in.Inventory.Served[provider.Login(profile)] {
			if servedMatches(provider, sm.ID, model) && sm.Family != "" {
				return sm.Family
			}
		}
	}
	plain := strings.TrimPrefix(strings.TrimPrefix(string(model), "databricks-"), "system.ai.")
	switch {
	case strings.HasPrefix(plain, "claude-"):
		return "claude"
	case strings.HasPrefix(plain, "gemini-"):
		return "gemini"
	}
	return ""
}

// isAIGatewayEndpoint identifies AI Gateway routes by endpoint or listing shape, independent of profile naming.
func (p *planner) isAIGatewayEndpoint(e reach.ReachEntry) bool {
	if e.Provider == route.ProviderAIGateway {
		return true
	}
	login := e.Provider.Login(e.Profile)
	if strings.Contains(strings.ToLower(p.in.Inventory.Logins[login].HostURL), "/ai-gateway") {
		return true
	}
	return e.Provider == route.ProviderDatabricks && isGatewayListing(p.in.Inventory.Served[login])
}

// endpointOrder places Google CLI sign-in ahead of Google API keys, non-gateway providers next, and AI Gateway last.
func (p *planner) endpointOrder(e reach.ReachEntry) int {
	if p.isAIGatewayEndpoint(e) {
		return 3
	}
	if e.Provider == route.ProviderGoogle {
		st := p.in.Inventory.Logins[e.Provider.Login(e.Profile)]
		if st.Auth == reach.AuthCLI || (st.Auth == "" && e.Exposure != reach.ExposureProxy) {
			return 0
		}
		return 1
	}
	return 2
}

func resolve(c candidate, tier route.Tier) route.Resolved {
	e := c.entry
	surface := route.SurfaceDirect
	if e.Provider == route.ProviderDatabricks {
		surface = route.SurfaceServing
	} else if e.Provider == route.ProviderAIGateway {
		surface = route.SurfaceGateway
	} else if e.Runner == route.RunnerCLI || e.Runner == route.RunnerServe {
		surface = route.SurfaceCLI
	}
	if e.Exposure == reach.ExposureProxy {
		surface = route.SurfaceProxy
	}
	r := route.Resolved{Agent: e.Agent, Provider: e.Provider, Profile: e.Profile,
		Login: e.Provider.Login(e.Profile), Model: e.Model, Wire: e.Wire, Runner: e.Runner,
		Surface: surface, Tier: tier, Effort: c.effort, Exposure: string(e.Exposure),
		ViaProxy: e.Exposure == reach.ExposureProxy, Direct: e.Exposure == reach.ExposureRealCredential,
	}
	r.Served = route.ModelID(r.DisplayModel())
	return r
}

func (p *planner) explainMissing() {
	if p.primary.Model != "" {
		p.missing(p.primary, "requested route or agent pin")
	} else {
		for _, entry := range p.entries {
			pin := table.Pin{
				Agent: entry.Agent, Provider: entry.Provider, Profile: entry.Profile,
				Model: p.canonical(entry.Model), Runner: entry.Runner,
			}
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
	o := p.in.Overlay
	for _, pin := range pins {
		pin.Model = p.canonical(pin.Model)
		if (o.Provider != "" && pin.Provider != o.Provider) || (p.poolLocked() && !p.pinInPool(pin)) {
			continue
		}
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
