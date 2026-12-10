package gateway

import (
	"context"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// prefixProvider names the provider whose served-name prefix the model carries ("databricks-claude-sonnet-5-5" ->
// databricks), from each provider's model_naming template; "" when no provider prefixes it.
func prefixProvider(ctx context.Context, vaultPath, model string) route.ProviderID {
	if model == "" {
		return ""
	}
	reg, err := launchRegistry(ctx, vaultPath)
	if err != nil {
		return ""
	}
	for _, p := range reg.AllProviders() {
		if pre := p.ModelNaming.Prefix(); pre != "" && strings.HasPrefix(model, pre) {
			return p.ID
		}
	}
	return ""
}
