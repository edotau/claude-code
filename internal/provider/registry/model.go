// Package registry holds the merged provider table: built-in defaults plus the vault overlay.
package registry

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// SchemaVersion is the only provider document layout this package reads.
const SchemaVersion = 1

// ProviderSpec is one endpoint platform row; profiles inherit its Endpoint, Auth, and Billing when theirs are empty.
type ProviderSpec struct {
	Lead            reach.AuthKind                           `json:"-"`
	ID              route.ProviderID                         `json:"id"`
	Name            string                                   `json:"name,omitempty"`
	Pools           []route.Pool                             `json:"pools,omitempty"`
	Wire            route.Wire                               `json:"wire,omitempty"`
	Surface         route.Surface                            `json:"surface,omitempty"`
	Endpoint        route.EndpointSpec                       `json:"endpoint,omitzero"`
	GatewayEndpoint route.EndpointSpec                       `json:"gateway_endpoint,omitzero"`
	AuthSpec        route.AuthSpec                           `json:"auth_spec,omitzero"`
	ModelNaming     route.ModelNamingSpec                    `json:"model_naming,omitzero"`
	ModelAliases    map[route.ModelID]route.ModelID          `json:"model_aliases,omitempty"`
	AgentBindings   map[route.AgentID]route.AgentBindingSpec `json:"agents,omitempty"`
	BaseURL         string                                   `json:"base_url,omitempty"`
	Auth            reach.AuthKind                           `json:"auth,omitempty"`
	AuthCommand     []string                                 `json:"auth_command,omitempty"`
	AccountCommand  []string                                 `json:"account_command,omitempty"`
	Headers         map[string]string                        `json:"headers,omitempty"`
	EnvKey          string                                   `json:"env_key,omitempty"`
	Billing         meter.Billing                            `json:"billing,omitempty"`
	Profiles        map[route.ProfileID]ProfileSpec          `json:"profiles,omitempty"`
	Models          []string                                 `json:"models,omitempty"`
	Disabled        bool                                     `json:"disabled,omitempty"`
	LastResort      bool                                     `json:"last_resort,omitempty"`
	Options         map[string]any                           `json:"options,omitempty"`
}

// ProfileSpec is one account on a provider; secrets are vault names; Agents/Runners (empty = any) take unasked routes.
type ProfileSpec struct {
	ID               route.ProfileID                          `json:"id,omitempty"`
	Provider         route.ProviderID                         `json:"provider,omitempty"`
	Pools            []route.Pool                             `json:"pools,omitempty"`
	Surface          route.Surface                            `json:"surface,omitempty"`
	Endpoint         route.EndpointSpec                       `json:"endpoint,omitzero"`
	AuthSpec         route.AuthSpec                           `json:"auth_spec,omitzero"`
	ModelNaming      route.ModelNamingSpec                    `json:"model_naming,omitzero"`
	AgentBindings    map[route.AgentID]route.AgentBindingSpec `json:"agent_bindings,omitempty"`
	BaseURL          string                                   `json:"base_url,omitempty"`
	Auth             reach.AuthKind                           `json:"auth,omitempty"`
	Billing          meter.Billing                            `json:"billing,omitempty"`
	SecretName       string                                   `json:"secret_name,omitempty"`
	ClientIDSecret   string                                   `json:"client_id_secret,omitempty"`
	ClientSecretName string                                   `json:"client_secret_name,omitempty"`
	WorkspaceHost    string                                   `json:"workspace_host,omitempty"`
	Account          string                                   `json:"account,omitempty"`
	Models           []string                                 `json:"models,omitempty"`
	Agents           []route.AgentID                          `json:"agents,omitempty"`
	Runners          []route.Runner                           `json:"runners,omitempty"`
	Disabled         bool                                     `json:"disabled,omitempty"`
	Options          map[string]any                           `json:"options,omitempty"`
}

// BoundHost is the one host string a credential of p is bound to and checked against, taken from the first set field.
func (p ProfileSpec) BoundHost() string {
	return cmp.Or(strings.TrimSpace(p.WorkspaceHost), strings.TrimSpace(p.Endpoint.Host),
		strings.TrimSpace(p.BaseURL), strings.TrimSpace(p.Endpoint.BaseURL))
}

// Takes reports whether a request that did not name this profile may be routed to it for agent on runner.
func (p ProfileSpec) Takes(agent route.AgentID, runner route.Runner) bool {
	if len(p.AgentBindings) > 0 {
		b, ok := p.AgentBindings[agent]
		if !ok {
			return false
		}
		return len(b.Runners.Allowed) == 0 || slices.Contains(b.Runners.Allowed, runner)
	}
	return (len(p.Agents) == 0 || slices.Contains(p.Agents, agent)) &&
		(len(p.Runners) == 0 || slices.Contains(p.Runners, runner))
}

// Login is the credential key of this profile.
func (p ProfileSpec) Login() route.LoginID { return p.Provider.Login(p.ID) }

// ManualOnly reports whether this profile is restricted to the manual opt-in pool.
func (p ProfileSpec) ManualOnly() bool {
	return len(p.Pools) > 0 && !slices.ContainsFunc(p.Pools, func(pool route.Pool) bool {
		return pool != route.PoolManual
	})
}

// HasManualModel reports whether model is listed in this profile's curated Models list.
func (p ProfileSpec) HasManualModel(model route.ModelID) bool {
	if model == "" || len(p.Models) == 0 {
		return false
	}
	want := strings.TrimPrefix(strings.TrimPrefix(string(model), "system.ai."), "databricks-")
	for _, m := range p.Models {
		if m == string(model) || m == want {
			return true
		}
	}
	return false
}

// Clone returns a copy that shares no map or slice with the receiver.
func (p ProfileSpec) Clone() ProfileSpec {
	p.Pools = slices.Clone(p.Pools)
	p.Endpoint = p.Endpoint.Clone()
	p.AuthSpec = p.AuthSpec.Clone()
	p.ModelNaming = p.ModelNaming.Clone()
	p.AgentBindings = cloneBindings(p.AgentBindings)
	p.Models = slices.Clone(p.Models)
	p.Agents, p.Runners = slices.Clone(p.Agents), slices.Clone(p.Runners)
	p.Options = cloneOptions(p.Options)
	return p
}

// Clone returns a copy that shares no map or slice with the receiver.
func (p ProviderSpec) Clone() ProviderSpec {
	p.Pools = slices.Clone(p.Pools)
	p.Endpoint = p.Endpoint.Clone()
	p.GatewayEndpoint = p.GatewayEndpoint.Clone()
	p.AuthSpec = p.AuthSpec.Clone()
	p.ModelNaming = p.ModelNaming.Clone()
	p.ModelAliases = maps.Clone(p.ModelAliases)
	p.AgentBindings = cloneBindings(p.AgentBindings)
	p.AuthCommand = slices.Clone(p.AuthCommand)
	p.AccountCommand = slices.Clone(p.AccountCommand)
	p.Headers = maps.Clone(p.Headers)
	p.Models = slices.Clone(p.Models)
	p.Options = cloneOptions(p.Options)
	if p.Profiles != nil {
		profiles := make(map[route.ProfileID]ProfileSpec, len(p.Profiles))
		for id, profile := range p.Profiles {
			profiles[id] = profile.Clone()
		}
		p.Profiles = profiles
	}
	return p
}

// EffectiveEndpoint merges provider and profile endpoint specs, lifting flat struct fields for raw literals.
func (p ProviderSpec) EffectiveEndpoint(prof ProfileSpec) route.EndpointSpec {
	base := p.Endpoint.Clone()
	base.BaseURL = cmp.Or(base.BaseURL, p.BaseURL)
	if len(base.HeadersAdd) == 0 && len(p.Headers) > 0 {
		base.HeadersAdd = maps.Clone(p.Headers)
	}
	if len(base.WirePaths) == 0 {
		base.WirePaths = optionsWirePaths(p.Options)
	}
	over := prof.Endpoint.Clone()
	over.BaseURL = cmp.Or(over.BaseURL, prof.BaseURL)
	over.Host = cmp.Or(over.Host, prof.WorkspaceHost)
	if over.BaseURL != "" && bareHost(over.BaseURL) && strings.Contains(base.BaseURL, "{host}") {
		over.Host = cmp.Or(over.Host, stripScheme(strings.TrimRight(over.BaseURL, "/")))
		over.BaseURL = ""
	}
	return base.Merge(over)
}

// EffectiveGatewayEndpoint merges the provider's AI Gateway endpoint spec with prof's workspace host.
func (p ProviderSpec) EffectiveGatewayEndpoint(prof ProfileSpec) route.EndpointSpec {
	base := p.Endpoint.Clone()
	if p.GatewayEndpoint.BaseURL != "" {
		base = p.GatewayEndpoint.Clone()
	} else {
		base.BaseURL = cmp.Or(base.BaseURL, p.BaseURL)
	}
	if len(base.HeadersAdd) == 0 && len(p.Headers) > 0 {
		base.HeadersAdd = maps.Clone(p.Headers)
	}
	if len(base.WirePaths) == 0 {
		base.WirePaths = optionsWirePaths(p.Options)
	}
	host := cmp.Or(prof.Endpoint.Host, prof.WorkspaceHost)
	if host == "" {
		if raw := cmp.Or(prof.Endpoint.BaseURL, prof.BaseURL); raw != "" && bareHost(raw) {
			host = stripScheme(strings.TrimRight(raw, "/"))
		}
	}
	return base.Merge(route.EndpointSpec{
		Host:        host,
		HeadersAdd:  prof.Endpoint.HeadersAdd,
		HeadersDrop: prof.Endpoint.HeadersDrop,
	})
}

// EffectiveAuth merges provider and profile auth specs, lifting flat struct fields for raw literals.
func (p ProviderSpec) EffectiveAuth(prof ProfileSpec) route.AuthSpec {
	base := p.AuthSpec.Clone()
	base.Kind = cmp.Or(base.Kind, string(p.Auth))
	base.SecretRef = cmp.Or(base.SecretRef, p.EnvKey)
	if len(base.AuthCommand) == 0 {
		base.AuthCommand = slices.Clone(p.AuthCommand)
	}
	if len(base.AccountCommand) == 0 {
		base.AccountCommand = slices.Clone(p.AccountCommand)
	}
	over := prof.AuthSpec.Clone()
	over.Kind = cmp.Or(over.Kind, string(prof.Auth))
	over.SecretRef = cmp.Or(over.SecretRef, prof.SecretName)
	over.ClientIDRef = cmp.Or(over.ClientIDRef, prof.ClientIDSecret)
	over.ClientSecretRef = cmp.Or(over.ClientSecretRef, prof.ClientSecretName)
	return base.Merge(over)
}

// EffectiveSurface returns the profile's surface when set, otherwise the provider's surface.
func (p ProviderSpec) EffectiveSurface(prof ProfileSpec) route.Surface {
	return cmp.Or(prof.Surface, p.Surface)
}

// ResolveModel maps a canonical model id to this provider's declared alias when one exists, else returns id.
func (p ProviderSpec) ResolveModel(id route.ModelID) route.ModelID {
	if mapped, ok := p.ModelAliases[id]; ok && mapped != "" {
		return mapped
	}
	return id
}

// EffectiveModelNaming returns ModelNaming, lifting legacy Options keys for un-normalized test literals.
func (p ProviderSpec) EffectiveModelNaming() route.ModelNamingSpec {
	n := p.ModelNaming.Clone()
	if n.VersionSeparator == "" {
		if dots, _ := p.Options["model_version_dots"].(bool); dots {
			n.VersionSeparator = "."
		}
	}
	if n.ServedTemplate == "" {
		if prefix, _ := p.Options["model_prefix"].(string); prefix != "" {
			n.ServedTemplate = prefix + "{model}"
		}
	}
	if len(n.ModelWires) == 0 {
		n.ModelWires = optionsModelWires(p.Options)
	}
	return n
}

// EffectiveModelNamingFor overlays profile-level naming on top of the provider's effective model naming.
func (p ProviderSpec) EffectiveModelNamingFor(prof ProfileSpec) route.ModelNamingSpec {
	return p.EffectiveModelNaming().Merge(prof.ModelNaming)
}

// EffectiveAgentBinding merges the provider's and profile's agent binding for agent.
func (p ProviderSpec) EffectiveAgentBinding(prof ProfileSpec, agent route.AgentID) (route.AgentBindingSpec, bool) {
	pb, hasP := p.AgentBindings[agent]
	rb, hasR := prof.AgentBindings[agent]
	if !hasP && !hasR {
		return route.AgentBindingSpec{}, false
	}
	if !hasP {
		return rb.Clone(), true
	}
	if !hasR {
		return pb.Clone(), true
	}
	return pb.Merge(rb), true
}

// SelfProfile is the implicit account of a provider without profile rows; its ID equals the provider ID.
func (p ProviderSpec) SelfProfile() ProfileSpec {
	return ProfileSpec{
		ID: route.ProfileID(p.ID), Provider: p.ID, Pools: slices.Clone(p.Pools),
		Endpoint: p.Endpoint.Clone(), AuthSpec: p.AuthSpec.Clone(),
		AgentBindings: cloneBindings(p.AgentBindings),
		BaseURL:       p.BaseURL, Auth: p.Auth, Billing: p.Billing,
	}
}

// SecretName builds "<PROVIDER>[_<PROFILE>]_<SUFFIX>"; the profile is dropped when it equals the provider.
func SecretName(provider route.ProviderID, profile route.ProfileID, suffix string) string {
	parts := []string{string(provider)}
	if profile != "" && string(profile) != string(provider) {
		parts = append(parts, string(profile))
	}
	parts = append(parts, suffix)
	return strings.Map(secretRune, strings.ToUpper(strings.Join(parts, "_")))
}

func secretRune(r rune) rune {
	if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return r
	}
	return '_'
}

// Drift describes one overlay provider row relative to the defaults it shadows.
type Drift struct {
	Provider route.ProviderID `json:"provider"`
	Kind     DriftKind        `json:"kind"`
	Fields   []string         `json:"fields,omitempty"`
}

// DriftKind classifies an overlay row.
type DriftKind string

// Drift kinds; redundant rows equal their default and can be removed from the overlay.
const (
	DriftAdded     DriftKind = "added"
	DriftChanged   DriftKind = "changed"
	DriftRedundant DriftKind = "redundant"
)

// Registry is the merged, read-only provider table; lookups return copies.
type Registry struct {
	providers map[route.ProviderID]ProviderSpec
	drift     []Drift
	issues    []string
}

// SetLead records the auth kind a provider's workspace principals lead with; it is runtime state, never stored.
func (r *Registry) SetLead(id route.ProviderID, kind reach.AuthKind) {
	if r == nil {
		return
	}
	if spec, ok := r.providers[id]; ok {
		spec.Lead = kind
		r.providers[id] = spec
	}
}

// Provider returns one provider row.
func (r *Registry) Provider(id route.ProviderID) (ProviderSpec, bool) {
	spec, ok := r.providers[id]
	if !ok {
		return ProviderSpec{}, false
	}
	return spec.Clone(), true
}

// Profile returns a profile and its provider; a provider without profile rows answers for its own ID.
func (r *Registry) Profile(provider route.ProviderID, profile route.ProfileID) (ProviderSpec, ProfileSpec, bool) {
	spec, ok := r.providers[provider]
	if !ok {
		return ProviderSpec{}, ProfileSpec{}, false
	}
	if row, found := spec.Profiles[profile]; found {
		return spec.Clone(), row.Clone(), true
	}
	if len(spec.Profiles) == 0 && string(profile) == string(provider) {
		return spec.Clone(), spec.SelfProfile(), true
	}
	return ProviderSpec{}, ProfileSpec{}, false
}

// AllProviders returns every provider row, disabled ones included, sorted by ID.
func (r *Registry) AllProviders() []ProviderSpec {
	out := make([]ProviderSpec, 0, len(r.providers))
	for _, id := range slices.Sorted(maps.Keys(r.providers)) {
		out = append(out, r.providers[id].Clone())
	}
	return out
}

// AllProfiles returns a provider's profile rows, disabled ones included, sorted by ID.
func (r *Registry) AllProfiles(provider route.ProviderID) []ProfileSpec {
	spec, ok := r.providers[provider]
	if !ok {
		return nil
	}
	out := make([]ProfileSpec, 0, len(spec.Profiles))
	for _, id := range slices.Sorted(maps.Keys(spec.Profiles)) {
		out = append(out, spec.Profiles[id].Clone())
	}
	return out
}

// Accounts is AllProfiles, or the provider's implicit account; AI Gateway uses Databricks workspace principals.
func (r *Registry) Accounts(provider route.ProviderID) []ProfileSpec {
	spec, ok := r.providers[provider]
	if ok && len(spec.Profiles) == 0 && provider != route.ProviderAIGateway {
		return []ProfileSpec{spec.SelfProfile()}
	}
	return r.AllProfiles(provider)
}

// AIGatewayProfilePrefix namespaces mirrored Databricks AI Gateway profiles to preserve global ProfileID uniqueness.
const AIGatewayProfilePrefix = "gw-"

// AIGatewayProfileID returns the ai-gateway profile ID paired with a Databricks workspace profile.
func AIGatewayProfileID(dbxProfile route.ProfileID) route.ProfileID {
	s := strings.TrimSpace(string(dbxProfile))
	if s == "" || strings.HasPrefix(s, AIGatewayProfilePrefix) {
		return route.ProfileID(s)
	}
	return route.ProfileID(AIGatewayProfilePrefix + s)
}

// AIGatewaySourceProfile strips AIGatewayProfilePrefix from a mirrored ai-gateway profile ID.
func AIGatewaySourceProfile(gwProfile route.ProfileID) (route.ProfileID, bool) {
	src, ok := strings.CutPrefix(string(gwProfile), AIGatewayProfilePrefix)
	if !ok || src == "" {
		return "", false
	}
	return route.ProfileID(src), true
}

// DatabricksProfiles returns the enabled Databricks profiles in the registry, whatever they are named.
func (r *Registry) DatabricksProfiles() []ProfileSpec {
	return r.enabledProfiles(route.ProviderDatabricks)
}

// DatabricksPrincipals expands enabled Databricks profiles into ordered runtime principal rows.
func (r *Registry) DatabricksPrincipals() []ProfileSpec {
	if r == nil {
		return nil
	}
	dbxProv, ok := r.Provider(route.ProviderDatabricks)
	if !ok || dbxProv.Disabled {
		return nil
	}
	profiles := r.DatabricksProfiles()
	if len(profiles) == 0 {
		return nil
	}
	out := make([]ProfileSpec, 0, len(profiles)*2)
	for _, prof := range profiles {
		out = append(out, prof.Principals(dbxProv)...)
	}
	return out
}

// Principals expands a Databricks workspace profile into ordered runtime principal clones (m2m, oauth, pat).
func (p ProfileSpec) Principals(prov ProviderSpec) []ProfileSpec {
	if p.Provider != route.ProviderDatabricks && prov.ID != route.ProviderDatabricks {
		return []ProfileSpec{p.Clone()}
	}
	eff := prov.EffectiveAuth(p)
	if eff.M2M == nil && eff.U2M == nil && eff.PAT == nil {
		return []ProfileSpec{p.Clone()}
	}
	var out []ProfileSpec
	if hasM2MPrincipal(p, eff) {
		out = append(out, p.m2mPrincipal(prov, eff))
	}
	if (eff.M2M != nil || eff.U2M != nil) && (eff.U2M == nil || !eff.U2M.Disabled) {
		out = append(out, p.oauthPrincipal(prov, eff))
	}
	if prov.Lead == reach.AuthOAuth && len(out) == 2 {
		out[0], out[1] = out[1], out[0]
	}
	if eff.PAT != nil && !eff.PAT.Disabled && eff.PAT.SecretRef != "" {
		out = append(out, p.patPrincipal(prov, eff))
	}
	return out
}

func hasM2MPrincipal(p ProfileSpec, eff route.AuthSpec) bool {
	if eff.M2M == nil || eff.M2M.Disabled {
		return false
	}
	return eff.M2M.ClientID != "" || eff.M2M.ClientSecretRef != "" ||
		eff.ClientIDRef != "" || eff.ClientSecretRef != "" || p.ClientSecretName != ""
}

func (p ProfileSpec) m2mPrincipal(prov ProviderSpec, eff route.AuthSpec) ProfileSpec {
	c := p.Clone()
	c.Provider = cmp.Or(c.Provider, prov.ID)
	c.Auth = reach.AuthM2M
	c.AuthSpec = eff.Clone()
	c.AuthSpec.Kind = string(reach.AuthM2M)
	secretRef := cmp.Or(
		eff.M2M.ClientSecretRef, eff.ClientSecretRef, p.ClientSecretName,
		SecretName(route.ProviderDatabricks, p.ID, "M2M"),
	)
	c.AuthSpec.ClientSecretRef = secretRef
	c.ClientSecretName = secretRef
	c.AuthSpec.M2M.ClientSecretRef = secretRef
	if eff.M2M.ClientID != "" || eff.M2M.SourceSection != "" {
		if c.Options == nil {
			c.Options = map[string]any{}
		}
		if eff.M2M.ClientID != "" {
			c.Options["client_id"] = eff.M2M.ClientID
		}
		if eff.M2M.SourceSection != "" {
			c.Options["cli_profile"] = eff.M2M.SourceSection
		}
	}
	return c
}

func (p ProfileSpec) oauthPrincipal(prov ProviderSpec, eff route.AuthSpec) ProfileSpec {
	c := p.Clone()
	c.Provider = cmp.Or(c.Provider, prov.ID)
	c.Auth = reach.AuthOAuth
	c.AuthSpec = eff.Clone()
	c.AuthSpec.Kind = string(reach.AuthOAuth)
	var u2mSecretRef string
	if eff.U2M != nil {
		u2mSecretRef = eff.U2M.SecretRef
	}
	secretRef := cmp.Or(
		u2mSecretRef, eff.SecretRef, p.SecretName,
		SecretName(route.ProviderDatabricks, p.ID, "OAUTH"),
	)
	c.AuthSpec.SecretRef = secretRef
	c.SecretName = secretRef
	if c.AuthSpec.U2M == nil {
		c.AuthSpec.U2M = &route.U2MCredentialSpec{SecretRef: secretRef}
	} else if c.AuthSpec.U2M.SecretRef == "" {
		c.AuthSpec.U2M.SecretRef = secretRef
	}
	return c
}

func (p ProfileSpec) patPrincipal(prov ProviderSpec, eff route.AuthSpec) ProfileSpec {
	c := p.Clone()
	c.Provider = cmp.Or(c.Provider, prov.ID)
	c.Auth = reach.AuthPAT
	c.AuthSpec = eff.Clone()
	c.AuthSpec.Kind = string(reach.AuthPAT)
	c.AuthSpec.SecretRef = eff.PAT.SecretRef
	c.SecretName = eff.PAT.SecretRef
	return c
}

// AIGatewayProfiles returns the enabled AI Gateway profiles in the registry.
func (r *Registry) AIGatewayProfiles() []ProfileSpec {
	return r.enabledProfiles(route.ProviderAIGateway)
}

func (r *Registry) enabledProfiles(provider route.ProviderID) []ProfileSpec {
	spec, ok := r.providers[provider]
	if !ok || spec.Disabled {
		return nil
	}
	var out []ProfileSpec
	for _, profile := range r.AllProfiles(provider) {
		if !profile.Disabled {
			out = append(out, profile)
		}
	}
	return out
}

// Drift reports how the overlay differs from the defaults; empty when there is no overlay.
func (r *Registry) Drift() []Drift { return slices.Clone(r.drift) }

// Issues lists report-only findings about the merged table; none of them stops a load.
func (r *Registry) Issues() []string { return slices.Clone(r.issues) }

func cloneBindings(in map[route.AgentID]route.AgentBindingSpec) map[route.AgentID]route.AgentBindingSpec {
	if in == nil {
		return nil
	}
	out := make(map[route.AgentID]route.AgentBindingSpec, len(in))
	for k, v := range in {
		out[k] = v.Clone()
	}
	return out
}

func optionsWirePaths(opts map[string]any) map[route.Wire]string {
	raw, _ := opts["wire_paths"].(map[string]any)
	if len(raw) == 0 {
		return nil
	}
	out := make(map[route.Wire]string, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok && s != "" {
			out[route.Wire(k)] = s
		}
	}
	return out
}

func optionsModelWires(opts map[string]any) map[string]route.Wire {
	raw, _ := opts["model_wires"].(map[string]any)
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]route.Wire, len(raw))
	for k, v := range raw {
		if s, ok := v.(string); ok && route.Wire(s).Valid() {
			out[k] = route.Wire(s)
		}
	}
	return out
}

func cloneOptions(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = cloneValue(value)
	}
	return out
}

// cloneValue copies the container shapes encoding/json produces; scalars are immutable already.
func cloneValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneOptions(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneValue(item)
		}
		return out
	}
	return value
}
