package pick

import (
	"cmp"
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
		e.Wire.Valid() && e.Runner.Valid() && e.Exposure.Valid() &&
		(e.Auth == "" || e.Auth.Valid()) && (e.Surface == "" || e.Surface.Valid())
}

func matchesProvider(entryProv route.ProviderID, entrySurf route.Surface, askedProv route.ProviderID) bool {
	if askedProv == "" || entryProv == askedProv {
		return true
	}
	return askedProv == route.ProviderAIGateway &&
		entryProv == route.ProviderDatabricks &&
		entrySurf == route.SurfaceGateway
}

func matchesRunner(actual, requested route.Runner) bool {
	return requested == "" || requested == route.RunnerAuto || requested == actual
}

func (p *planner) entryAuth(e reach.ReachEntry) reach.AuthKind {
	return cmp.Or(e.Auth, p.in.Inventory.Logins[e.Provider.Login(e.Profile)].Auth)
}

func (p *planner) entrySurface(e reach.ReachEntry) route.Surface {
	if e.Surface == route.SurfaceGateway || e.Provider == route.ProviderAIGateway {
		return route.SurfaceGateway
	}
	if e.Surface == route.SurfaceServing {
		return route.SurfaceServing
	}
	if p.isAIGatewayEndpoint(e) {
		return route.SurfaceGateway
	}
	if e.Provider == route.ProviderDatabricks {
		return route.SurfaceServing
	}
	return e.Surface
}

func (p *planner) hasKnownAuth() bool {
	for _, e := range p.in.Inventory.Entries {
		if e.Auth != "" {
			return true
		}
	}
	for _, st := range p.in.Inventory.Logins {
		if st.Auth != "" {
			return true
		}
	}
	return false
}

func (p *planner) authMatches(kind reach.AuthKind, mode route.AuthMode) bool {
	if mode == "" {
		return true
	}
	if kind == "" && !p.hasKnownAuth() {
		return true
	}
	return mode.MatchesKind(string(kind))
}

func (p *planner) matchesOverlayFilters(e reach.ReachEntry) bool {
	if p.ask.Surface != "" && p.entrySurface(e) != p.ask.Surface {
		return false
	}
	if p.ask.Auth != "" && !p.authMatches(p.entryAuth(e), p.ask.Auth) {
		return false
	}
	return true
}

func (p *planner) matches(e reach.ReachEntry, pin table.Pin) bool {
	return (pin.Agent == "" || pin.Agent == e.Agent) &&
		matchesProvider(e.Provider, p.entrySurface(e), pin.Provider) &&
		(pin.Profile == "" || pin.Profile == e.Profile) &&
		(pin.Model == "" || pin.Model == e.Model) &&
		matchesRunner(e.Runner, pin.Runner) &&
		p.matchesOverlayFilters(e)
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
	auth, surf := p.entryAuth(e), p.entrySurface(e)
	if available, until := p.quota.AvailableSurface(login, auth, surf, e.Model, p.in.Now); !available {
		return "quota", "observed cooldown until " + until.Format(time.RFC3339Nano)
	}
	for _, alt := range dbxPrefixedModels(e.Provider, surf, e.Model) {
		if available, until := p.quota.AvailableSurface(login, auth, surf, alt, p.in.Now); !available {
			return "quota", "observed cooldown until " + until.Format(time.RFC3339Nano)
		}
	}
	return "", ""
}

func dbxPrefixedModels(provider route.ProviderID, surf route.Surface, model route.ModelID) []route.ModelID {
	if !provider.IsDatabricksWorkspace() ||
		strings.HasPrefix(string(model), "databricks-") ||
		strings.HasPrefix(string(model), "system.ai.") {
		return nil
	}
	switch surf {
	case route.SurfaceGateway:
		return []route.ModelID{"system.ai." + model}
	case route.SurfaceServing:
		return []route.ModelID{"databricks-" + model}
	default:
		return []route.ModelID{"databricks-" + model, "system.ai." + model}
	}
}

func (p *planner) inventoryHealth(e reach.ReachEntry) (string, string) {
	login := e.Provider.Login(e.Profile)
	state := p.in.Inventory.Logins[login]
	if gate, reason := loginHealth(login, state, p.in.Now); gate != "" {
		return gate, reason
	}
	if gate, reason := modelObservedHealth(e, p.entrySurface(e), state, p.in.Now); gate != "" {
		return gate, "model: " + reason
	}
	if gate, reason := observedHealth(state.Routes[e.RouteID()], p.in.Now); gate != "" {
		return gate, "route: " + reason
	}
	return servedHealth(e, login, p.in.Inventory.Served)
}

func modelObservedHealth(e reach.ReachEntry, surf route.Surface, state reach.LoginState, now time.Time) (string, string) {
	if gate, reason := observedHealth(state.Models[e.Model], now); gate != "" {
		return gate, reason
	}
	for _, alt := range dbxPrefixedModels(e.Provider, surf, e.Model) {
		if gate, reason := observedHealth(state.Models[alt], now); gate != "" {
			return gate, reason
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
		if p.matches(e, pin) {
			return i, entry.Effort, true
		}
	}
	for i, entry := range p.entries {
		pin := table.Pin{Agent: entry.Agent, Provider: entry.Provider, Model: p.canonical(entry.Model)}
		if p.matches(e, pin) {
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
	if p.ask.Pool == route.PoolAuto || p.ask.Pool == route.PoolDatabricks || len(raw) == 0 {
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

// A databricks-pool table row on another provider (e.g. Google) admits only the cell it names (owner, 2026-12-13).
func (p *planner) namedPoolRow(e reach.ReachEntry) bool {
	for _, entry := range p.entries {
		pin := table.Pin{Agent: entry.Agent, Provider: entry.Provider, Profile: entry.Profile,
			Model: p.canonical(entry.Model), Runner: entry.Runner}
		if !pin.Provider.IsDatabricksWorkspace() && p.matches(e, pin) {
			return true
		}
	}
	return false
}

func (p *planner) gatewayExplicit() bool {
	return p.in.Overlay.Provider == route.ProviderAIGateway || p.ask.Surface == route.SurfaceGateway
}

func (p *planner) pinInPool(pin table.Pin) bool {
	switch p.ask.Pool {
	case route.PoolAuto, route.PoolManual:
		return true
	case route.PoolDatabricks:
		return pin.Provider.IsDatabricksWorkspace()
	case route.PoolAIGateway:
		return pin.Provider == route.ProviderAIGateway || pin.Provider == route.ProviderDatabricks
	case route.PoolNative:
		return slices.Contains([]route.ProviderID{
			route.ProviderAnthropic, route.ProviderOpenAI, route.ProviderGoogle,
		}, pin.Provider)
	case route.PoolHybrid:
		okAgent := slices.Contains([]route.AgentID{route.AgentOpencode, route.AgentCopilot}, pin.Agent)
		okProv := pin.Provider == "" || pin.Provider == route.ProviderDatabricks ||
			pin.Provider == route.ProviderGitHub || pin.Provider == route.ProviderMagnitude
		return okAgent && okProv
	case route.PoolClaude:
		ok := slices.Contains([]route.ProviderID{route.ProviderAnthropic, route.ProviderDatabricks}, pin.Provider)
		return ok && p.modelFamily(pin.Provider, pin.Profile, pin.Model) == "claude"
	}
	return false
}

func (p *planner) inPool(e reach.ReachEntry) bool {
	isGW := p.isAIGatewayEndpoint(e)
	surf := p.entrySurface(e)
	switch p.ask.Pool {
	case route.PoolAuto:
		if isGW {
			return p.gatewayExplicit() || p.in.Overlay.Profile != "" ||
				(e.Agent == route.AgentGemini && p.modelFamily(e.Provider, e.Profile, e.Model) == "gemini")
		}
		return true
	case route.PoolDatabricks:
		return e.Provider.IsDatabricksWorkspace() || p.namedPoolRow(e)
	case route.PoolAIGateway:
		return isGW && (e.Provider == route.ProviderAIGateway ||
			(e.Provider == route.ProviderDatabricks && surf == route.SurfaceGateway))
	case route.PoolNative:
		return !isGW && slices.Contains([]route.ProviderID{
			route.ProviderAnthropic, route.ProviderOpenAI, route.ProviderGoogle,
		}, e.Provider)
	case route.PoolHybrid:
		if isGW && !p.gatewayExplicit() {
			return false
		}
		okAgent := slices.Contains([]route.AgentID{route.AgentOpencode, route.AgentCopilot}, e.Agent)
		okProv := e.Provider == "" || e.Provider == route.ProviderDatabricks ||
			e.Provider == route.ProviderGitHub || e.Provider == route.ProviderMagnitude ||
			(p.gatewayExplicit() && e.Provider == route.ProviderAIGateway)
		return okAgent && okProv
	case route.PoolClaude:
		if isGW && !p.gatewayExplicit() {
			return false
		}
		ok := e.Provider == route.ProviderAnthropic || e.Provider == route.ProviderDatabricks ||
			(p.gatewayExplicit() && e.Provider == route.ProviderAIGateway)
		return ok && p.modelFamily(e.Provider, e.Profile, e.Model) == "claude"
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

// isAIGatewayEndpoint identifies AI Gateway routes by surface, endpoint or listing shape.
func (p *planner) isAIGatewayEndpoint(e reach.ReachEntry) bool {
	if e.Surface == route.SurfaceGateway || e.Provider == route.ProviderAIGateway {
		return true
	}
	if e.Surface == route.SurfaceServing {
		return false
	}
	login := e.Provider.Login(e.Profile)
	if strings.Contains(strings.ToLower(p.in.Inventory.Logins[login].HostURL), "/ai-gateway") {
		return true
	}
	return e.Surface == "" && e.Provider == route.ProviderDatabricks && isGatewayListing(p.in.Inventory.Served[login])
}

// endpointOrder places Google CLI sign-in ahead of Google API keys, non-gateway surfaces next, and AI Gateway last.
func (p *planner) endpointOrder(e reach.ReachEntry) int {
	if p.isAIGatewayEndpoint(e) {
		return 3
	}
	if e.Provider == route.ProviderGoogle {
		auth := p.entryAuth(e)
		if auth == reach.AuthCLI || (auth == "" && e.Exposure != reach.ExposureProxy) {
			return 0
		}
		return 1
	}
	return 2
}

func (p *planner) resolve(c candidate, tier route.Tier) route.Resolved {
	e := c.entry
	surface := route.SurfaceDirect
	switch {
	case e.Surface == route.SurfaceGateway || e.Provider == route.ProviderAIGateway || p.isAIGatewayEndpoint(e):
		surface = route.SurfaceGateway
	case e.Surface == route.SurfaceServing:
		surface = route.SurfaceServing
	default:
		if e.Provider == route.ProviderDatabricks {
			surface = route.SurfaceServing
		} else if e.Runner == route.RunnerCLI || e.Runner == route.RunnerServe {
			surface = route.SurfaceCLI
		}
		if e.Exposure == reach.ExposureProxy {
			surface = route.SurfaceProxy
		}
	}
	r := route.Resolved{Agent: e.Agent, Provider: e.Provider, Profile: e.Profile,
		Login: e.Provider.Login(e.Profile), Auth: string(p.entryAuth(e)), Model: e.Model,
		Wire: e.Wire, Runner: e.Runner, Surface: surface, Tier: tier, Effort: c.effort,
		Exposure: string(e.Exposure), ViaProxy: e.Exposure == reach.ExposureProxy,
		Direct: e.Exposure == reach.ExposureRealCredential,
	}
	r.Served = route.ModelID(r.DisplayModel())
	if meta, ok := p.in.Catalog.Lookup(p.canonical(e.Model)); ok {
		r.ContextWindow, r.MaxOutput = meta.ContextWindow, meta.MaxOutput
	}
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
	if p.ask.Fallback != route.FallbackNone && p.ask.Fallback != route.FallbackPool {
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
		if (o.Provider != "" && !matchesProvider(pin.Provider, route.SurfaceGateway, o.Provider)) ||
			(p.poolLocked() && !p.pinInPool(pin)) {
			continue
		}
		p.missing(pin, "agent pin or record fallback")
	}
}

func (p *planner) missing(pin table.Pin, source string) {
	for _, entry := range p.in.Inventory.Entries {
		if p.matches(entry, pin) {
			return
		}
	}
	p.plan.Skipped = append(p.plan.Skipped, route.SkipReason{Agent: pin.Agent, Gate: "row",
		Reason: fmt.Sprintf("%s %s/%s/%s/%s (runner %s) has no cell in the closed inventory",
			source, pin.Agent, pin.Provider, pin.Profile, pin.Model, pin.Runner)})
}
