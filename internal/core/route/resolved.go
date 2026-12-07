package route

import "strings"

// Resolved is an execution target with no ambient defaults and no credential bytes.
type Resolved struct {
	Agent    AgentID    `json:"agent"`
	Provider ProviderID `json:"provider"`
	Profile  ProfileID  `json:"profile"`
	Login    LoginID    `json:"login"`
	Model    ModelID    `json:"model"`
	Served   ModelID    `json:"served,omitempty"` // the id the provider serves Model under, for labels and logs
	Wire     Wire       `json:"wire"`
	Runner   Runner     `json:"runner"`
	Surface  Surface    `json:"surface"`
	Tier     Tier       `json:"tier,omitempty"`
	Effort   Effort     `json:"effort,omitempty"`
	Endpoint string     `json:"endpoint,omitempty"`
	ViaProxy bool       `json:"via_proxy"`
	Direct   bool       `json:"direct"`
	Exposure string     `json:"exposure"` // reach.Exposure spelling; a label, never a new direct-route restriction
}

// Valid checks structural consistency, not availability; tier and effort may be absent on explicit model routes.
func (r Resolved) Valid() bool {
	checks := []bool{
		r.Agent.Valid(),
		r.Provider.Valid(),
		r.Profile.Valid(),
		r.Login.Valid(),
		r.Login == r.Provider.Login(r.Profile),
		r.Model.Valid(),
		r.Wire.Valid(),
		r.Runner.Valid(),
		r.Surface.Valid(),
		r.Tier == "" || r.Tier.Valid(),
		r.Effort == "" || r.Effort.Valid(),
		!r.ViaProxy || !r.Direct,
	}
	for _, valid := range checks {
		if !valid {
			return false
		}
	}
	return true
}

// ID derives identity from the route coordinates; wire, runner and effort are not RouteID components.
func (r Resolved) ID() RouteID {
	return r.Provider.Login(r.Profile).Route(r.Agent, r.Model)
}

// DisplayModel returns the full provider-served model id for logs and UI (e.g. databricks-claude-opus-5-5).
func (r Resolved) DisplayModel() string {
	if r.Served != "" {
		return string(r.Served)
	}
	m := string(r.Model)
	if m == "" || r.Provider != ProviderDatabricks || strings.HasPrefix(m, "databricks-") {
		return m
	}
	for _, fam := range []string{"claude-", "gpt-", "gemini-", "kimi-", "glm-"} {
		if strings.HasPrefix(m, fam) {
			return "databricks-" + m
		}
	}
	return m
}
