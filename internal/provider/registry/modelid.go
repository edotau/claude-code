package registry

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// ServedModel maps a catalog id to the provider's served id via ModelNamingSpec.
func ServedModel(provider ProviderSpec, model route.ModelID) route.ModelID {
	return provider.EffectiveModelNaming().FormatServed(model)
}

// ServedIn is the id a login serves model under: the listing's own spelling when it has one, else ServedModel's
// rule. Under a prefix, a listed bare id with no prefixed twin is a workspace's own endpoint and stays as is.
func ServedIn(provider ProviderSpec, model route.ModelID, listed []reach.ServedModel) route.ModelID {
	naming := provider.EffectiveModelNaming()
	mapped, bare := naming.FormatServed(model), false
	for _, m := range listed {
		switch {
		case m.ID == model && m.Served != "":
			return m.Served
		case m.ID == mapped:
			return mapped
		case m.ID == model:
			bare = true
		}
	}
	if naming.Prefix() != "" && bare {
		return model
	}
	return mapped
}

// ModelWire reads model_wires (id prefix -> wire); the longest matching prefix wins, false when none does.
func ModelWire(provider ProviderSpec, model route.ModelID) (route.Wire, bool) {
	table := provider.EffectiveModelNaming().ModelWires
	best, wire := -1, route.Wire("")
	for prefix, w := range table {
		if !w.Valid() || len(prefix) <= best || !strings.HasPrefix(string(model), prefix) {
			continue
		}
		best, wire = len(prefix), w
	}
	return wire, best >= 0
}

// CatalogModel is ServedModel's inverse; a served id without the prefix is a workspace's own endpoint and stays as is.
func CatalogModel(provider ProviderSpec, served route.ModelID) route.ModelID {
	return provider.EffectiveModelNaming().ParseCatalog(served)
}
