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
	Models   []string `json:"models,omitempty"` // READY ids from a fresh Databricks listing; nil = the row's own catalog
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
		why, models := optionNotReady(p, st, now), readyModels(p, now)
		for _, a := range agents {
			if optionServes(a, p) {
				out = append(out, Option{Agent: a, Provider: p.Provider, Profile: p.Name, Billing: router.DefaultBilling(p),
					Ready: why == "", Reason: why, Models: models})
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

// readyModels is a Databricks row's READY served ids from a fresh listing; nil for other rows or a cold listing.
func readyModels(p *providers.Provider, now time.Time) []string {
	if p.Preset != providers.PresetDatabricks {
		return nil
	}
	s, ok := served.FreshShared(p.Name, now)
	if !ok {
		return nil
	}
	var out []string
	for _, m := range s.Models {
		if m.IsReady() {
			out = append(out, m.ID)
		}
	}
	return out
}
