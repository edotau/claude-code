// Package databricks lists, checks and signs in Databricks workspace profiles; profile names are never hardcoded.
package databricks

import (
	"net/url"
	"strings"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// Secret-name suffixes for service-principal credentials sealed in the vault.
const (
	suffixClientID = "M2M_CLIENT_ID"
	suffixSecret   = "M2M"
	suffixAccess   = "M2M_ACCESS"
	optCLIProfile  = "cli_profile"
)

// ProfileInfo describes one Databricks profile without any secret value; only presence flags are reported.
type ProfileInfo struct {
	Name            string          `json:"name"`               // the ~/.databrickscfg section name
	RegistryID      route.ProfileID `json:"registry,omitempty"` // the registry profile id, when one matches
	Host            string          `json:"host,omitempty"`
	Auth            reach.AuthKind  `json:"auth,omitempty"`
	AuthType        string          `json:"auth_type,omitempty"` // the config file's auth_type key, verbatim
	Billing         meter.Billing   `json:"billing,omitempty"`
	HasClientID     bool            `json:"has_client_id,omitempty"`
	HasClientSecret bool            `json:"has_client_secret,omitempty"`
	HasToken        bool            `json:"has_token,omitempty"`
	InConfig        bool            `json:"in_config,omitempty"`
	InRegistry      bool            `json:"in_registry,omitempty"`
	Disabled        bool            `json:"disabled,omitempty"`
}

// Profiles lists the sections of the Databricks config at cfgPath ("" = the default path) in file order.
func Profiles(cfgPath string) ([]ProfileInfo, error) {
	return ProfilesWith(cfgPath, nil)
}

// ProfilesWith lists config sections, then overlays the registry's Databricks rows; reg may be nil.
func ProfilesWith(cfgPath string, reg *registry.Registry) ([]ProfileInfo, error) {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	var out []ProfileInfo
	index := map[string]int{}
	for _, name := range cfg.Names() {
		section, _ := cfg.Section(name)
		index[name] = len(out)
		out = append(out, fromSection(section))
	}
	if reg == nil {
		return out, nil
	}
	providerOff := providerDisabled(reg)
	for _, spec := range reg.AllProfiles(route.ProviderDatabricks) {
		name := sectionName(spec)
		i, ok := index[name]
		if !ok {
			i = len(out)
			index[name] = i
			out = append(out, ProfileInfo{Name: name})
		}
		out[i] = overlayInfo(out[i], spec, providerOff)
	}
	return out, nil
}

// loadConfig reads the Databricks config; an empty path selects DATABRICKS_CONFIG_FILE or ~/.databrickscfg.
func loadConfig(cfgPath string) (auth.DBXConfig, error) {
	if cfgPath == "" {
		path, err := auth.DatabricksConfigPath()
		if err != nil {
			return auth.DBXConfig{}, err
		}
		cfgPath = path
	}
	return auth.LoadDatabricksConfig(cfgPath)
}

func fromSection(section auth.DBXSection) ProfileInfo {
	return ProfileInfo{
		Name:            section.Name,
		Host:            normalizeHost(section.Host),
		Auth:            authFromSection(section),
		AuthType:        section.AuthType,
		HasClientID:     section.ClientID != "",
		HasClientSecret: section.ClientSecret != "",
		HasToken:        section.Token != "",
		InConfig:        true,
	}
}

func overlayInfo(info ProfileInfo, spec registry.ProfileSpec, providerOff bool) ProfileInfo {
	info.RegistryID = spec.ID
	info.InRegistry = true
	info.Disabled = spec.Disabled || providerOff
	if host := firstNonEmpty(normalizeHost(spec.WorkspaceHost), normalizeHost(spec.BaseURL)); host != "" {
		info.Host = host
	}
	if spec.Auth != "" {
		info.Auth = spec.Auth
	}
	info.Billing = spec.Billing
	return info
}

func providerDisabled(reg *registry.Registry) bool {
	spec, ok := reg.Provider(route.ProviderDatabricks)
	return ok && spec.Disabled
}

// sectionName is the config section a registry profile reads: its cli_profile option, else its id.
func sectionName(spec registry.ProfileSpec) string {
	if name, ok := spec.Options[optCLIProfile].(string); ok && name != "" {
		return name
	}
	return string(spec.ID)
}

// authFromSection infers the auth kind: a client id and secret is m2m, a token is a PAT, otherwise user OAuth.
func authFromSection(section auth.DBXSection) reach.AuthKind {
	switch {
	case section.ClientID != "" && section.ClientSecret != "":
		return reach.AuthM2M
	case section.Token != "":
		return reach.AuthPAT
	}
	return reach.AuthOAuth
}

// registryProfile finds the registry row whose id or cli_profile equals name; the provider row is always returned.
func registryProfile(reg *registry.Registry, name string) (registry.ProviderSpec, registry.ProfileSpec, bool) {
	fallback := registry.ProviderSpec{ID: route.ProviderDatabricks, Wire: route.WireAnthropic, Auth: reach.AuthOAuth, Billing: meter.BillingAPI}
	if reg == nil {
		return fallback, registry.ProfileSpec{}, false
	}
	provider, ok := reg.Provider(route.ProviderDatabricks)
	if !ok {
		provider = fallback
	}
	for _, spec := range reg.AllProfiles(route.ProviderDatabricks) {
		if string(spec.ID) == name || sectionName(spec) == name {
			return provider, spec, true
		}
	}
	return provider, registry.ProfileSpec{}, false
}

// normalizeHost returns "https://host[:port]"; a bare host gains the https scheme and paths are dropped.
func normalizeHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
