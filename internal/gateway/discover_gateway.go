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
)

const gatewayServedPrefix = "system.ai."

// Discovery groups a run covers; serving is the default and keeps today's cells only.
const (
	discoverServing = "serving"
	discoverGateway = "gateway"
	discoverAll     = "all"
)

// gatewayGroup is the AI Gateway endpoint recipe (the gateway profile's row) and its cached system.ai listing.
type gatewayGroup struct {
	spec registry.ProviderSpec
	prof registry.ProfileSpec
	list []reach.ServedModel
}

// checkDiscoverGroup refuses a group name outside the closed set.
func checkDiscoverGroup(group string) error {
	if !slices.Contains([]string{discoverServing, discoverGateway, discoverAll}, group) {
		return fmt.Errorf("--group must be serving, gateway or all, not %q", group)
	}
	return nil
}

// discoverGatewayGroup loads the gateway group and adds its ids to in; it returns nil for group serving.
func discoverGatewayGroup(reg *registry.Registry, in *reach.MatrixInput, group string) (*gatewayGroup, error) {
	if group == discoverServing {
		return nil, nil
	}
	gw, err := loadGatewayGroup(reg)
	if err != nil {
		return nil, err
	}
	gw.addTo(in, group)
	return gw, nil
}

// loadGatewayGroup reads the one enabled gateway-surface profile and its cached listing; it errors on none or several.
func loadGatewayGroup(reg *registry.Registry) (*gatewayGroup, error) {
	var found []registry.ProfileSpec
	for _, p := range reg.DatabricksProfiles() {
		if p.Surface == route.SurfaceGateway {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("--group gateway needs exactly one enabled databricks profile with surface gateway, found %d", len(found))
	}
	spec, prof, _ := reg.Profile(route.ProviderDatabricks, found[0].ID)
	login := route.ProviderDatabricks.Login(prof.ID)
	entry, ok := dbxServedCache().Entry(string(login))
	if !ok || len(entry.Models) == 0 {
		return nil, fmt.Errorf("no cached served listing for the gateway profile %s", login)
	}
	for _, m := range entry.Models {
		if m.Served != route.ModelID(gatewayServedPrefix)+m.ID {
			return nil, fmt.Errorf("gateway listing %s: model %q is served as %q, not %s<id>", login, m.ID, m.Served, gatewayServedPrefix)
		}
	}
	return &gatewayGroup{spec: spec, prof: prof, list: entry.Models}, nil
}

// addTo puts every system.ai id into the input; group gateway drops the serving ids, so only gateway cells remain.
func (g *gatewayGroup) addTo(in *reach.MatrixInput, group string) {
	if group == discoverGateway {
		in.Models = nil
	}
	for _, m := range g.list {
		in.Models = append(in.Models, route.ModelID(gatewayServedPrefix)+m.ID)
	}
}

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

// call sends one probe to the cell's own host and credential on the gateway path.
func (g *gatewayGroup) call(ctx context.Context, d *discoverCaller, cell reach.Cell) (inventory.CallResult, error) {
	spec, prof, ok := d.reg.Profile(cell.Provider, cell.Profile)
	if !ok {
		return inventory.CallResult{}, fmt.Errorf("no registry row for %s", cell.Provider.Login(cell.Profile))
	}
	i := slices.IndexFunc(g.list, func(m reach.ServedModel) bool { return m.ID == cell.Model })
	if i < 0 {
		return inventory.CallResult{}, fmt.Errorf("%s is not in the gateway listing", cell.Model)
	}
	sm := g.list[i]
	ep, err := g.endpoint(cell.Host, sm.Wire)
	if err != nil {
		return inventory.CallResult{}, err
	}
	au := spec.EffectiveAuth(prof) // the cell's own credential; upstream acquires it for the cell's profile
	target := route.Resolved{
		Provider: cell.Provider, Profile: cell.Profile, Login: cell.Provider.Login(cell.Profile),
		Model: cell.Model, Served: sm.Served, Wire: sm.Wire, Surface: route.SurfaceGateway,
		EndpointSpec: &ep, AuthSpec: &au,
	}
	if !sm.Wire.Valid() {
		return inventory.CallResult{}, fmt.Errorf("no wire known for %s", cell.ID())
	}
	endpoint, err := registry.Endpoint(target, spec, prof)
	if err != nil {
		return inventory.CallResult{}, err
	}
	res := inventory.CallResult{Served: sm.Served, Wire: sm.Wire, Endpoint: endpoint}
	if sm.Wire == route.WireInvocations || !sm.Chat() {
		res.Untested, res.ErrorKind = true, "not a chat endpoint"
		return res, nil
	}
	res.HTTPStatus, res.ErrorKind = d.send(ctx, target, sm.Served)
	return res, nil
}
