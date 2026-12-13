package registry

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// ServedModel maps a catalog id to the provider's served id via ModelNamingSpec.
func ServedModel(provider ProviderSpec, model route.ModelID) route.ModelID {
	return ServedModelFor(provider, ProfileSpec{}, model)
}

// ServedModelFor maps a catalog id to a profile's served id via its effective ModelNamingSpec.
func ServedModelFor(provider ProviderSpec, prof ProfileSpec, model route.ModelID) route.ModelID {
	return provider.EffectiveModelNamingFor(prof).FormatServed(model)
}

// ServedIn is the id a login serves model under: the listing's own spelling when it has one, else ServedModel's
// rule. Under a prefix, a listed bare id with no prefixed twin is a workspace's own endpoint and stays as is.
func ServedIn(provider ProviderSpec, model route.ModelID, listed []reach.ServedModel) route.ModelID {
	return ServedInProfile(provider, ProfileSpec{}, model, listed)
}

// ServedInProfile resolves a profile's served model id from its listing or effective ModelNamingSpec.
func ServedInProfile(
	provider ProviderSpec, prof ProfileSpec, model route.ModelID, listed []reach.ServedModel,
) route.ModelID {
	naming := provider.EffectiveModelNamingFor(prof)
	resolved := provider.ResolveModel(model)
	mapped, bare := naming.FormatServed(resolved), false
	for _, m := range listed {
		switch {
		case m.ID == model && m.Served != "":
			return m.Served
		case resolved != model && m.ID == resolved && m.Served != "":
			return m.Served
		case m.ID == mapped:
			return mapped
		case m.ID == model || m.ID == resolved:
			bare = true
		}
	}
	if naming.Prefix() != "" && bare {
		return resolved
	}
	return mapped
}

// ModelWire reads model_wires (id prefix -> wire); the longest matching prefix wins, false when none does.
func ModelWire(provider ProviderSpec, model route.ModelID) (route.Wire, bool) {
	return ModelWireFor(provider, ProfileSpec{}, model)
}

// ModelWireFor reads profile-merged model_wires (id prefix -> wire); the longest matching prefix wins.
func ModelWireFor(provider ProviderSpec, prof ProfileSpec, model route.ModelID) (route.Wire, bool) {
	table := provider.EffectiveModelNamingFor(prof).ModelWires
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
	return CatalogModelFor(provider, ProfileSpec{}, served)
}

// CatalogModelFor is ServedModelFor's inverse using the profile's effective ModelNamingSpec.
func CatalogModelFor(provider ProviderSpec, prof ProfileSpec, served route.ModelID) route.ModelID {
	return provider.EffectiveModelNamingFor(prof).ParseCatalog(served)
}
