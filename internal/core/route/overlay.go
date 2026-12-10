package route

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
