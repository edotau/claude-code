package gateway

import (
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/registry"
)

func validateProbeArgs(provider, model, wire, auth string, timeout time.Duration) error {
	switch {
	case route.ProviderID(provider) != route.ProviderAIGateway:
		return fmt.Errorf("--provider must be %s, not %q", route.ProviderAIGateway, provider)
	case strings.TrimSpace(model) == "":
		return fmt.Errorf("--model is required")
	case wire != "" && !route.Wire(wire).Valid():
		return fmt.Errorf("--wire %q is not a wire", wire)
	case !validDiscoverAuth(auth):
		return fmt.Errorf("--auth must be m2m, oauth or pat")
	case timeout <= 0:
		return fmt.Errorf("--timeout must be positive")
	}
	return nil
}

func (p *prober) principal(spec registry.ProviderSpec, prof registry.ProfileSpec) registry.ProfileSpec {
	if p.auth != "" {
		return principalForAuth(spec, prof, p.auth)
	}
	if principals := prof.Principals(spec); len(principals) > 0 {
		return principals[0]
	}
	return prof
}
