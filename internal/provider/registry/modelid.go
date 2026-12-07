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
