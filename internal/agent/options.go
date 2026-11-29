package agent

import (
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/routing/agentid"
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
	Models   []string `json:"models"`         // READY, unheld ids from a fresh Databricks listing; null = own catalog, [] = none ready
	Held     []string `json:"held,omitempty"` // own-catalog rows (nil Models): model ids on a live hold, to skip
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
		why := optionNotReady(p, st, now)
		models, held := readyModels(p, st, now), []string(nil)
		if models == nil {
			held = heldModels(p, st, now)
		}
		for _, a := range agents {
			if optionServes(a, p) {
				out = append(out, Option{Agent: a, Provider: p.Provider, Profile: p.Name, Billing: router.DefaultBilling(p),
					Ready: why == "", Reason: why, Models: models, Held: held})
			}
		}
	}
	return out
}

// optionServes is CanServe plus claude, which runs on its own login row or any row with an Anthropic route.
func optionServes(agent string, p *providers.Provider) bool {
	if agent != agentid.Claude {
		return CanServe(agent, p)
	}
	_, anthropic := p.Route(providers.ProtocolAnthropic)
	return p.Auth.Login == agentid.Claude || p.Auth.Login == "" && anthropic
}

// optionNotReady is RowNotReady plus the stored auth mark and quota exhaustion; "" when the row can run now.
func optionNotReady(p *providers.Provider, st router.State, now time.Time) string {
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
