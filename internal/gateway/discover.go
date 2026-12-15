package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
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
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/verb"
)

const gatewayDiscoverLine = "claude-code gateway models --discover [--provider P] [--profile P] [--group serving|gateway|all] [--full] [--all] [--stream] [--format text|json]"

// Discovery modes: subset verifies catalog models; full verifies all workspace endpoints. Both skip fresh cells.
const (
	discoverSubset = "subset"
	discoverFull   = "full"
)

// freshWindow is how long a stored ok or untested row counts as current without --all.
const freshWindow = 7 * 24 * time.Hour

// failFreshWindow spares repeat checks from re-probing deterministic 4xx unserved/ungranted cells on every run.
const failFreshWindow = 24 * time.Hour

// cellFresh spares a cell a call: ok/untested < 7d, deterministic 4xx < 24h, transient errors never.
func cellFresh(row reach.Check, now time.Time) bool {
	age := now.Sub(row.CheckedAt)
	if row.Status != reach.CheckFail {
		return age < freshWindow
	}
	deterministic4xx := row.HTTPStatus >= http.StatusBadRequest && row.HTTPStatus < http.StatusInternalServerError &&
		row.HTTPStatus != http.StatusRequestTimeout && row.HTTPStatus != http.StatusTooManyRequests
	return deterministic4xx && age < failFreshWindow
}

// callCounts is how many cells of one profile a run called and how many it left as fresh.
type callCounts struct{ called, skipped int }

// discoverMaxTokens keeps each probe cheap; 16 is the smallest limit every wire accepts.
const discoverMaxTokens = 16

// discoverCaller makes one minimal call per cell through the proxy's own upstream caller.
type discoverCaller struct {
	reg       *registry.Registry
	lazy      *lazyVault
	up        *upstream.Caller
	lists     map[route.LoginID][]reach.ServedModel
	wires     map[route.ModelID]route.Wire // each model's wire, from the first listing that names it
	gw        *gatewayGroup                // set when the run covers the gateway group
	vaultPath string
}

func discoverMode(full bool) string {
	if full {
		return discoverFull
	}
	return discoverSubset
}

func runGatewayDiscover(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("gateway discover", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", string(route.ProviderDatabricks), "provider to discover")
	profile := fs.String("profile", "", "only this profile")
	group := fs.String("group", discoverAll, "endpoint group to discover (serving|gateway|all)")
	format := fs.String("format", "text", "output format (text|json)")
	full := fs.Bool("full", false, "verify all workspace endpoints, not only catalog models")
	every := fs.Bool("all", false, "re-probe every cell even when reach.db is fresh")
	stream := fs.Bool("stream", false, "stream per-cell progress to stderr (or set CLAUDE_CODE_STREAM=1)")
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
	opt := discoverOpts{mode: discoverMode(*full), all: *every}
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
		return []discoverTarget{{provider, profile, discoverGateway}}
	}
	if provider == route.ProviderDatabricks && group == discoverAll {
		return []discoverTarget{
			{provider, profile, discoverServing},
			{provider, profile, discoverGateway},
		}
	}
	return []discoverTarget{{provider, profile, group}}
}

// discoverTargetRows runs each target in turn and joins their rows and summed per-login counts.
func discoverTargetRows(
	ctx context.Context, errW io.Writer, provider route.ProviderID, profile route.ProfileID, group string, opt discoverOpts,
) ([]reach.Check, map[string]*callCounts, error) {
	targets := discoverTargets(provider, profile, group)
	var rows []reach.Check
	counts := map[string]*callCounts{}
	var errs []error
	succeeded := 0
	for _, t := range targets {
		got, n, err := discoverRows(ctx, t.provider, t.profile, t.group, opt)
		if err != nil {
			if len(targets) == 1 {
				return nil, nil, err
			}
			errs = append(errs, fmt.Errorf("%s: %w", t.group, err))
			continue
		}
		succeeded++
		rows = append(rows, got...)
		mergeCallCounts(counts, n)
	}
	if succeeded == 0 {
		return nil, nil, errors.Join(errs...)
	}
	if errW != nil {
		for _, err := range errs {
			fmt.Fprintf(errW, "note: discover skipped %v\n", err)
		}
	}
	return rows, counts, nil
}

func mergeCallCounts(dst, src map[string]*callCounts) {
	for k, v := range src {
		if v == nil {
			continue
		}
		cur := dst[k]
		if cur == nil {
			cur = &callCounts{}
			dst[k] = cur
		}
		cur.called += v.called
		cur.skipped += v.skipped
	}
}

// discoverOpts controls mode, freshness bypass, optional vault/principal scoping, and live progress output.
type discoverOpts struct {
	mode              string
	all               bool
	vaultPath         string
	allowedPrincipals map[route.ProfileID]map[reach.AuthKind]bool
	progress          io.Writer
	acq               *auth.Acquirer // shared with a preceding check so its in-memory tokens are reused; nil mints anew
}

// discoverRun is the input and caller one run works on.
type discoverRun struct {
	in     reach.MatrixInput
	listed []route.ModelID // every model the covered listings name, before the catalog narrows it
	group  string
	caller *discoverCaller
}

func loadDiscoverRegistryAndCatalog(ctx context.Context, opt discoverOpts) (*registry.Registry, *models.Catalog, error) {
	vs, err := OpenVaultReadOnly(ctx, opt.vaultPath)
	if errors.Is(err, vault.ErrNotInitialized) {
		vs, err = nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	reg, err := LoadProviderRegistry(vs)
	var cat *models.Catalog
	if err == nil && opt.mode == discoverSubset {
		cat, err = LoadModelCatalog(vs)
	}
	if vs != nil {
		_ = vs.Close() // the registry is a copy; a close error cannot change the rows
	}
	return reg, cat, err
}

// prepareDiscover reads the registry and listings and narrows the models to the mode's set.
func prepareDiscover(
	ctx context.Context, provider route.ProviderID, profile route.ProfileID, group string, opt discoverOpts,
) (*discoverRun, error) {
	reg, cat, err := loadDiscoverRegistryAndCatalog(ctx, opt)
	if err != nil {
		return nil, err
	}
	in, lists, err := buildDiscoverInput(ctx, reg, provider, profile, opt)
	if err != nil {
		return nil, err
	}
	effGroup := group
	if provider == route.ProviderAIGateway {
		effGroup = discoverGateway
	}
	listed := slices.Clone(in.Models)
	if opt.mode == discoverSubset && effGroup != discoverGateway {
		if in.Models = catalogSubset(in.Models, cat); len(in.Models) == 0 {
			return nil, errors.New("no catalog model is named by any profile listing")
		}
	}
	acq := opt.acq
	if acq == nil {
		acq = auth.NewAcquirer(nil, nil)
	}
	lazy := &lazyVault{acq: acq, vaultPath: opt.vaultPath}
	gw, err := discoverGatewayGroup(ctx, reg, lazy, provider, &in, effGroup)
	if err != nil {
		return nil, err
	}
	if effGroup == discoverGateway {
		listed = slices.Clone(in.Models)
	}
	if opt.mode == discoverSubset && effGroup == discoverGateway && cat != nil {
		if in.Models = gatewayCatalogSubset(in.Models, cat); len(in.Models) == 0 {
			return nil, errors.New("no catalog model is named by the gateway listing")
		}
	}
	up, err := upstream.NewCaller(upstream.Options{
		Creds: lazy, Forget: lazy.Forget, ForgetAuth: lazy.ForgetAuth, Profiles: reg,
	})
	if err != nil {
		return nil, err
	}
	caller := &discoverCaller{
		reg: reg, lazy: lazy, up: up, lists: lists,
		wires: listedWires(reg, in, lists), gw: gw, vaultPath: opt.vaultPath,
	}
	return &discoverRun{in: in, listed: listed, group: effGroup, caller: caller}, nil
}

// discoverRows runs discovery and returns the stored rows of the profiles and group it covered with per-login counts.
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
	run = append(run, delistedChecks(stored, r, time.Now().UTC())...)
	if len(run) == 0 {
		return filterDiscoverRows(slices.Clone(stored), r.in, r.group), counts, nil
	}
	all, err := storeDiscovered(ctx, dbPath, provDir, r, run)
	if err != nil {
		return nil, nil, err
	}
	return filterDiscoverRows(all, r.in, r.group), counts, nil
}

// storeDiscovered writes run to reach.db, clears what it disproves and returns every stored row.
func storeDiscovered(ctx context.Context, dbPath, provDir string, r *discoverRun, run []reach.Check) ([]reach.Check, error) {
	db, err := reachdb.Open(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	if err := db.PutAll(ctx, run); err != nil {
		return nil, err
	}
	PurgeLegacyDatabricksState(ctx, r.caller.reg)
	resetReachCache()
	clearVerifiedCooldowns(provDir, run)
	return db.List(ctx)
}

// delistedChecks turns stored ok rows whose model no covered listing names any more into unserved rows.
func delistedChecks(stored []reach.Check, r *discoverRun, now time.Time) []reach.Check {
	if len(r.listed) == 0 {
		return nil
	}
	named := make(map[route.ModelID]bool, len(r.listed))
	for _, id := range r.listed {
		named[route.ModelID(strings.TrimPrefix(string(id), gatewayServedPrefix))] = true
	}
	var out []reach.Check
	for _, c := range stored {
		if c.Status != reach.CheckOK || named[c.Cell.Model] || !coversProfile(r.in, c.Cell) || !coversGroup(r.group, c.Cell) {
			continue
		}
		c.Status, c.HTTPStatus, c.ErrorKind, c.CheckedAt = reach.CheckFail, 0, string(inventory.ErrUnserved), now
		out = append(out, c)
	}
	return out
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

// skipFresh skips cells with a non-failed row younger than freshWindow unless --all forces re-probing.
func skipFresh(opt discoverOpts, stored []reach.Check, counts map[string]*callCounts, now time.Time) func(reach.Cell) bool {
	if opt.all {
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

func filterDiscoverRows(rows []reach.Check, in reach.MatrixInput, group string) []reach.Check {
	return slices.DeleteFunc(rows, func(c reach.Check) bool {
		return !coversProfile(in, c.Cell) || !coversGroup(group, c.Cell)
	})
}

func coversGroup(group string, c reach.Cell) bool {
	switch group {
	case discoverAll:
		return true
	case discoverGateway:
		return c.Group == reach.GroupGateway || c.Provider == route.ProviderAIGateway
	default:
		return c.Group == "" || c.Group == reach.GroupServing
	}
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
	ctx context.Context, reg *registry.Registry, provider route.ProviderID, only route.ProfileID, opt discoverOpts,
) (reach.MatrixInput, map[route.LoginID][]reach.ServedModel, error) {
	in := reach.MatrixInput{Schema: reach.MatrixSchema}
	lists := map[route.LoginID][]reach.ServedModel{}
	if !provider.IsDatabricksWorkspace() {
		return in, nil, fmt.Errorf("discovery supports provider databricks or ai-gateway, not %q", provider)
	}
	if provider == route.ProviderAIGateway && len(reg.AIGatewayProfiles()) > 0 {
		return buildAIGatewayDiscoverInput(reg, only, opt.allowedPrincipals)
	}
	if provider == route.ProviderAIGateway {
		if src, ok := registry.AIGatewaySourceProfile(only); ok {
			only = src
		}
		provider = route.ProviderDatabricks
	}
	snap, _ := loadOverlaySnapshot(ctx, opt.vaultPath)
	cache := dbxServedCache()
	for _, prof := range reg.DatabricksProfiles() {
		if prof.ManualOnly() || prof.Surface == route.SurfaceGateway || (only != "" && prof.ID != only) {
			continue
		}
		if opt.allowedPrincipals != nil && len(opt.allowedPrincipals[prof.ID]) == 0 {
			continue
		}
		appendDatabricksDiscoverProfile(&in, lists, reg, cache, snap, provider, prof, opt.allowedPrincipals[prof.ID])
	}
	if len(in.Profiles) == 0 {
		return in, nil, errors.New("no enabled Databricks workspace profile configured")
	}
	return in, lists, nil
}

func appendDatabricksDiscoverProfile(
	in *reach.MatrixInput, lists map[route.LoginID][]reach.ServedModel, reg *registry.Registry,
	cache *inventory.ServedCache, snap *overlaySnapshot, provider route.ProviderID, prof registry.ProfileSpec,
	allowedLanes map[reach.AuthKind]bool,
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
		if len(allowedLanes) > 0 && !allowedLanes[kind] && !allowedLanes[""] {
			continue
		}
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
	reg *registry.Registry, only route.ProfileID, allowed map[route.ProfileID]map[reach.AuthKind]bool,
) (reach.MatrixInput, map[route.LoginID][]reach.ServedModel, error) {
	in := reach.MatrixInput{Schema: reach.MatrixSchema}
	lists := map[route.LoginID][]reach.ServedModel{}
	for _, prof := range reg.AIGatewayProfiles() {
		if only != "" && prof.ID != only {
			continue
		}
		if allowed != nil && len(allowed[prof.ID]) == 0 {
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
		Auth: string(cell.Auth), Model: string(cell.Model), VaultPath: d.vaultPath,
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
