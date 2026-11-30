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

// TierPool builds all ready (runner, profile, model) slots for tier, stepping down then up if empty.
func TierPool(reg *providers.Registry, t *router.RouteTable, rows []Option, tier, agentFilter string, now time.Time) []TierSlot {
	if reg == nil || t == nil {
		return nil
	}
	asked := models.TierAliases[tier]
	i := slices.Index(tierLadder, asked)
	if i < 0 {
		return nil
	}
	up := slices.Clone(tierLadder[:i])
	slices.Reverse(up)
	for _, alias := range append(slices.Clone(tierLadder[i:]), up...) {
		if pool := tierAliasPool(reg, t, rows, alias, agentFilter, now); len(pool) > 0 {
			return pool
		}
	}
	return nil
}

func tierAliasPool(reg *providers.Registry, t *router.RouteTable, rows []Option, alias, agentFilter string, now time.Time) []TierSlot {
	ordered := tierPoolRows(reg, rows, alias)
	var out []TierSlot
	seen := map[string]bool{}
	for _, o := range ordered {
		p := reg.Row(o.Profile)
		if p == nil {
			continue
		}
		for _, slot := range optionTierSlots(p, o, t, alias, agentFilter, now) {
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
	return matchRouteRows(ready, routes)
}

func matchRouteRows(ready []Option, routes []string) []Option {
	var out []Option
	for _, e := range routes {
		prov, prof, ok := providers.SplitModelRoute(e)
		if !ok {
			continue
		}
		for _, o := range ready {
			if o.Provider == prov && (prof == providers.RouteAuto || o.Profile == prof) {
				out = append(out, o)
			}
		}
	}
	return out
}

func explicitAliasRoutes(reg *providers.Registry, alias string) []string {
	if r := reg.Routing.ModelRoutes[alias]; len(r) > 0 {
		return r
	}
	for k, r := range reg.Routing.ModelRoutes {
		if id, _, ok := models.Resolve(k); ok && models.AliasOf(id) == alias && len(r) > 0 {
			return r
		}
	}
	return nil
}

func optionTierSlots(p *providers.Provider, o Option, t *router.RouteTable, alias, agentFilter string, now time.Time) []TierSlot {
	if p.Preset == providers.PresetDatabricks {
		return databricksTierSlots(p, o, alias, agentFilter, now)
	}
	if slot, ok := directTierSlot(p, o, t, alias, agentFilter, now); ok {
		return []TierSlot{slot}
	}
	return nil
}

func databricksTierSlots(p *providers.Provider, o Option, alias, agentFilter string, now time.Time) []TierSlot {
	var out []TierSlot
	for _, id := range router.DatabricksBucket(alias) {
		wire := databricksBucketWire(o, p, id, now)
		if wire == "" || !optionServesModel(o, wire) {
			continue
		}
		runner, ok := slotRunner(p, o.Agent, wire, agentFilter)
		if !ok {
			continue
		}
		if resolved, failed, _ := checkServed(runner, p, wire, now); failed == nil {
			wire = cmp.Or(resolved, wire)
			out = append(out, newTierSlot(runner, o, p, alias, wire, ""))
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
	wire := router.SpellServed(p, id, now)
	if _, _, known := models.Resolve(id); !known && wire == id {
		return ""
	}
	return wire
}

func directTierSlot(p *providers.Provider, o Option, t *router.RouteTable, alias, agentFilter string, now time.Time) (TierSlot, bool) {
	cell, _ := t.Cell(o.Agent, alias)
	model := directAliasModel(p, o.Agent, alias, cell.Model)
	if model == "" || !optionServesModel(o, model) {
		return TierSlot{}, false
	}
	runner, ok := slotRunner(p, o.Agent, model, agentFilter)
	if !ok {
		return TierSlot{}, false
	}
	resolved, failed, _ := checkServed(runner, p, model, now)
	if failed != nil {
		return TierSlot{}, false
	}
	effort := ""
	if model == cell.Model {
		effort = cell.Effort
	}
	return newTierSlot(runner, o, p, alias, cmp.Or(resolved, model), effort), true
}

func directAliasModel(p *providers.Provider, agentName, alias, cellModel string) string {
	if alias == models.Fable {
		if agentid.Routing(agentName).AnthropicRoute && p.Preset == "" {
			return models.Fable
		}
		if agentid.Routing(agentName).ResponsesRoute && p.Provider == "openai" {
			return providers.ConcreteModel(agentName, p, "astra")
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

// slotRunner picks the runner for (p, wire): explicit agentFilter, else hybrid (pi for proxy-routed rows, native CLI).
func slotRunner(p *providers.Provider, nativeAgent, wire, agentFilter string) (string, bool) {
	if agentFilter == agentid.Pi {
		return agentid.Pi, piCanRunSlot(p, wire)
	}
	if agentFilter != "" {
		return agentFilter, nativeAgent == agentFilter && nativeCanRunSlot(agentFilter, p, wire)
	}
	if piCanRunSlot(p, wire) {
		return agentid.Pi, true
	}
	if nativeCanRunSlot(nativeAgent, p, wire) {
		return nativeAgent, true
	}
	return "", false
}

func piCanRunSlot(p *providers.Provider, wire string) bool {
	if !CanServe(agentid.Pi, p) {
		return false
	}
	resolved, why := ProfileServes(agentid.Pi, p, wire)
	return why == "" && piMenuHas(p, resolved)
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
	keys := make([]string, len(pool))
	profiles := make([]string, len(pool))
	byKey := make(map[string]TierSlot, len(pool))
	for i, s := range pool {
		keys[i], profiles[i], byKey[s.Key()] = s.Key(), s.Profile, s
	}
	profLoad := router.TierLiveLoad(reg, profiles)
	live := make(map[string]int, len(pool))
	for _, s := range pool {
		live[s.Key()] = profLoad[s.Profile]
	}
	picked, err := router.PickTierKey(tier, keys, live, !Peeking(ctx), now)
	if picked == "" {
		return TierSlot{}, pool, err
	}
	return byKey[picked], pool, err
}

// rotateTierPool spreads untyped auto-agent (and non-claude explicit-agent) dispatches across ready tier slots.
func rotateTierPool(ctx context.Context, o RunOptions) (context.Context, RunOptions, roleNote, bool, error) {
	if !tierRotationEligible(ctx, o) {
		return ctx, o, roleNote{}, false, nil
	}
	reg, err := providers.LoadShared()
	if err != nil {
		return ctx, o, roleNote{}, false, nil
	}
	ov, err := agentconfig.LoadOverlayContext(ctx, "", nil)
	if err != nil || overlayRoutes(ov) {
		return ctx, o, roleNote{}, false, nil
	}
	t, err := router.Load()
	if err != nil {
		return ctx, o, roleNote{}, false, nil
	}
	now := time.Now()
	alias := cmp.Or(tierAlias(ctx, o.Prompt), models.Sonnet)
	tier := cmp.Or(models.AliasTier(alias), "standard")
	agentFilter := tierRotationFilter(o)
	drop := exclusiveDropRows(reg, ov.ProviderMode, cmp.Or(providers.SessionLeadContext(ctx, reg, true), reg.Default))
	pool := filterRegisteredPool(TierPool(reg, t, AvailableOptions(reg, now), tier, agentFilter, now), drop)
	if len(pool) == 0 {
		return ctx, o, roleNote{}, false, nil
	}
	slot, _, perr := pickFromPool(ctx, reg, tier, pool, now)
	if slot.Profile == "" {
		return ctx, o, roleNote{}, false, nil
	}
	o.Agent, o.Model, o.Lead, o.Rotated = slot.Agent, slot.Model, slot.Profile, true
	o.Effort = cmp.Or(o.Effort, slot.Effort)
	ctx = router.WithRotatedLead(ctx, router.RotatedLead{Row: slot.Profile, Drop: drop})
	note := fmt.Sprintf("rotation: tier %s -> %s %s on %s (%d slots ready)", tier, slot.Agent, slot.Model, slot.Profile, len(pool))
	if perr != nil {
		note += " (pick unstamped: " + perr.Error() + ")"
	}
	return ctx, o, roleNote{text: note, account: slot.Account}, true, nil
}

func tierRotationEligible(ctx context.Context, o RunOptions) bool {
	if !o.AgentAuto && (o.Agent == "" || VaultAgentIsClaude(o.Agent)) {
		return false
	}
	if hasTypedTarget(o) {
		return false
	}
	if f, err := fenced(ctx, o); f || err != nil {
		return false
	}
	return o.AgentAuto || agentModelPinContext(ctx, o.Agent) == ""
}

func hasTypedTarget(o RunOptions) bool {
	named := []string{o.Model, o.Provider, o.Lead, o.Account, o.Host, o.SessionID}
	return slices.ContainsFunc(named, func(s string) bool { return s != "" }) || o.AutoModel || o.Direct || !o.Route.IsZero()
}

func tierRotationFilter(o RunOptions) string {
	if len(o.GoogleTools) > 0 {
		return agentid.Gemini
	}
	if o.AgentAuto {
		return ""
	}
	return o.Agent
}

func exclusiveDropRows(reg *providers.Registry, modes map[string]string, session string) []string {
	if len(modes) == 0 {
		return nil
	}
	start := router.RoleProviderOf(reg, session)
	var drop []string
	for prov, mode := range modes {
		if m, _ := router.ParseProviderMode(mode); m == router.ModeExclusive && prov != start {
			drop = append(drop, router.RoleRows(reg, prov)...)
		}
	}
	return drop
}

func filterRegisteredPool(pool []TierSlot, drop []string) []TierSlot {
	return slices.DeleteFunc(slices.Clone(pool), func(s TierSlot) bool {
		if slices.Contains(drop, s.Profile) {
			return true
		}
		eng, err := Lookup(s.Agent)
		return err != nil || eng.Available() != nil
	})
}
