package route

import (
	"cmp"
	"maps"
)

// Overlay is the shared launch and dispatch request schema; empty selectors defer to the resolver.
type Overlay struct {
	Agent    AgentID           `json:"agent,omitempty"`
	Provider ProviderID        `json:"provider,omitempty"`
	Profile  ProfileID         `json:"profile,omitempty"`
	Account  string            `json:"account,omitempty"`
	Auth     AuthMode          `json:"auth,omitempty"`
	Model    ModelID           `json:"model,omitempty"`
	Runner   Runner            `json:"runner,omitempty"`
	Tier     Tier              `json:"tier,omitempty"`
	Effort   Effort            `json:"effort,omitempty"`
	Pool     Pool              `json:"pool,omitempty"`
	Fallback FallbackMode      `json:"fallback,omitempty"`
	Direct   bool              `json:"direct,omitempty"`
	Env      map[string]string `json:"env,omitempty"` // non-secret values or vault references, never credential bytes
}

// Valid checks supplied selectors without choosing defaults or imposing agent/provider compatibility policy.
func (o Overlay) Valid() bool {
	selectors := []struct {
		value string
		valid bool
	}{
		{string(o.Agent), o.Agent.Valid()},
		{string(o.Provider), o.Provider.Valid()},
		{string(o.Profile), o.Profile.Valid()},
		{o.Account, Account(o.Account).Valid()},
		{string(o.Auth), o.Auth.Valid()},
		{string(o.Model), o.Model.Valid()},
		{string(o.Runner), o.Runner.Valid() || o.Runner == RunnerAuto},
		{string(o.Tier), o.Tier.Valid()},
		{string(o.Effort), o.Effort.Valid()},
		{string(o.Pool), o.Pool.Valid()},
		{string(o.Fallback), o.Fallback.Valid()},
	}
	for _, selector := range selectors {
		if selector.value != "" && !selector.valid {
			return false
		}
	}
	return true
}

// Merge applies non-empty delta selectors onto o; changing Provider or Profile clears stale identity fields.
func (o Overlay) Merge(delta Overlay) Overlay {
	out := o
	if len(o.Env) > 0 {
		out.Env = maps.Clone(o.Env)
	}
	out.Agent = cmp.Or(delta.Agent, out.Agent)
	if delta.Provider != "" || delta.Profile != "" {
		out.Provider, out.Profile, out.Account, out.Auth = delta.Provider, delta.Profile, "", ""
	}
	out.Account = cmp.Or(delta.Account, out.Account)
	out.Auth = cmp.Or(delta.Auth, out.Auth)
	out.Model = cmp.Or(delta.Model, out.Model)
	out.Runner = cmp.Or(delta.Runner, out.Runner)
	out.Tier = cmp.Or(delta.Tier, out.Tier)
	out.Effort = cmp.Or(delta.Effort, out.Effort)
	out.Pool = cmp.Or(delta.Pool, out.Pool)
	out.Fallback = cmp.Or(delta.Fallback, out.Fallback)
	out.Direct = out.Direct || delta.Direct
	if len(delta.Env) > 0 {
		if out.Env == nil {
			out.Env = make(map[string]string, len(delta.Env))
		}
		maps.Copy(out.Env, delta.Env)
	}
	return out
}

// IsZero reports whether no selector or env override is set on o.
func (o Overlay) IsZero() bool {
	return o.Agent == "" && o.Provider == "" && o.Profile == "" && o.Account == "" && o.Auth == "" &&
		o.Model == "" && o.Runner == "" && o.Tier == "" && o.Effort == "" && o.Pool == "" &&
		o.Fallback == "" && !o.Direct && len(o.Env) == 0
}
