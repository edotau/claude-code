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
	hopEp := r.EndpointInfo()
	useGateway := r.Surface == route.SurfaceGateway && provider.GatewayEndpoint.BaseURL != "" &&
		r.Endpoint == "" && hopEp.BaseURL == ""
	eff := provider.EffectiveEndpoint(profile)
	if useGateway {
		eff = provider.EffectiveGatewayEndpoint(profile)
	}
	eff = eff.Merge(hopEp)
	template, host := baseTemplate(r, provider, profile, eff, hopEp, useGateway)
	if strings.Contains(template, "{host}") && host == "" {
		return "", fmt.Errorf("no workspace host for %s", r.Login)
	}
	base := strings.ReplaceAll(template, "{host}", host)
	if !usableURL(base) {
		return "", fmt.Errorf("no usable base URL for %s", r.Login)
	}
	base = strings.TrimRight(base, "/")
	if suffix := eff.WirePaths[r.Wire]; suffix != "" && !strings.HasSuffix(base, suffix) {
		base += suffix
	}
	return base, nil
}

// baseTemplate: hop endpoint, else hop EndpointSpec base, else gateway surface template, else profile/provider base.
func baseTemplate(
	r route.Resolved, provider ProviderSpec, profile ProfileSpec, eff, hopEp route.EndpointSpec, useGateway bool,
) (template, host string) {
	provBase := cmp.Or(provider.Endpoint.BaseURL, provider.BaseURL)
	profBase := cmp.Or(profile.Endpoint.BaseURL, profile.BaseURL)
	host = stripScheme(cmp.Or(hopEp.Host, profile.Endpoint.Host, profile.WorkspaceHost, eff.Host))
	if r.Endpoint != "" {
		return r.Endpoint, host
	}
	if hopEp.BaseURL != "" {
		return hopEp.BaseURL, host
	}
	if useGateway {
		if host == "" && profBase != "" && bareHost(profBase) {
			host = stripScheme(strings.TrimRight(profBase, "/"))
		}
		return eff.BaseURL, host
	}
	// A bare-host profile base fills a {host} template (an imported workspace); otherwise it is the endpoint.
	if profBase != "" && (!bareHost(profBase) || !strings.Contains(provBase, "{host}")) {
		return profBase, host
	}
	if profBase != "" {
		host = cmp.Or(host, stripScheme(strings.TrimRight(profBase, "/")))
	}
	return cmp.Or(provBase, eff.BaseURL), host
}

func stripScheme(raw string) string {
	s := strings.TrimPrefix(raw, "https://")
	return strings.TrimPrefix(s, "http://")
}

// usableURL is a filled template with an http(s) scheme and a host.
func usableURL(base string) bool {
	u, err := url.Parse(base)
	return err == nil && !strings.Contains(base, "{") && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http")
}

func bareHost(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && strings.Trim(u.Path, "/") == ""
}
