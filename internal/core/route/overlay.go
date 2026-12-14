package route

import "maps"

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
	o.Env = maps.Clone(o.Env)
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
	if delta.Agent != "" {
		o.Agent = delta.Agent
	}
	if delta.Provider != "" || delta.Profile != "" {
		o.Provider, o.Profile, o.Account, o.Auth = delta.Provider, delta.Profile, "", ""
	}
	if delta.Account != "" {
		o.Account = delta.Account
	}
	if delta.Auth != "" {
		o.Auth = delta.Auth
	}
	if delta.Surface != "" {
		o.Surface = delta.Surface
	}
	if delta.Model != "" {
		o.Model = delta.Model
	}
	if delta.Runner != "" {
		o.Runner = delta.Runner
	}
	if delta.Tier != "" {
		o.Tier = delta.Tier
	}
	if delta.Effort != "" {
		o.Effort = delta.Effort
	}
	if delta.Pool != "" {
		o.Pool = delta.Pool
	}
	if delta.Fallback != "" {
		o.Fallback = delta.Fallback
	}
	o.Direct = o.Direct || delta.Direct
	o.Env = maps.Clone(o.Env)
	if len(delta.Env) > 0 {
		if o.Env == nil {
			o.Env = make(map[string]string, len(delta.Env))
		}
		maps.Copy(o.Env, delta.Env)
	}
	return o
}

// IsZero reports whether no selector or env override is set on o.
func (o Overlay) IsZero() bool {
	return o.Agent == "" && o.Provider == "" && o.Profile == "" && o.Account == "" && o.Auth == "" &&
		o.Surface == "" && o.Model == "" && o.Runner == "" && o.Tier == "" && o.Effort == "" &&
		o.Pool == "" && o.Fallback == "" && !o.Direct && len(o.Env) == 0
}
