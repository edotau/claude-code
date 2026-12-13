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
	Surface  Surface           `json:"surface,omitempty"`
	Model    ModelID           `json:"model,omitempty"`
	Runner   Runner            `json:"runner,omitempty"`
	Tier     Tier              `json:"tier,omitempty"`
	Effort   Effort            `json:"effort,omitempty"`
	Pool     Pool              `json:"pool,omitempty"`
	Fallback FallbackMode      `json:"fallback,omitempty"`
	Direct   bool              `json:"direct,omitempty"`
	Env      map[string]string `json:"env,omitempty"` // non-secret values or vault references, never credential bytes
}

// Clone returns a copy of o that shares no env map with the receiver.
func (o Overlay) Clone() Overlay {
	if len(o.Env) > 0 {
		o.Env = maps.Clone(o.Env)
	}
	return o
}

// Valid checks supplied selectors without choosing defaults or imposing agent/provider compatibility policy.
func (o Overlay) Valid() bool {
	return (o.Agent == "" || o.Agent.Valid()) &&
		(o.Provider == "" || o.Provider.Valid()) &&
		(o.Profile == "" || o.Profile.Valid()) &&
		(o.Account == "" || Account(o.Account).Valid()) &&
		(o.Auth == "" || o.Auth.Valid()) &&
		(o.Surface == "" || o.Surface.Valid()) &&
		(o.Model == "" || o.Model.Valid()) &&
		(o.Runner == "" || o.Runner.Valid() || o.Runner == RunnerAuto) &&
		(o.Tier == "" || o.Tier.Valid()) &&
		(o.Effort == "" || o.Effort.Valid()) &&
		(o.Pool == "" || o.Pool.Valid()) &&
		(o.Fallback == "" || o.Fallback.Valid())
}

// Merge applies non-empty delta selectors onto o; changing Provider or Profile clears stale identity fields.
func (o Overlay) Merge(delta Overlay) Overlay {
	out := o.Clone()
	out.Agent = cmp.Or(delta.Agent, out.Agent)
	if delta.Provider != "" || delta.Profile != "" {
		out.Provider, out.Profile, out.Account, out.Auth = delta.Provider, delta.Profile, "", ""
	}
	out.Account = cmp.Or(delta.Account, out.Account)
	out.Auth = cmp.Or(delta.Auth, out.Auth)
	out.Surface = cmp.Or(delta.Surface, out.Surface)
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
		o.Surface == "" && o.Model == "" && o.Runner == "" && o.Tier == "" && o.Effort == "" &&
		o.Pool == "" && o.Fallback == "" && !o.Direct && len(o.Env) == 0
}
