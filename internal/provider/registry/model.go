// Package registry holds the merged provider table: built-in defaults plus the vault overlay.
package registry

import (
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// SchemaVersion is the only provider document layout this package reads.
const SchemaVersion = 1

// ProviderSpec is one endpoint platform row; profiles inherit its BaseURL, Auth and Billing when theirs are empty.
type ProviderSpec struct {
	ID          route.ProviderID `json:"id"`
	Name        string           `json:"name,omitempty"`
	Wire        route.Wire       `json:"wire,omitempty"`
	Surface     route.Surface    `json:"surface,omitempty"`
	BaseURL     string           `json:"base_url,omitempty"`
	Auth        reach.AuthKind   `json:"auth,omitempty"`
	AuthCommand []string         `json:"auth_command,omitempty"`
	// AccountCommand prints one account's token; "{account}" in an argument is the profile's Account.
	AccountCommand []string `json:"account_command,omitempty"`
	// Headers are non-secret request headers sent on every upstream call to this provider.
	Headers    map[string]string               `json:"headers,omitempty"`
	EnvKey     string                          `json:"env_key,omitempty"`
	Billing    meter.Billing                   `json:"billing,omitempty"`
	Profiles   map[route.ProfileID]ProfileSpec `json:"profiles,omitempty"`
	Models     []string                        `json:"models,omitempty"`
	Disabled   bool                            `json:"disabled,omitempty"`
	LastResort bool                            `json:"last_resort,omitempty"`
	Options    map[string]any                  `json:"options,omitempty"`
}

// ProfileSpec is one account on a provider; the secret fields hold vault names, never values.
type ProfileSpec struct {
	ID               route.ProfileID  `json:"id,omitempty"`
	Provider         route.ProviderID `json:"provider,omitempty"`
	BaseURL          string           `json:"base_url,omitempty"`
	Auth             reach.AuthKind   `json:"auth,omitempty"`
	Billing          meter.Billing    `json:"billing,omitempty"`
	SecretName       string           `json:"secret_name,omitempty"`
	ClientIDSecret   string           `json:"client_id_secret,omitempty"`
	ClientSecretName string           `json:"client_secret_name,omitempty"`
	WorkspaceHost    string           `json:"workspace_host,omitempty"`
	Account          string           `json:"account,omitempty"`
	// Agents and Runners name who is routed here unasked; empty means any. A request naming the profile lifts both.
	Agents   []route.AgentID `json:"agents,omitempty"`
	Runners  []route.Runner  `json:"runners,omitempty"`
	Disabled bool            `json:"disabled,omitempty"`
	Options  map[string]any  `json:"options,omitempty"`
}

// Takes reports whether a request that did not name this profile may be routed to it for agent on runner.
func (p ProfileSpec) Takes(agent route.AgentID, runner route.Runner) bool {
	return (len(p.Agents) == 0 || slices.Contains(p.Agents, agent)) &&
		(len(p.Runners) == 0 || slices.Contains(p.Runners, runner))
}

// Login is the credential key of this profile.
func (p ProfileSpec) Login() route.LoginID { return p.Provider.Login(p.ID) }

// Clone returns a copy that shares no map or slice with the receiver.
func (p ProfileSpec) Clone() ProfileSpec {
	p.Agents, p.Runners = slices.Clone(p.Agents), slices.Clone(p.Runners)
	p.Options = cloneOptions(p.Options)
	return p
}

// Clone returns a copy that shares no map or slice with the receiver.
func (p ProviderSpec) Clone() ProviderSpec {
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

// SelfProfile is the implicit account of a provider without profile rows; its ID equals the provider ID.
func (p ProviderSpec) SelfProfile() ProfileSpec {
	return ProfileSpec{
		ID: route.ProfileID(p.ID), Provider: p.ID, BaseURL: p.BaseURL, Auth: p.Auth, Billing: p.Billing,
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

// Accounts is AllProfiles, or the provider's own implicit account when it has no profile rows.
func (r *Registry) Accounts(provider route.ProviderID) []ProfileSpec {
	spec, ok := r.providers[provider]
	if ok && len(spec.Profiles) == 0 {
		return []ProfileSpec{spec.SelfProfile()}
	}
	return r.AllProfiles(provider)
}

// DatabricksProfiles returns the enabled Databricks profiles in the registry, whatever they are named.
func (r *Registry) DatabricksProfiles() []ProfileSpec {
	spec, ok := r.providers[route.ProviderDatabricks]
	if !ok || spec.Disabled {
		return nil
	}
	var out []ProfileSpec
	for _, profile := range r.AllProfiles(route.ProviderDatabricks) {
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
