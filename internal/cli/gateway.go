package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/slots"
	"github.com/edotau/claude-code/internal/provider/routing/table"
	"github.com/edotau/claude-code/internal/store/vault"
)

const defaultProxyAddr = "127.0.0.1:18765"

// ProxyController decouples the CLI gateway verb from the loopback proxy daemon lifecycle.
type ProxyController interface {
	Serve(ctx context.Context, addr string) error
	Status(ctx context.Context) (string, error)
	Start(ctx context.Context) (string, error)
	Stop(ctx context.Context) error
	Restart(ctx context.Context, ifChanged bool) (string, error)
}

// NewGatewayVerb returns the top-level "gateway" verb for route resolution and proxy lifecycle control.
func NewGatewayVerb(proxy ProxyController) Verb {
	return Verb{
		Name:    "gateway",
		Summary: "resolve explainable model routes and control the loopback proxy",
		Run: func(ctx context.Context, args []string, streams IO) int {
			return runGateway(ctx, proxy, args, streams)
		},
	}
}

var gatewayValueFlags = []string{
	"provider", "profile", "model", "runner", "tier", "effort",
	"pool", "fallback", "task", "format", "addr", "vault", "agent", "client-token",
}

func runGateway(ctx context.Context, proxy ProxyController, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, gatewaySpec(proxy))
}

func gatewaySpec(proxy ProxyController) subVerbSpec {
	return subVerbSpec{
		name:       "gateway",
		synopsis:   []string{"[flags]", "<subcommand> [flags]", "<subcommand> -h"},
		valueFlags: gatewayValueFlags,
		commands: []command{
			{name: "proxy", group: "PROXY", summary: "serve, stop, restart or report the loopback model proxy", run: func(ctx context.Context, a []string, s IO) int { return runGatewayProxy(ctx, proxy, a, s) }},
			{name: "models", group: "ROUTES", summary: "list each login's served models, one row per provider, profile and model", run: runGatewayModels},
			{name: "resolve", group: "ROUTES", args: "<agent>", summary: "resolve an explainable route plan for an agent", run: runGatewayResolve},
		},
		notes:    []string{"Bare, resolves the route for --agent, then prints the proxy status."},
		fallback: func(ctx context.Context, a []string, s IO) int { return runGatewayDefault(ctx, proxy, a, s) },
		bare:     true,
	}
}

type resolveFlags struct {
	provider  string
	profile   string
	model     string
	runner    string
	tier      string
	effort    string
	pool      string
	fallback  string
	task      string
	session   string // sticks a named model to one of its equally good logins (pick.Input.Session)
	format    string
	vaultPath string
	direct    bool
	verbose   bool
}

func runGatewayResolve(ctx context.Context, args []string, streams IO) int {
	var rf resolveFlags
	fs := newResolveFlagSet("gateway resolve", &rf)
	pos, code := parseFlags(fs, args, streams, subUsage(fs, "<agent>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || (rf.format != "text" && rf.format != "json") {
		paintUsage(streams.Err, subUsage(fs, "<agent>"))
		return ExitUsage
	}
	plan, planErr := planOrWiden(ctx, route.AgentID(pos[0]), rf)
	return renderRoutePlan(streams, plan, planErr, rf.format, rf.verbose)
}

// gatewayView is the bare-gateway JSON shape: the resolved plan plus the proxy daemon status line.
type gatewayView struct {
	Route route.RoutePlan `json:"route"`
	Proxy string          `json:"proxy"`
}

// runGatewayDefault is bare `gateway [--agent A]`: resolve the route (agent claude by default) then show the proxy.
func runGatewayDefault(ctx context.Context, proxy ProxyController, args []string, streams IO) int {
	var rf resolveFlags
	fs := newResolveFlagSet("gateway", &rf)
	agent := fs.String("agent", string(route.AgentClaude), "agent whose route is resolved")
	pos, code := parseFlags(fs, args, streams, gatewaySpec(proxy).withFlags(fs).help)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "gateway", pos, rf.format); code != -1 {
		return code
	}
	in, err := loadPickInput(ctx, *agent, rf)
	if err != nil {
		return failRuntime(streams, "gateway", err)
	}
	plan, planErr := pick.Plan(in)
	exit := ExitOK
	if planErr != nil || len(plan.Hops) == 0 {
		exit = ExitRuntime
	}
	status := gatewayProxyLine(ctx, proxy)
	if rf.format == "json" {
		if code := writeJSONExit(streams, gatewayView{Route: plan, Proxy: status}); code != ExitOK {
			return code
		}
		return exit
	}
	formatRouteSummaryText(streams.Out, plan)
	writeLine(streams.Out, truncate80(status, 80))
	return exit
}

// formatRouteSummaryText keeps hops but folds skips into one count so the proxy line stays on screen.
func formatRouteSummaryText(w io.Writer, plan route.RoutePlan) {
	agent := plan.Request.Overlay.Agent
	fmt.Fprintf(w, "agent: %s  hops: %d  skipped: %d\n", agent, len(plan.Hops), len(plan.Skipped))
	if plan.Reason != "" {
		fmt.Fprintf(w, "reason: %s\n", truncate80(plan.Reason, 70))
	}
	formatRouteHopsText(w, plan.Hops)
	if len(plan.Skipped) > 0 {
		fmt.Fprintf(w, "  (%d skipped; 'claude-code gateway resolve %s' lists them)\n", len(plan.Skipped), agent)
	}
}

// gatewayProxyLine never fails the verb: an unreadable daemon state is reported on the status line itself.
func gatewayProxyLine(ctx context.Context, proxy ProxyController) string {
	if proxy == nil {
		return "proxy: daemon not wired"
	}
	line, err := proxy.Status(ctx)
	if err != nil {
		return "proxy: status unavailable: " + err.Error()
	}
	return line
}

func newResolveFlagSet(name string, rf *resolveFlags) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&rf.provider, "provider", "", "target provider ID")
	fs.StringVar(&rf.profile, "profile", "", "target profile ID")
	fs.StringVar(&rf.model, "model", "", "plain model ID or alias")
	fs.StringVar(&rf.runner, "runner", "", "execution runner (cli|pi|serve|sdk|http|auto)")
	fs.StringVar(&rf.tier, "tier", "", "routing tier (fast|standard|deep|frontier)")
	fs.StringVar(&rf.effort, "effort", "", "reasoning effort (minimal|low|medium|high|xhigh)")
	fs.StringVar(&rf.pool, "pool", "", "routing pool (auto|claude|native|hybrid|databricks)")
	fs.StringVar(&rf.fallback, "fallback", "", "fallback mode (none|pin|agents|all)")
	fs.StringVar(&rf.task, "task", "", "task prompt text for tier classification")
	fs.StringVar(&rf.format, "format", "text", "output format (text|json)")
	fs.StringVar(&rf.vaultPath, "vault", "", "vault database path")
	fs.BoolVar(&rf.direct, "direct", false, "require direct credential exposure")
	fs.BoolVar(&rf.verbose, "verbose", false, "list every skipped candidate route")
	return fs
}

func loadPickInput(ctx context.Context, agent string, rf resolveFlags) (pick.Input, error) {
	now := time.Now().UTC()
	var store *vault.Store
	if s, err := openVaultStore(ctx, rf.vaultPath); err == nil {
		store = s
		defer func() { _ = store.Close() }()
	}
	reg, err := loadProviderRegistry(store)
	if err != nil {
		return pick.Input{}, err
	}
	cat, err := loadModelCatalog(store)
	if err != nil {
		return pick.Input{}, err
	}
	tbl, err := loadRoutingTable(store)
	if err != nil {
		return pick.Input{}, err
	}
	provStateDir := filepath.Join(paths.StateDir(), "providers")
	qt, _ := quota.NewTracker(filepath.Join(provStateDir, "quota.json"))
	sm, _ := slots.NewManager(provStateDir, slots.DefaultPerLoginCap)
	filter := inventoryFilterFor(agent, rf)
	refreshGitHubServed(ctx, store, reg, filter, provStateDir, now)
	inv := buildGatewayInventory(reg, cat, provStateDir, now, filter)

	return pick.Input{
		Overlay: route.Overlay{
			Agent:    route.AgentID(agent),
			Provider: route.ProviderID(rf.provider),
			Profile:  route.ProfileID(rf.profile),
			Model:    route.ModelID(rf.model),
			Runner:   route.Runner(rf.runner),
			Tier:     route.Tier(rf.tier),
			Effort:   route.Effort(rf.effort),
			Pool:     route.Pool(rf.pool),
			Fallback: route.FallbackMode(rf.fallback),
			Direct:   rf.direct,
		},
		Session:   rf.session,
		Task:      rf.task,
		Inventory: inv,
		Catalog:   cat,
		Table:     tbl,
		Quota:     qt,
		Slots:     sm,
		Now:       now,
	}, nil
}

// githubListTimeout bounds one /models fetch so an unreachable API costs a plan at most this long.
const githubListTimeout = 5 * time.Second

// refreshGitHubServed re-lists each enabled github login whose cached listing is stale; a failure keeps the old one.
func refreshGitHubServed(
	ctx context.Context, store *vault.Store, reg *registry.Registry, filter inventoryFilter,
	provStateDir string, now time.Time,
) {
	spec, ok := reg.Provider(route.ProviderGitHub)
	if !ok || spec.Disabled || !filter.reaches(spec.ID) {
		return
	}
	cache := inventory.NewServedCache(filepath.Join(provStateDir, "served-cache.json"), 0)
	profiles := reg.Accounts(spec.ID)
	acq := auth.NewAcquirer(store, nil)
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
		listed, err := fetchGitHubServed(ctx, acq, spec, prof)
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

// spelled is false for a listing cached before the provider's own spelling was kept: it is fetched again once.
func spelled(listed []reach.ServedModel) bool {
	return !slices.ContainsFunc(listed, func(m reach.ServedModel) bool { return m.Served == "" })
}

// fetchGitHubServed lists one login's models under catalog ids, so served checks compare like with like.
func fetchGitHubServed(
	ctx context.Context, acq *auth.Acquirer, spec registry.ProviderSpec, prof registry.ProfileSpec,
) ([]reach.ServedModel, error) {
	ctx, cancel := context.WithTimeout(ctx, githubListTimeout)
	defer cancel()
	tok, err := acq.Acquire(ctx, spec, prof)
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

func loadProviderRegistry(store *vault.Store) (*registry.Registry, error) {
	reg, err := registry.LoadFromVault(assets.ProviderDefaults(), store)
	if err == nil {
		return reg, nil
	}
	return registry.LoadFromVault(nil, store)
}

func loadModelCatalog(store *vault.Store) (*models.Catalog, error) {
	if store != nil {
		if raw, ok, err := store.GetOverlay("models"); err == nil && ok {
			if cat, err := models.LoadJSON(raw); err == nil {
				return cat, nil
			}
		}
	}
	if cat, err := models.LoadJSON(assets.RoutingDefaults()); err == nil {
		return cat, nil
	}
	return models.NewCatalog(defaultModelRows())
}

// thinkingMode reads the thinking shapes a hop's model accepts from the catalog; a model without a row answers "".
func thinkingMode(store *vault.Store) func(route.Resolved) route.ThinkingMode {
	cat, err := loadModelCatalog(store)
	if err != nil {
		slog.Warn("proxy: model catalog unreadable; thinking fields are relayed as sent", "error", err)
		return nil
	}
	return func(t route.Resolved) route.ThinkingMode {
		meta, _ := cat.Lookup(t.Model)
		return meta.Thinking
	}
}

func defaultModelRows() []models.ModelMeta {
	return []models.ModelMeta{
		{ID: "claude-fable-5-2", Family: "claude", Tier: route.TierFrontier, Wire: route.WireAnthropic, Reasoning: true},
		{ID: "claude-opus-5-5", Family: "claude", Tier: route.TierDeep, Wire: route.WireAnthropic, Reasoning: true, Thinking: route.ThinkingAdaptiveOnly},
		{ID: "claude-sonnet-5-5", Family: "claude", Tier: route.TierStandard, Wire: route.WireAnthropic, Reasoning: true, Thinking: route.ThinkingAdaptiveOnly},
		{ID: "claude-haiku-5-5", Family: "claude", Tier: route.TierFast, Wire: route.WireAnthropic, Reasoning: true, Thinking: route.ThinkingAdaptive},
		{ID: "claude-opus-5", Family: "claude", Wire: route.WireAnthropic, Thinking: route.ThinkingAdaptive},
		{ID: "claude-opus-4-8", Family: "claude", Wire: route.WireAnthropic, Reasoning: true, Thinking: route.ThinkingAdaptive},
		{ID: "claude-sonnet-5", Family: "claude", Wire: route.WireAnthropic, Thinking: route.ThinkingAdaptive},
		{ID: "claude-sonnet-4-5", Family: "claude", Wire: route.WireAnthropic, Reasoning: true, Thinking: route.ThinkingBudget},
		{ID: "claude-haiku-4-5", Family: "claude", Wire: route.WireAnthropic, Reasoning: true, Thinking: route.ThinkingBudget},
		{ID: "gpt-6-astra", Family: "gpt", Tier: route.TierDeep, Wire: route.WireResponses, Reasoning: true},
		{ID: "gpt-6-1-sol", Family: "gpt", Tier: route.TierStandard, Wire: route.WireResponses, Reasoning: true},
		{ID: "gemini-4-argon", Family: "gemini", Tier: route.TierDeep, Wire: route.WireGemini, Reasoning: true, Thinking: route.ThinkingLevel},
		{ID: "gemini-3-8-flash", Family: "gemini", Tier: route.TierFast, Wire: route.WireGemini, Reasoning: true},
		{ID: "kimi-k3", Family: "kimi", Tier: route.TierStandard, Wire: route.WireOpenAI, Reasoning: true},
		{ID: "glm-5-3", Family: "glm", Tier: route.TierStandard, Wire: route.WireOpenAI, Reasoning: true},
		{ID: "gemma-3-12b", Family: "gemma", Wire: route.WireOpenAI, MaxOutput: 8192, SchemaDrop: []string{"pattern", "format", "minimum", "exclusiveMinimum", "maximum", "exclusiveMaximum", "minLength", "maxLength", "minItems", "maxItems", "uniqueItems", "propertyNames", "minProperties", "maxProperties", "patternProperties"}},
		{ID: "gpt-oss-20b", Family: "gpt", Wire: route.WireOpenAI, MaxOutput: 25000},
		{ID: "grok-4-6", Family: "grok", Wire: route.WireOpenAI, MaxOutput: 524288},
		{ID: "grok-4-7", Family: "grok", Wire: route.WireOpenAI, MaxOutput: 524288},
		{ID: "llama-4-maverick", Family: "llama", Wire: route.WireOpenAI, MaxOutput: 8192, SchemaDrop: []string{"pattern", "format", "uniqueItems", "propertyNames", "minProperties", "maxProperties", "patternProperties"}},
		{ID: "meta-llama-3-1-8b-instruct", Family: "llama", Wire: route.WireOpenAI, MaxOutput: 8192, SchemaDrop: []string{"pattern", "format"}},
		{ID: "meta-llama-3-3-70b-instruct", Family: "llama", Wire: route.WireOpenAI, MaxOutput: 8192, SchemaDrop: []string{"pattern", "format"}},
		{ID: "qwen3-next-80b-a3b-instruct", Family: "qwen", Wire: route.WireOpenAI, Reasoning: true, MaxOutput: 10000, SchemaDrop: []string{"pattern", "format", "uniqueItems", "propertyNames", "minProperties", "maxProperties", "patternProperties"}},
		{ID: "qwen35-122b-a10b", Family: "qwen", Wire: route.WireOpenAI, Reasoning: true, MaxOutput: 25000, ContentParts: true},
	}
}

func loadRoutingTable(store *vault.Store) (*table.Table, error) {
	tbl, err := baseRoutingTable(store)
	if err != nil || store == nil {
		return tbl, err
	}
	// configure agents writes agent-records; an unreadable or invalid record leaves the table's own pins.
	if rec, err := loadAgentRecords(store); err == nil && len(rec.Agents) > 0 {
		if overlaid, err := tbl.WithPins(rec.Agents); err == nil {
			return overlaid, nil
		}
	}
	return tbl, nil
}

func baseRoutingTable(store *vault.Store) (*table.Table, error) {
	if store != nil {
		if raw, ok, err := store.GetOverlay("routing"); err == nil && ok {
			if tbl, err := table.LoadJSON(raw); err == nil {
				return shippedRunnerDefaults(tbl), nil
			}
		}
	}
	if tbl, err := table.LoadJSON(assets.RoutingDefaults()); err == nil {
		return tbl, nil
	}
	return defaultRoutingTable()
}

// shippedRunnerDefaults: an overlay naming no runner_defaults inherits the build's measured rows; its own list wins.
func shippedRunnerDefaults(tbl *table.Table) *table.Table {
	if tbl.RunnerDefaults() != nil {
		return tbl
	}
	shipped, err := table.LoadJSON(assets.RoutingDefaults())
	if err != nil {
		return tbl
	}
	if next, err := tbl.WithRunnerDefaults(shipped.RunnerDefaults()); err == nil {
		return next
	}
	return tbl
}

func defaultRoutingTable() (*table.Table, error) {
	doc := map[string]any{
		"schema": 1,
		"pool":   "auto",
		"pins": map[string]any{
			"claude":   map[string]any{"agent": "claude", "provider": "anthropic", "model": "claude-sonnet-5-5", "runner": "cli"},
			"codex":    map[string]any{"agent": "codex", "provider": "openai", "model": "gpt-6-1-sol", "runner": "cli"},
			"gemini":   map[string]any{"agent": "gemini", "provider": "google", "model": "gemini-4-argon", "runner": "cli"},
			"copilot":  map[string]any{"agent": "copilot", "provider": "github", "model": "claude-sonnet-5-5", "runner": "sdk"},
			"opencode": map[string]any{"agent": "opencode", "provider": "anthropic", "model": "claude-sonnet-5-5", "runner": "cli"},
		},
		"tiers": map[string]any{
			"fast": map[string]any{"auto": []map[string]any{
				{"agent": "claude", "provider": "anthropic", "model": "claude-haiku-5-5", "runner": "cli"},
				{"agent": "gemini", "provider": "google", "model": "gemini-3-8-flash", "runner": "cli"},
			}},
			"standard": map[string]any{"auto": []map[string]any{
				{"agent": "claude", "provider": "anthropic", "model": "claude-sonnet-5-5", "runner": "cli"},
				{"agent": "codex", "provider": "openai", "model": "gpt-6-1-sol", "runner": "cli"},
			}},
			"deep": map[string]any{"auto": []map[string]any{
				{"agent": "claude", "provider": "anthropic", "model": "claude-opus-5-5", "runner": "cli"},
				{"agent": "codex", "provider": "openai", "model": "gpt-6-astra", "runner": "cli"},
			}},
			"frontier": map[string]any{"auto": []map[string]any{
				{"agent": "claude", "provider": "anthropic", "model": "claude-fable-5-2", "runner": "cli"},
			}},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return table.LoadJSON(raw)
}

type inventoryFilter struct {
	agent    route.AgentID
	provider route.ProviderID
	profile  route.ProfileID
}

func inventoryFilterFor(agent string, rf resolveFlags) inventoryFilter {
	var f inventoryFilter
	if rf.fallback == "agents" || rf.fallback == "all" {
		return f
	}
	if rf.tier == "" && agent != "" {
		f.agent = route.AgentID(agent)
	}
	if rf.fallback == "" || rf.fallback == "none" {
		f.provider = route.ProviderID(rf.provider)
		f.profile = route.ProfileID(rf.profile)
	}
	return f
}

// reaches reports whether the filter keeps any cell of provider p.
func (f inventoryFilter) reaches(p route.ProviderID) bool {
	if f.provider != "" && f.provider != p {
		return false
	}
	return f.agent == "" || slices.Contains(agentsForProvider(p), f.agent)
}

func buildGatewayInventory(
	reg *registry.Registry,
	cat *models.Catalog,
	provStateDir string,
	now time.Time,
	filter inventoryFilter,
) reach.Inventory {
	stateStore := inventory.NewStateStore(filepath.Join(provStateDir, "login-state.json"))
	logins, _ := stateStore.Load()
	if logins == nil {
		logins = map[route.LoginID]reach.LoginState{}
	}
	cache := inventory.NewServedCache(filepath.Join(provStateDir, "served-cache.json"), 0)

	served := make(map[route.LoginID][]reach.ServedModel)
	var cells []inventory.CellSpec
	for _, spec := range reg.AllProviders() {
		if spec.Disabled || !spec.ID.Valid() {
			continue
		}
		if filter.provider != "" && spec.ID != filter.provider {
			continue
		}
		profiles := reg.Accounts(spec.ID)
		cells = appendProviderCells(cells, logins, served, spec, profiles, cat, cache, now, filter)
	}
	return inventory.Build(now, logins, served, cells)
}

func appendProviderCells(
	cells []inventory.CellSpec,
	logins map[route.LoginID]reach.LoginState,
	served map[route.LoginID][]reach.ServedModel,
	spec registry.ProviderSpec,
	profiles []registry.ProfileSpec,
	cat *models.Catalog,
	cache *inventory.ServedCache,
	now time.Time,
	filter inventoryFilter,
) []inventory.CellSpec {
	for _, prof := range profiles {
		if prof.Disabled || (filter.profile != "" && prof.ID != filter.profile) {
			continue
		}
		login := spec.ID.Login(prof.ID)
		stampLoginHost(logins, login, spec, prof)
		if models, ok, _ := cache.Get(string(login), now); ok {
			served[login] = models
		}
		modelIDs := modelsForProvider(spec, served[login], cat)
		byWire := groupModelsByWire(spec, modelIDs, served[login], cat)
		requireServed := len(served[login]) > 0
		for _, agent := range agentsForProvider(spec.ID) {
			if filter.agent != "" && agent != filter.agent {
				continue
			}
			cells = appendAgentCells(cells, spec, prof, login, agent, byWire, cat, requireServed)
		}
	}
	return cells
}

func appendAgentCells(
	cells []inventory.CellSpec, spec registry.ProviderSpec, prof registry.ProfileSpec,
	login route.LoginID, agent route.AgentID, byWire []wireGroup, cat *models.Catalog, requireServed bool,
) []inventory.CellSpec {
	for _, runner := range runnersFor(agent, spec.ID) {
		for _, wg := range byWire {
			eligible := filterModelsForAgent(agent, runner, wg.models, cat)
			if len(eligible) == 0 {
				continue
			}
			cells = append(cells, inventory.CellSpec{
				Agent: agent, Provider: spec.ID, Profile: prof.ID, Login: login,
				Wire: wg.wire, Runner: runner, Direct: spec.Surface == route.SurfaceDirect && speaksWire(agent, runner, wg.wire),
				Models: eligible, RequireServed: requireServed,
			})
		}
	}
	return cells
}

// speaksWire is false for a vendor CLI that only sends OpenAI shapes on another wire: it needs the proxy to translate.
func speaksWire(agent route.AgentID, runner route.Runner, wire route.Wire) bool {
	openAIOnly := agent == route.AgentCodex || agent == route.AgentCopilot || agent == route.AgentOpencode
	if !openAIOnly || runner == route.RunnerPi {
		return true
	}
	return wire == route.WireOpenAI || wire == route.WireResponses
}

type wireGroup struct {
	wire   route.Wire
	models []route.ModelID
}

// groupModelsByWire splits a provider's models by wire; see modelWire for the order of sources.
func groupModelsByWire(
	spec registry.ProviderSpec, ids []route.ModelID, listed []reach.ServedModel, cat *models.Catalog,
) []wireGroup {
	listedWire := make(map[route.ModelID]route.Wire, len(listed))
	for _, m := range listed {
		listedWire[registry.CatalogModel(spec, m.ID)] = m.Wire
	}
	order := []route.Wire{}
	groups := map[route.Wire][]route.ModelID{}
	for _, id := range ids {
		w := modelWire(spec, id, listedWire[id], cat)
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

// modelWire: Databricks infers catalog-first; others take the listed wire, then model_wires, then the provider wire.
func modelWire(spec registry.ProviderSpec, id route.ModelID, listed route.Wire, cat *models.Catalog) route.Wire {
	if spec.ID == route.ProviderDatabricks {
		return inferDatabricksWire(id, cat)
	}
	if listed.Valid() {
		return listed
	}
	if w, ok := registry.ModelWire(spec, id); ok {
		return w
	}
	return wireForProvider(spec)
}

func inferDatabricksWire(id route.ModelID, cat *models.Catalog) route.Wire {
	if meta, ok := cat.Lookup(id); ok && meta.Wire.Valid() {
		return meta.Wire
	}
	s := strings.ToLower(string(id))
	switch {
	case strings.HasPrefix(s, "claude-"):
		return route.WireAnthropic
	case strings.HasPrefix(s, "gemini-"):
		return route.WireGemini
	case strings.HasPrefix(s, "gpt-5"), strings.HasPrefix(s, "gpt-6"),
		strings.HasPrefix(s, "o1"), strings.HasPrefix(s, "o3"), strings.HasPrefix(s, "o4"):
		return route.WireResponses
	default:
		return route.WireOpenAI
	}
}

func modelsForProvider(spec registry.ProviderSpec, listed []reach.ServedModel, cat *models.Catalog) []route.ModelID {
	if len(spec.Models) > 0 {
		out := make([]route.ModelID, 0, len(spec.Models))
		for _, m := range spec.Models {
			out = append(out, route.ModelID(m))
		}
		return out
	}
	if len(listed) > 0 {
		out := make([]route.ModelID, 0, len(listed))
		for _, m := range listed {
			if !m.Ready || !m.Chat() || !chatWireEligible(spec.ID, m.Wire) {
				continue
			}
			out = append(out, registry.CatalogModel(spec, m.ID))
		}
		return out
	}
	var out []route.ModelID
	for _, id := range cat.IDs() {
		meta, ok := cat.Lookup(id)
		if ok && (meta.Wire == spec.Wire || spec.ID == route.ProviderDatabricks || spec.ID == route.ProviderGitHub) {
			out = append(out, id)
		}
	}
	return out
}

func agentsForProvider(p route.ProviderID) []route.AgentID {
	switch p {
	case route.ProviderAnthropic:
		return []route.AgentID{route.AgentClaude, route.AgentOpencode}
	case route.ProviderOpenAI:
		return []route.AgentID{route.AgentCodex, route.AgentOpencode}
	case route.ProviderGoogle:
		return []route.AgentID{route.AgentGemini, route.AgentOpencode}
	case route.ProviderGitHub:
		return []route.AgentID{route.AgentCopilot, route.AgentOpencode}
	default:
		return []route.AgentID{
			route.AgentClaude, route.AgentCodex, route.AgentCopilot, route.AgentGemini, route.AgentOpencode,
		}
	}
}

func runnersFor(agent route.AgentID, p route.ProviderID) []route.Runner {
	switch agent {
	case route.AgentCopilot:
		if p == route.ProviderGitHub {
			return []route.Runner{route.RunnerSDK}
		}
		return []route.Runner{route.RunnerSDK, route.RunnerPi}
	case route.AgentOpencode:
		if p == route.ProviderGitHub {
			return []route.Runner{route.RunnerServe, route.RunnerCLI}
		}
		return []route.Runner{route.RunnerServe, route.RunnerCLI, route.RunnerPi}
	default:
		if p == route.ProviderGitHub {
			return []route.Runner{route.RunnerCLI}
		}
		return []route.Runner{route.RunnerCLI, route.RunnerPi}
	}
}

func wireForProvider(spec registry.ProviderSpec) route.Wire {
	if spec.Wire.Valid() {
		return spec.Wire
	}
	return route.WireOpenAI
}

func renderRoutePlan(streams IO, plan route.RoutePlan, planErr error, format string, verbose bool) int {
	if format == "json" {
		if code := writeJSONExit(streams, plan); code != ExitOK {
			return code
		}
		if planErr != nil || len(plan.Hops) == 0 {
			return ExitRuntime
		}
		return ExitOK
	}
	formatRoutePlanText(streams.Out, plan, verbose)
	if planErr != nil || len(plan.Hops) == 0 {
		return ExitRuntime
	}
	return ExitOK
}

func formatRoutePlanText(w io.Writer, plan route.RoutePlan, verbose bool) {
	req := plan.Request.Overlay
	fmt.Fprintf(w, "agent: %s  hops: %d  skipped: %d\n", req.Agent, len(plan.Hops), len(plan.Skipped))
	if plan.Reason != "" {
		fmt.Fprintf(w, "reason: %s\n", truncate80(plan.Reason, 70))
	}
	formatRouteHopsText(w, plan.Hops)
	if len(plan.Skipped) == 0 {
		return
	}
	if !verbose {
		fmt.Fprintf(w, "  skipped (%s)  pass --verbose to list\n", summarizeSkips(plan.Skipped))
		return
	}
	for _, skip := range plan.Skipped {
		target := string(skip.Route)
		if target == "" {
			target = string(skip.Agent)
		}
		line := fmt.Sprintf("  skip [%s] %s: %s", skip.Gate, target, skip.Reason)
		fmt.Fprintln(w, truncate80(line, 80))
	}
}

func formatRouteHopsText(w io.Writer, hops []route.Hop) {
	for _, hop := range hops {
		r := hop.Route
		line := fmt.Sprintf("  %d. [%s] %s  wire=%s runner=%s surface=%s",
			hop.N, hop.Role, r.ID(), r.Wire, r.Runner, r.Surface)
		fmt.Fprintln(w, truncate80(line, 80))
		if hop.Reason != "" {
			fmt.Fprintf(w, "     reason: %s\n", truncate80(hop.Reason, 64))
		}
	}
}

func runGatewayProxy(ctx context.Context, proxy ProxyController, args []string, streams IO) int {
	fs := flag.NewFlagSet("gateway proxy", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var serve, status, start, stop, restart, ifChanged, secret bool
	var addr, clientToken, profile string
	fs.BoolVar(&serve, "serve", false, "run loopback proxy listener")
	fs.StringVar(&addr, "addr", defaultProxyAddr, "loopback listen address")
	fs.BoolVar(&status, "status", false, "check proxy daemon status")
	fs.BoolVar(&start, "start", false, "start the proxy daemon unless it is already running")
	fs.BoolVar(&stop, "stop", false, "stop running proxy daemon")
	fs.BoolVar(&restart, "restart", false, "restart running proxy daemon")
	fs.BoolVar(&ifChanged, "if-changed", false, "only restart when configuration changed")
	fs.StringVar(&clientToken, "client-token", "", "mint a short-lived proxy token for a named client")
	fs.StringVar(&profile, "profile", "", "scope --client-token to this profile")
	fs.BoolVar(&secret, "secret", false, "print the raw token (with --client-token)")

	pos, code := parseFlags(fs, args, streams, subUsage(fs, ""))
	if code != -1 {
		return code
	}
	if len(pos) > 0 || countTrue(serve, status, start, stop, restart, clientToken != "") > 1 || (ifChanged && !restart) {
		paintUsage(streams.Err, subUsage(fs, ""))
		return ExitUsage
	}
	if clientToken != "" {
		return runGatewayClientToken(ctx, clientToken, profile, secret, streams)
	}
	if proxy == nil {
		fmt.Fprintln(streams.Err, "claude-code gateway proxy: proxy daemon not wired yet")
		return ExitRuntime
	}
	return execGatewayProxy(ctx, proxy, proxyAction{serve, start, stop, restart, ifChanged}, addr, streams)
}

// proxyAction is the one mode flag given to `gateway proxy`; none means status.
type proxyAction struct{ serve, start, stop, restart, ifChanged bool }

func execGatewayProxy(ctx context.Context, proxy ProxyController, a proxyAction, addr string, streams IO) int {
	var out string
	var err error
	switch {
	case a.serve:
		err = proxy.Serve(ctx, strings.TrimSpace(addr))
	case a.start:
		out, err = proxy.Start(ctx)
	case a.stop:
		err = proxy.Stop(ctx)
		out = "stopped"
	case a.restart:
		out, err = proxy.Restart(ctx, a.ifChanged)
	default:
		out, err = proxy.Status(ctx)
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code gateway proxy: %v\n", err)
		return ExitRuntime
	}
	writeLine(streams.Out, out)
	return ExitOK
}

func countTrue(vals ...bool) int {
	n := 0
	for _, v := range vals {
		if v {
			n++
		}
	}
	return n
}
