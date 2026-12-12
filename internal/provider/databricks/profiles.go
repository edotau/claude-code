// Package databricks implements operational workflows for Databricks profiles, auth checks, and endpoints.
package databricks

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// ResolveProfiles dynamically merges Databricks profiles from the registry and ~/.databrickscfg.
func ResolveProfiles(reg *registry.Registry) ([]registry.ProfileSpec, error) {
	cfg, err := loadDBXConfig()
	if err != nil {
		return nil, err
	}
	return mergeProfilesWithConfig(reg, cfg), nil
}

// ResolveGatewayProfiles returns enabled AI Gateway profiles enriched from ~/.databrickscfg.
func ResolveGatewayProfiles(reg *registry.Registry) ([]registry.ProfileSpec, error) {
	if reg == nil {
		return nil, nil
	}
	gwProfiles := reg.AIGatewayProfiles()
	if len(gwProfiles) == 0 {
		return nil, nil
	}
	cfg, err := loadDBXConfig()
	if err != nil {
		return nil, err
	}
	out := make([]registry.ProfileSpec, 0, len(gwProfiles))
	for _, prof := range gwProfiles {
		sec, _ := cfg.Section(CLIProfileName(prof))
		out = append(out, enrichProfile(prof, sec))
	}
	return out, nil
}

// ResolveProfile looks up one Databricks or AI Gateway profile by ID across the registry and ~/.databrickscfg.
func ResolveProfile(
	reg *registry.Registry, id route.ProfileID,
) (registry.ProviderSpec, registry.ProfileSpec, error) {
	prov := databricksProvider(reg)
	profiles, err := ResolveProfiles(reg)
	if err != nil {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, err
	}
	gwProfiles, err := ResolveGatewayProfiles(reg)
	if err != nil {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, err
	}
	if id == "" {
		if len(profiles) == 1 {
			return prov, profiles[0], nil
		}
		return registry.ProviderSpec{}, registry.ProfileSpec{}, missingProfileError(profiles)
	}
	for _, prof := range profiles {
		if prof.ID == id || CLIProfileName(prof) == string(id) {
			return prov, prof, nil
		}
	}
	gwProv := aiGatewayProvider(reg)
	for _, prof := range gwProfiles {
		if prof.ID == id {
			return gwProv, prof, nil
		}
	}
	all := append(slices.Clone(profiles), gwProfiles...)
	return registry.ProviderSpec{}, registry.ProfileSpec{}, fmt.Errorf(
		"databricks: profile %q not found (%s)", id, availableProfileNames(all),
	)
}

func missingProfileError(profiles []registry.ProfileSpec) error {
	if len(profiles) == 0 {
		return fmt.Errorf("databricks: no profiles configured in registry or ~/.databrickscfg")
	}
	return fmt.Errorf(
		"databricks: profile is required when multiple are configured (%s)",
		availableProfileNames(profiles),
	)
}

func availableProfileNames(profiles []registry.ProfileSpec) string {
	if len(profiles) == 0 {
		return "none configured"
	}
	names := make([]string, 0, len(profiles))
	for _, p := range profiles {
		names = append(names, string(p.ID))
	}
	return "available: " + strings.Join(names, ", ")
}

func databricksProvider(reg *registry.Registry) registry.ProviderSpec {
	if reg != nil {
		if spec, ok := reg.Provider(route.ProviderDatabricks); ok {
			return spec
		}
	}
	return registry.ProviderSpec{
		ID:      route.ProviderDatabricks,
		Name:    "Databricks",
		Wire:    route.WireAnthropic,
		Surface: route.SurfaceServing,
		Auth:    reach.AuthOAuth,
		Billing: meter.BillingAPI,
	}
}

func aiGatewayProvider(reg *registry.Registry) registry.ProviderSpec {
	if reg != nil {
		if spec, ok := reg.Provider(route.ProviderAIGateway); ok {
			return spec
		}
	}
	return registry.ProviderSpec{
		ID:      route.ProviderAIGateway,
		Name:    "Databricks AI Gateway",
		Wire:    route.WireAnthropic,
		Surface: route.SurfaceGateway,
		Auth:    reach.AuthOAuth,
		Billing: meter.BillingAPI,
	}
}

func loadDBXConfig() (auth.DBXConfig, error) {
	path, err := auth.DatabricksConfigPath()
	if err != nil || path == "" {
		return auth.DBXConfig{}, nil
	}
	return auth.LoadDatabricksConfig(path)
}

func mergeProfilesWithConfig(reg *registry.Registry, cfg auth.DBXConfig) []registry.ProfileSpec {
	var out []registry.ProfileSpec
	seenSection := make(map[string]bool)
	seenID := make(map[route.ProfileID]bool)
	if reg != nil {
		for _, prof := range reg.DatabricksProfiles() {
			secName := CLIProfileName(prof)
			sec, ok := cfg.Section(secName)
			if ok {
				seenSection[secName] = true
			}
			seenSection[string(prof.ID)] = true
			seenID[prof.ID] = true
			out = append(out, enrichProfile(prof, sec))
		}
	}
	for _, name := range cfg.Names() {
		id := route.ProfileID(name)
		if seenSection[name] || seenID[id] || !id.Valid() {
			continue
		}
		sec, ok := cfg.Section(name)
		if !ok {
			continue
		}
		seenID[id] = true
		out = append(out, profileFromSection(id, sec))
	}
	slices.SortFunc(out, func(a, b registry.ProfileSpec) int {
		return strings.Compare(string(a.ID), string(b.ID))
	})
	return out
}

func enrichProfile(prof registry.ProfileSpec, sec auth.DBXSection) registry.ProfileSpec {
	out := prof.Clone()
	if out.Provider == "" {
		out.Provider = route.ProviderDatabricks
	}
	host := WorkspaceHost(out, sec)
	if out.WorkspaceHost == "" && host != "" {
		out.WorkspaceHost = host
	}
	if out.Endpoint.Host == "" && host != "" {
		out.Endpoint.Host = host
	}
	if out.BaseURL == "" && host != "" {
		out.BaseURL = host
	}
	if out.Auth == "" {
		out.Auth = inferSectionAuth(sec)
	}
	if out.AuthSpec.Kind == "" && out.Auth != "" {
		out.AuthSpec.Kind = string(out.Auth)
	}
	if out.Billing == "" {
		out.Billing = meter.BillingAPI
	}
	return out
}

func profileFromSection(id route.ProfileID, sec auth.DBXSection) registry.ProfileSpec {
	host := NormalizeWorkspaceHost(sec.Host)
	authKind := inferSectionAuth(sec)
	return registry.ProfileSpec{
		ID:            id,
		Provider:      route.ProviderDatabricks,
		Endpoint:      route.EndpointSpec{Host: host},
		AuthSpec:      route.AuthSpec{Kind: string(authKind)},
		BaseURL:       host,
		WorkspaceHost: host,
		Auth:          authKind,
		Billing:       meter.BillingAPI,
		Options:       map[string]any{"cli_profile": sec.Name},
	}
}

func inferSectionAuth(sec auth.DBXSection) reach.AuthKind {
	authType := strings.ToLower(strings.TrimSpace(sec.AuthType))
	switch {
	case strings.Contains(authType, "m2m") || sec.ClientID != "" || sec.ClientSecret != "":
		return reach.AuthM2M
	case strings.Contains(authType, "oauth"):
		return reach.AuthOAuth
	case sec.Token != "" || strings.Contains(authType, "pat"):
		return reach.AuthPAT
	default:
		// A section with no service-principal or token keys is the vendor CLI's user sign-in.
		return reach.AuthOAuth
	}
}

// CLIProfileName returns the ~/.databrickscfg section name mapped to profile.
func CLIProfileName(profile registry.ProfileSpec) string {
	if raw, ok := profile.Options["cli_profile"].(string); ok {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			return trimmed
		}
	}
	return string(profile.ID)
}

// WorkspaceHost resolves the normalized https://host for profile, falling back to its INI section.
func WorkspaceHost(profile registry.ProfileSpec, sec auth.DBXSection) string {
	for _, candidate := range []string{profile.WorkspaceHost, profile.BaseURL, sec.Host} {
		if h := NormalizeWorkspaceHost(candidate); h != "" {
			return h
		}
	}
	return ""
}

// NormalizeWorkspaceHost normalizes a workspace URL or bare hostname to "https://host[:port]".
func NormalizeWorkspaceHost(raw string) string {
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
