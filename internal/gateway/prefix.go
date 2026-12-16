package gateway

import (
	"context"
	"slices"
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

// hoistPrefixedModel moves a passthrough --model with a provider prefix into the launcher's own, so it picks the route.
func hoistPrefixedModel(ctx context.Context, lf launchFlags) launchFlags {
	if lf.model != "" {
		return lf
	}
	for i := 0; i < len(lf.rest); i++ {
		name, value, hasValue := strings.Cut(lf.rest[i], "=")
		if name == "--" {
			return lf
		}
		if name != "--model" {
			continue
		}
		end := i + 1
		if !hasValue {
			if end >= len(lf.rest) {
				return lf
			}
			value, end = lf.rest[end], end+1
		}
		if prefixProvider(ctx, lf.vaultPath, value) == "" {
			return lf
		}
		lf.model, lf.window = string(route.ModelID(value).Normalize()), longContext(value)
		lf.rest = slices.Concat(lf.rest[:i], lf.rest[end:])
		return lf
	}
	return lf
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
