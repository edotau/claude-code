package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
)

const gatewayServedPrefix = "system.ai."

const gatewayCacheKey = "databricks:gateway"

// Discovery groups a run covers; serving is the default and keeps today's cells only.
const (
	discoverServing = "serving"
	discoverGateway = "gateway"
	discoverAll     = "all"
)

// gatewayGroup is the Databricks provider's AI Gateway endpoint recipe and its system.ai model list.
type gatewayGroup struct {
	spec registry.ProviderSpec
	list []reach.ServedModel
}

// checkDiscoverGroup refuses a group name outside the closed set.
func checkDiscoverGroup(group string) error {
	if !slices.Contains([]string{discoverServing, discoverGateway, discoverAll}, group) {
		return fmt.Errorf("--group must be serving, gateway or all, not %q", group)
	}
	return nil
}

// discoverGatewayGroup loads the gateway group from live workspace discovery or cache and adds its ids to in.
func discoverGatewayGroup(
	ctx context.Context, reg *registry.Registry, lazy *lazyVault, provider route.ProviderID, in *reach.MatrixInput, group string,
) (*gatewayGroup, error) {
	if group == discoverServing && provider != route.ProviderAIGateway {
		return nil, nil
	}
	spec, ok := reg.Provider(provider)
	if !ok || (spec.GatewayEndpoint.BaseURL == "" && spec.Endpoint.BaseURL == "") {
		return nil, fmt.Errorf("--group gateway requires %s gateway endpoint in the provider registry", provider)
	}
	list, err := fetchOrCachedGatewayModels(ctx, reg, lazy, in.Profiles)
	if err != nil {
		return nil, err
	}
	gw := &gatewayGroup{spec: spec, list: list}
	gw.addTo(in, group)
	return gw, nil
}

// fetchOrCachedGatewayModels lists Unity Catalog system.ai model services via the first serving profile, else cache.
func fetchOrCachedGatewayModels(
	ctx context.Context, reg *registry.Registry, lazy *lazyVault, profiles []reach.ProfileRef,
) ([]reach.ServedModel, error) {
	var lastErr error
	for _, ref := range profiles {
		spec, prof, ok := reg.Profile(ref.Provider, ref.Profile)
		if !ok || ref.Host == "" {
			continue
		}
		tok, err := lazy.Acquire(ctx, spec, prof)
		if err != nil {
			lastErr = err
			continue
		}
		list, err := inventory.FetchDatabricksGateway(ctx, nil, ref.Host, tok.Value)
		if err == nil && len(list) > 0 {
			_ = dbxServedCache().PutHost(gatewayCacheKey, ref.Host, list, time.Now().UTC())
			return list, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	if entry, ok := dbxServedCache().Entry(gatewayCacheKey); ok && len(entry.Models) > 0 {
		return entry.Models, nil
	}
	return nil, fmt.Errorf("list databricks gateway models: %w", cmpError(lastErr, "no serving profile returned models"))
}

func cmpError(err error, fallback string) error {
	if err != nil {
		return err
	}
	return errors.New(fallback)
}

// loadGatewayGroup builds the plan-time gateway group from ProviderSpec.GatewayEndpoint and verified reach.db rows.
func loadGatewayGroup(ctx context.Context, reg *registry.Registry) (*gatewayGroup, error) {
	rows, err := verifiedRows(ctx)
	if err != nil {
		return nil, err
	}
	return loadGatewayGroupFrom(reg, rows)
}

func loadGatewayGroupFrom(reg *registry.Registry, rows *reachRows) (*gatewayGroup, error) {
	spec, ok := reg.Provider(route.ProviderDatabricks)
	if !ok || spec.GatewayEndpoint.BaseURL == "" {
		return nil, errors.New("databricks provider has no gateway_endpoint")
	}
	if rows == nil {
		return nil, errors.New("no verified gateway rows in reach.db")
	}
	var list []reach.ServedModel
	seen := map[route.ModelID]bool{}
	for _, c := range rows.checks {
		if c.Cell.Provider != route.ProviderDatabricks || c.Cell.Group != reach.GroupGateway || seen[c.Cell.Model] {
			continue
		}
		seen[c.Cell.Model] = true
		list = append(list, reach.ServedModel{
			ID: c.Cell.Model, Served: c.Served, Wire: c.Wire, Task: "llm/v1/chat", Ready: true,
		})
	}
	if len(list) == 0 {
		return nil, errors.New("no verified gateway rows in reach.db")
	}
	return &gatewayGroup{spec: spec, list: list}, nil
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
