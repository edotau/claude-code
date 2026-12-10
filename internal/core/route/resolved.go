package route

import (
	"fmt"
	"slices"
	"strings"
)

// Resolved is an execution target with no ambient defaults and no credential bytes.
type Resolved struct {
	Agent        AgentID           `json:"agent"`
	Provider     ProviderID        `json:"provider"`
	Profile      ProfileID         `json:"profile"`
	Login        LoginID           `json:"login"`
	Model        ModelID           `json:"model"`
	Served       ModelID           `json:"served,omitempty"` // the id the provider serves Model under, for labels and logs
	Wire         Wire              `json:"wire"`
	Runner       Runner            `json:"runner"`
	Surface      Surface           `json:"surface"`
	Tier         Tier              `json:"tier,omitempty"`
	Effort       Effort            `json:"effort,omitempty"`
	Endpoint     string            `json:"endpoint,omitempty"`
	ViaProxy     bool              `json:"via_proxy"`
	Direct       bool              `json:"direct"`
	Exposure     string            `json:"exposure"` // reach.Exposure spelling; a label, never a new direct-route restriction
	EndpointSpec *EndpointSpec     `json:"endpoint_spec,omitempty"`
	AuthSpec     *AuthSpec         `json:"auth_spec,omitempty"`
	ModelNaming  *ModelNamingSpec  `json:"model_naming,omitempty"`
	Binding      *AgentBindingSpec `json:"agent_binding,omitempty"`
}

// EndpointInfo returns a cloned copy of EndpointSpec, or the zero value when unset.
func (r Resolved) EndpointInfo() EndpointSpec {
	if r.EndpointSpec == nil {
		return EndpointSpec{}
	}
	return r.EndpointSpec.Clone()
}

// AuthInfo returns a cloned copy of AuthSpec, or the zero value when unset.
func (r Resolved) AuthInfo() AuthSpec {
	if r.AuthSpec == nil {
		return AuthSpec{}
	}
	return r.AuthSpec.Clone()
}

// NamingInfo returns a cloned copy of ModelNamingSpec, or the zero value when unset.
func (r Resolved) NamingInfo() ModelNamingSpec {
	if r.ModelNaming == nil {
		return ModelNamingSpec{}
	}
	return r.ModelNaming.Clone()
}

// AgentBinding returns a cloned copy of Binding, or the zero value when unset.
func (r Resolved) AgentBinding() AgentBindingSpec {
	if r.Binding == nil {
		return AgentBindingSpec{}
	}
	return r.Binding.Clone()
}

// Clone returns a copy of r whose attached row specs share no maps or slices with the receiver.
func (r Resolved) Clone() Resolved {
	if r.EndpointSpec != nil {
		e := r.EndpointSpec.Clone()
		r.EndpointSpec = &e
	}
	if r.AuthSpec != nil {
		a := r.AuthSpec.Clone()
		r.AuthSpec = &a
	}
	if r.ModelNaming != nil {
		m := r.ModelNaming.Clone()
		r.ModelNaming = &m
	}
	if r.Binding != nil {
		b := r.Binding.Clone()
		r.Binding = &b
	}
	return r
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

// Validate reports the identity fields a resolved model must carry together: provider, profile, login, the plain and
// served ids, and the endpoint base URL it is sent to; a launch refuses a route missing any of them up front.
func (r Resolved) Validate() error {
	var missing []string
	for name, empty := range map[string]bool{
		"provider": r.Provider == "", "profile": r.Profile == "", "login": r.Login == "", "model": r.Model == "",
		"served": r.DisplayModel() == "", "endpoint": r.EndpointSpec == nil || r.EndpointSpec.BaseURL == "",
	} {
		if empty {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	return fmt.Errorf("route %s·%s/%s is missing %s", r.Provider, r.Profile, r.Model, strings.Join(missing, ", "))
}

// DisplayModel returns the full provider-served model id for logs and UI (e.g. databricks-claude-opus-5-5).
func (r Resolved) DisplayModel() string {
	if r.Served != "" {
		return string(r.Served)
	}
	if r.Model == "" {
		return ""
	}
	if r.ModelNaming != nil {
		return string(r.ModelNaming.FormatServed(r.Model))
	}
	m := string(r.Model)
	if r.Provider != ProviderDatabricks || strings.HasPrefix(m, "databricks-") || strings.HasPrefix(m, "system.ai.") {
		return m
	}
	if r.Surface == SurfaceGateway {
		return "system.ai." + m
	}
	return "databricks-" + m
}
