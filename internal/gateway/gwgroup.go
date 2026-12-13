package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	dbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
)

// endpoint is the gateway row's endpoint on the cell's own host; a missing part is an error, never a substitute.
func (g *gatewayGroup) endpoint(host string, wire route.Wire) (route.EndpointSpec, error) {
	eff := g.spec.GatewayEndpoint.Clone()
	if eff.BaseURL == "" {
		eff = g.spec.Endpoint.Clone()
	}
	switch {
	case strings.TrimSpace(host) == "":
		return route.EndpointSpec{}, errors.New("gateway call: the profile has no workspace host")
	case !strings.Contains(eff.BaseURL, "{host}"):
		return route.EndpointSpec{}, fmt.Errorf("gateway endpoint: base_url %q has no {host}", eff.BaseURL)
	case eff.WirePaths[wire] == "":
		return route.EndpointSpec{}, fmt.Errorf("gateway endpoint: no wire_paths entry for wire %q", wire)
	}
	eff.Host = host
	return eff, nil
}

// aiGatewayCellProfile maps an ok reach.db cell (native ai-gateway or legacy databricks gateway) to its gw-* profile.
func aiGatewayCellProfile(cell reach.Cell) (route.ProfileID, bool) {
	if cell.Provider == route.ProviderAIGateway && (cell.Group == "" || cell.Group == reach.GroupGateway) {
		return cell.Profile, true
	}
	if cell.Provider == route.ProviderDatabricks && cell.Group == reach.GroupGateway {
		return registry.AIGatewayProfileID(cell.Profile), true
	}
	return "", false
}

// isAIGatewayVerified reports whether gwProfile (or workspace profile) has a verified AI Gateway row.
func isAIGatewayVerified(v map[reach.CellID]bool, gwProfile route.ProfileID, plain route.ModelID) bool {
	if v[reach.Cell{Provider: route.ProviderAIGateway, Profile: gwProfile, Group: reach.GroupGateway, Model: plain}.ID()] {
		return true
	}
	if v[reach.Cell{Provider: route.ProviderDatabricks, Profile: gwProfile, Group: reach.GroupGateway, Model: plain}.ID()] {
		return true
	}
	if src, ok := registry.AIGatewaySourceProfile(gwProfile); ok {
		return v[reach.Cell{Provider: route.ProviderDatabricks, Profile: src, Group: reach.GroupGateway, Model: plain}.ID()]
	}
	return false
}

// aiGatewayProfileServedFrom builds an ai-gateway profile's listing from gateway cache models and reach.db rows.
func aiGatewayProfileServedFrom(
	gwModels []reach.ServedModel, rows *reachRows, gwProfile route.ProfileID, verified map[reach.CellID]bool,
) []reach.ServedModel {
	byID := make(map[route.ModelID]reach.ServedModel, len(gwModels))
	for _, m := range gwModels {
		plain := route.ModelID(strings.TrimPrefix(string(m.ID), gatewayServedPrefix))
		if !isAIGatewayVerified(verified, gwProfile, plain) {
			continue
		}
		m.ID = plain
		m.Served = route.ModelID(gatewayServedPrefix) + plain
		m.Ready = true
		byID[plain] = m
	}
	if rows != nil {
		for _, c := range rows.byGWProfile[gwProfile] {
			if _, exists := byID[c.Cell.Model]; exists {
				continue
			}
			byID[c.Cell.Model] = reach.ServedModel{
				ID: c.Cell.Model, Served: cmp.Or(c.Served, route.ModelID(gatewayServedPrefix)+c.Cell.Model),
				Wire: c.Wire, Task: "llm/v1/chat", Ready: true,
			}
		}
	}
	out := make([]reach.ServedModel, 0, len(byID))
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		out = append(out, byID[id])
	}
	return out
}

// AIGatewayVSCodeChecks builds VS Code picker gateway ProfileCheck items for each workspace using verified rows.
func AIGatewayVSCodeChecks(ctx context.Context, reg *registry.Registry, dbxChecks []dbx.ProfileCheck) []dbx.ProfileCheck {
	if reg == nil {
		return nil
	}
	byProfile := make(map[route.ProfileID]dbx.ProfileCheck, len(dbxChecks))
	for _, ch := range dbxChecks {
		byProfile[ch.Profile] = ch
	}
	rows, _ := verifiedRows(ctx)
	var verified map[reach.CellID]bool
	if rows != nil {
		verified = verifiedForRegistry(reg, rows.cells)
	}
	cache := dbxServedCache()
	now := time.Now().UTC()
	var out []dbx.ProfileCheck
	if legacy := reg.AIGatewayProfiles(); len(legacy) > 0 {
		var gwModels []reach.ServedModel
		if entry, ok := cache.Entry(gatewayCacheKey); ok {
			gwModels = entry.Models
		}
		for _, prof := range legacy {
			if served := aiGatewayProfileServedFrom(gwModels, rows, prof.ID, verified); len(served) > 0 {
				out = append(out, buildAIGatewayProfileCheck(prof, served, byProfile, now))
			}
		}
		return out
	}
	for _, prof := range reg.DatabricksProfiles() {
		if prof.ManualOnly() || prof.Surface == route.SurfaceGateway {
			continue
		}
		host := cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host, byProfile[prof.ID].Host)
		gwModels, _ := cachedGatewayModelsForHost(cache, host)
		served := aiGatewayProfileServedFrom(gwModels, rows, prof.ID, verified)
		if len(served) == 0 {
			continue
		}
		out = append(out, buildAIGatewayProfileCheck(prof, served, byProfile, now))
	}
	return out
}

func buildAIGatewayProfileCheck(
	prof registry.ProfileSpec, served []reach.ServedModel,
	byProfile map[route.ProfileID]dbx.ProfileCheck, now time.Time,
) dbx.ProfileCheck {
	modelsList := make([]reach.ServedModel, 0, len(served))
	for _, m := range served {
		m.ID = cmp.Or(m.Served, route.ModelID(gatewayServedPrefix)+m.ID)
		modelsList = append(modelsList, m)
	}
	host := cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host)
	provID := cmp.Or(prof.Provider, route.ProviderDatabricks)
	ch := dbx.ProfileCheck{
		Profile: prof.ID, Login: provID.Login(prof.ID),
		Surface: route.SurfaceGateway, Host: host,
		Auth: prof.Auth, Health: reach.HealthOK, Models: modelsList, CheckedAt: now,
		Account: reach.AccountBinding{
			Provider: provID, Profile: prof.ID, HostURL: host,
			Auth: reach.AccountAuth{Kind: prof.Auth, Health: reach.HealthOK},
		},
	}
	srcID := prof.ID
	if mapped, ok := registry.AIGatewaySourceProfile(prof.ID); ok {
		srcID = mapped
	}
	if src, found := byProfile[srcID]; found {
		ch.Host = cmp.Or(src.Host, ch.Host)
		ch.Health = src.Health
		ch.SP, ch.UserOAuth = src.SP, src.UserOAuth
		ch.Account = src.Account
		ch.Account.Provider, ch.Account.Profile = provID, prof.ID
	}
	return ch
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

// allVerifiedModels lists every ok gateway model on prof (including dual-served models) for SurfaceGateway cells.
func (g *gatewayGroup) allVerifiedModels(prof route.ProfileID, v map[reach.CellID]bool) []reach.ServedModel {
	var out []reach.ServedModel
	for _, m := range g.list {
		if !m.Wire.Valid() || m.Wire == route.WireInvocations || !m.Chat() ||
			!gatewayVerified(v, prof, reach.GroupGateway, m.ID) {
			continue
		}
		m.Served, m.Ready = "", true
		out = append(out, m)
	}
	return out
}

// verifiedByWire groups the profile's ok gateway models (including dual-served models) by listed wire.
func (g *gatewayGroup) verifiedByWire(prof route.ProfileID, v map[reach.CellID]bool) []wireGroup {
	var out []wireGroup
	for _, m := range g.allVerifiedModels(prof, v) {
		i := slices.IndexFunc(out, func(w wireGroup) bool { return w.wire == m.Wire })
		if i < 0 {
			out = append(out, wireGroup{wire: m.Wire})
			i = len(out) - 1
		}
		out[i].models = append(out[i].models, m.ID)
	}
	return out
}

// cells adds gateway-surface cells on a workspace profile for all its ok gateway rows, each on its own verified list.
func (g *gatewayGroup) cells(
	cells []inventory.CellSpec, spec registry.ProviderSpec, prof registry.ProfileSpec, login route.LoginID,
	cat *models.Catalog, filter inventoryFilter, asked bool, v map[reach.CellID]bool,
) []inventory.CellSpec {
	host := strings.TrimSpace(cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host))
	if g == nil || spec.ID != route.ProviderDatabricks || prof.Surface == route.SurfaceGateway || host == "" {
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

// stampGateway points an explicit SurfaceGateway hop (or a gateway-only model) at the workspace's gateway endpoint.
func stampGateway(reg *registry.Registry, r route.Resolved, spec registry.ProviderSpec, prof registry.ProfileSpec) route.Resolved {
	if r.Provider != route.ProviderDatabricks {
		return r
	}
	plain := route.ModelID(strings.TrimPrefix(string(r.Model), gatewayServedPrefix))
	explicitGW := r.Surface == route.SurfaceGateway
	if !explicitGW {
		if spec.EffectiveSurface(prof) != route.SurfaceServing {
			return r
		}
		v := verifiedForRegistry(reg, loadVerifiedCells(context.Background()))
		if !gatewayVerified(v, prof.ID, reach.GroupGateway, plain) || gatewayVerified(v, prof.ID, reach.GroupServing, plain) {
			return r
		}
	}
	host := cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host)
	r.Surface, r.Served, r.ModelNaming, r.EndpointSpec = route.SurfaceGateway, gatewayServedPrefix+plain, nil, nil
	if ep, err := (&gatewayGroup{spec: spec}).endpoint(host, r.Wire); err == nil {
		r.EndpointSpec = &ep
	}
	au := spec.EffectiveAuth(prof)
	r.AuthSpec = &au
	return r
}
