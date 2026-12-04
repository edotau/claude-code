package registry

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// ServedModel maps a catalog id to the provider's served id via its model_prefix options ("databricks-" + family).
func ServedModel(provider ProviderSpec, model route.ModelID) route.ModelID {
	prefix, families := modelPrefix(provider)
	m := string(model)
	if prefix == "" || m == "" || strings.HasPrefix(m, prefix) {
		return model
	}
	for _, family := range families {
		if strings.HasPrefix(m, family) {
			return route.ModelID(prefix + m)
		}
	}
	return model
}

// CatalogModel is ServedModel's inverse: a served foundation-model id without the provider prefix.
func CatalogModel(provider ProviderSpec, served route.ModelID) route.ModelID {
	prefix, families := modelPrefix(provider)
	rest, ok := strings.CutPrefix(string(served), prefix)
	if prefix == "" || !ok {
		return served
	}
	for _, family := range families {
		if strings.HasPrefix(rest, family) {
			return route.ModelID(rest)
		}
	}
	return served
}

func modelPrefix(provider ProviderSpec) (string, []string) {
	prefix, _ := provider.Options["model_prefix"].(string)
	raw, _ := provider.Options["model_prefix_families"].([]any)
	families := make([]string, 0, len(raw))
	for _, f := range raw {
		if s, ok := f.(string); ok && s != "" {
			families = append(families, s)
		}
	}
	return prefix, families
}
