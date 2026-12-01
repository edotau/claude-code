package agent

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// Tier pool selectors accepted by --pool, routing.pool and TierPool.
const (
	PoolClaude     = providers.PoolClaude     // Claude models ({haiku, sonnet, opus, fable}) across Anthropic + Databricks
	PoolNative     = providers.PoolNative     // first-party mix: Claude, OpenAI GPT (excluding gpt-oss), Gemini on non-hub rows
	PoolHybrid     = providers.PoolHybrid     // hub/aggregator agents: opencode and copilot
	PoolDatabricks = providers.PoolDatabricks // all ready Databricks workspace slots, across all model families
	PoolAuto       = providers.PoolAuto       // every ready slot in the tier
)

// PoolNames lists the valid tier-pool selectors in display order.
var PoolNames = providers.PoolNames

// IsPool reports whether name is a valid tier-pool selector.
func IsPool(name string) bool { return slices.Contains(PoolNames, name) }

// DefaultPool returns the configured routing.pool, falling back to providers.DefaultPool.
func DefaultPool() string {
	if reg, err := providers.LoadShared(); err == nil && reg != nil {
		return reg.Routing.EffectivePool()
	}
	return providers.DefaultPool
}

// TierSlot is one runnable (runner, profile, model) entry in a tier's cross-vendor spread pool.
type TierSlot struct {
	Agent    string `json:"agent"`  // runner executing this slot (pi for proxy-routed rows, else native CLI)
	Source   string `json:"source"` // native agent row that contributed this slot
	Provider string `json:"provider"`
	Profile  string `json:"profile"`
	Account  string `json:"account"`
	Alias    string `json:"alias"` // opus | sonnet | haiku | fable
	Model    string `json:"model"`
	Effort   string `json:"effort,omitempty"`
	Billing  string `json:"billing,omitempty"`
}

// Key uniquely identifies a slot in route-auto.json's per-tier rotation history.
func (s TierSlot) Key() string { return s.Profile + "/" + s.Model }

// TierPool builds all ready (runner, profile, model) slots for tier matching selector (a TierGroup or agent name).
func TierPool(reg *providers.Registry, t *router.RouteTable, rows []Option, tier, selector string, now time.Time) []TierSlot {
	if reg == nil || t == nil {
		return nil
	}
	order, _ := tierStepOrder(tier)
	for _, alias := range order {
		if pool := tierAliasPool(reg, t, rows, alias, selector, now); len(pool) > 0 {
			return pool
		}
	}
	return nil
}

func parsePoolSelector(selector string) (group, agentFilter string) {
	if selector == "" {
		return PoolAuto, ""
	}
	if IsPool(selector) {
		return selector, ""
	}
	return "", selector
}

type piKey struct{ profile, wire string }

type piVerdict struct {
	resolved string
	ok       bool
}

// poolCache memoizes per-profile pi capability and per-(profile, wire) served checks within one tierAliasPool call.
type poolCache struct {
	piOK   map[string]bool
	piSlot map[piKey]piVerdict
}

func (c *poolCache) validatePi(p *providers.Provider, wire string, now time.Time) (string, string, bool) {
	if c.piOK == nil {
		c.piOK = map[string]bool{}
	}
	piOK, cached := c.piOK[p.Name]
	if !cached {
		piOK = CanServe(agentid.Pi, p)
		c.piOK[p.Name] = piOK
	}
	if !piOK {
		return "", "", false
	}
	k := piKey{p.Name, wire}
	if v, ok := c.piSlot[k]; ok {
		if !v.ok {
			return "", "", false
		}
		return agentid.Pi, v.resolved, true
	}
	if c.piSlot == nil {
		c.piSlot = map[piKey]piVerdict{}
	}
	resolved, failed, _ := checkServed(agentid.Pi, p, wire, now)
	resolved = cmp.Or(resolved, wire)
	ok := failed == nil && piMenuHas(p, resolved)
	c.piSlot[k] = piVerdict{resolved: resolved, ok: ok}
	if !ok {
		return "", "", false
	}
	return agentid.Pi, resolved, true
}

func tierAliasPool(reg *providers.Registry, t *router.RouteTable, rows []Option, alias, selector string, now time.Time) []TierSlot {
	group, agentFilter := parsePoolSelector(selector)
	ordered := tierPoolRows(reg, rows, alias)
	var out []TierSlot
	seen := map[string]bool{}
	var cache poolCache
	for _, o := range ordered {
		if !optionMatchesGroup(o, group) {
			continue
		}
		p := reg.Row(o.Profile)
		if p == nil {
			continue
		}
		for _, slot := range optionTierSlots(&cache, p, o, t, alias, group, agentFilter, now) {
			k := slotDedupeKey(slot)
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, slot)
		}
	}
	return out
}

func isHub(agentName, provider string) bool {
	return agentName == agentid.Copilot || agentName == agentid.OpenCode || provider == "github" || provider == "opencode"
}

func optionMatchesGroup(o Option, group string) bool {
	hub := isHub(o.Agent, o.Provider)
	switch group {
	case PoolDatabricks:
		return o.Provider == providers.GroupDatabricks
	case PoolHybrid:
		return hub
	case PoolClaude, PoolNative:
		return !hub
	}
	return true
}

func modelMatchesGroup(model, group string) bool {
	switch group {
	case PoolClaude:
		return models.FamilyKind(model) == models.FamilyClaude
	case PoolNative:
		return isFirstPartyModel(model)
	}
	return true
}

func isHubSlot(s TierSlot) bool { return isHub(s.Source, s.Provider) }

func isFirstPartyModel(model string) bool {
	switch models.FamilyKind(model) {
	case models.FamilyClaude, models.FamilyGemini:
		return true
	case models.FamilyGPT:
		return !strings.Contains(strings.ToLower(model), "gpt-oss")
	}
	return false
}

func slotDedupeKey(s TierSlot) string {
	id := s.Model
	if canon, _, ok := models.Resolve(id); ok {
		id = canon
	}
	return s.Profile + "\x00" + strings.ToLower(id)
}

// tierPoolRows filters ready non-last-resort options in routing.modelRoutes order when set, else input order.
func tierPoolRows(reg *providers.Registry, rows []Option, alias string) []Option {
	last := providers.LastResort(reg)
	ready := make([]Option, 0, len(rows))
	for _, o := range rows {
		if o.Ready && (last == nil || o.Profile != last.Name) {
			ready = append(ready, o)
		}
	}
	routes := explicitAliasRoutes(reg, alias)
	if len(routes) == 0 {
		return ready
	}
	return routeOrder(ready, routes, true, nil)
}

func optionTierSlots(cache *poolCache, p *providers.Provider, o Option, t *router.RouteTable, alias, group, agentFilter string, now time.Time) []TierSlot {
	if p.Preset == providers.PresetDatabricks {
		return databricksTierSlots(cache, p, o, alias, group, agentFilter, now)
	}
	if slot, ok := directTierSlot(cache, p, o, t, alias, group, agentFilter, now); ok {
		return []TierSlot{slot}
	}
	return nil
}

func databricksTierSlots(cache *poolCache, p *providers.Provider, o Option, alias, group, agentFilter string, now time.Time) []TierSlot {
	var out []TierSlot
	for _, id := range router.DatabricksBucket(alias) {
		wire := databricksBucketWire(o, p, id, now)
		if wire == "" || (alias == models.Fable && models.FamilyKind(wire) == models.FamilyClaude) {
			continue // Databricks workspaces never serve Claude Fable (role.go, pick.go)
		}
		if !modelMatchesGroup(wire, group) || !optionServesModel(o, wire) {
			continue
		}
		if runner, resolved, ok := resolveSlotRunner(cache, p, o.Agent, wire, group, agentFilter, now); ok {
			out = append(out, newTierSlot(runner, o, p, alias, resolved, ""))
		}
	}
	return out
}

func databricksBucketWire(o Option, p *providers.Provider, id string, now time.Time) string {
	if providers.IsFamily(id) {
		return providers.ConcreteModel(o.Agent, p, id)
	}
	for _, m := range o.Models {
		if models.SameModel(m, id) {
			return m
		}
	}
	if o.Models != nil {
		return "" // fresh listing already loaded: unlisted bucket member cannot match
	}
	wire := router.SpellServed(p, id, now)
	if _, _, known := models.Resolve(id); !known && wire == id {
		return ""
	}
	return wire
}

func directTierSlot(cache *poolCache, p *providers.Provider, o Option, t *router.RouteTable, alias, group, agentFilter string, now time.Time) (TierSlot, bool) {
	cell, _ := t.Cell(o.Agent, alias)
	model := directAliasModel(p, o.Agent, alias, cell.Model)
	if model == "" || !modelMatchesGroup(model, group) || !optionServesModel(o, model) {
		return TierSlot{}, false
	}
	runner, resolved, ok := resolveSlotRunner(cache, p, o.Agent, model, group, agentFilter, now)
	if !ok {
		return TierSlot{}, false
	}
	effort := ""
	if model == cell.Model {
		effort = cell.Effort
	}
	return newTierSlot(runner, o, p, alias, resolved, effort), true
}

func directAliasModel(p *providers.Provider, agentName, alias, cellModel string) string {
	if alias == models.Fable {
		switch {
		case agentid.Routing(agentName).AnthropicRoute && p.Preset == "":
			return models.Fable
		case agentid.Routing(agentName).ResponsesRoute && p.Provider == "openai":
			return providers.ConcreteModel(agentName, p, "astra")
		case agentid.Routing(agentName).ModelFamily == string(models.FamilyGemini) && p.Provider == "google":
			return cmp.Or(p.Models[models.Fable], p.Models[models.Opus], "gemini-4-argon")
		}
		return ""
	}
	return cmp.Or(cellModel, p.Models[alias])
}

func newTierSlot(runner string, o Option, p *providers.Provider, alias, model, effort string) TierSlot {
	e, _ := agentid.NativeEffort(runner, agentid.Effort(cmp.Or(effort, TierEffort(alias))))
	return TierSlot{
		Agent: runner, Source: o.Agent, Provider: o.Provider, Profile: o.Profile,
		Account: router.AccountOf(p), Alias: alias, Model: model, Effort: e, Billing: o.Billing,
	}
}

// resolveSlotRunner picks and validates the runner once (hybrid keeps native opencode/copilot over pi).
func resolveSlotRunner(cache *poolCache, p *providers.Provider, nativeAgent, wire, group, agentFilter string, now time.Time) (string, string, bool) {
	if agentFilter == agentid.Pi {
		return cache.validatePi(p, wire, now)
	}
	if agentFilter != "" {
		if nativeAgent != agentFilter {
			return "", "", false
		}
		return validateNativeSlot(agentFilter, p, wire, now)
	}
	if group != PoolHybrid {
		if runner, resolved, ok := cache.validatePi(p, wire, now); ok {
			return runner, resolved, true
		}
	}
	return validateNativeSlot(nativeAgent, p, wire, now)
}

func validateNativeSlot(agentName string, p *providers.Provider, wire string, now time.Time) (string, string, bool) {
	if !nativeCanRunSlot(agentName, p, wire) {
		return "", "", false
	}
	resolved, failed, _ := checkServed(agentName, p, wire, now)
	if failed != nil {
		return "", "", false
	}
	return agentName, cmp.Or(resolved, wire), true
}

func nativeCanRunSlot(agentName string, p *providers.Provider, wire string) bool {
	if agentName == "" || agentName == agentid.Pi {
		return false
	}
	facts := agentid.Routing(agentName)
	if facts.ModelFamily != "" && string(models.FamilyKind(wire)) != facts.ModelFamily {
		return false
	}
	if facts.ResponsesRoute && p.Preset == providers.PresetDatabricks && !providers.ServesResponses(p, wire) {
		return false
	}
	return true
}

// PickTierSlot chooses the least-loaded, least-recently-picked slot in tier's pool and stamps it unless peeking.
func PickTierSlot(ctx context.Context, reg *providers.Registry, t *router.RouteTable, rows []Option, tier, agentFilter string, now time.Time) (TierSlot, []TierSlot, error) {
	pool := TierPool(reg, t, rows, tier, agentFilter, now)
	if len(pool) == 0 {
		return TierSlot{}, nil, fmt.Errorf("%w: no ready slot serves tier %s", ErrModelRoute, tier)
	}
	return pickFromPool(ctx, reg, tier, pool, now)
}

func pickFromPool(ctx context.Context, reg *providers.Registry, tier string, pool []TierSlot, now time.Time) (TierSlot, []TierSlot, error) {
	band := subscriptionBand(pool)
	keys := make([]string, len(band))
	profiles := make([]string, len(band))
	byKey := make(map[string]TierSlot, len(band))
	for i, s := range band {
		keys[i], profiles[i], byKey[s.Key()] = s.Key(), s.Profile, s
	}
	var profLoad map[string]int
	if len(band) > 1 {
		profLoad = router.TierLiveLoad(reg, profiles)
	}
	picked, err := router.PickTierKey(tier, keys, profLoad, !Peeking(ctx), now)
	if picked == "" {
		return TierSlot{}, pool, err
	}
	return byKey[picked], pool, err
}

// isPrimaryBand reports non-API-key slots (subscriptions, Databricks workspaces, and unbilled/flat rows).
func isPrimaryBand(provider, billing string) bool {
	return billing != router.BillCredits || provider == providers.GroupDatabricks
}

// subscriptionBand rotates subscription and Databricks slots before pay-per-token API keys, spilling over when empty.
func subscriptionBand(pool []TierSlot) []TierSlot {
	var primary []TierSlot
	for _, s := range pool {
		if isPrimaryBand(s.Provider, s.Billing) {
			primary = append(primary, s)
		}
	}
	if len(primary) > 0 {
		return primary
	}
	return pool
}

// rotateTierPool spreads untyped auto-agent (and non-claude explicit-agent) dispatches across ready tier slots.
func rotateTierPool(ctx context.Context, o RunOptions) (context.Context, RunOptions, roleNote, bool, error) {
	if !tierRotationEligible(ctx, o) {
		return ctx, o, roleNote{}, false, nil
	}
	reg, ov, t, ok := loadTierRotationDeps(ctx)
	if !ok {
		return ctx, o, roleNote{}, false, nil
	}
	now := time.Now()
	alias := cmp.Or(tierAlias(ctx, o.Prompt), models.Sonnet)
	tier := cmp.Or(models.AliasTier(alias), "standard")
	session := cmp.Or(providers.SessionLeadContext(ctx, reg, true), reg.Default)
	scope := providerScope(reg, ov.ProviderMode, session)
	rows := filterScopeOptions(AvailableOptions(reg, now), reg, scope)
	pool := filterRegisteredPool(TierPool(reg, t, rows, tier, tierRotationFilter(o), now))
	if len(pool) == 0 {
		return emptyTierPool(ctx, reg, o, tier, session, scope)
	}
	slot, _, perr := pickFromPool(ctx, reg, tier, pool, now)
	if slot.Profile == "" {
		return emptyTierPool(ctx, reg, o, tier, session, scope)
	}
	o.Agent, o.Model, o.Effort = slot.Agent, slot.Model, cmp.Or(o.Effort, slot.Effort)
	ctx, o = placeRotation(ctx, reg, o, slot.Profile, scope)
	note := fmt.Sprintf("rotation: tier %s -> %s %s on %s (%d slots ready)", tier, slot.Agent, slot.Model, slot.Profile, len(pool))
	if perr != nil {
		note += " (pick unstamped: " + perr.Error() + ")"
	}
	return ctx, o, roleNote{text: note, account: slot.Account}, true, nil
}

func loadTierRotationDeps(ctx context.Context) (*providers.Registry, agentconfig.Overlay, *router.RouteTable, bool) {
	reg, err := providers.LoadShared()
	if err != nil {
		return nil, agentconfig.Overlay{}, nil, false
	}
	ov, err := agentconfig.LoadOverlayContext(ctx, "", nil)
	if err != nil || overlayRoutes(ov) {
		return nil, agentconfig.Overlay{}, nil, false
	}
	t, err := router.Load()
	if err != nil {
		return nil, agentconfig.Overlay{}, nil, false
	}
	return reg, ov, t, true
}

func emptyTierPool(ctx context.Context, reg *providers.Registry, o RunOptions, tier, session string, scope modeScope) (
	context.Context, RunOptions, roleNote, bool, error) {
	if len(scope.off) == 0 {
		return ctx, o, roleNote{}, false, nil
	}
	o, err := noReadyCell(reg, o, session, scope)
	note := fmt.Sprintf("rotation: tier %s, %s: no ready slot, the session route runs", tier, scope)
	return ctx, o, roleNote{text: note}, true, err
}

func tierRotationEligible(ctx context.Context, o RunOptions) bool {
	if o.Pool == "" && (o.Agent == "" || VaultAgentIsClaude(o.Agent)) {
		return false
	}
	if hasTypedTarget(o) {
		return false
	}
	if f, err := fenced(ctx, o); f || err != nil {
		return false
	}
	return o.Pool != "" || agentModelPinContext(ctx, o.Agent) == ""
}

func hasTypedTarget(o RunOptions) bool {
	named := []string{o.Model, o.Provider, o.Lead, o.Account, o.Host, o.SessionID}
	return slices.ContainsFunc(named, func(s string) bool { return s != "" }) || o.AutoModel || o.Direct || !o.Route.IsZero()
}

func tierRotationFilter(o RunOptions) string {
	if len(o.GoogleTools) > 0 {
		return agentid.Gemini
	}
	if o.AgentTyped && o.Agent != "" { // a typed --agent outranks --pool: it keeps this agent, not every ready slot
		return o.Agent
	}
	if o.Pool != "" {
		return o.Pool
	}
	return o.Agent
}

func filterScopeOptions(rows []Option, reg *providers.Registry, scope modeScope) []Option {
	if len(scope.off) == 0 {
		return rows
	}
	scoped := scope.rows(reg)
	return slices.DeleteFunc(slices.Clone(rows), func(o Option) bool {
		in := slices.Contains(scoped, o.Profile)
		if scope.stay {
			return !in
		}
		return in
	})
}

func filterRegisteredPool(pool []TierSlot) []TierSlot {
	avail := map[string]bool{}
	return slices.DeleteFunc(slices.Clone(pool), func(s TierSlot) bool {
		ok, checked := avail[s.Agent]
		if !checked {
			eng, err := Lookup(s.Agent)
			ok = err == nil && eng.Available() == nil
			avail[s.Agent] = ok
		}
		return !ok
	})
}
