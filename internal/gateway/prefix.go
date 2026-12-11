package gateway

import (
	"context"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// prefixProvider names the provider whose served-name prefix the model carries ("databricks-claude-sonnet-5-5" ->
// databricks, "system.ai.claude-fable-5-2" -> ai-gateway); "" when no provider prefixes it.
func prefixProvider(ctx context.Context, vaultPath, model string) route.ProviderID {
	if model == "" {
		return ""
	}
	reg, err := launchRegistry(ctx, vaultPath)
	if err != nil {
		return ""
	}
	return prefixProviderIn(reg, model)
}

func prefixProviderIn(reg *registry.Registry, model string) route.ProviderID {
	if reg == nil || model == "" {
		return ""
	}
	for _, p := range reg.AllProviders() {
		if pre := p.ModelNaming.Prefix(); pre != "" && strings.HasPrefix(model, pre) {
			return p.ID
		}
	}
	return ""
}
