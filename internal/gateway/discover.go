package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/proxy/upstream"
	"github.com/edotau/claude-code/internal/store/reachdb"
	"github.com/edotau/claude-code/internal/verb"
)

const gatewayDiscoverLine = "claude-code gateway models --discover [--provider P] [--profile P] [--group serving|gateway|all] [--mode subset|full] [--all] [--stream] [--format text|json]"

// Discovery modes: subset calls the catalog's models on every profile; full calls only the cells that need it.
const (
	discoverSubset = "subset"
	discoverFull   = "full"
)

// freshWindow is how long a stored ok or untested row counts as current in a full run.
const freshWindow = 7 * 24 * time.Hour

// cellFresh reports whether a stored row spares its cell a call: it is not a failure and is younger than freshWindow.
func cellFresh(row reach.Check, now time.Time) bool {
	return row.Status != reach.CheckFail && now.Sub(row.CheckedAt) < freshWindow
}

// callCounts is how many cells of one profile a run called and how many it left as fresh.
type callCounts struct{ called, skipped int }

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
	mode := fs.String("mode", discoverFull, "subset: catalog models, every cell; full: skip cells with a fresh row")
	every := fs.Bool("all", false, "with --mode full: call every cell, fresh or not")
	stream := fs.Bool("stream", false, "stream per-cell progress to stderr (or set CLAUDE_CODE_STREAM=1)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(gatewayDiscoverLine))
	if code != -1 {
		return code
	}
	if err := checkDiscoverGroup(*group); err != nil {
		fmt.Fprintf(streams.Err, "claude-code gateway discover: %v\n", err)
		return verb.ExitUsage
	}
	if *mode != discoverSubset && *mode != discoverFull {
		fmt.Fprintf(streams.Err, "claude-code gateway discover: --mode must be subset or full, not %q\n", *mode)
		return verb.ExitUsage
	}
	if *every && *mode != discoverFull {
		fmt.Fprintln(streams.Err, "claude-code gateway discover: --all applies to --mode full only")
		return verb.ExitUsage
	}
	if code := verb.CheckTextJSON(streams, "gateway discover", pos, *format); code != -1 {
		return code
	}
	opt := discoverOpts{mode: *mode, all: *every}
	if verb.StreamEnabled(*stream) {
		opt.progress = streams.Err
	}
	rows, counts, err := discoverTargetRows(ctx, streams.Err, route.ProviderID(*provider), route.ProfileID(*profile), *group, opt)
	if err != nil {
		return verb.FailRuntime(streams, "gateway discover", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, rows)
	}
	writeDiscoverSummary(streams.Out, rows, counts)
	return verb.ExitOK
}

// discoverTarget is one provider run of a discover invocation.
type discoverTarget struct {
	provider route.ProviderID
	profile  route.ProfileID
	group    string
}

// discoverTargets expands group=all into serving + gateway runs on the workspace provider.
func discoverTargets(provider route.ProviderID, profile route.ProfileID, group string) []discoverTarget {
	if provider == route.ProviderAIGateway {
		if src, ok := registry.AIGatewaySourceProfile(profile); ok {
			profile = src
		}
		return []discoverTarget{{route.ProviderDatabricks, profile, discoverGateway}}
	}
	if provider == route.ProviderDatabricks && group == discoverAll {
		return []discoverTarget{
			{provider, profile, discoverServing},
			{provider, profile, discoverGateway},
		}
	}
	return []discoverTarget{{provider, profile, group}}
}

// discoverTargetRows runs each target in turn and joins their rows and per-login counts.
func discoverTargetRows(
	ctx context.Context, _ io.Writer, provider route.ProviderID, profile route.ProfileID, group string, opt discoverOpts,
) ([]reach.Check, map[string]*callCounts, error) {
	targets := discoverTargets(provider, profile, group)
	var rows []reach.Check
	counts := map[string]*callCounts{}
	for _, t := range targets {
		got, n, err := discoverRows(ctx, t.provider, t.profile, t.group, opt)
		if err != nil {
			return nil, nil, err
		}
		rows = append(rows, got...)
		maps.Copy(counts, n)
	}
	return rows, counts, nil
}

// discoverOpts is the run's mode, whether full mode ignores freshness, and an optional live progress writer.
type discoverOpts struct {
	mode     string
	all      bool
	progress io.Writer
}

// discoverRun is the input and caller one run works on.
type discoverRun struct {
	in     reach.MatrixInput
	group  string
	caller *discoverCaller
}

// prepareDiscover reads the registry and listings and narrows the models to the mode's set.
func prepareDiscover(
	ctx context.Context, provider route.ProviderID, profile route.ProfileID, group string, opt discoverOpts,
) (*discoverRun, error) {
	vs, err := OpenVaultStore(ctx, "")
	if err != nil {
		return nil, err
	}
	reg, err := LoadProviderRegistry(vs)
	var cat *models.Catalog
	if err == nil && opt.mode == discoverSubset {
		cat, err = LoadModelCatalog(vs)
	}
	_ = vs.Close() // the registry is a copy; a close error cannot change the rows
	if err != nil {
		return nil, err
	}
	in, lists, err := buildDiscoverInput(ctx, reg, provider, profile)
	if err != nil {
		return nil, err
	}
	effGroup := group
	if provider == route.ProviderAIGateway {
		effGroup = discoverGateway
	}
	if opt.mode == discoverSubset && effGroup != discoverGateway {
		if in.Models = catalogSubset(in.Models, cat); len(in.Models) == 0 {
			return nil, errors.New("no catalog model is named by any profile listing")
		}
	}
	lazy := &lazyVault{acq: auth.NewAcquirer(nil, nil)}
	gw, err := discoverGatewayGroup(ctx, reg, lazy, provider, &in, effGroup)
	if err != nil {
		return nil, err
	}
	if opt.mode == discoverSubset && effGroup == discoverGateway && cat != nil {
		in.Models = gatewayCatalogSubset(in.Models, cat)
	}
	up, err := upstream.NewCaller(upstream.Options{
		Creds: lazy, Forget: lazy.Forget, ForgetAuth: lazy.ForgetAuth, Profiles: reg,
	})
	if err != nil {
		return nil, err
	}
	caller := &discoverCaller{reg: reg, lazy: lazy, up: up, lists: lists, wires: listedWires(reg, in, lists), gw: gw}
	return &discoverRun{in: in, group: effGroup, caller: caller}, nil
}

// discoverRows runs discovery and returns the stored rows of the profiles it covered with per-login call counts.
func discoverRows(
	ctx context.Context, provider route.ProviderID, profile route.ProfileID, group string, opt discoverOpts,
) ([]reach.Check, map[string]*callCounts, error) {
	provDir := filepath.Join(paths.StateDir(), "providers")
	if err := os.MkdirAll(provDir, 0o700); err != nil {
		return nil, nil, err
	}
	unlock, err := lockStateFile(ctx, filepath.Join(provDir, "discover.lock"), 5*time.Minute)
	if err != nil {
		return nil, nil, fmt.Errorf("another discovery run is in progress: %w", err)
	}
	defer unlock()
	r, err := prepareDiscover(ctx, provider, profile, group, opt)
	if err != nil {
		return nil, nil, err
	}
	dbPath := filepath.Join(provDir, "reach.db")
	stored, err := readStoredChecks(ctx, dbPath)
	if err != nil {
		return nil, nil, err
	}
	counts := map[string]*callCounts{}
	var run []reach.Check // Discover calls put one row at a time; the run is stored only when all of it succeeded
	iopt, put := discoverCallbacks(opt, r.in, r.group, stored, counts, &run)
	if err := inventory.Discover(ctx, r.in, r.caller, iopt, put); err != nil {
		return nil, nil, err
	}
	if opt.progress != nil {
		fmt.Fprintf(opt.progress, "[done] discover checked=%d\n", len(run))
	}
	db, err := reachdb.Open(ctx, dbPath)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = db.Close() }()
	if err := db.PutAll(ctx, run); err != nil {
		return nil, nil, err
	}
	clearVerifiedCooldowns(provDir, run)
	all, err := db.List(ctx)
	if err != nil {
		return nil, nil, err
	}
	return slices.DeleteFunc(all, func(c reach.Check) bool { return !coversProfile(r.in, c.Cell) }), counts, nil
}

func discoverCallbacks(
	opt discoverOpts, in reach.MatrixInput, group string, stored []reach.Check,
	counts map[string]*callCounts, run *[]reach.Check,
) (inventory.Options, func(reach.Check) error) {
	total, done := 0, 0
	iopt := inventory.Options{
		AllVersions: opt.mode == discoverSubset,
		Skip:        skipFresh(opt, stored, counts, time.Now()),
		OnStart: func(n int) {
			total = n
			if opt.progress != nil {
				fmt.Fprintf(opt.progress, "[started] discover cells=%d profiles=%d group=%s mode=%s\n",
					n, len(in.Profiles), group, opt.mode)
			}
		},
	}
	put := func(c reach.Check) error {
		*run = append(*run, c)
		countsFor(counts, c.Cell).called++
		done++
		writeDiscoverProgress(opt.progress, done, total, c)
		return nil
	}
	return iopt, put
}

func writeDiscoverProgress(w io.Writer, done, total int, c reach.Check) {
	if w == nil {
		return
	}
	login := c.Cell.Provider.Login(c.Cell.Profile)
	switch c.Status {
	case reach.CheckOK:
		fmt.Fprintf(w, "[%d/%d] %s/%s %s -> %s (%s) ok (%d)\n",
			done, total, login, c.Cell.Group, c.Cell.Model, c.Served, c.Wire, c.HTTPStatus)
	case reach.CheckFail:
		fmt.Fprintf(w, "[%d/%d] %s/%s %s fail (%s, http=%d)\n",
			done, total, login, c.Cell.Group, c.Cell.Model, c.ErrorKind, c.HTTPStatus)
	default:
		fmt.Fprintf(w, "[%d/%d] %s/%s %s untested (%s)\n",
			done, total, login, c.Cell.Group, c.Cell.Model, c.ErrorKind)
	}
}

// readStoredChecks loads existing rows read-only before probing so reach.db and its WAL stay untouched during probes.
func readStoredChecks(ctx context.Context, path string) ([]reach.Check, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	db, err := reachdb.OpenReadOnly(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	return db.List(ctx)
}

// clearVerifiedCooldowns clears stale model holds in login-state.json and quota.json for every newly verified cell.
func clearVerifiedCooldowns(provDir string, run []reach.Check) {
	stateStore := inventory.NewStateStore(filepath.Join(provDir, "login-state.json"))
	qt, _ := quota.NewTracker(filepath.Join(provDir, "quota.json"))
	now := time.Now().UTC()
	for _, c := range run {
		if c.Status == reach.CheckOK {
			login := c.Cell.Provider.Login(c.Cell.Profile)
			surf := route.SurfaceServing
			if c.Cell.Group == reach.GroupGateway || c.Cell.Provider == route.ProviderAIGateway {
				surf = route.SurfaceGateway
			}
			_ = stateStore.ClearModelCooldown(login, c.Cell.Model)
			_ = qt.RecordSuccess(login, c.Cell.Model, now)
			_ = qt.RecordSurfaceSuccess(login, c.Cell.Auth, surf, c.Cell.Model, now)
		}
	}
}

// catalogSubset keeps the listed model ids that the catalog names, in the listed order.
func catalogSubset(listed []route.ModelID, cat *models.Catalog) []route.ModelID {
	ids := cat.IDs()
	return slices.DeleteFunc(slices.Clone(listed), func(id route.ModelID) bool { return !slices.Contains(ids, id) })
}

func countsFor(counts map[string]*callCounts, c reach.Cell) *callCounts {
	key := string(c.Provider.Login(c.Profile))
	if counts[key] == nil {
		counts[key] = &callCounts{}
	}
	return counts[key]
}

// skipFresh is the Skip rule of a full run; subset and --all skip nothing. It runs before any call starts.
func skipFresh(opt discoverOpts, stored []reach.Check, counts map[string]*callCounts, now time.Time) func(reach.Cell) bool {
	if opt.mode != discoverFull || opt.all {
		return nil
	}
	rows := make(map[reach.CellID]reach.Check, len(stored)*2)
	for _, r := range stored {
		rows[r.Cell.ID()] = r
		rows[r.Cell.PrincipalID()] = r
	}
	return func(c reach.Cell) bool {
		row, ok := rows[c.PrincipalID()]
		if !ok && c.Auth == "" {
			row, ok = rows[c.ID()]
		}
		if !ok || !cellFresh(row, now) {
			return false
		}
		countsFor(counts, c).skipped++
		return true
	}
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
		return p.Provider == c.Provider && p.Profile == c.Profile && (c.Auth == "" || p.Auth == "" || p.Auth == c.Auth)
	})
}

// gatewayCatalogSubset keeps system.ai.<id> models whose plain id is in the catalog.
func gatewayCatalogSubset(listed []route.ModelID, cat *models.Catalog) []route.ModelID {
	ids := cat.IDs()
	return slices.DeleteFunc(slices.Clone(listed), func(id route.ModelID) bool {
		plain := route.ModelID(strings.TrimPrefix(string(id), gatewayServedPrefix))
		return !slices.Contains(ids, plain)
	})
}

// buildDiscoverInput lists every enabled Databricks or AI Gateway profile ready for matrix discovery.
func buildDiscoverInput(
	ctx context.Context, reg *registry.Registry, provider route.ProviderID, only route.ProfileID,
) (reach.MatrixInput, map[route.LoginID][]reach.ServedModel, error) {
	in := reach.MatrixInput{Schema: reach.MatrixSchema}
	lists := map[route.LoginID][]reach.ServedModel{}
	if !provider.IsDatabricksWorkspace() {
		return in, nil, fmt.Errorf("discovery supports provider databricks or ai-gateway, not %q", provider)
	}
	if provider == route.ProviderAIGateway && len(reg.AIGatewayProfiles()) > 0 {
		return buildAIGatewayDiscoverInput(reg, only)
	}
	if provider == route.ProviderAIGateway {
		if src, ok := registry.AIGatewaySourceProfile(only); ok {
			only = src
		}
		provider = route.ProviderDatabricks
	}
	snap, _ := loadOverlaySnapshot(ctx, "")
	cache := dbxServedCache()
	for _, prof := range reg.DatabricksProfiles() {
		if prof.ManualOnly() || prof.Surface == route.SurfaceGateway || (only != "" && prof.ID != only) {
			continue
		}
		appendDatabricksDiscoverProfile(&in, lists, reg, cache, snap, provider, prof)
	}
	if len(in.Profiles) == 0 {
		return in, nil, errors.New("no enabled Databricks workspace profile configured")
	}
	return in, lists, nil
}

func appendDatabricksDiscoverProfile(
	in *reach.MatrixInput, lists map[route.LoginID][]reach.ServedModel, reg *registry.Registry,
	cache *inventory.ServedCache, snap *overlaySnapshot, provider route.ProviderID, prof registry.ProfileSpec,
) {
	login := provider.Login(prof.ID)
	entry, _ := cache.Entry(string(login))
	host := cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host, entry.Host)
	if host == "" {
		return
	}
	var hasVault bool
	var secretNames map[string]bool
	if snap != nil {
		hasVault, secretNames = snap.hasVault, snap.secretNames
	}
	spec, _, _ := reg.Profile(provider, prof.ID)
	if len(entry.Models) > 0 {
		lists[login] = entry.Models
	}
	for _, p := range activeDatabricksPrincipals(spec, prof, hasVault, secretNames, "") {
		kind := reach.AuthKind(cmp.Or(string(p.Auth), spec.EffectiveAuth(p).Kind))
		in.Profiles = append(in.Profiles, reach.ProfileRef{
			Provider: provider, Profile: prof.ID, Host: host, Auth: kind,
		})
	}
	for _, m := range entry.Models {
		id := registry.CatalogModelFor(spec, prof, m.ID)
		if !slices.Contains(in.Models, id) {
			in.Models = append(in.Models, id)
		}
	}
}

func buildAIGatewayDiscoverInput(
	reg *registry.Registry, only route.ProfileID,
) (reach.MatrixInput, map[route.LoginID][]reach.ServedModel, error) {
	in := reach.MatrixInput{Schema: reach.MatrixSchema}
	lists := map[route.LoginID][]reach.ServedModel{}
	for _, prof := range reg.AIGatewayProfiles() {
		if only != "" && prof.ID != only {
			continue
		}
		host := cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host)
		if host == "" {
			continue
		}
		spec, _, _ := reg.Profile(route.ProviderAIGateway, prof.ID)
		in.Profiles = append(in.Profiles, reach.ProfileRef{
			Provider: route.ProviderAIGateway, Profile: prof.ID, Host: host,
			Auth: reach.AuthKind(spec.EffectiveAuth(prof).Kind),
		})
	}
	if len(in.Profiles) == 0 {
		return in, nil, errors.New("no enabled ai-gateway profile configured")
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
	rf := ResolveFlags{
		Provider: string(cell.Provider), Profile: string(cell.Profile),
		Auth: string(cell.Auth), Model: string(cell.Model),
	}
	plan, _ := planCall(ctx, agentForWire(listWire), rf)
	for _, h := range plan.Hops {
		if h.Route.Provider == cell.Provider && h.Route.Profile == cell.Profile &&
			(cell.Auth == "" || h.Route.PrincipalAuth() == string(cell.Auth)) {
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
		Auth: string(cell.Auth), Model: cell.Model, Served: served, Wire: wire,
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
func writeDiscoverSummary(w io.Writer, rows []reach.Check, counts map[string]*callCounts) {
	type tally struct{ ok, fail, untested int }
	byLogin := map[string]*tally{}
	var order []string
	for _, r := range rows {
		key := string(r.Cell.Provider.Login(r.Cell.Profile))
		c := byLogin[key]
		if c == nil {
			c = &tally{}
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
		n := counts[key]
		if n == nil {
			n = &callCounts{}
		}
		fmt.Fprintf(&b, "%s  ok=%d fail=%d untested=%d called=%d skipped=%d\n", key, c.ok, c.fail, c.untested, n.called, n.skipped)
	}
	verb.WriteLine(w, b.String())
}
