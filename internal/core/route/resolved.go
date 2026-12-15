package route

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// Resolved is an execution target with no ambient defaults and no credential bytes.
type Resolved struct {
	Agent    AgentID    `json:"agent"`
	Provider ProviderID `json:"provider"`
	Profile  ProfileID  `json:"profile"`
	Login    LoginID    `json:"login"`
	Auth     string     `json:"auth,omitempty"` // reach.AuthKind spelling of the resolved principal lane
	Model    ModelID    `json:"model"`
	Served   ModelID    `json:"served,omitempty"` // the id the provider serves Model under, for labels and logs
	// CLIModel is the model argument a launch hands the vendor CLI: the served id, that id with its [1m] marker, or an
	// alias only the CLI can act on (opusplan).
	CLIModel string  `json:"cli_model,omitempty"`
	Wire     Wire    `json:"wire"`
	Runner   Runner  `json:"runner"`
	Surface  Surface `json:"surface"`
	Tier     Tier    `json:"tier,omitempty"`
	Effort   Effort  `json:"effort,omitempty"`
	// ContextWindow is the largest prompt the endpoint accepts and MaxOutput its longest reply, in tokens; 0 is unknown.
	ContextWindow int               `json:"context_window,omitempty"`
	MaxOutput     int               `json:"max_output,omitempty"`
	Endpoint      string            `json:"endpoint,omitempty"`
	ViaProxy      bool              `json:"via_proxy"`
	Direct        bool              `json:"direct"`
	Exposure      string            `json:"exposure"` // reach.Exposure spelling; a label, never a new direct-route restriction
	EndpointSpec  *EndpointSpec     `json:"endpoint_spec,omitempty"`
	AuthSpec      *AuthSpec         `json:"auth_spec,omitempty"`
	ModelNaming   *ModelNamingSpec  `json:"model_naming,omitempty"`
	Binding       *AgentBindingSpec `json:"agent_binding,omitempty"`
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

// PrincipalAuth returns Auth when set, else AuthSpec.Kind when attached.
func (r Resolved) PrincipalAuth() string {
	if r.Auth != "" {
		return r.Auth
	}
	if r.AuthSpec != nil {
		return r.AuthSpec.Kind
	}
	return ""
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
	return r.Agent.Valid() &&
		r.Provider.Valid() &&
		r.Profile.Valid() &&
		r.Login.matches(r.Provider, r.Profile) &&
		r.Model.Valid() &&
		r.Wire.Valid() &&
		r.Runner.Valid() &&
		r.Surface.Valid() &&
		(r.Tier == "" || r.Tier.Valid()) &&
		(r.Effort == "" || r.Effort.Valid()) &&
		(!r.ViaProxy || !r.Direct)
}

// ID derives identity from the route coordinates; wire, runner and effort are not RouteID components.
func (r Resolved) ID() RouteID {
	return r.Provider.Login(r.Profile).Route(r.Agent, r.Model)
}

// Validate reports the identity fields a resolved model must carry together: provider, profile, login, the plain and
// served ids, and the endpoint base URL it is sent to; a launch refuses a route missing any of them up front.
func (r Resolved) Validate() error {
	hasServed := r.Served != "" || r.Model != ""
	hasEndpoint := r.EndpointSpec != nil && r.EndpointSpec.BaseURL != ""
	if r.Provider != "" && r.Profile != "" && r.Login != "" && r.Model != "" && hasServed && hasEndpoint {
		return nil
	}
	var missing []string
	for name, empty := range map[string]bool{
		"provider": r.Provider == "", "profile": r.Profile == "", "login": r.Login == "", "model": r.Model == "",
		"served": r.DisplayModel() == "", "endpoint": !hasEndpoint,
	} {
		if empty {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	return fmt.Errorf("route %s/%s is missing %s", r.Provider.Label(r.Profile), r.Model, strings.Join(missing, ", "))
}

// Label joins the non-empty provider and profile with "·", so a missing side leaves no dangling separator.
func (provider ProviderID) Label(profile ProfileID) string {
	parts := make([]string, 0, 2)
	for _, p := range []string{string(provider), string(profile)} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "·")
}

// On is " on <label>" for a message, or "" when both sides are empty.
func (provider ProviderID) On(profile ProfileID) string {
	if label := provider.Label(profile); label != "" {
		return " on " + label
	}
	return ""
}

// Complete is the strict check a stored session route passes: Validate's identity fields, a valid shape, and the
// model argument, exposure, endpoint and auth row the launch settled. One missing field fails the whole value, so a
// partial route is never resumed onto some other account, profile or model.
func (r Resolved) Complete() error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.Agent != "" && r.Served != "" && r.CLIModel != "" && r.Wire != "" &&
		r.Runner != "" && r.Surface != "" && r.Exposure != "" && r.Endpoint != "" && r.AuthSpec != nil {
		if !r.Valid() {
			return fmt.Errorf("route %s·%s/%s has an invalid field", r.Provider, r.Profile, r.Model)
		}
		return nil
	}
	var missing []string
	for name, empty := range map[string]bool{
		"agent": r.Agent == "", "served": r.Served == "", "cli_model": r.CLIModel == "", "wire": r.Wire == "",
		"runner": r.Runner == "", "surface": r.Surface == "", "exposure": r.Exposure == "",
		"endpoint": r.Endpoint == "", "auth_spec": r.AuthSpec == nil,
	} {
		if empty {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	return fmt.Errorf("route %s/%s is missing %s", r.Provider.Label(r.Profile), r.Model, strings.Join(missing, ", "))
}

// CLIArg is the model argument the vendor CLI is handed: the one a launch settled, else the served id.
func (r Resolved) CLIArg() string {
	return cmp.Or(r.CLIModel, r.DisplayModel())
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
	if !r.Provider.IsDatabricksWorkspace() || strings.HasPrefix(m, "databricks-") || strings.HasPrefix(m, "system.ai.") {
		return m
	}
	if r.Provider == ProviderAIGateway || r.Surface == SurfaceGateway {
		return "system.ai." + m
	}
	return "databricks-" + m
}
