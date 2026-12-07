package registry

import (
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
)

// versionDash is a version written with a dash between two digits ("5-5"); GitHub serves it with a dot ("5.5").
var versionDash = regexp.MustCompile(`(\d)-(\d)`)

// ServedModel maps a catalog id to the provider's served id: its model_prefix, or dots under model_version_dots.
func ServedModel(provider ProviderSpec, model route.ModelID) route.ModelID {
	if dots, _ := provider.Options["model_version_dots"].(bool); dots {
		return route.ModelID(versionDash.ReplaceAllString(string(model), "$1.$2"))
	}
	prefix, _ := provider.Options["model_prefix"].(string)
	if prefix == "" || model == "" || strings.HasPrefix(string(model), prefix) {
		return model
	}
	return route.ModelID(prefix) + model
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
		return route.ModelID(strings.ReplaceAll(string(served), ".", "-"))
	}
	prefix, _ := provider.Options["model_prefix"].(string)
	rest, ok := strings.CutPrefix(string(served), prefix)
	if prefix == "" || !ok || rest == "" {
		return served
	}
	return route.ModelID(rest)
}
