// Package databricks lists, checks and signs in Databricks workspace profiles; profile names are never hardcoded.
package databricks

import (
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
	HasU2M          bool            `json:"has_u2m,omitempty"`
	HasToken        bool            `json:"has_token,omitempty"`
	InConfig        bool            `json:"in_config,omitempty"`
	InRegistry      bool            `json:"in_registry,omitempty"`
	Disabled        bool            `json:"disabled,omitempty"`
}

// AuthSummary formats configured workspace principals in Unified Auth priority order (e.g. "m2m+oauth").
func (p ProfileInfo) AuthSummary() string {
	var parts []string
	if (p.HasClientID && p.HasClientSecret) || p.Auth == reach.AuthM2M {
		parts = append(parts, string(reach.AuthM2M))
	}
	if p.HasU2M || p.Auth == reach.AuthOAuth {
		parts = append(parts, string(reach.AuthOAuth))
	}
	if p.HasToken || p.Auth == reach.AuthPAT {
		parts = append(parts, string(reach.AuthPAT))
	}
	if len(parts) == 0 {
		return string(p.Auth)
	}
	return strings.Join(parts, "+")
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
	if reg == nil {
		return rawSectionInfos(cfg), nil
	}
	specs := reg.AllProfiles(route.ProviderDatabricks)
	if len(specs) == 0 {
		return rawSectionInfos(cfg), nil
	}
	return mergedWorkspaceInfos(cfg, specs, providerDisabled(reg)), nil
}

func rawSectionInfos(cfg auth.DBXConfig) []ProfileInfo {
	out := make([]ProfileInfo, 0, len(cfg.Names()))
	for _, name := range cfg.Names() {
		section, _ := cfg.Section(name)
		out = append(out, fromSection(section))
	}
	return out
}

func mergedWorkspaceInfos(cfg auth.DBXConfig, specs []registry.ProfileSpec, providerOff bool) []ProfileInfo {
	regInfos := make([]ProfileInfo, len(specs))
	for i, spec := range specs {
		regInfos[i] = overlayInfo(ProfileInfo{Name: string(spec.ID)}, spec, providerOff)
	}
	var unmatched []ProfileInfo
	for _, name := range cfg.Names() {
		sec, _ := cfg.Section(name)
		if idx := matchRegistryInfoIndex(specs, sec); idx >= 0 {
			regInfos[idx] = foldSectionIntoInfo(regInfos[idx], specs[idx], sec)
			continue
		}
		unmatched = append(unmatched, fromSection(sec))
	}
	return append(regInfos, unmatched...)
}

func matchRegistryInfoIndex(specs []registry.ProfileSpec, sec auth.DBXSection) int {
	for i, spec := range specs {
		if sec.Name == string(spec.ID) || sec.Name == sectionName(spec) {
			return i
		}
		if spec.AuthSpec.M2M != nil && sec.Name == strings.TrimSpace(spec.AuthSpec.M2M.SourceSection) {
			return i
		}
	}
	secHost := normalizeHost(sec.Host)
	if secHost == "" {
		return -1
	}
	for i, spec := range specs {
		if WorkspaceHost(spec, auth.DBXSection{}) == secHost {
			return i
		}
	}
	return -1
}

func foldSectionIntoInfo(info ProfileInfo, spec registry.ProfileSpec, sec auth.DBXSection) ProfileInfo {
	info.InConfig = true
	info.HasClientID = info.HasClientID || sec.ClientID != ""
	info.HasClientSecret = info.HasClientSecret || sec.ClientSecret != ""
	info.HasU2M = info.HasU2M || authFromSection(sec) == reach.AuthOAuth
	info.HasToken = info.HasToken || sec.Token != ""
	if info.Host == "" {
		info.Host = normalizeHost(sec.Host)
	}
	if info.AuthType == "" && sec.Name == string(spec.ID) {
		info.AuthType = sec.AuthType
	}
	return info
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
	kind := authFromSection(section)
	return ProfileInfo{
		Name:            section.Name,
		Host:            normalizeHost(section.Host),
		Auth:            kind,
		AuthType:        section.AuthType,
		HasClientID:     section.ClientID != "",
		HasClientSecret: section.ClientSecret != "",
		HasU2M:          kind == reach.AuthOAuth,
		HasToken:        section.Token != "",
		InConfig:        true,
	}
}

func overlayInfo(info ProfileInfo, spec registry.ProfileSpec, providerOff bool) ProfileInfo {
	info.RegistryID = spec.ID
	info.InRegistry = true
	info.Disabled = spec.Disabled || providerOff
	if host := WorkspaceHost(spec, auth.DBXSection{}); host != "" {
		info.Host = host
	}
	if spec.Auth != "" {
		info.Auth = spec.Auth
	}
	info.HasU2M = info.HasU2M || spec.Auth == reach.AuthOAuth || spec.AuthSpec.U2M != nil
	if spec.AuthSpec.M2M != nil {
		info.HasClientID = info.HasClientID || spec.AuthSpec.M2M.ClientID != ""
		info.HasClientSecret = info.HasClientSecret || spec.AuthSpec.M2M.ClientSecretRef != ""
	}
	if spec.AuthSpec.PAT != nil {
		info.HasToken = info.HasToken || spec.AuthSpec.PAT.SecretRef != ""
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
	fallback := registry.ProviderSpec{
		ID: route.ProviderDatabricks, Wire: route.WireAnthropic, Auth: reach.AuthOAuth, Billing: meter.BillingAPI,
	}
	if reg == nil {
		return fallback, registry.ProfileSpec{}, false
	}
	provider, ok := reg.Provider(route.ProviderDatabricks)
	if !ok {
		provider = fallback
	}
	for _, spec := range reg.AllProfiles(route.ProviderDatabricks) {
		if string(spec.ID) == name || sectionName(spec) == name ||
			(spec.AuthSpec.M2M != nil && strings.TrimSpace(spec.AuthSpec.M2M.SourceSection) == name) {
			return provider, spec, true
		}
	}
	return provider, registry.ProfileSpec{}, false
}

// normalizeHost returns "https://host[:port]"; a bare host gains the https scheme and paths are dropped.
func normalizeHost(raw string) string {
	return NormalizeWorkspaceHost(raw)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
