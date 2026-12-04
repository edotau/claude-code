package registry

import (
	"cmp"
	"fmt"
	"net/url"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// Endpoint is the one place a route's upstream base URL is decided: hop endpoint, else profile, else provider base.
func Endpoint(r route.Resolved, provider ProviderSpec, profile ProfileSpec) (string, error) {
	base := cmp.Or(r.Endpoint, profile.BaseURL, provider.BaseURL)
	if profile.WorkspaceHost != "" {
		base = strings.ReplaceAll(base, "{host}", strings.TrimPrefix(profile.WorkspaceHost, "https://"))
	}
	if base == "" || strings.Contains(base, "{") {
		return "", fmt.Errorf("no usable base URL for %s", r.Login)
	}
	if _, err := url.Parse(base); err != nil {
		return "", fmt.Errorf("invalid base URL for %s", r.Login)
	}
	base = strings.TrimRight(base, "/")
	// Databricks: add the /serving-endpoints root an imported host lacks, and /anthropic for the Messages API.
	if provider.ID != route.ProviderDatabricks || strings.HasSuffix(base, "/serving-endpoints/anthropic") {
		return base, nil
	}
	if !strings.HasSuffix(base, "/serving-endpoints") {
		base += "/serving-endpoints"
	}
	if r.Wire == route.WireAnthropic {
		base += "/anthropic"
	}
	return base, nil
}
