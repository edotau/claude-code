package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
)

// endpoint is the gateway row's endpoint on the cell's own host; a missing part is an error, never a substitute.
func (g *gatewayGroup) endpoint(host string, wire route.Wire) (route.EndpointSpec, error) {
	eff := g.spec.EffectiveEndpoint(g.prof)
	login := route.ProviderDatabricks.Login(g.prof.ID)
	switch {
	case strings.TrimSpace(host) == "":
		return route.EndpointSpec{}, errors.New("gateway call: the profile has no workspace host")
	case !strings.Contains(eff.BaseURL, "{host}"):
		return route.EndpointSpec{}, fmt.Errorf("gateway profile %s: base_url %q has no {host} to fill with the profile's host", login, eff.BaseURL)
	case eff.WirePaths[wire] == "":
		return route.EndpointSpec{}, fmt.Errorf("gateway profile %s: no wire_paths entry for wire %q", login, wire)
	}
	eff.Host = host
	return eff, nil
}

// gatewayVerified is true when the reach store holds an ok row in group for the plain model on the profile.
func gatewayVerified(v map[reach.CellID]bool, prof route.ProfileID, group reach.Group, plain route.ModelID) bool {
	return v[reach.Cell{Provider: route.ProviderDatabricks, Profile: prof, Group: group, Model: plain}.ID()]
}

// verifiedModels lists the profile's ok gateway models that it does not also serve, as plain-id listing rows.
// Served stays empty: a system.ai. spelling in a listing marks the whole login as the gateway profile for ordering.
func (g *gatewayGroup) verifiedModels(prof route.ProfileID, v map[reach.CellID]bool) []reach.ServedModel {
	var out []reach.ServedModel
	for _, m := range g.list {
		if !m.Wire.Valid() || m.Wire == route.WireInvocations || !m.Chat() || !gatewayVerified(v, prof, reach.GroupGateway, m.ID) ||
			gatewayVerified(v, prof, reach.GroupServing, m.ID) {
			continue
		}
		m.Served, m.Ready = "", true
		out = append(out, m)
	}
	return out
}

// served adds the profile's gateway models to an existing listing; a cold listing stays cold.
func (g *gatewayGroup) served(listing []reach.ServedModel, prof registry.ProfileSpec, v map[reach.CellID]bool) []reach.ServedModel {
	if g == nil || len(listing) == 0 || prof.Surface == route.SurfaceGateway {
		return listing
	}
	return append(slices.Clone(listing), g.verifiedModels(prof.ID, v)...)
}

// profileCells lists the profile's gateway models in its served listing and adds their cells.
func (g *gatewayGroup) profileCells(
	cells []inventory.CellSpec, served map[route.LoginID][]reach.ServedModel, spec registry.ProviderSpec,
	prof registry.ProfileSpec, login route.LoginID, cat *models.Catalog, filter inventoryFilter, asked bool, v map[reach.CellID]bool,
) []inventory.CellSpec {
	if listing := g.served(served[login], prof, v); len(listing) > 0 { // an empty key would read as a listed login
		served[login] = listing
	}
	return g.cells(cells, spec, prof, login, cat, filter, asked, v)
}

// verifiedByWire groups the profile's ok gateway models by listed wire.
func (g *gatewayGroup) verifiedByWire(prof route.ProfileID, v map[reach.CellID]bool) []wireGroup {
	var out []wireGroup
	for _, m := range g.verifiedModels(prof, v) {
		i := slices.IndexFunc(out, func(w wireGroup) bool { return w.wire == m.Wire })
		if i < 0 {
			out = append(out, wireGroup{wire: m.Wire})
			i = len(out) - 1
		}
		out[i].models = append(out[i].models, m.ID)
	}
	return out
}

// cells adds gateway-surface cells on a serving profile for its ok gateway rows, each on its own verified list.
func (g *gatewayGroup) cells(
	cells []inventory.CellSpec, spec registry.ProviderSpec, prof registry.ProfileSpec, login route.LoginID,
	cat *models.Catalog, filter inventoryFilter, asked bool, v map[reach.CellID]bool,
) []inventory.CellSpec {
	if g == nil || spec.ID != route.ProviderDatabricks || prof.Surface == route.SurfaceGateway || strings.TrimSpace(prof.WorkspaceHost) == "" {
		return cells
	}
	byWire := g.verifiedByWire(prof.ID, v)
	first := len(cells)
	for _, agent := range agentsForProvider(spec.ID) {
		if filter.agent == "" || agent == filter.agent {
			cells = appendAgentCellsWith(cells, spec, prof, login, agent, byWire, cat, false, asked, filter.direct)
		}
	}
	for i := first; i < len(cells); i++ {
		ok := map[route.ModelID]bool{}
		for _, m := range cells[i].Models {
			ok[m] = true
		}
		cells[i].RequireVerified, cells[i].Verified = true, ok
	}
	return cells
}

// stampGateway points a gateway-model route on a serving profile at the gateway endpoint on the profile's own host.
func stampGateway(reg *registry.Registry, r route.Resolved, spec registry.ProviderSpec, prof registry.ProfileSpec) route.Resolved {
	if r.Provider != route.ProviderDatabricks || spec.EffectiveSurface(prof) != route.SurfaceServing {
		return r
	}
	plain := r.Model
	v := loadVerifiedCells(context.Background())
	if !gatewayVerified(v, prof.ID, reach.GroupGateway, plain) || gatewayVerified(v, prof.ID, reach.GroupServing, plain) {
		return r
	}
	gw, err := loadGatewayGroup(reg)
	if err != nil {
		return r
	}
	// Surface names the endpoint group on a proxied hop too: upstream refuses a gateway hop with no gateway endpoint.
	r.Surface, r.Served, r.ModelNaming, r.EndpointSpec = route.SurfaceGateway, gatewayServedPrefix+plain, nil, nil
	if ep, err := gw.endpoint(prof.WorkspaceHost, r.Wire); err == nil { // on error the route stays incomplete, never served elsewhere
		r.EndpointSpec = &ep
	}
	au := spec.EffectiveAuth(prof)
	r.AuthSpec = &au
	return r
}
