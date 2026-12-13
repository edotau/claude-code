package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/verb"
)

// modelRowsSchema is the layout of `gateway models --format json`.
const modelRowsSchema = 1

// modelRow is one served model of one login: the one row shape for a model list, keyed by provider, profile and host.
type modelRow struct {
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile"`
	Host     string           `json:"host,omitempty"`
	ModelID  route.ModelID    `json:"model_id"`
	Tier     route.Tier       `json:"tier,omitempty"`
	Served   route.ModelID    `json:"served"`
	Wire     route.Wire       `json:"wire"`
	Ready    bool             `json:"ready"`
	State    string           `json:"state,omitempty"`
	Fresh    bool             `json:"fresh"`
	Task     string           `json:"task,omitempty"` // the listing's task type; a value without "chat" is not a chat model
	Limits   *modelLimits     `json:"limits,omitempty"`
	note     string           // listing fetch state for the STATE text, e.g. a failed refresh cooling down
}

// modelLimits holds both observations of a model's token limits, each under its source; neither replaces the other.
type modelLimits struct {
	Listed  tokenLimits `json:"listed,omitzero"`  // what the provider's own listing reported for this login
	Catalog tokenLimits `json:"catalog,omitzero"` // the catalog fact; the proxy caps output tokens by this one
}

// tokenLimits is one observation; zero means that source said nothing.
type tokenLimits struct {
	ContextWindow int `json:"context_window,omitempty"`
	MaxOutput     int `json:"max_output,omitempty"`
}

// limitsOf pairs the listing's numbers with the catalog's; nil when neither source has one.
func limitsOf(listed reach.ServedModel, cat *models.Catalog, id route.ModelID) *modelLimits {
	meta, _ := cat.Lookup(id)
	l := modelLimits{
		Listed:  tokenLimits{ContextWindow: listed.ContextWindow, MaxOutput: listed.MaxOutput},
		Catalog: tokenLimits{ContextWindow: meta.ContextWindow, MaxOutput: meta.MaxOutput},
	}
	if l == (modelLimits{}) {
		return nil
	}
	return &l
}

type modelRows struct {
	Schema int        `json:"schema"`
	Rows   []modelRow `json:"rows"`
}

const gatewayModelsLine = "claude-code gateway models [--group serving|gateway|all|tier] [--discover [--full] [--all] [--mode subset|full] [--stream]] [--provider P] [--profile P] [--format text|json]"

func runGatewayModels(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("gateway models", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "", "only this provider")
	profile := fs.String("profile", "", "only this profile")
	format := fs.String("format", "text", "output format (text|json)")
	discover := fs.Bool("discover", false, "verify catalog models across serving and gateway (skips fresh reach.db rows)")
	group := fs.String("group", discoverAll, "endpoint group (serving|gateway|all); tier lists ready chat models across profiles")
	mode := fs.String("mode", discoverSubset, "with --discover: subset (catalog models) or full (all workspace endpoints)")
	full := fs.Bool("full", false, "with --discover: shorthand for --mode full (verify all workspace endpoints)")
	every := fs.Bool("all", false, "with --discover: re-probe every cell even when reach.db is fresh")
	stream := fs.Bool("stream", false, "with --discover: stream per-cell progress to stderr (or set CLAUDE_CODE_STREAM=1)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(gatewayModelsLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "gateway models", pos, *format); code != -1 {
		return code
	}
	if err := validateModelGroup(*group, *discover); err != nil {
		fmt.Fprintf(streams.Err, "claude-code gateway models: %v\n", err)
		return verb.ExitUsage
	}
	if *discover {
		effMode, err := resolveDiscoverMode(fs, *mode, *full)
		if err != nil {
			fmt.Fprintf(streams.Err, "claude-code gateway models: %v\n", err)
			return verb.ExitUsage
		}
		return runGatewayDiscover(ctx, forwardDiscoverArgs(*format, *group, effMode, *provider, *profile, *every, *stream), streams)
	}
	return listGatewayModels(ctx, *provider, *profile, *group, *format, streams)
}

func listGatewayModels(ctx context.Context, provider, profile, group, format string, streams verb.IO) int {
	store, err := OpenVaultStore(ctx, "")
	if err != nil {
		return verb.FailRuntime(streams, "gateway models", err)
	}
	reg, err := LoadProviderRegistry(store)
	cat, _ := LoadModelCatalog(store) // without a catalog the rows carry the listing's limits alone
	_ = store.Close()                 // the registry is a copy; a close error cannot change the rows
	if err != nil {
		return verb.FailRuntime(streams, "gateway models", err)
	}
	doc := modelRows{Schema: modelRowsSchema, Rows: servedRows(reg, cat, route.ProviderID(provider), route.ProfileID(profile))}
	doc.Rows = groupModelRows(doc.Rows, cat, group)
	if format == "json" {
		return verb.WriteJSONExit(streams, doc)
	}
	if group == "tier" {
		formatModelTiers(streams.Out, doc.Rows)
	} else {
		formatModelRows(streams.Out, doc.Rows)
	}
	return verb.ExitOK
}

func forwardDiscoverArgs(format, group, mode, provider, profile string, every, stream bool) []string {
	forward := []string{"--format", format, "--group", group, "--mode", mode}
	if every {
		forward = append(forward, "--all")
	}
	if stream {
		forward = append(forward, "--stream")
	}
	if provider != "" {
		forward = append(forward, "--provider", provider)
	}
	if profile != "" {
		forward = append(forward, "--profile", profile)
	}
	return forward
}

// servedRows reads each login's cached listing; a login with no listing has no rows, since nothing proves its models.
func servedRows(reg *registry.Registry, cat *models.Catalog, provider route.ProviderID, profile route.ProfileID) []modelRow {
	cache, now := dbxServedCache(), time.Now().UTC()
	var gwRows *reachRows
	var gwLatest map[route.ProfileID]time.Time
	var gwEntry inventory.ServedEntry
	var hasGWEntry bool
	rows := []modelRow{}
	for _, spec := range reg.AllProviders() {
		if provider != "" && spec.ID != provider {
			continue
		}
		for _, prof := range reg.Accounts(spec.ID) {
			if profile != "" && prof.ID != profile {
				continue
			}
			entry, ok := cache.Entry(string(spec.ID.Login(prof.ID)))
			if !ok && spec.ID == route.ProviderAIGateway {
				if gwLatest == nil {
					gwRows, gwLatest = loadAIGatewayVerifiedRows()
					gwEntry, hasGWEntry = cache.Entry(gatewayCacheKey)
				}
				entry, ok = aiGatewayServedEntryFrom(gwEntry, hasGWEntry, prof, now, gwRows, gwLatest)
			}
			if !ok {
				rows = append(rows, manualProfileRows(spec, prof, cat)...)
				continue
			}
			rows = appendServedEntryRows(rows, spec, prof, entry, cat, now)
		}
	}
	if (provider == "" || provider.IsDatabricksWorkspace()) && len(reg.Accounts(route.ProviderAIGateway)) == 0 {
		rows = appendWorkspaceGatewayModelRows(rows, reg, cat, cache, now, provider, profile)
	}
	slices.SortFunc(rows, func(a, b modelRow) int {
		return strings.Compare(string(a.Provider)+"\x00"+string(a.Profile)+"\x00"+string(a.ModelID)+"\x00"+string(a.Served),
			string(b.Provider)+"\x00"+string(b.Profile)+"\x00"+string(b.ModelID)+"\x00"+string(b.Served))
	})
	return rows
}

func appendServedEntryRows(
	rows []modelRow, spec registry.ProviderSpec, prof registry.ProfileSpec,
	entry inventory.ServedEntry, cat *models.Catalog, now time.Time,
) []modelRow {
	for _, m := range entry.Models {
		catalog := registry.CatalogModelFor(spec, prof, m.ID)
		wire := m.Wire
		if spec.ID.IsDatabricksWorkspace() && wire != route.WireInvocations {
			wire = modelWireFor(spec, prof, catalog, m.Wire, cat)
		}
		rows = append(rows, modelRow{
			Provider: spec.ID, Profile: prof.ID, Host: entry.Host, ModelID: catalog,
			Served: registry.ServedInProfile(spec, prof, catalog, entry.Models), Wire: wire, Ready: m.Ready, State: m.State,
			Fresh: entry.Fresh(now), Task: m.Task, Limits: limitsOf(m, cat, catalog), note: listingNote(entry, now),
		})
	}
	return rows
}

func appendWorkspaceGatewayModelRows(
	rows []modelRow, reg *registry.Registry, cat *models.Catalog, cache *inventory.ServedCache,
	now time.Time, askedProv route.ProviderID, profile route.ProfileID,
) []modelRow {
	spec, ok := reg.Provider(route.ProviderDatabricks)
	if !ok {
		return rows
	}
	gwRows, gwLatest := loadAIGatewayVerifiedRows()
	if gwRows != nil {
		gwRows = &reachRows{checks: gwRows.checks, cells: verifiedForRegistry(reg, gwRows.cells)}
	}
	rowProv := route.ProviderDatabricks
	if askedProv == route.ProviderAIGateway {
		rowProv = route.ProviderAIGateway
	}
	for _, prof := range reg.DatabricksProfiles() {
		if prof.ManualOnly() || prof.Surface == route.SurfaceGateway || (profile != "" && prof.ID != profile) {
			continue
		}
		host := cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host)
		gwModels, hasGW := cachedGatewayModelsForHost(cache, host)
		gwEntry := inventory.ServedEntry{Host: host, Models: gwModels, FetchedAt: now, TTL: freshWindow}
		entry, ok := aiGatewayServedEntryFrom(gwEntry, hasGW, prof, now, gwRows, gwLatest)
		if !ok {
			continue
		}
		for _, m := range entry.Models {
			catalog := m.ID
			wire := modelWireFor(spec, prof, catalog, m.Wire, cat)
			served := cmp.Or(m.Served, route.ModelID(gatewayServedPrefix)+catalog)
			rows = append(rows, modelRow{
				Provider: rowProv, Profile: prof.ID, Host: entry.Host, ModelID: catalog,
				Served: served, Wire: wire, Ready: m.Ready, State: m.State,
				Fresh: entry.Fresh(now), Task: m.Task, Limits: limitsOf(m, cat, catalog), note: listingNote(entry, now),
			})
		}
	}
	return rows
}

func loadAIGatewayVerifiedRows() (*reachRows, map[route.ProfileID]time.Time) {
	latest := map[route.ProfileID]time.Time{}
	rows, err := verifiedRows(context.Background())
	if err != nil {
		return nil, latest
	}
	for _, c := range rows.checks {
		if c.Cell.Provider == route.ProviderDatabricks && c.Cell.Group == reach.GroupGateway &&
			c.CheckedAt.After(latest[c.Cell.Profile]) {
			latest[c.Cell.Profile] = c.CheckedAt
		}
	}
	return rows, latest
}

func aiGatewayServedEntryFrom(
	gwEntry inventory.ServedEntry, hasGWEntry bool, prof registry.ProfileSpec, now time.Time,
	rows *reachRows, latest map[route.ProfileID]time.Time,
) (inventory.ServedEntry, bool) {
	var verified map[reach.CellID]bool
	if rows != nil {
		verified = rows.cells
	}
	var gwModels []reach.ServedModel
	if hasGWEntry {
		gwModels = gwEntry.Models
	}
	gwList := aiGatewayProfileServedFrom(gwModels, rows, prof.ID, verified)
	if len(gwList) == 0 {
		return inventory.ServedEntry{}, false
	}
	fetchedAt, ttl := latest[prof.ID], freshWindow
	if hasGWEntry && gwEntry.FetchedAt.After(fetchedAt) {
		fetchedAt = gwEntry.FetchedAt
		if gwEntry.TTL > 0 {
			ttl = gwEntry.TTL
		}
	}
	if fetchedAt.IsZero() {
		fetchedAt = now
	}
	return inventory.ServedEntry{
		Host: cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host), Models: gwList, FetchedAt: fetchedAt, TTL: ttl,
	}, true
}

// listingNote names a failing listing refresh; the cached models stay served until a fetch succeeds.
func listingNote(entry inventory.ServedEntry, now time.Time) string {
	if entry.Failures == 0 {
		return ""
	}
	if !entry.CoolingDown(now) {
		return fmt.Sprintf("listing fetch failed %dx, retry due", entry.Failures)
	}
	return fmt.Sprintf("listing fetch failed %dx, retry in %s", entry.Failures, entry.RetryAt.Sub(now).Round(time.Second))
}

func formatModelRows(w io.Writer, rows []modelRow) {
	theme := ansi.ThemeFor(w)
	if len(rows) == 0 {
		fmt.Fprintln(w, theme.Dim("no served-model listing is cached; a route plan or `claude-code databricks check` fills it"))
		return
	}
	t := ansi.Table{Columns: []string{"PROVIDER", "PROFILE", "MODEL", "SERVED AS", "WIRE", "STATE"}, Theme: theme}
	for _, r := range rows {
		state := "ready"
		switch {
		case r.Task != "" && !strings.Contains(r.Task, "chat"):
			state = "not chat (" + r.Task + ")"
		case !r.Ready && r.State != "":
			state = r.State
		case !r.Ready:
			state = "not ready"
		}
		switch {
		case r.note != "":
			state += " (" + r.note + ")"
		case !r.Fresh:
			state += " (stale listing)"
		}
		t.Rows = append(t.Rows, []string{string(r.Provider), string(r.Profile), string(r.ModelID), string(r.Served), string(r.Wire), state})
	}
	verb.WriteLine(w, t.Render())
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("%d rows", len(rows))))
}

// ChatWireEligible drops non-chat endpoints (such as Databricks invocations endpoints) from chat model discovery.
func ChatWireEligible(provider route.ProviderID, w route.Wire) bool {
	if !provider.IsDatabricksWorkspace() {
		return true
	}
	switch w {
	case route.WireAnthropic, route.WireOpenAI, route.WireResponses, route.WireGemini:
		return true
	default:
		return false
	}
}

// filterModelsForAgent restricts Group 1 CLIs to their own model family while keeping Group 2 surfaces open.
func filterProfileModelsForAgent(
	spec registry.ProviderSpec, prof registry.ProfileSpec,
	agent route.AgentID, runner route.Runner, ids []route.ModelID, cat *models.Catalog,
) []route.ModelID {
	if agent == route.AgentGemini && runner == route.RunnerCLI && isAgyProfile(spec, prof) {
		out := make([]route.ModelID, 0, len(ids))
		for _, id := range ids {
			if modelFamilyOf(id, cat) == "gemini" || slices.Contains(agyClaudeModels, id) {
				out = append(out, id)
			}
		}
		return out
	}
	return filterModelsForAgent(agent, runner, ids, cat)
}

func filterModelsForAgent(agent route.AgentID, runner route.Runner, ids []route.ModelID, cat *models.Catalog) []route.ModelID {
	want := singleFamilyOf(agent, runner)
	if want == "" {
		return ids
	}
	out := make([]route.ModelID, 0, len(ids))
	for _, id := range ids {
		if modelFamilyOf(id, cat) == want {
			out = append(out, id)
		}
	}
	return out
}

func stampLoginHost(
	logins map[route.LoginID]reach.LoginState, login route.LoginID, spec registry.ProviderSpec, prof registry.ProfileSpec,
) {
	host := cmp.Or(prof.WorkspaceHost, prof.BaseURL, spec.BaseURL)
	if host == "" {
		return
	}
	st, exists := logins[login]
	if !exists {
		st = reach.LoginState{Login: login, Provider: spec.ID, Profile: prof.ID, Auth: prof.Auth, Health: reach.HealthUnknown}
	}
	st.HostURL = host
	// The registry row is the source of a login's auth kind; the planner orders a workspace's profiles by it.
	if kind := reach.AuthKind(spec.EffectiveAuth(prof).Kind); kind.Valid() {
		st.Auth = kind
	}
	logins[login] = st
}

func summarizeSkips(skips []route.SkipReason) string {
	counts := map[string]int{}
	var order []string
	for _, s := range skips {
		g := cmp.Or(string(s.Gate), "other")
		if counts[g] == 0 {
			order = append(order, g)
		}
		counts[g]++
	}
	slices.Sort(order)
	parts := make([]string, 0, len(order))
	for _, g := range order {
		parts = append(parts, fmt.Sprintf("%s=%d", g, counts[g]))
	}
	return strings.Join(parts, ", ")
}

func modelFamilyOf(id route.ModelID, cat *models.Catalog) string {
	if cat != nil {
		if meta, ok := cat.Lookup(id); ok && meta.Family != "" {
			return strings.ToLower(meta.Family)
		}
	}
	s := strings.ToLower(string(id))
	switch {
	case strings.HasPrefix(s, "claude-"):
		return "claude"
	case strings.HasPrefix(s, "gemini-"):
		return "gemini"
	case strings.HasPrefix(s, "gpt-"), strings.HasPrefix(s, "o1"), strings.HasPrefix(s, "o3"), strings.HasPrefix(s, "o4"):
		return "gpt"
	case strings.HasPrefix(s, "amazon-"):
		return "amazon"
	case strings.HasPrefix(s, "deepseek-"):
		return "deepseek"
	case strings.HasPrefix(s, "kimi-"):
		return "kimi"
	case strings.HasPrefix(s, "glm-"):
		return "glm"
	default:
		return ""
	}
}

// admitProfile keeps manual-only profiles strictly opt-in via --profile, --pool manual, or system.ai.<model>.
func admitProfile(prof registry.ProfileSpec, filter inventoryFilter) bool {
	if filter.pool == route.PoolManual {
		return prof.ManualOnly()
	}
	if !prof.ManualOnly() {
		return true
	}
	if filter.asked == prof.ID {
		return true
	}
	return strings.HasPrefix(string(filter.model), "system.ai.") && prof.HasManualModel(filter.model)
}

func modelsForProfile(
	spec registry.ProviderSpec, prof registry.ProfileSpec, listed []reach.ServedModel, cat *models.Catalog,
) []route.ModelID {
	if len(prof.Models) > 0 {
		out := make([]route.ModelID, 0, len(prof.Models))
		for _, raw := range prof.Models {
			id := registry.CatalogModelFor(spec, prof, route.ModelID(raw))
			if id != "" {
				out = append(out, id)
			}
		}
		return out
	}
	return modelsForProvider(spec, listed, cat)
}

func groupModelsByWireFor(
	spec registry.ProviderSpec, prof registry.ProfileSpec, ids []route.ModelID, listed []reach.ServedModel, cat *models.Catalog,
) []wireGroup {
	listedWire := make(map[route.ModelID]route.Wire, len(listed))
	for _, m := range listed {
		listedWire[registry.CatalogModelFor(spec, prof, m.ID)] = m.Wire
	}
	order := []route.Wire{}
	groups := map[route.Wire][]route.ModelID{}
	for _, id := range ids {
		w := modelWireFor(spec, prof, id, listedWire[id], cat)
		if _, seen := groups[w]; !seen {
			order = append(order, w)
		}
		groups[w] = append(groups[w], id)
	}
	out := make([]wireGroup, 0, len(order))
	for _, w := range order {
		out = append(out, wireGroup{wire: w, models: groups[w]})
	}
	return out
}

func modelWireFor(
	spec registry.ProviderSpec, prof registry.ProfileSpec, id route.ModelID, listed route.Wire, cat *models.Catalog,
) route.Wire {
	if spec.ID.IsDatabricksWorkspace() {
		return inferDatabricksWire(id, cat)
	}
	if listed.Valid() {
		return listed
	}
	if w, ok := registry.ModelWireFor(spec, prof, id); ok {
		return w
	}
	return wireForProvider(spec)
}

func manualProfileRows(spec registry.ProviderSpec, prof registry.ProfileSpec, cat *models.Catalog) []modelRow {
	if len(prof.Models) == 0 {
		return nil
	}
	host := cmp.Or(prof.WorkspaceHost, prof.Endpoint.Host)
	rows := make([]modelRow, 0, len(prof.Models))
	for _, raw := range prof.Models {
		id := registry.CatalogModelFor(spec, prof, route.ModelID(raw))
		if id == "" {
			continue
		}
		wire := modelWireFor(spec, prof, id, "", cat)
		rows = append(rows, modelRow{
			Provider: spec.ID, Profile: prof.ID, Host: host, ModelID: id,
			Served: registry.ServedModelFor(spec, prof, id), Wire: wire,
			Ready: false, State: "not checked", Fresh: false, Task: "llm/v1/chat",
			Limits: limitsOf(reach.ServedModel{}, cat, id),
		})
	}
	return rows
}

func isManualProfile(ctx context.Context, prov route.ProviderID, prof route.ProfileID) bool {
	if prov == "" || prof == "" {
		return false
	}
	reg, err := launchRegistry(ctx, "")
	if err != nil {
		return false
	}
	_, p, ok := reg.Profile(prov, prof)
	return ok && p.ManualOnly()
}

func isSystemAIModel(r route.Resolved) bool {
	return strings.HasPrefix(string(r.Served), "system.ai.") || r.NamingInfo().Prefix() == "system.ai."
}

// singleFamilyOf returns the locked model family for Group 1 CLIs (claude, codex, gemini); empty means Group 2.
func singleFamilyOf(agent route.AgentID, runner route.Runner) string {
	if runner == route.RunnerPi {
		return ""
	}
	switch agent {
	case route.AgentClaude:
		return "claude"
	case route.AgentCodex:
		return "gpt"
	case route.AgentGemini:
		return "gemini"
	default:
		return ""
	}
}

// acquireToken opens the vault per read and write, so a token command or HTTP mint runs with its file lock free.
func acquireToken(
	ctx context.Context, vaultPath string, spec registry.ProviderSpec, prof registry.ProfileSpec,
) (auth.Token, error) {
	return auth.NewAcquirer(nil, nil).Opening(vaultOpener(vaultPath)).Acquire(ctx, spec, prof)
}

// fetchGitHubServed lists one login's models under catalog ids, so served checks compare like with like.
func fetchGitHubServed(
	ctx context.Context, vaultPath string, spec registry.ProviderSpec, prof registry.ProfileSpec,
) ([]reach.ServedModel, error) {
	ctx, cancel := context.WithTimeout(ctx, githubListTimeout)
	defer cancel()
	tok, err := acquireToken(ctx, vaultPath, spec, prof)
	if err != nil {
		return nil, err
	}
	if tok.Value == "" {
		return nil, errors.New("no token to list models with")
	}
	listed, err := inventory.FetchGitHubModels(ctx, nil, prof.BaseURL, tok.Value, spec.Headers)
	if err != nil {
		return nil, err
	}
	out := make([]reach.ServedModel, 0, len(listed))
	for _, m := range listed {
		// The listing's spelling is kept beside the catalog id: no rule turns "gpt-4o-2024-05-13" back correctly.
		m.Served, m.ID = m.ID, registry.CatalogModel(spec, m.ID)
		out = append(out, m)
	}
	return out, nil
}

// refreshGitHubServed re-lists each enabled github login whose cached listing is stale; a failure keeps the old one.
func refreshGitHubServed(
	ctx context.Context, vaultPath string, reg *registry.Registry, filter inventoryFilter,
	provStateDir string, now time.Time,
) {
	spec, ok := reg.Provider(route.ProviderGitHub)
	if !ok || spec.Disabled || !filter.reaches(spec.ID) {
		return
	}
	cache := inventory.NewServedCache(filepath.Join(provStateDir, "served-cache.json"), 0)
	profiles := reg.Accounts(spec.ID)
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, githubListTimeout) // one bound for every login: a plan waits this long at most
	defer cancel()
	for _, prof := range profiles {
		login := string(prof.Login())
		entry, found := cache.Entry(login)
		if prof.Disabled || (found && entry.Fresh(now) && spelled(entry.Models)) || entry.CoolingDown(now) {
			continue
		}
		if ctx.Err() != nil {
			break // the bound is spent; the logins not reached are listed by a later plan
		}
		listed, err := fetchGitHubServed(ctx, vaultPath, spec, prof)
		if err != nil && caller.Err() == nil { // our own bound running out is this login's failure, a caller's cancel is not
			failed, _ := cache.PutFailure(login, prof.BaseURL, now)
			slog.Info("gateway: github model listing failed, cooling down", "login", login, "error", err,
				"failures", failed.Failures, "retry_at", failed.RetryAt)
		}
		if err != nil {
			continue
		}
		_ = cache.PutHost(login, prof.BaseURL, listed, now)
	}
}

const magnitudeListTimeout = 500 * time.Millisecond

// refreshMagnitudeServed queries local Magnitude /models on loopback (500ms cap, fail-open) and caches served IDs.
const magnitudeCacheTTL = 5 * time.Second

func refreshMagnitudeServed(
	ctx context.Context, reg *registry.Registry, filter inventoryFilter, provStateDir string, now time.Time,
) {
	spec, ok := reg.Provider(route.ProviderMagnitude)
	if !ok || spec.Disabled || !filter.reaches(spec.ID) {
		return
	}
	cache := inventory.NewServedCache(filepath.Join(provStateDir, "served-cache.json"), magnitudeCacheTTL)
	for _, prof := range reg.Accounts(spec.ID) {
		if prof.Disabled {
			continue
		}
		login := string(prof.Login())
		if entry, found := cache.Entry(login); found && entry.Fresh(now) && entry.TTL <= magnitudeCacheTTL && spelled(entry.Models) {
			continue
		}
		base, err := registry.Endpoint(route.Resolved{Provider: spec.ID, Profile: prof.ID, Login: prof.Login(), Wire: route.WireOpenAI}, spec, prof)
		if err != nil {
			continue
		}
		listed, err := fetchMagnitudeModels(ctx, base)
		if err != nil || len(listed) == 0 {
			// Evict stale loopback models immediately when Magnitude unloads or stops.
			_ = cache.PutHost(login, base, nil, now)
			continue
		}
		_ = cache.PutHost(login, base, listed, now)
	}
}

func fetchMagnitudeModels(ctx context.Context, base string) ([]reach.ServedModel, error) {
	ctx, cancel := context.WithTimeout(ctx, magnitudeListTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpx.NewLoopbackClient(magnitudeListTimeout).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("magnitude models HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength int    `json:"context_length"`
			TopProvider   *struct {
				MaxCompletionTokens int `json:"max_completion_tokens"`
			} `json:"top_provider"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&doc); err != nil {
		return nil, err
	}
	out := make([]reach.ServedModel, 0, len(doc.Data))
	for _, item := range doc.Data {
		id, family := normalizeMagnitudeModel(item.ID)
		if !id.Valid() {
			continue
		}
		maxOut := 0
		if item.TopProvider != nil {
			maxOut = item.TopProvider.MaxCompletionTokens
		}
		out = append(out, reach.ServedModel{
			ID: id, Served: route.ModelID(item.ID), Family: family, Wire: route.WireOpenAI,
			ContextWindow: item.ContextLength, MaxOutput: maxOut, Reasoning: true, Ready: true,
		})
	}
	return mergeSharedIDs(out), nil
}

// mergeSharedIDs prefers a local: raw id over hf: stock so Magnitude auto-loads custom builds; ties among local:
// variants keep the highest -<N>gb capacity build instead of folding to an unroutable bare family ID.
func mergeSharedIDs(listed []reach.ServedModel) []reach.ServedModel {
	at := make(map[route.ModelID]int, len(listed))
	out := make([]reach.ServedModel, 0, len(listed))
	for _, m := range listed {
		i, shared := at[m.ID]
		if !shared {
			at[m.ID] = len(out)
			out = append(out, m)
			continue
		}
		haveLocal := strings.HasPrefix(string(out[i].Served), "local:")
		wantLocal := strings.HasPrefix(string(m.Served), "local:")
		switch {
		case wantLocal && !haveLocal:
			out[i] = m
		case haveLocal && !wantLocal:
		case haveLocal && wantLocal:
			if localBuildGB(string(m.Served)) > localBuildGB(string(out[i].Served)) {
				out[i] = m
			}
		default:
			out[i].Served = m.ID
		}
	}
	return out
}

func localBuildGB(raw string) int {
	low := strings.ToLower(raw)
	for _, part := range strings.Split(low, "-") {
		num, ok := strings.CutSuffix(part, "gb")
		if !ok || num == "" {
			continue
		}
		n := 0
		for j := 0; j < len(num); j++ {
			if num[j] < '0' || num[j] > '9' {
				n = -1
				break
			}
			n = n*10 + int(num[j]-'0')
		}
		if n > 0 {
			return n
		}
	}
	return 0
}

func normalizeMagnitudeModel(raw string) (route.ModelID, string) {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(low, "qwen4-35b-a3b"), strings.Contains(low, "qwen4-35b"):
		return "qwen4-35b-a3b", "qwen"
	case strings.Contains(low, "qwen3.8-27b"):
		return "qwen3-8-27b", "qwen"
	case strings.Contains(low, "gemma-4-12b"):
		return "gemma-4-12b", "gemma"
	case strings.Contains(low, "lfm3-1.7b"):
		return "lfm3-1-7b", "liquid"
	}
	part := low
	if idx := strings.LastIndex(part, "/"); idx >= 0 {
		part = part[idx+1:]
	}
	part = strings.TrimSuffix(part, ".gguf")
	part = strings.NewReplacer(":", "-", ".", "-", " ", "-").Replace(part)
	return route.ModelID(part), ""
}

// refreshAnthropicServed pairs each enabled Anthropic login with the models it serves, so a claude-* catalog row is
// matched to logins instead of assumed. An API-key login lists /v1/models; a sign-in login cannot (401) and takes the
// listing of an API-key login on the same host, written under its own login so the pairing is explicit.
func refreshAnthropicServed(
	ctx context.Context, vaultPath string, reg *registry.Registry, filter inventoryFilter,
	provStateDir string, now time.Time,
) {
	spec, ok := reg.Provider(route.ProviderAnthropic)
	if !ok || spec.Disabled || !filter.reaches(spec.ID) {
		return
	}
	cache := inventory.NewServedCache(filepath.Join(provStateDir, "served-cache.json"), 0)
	ctx, cancel := context.WithTimeout(ctx, githubListTimeout)
	defer cancel()
	byHost := map[string][]reach.ServedModel{}
	var signIn []registry.ProfileSpec
	for _, prof := range reg.Accounts(spec.ID) {
		if prof.Disabled {
			continue
		}
		if route.AuthModeOAuth.MatchesKind(spec.EffectiveAuth(prof).Kind) {
			signIn = append(signIn, prof)
			continue
		}
		base := spec.EffectiveEndpoint(prof).BaseURL
		if listed, ok := anthropicListing(ctx, vaultPath, cache, spec, prof, base, now); ok {
			byHost[base] = listed
		}
	}
	for _, prof := range signIn {
		base := spec.EffectiveEndpoint(prof).BaseURL
		if listed, ok := byHost[base]; ok {
			_ = cache.PutHost(string(prof.Login()), base, listed, now)
			continue
		}
		signInListing(ctx, cache, spec, prof, base, now)
	}
}

// signInListing lists a sign-in login with the CLI's own claude.ai access token when no API-key login on its host
// could (an org key without anthropic-workspace-id answers 400); the token is read per call and never stored.
func signInListing(
	ctx context.Context, cache *inventory.ServedCache, spec registry.ProviderSpec, prof registry.ProfileSpec,
	base string, now time.Time,
) {
	login := string(prof.Login())
	entry, found := cache.Entry(login)
	if found && entry.Fresh(now) && len(entry.Models) > 0 && spelled(entry.Models) || entry.CoolingDown(now) {
		return
	}
	tok := claudeAccessToken(paths.ConfigDir(), now)
	if tok == "" || ctx.Err() != nil {
		return
	}
	eff := spec.EffectiveAuth(prof)
	listed, err := inventory.FetchAnthropicModels(ctx, nil, base, inventory.AnthropicAuth{
		Header: cmp.Or(eff.Header, "Authorization"), Prefix: cmp.Or(eff.Prefix, "Bearer"), Token: tok,
		Extra: spec.EffectiveEndpoint(prof).HeadersAdd,
	})
	if err != nil {
		failed, _ := cache.PutFailure(login, base, now)
		slog.Info("gateway: anthropic sign-in model listing failed, cooling down", "login", login, "error", err,
			"failures", failed.Failures, "retry_at", failed.RetryAt)
		return
	}
	_ = cache.PutHost(login, base, listed, now)
}

// anthropicListing returns one API-key login's fresh listing from the cache, or lists it now; a failure cools it down.
func anthropicListing(
	ctx context.Context, vaultPath string, cache *inventory.ServedCache, spec registry.ProviderSpec,
	prof registry.ProfileSpec, base string, now time.Time,
) ([]reach.ServedModel, bool) {
	login := string(prof.Login())
	entry, found := cache.Entry(login)
	if found && entry.Fresh(now) && len(entry.Models) > 0 && spelled(entry.Models) {
		return entry.Models, true
	}
	if entry.CoolingDown(now) || ctx.Err() != nil {
		return nil, false
	}
	listed, err := fetchAnthropicServed(ctx, vaultPath, spec, prof, base)
	if err != nil {
		failed, _ := cache.PutFailure(login, base, now)
		slog.Info("gateway: anthropic model listing failed, cooling down", "login", login, "error", err,
			"failures", failed.Failures, "retry_at", failed.RetryAt)
		return nil, false
	}
	_ = cache.PutHost(login, base, listed, now)
	return listed, true
}

func fetchAnthropicServed(
	ctx context.Context, vaultPath string, spec registry.ProviderSpec, prof registry.ProfileSpec, base string,
) ([]reach.ServedModel, error) {
	tok, err := acquireToken(ctx, vaultPath, spec, prof)
	if err != nil {
		return nil, err
	}
	if tok.Value == "" {
		return nil, errors.New("no credential to list models with")
	}
	return inventory.FetchAnthropicModels(ctx, nil, base, inventory.AnthropicAuth{
		Header: cmp.Or(tok.HeaderName, "x-api-key"), Prefix: tok.Prefix, Token: tok.Value,
		Extra: spec.EffectiveEndpoint(prof).HeadersAdd,
	})
}
