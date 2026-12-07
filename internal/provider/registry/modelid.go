package registry

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// ServedModel maps a catalog id to the provider's served id by adding its model_prefix ("databricks-").
func ServedModel(provider ProviderSpec, model route.ModelID) route.ModelID {
	prefix, _ := provider.Options["model_prefix"].(string)
	if prefix == "" || model == "" || strings.HasPrefix(string(model), prefix) {
		return model
	}
	return route.ModelID(prefix) + model
}

// CatalogModel is ServedModel's inverse; a served id without the prefix is a workspace's own endpoint and stays as is.
func CatalogModel(provider ProviderSpec, served route.ModelID) route.ModelID {
	prefix, _ := provider.Options["model_prefix"].(string)
	rest, ok := strings.CutPrefix(string(served), prefix)
	if prefix == "" || !ok || rest == "" {
		return served
	}
	return route.ModelID(rest)
}
