package gateway

import (
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/routing/models"
)

func validDiscoverAuth(kind string) bool {
	return kind == "" || kind == "m2m" || kind == "oauth" || kind == "pat"
}

func validateDiscoverScope(a discoverArgs) error {
	if !validDiscoverAuth(a.auth) {
		return fmt.Errorf("--auth must be m2m, oauth or pat")
	}
	if a.timeout <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	if a.model != "" && !route.ModelID(a.model).Valid() {
		return fmt.Errorf("--model must be an exact plain model id")
	}
	return nil
}

func scopeDiscoverModel(in *reach.MatrixInput, group string, model route.ModelID) error {
	if model == "" {
		return nil
	}
	id := model
	if group == discoverGateway {
		id = route.ModelID(gatewayServedPrefix) + model
	}
	if !slices.Contains(in.Models, id) {
		return fmt.Errorf("model %s is not listed in the requested %s scope", model, group)
	}
	in.Models = []route.ModelID{id}
	return nil
}

func scopeDiscoverAuth(in *reach.MatrixInput, auth reach.AuthKind) error {
	if auth == "" {
		return nil
	}
	in.Profiles = slices.DeleteFunc(in.Profiles, func(p reach.ProfileRef) bool { return p.Auth != auth })
	if len(in.Profiles) == 0 {
		return fmt.Errorf("no configured %s principal in discovery scope", auth)
	}
	return nil
}

func scopeDiscoverInput(in *reach.MatrixInput, group string, cat *models.Catalog, opt discoverOpts) error {
	if opt.model != "" {
		return scopeDiscoverModel(in, group, opt.model)
	}
	if opt.mode != discoverSubset {
		return nil
	}
	if group == discoverGateway {
		in.Models = gatewayCatalogSubset(in.Models, cat)
	} else {
		in.Models = catalogSubset(in.Models, cat)
	}
	if len(in.Models) == 0 {
		return fmt.Errorf("no catalog model is named by the %s listing", group)
	}
	return nil
}
