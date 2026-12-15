package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
)

const gatewayServedPrefix = "system.ai."

const gatewayCacheKey = "databricks:gateway"

func gatewayCacheKeyForHost(host string) string {
	raw := strings.TrimSpace(host)
	if raw == "" {
		return gatewayCacheKey
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return gatewayCacheKey
	}
	return gatewayCacheKey + ":" + strings.ToLower(u.Scheme+"://"+u.Host)
}

func cachedGatewayModelsForHost(cache *inventory.ServedCache, host string) ([]reach.ServedModel, bool) {
	if cache == nil {
		return nil, false
	}
	if host != "" {
		if entry, ok := cache.Entry(gatewayCacheKeyForHost(host)); ok && len(entry.Models) > 0 {
			return entry.Models, true
		}
	}
	if entry, ok := cache.Entry(gatewayCacheKey); ok && len(entry.Models) > 0 {
		return entry.Models, true
	}
	return nil, false
}

// Discovery groups a run covers; all is the default and covers both workspace serving and Unity AI Gateway.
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
	effProv := provider
	if effProv == route.ProviderAIGateway {
		if _, ok := reg.Provider(route.ProviderAIGateway); !ok || len(reg.AIGatewayProfiles()) == 0 {
			effProv = route.ProviderDatabricks
		}
	}
	spec, ok := reg.Provider(effProv)
	if !ok || (spec.GatewayEndpoint.BaseURL == "" && spec.Endpoint.BaseURL == "") {
		return nil, fmt.Errorf("--group gateway requires %s gateway endpoint in the provider registry", effProv)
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
	cache := dbxServedCache()
	client := discoverHTTPClient()
	now := time.Now().UTC()
	var lastErr error
	var firstHost string
	for _, ref := range profiles {
		spec, prof, ok := reg.Profile(ref.Provider, ref.Profile)
		if !ok || ref.Host == "" {
			continue
		}
		if firstHost == "" {
			firstHost = ref.Host
		}
		if entry, ok := cache.Entry(gatewayCacheKeyForHost(ref.Host)); ok &&
			len(entry.Models) > 0 && now.Sub(entry.FetchedAt) < 2*time.Minute {
			return entry.Models, nil
		}
		tokVal, err := acquireProfileBearer(ctx, lazy, spec, prof, ref.Auth)
		if err != nil {
			lastErr = err
			continue
		}
		list, err := inventory.FetchDatabricksGateway(ctx, client, ref.Host, tokVal)
		if err == nil && len(list) > 0 {
			_ = cache.PutHost(gatewayCacheKeyForHost(ref.Host), ref.Host, list, now)
			_ = cache.PutHost(gatewayCacheKey, ref.Host, list, now)
			return list, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	if models, ok := cachedGatewayModelsForHost(cache, firstHost); ok {
		return models, nil
	}
	return nil, fmt.Errorf("list databricks gateway models: %w", cmpError(lastErr, "no serving profile returned models"))
}

func acquireProfileBearer(
	ctx context.Context, lazy *lazyVault, spec registry.ProviderSpec, prof registry.ProfileSpec, kind reach.AuthKind,
) (string, error) {
	if kind != "" {
		tok, err := lazy.AcquireForAuth(ctx, spec, prof, kind)
		return tok.Value, err
	}
	tok, err := lazy.Acquire(ctx, spec, prof)
	return tok.Value, err
}

func discoverHTTPClient() *http.Client {
	opts := httpx.ProxyOptions{NoProxy: cmp.Or(os.Getenv("NO_PROXY"), os.Getenv("no_proxy"))}
	if bundle := paths.CABundle(); bundle != "" {
		if info, err := os.Stat(bundle); err == nil && !info.IsDir() {
			opts.CABundlePath = bundle
		}
	}
	remoteProxy := strings.TrimSpace(os.Getenv("CLAUDE_CODE_REMOTE_PROXY"))
	if !strings.EqualFold(remoteProxy, "tailnet_exit") {
		opts.ProxyURL = cmp.Or(
			remoteProxy,
			strings.TrimSpace(os.Getenv("ALL_PROXY")), strings.TrimSpace(os.Getenv("all_proxy")),
			strings.TrimSpace(os.Getenv("HTTPS_PROXY")), strings.TrimSpace(os.Getenv("https_proxy")),
			strings.TrimSpace(os.Getenv("HTTP_PROXY")), strings.TrimSpace(os.Getenv("http_proxy")),
		)
	}
	return httpx.WithSameOriginRedirects(httpx.NewClient(httpx.Options{Timeout: 20 * time.Second, Proxy: opts}))
}

func cmpError(err error, fallback string) error {
	if err != nil {
		return err
	}
	return errors.New(fallback)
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
		isDBXGW := c.Cell.Provider == route.ProviderDatabricks && c.Cell.Group == reach.GroupGateway
		isLegacyGW := c.Cell.Provider == route.ProviderAIGateway && (c.Cell.Group == "" || c.Cell.Group == reach.GroupGateway)
		if (!isDBXGW && !isLegacyGW) || seen[c.Cell.Model] {
			continue
		}
		seen[c.Cell.Model] = true
		list = append(list, reach.ServedModel{
			ID: c.Cell.Model, Served: cmp.Or(c.Served, route.ModelID(gatewayServedPrefix)+c.Cell.Model),
			Wire: c.Wire, Task: "llm/v1/chat", Ready: true,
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
	effProf := principalForAuth(spec, prof, cell.Auth)
	host := cmp.Or(cell.Host, effProf.WorkspaceHost, effProf.Endpoint.Host)
	ep, err := g.endpoint(host, sm.Wire)
	if err != nil {
		return inventory.CallResult{}, err
	}
	au := spec.EffectiveAuth(effProf)
	target := route.Resolved{
		Provider: cell.Provider, Profile: cell.Profile, Login: cell.Provider.Login(cell.Profile),
		Auth: string(cell.Auth), Model: cell.Model, Served: sm.Served, Wire: sm.Wire, Surface: route.SurfaceGateway,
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
