package registry

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

// versionSep rewrites every from between two digits as to: "5-5" is served as "5.5" and "3-5-1" as "3.5.1", and back.
func versionSep(id string, from, to byte) string {
	digit := func(i int) bool { return i >= 0 && i < len(id) && id[i] >= '0' && id[i] <= '9' }
	out := []byte(id)
	for i := range out {
		if out[i] == from && digit(i-1) && digit(i+1) {
			out[i] = to
		}
	}
	return string(out)
}

// ServedModel maps a catalog id to the provider's served id: its model_prefix, or dots under model_version_dots.
func ServedModel(provider ProviderSpec, model route.ModelID) route.ModelID {
	if dots, _ := provider.Options["model_version_dots"].(bool); dots {
		return route.ModelID(versionSep(string(model), '-', '.'))
	}
	prefix, _ := provider.Options["model_prefix"].(string)
	if prefix == "" || model == "" || strings.HasPrefix(string(model), prefix) {
		return model
	}
	return route.ModelID(prefix) + model
}

// ServedIn is the id a login serves model under: the listing's own spelling when it has one, else ServedModel's
// rule. Under a prefix, a listed bare id with no prefixed twin is a workspace's own endpoint and stays as is.
func ServedIn(provider ProviderSpec, model route.ModelID, listed []reach.ServedModel) route.ModelID {
	mapped, bare := ServedModel(provider, model), false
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
	if prefix, _ := provider.Options["model_prefix"].(string); prefix != "" && bare {
		return model
	}
	return mapped
}

// ModelWire reads the model_wires option (id prefix -> wire); the longest matching prefix wins, false when none does.
func ModelWire(provider ProviderSpec, model route.ModelID) (route.Wire, bool) {
	table, _ := provider.Options["model_wires"].(map[string]any)
	best, wire := -1, route.Wire("")
	for prefix, value := range table {
		w, ok := value.(string)
		if !ok || !route.Wire(w).Valid() || len(prefix) <= best || !strings.HasPrefix(string(model), prefix) {
			continue
		}
		best, wire = len(prefix), route.Wire(w)
	}
	return wire, best >= 0
}

// CatalogModel is ServedModel's inverse; a served id without the prefix is a workspace's own endpoint and stays as is.
func CatalogModel(provider ProviderSpec, served route.ModelID) route.ModelID {
	if dots, _ := provider.Options["model_version_dots"].(bool); dots {
		return route.ModelID(versionSep(string(served), '.', '-')) // only version dots: "model.v1" keeps its dot
	}
	prefix, _ := provider.Options["model_prefix"].(string)
	rest, ok := strings.CutPrefix(string(served), prefix)
	if prefix == "" || !ok || rest == "" {
		return served
	}
	return route.ModelID(rest)
}
