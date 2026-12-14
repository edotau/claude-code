// Package gateway holds the provider-facing verbs: gateway, the proxy daemon, the launchers, databricks and vault.
package gateway

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/classify"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/provider/routing/slots"
	"github.com/edotau/claude-code/internal/provider/routing/table"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/verb"
)

const DefaultProxyAddr = "127.0.0.1:18765"

// vaultLockTimeout gives concurrent dispatch and proxy processes ample headroom past brief token-mint writes.
const vaultLockTimeout = 10 * time.Second

// ProxyController decouples the CLI gateway verb from the loopback proxy daemon lifecycle.
type ProxyController interface {
	Serve(ctx context.Context, addr string) error
	Status(ctx context.Context) (string, error)
	Start(ctx context.Context) (string, error)
	Stop(ctx context.Context) error
	Restart(ctx context.Context, ifChanged bool) (string, error)
	Autostart(ctx context.Context) (string, error)
}

// NewGatewayVerb returns the top-level "gateway" verb for route resolution and proxy lifecycle control.
func NewGatewayVerb(proxy ProxyController) verb.Verb {
	return verb.Verb{
		Name:    "gateway",
		Summary: "resolve explainable model routes and control the loopback proxy",
		Run: func(ctx context.Context, args []string, streams verb.IO) int {
			return runGateway(ctx, proxy, args, streams)
		},
	}
}

var gatewayValueFlags = []string{
	"provider", "profile", "account", "auth", "model", "runner", "tier", "effort",
	"pool", "fallback", "surface", "task", "format", "addr", "vault", "agent", "client-token",
	"pid", "label", "modules", "endpoint",
}

func runGateway(ctx context.Context, proxy ProxyController, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, gatewaySpec(proxy))
}

func gatewaySpec(proxy ProxyController) verb.Spec {
	return verb.Spec{
		Name:       "gateway",
		Synopsis:   []string{"[flags]", "<subcommand> [flags]", "<subcommand> -h"},
		ValueFlags: gatewayValueFlags,
		Commands: []verb.Command{
			{Name: "proxy", Group: "PROXY", Summary: "serve, stop, restart or report the loopback model proxy", Run: func(ctx context.Context, a []string, s verb.IO) int { return runGatewayProxy(ctx, proxy, a, s) }},
			{Name: "training", Group: "PROXY", Summary: "hold, release, wrap or inspect local training reroute", Run: runGatewayTraining},
			{Name: "jev", Group: "PROXY", Summary: "enable, disable or inspect machine-local System One opt-in", Run: runGatewayJev},
			{Name: "models", Group: "ROUTES", Summary: "list each login's served models, one row per provider, profile and model", Run: runGatewayModels},
			{Name: "probe", Group: "ROUTES", Summary: "call one model once on its ai-gateway and serving cells, side by side", Run: runGatewayProbe},
			{Name: "ultra-rotate", Group: "ROUTES", Summary: "pick the next even Ultra Claude / Databricks / Orchestrator model", Run: runGatewayUltraRotate},
			{Name: "resolve", Group: "ROUTES", Args: "<agent>", Summary: "resolve an explainable route plan for an agent", Run: runGatewayResolve},
		},
		Notes:    []string{"Bare, resolves the route for --agent, then prints the proxy status."},
		Fallback: func(ctx context.Context, a []string, s verb.IO) int { return runGatewayDefault(ctx, proxy, a, s) },
		Bare:     true,
	}
}

type ResolveFlags struct {
	Provider             string
	Profile              string
	Account              string
	Auth                 string
	Surface              route.Surface
	OAuth                bool
	APIKey               bool
	Model                string
	Runner               string
	Tier                 string
	Effort               string
	Pool                 string
	Fallback             string
	Task                 string
	Session              string // sticks a named model to one of its equally good logins (pick.Input.Session)
	Format               string
	VaultPath            string
	Direct               bool
	Batch                bool // a dispatched call: widening never lands on a subscription-billed profile
	noSub                bool // set by PlanOrWiden on its widening steps only
	widen                bool // Provider is a launch's or session's own, not a caller's ask: an unserved model may leave it
	keepProviderProfiles bool // loads every profile of Provider while preserving asked=Profile
	verbose              bool
}

func (rf *ResolveFlags) normalize() error {
	rf.Model = string(route.ModelID(rf.Model).Normalize())
	rf.Account = route.Account(rf.Account).Normalize()
	if rf.OAuth && rf.APIKey {
		return fmt.Errorf("--oauth and --apikey are mutually exclusive")
	}
	want := ""
	switch {
	case rf.OAuth:
		want = string(route.AuthModeOAuth)
	case rf.APIKey:
		want = string(route.AuthModeAPIKey)
	}
	if want != "" {
		if rf.Auth != "" && !strings.EqualFold(rf.Auth, want) {
			return fmt.Errorf("--auth %q conflicts with --%s", rf.Auth, want)
		}
		rf.Auth = want
	}
	rf.Auth = strings.ToLower(strings.TrimSpace(rf.Auth))
	if rf.Auth != "" && !route.AuthMode(rf.Auth).Valid() {
		return fmt.Errorf("invalid --auth %q (want oauth|apikey|cli|key|pat|m2m|none)", rf.Auth)
	}
	return nil
}

func runGatewayResolve(ctx context.Context, args []string, streams verb.IO) int {
	var rf ResolveFlags
	fs := newResolveFlagSet("gateway resolve", &rf)
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<agent>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || (rf.Format != "text" && rf.Format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "<agent>"))
		return verb.ExitUsage
	}
	if err := rf.normalize(); err != nil {
		fmt.Fprintf(streams.Err, "claude-code gateway resolve: %v\n", err)
		return verb.ExitUsage
	}
	plan, planErr := PlanOrWiden(ctx, route.AgentID(pos[0]), rf)
	return renderRoutePlan(streams, plan, planErr, rf.Format, rf.verbose)
}

// gatewayView is the bare-gateway JSON shape: the resolved plan plus the proxy daemon status line.
type gatewayView struct {
	Route route.RoutePlan `json:"route"`
	Proxy string          `json:"proxy"`
}

// runGatewayDefault is bare `gateway [--agent A]`: resolve the route (agent claude by default) then show the proxy.
func runGatewayDefault(ctx context.Context, proxy ProxyController, args []string, streams verb.IO) int {
	var rf ResolveFlags
	fs := newResolveFlagSet("gateway", &rf)
	agent := fs.String("agent", string(route.AgentClaude), "agent whose route is resolved")
	pos, code := verb.ParseFlags(fs, args, streams, gatewaySpec(proxy).WithFlags(fs).Help)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "gateway", pos, rf.Format); code != -1 {
		return code
	}
	if err := rf.normalize(); err != nil {
		fmt.Fprintf(streams.Err, "claude-code gateway: %v\n", err)
		return verb.ExitUsage
	}
	plan, planErr := PlanOrWiden(ctx, route.AgentID(*agent), rf)
	exit := verb.ExitOK
	if planErr != nil || len(plan.Hops) == 0 {
		exit = verb.ExitRuntime
	}
	status := gatewayProxyLine(ctx, proxy)
	if rf.Format == "json" {
		if code := verb.WriteJSONExit(streams, gatewayView{Route: plan, Proxy: status}); code != verb.ExitOK {
			return code
		}
		return exit
	}
	formatRouteSummaryText(streams.Out, plan)
	verb.WriteLine(streams.Out, textx.Truncate(status, 80))
	return exit
}

// formatRouteSummaryText keeps hops but folds skips into one count so the proxy line stays on screen.
func formatRouteSummaryText(w io.Writer, plan route.RoutePlan) {
	agent := plan.Request.Overlay.Agent
	fmt.Fprintf(w, "agent: %s  hops: %d  skipped: %d\n", agent, len(plan.Hops), len(plan.Skipped))
	if plan.Reason != "" {
		fmt.Fprintf(w, "reason: %s\n", textx.Truncate(plan.Reason, 70))
	}
	FormatRouteHopsText(w, plan.Hops)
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

func newResolveFlagSet(name string, rf *ResolveFlags) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&rf.Provider, "provider", "", "target provider ID")
	fs.StringVar(&rf.Profile, "profile", "", "target profile ID")
	fs.StringVar(&rf.Account, "account", "", "target account handle (e.g. @edotau)")
	fs.StringVar(&rf.Auth, "auth", "", "target auth mode (oauth|apikey|cli|key|pat|m2m|none)")
	fs.BoolVar(&rf.OAuth, "oauth", false, "select user/subscription OAuth profiles (cli|oauth)")
	fs.BoolVar(&rf.APIKey, "apikey", false, "select API-key/PAT profiles (key|pat)")
	fs.StringVar(&rf.Model, "model", "", "plain model ID or alias")
	fs.StringVar(&rf.Runner, "runner", "", "execution runner (cli|pi|serve|sdk|http|auto)")
	fs.StringVar(&rf.Tier, "tier", "", "routing tier (fast|standard|deep|frontier)")
	fs.StringVar(&rf.Effort, "effort", "", "reasoning effort (minimal|low|medium|high|xhigh)")
	fs.StringVar(&rf.Pool, "pool", "", "routing pool (auto|claude|native|hybrid|databricks|ai-gateway|manual)")
	fs.StringVar(&rf.Fallback, "fallback", "", "fallback mode (none|pin|pool|agents|all)")
	fs.StringVar((*string)(&rf.Surface), "surface", "", "endpoint surface (serving|gateway|direct|proxy|cli)")
	fs.StringVar(&rf.Task, "task", "", "task prompt text for tier classification")
	fs.StringVar(&rf.Format, "format", "text", "output format (text|json)")
	fs.StringVar(&rf.VaultPath, "vault", "", "vault database path")
	fs.BoolVar(&rf.Direct, "direct", false, "require direct credential exposure")
	fs.BoolVar(&rf.verbose, "verbose", false, "list every skipped candidate route")
	return fs
}

// loadPickOverlays reads the vault's overlays; only a missing vault file falls back to the shipped tables.
func loadPickOverlays(ctx context.Context, vaultPath string) (*registry.Registry, *models.Catalog, *table.Table, error) {
	snap, err := loadOverlaySnapshot(ctx, vaultPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read vault overlays: %w", err)
	}
	return snap.reg, snap.cat, snap.tbl, nil
}

func LoadPickInput(ctx context.Context, agent string, rf ResolveFlags) (pick.Input, error) {
	if err := rf.normalize(); err != nil {
		return pick.Input{}, err
	}
	now := time.Now().UTC()
	reg, cat, tbl, err := loadPickOverlays(ctx, rf.VaultPath)
	if err != nil {
		return pick.Input{}, err
	}
	rf.Provider = inferPickProvider(reg, rf)
	rf.Model = resolveProviderModelAlias(reg, cat, rf)
	training := activeTrainingSummary()
	var classifiedTier route.Tier
	if training == "" && rf.Tier == "" && rf.Model == "" && strings.TrimSpace(rf.Task) != "" {
		classifiedTier = classifyTaskTier(ctx, tbl, "", rf.Task)
	}
	provStateDir := filepath.Join(paths.StateDir(), "providers")
	qt, _ := quota.NewTracker(filepath.Join(provStateDir, "quota.json"))
	sm, _ := slots.NewManager(provStateDir, slots.DefaultPerLoginCap)
	filter := inventoryFilterFor(agent, rf)
	filter.fallbacks = recordFallbacks(tbl, route.AgentID(agent))
	refreshGitHubServed(ctx, rf.VaultPath, reg, filter, provStateDir, now)
	refreshAnthropicServed(ctx, rf.VaultPath, reg, filter, provStateDir, now)
	if training == "" {
		refreshMagnitudeServed(ctx, reg, filter, provStateDir, now)
	}
	inv, err := buildGatewayInventory(ctx, rf.VaultPath, reg, cat, provStateDir, now, filter)
	if err != nil {
		return pick.Input{}, err
	}

	return pick.Input{
		Overlay:        overlayFromFlags(agent, rf),
		ClassifiedTier: classifiedTier,
		Session:        rf.Session,
		Task:           rf.Task,
		Inventory:      inv,
		Catalog:        cat,
		Table:          tbl,
		Quota:          qt,
		Slots:          sm,
		Training:       training,
		Now:            now,
	}, nil
}

// jevClassifyTimeout matches jev.DefaultTimeout (1500ms) while keeping gateway.go within the 25-import cap.
const jevClassifyTimeout = 1500 * time.Millisecond

// classifyTaskTier routes non-empty tasks through System One when "jev" is configured, failing open to semantic/fast.
func classifyTaskTier(ctx context.Context, tbl *table.Table, endpoint, task string) route.Tier {
	if tbl == nil || !slices.Contains(tbl.Classifier(), "jev") || strings.TrimSpace(task) == "" {
		return ""
	}
	if strings.TrimSpace(endpoint) == "" {
		var ok bool
		if endpoint, ok = jevRoutingEndpoint(); !ok {
			return ""
		}
	}
	jc, err := classify.NewJevClientWithTimeout(endpoint, jevClassifyTimeout)
	if err != nil {
		return ""
	}
	return classify.NewClassifier(jc).WithSemantic(classify.OpenSemanticTable(paths.StateDir())).Classify(ctx, task).Tier
}

func overlayFromFlags(agent string, rf ResolveFlags) route.Overlay {
	return route.Overlay{
		Agent:    route.AgentID(agent),
		Provider: route.ProviderID(rf.Provider),
		Profile:  route.ProfileID(rf.Profile),
		Account:  rf.Account,
		Auth:     route.AuthMode(rf.Auth),
		Surface:  rf.Surface,
		Model:    route.ModelID(rf.Model),
		Runner:   route.Runner(rf.Runner),
		Tier:     route.Tier(rf.Tier),
		Effort:   route.Effort(rf.Effort),
		Pool:     route.Pool(rf.Pool),
		Fallback: route.FallbackMode(rf.Fallback),
		Direct:   rf.Direct,
	}
}

// githubListTimeout bounds one /models fetch so an unreachable API costs a plan at most this long.
const githubListTimeout = 5 * time.Second

// spelled is false for a listing cached before the provider's own spelling was kept: it is fetched again once.
func spelled(listed []reach.ServedModel) bool {
	return !slices.ContainsFunc(listed, func(m reach.ServedModel) bool { return m.Served == "" })
}

func LoadProviderRegistry(store *vault.Store) (*registry.Registry, error) {
	reg, err := registry.LoadFromVault(assets.ProviderDefaults(), store)
	if err == nil {
		return reg, nil
	}
	return registry.LoadFromVault(nil, store)
}

func LoadModelCatalog(store *vault.Store) (*models.Catalog, error) {
	if store != nil {
		if raw, ok, err := store.GetOverlay("models"); err == nil && ok {
			if cat, err := models.LoadJSON(raw); err == nil {
				return cat, nil
			}
		}
	}
	if cat, err := models.LoadJSON(assets.ModelDefaults()); err == nil {
		return cat, nil
	}
	if cat, err := models.LoadJSON(assets.RoutingDefaults()); err == nil {
		return cat, nil
	}
	return models.NewCatalog(defaultModelRowsWithExtra())
}

func defaultModelRows() []models.ModelMeta {
	return []models.ModelMeta{
		{ID: "claude-fable-5-2", Family: "claude", Tier: route.TierFrontier, Wire: route.WireAnthropic, Reasoning: true, Thinking: route.ThinkingAdaptiveOnly},
		{ID: "claude-opus-5-5", Family: "claude", Tier: route.TierDeep, Wire: route.WireAnthropic, Reasoning: true, Thinking: route.ThinkingAdaptiveOnly, Aliases: []string{"claude-opus5-5", "opus5-5", "opus-5-5"}},
		{ID: "claude-sonnet-5-5", Family: "claude", Tier: route.TierStandard, Wire: route.WireAnthropic, Reasoning: true, Thinking: route.ThinkingAdaptiveOnly, Aliases: []string{"claude-sonnet5-5", "sonnet5-5", "sonnet-5-5"}},
		{ID: "claude-haiku-5-5", Family: "claude", Tier: route.TierFast, Wire: route.WireAnthropic, Reasoning: true, Thinking: route.ThinkingAdaptive, Aliases: []string{"claude-haiku5-5", "haiku5-5", "haiku-5-5"}},
		{ID: "claude-opus-5", Family: "claude", Wire: route.WireAnthropic, Thinking: route.ThinkingAdaptive},
		{ID: "claude-sonnet-5", Family: "claude", Wire: route.WireAnthropic, Thinking: route.ThinkingAdaptive},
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
		{ID: "grok-4-7", Family: "grok", Tier: route.TierStandard, Wire: route.WireOpenAI, MaxOutput: 524288},
		{ID: "llama-4-maverick", Family: "llama", Wire: route.WireOpenAI, MaxOutput: 8192, SchemaDrop: []string{"pattern", "format", "uniqueItems", "propertyNames", "minProperties", "maxProperties", "patternProperties"}},
		{ID: "meta-llama-3-1-8b-instruct", Family: "llama", Wire: route.WireOpenAI, MaxOutput: 8192, SchemaDrop: []string{"pattern", "format"}},
		{ID: "meta-llama-3-3-70b-instruct", Family: "llama", Wire: route.WireOpenAI, MaxOutput: 8192, SchemaDrop: []string{"pattern", "format"}},
		{ID: "qwen3-next-80b-a3b-instruct", Family: "qwen", Wire: route.WireOpenAI, Reasoning: true, MaxOutput: 10000, SchemaDrop: []string{"pattern", "format", "uniqueItems", "propertyNames", "minProperties", "maxProperties", "patternProperties"}},
		{ID: "qwen35-122b-a10b", Family: "qwen", Tier: route.TierStandard, Wire: route.WireOpenAI, Reasoning: true, MaxOutput: 25000, ContentParts: true},
		{ID: "amazon-ergo-1-0", Family: "amazon", Tier: route.TierStandard, Wire: route.WireResponses, ContextWindow: 1000000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "claude-fable-5-1-pre-efs-zdr", Family: "claude", Tier: route.TierFrontier, Wire: route.WireAnthropic, ContextWindow: 1000000, MaxOutput: 128000, Reasoning: true, Thinking: route.ThinkingAdaptiveOnly},
		{ID: "claude-fable-5-2-pre-efs-zdr", Family: "claude", Tier: route.TierFrontier, Wire: route.WireAnthropic, ContextWindow: 1000000, MaxOutput: 128000, Reasoning: true, Thinking: route.ThinkingAdaptiveOnly},
		{ID: "deepseek-v4-1-flash-1017", Family: "deepseek", Tier: route.TierFast, Wire: route.WireOpenAI, ContextWindow: 131072, MaxOutput: 65536, Reasoning: true},
		{ID: "gemini-4-carbon", Family: "gemini", Tier: route.TierFrontier, Wire: route.WireGemini, ContextWindow: 1048576, MaxOutput: 65536, Reasoning: true, Thinking: route.ThinkingLevel, Aliases: []string{"carrbon"}},
		{ID: "gemini-4-hydrogen", Family: "gemini", Tier: route.TierStandard, Wire: route.WireGemini, ContextWindow: 1048576, MaxOutput: 65536, Reasoning: true, Thinking: route.ThinkingLevel, ContentParts: true},
		{ID: "gemini-4-neon", Family: "gemini", Tier: route.TierDeep, Wire: route.WireGemini, ContextWindow: 1048576, MaxOutput: 65536, Reasoning: true, Thinking: route.ThinkingLevel},
		{ID: "gpt-6-1-terra", Family: "gpt", Tier: route.TierStandard, Wire: route.WireResponses, ContextWindow: 1050000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-6-2-astra", Family: "gpt", Tier: route.TierFrontier, Wire: route.WireResponses, ContextWindow: 1050000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "gpt-6-2-sol", Family: "gpt", Tier: route.TierDeep, Wire: route.WireResponses, ContextWindow: 1050000, MaxOutput: 128000, Reasoning: true, MinEffort: route.EffortLow},
		{ID: "kimi-k3-1-pro", Family: "kimi", Tier: route.TierDeep, Wire: route.WireOpenAI, ContextWindow: 1048576, MaxOutput: 131072, Reasoning: true},
		{ID: "kimi-k3-1-pro-fast", Family: "kimi", Tier: route.TierFast, Wire: route.WireOpenAI, ContextWindow: 1048576, MaxOutput: 131072, Reasoning: true},
	}
}

func defaultModelRowsWithExtra() []models.ModelMeta {
	return append(defaultModelRows(), extraDatabricksModelRows()...)
}

func LoadRoutingTable(store *vault.Store) (*table.Table, error) {
	tbl, err := baseRoutingTable(store)
	if err != nil || store == nil {
		return tbl, err
	}
	// configure agents writes agent-records; an unreadable or invalid record leaves the table's own pins.
	if rec, err := LoadAgentRecords(store); err == nil && len(rec.Agents) > 0 {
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

// shippedRunnerDefaults: an overlay inherits missing runner_defaults, agent_pools, and shipped pool tier lists.
func shippedRunnerDefaults(tbl *table.Table) *table.Table {
	shipped, err := table.LoadJSON(assets.RoutingDefaults())
	if err != nil {
		return tbl
	}
	if tbl.RunnerDefaults() == nil {
		if next, err := tbl.WithRunnerDefaults(shipped.RunnerDefaults()); err == nil {
			tbl = next
		}
	}
	if tbl.Pools().IsZero() {
		if next, err := tbl.WithPools(shipped.Pools()); err == nil {
			tbl = next
		}
	}
	return tbl.WithMissingPoolTiers(shipped)
}

// HoldLoginSlot counts one running dispatch against login until release, so the next plan picks a less loaded login.
func HoldLoginSlot(login route.LoginID) (release func()) {
	sm := slots.OpenLazy(filepath.Join(paths.StateDir(), "providers"), slots.DefaultPerLoginCap)
	slot, err := sm.Acquire(slots.Slot{Login: login})
	if err != nil {
		return func() {} // without the slot file the leaf still runs; only the spread is lost
	}
	return func() { _ = sm.Release(slot.ID) }
}

// loginInFlight returns the current live slot count for login across running dispatches and proxy calls.
func loginInFlight(login route.LoginID) int {
	if !login.Valid() {
		return 0
	}
	sm, err := slots.NewManager(filepath.Join(paths.StateDir(), "providers"), slots.DefaultPerLoginCap)
	if err != nil {
		return 0
	}
	return sm.InFlight(login)
}

// PoolTopologyFor is ResolvePoolTopology over the vault at vaultPath (the default one when empty), so a routing
// overlay's agent_pools reaches every caller the daemon's own pools read it for.
func PoolTopologyFor(ctx context.Context, vaultPath, profile string) (*route.PoolTopology, error) {
	store, err := OpenVaultReadOnly(ctx, vaultPath)
	if err != nil {
		return ResolvePoolTopology(nil, profile) // no vault: the shipped pools
	}
	defer func() { _ = store.Close() }()
	return ResolvePoolTopology(store, profile)
}

// ResolvePoolTopology returns the named agent pool topology (the default when profile is blank), else the shipped one.
func ResolvePoolTopology(store *vault.Store, profile string) (*route.PoolTopology, error) {
	profile = strings.TrimSpace(profile)
	tbl, _ := LoadRoutingTable(store)
	shipped, _ := table.LoadJSON(assets.RoutingDefaults())
	for _, t := range []*table.Table{tbl, shipped} {
		if topo, ok := t.PoolTopology(profile); ok && topo.Valid() {
			return &topo, nil
		}
	}
	if profile != "" {
		return nil, fmt.Errorf("pool profile %q not found", profile)
	}
	return nil, nil
}

func defaultRoutingTable() (*table.Table, error) {
	doc := map[string]any{
		"schema": 1,
		"pool":   "auto",
		"pins": map[string]any{
			"claude":   map[string]any{"agent": "claude", "provider": "anthropic", "profile": "ultra", "model": "claude-sonnet-5-5", "runner": "cli", "effort": "high"},
			"codex":    map[string]any{"agent": "codex", "provider": "openai", "profile": "chatgpt", "model": "gpt-6-1-sol", "runner": "cli", "effort": "high"},
			"gemini":   map[string]any{"agent": "gemini", "provider": "google", "profile": "agy", "model": "gemini-4-argon", "runner": "cli", "effort": "high"},
			"copilot":  map[string]any{"agent": "copilot", "provider": "github", "model": "claude-sonnet-5-5", "runner": "sdk", "effort": "medium"},
			"opencode": map[string]any{"agent": "opencode", "provider": "anthropic", "model": "claude-sonnet-5-5", "runner": "cli", "effort": "medium"},
		},
		"tiers": map[string]any{
			"fast": map[string]any{"auto": []map[string]any{
				{"agent": "claude", "provider": "anthropic", "profile": "ultra", "model": "claude-haiku-5-5", "runner": "cli", "effort": "low"},
				{"agent": "gemini", "provider": "google", "profile": "agy", "model": "gemini-3-8-flash", "runner": "cli", "effort": "low"},
			}},
			"standard": map[string]any{"auto": []map[string]any{
				{"agent": "claude", "provider": "anthropic", "profile": "ultra", "model": "claude-sonnet-5-5", "runner": "cli", "effort": "medium"},
				{"agent": "codex", "provider": "openai", "profile": "chatgpt", "model": "gpt-6-1-sol", "runner": "cli", "effort": "medium"},
			}},
			"deep": map[string]any{"auto": []map[string]any{
				{"agent": "claude", "provider": "anthropic", "profile": "ultra", "model": "claude-opus-5-5", "runner": "cli", "effort": "high"},
				{"agent": "codex", "provider": "openai", "profile": "chatgpt", "model": "gpt-6-astra", "runner": "cli", "effort": "high"},
			}},
			"frontier": map[string]any{"auto": []map[string]any{
				{"agent": "claude", "provider": "anthropic", "profile": "ultra", "model": "claude-fable-5-2", "runner": "cli", "effort": "high"},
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
	pool     route.Pool
	model    route.ModelID
	account  string
	auth     route.AuthMode
	direct   bool
	noSub    bool            // drops subscription-billed profiles (a batch call's widening)
	asked    route.ProfileID // the profile the request names; it is reachable past its own agents and runners lists
	// fallbacks are agent-on-login pairs the routing record names as fallbacks; each is reachable like asked.
	fallbacks map[fallbackCell]bool
}

// fallbackCell is one agent on one login, as a routing-record fallback pin names it.
type fallbackCell struct {
	agent route.AgentID
	login route.LoginID
}

// recordFallbacks lists the agent-on-login pairs the routing record names as the agent's fallbacks.
func recordFallbacks(tbl *table.Table, agent route.AgentID) map[fallbackCell]bool {
	out := map[fallbackCell]bool{}
	for _, pin := range tbl.Fallbacks(agent) {
		if pin.Provider != "" && pin.Profile != "" {
			out[fallbackCell{agent: pin.Agent, login: pin.Provider.Login(pin.Profile)}] = true
		}
	}
	return out
}

func inventoryFilterFor(agent string, rf ResolveFlags) inventoryFilter {
	f := inventoryFilter{
		asked:   route.ProfileID(rf.Profile),
		pool:    route.Pool(rf.Pool),
		model:   route.ModelID(rf.Model),
		account: route.Account(rf.Account).Normalize(),
		auth:    route.AuthMode(rf.Auth),
		direct:  rf.Direct,
		noSub:   rf.noSub,
	}
	if rf.Fallback == "agents" || rf.Fallback == "all" {
		return f
	}
	if rf.Tier == "" && agent != "" {
		f.agent = route.AgentID(agent)
	}
	if rf.Fallback == "" || rf.Fallback == "none" {
		f.provider = route.ProviderID(rf.Provider)
		if !rf.keepProviderProfiles {
			f.profile = route.ProfileID(rf.Profile)
		}
	}
	return f
}

// reaches reports whether the filter keeps any cell of provider p.
func (f inventoryFilter) reaches(p route.ProviderID) bool {
	if f.provider != "" && f.provider != p &&
		(f.provider != route.ProviderAIGateway || p != route.ProviderDatabricks) {
		return false
	}
	return f.agent == "" || slices.Contains(agentsForProvider(p), f.agent)
}

func buildGatewayInventory(
	ctx context.Context, vaultPath string, reg *registry.Registry, cat *models.Catalog,
	provStateDir string, now time.Time, filter inventoryFilter,
) (reach.Inventory, error) {
	stateStore := inventory.NewStateStore(filepath.Join(provStateDir, "login-state.json"))
	logins, _ := stateStore.Load()
	if logins == nil {
		logins = map[route.LoginID]reach.LoginState{}
	}
	if err := markUnconfigured(ctx, vaultPath, reg, logins); err != nil {
		return reach.Inventory{}, err
	}
	snap, _ := loadOverlaySnapshot(ctx, vaultPath)
	maybeApplyAgyGeminiQuota(ctx, reg, cat, logins, now, filter)
	cache := inventory.NewServedCache(filepath.Join(provStateDir, "served-cache.json"), 0)
	served := make(map[route.LoginID][]reach.ServedModel)
	rows, _ := verifiedRows(ctx)
	verified := map[reach.CellID]bool{}
	if rows != nil {
		verified = verifiedForRegistry(reg, rows.cells)
	}
	var gw *gatewayGroup
	if filter.provider == "" || filter.provider == route.ProviderDatabricks || filter.provider == route.ProviderAIGateway {
		gw, _ = loadGatewayGroupFrom(reg, rows)
	}
	var gwModels []reach.ServedModel
	if filter.provider == "" || filter.provider == route.ProviderAIGateway {
		if entry, ok := cache.Entry(gatewayCacheKey); ok {
			gwModels = entry.Models
		}
	}
	var cells, gwCells []inventory.CellSpec
	for _, spec := range reg.AllProviders() {
		if spec.Disabled || !spec.ID.Valid() || !filter.reaches(spec.ID) {
			continue
		}
		cells, gwCells = appendProviderCells(
			cells, gwCells, logins, served, spec, reg.Accounts(spec.ID), cat, cache, now, filter, rows, verified, gw, gwModels,
		)
	}
	return finalizeGatewayInventory(now, logins, served, cells, gwCells, reg, snap, filter), nil
}

func finalizeGatewayInventory(
	now time.Time, logins map[route.LoginID]reach.LoginState, served map[route.LoginID][]reach.ServedModel,
	cells, gwCells []inventory.CellSpec, reg *registry.Registry, snap *overlaySnapshot, filter inventoryFilter,
) reach.Inventory {
	inv := inventory.Build(now, logins, served, cells)
	for i := range inv.Entries {
		if inv.Entries[i].Provider == route.ProviderDatabricks && inv.Entries[i].Surface == "" {
			inv.Entries[i].Surface = route.SurfaceServing
		}
	}
	if len(gwCells) > 0 {
		gwInv := inventory.Build(now, logins, nil, gwCells)
		for i := range gwInv.Entries {
			gwInv.Entries[i].Surface = route.SurfaceGateway
		}
		inv.Entries = append(inv.Entries, gwInv.Entries...)
		inv.Unavailable = append(inv.Unavailable, gwInv.Unavailable...)
	}
	inv.Entries = expandDatabricksPrincipals(inv.Entries, reg, snap, filter)
	return inv
}

func appendProviderCells(
	cells, gwCells []inventory.CellSpec, logins map[route.LoginID]reach.LoginState,
	served map[route.LoginID][]reach.ServedModel, spec registry.ProviderSpec, profiles []registry.ProfileSpec,
	cat *models.Catalog, cache *inventory.ServedCache, now time.Time, filter inventoryFilter,
	rows *reachRows, verified map[reach.CellID]bool, gw *gatewayGroup, gwModels []reach.ServedModel,
) ([]inventory.CellSpec, []inventory.CellSpec) {
	gatewayOnly := filter.provider == route.ProviderAIGateway && spec.ID == route.ProviderDatabricks
	for _, prof := range profiles {
		if !profileEligibleForInventory(spec, prof, filter) {
			continue
		}
		login := spec.ID.Login(prof.ID)
		stampLoginHost(logins, login, spec, prof)
		if list := profileServedModels(cache, spec.ID, prof.ID, login, now, gwModels, rows, verified); len(list) > 0 {
			served[login] = list
		}
		asked := filter.asked == prof.ID || filter.auth != "" || filter.account != ""
		if !gatewayOnly {
			modelIDs := modelsForProfile(spec, prof, served[login], cat)
			byWire := groupModelsByWireFor(spec, prof, modelIDs, served[login], cat)
			requireServed := len(served[login]) > 0 || spec.ID == route.ProviderMagnitude
			first := len(cells)
			for _, agent := range agentsForProvider(spec.ID) {
				if filter.agent != "" && agent != filter.agent {
					continue
				}
				named := asked || filter.fallbacks[fallbackCell{agent: agent, login: login}]
				cells = appendAgentCellsWith(cells, spec, prof, login, agent, byWire, cat, requireServed, named, filter.direct)
			}
			requireVerified(cells[first:], spec.ID, prof.ID, verified)
		}
		if spec.ID == route.ProviderDatabricks && prof.Surface != route.SurfaceGateway {
			if listing := gw.served(served[login], prof, verified); len(listing) > 0 {
				served[login] = listing
			}
			gwCells = gw.cells(gwCells, spec, prof, login, cat, filter, asked, verified)
		}
	}
	return cells, gwCells
}

func profileEligibleForInventory(spec registry.ProviderSpec, prof registry.ProfileSpec, filter inventoryFilter) bool {
	if prof.Disabled || (spec.ID == route.ProviderDatabricks && prof.Surface == route.SurfaceGateway) ||
		(filter.profile != "" && prof.ID != filter.profile) {
		return false
	}
	if !admitProfile(prof, filter) || (filter.noSub && subscriptionBilled(prof)) {
		return false
	}
	if filter.auth != "" && !profileMatchesAuthMode(spec, prof, filter.auth) {
		return false
	}
	return filter.account == "" || matchesAccount(prof, filter.account)
}

func profileServedModels(
	cache *inventory.ServedCache, provider route.ProviderID, profile route.ProfileID,
	login route.LoginID, now time.Time, gwModels []reach.ServedModel, rows *reachRows, verified map[reach.CellID]bool,
) []reach.ServedModel {
	if models, ok, _ := cache.Get(string(login), now); ok {
		return models
	}
	if provider == route.ProviderAIGateway {
		return aiGatewayProfileServedFrom(gwModels, rows, profile, verified)
	}
	return nil
}

// requireVerified limits Databricks and AI Gateway cells to models with an ok reach.db row for the profile.
func requireVerified(cells []inventory.CellSpec, p route.ProviderID, prof route.ProfileID, verified map[reach.CellID]bool) {
	if !p.IsDatabricksWorkspace() {
		return
	}
	for i := range cells {
		ok := map[route.ModelID]bool{}
		for _, m := range cells[i].Models {
			if p == route.ProviderAIGateway {
				ok[m] = isAIGatewayVerified(verified, prof, m)
			} else {
				id := reach.Cell{Provider: p, Profile: prof, Group: reach.GroupServing, Model: m}.ID()
				ok[m] = verified[id]
			}
		}
		cells[i].RequireVerified, cells[i].Verified = true, ok
	}
}

func matchesAccount(prof registry.ProfileSpec, want string) bool {
	if acct := route.Account(prof.Account).Normalize(); acct != "" && strings.EqualFold(acct, want) {
		return true
	}
	return strings.EqualFold(string(prof.ID), want)
}

func appendAgentCells(
	cells []inventory.CellSpec, spec registry.ProviderSpec, prof registry.ProfileSpec,
	login route.LoginID, agent route.AgentID, byWire []wireGroup, cat *models.Catalog, requireServed, asked bool,
) []inventory.CellSpec {
	return appendAgentCellsWith(cells, spec, prof, login, agent, byWire, cat, requireServed, asked, false)
}

// statusOnlyCLI reports whether a CLI profile verifies sign-in by command only and yields no reusable bearer token.
func statusOnlyCLI(spec registry.ProviderSpec, prof registry.ProfileSpec) bool {
	eff := spec.EffectiveAuth(prof)
	return eff.Kind == string(reach.AuthCLI) && len(eff.AuthCommand) > 0 &&
		eff.SecretRef == "" && prof.SecretName == "" && len(eff.AccountCommand) == 0
}

func appendAgentCellsWith(
	cells []inventory.CellSpec, spec registry.ProviderSpec, prof registry.ProfileSpec,
	login route.LoginID, agent route.AgentID, byWire []wireGroup, cat *models.Catalog, requireServed, asked, forceDirect bool,
) []inventory.CellSpec {
	cliOnly := statusOnlyCLI(spec, prof)
	if cliOnly && agent == route.AgentOpencode {
		return cells
	}
	for _, runner := range runnersFor(agent, spec.ID) {
		if cliOnly && runner == route.RunnerPi {
			continue
		}
		if prof.ManualOnly() && runner == route.RunnerServe {
			continue
		}
		if !asked && !prof.Takes(agent, runner) {
			continue
		}
		for _, wg := range byWire {
			if agent == route.AgentCodex && runner == route.RunnerCLI && spec.ID.IsDatabricksWorkspace() && wg.wire != route.WireResponses {
				continue
			}
			eligible := filterProfileModelsForAgent(spec, prof, agent, runner, wg.models, cat)
			if len(eligible) == 0 {
				continue
			}
			cells = append(cells, inventory.CellSpec{
				Agent: agent, Provider: spec.ID, Profile: prof.ID, Login: login,
				Wire: wg.wire, Runner: runner, Direct: directEligibleFor(spec, prof, agent, runner, wg.wire, forceDirect),
				Models: eligible, RequireServed: requireServed,
			})
		}
	}
	return cells
}

// directEligible is true when a direct-surface provider can be dialed without the proxy; pi on CLI-auth profiles
// (such as Anthropic subscription OAuth) routes via the proxy so the proxy attaches the required auth headers.
func directEligible(
	spec registry.ProviderSpec, prof registry.ProfileSpec, agent route.AgentID, runner route.Runner, wire route.Wire,
) bool {
	return directEligibleFor(spec, prof, agent, runner, wire, false)
}

// directEligibleFor bypasses AgentBinding.ViaProxy when the caller explicitly requested --direct.
func directEligibleFor(
	spec registry.ProviderSpec, prof registry.ProfileSpec, agent route.AgentID, runner route.Runner, wire route.Wire, forceDirect bool,
) bool {
	authKind := reach.AuthKind(spec.EffectiveAuth(prof).Kind)
	if authKind == "" {
		authKind = prof.Auth
	}
	effSurface := spec.EffectiveSurface(prof)
	if !forceDirect {
		if b, ok := spec.EffectiveAgentBinding(prof, agent); ok && b.ViaProxy != nil && *b.ViaProxy {
			return false
		}
		if effSurface != route.SurfaceDirect || !speaksWire(agent, runner, wire) {
			return false
		}
		return runner != route.RunnerPi || authKind != reach.AuthCLI
	}
	if spec.ID == route.ProviderGitHub && agent == route.AgentCopilot && runner == route.RunnerCLI {
		return true
	}
	directable := effSurface == route.SurfaceDirect || effSurface == route.SurfaceServing || effSurface == route.SurfaceGateway
	if !directable || !speaksWire(agent, runner, wire) {
		return false
	}
	return runner != route.RunnerPi || authKind != reach.AuthCLI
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
	case strings.HasPrefix(s, "gpt-5"), strings.HasPrefix(s, "gpt-6"), strings.HasPrefix(s, "amazon-ergo"),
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
			if !m.Ready || !m.Chat() || !ChatWireEligible(spec.ID, m.Wire) {
				continue
			}
			out = append(out, registry.CatalogModel(spec, m.ID))
		}
		return out
	}
	if spec.ID == route.ProviderMagnitude {
		return nil // local inference serves only models loaded by the running daemon
	}
	var out []route.ModelID
	for _, id := range cat.IDs() {
		meta, ok := cat.Lookup(id)
		if ok && (meta.Wire == spec.Wire || spec.ID.IsDatabricksWorkspace() || spec.ID == route.ProviderGitHub) {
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

func runnersFor(agent route.AgentID, _ route.ProviderID) []route.Runner {
	switch agent {
	case route.AgentCopilot:
		return []route.Runner{route.RunnerSDK, route.RunnerCLI, route.RunnerPi}
	case route.AgentOpencode:
		return []route.Runner{route.RunnerServe, route.RunnerCLI, route.RunnerPi}
	default:
		return []route.Runner{route.RunnerCLI, route.RunnerPi}
	}
}

// StampRoutePlan attaches uniform endpoint, auth, model-naming, and agent-binding specs to every hop.
func StampRoutePlan(reg *registry.Registry, plan *route.RoutePlan) {
	if reg == nil || plan == nil {
		return
	}
	for i := range plan.Hops {
		plan.Hops[i].Route = StampResolved(reg, plan.Hops[i].Route)
	}
}

// StampResolved attaches merged uniform provider/profile/agent specs onto r without changing its coordinates.
func StampResolved(reg *registry.Registry, r route.Resolved) route.Resolved {
	if reg == nil || r.Provider == "" || r.Profile == "" {
		return r
	}
	prov, prof, ok := reg.Profile(r.Provider, r.Profile)
	if !ok {
		return r
	}
	effProf := principalForAuth(prov, prof, reach.AuthKind(r.PrincipalAuth()))
	if r.Surface != route.SurfaceGateway && (!r.ViaProxy || prov.ID == route.ProviderAIGateway) {
		if surf := prov.EffectiveSurface(effProf); surf != "" {
			r.Surface = surf
		}
	}
	ep := prov.EffectiveEndpoint(effProf)
	if !ep.IsZero() {
		r.EndpointSpec = &ep
	}
	au := prov.EffectiveAuth(effProf)
	if !au.IsZero() {
		r.AuthSpec = &au
	}
	nm := prov.EffectiveModelNamingFor(effProf)
	if !nm.IsZero() {
		r.ModelNaming = &nm
	}
	if b, hasB := prov.EffectiveAgentBinding(effProf, r.Agent); hasB && !b.IsZero() {
		r.Binding = &b
	}
	r = stampGateway(reg, r, prov, effProf)
	if r.Served == "" || r.Served == r.Model || r.Served == "databricks-"+r.Model {
		r.Served = ""
		r.Served = route.ModelID(r.DisplayModel())
	}
	return r
}

func wireForProvider(spec registry.ProviderSpec) route.Wire {
	if spec.Wire.Valid() {
		return spec.Wire
	}
	return route.WireOpenAI
}

func renderRoutePlan(streams verb.IO, plan route.RoutePlan, planErr error, format string, verbose bool) int {
	if format == "json" {
		if code := verb.WriteJSONExit(streams, plan); code != verb.ExitOK {
			return code
		}
		if planErr != nil || len(plan.Hops) == 0 {
			return verb.ExitRuntime
		}
		return verb.ExitOK
	}
	formatRoutePlanText(streams.Out, plan, verbose)
	if planErr != nil || len(plan.Hops) == 0 {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func formatRoutePlanText(w io.Writer, plan route.RoutePlan, verbose bool) {
	req := plan.Request.Overlay
	fmt.Fprintf(w, "agent: %s  hops: %d  skipped: %d\n", req.Agent, len(plan.Hops), len(plan.Skipped))
	if plan.Reason != "" {
		fmt.Fprintf(w, "reason: %s\n", textx.Truncate(plan.Reason, 70))
	}
	FormatRouteHopsText(w, plan.Hops)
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
		fmt.Fprintln(w, textx.Truncate(line, 80))
	}
}

func FormatRouteHopsText(w io.Writer, hops []route.Hop) {
	for _, hop := range hops {
		r := hop.Route
		shown := r.Provider.Login(r.Profile).Route(r.Agent, route.ModelID(r.DisplayModel())) // the served id, not the catalog's
		line := fmt.Sprintf("  %d. [%s] %s  wire=%s runner=%s surface=%s",
			hop.N, hop.Role, shown, r.Wire, r.Runner, r.Surface)
		fmt.Fprintln(w, textx.Truncate(line, 80))
		if hop.Reason != "" {
			fmt.Fprintf(w, "     reason: %s\n", textx.Truncate(hop.Reason, 64))
		}
	}
}

func runGatewayProxy(ctx context.Context, proxy ProxyController, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("gateway proxy", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var serve, status, start, stop, restart, ifChanged, autostart, secret bool
	var addr, clientToken, profile, agentName string
	fs.BoolVar(&serve, "serve", false, "run loopback proxy listener")
	fs.StringVar(&addr, "addr", DefaultProxyAddr, "loopback listen address")
	fs.BoolVar(&status, "status", false, "check proxy daemon status")
	fs.BoolVar(&start, "start", false, "start the proxy daemon unless it is already running")
	fs.BoolVar(&stop, "stop", false, "stop running proxy daemon")
	fs.BoolVar(&restart, "restart", false, "restart running proxy daemon")
	fs.BoolVar(&ifChanged, "if-changed", false, "only restart when configuration changed")
	fs.BoolVar(&autostart, "autostart", false, "install the macOS LaunchAgent that runs the proxy in the login session")
	fs.StringVar(&clientToken, "client-token", "", "mint a short-lived proxy token for a named client")
	fs.StringVar(&profile, "profile", "", "scope --client-token to this profile")
	fs.StringVar(&agentName, "agent", "", "agent identity stamped on --client-token (default claude)")
	fs.BoolVar(&secret, "secret", false, "print the raw token (with --client-token)")

	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if len(pos) > 0 || countTrue(serve, status, start, stop, restart, autostart, clientToken != "") > 1 || (ifChanged && !restart) {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, ""))
		return verb.ExitUsage
	}
	if clientToken != "" {
		return runGatewayClientToken(ctx, clientToken, profile, agentName, secret, streams)
	}
	if proxy == nil {
		fmt.Fprintln(streams.Err, "claude-code gateway proxy: proxy daemon not wired yet")
		return verb.ExitRuntime
	}
	return execGatewayProxy(ctx, proxy, proxyAction{serve, start, stop, restart, ifChanged, autostart}, addr, streams)
}

// proxyAction is the one mode flag given to `gateway proxy`; none means status.
type proxyAction struct{ serve, start, stop, restart, ifChanged, autostart bool }

func execGatewayProxy(ctx context.Context, proxy ProxyController, a proxyAction, addr string, streams verb.IO) int {
	var out string
	var err error
	switch {
	case a.serve:
		applyNetworkEnv(ctx)
		err = proxy.Serve(ctx, strings.TrimSpace(addr))
	case a.start:
		out, err = proxy.Start(ctx)
	case a.stop:
		err = proxy.Stop(ctx)
		out = "stopped"
	case a.restart:
		out, err = proxy.Restart(ctx, a.ifChanged)
	case a.autostart:
		out, err = proxy.Autostart(ctx)
	default:
		out, err = proxy.Status(ctx)
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code gateway proxy: %v\n", err)
		return verb.ExitRuntime
	}
	verb.WriteLine(streams.Out, out)
	return verb.ExitOK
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

func LoadAgentRecords(store *vault.Store) (AgentRecords, error) {
	records := AgentRecords{Schema: 1, Agents: map[route.AgentID]table.Pin{}}
	if store == nil {
		return records, nil
	}
	raw, found, err := store.GetOverlay(AgentRecordsOverlay)
	if err != nil || !found {
		return records, err
	}
	if err := json.Unmarshal(raw, &records); err != nil {
		return records, fmt.Errorf("stored %s overlay: %w", AgentRecordsOverlay, err)
	}
	if records.Agents == nil {
		records.Agents = map[route.AgentID]table.Pin{}
	}
	return records, nil
}

// AgentRecords is the agent-records overlay document: one pin per agent.
type AgentRecords struct {
	Schema int                         `json:"schema"`
	Agents map[route.AgentID]table.Pin `json:"agents"`
}

// AgentRecordsOverlay is the vault overlay that holds per-agent routing and model pins.
const AgentRecordsOverlay = "agent-records"
