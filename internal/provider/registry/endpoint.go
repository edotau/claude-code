package registry

import (
	"cmp"
	"fmt"
	"net/url"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// Endpoint is the one upstream base URL definition: host fills the template, then the wire_paths suffix is added.
func Endpoint(r route.Resolved, provider ProviderSpec, profile ProfileSpec) (string, error) {
	template, host := baseTemplate(r, provider, profile)
	base := strings.ReplaceAll(template, "{host}", host)
	if base == "" || strings.Contains(base, "{") {
		return "", fmt.Errorf("no usable base URL for %s", r.Login)
	}
	if _, err := url.Parse(base); err != nil {
		return "", fmt.Errorf("invalid base URL for %s", r.Login)
	}
	base = strings.TrimRight(base, "/")
	if suffix := wirePath(provider, r.Wire); suffix != "" && !strings.HasSuffix(base, suffix) {
		base += suffix
	}
	return base, nil
}

// baseTemplate: hop endpoint, else a profile base with a path, else the provider template.
func baseTemplate(r route.Resolved, provider ProviderSpec, profile ProfileSpec) (template, host string) {
	host = strings.TrimPrefix(profile.WorkspaceHost, "https://")
	if r.Endpoint != "" {
		return r.Endpoint, host
	}
	if profile.BaseURL != "" && !bareHost(profile.BaseURL) {
		return profile.BaseURL, host
	}
	if profile.BaseURL != "" {
		host = cmp.Or(host, strings.TrimPrefix(strings.TrimRight(profile.BaseURL, "/"), "https://"))
	}
	return provider.BaseURL, host
}

func bareHost(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && strings.Trim(u.Path, "/") == ""
}

// wirePath reads the provider's wire_paths option, e.g. {"anthropic": "/anthropic"} on Databricks serving.
func wirePath(provider ProviderSpec, wire route.Wire) string {
	paths, _ := provider.Options["wire_paths"].(map[string]any)
	path, _ := paths[string(wire)].(string)
	return path
}
