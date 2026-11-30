package agent

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// Tier pool group selectors accepted by --agent and TierPool.
const (
	GroupAll        = "all"         // every ready slot in the tier (same as "auto" or omitted --agent)
	GroupFirstParty = "first-party" // Claude, OpenAI GPT (excluding gpt-oss), and Gemini across non-hub rows
	GroupNative     = "native"      // Claude models ({haiku, sonnet, opus, fable}) across Anthropic + Databricks rows
	GroupHybrids    = "hybrids"     // hub/aggregator agents: opencode and copilot
)

// TierGroups lists the pool-group selectors accepted by --agent.
var TierGroups = []string{GroupAll, GroupFirstParty, GroupNative, GroupHybrids}

// NormalizeTierGroup maps a tier-pool group name (including "auto") to its canonical group, or "" for non-groups.
func NormalizeTierGroup(name string) string {
	switch name {
	case AutoModel, GroupAll:
		return GroupAll
	case GroupFirstParty, GroupNative, GroupHybrids:
		return name
	}
	return ""
}

// IsTierGroup reports whether name is a tier-pool group selector (including "auto").
func IsTierGroup(name string) bool { return NormalizeTierGroup(name) != "" }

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
	asked := models.TierAliases[tier]
	i := slices.Index(tierLadder, asked)
	if i < 0 {
		return nil
	}
	up := slices.Clone(tierLadder[:i])
	slices.Reverse(up)
	for _, alias := range append(slices.Clone(tierLadder[i:]), up...) {
		if pool := tierAliasPool(reg, t, rows, alias, selector, now); len(pool) > 0 {
			return pool
		}
	}
	return nil
}

func parsePoolSelector(selector string) (group, agentFilter string) {
	if selector == "" {
		return GroupAll, ""
	}
	if g := NormalizeTierGroup(selector); g != "" {
		return g, ""
	}
	return "", selector
}

func tierAliasPool(reg *providers.Registry, t *router.RouteTable, rows []Option, alias, selector string, now time.Time) []TierSlot {
	group, agentFilter := parsePoolSelector(selector)
	ordered := tierPoolRows(reg, rows, alias)
	var out []TierSlot
	seen := map[string]bool{}
	piCache := map[string]bool{}
	for _, o := range ordered {
		if !optionMatchesGroup(o, group) {
			continue
		}
		p := reg.Row(o.Profile)
		if p == nil {
			continue
		}
		piOK, cached := piCache[o.Profile]
		if !cached {
			piOK = CanServe(agentid.Pi, p)
			piCache[o.Profile] = piOK
		}
		for _, slot := range optionTierSlots(p, piOK, o, t, alias, group, agentFilter, now) {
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

func optionMatchesGroup(o Option, group string) bool {
	hub := o.Agent == agentid.Copilot || o.Agent == agentid.OpenCode || o.Provider == "github" || o.Provider == "opencode"
	switch group {
	case GroupHybrids:
		return hub
	case GroupNative, GroupFirstParty:
		return !hub
	}
	return true
}

func modelMatchesGroup(model, group string) bool {
	switch group {
	case GroupNative:
		return models.FamilyKind(model) == models.FamilyClaude
	case GroupFirstParty:
		return isFirstPartyModel(model)
	}
	return true
}

func isHubSlot(s TierSlot) bool {
	return s.Source == agentid.Copilot || s.Source == agentid.OpenCode || s.Provider == "github" || s.Provider == "opencode"
}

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
	for _, k := range slices.Sorted(maps.Keys(reg.Routing.ModelRoutes)) {
		if r := reg.Routing.ModelRoutes[k]; len(r) > 0 {
			if id, _, ok := models.Resolve(k); ok && models.AliasOf(id) == alias {
				return r
			}
		}
	}
	return nil
}

func optionTierSlots(p *providers.Provider, piOK bool, o Option, t *router.RouteTable, alias, group, agentFilter string, now time.Time) []TierSlot {
	if p.Preset == providers.PresetDatabricks {
		return databricksTierSlots(p, piOK, o, alias, group, agentFilter, now)
	}
	if slot, ok := directTierSlot(p, piOK, o, t, alias, group, agentFilter, now); ok {
		return []TierSlot{slot}
	}
	return nil
}

func databricksTierSlots(p *providers.Provider, piOK bool, o Option, alias, group, agentFilter string, now time.Time) []TierSlot {
	var out []TierSlot
	for _, id := range router.DatabricksBucket(alias) {
		wire := databricksBucketWire(o, p, id, now)
		if wire == "" || (alias == models.Fable && models.FamilyKind(wire) == models.FamilyClaude) {
			continue // Databricks workspaces never serve Claude Fable (role.go, pick.go)
		}
		if !modelMatchesGroup(wire, group) || !optionServesModel(o, wire) {
			continue
		}
		if runner, resolved, ok := resolveSlotRunner(p, piOK, o.Agent, wire, agentFilter, now); ok {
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

func directTierSlot(p *providers.Provider, piOK bool, o Option, t *router.RouteTable, alias, group, agentFilter string, now time.Time) (TierSlot, bool) {
	cell, _ := t.Cell(o.Agent, alias)
	model := directAliasModel(p, o.Agent, alias, cell.Model)
	if model == "" || !modelMatchesGroup(model, group) || !optionServesModel(o, model) {
		return TierSlot{}, false
	}
	runner, resolved, ok := resolveSlotRunner(p, piOK, o.Agent, model, agentFilter, now)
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

// resolveSlotRunner picks and validates the runner once (eliminating duplicate ProfileServes calls).
func resolveSlotRunner(p *providers.Provider, piOK bool, nativeAgent, wire, agentFilter string, now time.Time) (string, string, bool) {
	if agentFilter == agentid.Pi {
		return validatePiSlot(p, piOK, wire, now)
	}
	if agentFilter != "" {
		if nativeAgent != agentFilter {
			return "", "", false
		}
		return validateNativeSlot(agentFilter, p, wire, now)
	}
	if runner, resolved, ok := validatePiSlot(p, piOK, wire, now); ok {
		return runner, resolved, true
	}
	return validateNativeSlot(nativeAgent, p, wire, now)
}

func validatePiSlot(p *providers.Provider, piOK bool, wire string, now time.Time) (string, string, bool) {
	if !piOK {
		return "", "", false
	}
	resolved, failed, _ := checkServed(agentid.Pi, p, wire, now)
	if failed != nil {
		return "", "", false
	}
	resolved = cmp.Or(resolved, wire)
	if !piMenuHas(p, resolved) {
		return "", "", false
	}
	return agentid.Pi, resolved, true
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
	profLoad := router.TierLiveLoad(reg, profiles)
	live := make(map[string]int, len(band))
	for _, s := range band {
		live[s.Key()] = profLoad[s.Profile]
	}
	picked, err := router.PickTierKey(tier, keys, live, !Peeking(ctx), now)
	if picked == "" {
		return TierSlot{}, pool, err
	}
	return byKey[picked], pool, err
}

// subscriptionBand rotates subscription/flat slots before metered API keys, spilling over when none are ready.
func subscriptionBand(pool []TierSlot) []TierSlot {
	var subs []TierSlot
	for _, s := range pool {
		if s.Billing != router.BillCredits {
			subs = append(subs, s)
		}
	}
	if len(subs) > 0 {
		return subs
	}
	return pool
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
	stay, drop := exclusivePoolScope(reg, ov.ProviderMode, cmp.Or(providers.SessionLeadContext(ctx, reg, true), reg.Default))
	pool := filterRegisteredPool(TierPool(reg, t, AvailableOptions(reg, now), tier, agentFilter, now), stay, drop)
	if len(pool) == 0 {
		return ctx, o, roleNote{}, false, nil
	}
	slot, _, perr := pickFromPool(ctx, reg, tier, pool, now)
	if slot.Profile == "" {
		return ctx, o, roleNote{}, false, nil
	}
	o.Agent, o.Model, o.Rotated = slot.Agent, slot.Model, true
	o.Effort = cmp.Or(o.Effort, slot.Effort)
	if len(stay) > 0 {
		o.Provider, o.Lead = slot.Profile, "" // stay on the exclusive provider; no ladder hop may leave it
	} else {
		o.Lead = slot.Profile
		ctx = router.WithRotatedLead(ctx, router.RotatedLead{Row: slot.Profile, Drop: drop})
	}
	note := fmt.Sprintf("rotation: tier %s -> %s %s on %s (%d slots ready)", tier, slot.Agent, slot.Model, slot.Profile, len(pool))
	if perr != nil {
		note += " (pick unstamped: " + perr.Error() + ")"
	}
	return ctx, o, roleNote{text: note, account: slot.Account}, true, nil
}

func tierRotationEligible(ctx context.Context, o RunOptions) bool {
	if o.AgentGroup == "" && (o.Agent == "" || VaultAgentIsClaude(o.Agent)) {
		return false
	}
	if hasTypedTarget(o) {
		return false
	}
	if f, err := fenced(ctx, o); f || err != nil {
		return false
	}
	return o.AgentGroup != "" || agentModelPinContext(ctx, o.Agent) == ""
}

func hasTypedTarget(o RunOptions) bool {
	named := []string{o.Model, o.Provider, o.Lead, o.Account, o.Host, o.SessionID}
	return slices.ContainsFunc(named, func(s string) bool { return s != "" }) || o.AutoModel || o.Direct || !o.Route.IsZero()
}

func tierRotationFilter(o RunOptions) string {
	if len(o.GoogleTools) > 0 {
		return agentid.Gemini
	}
	if o.AgentGroup != "" {
		return o.AgentGroup
	}
	return o.Agent
}

// exclusivePoolScope bounds pool under providerMode: starting on an exclusive provider stays on its rows only.
func exclusivePoolScope(reg *providers.Registry, modes map[string]string, session string) (stay, drop []string) {
	if len(modes) == 0 {
		return nil, nil
	}
	start := router.RoleProviderOf(reg, session)
	if m, _ := router.ParseProviderMode(modes[start]); start != "" && m == router.ModeExclusive {
		return router.RoleRows(reg, start), nil
	}
	for prov, mode := range modes {
		if m, _ := router.ParseProviderMode(mode); m == router.ModeExclusive {
			drop = append(drop, router.RoleRows(reg, prov)...)
		}
	}
	return nil, drop
}

func filterRegisteredPool(pool []TierSlot, stay, drop []string) []TierSlot {
	avail := map[string]bool{}
	return slices.DeleteFunc(slices.Clone(pool), func(s TierSlot) bool {
		if len(stay) > 0 && !slices.Contains(stay, s.Profile) || slices.Contains(drop, s.Profile) {
			return true
		}
		ok, checked := avail[s.Agent]
		if !checked {
			eng, err := Lookup(s.Agent)
			ok = err == nil && eng.Available() == nil
			avail[s.Agent] = ok
		}
		return !ok
	})
}
