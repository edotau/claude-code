// Package pick exposes the one planning entry for both gateway previews and dispatch execution.
package pick

import (
	"cmp"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/provider/routing/classify"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/slots"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

// Input contains frozen planning facts; optional Jev runs first into ClassifiedTier, and Refresh runs before Plan.
type Input struct {
	Overlay        route.Overlay
	ClassifiedTier route.Tier // optional classifier tier; unlike Overlay.Tier it never drops an agent pin
	Session        string     // the caller's session; equally good logins of a named model are then picked by it, not by load
	Task           string
	Inventory      reach.Inventory
	Catalog        *models.Catalog
	Table          *table.Table
	Quota          *quota.Tracker
	Slots          *slots.Manager
	Training       string // non-empty description of active local GPU/MPS training; skips local magnitude routes
	Now            time.Time
}

type planner struct {
	in      Input
	plan    route.RoutePlan
	ask     route.Overlay
	primary table.Pin
	pinned  bool
	entries []table.TierEntry
	quota   quota.Snapshot
	slots   slots.Snapshot
	last    reach.ReachEntry                // the most recently admitted hop's entry; seeds host pairing for later ordering
	spelled map[route.ModelID]route.ModelID // a provider's own spelling of a served model -> the inventory's id; lazy
}

type candidate struct {
	entry         reach.ReachEntry
	effort        route.Effort
	rank          int
	group         int
	readiness     int
	endpointOrder int
	offRunner     int // 1 when the cell has a default runner and this is another one; it then sorts after its twin
	role          route.HopRole
	source        string
}

// Plan does no I/O, clock reads, slot acquisition or rotation writes. Dispatch walks Hops without re-resolving.
func Plan(in Input) (route.RoutePlan, error) {
	p := newPlanner(in)
	if err := p.prepare(); err != nil {
		p.plan.Reason = err.Error()
		return p.plan, err
	}
	p.explainMissing()
	primary, rest := p.collect()
	ordered := p.order(primary)
	if len(ordered) != 0 {
		p.admit(ordered[0])
		rest = append(ordered[1:], rest...)
	}
	p.fallbacks(rest)
	if len(p.plan.Hops) == 0 {
		p.plan.Reason = p.emptyReason()
	}
	return p.plan, nil
}

func newPlanner(in Input) *planner {
	request := in.Overlay
	request.Env = maps.Clone(request.Env)
	return &planner{
		in: in, ask: request, quota: in.Quota.Snapshot(), slots: in.Slots.Snapshot(),
		plan: route.RoutePlan{Schema: 1, Request: route.RouteRequest{Overlay: request, Task: in.Task},
			Hops: []route.Hop{}, DecidedAt: in.Now},
	}
}

func (p *planner) prepare() error {
	if p.ask.Account != "" {
		p.ask.Account = route.Account(p.ask.Account).Normalize()
	}
	if p.ask.Model != "" {
		p.ask.Model = p.ask.Model.Normalize()
		if err := models.ValidatePlainModelID(string(p.ask.Model)); err != nil {
			return err
		}
		if p.ask.Surface == "" && strings.HasPrefix(string(p.ask.Model), "system.ai.") {
			p.ask.Surface = route.SurfaceGateway
		}
		p.ask.Model = p.canonical(p.ask.Model)
	}
	if !p.ask.Valid() {
		return errors.New("routing request contains an invalid agent, provider, profile, runner, tier, effort or pool")
	}
	if p.in.Now.IsZero() {
		return errors.New("routing requires an explicit snapshot time (Input.Now)")
	}
	if p.ask.Fallback == "" {
		p.ask.Fallback = p.in.Table.DefaultFallback()
	}
	if p.ask.Pool == "" {
		p.ask.Pool = p.defaultPool()
	}
	if p.ask.Tier == "" {
		p.ask.Tier = cmp.Or(p.in.ClassifiedTier, classify.FastHeuristic(p.in.Task))
	}
	p.primary, p.pinned = p.primaryPin()
	p.entries = p.poolEntries()
	if p.ask.Model != "" {
		p.primary.Model = p.ask.Model
		if err := p.validateRequestedModel(); err != nil {
			return err
		}
	}
	return nil
}

func (p *planner) defaultPool() route.Pool {
	switch p.in.Overlay.Provider {
	case "":
		return p.in.Table.DefaultPool()
	case route.ProviderDatabricks:
		return route.PoolDatabricks
	case route.ProviderAIGateway:
		return route.PoolAIGateway
	case route.ProviderAnthropic, route.ProviderOpenAI, route.ProviderGoogle:
		return route.PoolNative
	default:
		return route.PoolAuto
	}
}

// poolLocked reports whether the request or a Databricks table default strictly restricts candidates to p.ask.Pool.
func (p *planner) poolLocked() bool {
	o := p.in.Overlay
	if o.Pool != "" {
		return o.Pool != route.PoolAuto
	}
	// An auth or account selector names its own route, as --provider does, so the default pool does not lock it out.
	return o.Provider == "" && o.Auth == "" && o.Account == "" &&
		(p.ask.Pool == route.PoolDatabricks || p.ask.Pool == route.PoolAIGateway)
}

func (p *planner) primaryPin() (table.Pin, bool) {
	o := p.in.Overlay
	pin, pinned := p.in.Table.Pin(o.Agent)
	// Explicit tier/pool requests select rotation rather than silently keeping a pinned model.
	if o.Tier != "" || o.Pool != "" {
		pin, pinned = table.Pin{}, false
	}
	// Switching providers or surfaces drops an incompatible or serving-only agent pin.
	if pinned && !p.pinCompatibleWithOverlay(pin) {
		pin, pinned = table.Pin{}, false
	}
	// Auth, account or gateway filters can switch to a sibling profile on the pinned provider (e.g. ultra -> api).
	if pinned && (o.Auth != "" || o.Account != "" || p.ask.Surface != "" || o.Provider == route.ProviderAIGateway) &&
		o.Profile == "" && pin.Profile != "" && !p.hasProfileCell(pin.Agent, cmp.Or(o.Provider, pin.Provider), pin.Profile) {
		pin.Profile = ""
	}
	// Google falls back from agy CLI sign-in to configured Google API accounts when agy is held or unconfigured.
	if pinned && pin.Provider == route.ProviderGoogle && o.Profile == "" && pin.Profile != "" &&
		!p.hasHealthyProfileCell(pin.Agent, pin.Provider, pin.Profile) {
		pin.Profile = ""
	}
	if pinned && p.poolLocked() && !p.pinInPool(pin) {
		pin, pinned = table.Pin{}, false
	}
	// An explicit --model change drops the pin's old runner so the new model's defaultRunner or open cell wins.
	if pinned && p.ask.Model != "" && o.Runner == "" && p.ask.Model != p.canonical(pin.Model) {
		pin.Runner = ""
	}
	pin = p.overlayPin(pin)
	if d, ok := p.defaultRunner(pin.Agent, pin.Provider, pin.Model); ok {
		pin.Runner = d // a verified cell's default stands in for the pin's runner when the request names none
	}
	return pin, pinned
}

func (p *planner) pinCompatibleWithOverlay(pin table.Pin) bool {
	o := p.in.Overlay
	effSurf := p.ask.Surface
	if o.Provider == route.ProviderAIGateway && effSurf == "" {
		effSurf = route.SurfaceGateway
	}
	if o.Provider != "" && !matchesProvider(pin.Provider, effSurf, o.Provider) {
		return false
	}
	if (o.Auth != "" || o.Account != "" || p.ask.Surface != "") && o.Provider == "" && o.Profile == "" &&
		!p.hasProviderCell(pin.Agent, pin.Provider) {
		return false
	}
	if effSurf == route.SurfaceGateway || p.ask.Pool == route.PoolAIGateway {
		check := table.Pin{Agent: pin.Agent, Provider: pin.Provider, Model: p.canonical(pin.Model)}
		if p.ask.Model != "" {
			check.Model = p.ask.Model
		}
		return p.hasGatewayCell(check)
	}
	return true
}

func (p *planner) hasGatewayCell(pin table.Pin) bool {
	for _, entry := range p.in.Inventory.Entries {
		if p.isAIGatewayEndpoint(entry) && p.matches(entry, pin) {
			return true
		}
	}
	return false
}

// defaultRunner is the cell's verified default runner; none when the request names a runner or the cell has no row.
func (p *planner) defaultRunner(agent route.AgentID, provider route.ProviderID, model route.ModelID) (route.Runner, bool) {
	if p.in.Overlay.Runner != "" || model == "" {
		return "", false
	}
	meta, _ := p.in.Catalog.Lookup(model)
	return p.in.Table.RunnerDefault(agent, provider, meta.Family)
}

func (p *planner) overlayPin(pin table.Pin) table.Pin {
	o := p.in.Overlay
	if o.Agent != "" {
		pin.Agent = o.Agent
	}
	if o.Provider != "" {
		pin.Provider = o.Provider
	}
	if o.Profile != "" {
		pin.Profile = o.Profile
	}
	if o.Model != "" {
		pin.Model = o.Model
	}
	if o.Runner != "" {
		pin.Runner = o.Runner
	}
	if o.Effort != "" {
		pin.Effort = o.Effort
	}
	pin.Model = p.canonical(pin.Model)
	return pin
}

// canonical maps a catalog alias, or a provider's own spelling of a served model, to the id the inventory uses.
func (p *planner) canonical(id route.ModelID) route.ModelID {
	if resolved, ok := p.in.Catalog.Canonical(string(id)); ok {
		if base, trimmed := strings.CutSuffix(string(resolved), "-high"); trimmed &&
			strings.HasPrefix(base, "gemini-") && !p.hasInventoryModel(resolved) {
			if p.hasInventoryModel(route.ModelID(base)) {
				return route.ModelID(base)
			}
		}
		return resolved
	}
	if p.spelled == nil {
		p.spelled = map[route.ModelID]route.ModelID{}
		for _, listing := range p.in.Inventory.Served {
			for _, m := range listing {
				plain := route.ModelID(strings.TrimPrefix(strings.TrimPrefix(string(m.ID), "databricks-"), "system.ai."))
				p.spelled[m.ID] = plain
				if m.Served != "" {
					p.spelled[m.Served] = plain
				}
			}
		}
	}
	if plain, ok := p.spelled[id]; ok {
		return plain
	}
	// An unlisted databricks- or system.ai. spelling is its catalog id; versionless claude-opus maps to opus.
	plain := strings.TrimPrefix(strings.TrimPrefix(string(id), "databricks-"), "system.ai.")
	for _, name := range []string{plain, strings.TrimPrefix(plain, "claude-")} {
		if resolved, ok := p.in.Catalog.Canonical(name); ok {
			return resolved
		}
	}
	if mapped, ok := p.canonicalGemini(plain); ok {
		return mapped
	}
	return id
}

// canonicalGemini maps Google's dotted/preview Gemini ids (e.g. gemini-3.8-flash, gemini-3.1-flash-lite-preview)
// back to the hyphenated inventory or catalog id served by Databricks and AI Gateway.
func (p *planner) canonicalGemini(plain string) (route.ModelID, bool) {
	if !strings.HasPrefix(plain, "gemini-") {
		return "", false
	}
	dashed := dashGeminiVersion(plain)
	candidates := []string{dashed}
	for _, suffix := range []string{"-preview", "-high"} {
		if base, ok := strings.CutSuffix(dashed, suffix); ok {
			candidates = append(candidates, base)
		}
	}
	for _, name := range candidates {
		if name == plain {
			continue
		}
		if resolved, ok := p.spelled[route.ModelID(name)]; ok {
			return resolved, true
		}
		if resolved, ok := p.in.Catalog.Canonical(name); ok {
			return resolved, true
		}
		if p.hasInventoryModel(route.ModelID(name)) {
			return route.ModelID(name), true
		}
	}
	return "", false
}

func (p *planner) hasInventoryModel(id route.ModelID) bool {
	for _, entry := range p.in.Inventory.Entries {
		if entry.Model == id {
			return true
		}
	}
	return false
}

func dashGeminiVersion(s string) string {
	b := []byte(s)
	for i := 1; i+1 < len(b); i++ {
		if b[i] == '.' && b[i-1] >= '0' && b[i-1] <= '9' && b[i+1] >= '0' && b[i+1] <= '9' {
			b[i] = '-'
		}
	}
	return string(b)
}

func (p *planner) validateRequestedModel() error {
	var served []route.ModelID
	o := p.in.Overlay
	scope := table.Pin{Agent: o.Agent, Provider: o.Provider, Profile: o.Profile, Runner: o.Runner}
	if p.ask.Fallback == route.FallbackAgents || p.ask.Fallback == route.FallbackAll {
		scope.Agent = ""
	}
	if p.ask.Fallback == route.FallbackAll {
		scope.Profile = ""
	}
	for _, entry := range p.in.Inventory.Entries {
		if !validEntry(entry) || !p.matches(entry, scope) ||
			((p.poolLocked() || p.isAIGatewayEndpoint(entry)) && !p.inPool(entry)) {
			continue
		}
		served = append(served, entry.Model)
		if entry.Model == p.ask.Model {
			return nil
		}
	}
	var err error = models.Unserved(p.ask.Model, served)
	if where := p.servedElsewhere(); where != "" {
		err = fmt.Errorf("%w; served on %s", err, where)
	}
	if task := p.notChatTask(); task != "" {
		err = fmt.Errorf("%w; it is listed with task %q, which is not a chat endpoint", err, task)
	}
	p.plan.Skipped = append(p.plan.Skipped, route.SkipReason{
		Agent: p.ask.Agent, Gate: "unserved", Reason: err.Error(),
	})
	return err
}

// notChatTask is the listing's task for the requested model when a listing says it is not a chat endpoint.
func (p *planner) notChatTask() string {
	for _, listing := range p.in.Inventory.Served {
		for _, m := range listing {
			if !m.Chat() && (servedMatches(route.ProviderDatabricks, m.ID, p.ask.Model) || servedMatches(route.ProviderAIGateway, m.ID, p.ask.Model)) { // also matches the bare id
				return m.Task
			}
		}
	}
	return ""
}

// servedElsewhere names the inventory routes outside the requested scope that hold the model; it is diagnostic only.
func (p *planner) servedElsewhere() string {
	const shown = 4
	var routes []string
	for _, entry := range p.in.Inventory.Entries {
		if !validEntry(entry) || entry.Model != p.ask.Model {
			continue
		}
		name := string(entry.Provider.Login(entry.Profile))
		if p.ask.Agent != "" && entry.Agent != p.ask.Agent {
			name = string(entry.Agent) + "@" + name
		}
		if !slices.Contains(routes, name) {
			routes = append(routes, name)
		}
	}
	slices.Sort(routes)
	if len(routes) > shown {
		routes = append(routes[:shown], fmt.Sprintf("%d more", len(routes)-shown))
	}
	return strings.Join(routes, ", ")
}

func (p *planner) collect() ([]candidate, []candidate) {
	var primary, rest []candidate
	for _, entry := range p.in.Inventory.Entries {
		if gate, reason := p.health(entry); gate != "" {
			p.skip(entry, gate, reason)
			continue
		}
		if p.ask.Model != "" && entry.Model != p.ask.Model {
			p.skip(entry, "model", fmt.Sprintf("explicit model %q cannot be substituted with %q", p.ask.Model, entry.Model))
			continue
		}
		if c, ok := p.primaryCandidate(entry); ok {
			primary = append(primary, c)
			continue
		}
		rest = append(rest, candidate{entry: entry, rank: 1000})
	}
	return primary, rest
}

func (p *planner) primaryCandidate(entry reach.ReachEntry) (candidate, bool) {
	if !p.matches(entry, p.primary) {
		return candidate{}, false
	}
	if (p.poolLocked() || p.isAIGatewayEndpoint(entry)) && !p.inPool(entry) {
		return candidate{}, false
	}
	c := candidate{entry: entry, effort: p.primary.Effort, role: route.HopLead, source: "explicit request"}
	if p.primary.Model != "" {
		if p.pinned && p.in.Overlay.Model == "" {
			c.source = "agent pin"
		}
		return c, true
	}
	if !p.inPool(entry) {
		return candidate{}, false
	}
	rank, effort, ok := p.tierRank(entry)
	if c.effort == "" {
		c.effort = effort
	}
	c.rank, c.source = rank, "tier/pool rotation"
	return c, ok
}

func (p *planner) fallbacks(candidates []candidate) {
	var admitted []candidate
	for _, c := range candidates {
		if p.ask.Fallback == route.FallbackNone {
			p.skip(c.entry, "mode", p.noFallbackReason())
			continue
		}
		next, ok := p.fallbackCandidate(c.entry)
		if !ok {
			p.skip(c.entry, "mode", fmt.Sprintf("candidate is outside %s fallback for the requested route/tier/pool", p.ask.Fallback))
			continue
		}
		admitted = append(admitted, next)
	}
	for _, c := range p.order(admitted) {
		p.admit(c)
	}
}

func (p *planner) fallbackCandidate(entry reach.ReachEntry) (candidate, bool) {
	if p.ask.Fallback == route.FallbackPool {
		return p.poolFallback(entry)
	}
	if c, ok := p.pinFallback(entry); ok {
		return c, true
	}
	if p.recordNamed(entry) {
		return candidate{}, false // a record fallback's cell is admitted only through its own pin
	}
	if p.ask.Fallback == route.FallbackPin || !p.fallbackScope(entry, false) {
		return candidate{}, false
	}
	if (p.ask.Fallback != route.FallbackAll || p.poolLocked()) && !p.inPool(entry) {
		return candidate{}, false
	}
	rank, effort, ok := p.fallbackTierRank(entry)
	if p.ask.Model == "" && !ok {
		return candidate{}, false
	}
	if p.ask.Effort != "" {
		effort = p.ask.Effort
	}
	role, group, ok := p.fallbackRole(entry)
	return candidate{entry: entry, effort: effort, role: role, group: group, rank: rank, source: "enabled fallback"}, ok
}

// poolFallback rotates available cells within the selected agent and tier without importing unrelated agent pins.
func (p *planner) poolFallback(entry reach.ReachEntry) (candidate, bool) {
	if (p.leadAgent() != "" && entry.Agent != p.leadAgent()) ||
		!p.fallbackScope(entry, false) || !p.inPool(entry) {
		return candidate{}, false
	}
	rank, effort, ok := p.fallbackTierRank(entry)
	if p.ask.Model == "" && !ok {
		return candidate{}, false
	}
	c := candidate{entry: entry, rank: rank, effort: cmp.Or(p.ask.Effort, effort),
		role: route.HopOverflow, group: 2, source: "pool fallback"}
	if len(p.plan.Hops) > 0 && entry.Model == p.plan.Hops[0].Route.Model {
		c.role, c.group = route.HopSibling, 1
	}
	return c, true
}

func (p *planner) fallbackRole(entry reach.ReachEntry) (route.HopRole, int, bool) {
	if entry.Agent != p.leadAgent() {
		if p.ask.Fallback == route.FallbackAll && entry.Agent == route.AgentClaude {
			return route.HopAgent, 4, true
		}
		return route.HopAgent, 3, true
	}
	if len(p.plan.Hops) > 0 && entry.Model == p.plan.Hops[0].Route.Model {
		return route.HopSibling, 2, true
	}
	return route.HopOverflow, 3, p.ask.Fallback == route.FallbackAll
}

func (p *planner) pinFallback(entry reach.ReachEntry) (candidate, bool) {
	agent := p.leadAgent()
	pins := []table.Pin{}
	if pin, ok := p.in.Table.Pin(agent); ok {
		pins = append(pins, pin)
	}
	recordFrom := len(pins)
	pins = append(pins, p.in.Table.Fallbacks(agent)...)
	recordTo := len(pins)
	if p.ask.Fallback != route.FallbackPin {
		pins = append(pins, p.in.Table.Pins()...)
	}
	for i, pin := range pins {
		record := i >= recordFrom && i < recordTo
		pin.Model = p.canonical(pin.Model)
		if !p.matches(entry, pin) || !p.fallbackScope(entry, record) {
			continue
		}
		sameModel := len(p.plan.Hops) > 0 && entry.Model == p.plan.Hops[0].Route.Model
		if record && !sameModel {
			continue // a record fallback serves the lead's model only, so the billing route changes and the model does not
		}
		effort := pin.Effort
		if p.ask.Effort != "" {
			effort = p.ask.Effort
		}
		role := route.HopPin
		switch {
		case pin.Agent != agent:
			role = route.HopAgent
		case record:
			role = route.HopSibling
		}
		return candidate{entry: entry, effort: effort, role: role, group: p.pinGroup(pin.Agent), rank: i,
			source: "agent pin or record fallback"}, true
	}
	return candidate{}, false
}

// recordNamed reports whether a routing-record fallback names entry's agent on entry's login.
func (p *planner) recordNamed(entry reach.ReachEntry) bool {
	for _, pin := range p.in.Table.Fallbacks(p.leadAgent()) {
		if pin.Agent == entry.Agent &&
			matchesProvider(entry.Provider, p.entrySurface(entry), pin.Provider) &&
			pin.Profile == entry.Profile {
			return true
		}
	}
	return false
}

func (p *planner) pinGroup(agent route.AgentID) int {
	if agent != p.leadAgent() {
		if p.ask.Fallback == route.FallbackAll && agent == route.AgentClaude {
			return 4
		}
		return 3
	}
	return 1
}

func (p *planner) leadAgent() route.AgentID {
	if len(p.plan.Hops) != 0 {
		return p.plan.Hops[0].Route.Agent
	}
	return p.ask.Agent
}

// fallbackScope keeps a fallback inside the asked route; a routing-record fallback is owner-named, so the pool lock
// does not drop it (subscription-first billing, rule 4's api hop).
func (p *planner) fallbackScope(entry reach.ReachEntry, record bool) bool {
	o := p.in.Overlay
	if !matchesRunner(entry.Runner, o.Runner) || !p.matchesOverlayFilters(entry) {
		return false
	}
	if o.Provider != "" && !matchesProvider(entry.Provider, p.entrySurface(entry), o.Provider) {
		return false
	}
	if ((!record && p.poolLocked()) || p.isAIGatewayEndpoint(entry)) && !p.inPool(entry) {
		return false
	}
	if p.ask.Fallback == route.FallbackAll {
		return true
	}
	return o.Profile == "" || entry.Profile == o.Profile
}

func (p *planner) admit(c candidate) {
	r := p.resolve(c, p.ask.Tier)
	if p.ask.Direct {
		r.Direct = true
	}
	for _, hop := range p.plan.Hops {
		if hop.Route.ID() == r.ID() &&
			hop.Route.PrincipalAuth() == r.PrincipalAuth() &&
			hop.Route.Surface == r.Surface &&
			hop.Route.Runner == r.Runner &&
			hop.Route.Wire == r.Wire &&
			hop.Route.Effort == r.Effort {
			p.skip(c.entry, "duplicate", "the same route, principal, surface, wire, runner and effort is already planned")
			return
		}
	}
	role := c.role
	if len(p.plan.Hops) == 0 {
		role = route.HopLead
	}
	var after []status.ErrorKind
	if role == route.HopOverflow && p.ask.Fallback != route.FallbackPool {
		after = []status.ErrorKind{status.ErrQuota}
	}
	p.last = c.entry
	p.plan.Hops = append(p.plan.Hops, route.Hop{N: len(p.plan.Hops) + 1, Route: r, Role: role, After: after,
		Reason: c.source, Trace: []route.DecisionTrace{
			{Gate: "inventory", Pass: true, Reason: "exact cell in the closed inventory"},
			{Gate: "health", Pass: true, Reason: "no current login, model, quota or slot hold"},
			{Gate: "selection", Pass: true, Reason: c.source},
		}})
}

func (p *planner) skip(entry reach.ReachEntry, gate, reason string) {
	p.plan.Skipped = append(p.plan.Skipped, route.SkipReason{Route: entry.RouteID(), Agent: entry.Agent, Gate: gate, Reason: reason})
}

func (p *planner) noFallbackReason() string {
	if len(p.plan.Hops) != 0 {
		return "fallback is none; only the selected primary hop may run"
	}
	return fmt.Sprintf("does not match requested route %s/%s/%s/%s or tier %s in pool %s; fallback is none",
		p.primary.Agent, p.primary.Provider, p.primary.Profile, p.primary.Model, p.ask.Tier, p.ask.Pool)
}

func (p *planner) hasProviderCell(agent route.AgentID, provider route.ProviderID) bool {
	for _, entry := range p.in.Inventory.Entries {
		if (agent == "" || entry.Agent == agent) &&
			matchesProvider(entry.Provider, p.entrySurface(entry), provider) &&
			p.matchesOverlayFilters(entry) {
			return true
		}
	}
	return false
}

func (p *planner) hasProfileCell(agent route.AgentID, provider route.ProviderID, profile route.ProfileID) bool {
	for _, entry := range p.in.Inventory.Entries {
		if (agent == "" || entry.Agent == agent) &&
			matchesProvider(entry.Provider, p.entrySurface(entry), provider) &&
			entry.Profile == profile &&
			p.matchesOverlayFilters(entry) {
			return true
		}
	}
	return false
}

func (p *planner) hasHealthyProfileCell(agent route.AgentID, provider route.ProviderID, profile route.ProfileID) bool {
	for _, entry := range p.in.Inventory.Entries {
		if (agent == "" || entry.Agent == agent) &&
			matchesProvider(entry.Provider, p.entrySurface(entry), provider) &&
			entry.Profile == profile &&
			p.matchesOverlayFilters(entry) {
			if gate, _ := p.health(entry); gate == "" {
				return true
			}
		}
	}
	return false
}

func (p *planner) emptyReason() string {
	if len(p.plan.Skipped) != 0 {
		skip := p.bestSkip()
		return fmt.Sprintf("no route is eligible (%d rejected candidates); %s: %s", len(p.plan.Skipped), skip.Gate, skip.Reason)
	}
	return "closed inventory contains no route entries for the requested task"
}

func (p *planner) bestSkip() route.SkipReason {
	for _, s := range p.plan.Skipped {
		if s.Route != "" && (p.ask.Agent == "" || s.Agent == p.ask.Agent) &&
			matchesProvider(s.Route.Login().Provider(), route.SurfaceGateway, p.ask.Provider) {
			return s
		}
	}
	for _, s := range p.plan.Skipped {
		if p.ask.Agent == "" || s.Agent == p.ask.Agent {
			return s
		}
	}
	return p.plan.Skipped[0]
}

// order respects policy group, login readiness and table rank, then picks the least-loaded login within ties.
func (p *planner) order(candidates []candidate) []candidate {
	pending := slices.Clone(candidates)
	for i := range pending {
		e := pending[i].entry
		pending[i].readiness = p.readiness(e)
		pending[i].endpointOrder = p.endpointOrder(e)
		if d, ok := p.defaultRunner(e.Agent, e.Provider, e.Model); ok && d != e.Runner {
			pending[i].offRunner = 1
		}
	}
	slices.SortStableFunc(pending, compareCandidates)
	var out []candidate
	prev := p.last
	for len(pending) > 0 {
		end := tieEnd(pending)
		index, ok := p.hostPartner(prev, pending[:end])
		if !ok {
			index = p.pickTied(pending[:end], prev.Provider != "")
		}
		out = append(out, pending[index])
		prev = pending[index].entry
		pending = slices.Delete(pending, index, index+1)
	}
	return out
}

func compareCandidates(a, b candidate) int {
	if a.group != b.group {
		return a.group - b.group
	}
	if a.readiness != b.readiness {
		return a.readiness - b.readiness
	}
	if a.rank != b.rank {
		return a.rank - b.rank
	}
	if a.endpointOrder != b.endpointOrder {
		return a.endpointOrder - b.endpointOrder
	}
	return a.offRunner - b.offRunner
}

func tieEnd(pending []candidate) int {
	end := 1
	for end < len(pending) &&
		pending[end].group == pending[0].group &&
		pending[end].readiness == pending[0].readiness &&
		pending[end].rank == pending[0].rank &&
		pending[end].endpointOrder == pending[0].endpointOrder &&
		pending[end].offRunner == pending[0].offRunner {
		end++
	}
	return end
}

// hostPartner pairs a workspace's non-oauth lead hop with its same-surface secondary principal before rotating hosts.
func (p *planner) hostPartner(last reach.ReachEntry, tied []candidate) (int, bool) {
	if !last.Provider.IsDatabricksWorkspace() || p.entryAuth(last) == reach.AuthOAuth {
		return 0, false
	}
	lastSurf, lastAuth := p.entrySurface(last), p.entryAuth(last)
	key := hostKey(p.in.Inventory.Logins[last.Provider.Login(last.Profile)].HostURL)
	for i, c := range tied {
		e := c.entry
		if e.Provider != last.Provider || p.entrySurface(e) != lastSurf {
			continue
		}
		sameHost := (e.Profile == last.Profile && p.entryAuth(e) != lastAuth) ||
			(e.Profile != last.Profile && key != "" &&
				hostKey(p.in.Inventory.Logins[e.Provider.Login(e.Profile)].HostURL) == key)
		if sameHost {
			return i, true
		}
	}
	return 0, false
}

func (p *planner) pickTied(tied []candidate, following bool) int {
	logins := make([]route.LoginID, 0, len(tied))
	for _, c := range tied {
		logins = append(logins, c.entry.Provider.Login(c.entry.Profile))
	}
	logins, heads := p.orderDatabricksLogins(logins, tied)
	if heads > 0 && heads <= len(logins) {
		rotated := p.preferSurfaceLogin(logins[:heads], tied)
		copy(logins[:heads], rotated)
	} else {
		logins = p.preferSurfaceLogin(logins, tied)
	}
	best := p.slots.PickLeastLoaded(logins)
	if heads > 0 && heads <= len(logins) {
		// a service principal leads its workspace unless another profile carries strictly less load
		h := p.slots.PickLeastLoaded(logins[:heads])
		sp := p.loginHasAuth(h, tied, reach.AuthM2M)
		if following || sp && p.slots.InFlight(h) <= p.slots.InFlight(best) {
			best = h
		}
	}
	if p.in.Session != "" && p.in.Overlay.Model != "" && len(logins) > 0 {
		pool := logins
		if heads > 0 && heads <= len(logins) {
			pool = logins[:heads]
		}
		best = stickyLogin(p.in.Session, pool) // one session keeps one login, so its prompt cache stays warm
	}
	return p.bestCandidateIndex(tied, best)
}

func (p *planner) loginHasAuth(login route.LoginID, tied []candidate, want reach.AuthKind) bool {
	for _, c := range tied {
		if c.entry.Provider.Login(c.entry.Profile) == login && p.entryAuth(c.entry) == want {
			return true
		}
	}
	return false
}

func (p *planner) bestCandidateIndex(tied []candidate, best route.LoginID) int {
	bestIdx, bestRank := 0, 100
	for i, c := range tied {
		if c.entry.Provider.Login(c.entry.Profile) != best {
			continue
		}
		if r := authOrder(p.entryAuth(c.entry)); r < bestRank {
			bestIdx, bestRank = i, r
		}
	}
	return bestIdx
}

func authOrder(kind reach.AuthKind) int {
	switch kind {
	case reach.AuthM2M:
		return 0
	case reach.AuthPAT, reach.AuthKey:
		return 1
	case reach.AuthOAuth, reach.AuthCLI:
		return 2
	default:
		return 3
	}
}

func workspaceProvider(tied []candidate) route.ProviderID {
	for _, c := range tied {
		if c.entry.Provider.IsDatabricksWorkspace() {
			return c.entry.Provider
		}
	}
	return ""
}

// orderDatabricksLogins places primary m2m workspace heads (dev, qa, prod) before secondary same-host profiles.
func (p *planner) orderDatabricksLogins(logins []route.LoginID, tied []candidate) ([]route.LoginID, int) {
	prov := workspaceProvider(tied)
	if len(tied) < 2 || prov == "" {
		return logins, 0
	}
	dbxProfiles, hosts, auth := p.databricksProfiles(tied, prov)
	if len(dbxProfiles) < 2 {
		return logins, 0
	}
	hasM2M := hasM2MProfile(dbxProfiles, auth)
	primary := map[route.LoginID]bool{}
	for _, prof := range primaryPerHost(dbxProfiles, hosts, auth) {
		if !hasM2M || auth[prof] == reach.AuthM2M {
			primary[prov.Login(prof)] = true
		}
	}
	seen := map[route.LoginID]bool{}
	var head, secondary, other []route.LoginID
	for _, login := range logins {
		if seen[login] {
			continue
		}
		seen[login] = true
		switch {
		case primary[login]:
			head = append(head, login)
		case login.Provider() == prov:
			secondary = append(secondary, login)
		default:
			other = append(other, login)
		}
	}
	slices.SortStableFunc(head, compareCanonicalDBXLogin)
	slices.SortStableFunc(secondary, compareCanonicalDBXLogin)
	out := make([]route.LoginID, 0, len(head)+len(secondary)+len(other))
	out = append(out, head...)
	out = append(out, secondary...)
	return append(out, other...), len(head)
}

func hasM2MProfile(profiles []route.ProfileID, auth map[route.ProfileID]reach.AuthKind) bool {
	for _, prof := range profiles {
		if auth[prof] == reach.AuthM2M {
			return true
		}
	}
	return false
}

// databricksProfiles lists the unique tied workspace profiles of prov with each one's host URL and top auth kind.
func (p *planner) databricksProfiles(
	tied []candidate, prov route.ProviderID,
) ([]route.ProfileID, map[route.ProfileID]string, map[route.ProfileID]reach.AuthKind) {
	var profiles []route.ProfileID
	hosts := map[route.ProfileID]string{}
	auth := map[route.ProfileID]reach.AuthKind{}
	seen := map[route.ProfileID]bool{}
	for _, c := range tied {
		e := c.entry
		if e.Provider != prov {
			continue
		}
		if !seen[e.Profile] {
			seen[e.Profile] = true
			profiles = append(profiles, e.Profile)
			if st, ok := p.in.Inventory.Logins[e.Provider.Login(e.Profile)]; ok {
				hosts[e.Profile] = st.HostURL
			}
		}
		if ea := p.entryAuth(e); ea != "" && (auth[e.Profile] == "" || authOrder(ea) < authOrder(auth[e.Profile])) {
			auth[e.Profile] = ea
		}
	}
	return profiles, hosts, auth
}

func hostKey(url string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(url)), "/")
}

func isGatewayListing(listed []reach.ServedModel) bool {
	for _, m := range listed {
		if strings.HasPrefix(string(m.Served), "system.ai.") || strings.HasPrefix(string(m.ID), "system.ai.") {
			return true
		}
	}
	return false
}

func compareCanonicalDBXLogin(a, b route.LoginID) int {
	ra, rb := dbxEnvRank(string(a)), dbxEnvRank(string(b))
	if ra != rb {
		return ra - rb
	}
	return strings.Compare(string(a), string(b))
}

func dbxEnvRank(login string) int {
	low := strings.ToLower(login)
	switch {
	case strings.HasSuffix(low, "·dev") || strings.HasSuffix(low, "-dev"):
		return 0
	case strings.HasSuffix(low, "·qa") || strings.HasSuffix(low, "-qa"):
		return 1
	case strings.HasSuffix(low, "·prod") || strings.HasSuffix(low, "-prod"):
		return 2
	default:
		return 3
	}
}

// stickyLogin is rendezvous hashing: the login with the highest hash of (session, login), stable as logins come and go.
func stickyLogin(session string, logins []route.LoginID) route.LoginID {
	best, top := logins[0], uint64(0)
	for _, login := range logins {
		h := fnv.New64a()
		_, _ = h.Write([]byte(session + "\x00" + string(login)))
		if sum := h.Sum64(); sum >= top {
			best, top = login, sum
		}
	}
	return best
}

// PreferredProfile assigns each Group 2 surface (opencode, copilot, pi) a distinct workspace host slot dynamically.
func PreferredProfile(
	profiles []route.ProfileID, hosts map[route.ProfileID]string, auth map[route.ProfileID]reach.AuthKind,
	agent route.AgentID, runner route.Runner,
) route.ProfileID {
	if len(profiles) == 0 {
		return ""
	}
	slot := surfaceProfileSlot(agent, runner)
	if slot < 0 {
		return ""
	}
	distinct := primaryPerHost(profiles, hosts, auth)
	return distinct[slot%len(distinct)]
}

// primaryPerHost picks one profile per distinct normalized host URL: m2m first, then shortest name, then lexical.
func primaryPerHost(
	profiles []route.ProfileID, hosts map[route.ProfileID]string, auth map[route.ProfileID]reach.AuthKind,
) []route.ProfileID {
	byHost := make(map[string]route.ProfileID, len(profiles))
	for _, p := range profiles {
		key := hostKey(hosts[p])
		if key == "" {
			key = "profile:" + string(p)
		}
		cur, exists := byHost[key]
		if !exists || betterPrimary(p, cur, auth) {
			byHost[key] = p
		}
	}
	out := make([]route.ProfileID, 0, len(byHost))
	for _, p := range byHost {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func betterPrimary(a, b route.ProfileID, auth map[route.ProfileID]reach.AuthKind) bool {
	am, bm := auth[a] == reach.AuthM2M, auth[b] == reach.AuthM2M
	if am != bm {
		return am
	}
	return len(a) < len(b) || (len(a) == len(b) && a < b)
}

func surfaceProfileSlot(agent route.AgentID, runner route.Runner) int {
	if runner == route.RunnerPi {
		return -1
	}
	switch agent {
	case route.AgentOpencode:
		return 0
	case route.AgentCopilot:
		return 1
	default:
		return -1
	}
}

func (p *planner) preferSurfaceLogin(logins []route.LoginID, tied []candidate) []route.LoginID {
	prov := workspaceProvider(tied)
	if len(tied) < 2 || prov == "" {
		return logins
	}
	dbxProfiles, hosts, auth := p.databricksProfiles(tied, prov)
	pref := PreferredProfile(dbxProfiles, hosts, auth, tied[0].entry.Agent, tied[0].entry.Runner)
	if pref == "" {
		return logins
	}
	want := prov.Login(pref)
	idx := slices.Index(logins, want)
	if idx <= 0 {
		return logins
	}
	rotated := make([]route.LoginID, 0, len(logins))
	rotated = append(rotated, logins[idx:]...)
	rotated = append(rotated, logins[:idx]...)
	return rotated
}
