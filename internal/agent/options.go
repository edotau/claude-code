package agent

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
	"github.com/edotau/claude-code/internal/routing/served"
)

// Option is one place a dispatch could run: an agent on a provider row, judged from stored facts only.
type Option struct {
	Agent    string   `json:"agent"`
	Provider string   `json:"provider"`
	Profile  string   `json:"profile"`
	Billing  string   `json:"billing"`
	Ready    bool     `json:"ready"`
	Reason   string   `json:"reason,omitempty"`
	Models   []string `json:"models"`            // READY, unheld ids from a fresh Databricks listing; null = own catalog, [] = none ready
	Held     []string `json:"held,omitempty"`    // own-catalog rows (nil Models): model ids on a live hold, to skip
	Catalog  []string `json:"catalog,omitempty"` // own-catalog rows (nil Models): p's own alias models, never a shared cell's model this row cannot serve
}

var optionsMemo struct {
	sync.Mutex
	gen  router.Generation
	reg  *providers.Registry
	rows []Option
}

// AvailableOptions lists every agent x registry row it serves, ready or not; reused while the state generation holds.
func AvailableOptions(reg *providers.Registry, now time.Time) []Option {
	optionsMemo.Lock()
	defer optionsMemo.Unlock()
	if optionsMemo.reg == reg && optionsMemo.gen.Holds(now) {
		return slices.Clone(optionsMemo.rows)
	}
	gen := router.TakeGeneration(now)
	rows := buildOptions(reg, router.LoadState(), now)
	optionsMemo.gen, optionsMemo.reg, optionsMemo.rows = gen, reg, rows
	return slices.Clone(rows)
}

func buildOptions(reg *providers.Registry, st router.State, now time.Time) []Option {
	agents := append([]string{agentid.Claude}, DefaultAgents...)
	var out []Option
	for _, name := range reg.Names() {
		p := reg.Providers[name]
		why := OptionNotReady(p, st, now)
		models, held, catalog := readyModels(p, st, now), []string(nil), []string(nil)
		if models == nil {
			held, catalog = heldModels(p, st, now), ownCatalog(p)
		}
		for _, a := range agents {
			if OptionServes(a, p) {
				out = append(out, Option{Agent: a, Provider: p.Provider, Profile: p.Name, Billing: router.DefaultBilling(p),
					Ready: why == "", Reason: why, Models: models, Held: held, Catalog: catalog})
			}
		}
	}
	return out
}

// OptionServes is CanServe plus claude, which runs on its own login row or any row with an Anthropic route.
func OptionServes(agent string, p *providers.Provider) bool {
	if agent != agentid.Claude {
		return CanServe(agent, p)
	}
	_, anthropic := p.Route(providers.ProtocolAnthropic)
	return p.Auth.Login == agentid.Claude || p.Auth.Login == "" && anthropic
}

// OptionNotReady is RowNotReady plus the stored auth mark, quota exhaustion and account cooling; "" when ready now.
func OptionNotReady(p *providers.Provider, st router.State, now time.Time) string {
	if why := router.RowNotReady(p); why != "" {
		return why
	}
	account := router.AccountOf(p)
	if reason, marked := st.AuthMarked(account, now); marked {
		return "is auth-marked: " + reason
	}
	if e := st[account]; e.Status(now) == router.StateExhausted {
		return "quota exhausted until " + e.Until(now).Format(time.RFC3339)
	}
	if until := st.CoolingUntil(account); until.After(now) {
		return "is cooling until " + until.Format(time.RFC3339)
	}
	return ""
}

// readyModels is a Databricks row's READY, unheld served ids from a fresh listing; nil for other rows or a cold one.
func readyModels(p *providers.Provider, st router.State, now time.Time) []string {
	if p.Preset != providers.PresetDatabricks {
		return nil
	}
	s, ok := served.FreshShared(p.Name, now)
	if !ok {
		return nil
	}
	account := router.AccountOf(p)
	out := []string{}
	for _, m := range s.Models {
		if !m.IsReady() || st.ModelDead(account, m.ID, now) || st.ModelCoolingUntil(account, m.ID).After(now) {
			continue
		}
		if ready, fresh := router.ServedReady(p, m.ID, now); fresh && !ready {
			continue // an unserved mark
		}
		out = append(out, m.ID)
	}
	return out
}

// ownCatalog is p's own alias models, minus a hub's own-router sentinel (e.g. copilot's "auto").
func ownCatalog(p *providers.Provider) []string {
	catalog := slices.Compact(slices.Sorted(maps.Values(p.Models)))
	return slices.DeleteFunc(catalog, func(m string) bool { return m == AutoModel })
}

// heldModels is the sorted model keys with a live quota-dead or per-model cooling mark on p's account.
func heldModels(p *providers.Provider, st router.State, now time.Time) []string {
	e := st[router.AccountOf(p)]
	var out []string
	for _, marks := range []map[string]time.Time{e.ModelDead, e.Cooling} {
		for key, until := range marks {
			if key != "·" && until.After(now) && !slices.Contains(out, key) {
				out = append(out, key)
			}
		}
	}
	slices.Sort(out)
	return out
}

// routeOrder: ready rows in routes order, deduped per provider·profile (or agent·provider·profile when byAgent).
func routeOrder(rows []Option, routes []string, byAgent bool, keep func(Option) bool) []Option {
	var out []Option
	type key struct{ agent, prov, prof string }
	seen := map[key]bool{}
	for _, e := range routes {
		prov, prof, ok := providers.SplitModelRoute(e)
		if !ok {
			continue
		}
		for _, o := range rows {
			if !routeMatches(o, prov, prof, keep) {
				continue
			}
			k := key{prov: o.Provider, prof: o.Profile}
			if byAgent {
				k.agent = o.Agent
			}
			if !seen[k] {
				seen[k] = true
				out = append(out, o)
			}
		}
	}
	return out
}

func routeMatches(o Option, prov, prof string, keep func(Option) bool) bool {
	if !o.Ready || o.Provider != prov || (prof != providers.RouteAuto && o.Profile != prof) {
		return false
	}
	return keep == nil || keep(o)
}

// tierLadder is the aliases strongest first; a tier with no servable row steps down, then up, each step noted.
var tierLadder = []string{models.Fable, models.Opus, models.Sonnet, models.Haiku}

// tierStepOrder returns tier's alias followed by lower then higher aliases on tierLadder; nil for unknown tiers.
func tierStepOrder(tier string) ([]string, string) {
	asked := models.TierAliases[tier]
	i := slices.Index(tierLadder, asked)
	if i < 0 {
		return nil, ""
	}
	up := slices.Clone(tierLadder[:i])
	slices.Reverse(up)
	return append(slices.Clone(tierLadder[i:]), up...), asked
}

// explicitAliasRoutes returns routing.modelRoutes for alias or its canonical Claude id backing key.
func explicitAliasRoutes(reg *providers.Registry, alias string) []string {
	if r := reg.Routing.ModelRoutes[alias]; len(r) > 0 {
		return r
	}
	for _, k := range slices.Sorted(maps.Keys(reg.Routing.ModelRoutes)) { // a Claude id key backs its alias
		if r := reg.Routing.ModelRoutes[k]; len(r) > 0 {
			if id, _, ok := models.Resolve(k); ok && models.AliasOf(id) == alias {
				return r
			}
		}
	}
	return nil
}

// optionServesModel: a listed row needs the model among its unheld ids, an own-catalog row its own catalog too.
func optionServesModel(o Option, model string) bool {
	if o.Models != nil {
		return slices.ContainsFunc(o.Models, func(id string) bool {
			return (models.SameModel(id, model) || models.FamilyOf(id) == model) && !heldBy(o.Held, id)
		})
	}
	if len(o.Catalog) > 0 && !slices.ContainsFunc(o.Catalog, func(id string) bool {
		return models.SameModel(id, model) || models.FamilyOf(id) == model
	}) {
		return false
	}
	return !heldBy(o.Held, model)
}

// heldBy: a hold names one version (that id only) or a family alias (every id of the family).
func heldBy(held []string, id string) bool {
	return slices.ContainsFunc(held, func(h string) bool { return models.SameModel(h, id) || models.FamilyOf(id) == h })
}
