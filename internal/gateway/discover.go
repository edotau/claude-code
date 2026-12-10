package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/proxy/upstream"
	"github.com/edotau/claude-code/internal/store/reachdb"
	"github.com/edotau/claude-code/internal/verb"
)

const gatewayDiscoverLine = "claude-code gateway models --discover [--provider P] [--profile P] [--group serving|gateway|all] [--format text|json]"

// discoverMaxTokens keeps each probe cheap; 16 is the smallest limit every wire accepts.
const discoverMaxTokens = 16

// discoverCaller makes one minimal call per cell through the proxy's own upstream caller.
type discoverCaller struct {
	reg   *registry.Registry
	lazy  *lazyVault
	up    *upstream.Caller
	lists map[route.LoginID][]reach.ServedModel
	wires map[route.ModelID]route.Wire // each model's wire, from the first listing that names it
	gw    *gatewayGroup                // set when the run covers the gateway group
}

func runGatewayDiscover(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("gateway discover", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", string(route.ProviderDatabricks), "provider to discover")
	profile := fs.String("profile", "", "only this profile")
	group := fs.String("group", discoverServing, "endpoint group to discover (serving|gateway|all)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(gatewayDiscoverLine))
	if code != -1 {
		return code
	}
	if err := checkDiscoverGroup(*group); err != nil {
		fmt.Fprintf(streams.Err, "claude-code gateway discover: %v\n", err)
		return verb.ExitUsage
	}
	if code := verb.CheckTextJSON(streams, "gateway discover", pos, *format); code != -1 {
		return code
	}
	rows, err := discoverRows(ctx, route.ProviderID(*provider), route.ProfileID(*profile), *group)
	if err != nil {
		return verb.FailRuntime(streams, "gateway discover", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, rows)
	}
	writeDiscoverSummary(streams.Out, rows)
	return verb.ExitOK
}

// discoverRows runs discovery and returns the stored rows of the profiles it covered.
func discoverRows(
	ctx context.Context, provider route.ProviderID, profile route.ProfileID, group string,
) ([]reach.Check, error) {
	vs, err := OpenVaultStore(ctx, "")
	if err != nil {
		return nil, err
	}
	reg, err := LoadProviderRegistry(vs)
	_ = vs.Close() // the registry is a copy; a close error cannot change the rows
	if err != nil {
		return nil, err
	}
	in, lists, err := buildDiscoverInput(reg, provider, profile)
	if err != nil {
		return nil, err
	}
	gw, err := discoverGatewayGroup(reg, &in, group)
	if err != nil {
		return nil, err
	}
	lazy := &lazyVault{acq: auth.NewAcquirer(nil, nil)}
	up, err := upstream.NewCaller(upstream.Options{Creds: lazy, Forget: lazy.Forget, Profiles: reg})
	if err != nil {
		return nil, err
	}
	db, err := reachdb.Open(ctx, filepath.Join(paths.StateDir(), "providers", "reach.db"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	caller := &discoverCaller{reg: reg, lazy: lazy, up: up, lists: lists, wires: listedWires(reg, in, lists), gw: gw}
	var run []reach.Check // Discover calls put one row at a time; the run is stored only when all of it succeeded
	if err := inventory.Discover(ctx, in, caller, func(c reach.Check) error { run = append(run, c); return nil }); err != nil {
		return nil, err
	}
	if err := db.PutAll(ctx, run); err != nil {
		return nil, err
	}
	all, err := db.List(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(c reach.Check) bool { return !coversProfile(in, c.Cell) }), nil
}

// listedWires maps each model to the wire of the first listing that names it.
func listedWires(
	reg *registry.Registry, in reach.MatrixInput, lists map[route.LoginID][]reach.ServedModel,
) map[route.ModelID]route.Wire {
	wires := map[route.ModelID]route.Wire{}
	for _, p := range in.Profiles {
		spec, prof, _ := reg.Profile(p.Provider, p.Profile)
		for _, m := range lists[p.Provider.Login(p.Profile)] {
			if id := registry.CatalogModelFor(spec, prof, m.ID); wires[id] == "" {
				wires[id] = m.Wire
			}
		}
	}
	return wires
}

func coversProfile(in reach.MatrixInput, c reach.Cell) bool {
	return slices.ContainsFunc(in.Profiles, func(p reach.ProfileRef) bool {
		return p.Provider == c.Provider && p.Profile == c.Profile
	})
}

// buildDiscoverInput lists every enabled, non-manual, non-gateway Databricks profile with a cached listing.
func buildDiscoverInput(
	reg *registry.Registry, provider route.ProviderID, only route.ProfileID,
) (reach.MatrixInput, map[route.LoginID][]reach.ServedModel, error) {
	in := reach.MatrixInput{Schema: reach.MatrixSchema}
	lists := map[route.LoginID][]reach.ServedModel{}
	if provider != route.ProviderDatabricks {
		return in, nil, fmt.Errorf("discovery supports provider databricks, not %q", provider)
	}
	cache := dbxServedCache()
	for _, prof := range reg.DatabricksProfiles() {
		if prof.ManualOnly() || prof.Surface == route.SurfaceGateway || (only != "" && prof.ID != only) {
			continue
		}
		login := provider.Login(prof.ID)
		entry, ok := cache.Entry(string(login))
		if !ok || len(entry.Models) == 0 {
			continue
		}
		spec, _, _ := reg.Profile(provider, prof.ID)
		lists[login] = entry.Models
		in.Profiles = append(in.Profiles, reach.ProfileRef{
			Provider: provider, Profile: prof.ID, Host: cmp.Or(prof.WorkspaceHost, entry.Host),
			Auth: reach.AuthKind(spec.EffectiveAuth(prof).Kind),
		})
		for _, m := range entry.Models {
			id := registry.CatalogModelFor(spec, prof, m.ID)
			if !slices.Contains(in.Models, id) {
				in.Models = append(in.Models, id)
			}
		}
	}
	if len(in.Profiles) == 0 {
		return in, nil, errors.New("no enabled profile has a cached served listing")
	}
	return in, lists, nil
}

// Call implements inventory.Caller.
func (d *discoverCaller) Call(ctx context.Context, cell reach.Cell) (inventory.CallResult, error) {
	if cell.Group == reach.GroupGateway {
		if d.gw == nil {
			return inventory.CallResult{}, fmt.Errorf("%s is a gateway cell but the run has no gateway group", cell.ID())
		}
		return d.gw.call(ctx, d, cell)
	}
	spec, prof, ok := d.reg.Profile(cell.Provider, cell.Profile)
	if !ok {
		return inventory.CallResult{}, fmt.Errorf("no registry row for %s", cell.Provider.Login(cell.Profile))
	}
	login := cell.Provider.Login(cell.Profile)
	list := d.lists[login]
	served := registry.ServedInProfile(spec, prof, cell.Model, list)
	sm, listed := listedModel(spec, prof, list, cell.Model)
	// A model this profile does not list still has the wire another profile's listing gives it.
	target, err := d.target(ctx, cell, spec, prof, served, cmp.Or(sm.Wire, d.wires[cell.Model]))
	if err != nil {
		return inventory.CallResult{}, err
	}
	endpoint, err := registry.Endpoint(target, spec, prof)
	if err != nil {
		return inventory.CallResult{}, err
	}
	res := inventory.CallResult{Served: served, Wire: target.Wire, Endpoint: endpoint}
	switch {
	case !listed:
		res.Untested, res.ErrorKind = true, "not served"
	case target.Wire == route.WireInvocations || !sm.Chat():
		res.Untested, res.ErrorKind = true, "not a chat endpoint"
	default:
		res.HTTPStatus, res.ErrorKind = d.send(ctx, target, served)
	}
	return res, nil
}

// listedModel finds the listing row whose catalog id is model.
func listedModel(spec registry.ProviderSpec, prof registry.ProfileSpec, list []reach.ServedModel, model route.ModelID,
) (reach.ServedModel, bool) {
	for _, m := range list {
		if registry.CatalogModelFor(spec, prof, m.ID) == model {
			return m, true
		}
	}
	return reach.ServedModel{}, false
}

// target takes the pinned hop of the proxy's own planner; with no hop it builds the route by hand.
func (d *discoverCaller) target(
	ctx context.Context, cell reach.Cell, spec registry.ProviderSpec, prof registry.ProfileSpec,
	served route.ModelID, listWire route.Wire,
) (route.Resolved, error) {
	rf := ResolveFlags{Provider: string(cell.Provider), Profile: string(cell.Profile), Model: string(cell.Model)}
	d.lazy.mu.Lock() // LoadPickInput opens the vault itself; the lock keeps it off a concurrent Acquire's open
	plan, _ := planCall(ctx, agentForWire(listWire), rf)
	d.lazy.mu.Unlock()
	for _, h := range plan.Hops {
		if h.Route.Provider == cell.Provider && h.Route.Profile == cell.Profile {
			return h.Route, nil
		}
	}
	wire := listWire
	if w, ok := registry.ModelWireFor(spec, prof, cell.Model); wire == "" && ok {
		wire = w
	}
	if !wire.Valid() { // no listing or registry row names the wire: refuse rather than guess one
		return route.Resolved{}, fmt.Errorf("no wire known for %s", cell.ID())
	}
	r := route.Resolved{
		Provider: cell.Provider, Profile: cell.Profile, Login: cell.Provider.Login(cell.Profile),
		Model: cell.Model, Served: served, Wire: wire,
	}
	return StampResolved(d.reg, r), nil
}

// send posts one minimal request; the status is the upstream's, or 0 with kind "transport".
func (d *discoverCaller) send(ctx context.Context, target route.Resolved, served route.ModelID) (int, string) {
	target.Model = served
	resp, err := d.up.Do(ctx, upstream.Request{Target: target, Body: minimalBody(target.Wire, served)})
	if err != nil {
		var ce *upstream.CallError
		if errors.As(err, &ce) && ce.StatusCode != 0 {
			return ce.StatusCode, cmp.Or(ce.Reason, string(ce.Kind))
		}
		return 0, "transport"
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	return resp.StatusCode, ""
}

// minimalBody is a one-word, non-streaming request in the wire's own shape.
func minimalBody(wire route.Wire, model route.ModelID) []byte {
	msgs := []map[string]any{{"role": "user", "content": "hi"}}
	var doc map[string]any
	switch wire {
	case route.WireAnthropic:
		doc = map[string]any{"model": model, "max_tokens": discoverMaxTokens, "messages": msgs}
	case route.WireResponses:
		doc = map[string]any{"model": model, "input": "hi", "max_output_tokens": discoverMaxTokens}
	case route.WireGemini:
		doc = map[string]any{
			"contents":         []map[string]any{{"role": "user", "parts": []map[string]any{{"text": "hi"}}}},
			"generationConfig": map[string]any{"maxOutputTokens": discoverMaxTokens},
		}
	default:
		doc = map[string]any{"model": model, "max_tokens": discoverMaxTokens, "messages": msgs}
	}
	body, _ := json.Marshal(doc) // fixed-shape maps of strings and numbers always marshal
	return body
}

// writeDiscoverSummary prints one line per profile with its ok / fail / untested counts.
func writeDiscoverSummary(w io.Writer, rows []reach.Check) {
	type counts struct{ ok, fail, untested int }
	byLogin := map[string]*counts{}
	var order []string
	for _, r := range rows {
		key := string(r.Cell.Provider.Login(r.Cell.Profile))
		c := byLogin[key]
		if c == nil {
			c = &counts{}
			byLogin[key] = c
			order = append(order, key)
		}
		switch r.Status {
		case reach.CheckOK:
			c.ok++
		case reach.CheckFail:
			c.fail++
		default:
			c.untested++
		}
	}
	slices.Sort(order)
	var b strings.Builder
	for _, key := range order {
		c := byLogin[key]
		fmt.Fprintf(&b, "%s  ok=%d fail=%d untested=%d\n", key, c.ok, c.fail, c.untested)
	}
	verb.WriteLine(w, b.String())
}
