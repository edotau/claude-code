package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/routing/classify"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

// briefFlag collects one or more --brief paths; two or more run as a fan-out then consolidate.
type briefFlag []string

func (f *briefFlag) String() string { return strings.Join(*f, ",") }

func (f *briefFlag) Set(raw string) error {
	if s := strings.TrimSpace(raw); s != "" {
		*f = append(*f, s)
		return nil
	}
	return errors.New("empty --brief path")
}

// fanOutPreview is what --dry-run prints for a multi-brief dispatch.
type fanOutPreview struct {
	Mode   string             `json:"mode,omitempty"`
	Policy workflow.Policy    `json:"policy"`
	Slots  int                `json:"slots"`
	Base   string             `json:"base,omitempty"`
	Order  []ids.OrderKey     `json:"order,omitempty"`
	Leaves []fanOutLeafReview `json:"leaves"`
}

type fanOutLeafReview struct {
	Index  int             `json:"index"`
	Brief  subagents.Brief `json:"brief"`
	Plan   route.RoutePlan `json:"plan"`
	Render string          `json:"rendered,omitempty"`
}

// fanOutReport is the JSON/text result of a multi-brief dispatch.
type fanOutReport struct {
	Status        status.ResultStatus      `json:"status"`
	Policy        workflow.Policy          `json:"policy"`
	Base          string                   `json:"base,omitempty"`
	Output        subagents.Handback       `json:"output"`
	Leaves        []subagents.LeafOutcome  `json:"leaves"`
	Consolidation *subagents.Consolidation `json:"consolidation,omitempty"`
	Loop          *subagents.LoopOutcome   `json:"loop,omitempty"`
	CheckoutDrift []string                 `json:"checkout_drift,omitempty"`
	Delivery      *fanOutDelivery          `json:"delivery,omitempty"`
	Error         *subagents.DispatchError `json:"error,omitempty"`
}

func resolveMultiBriefMode(df dispatchFlags) string {
	if m := strings.TrimSpace(df.mode); m != "" {
		return m
	}
	if len(df.waves) > 0 {
		return "fan-out"
	}
	return goroutinesMode
}

func runMultiBriefDispatch(ctx context.Context, streams verb.IO, df dispatchFlags) int {
	policy, err := parseFanOutPolicy(df.policy)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
		return verb.ExitUsage
	}
	mode := resolveMultiBriefMode(df)
	if mode != "fan-out" && mode != goroutinesMode && mode != "tournament" && mode != loopMode {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: invalid --mode %q (want fan-out|goroutines|tournament|loop)\n", mode)
		return verb.ExitUsage
	}
	if err := checkModeFlags(df, mode); err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
		return verb.ExitUsage
	}
	provSlots, err := parseProviderSlots(df.providerSlots)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
		return verb.ExitUsage
	}
	workdir, err := resolveDispatchWorkdir(df.workdir)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	agentsDir := defaultAgentsDir(df.agentsDir)
	waveGroups, flat, err := loadMultiBriefGroups(df, agentsDir, workdir, streams)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
		return verb.ExitUsage
	}
	orderKeys, err := validateModeBriefs(mode, waveGroups, flat)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
		return verb.ExitUsage
	}
	repoRoot, base, beforeDirty, err := resolveFanOutBase(ctx, workdir, flat, streams.Err)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	df.slots = fanOutSlots(ctx, df.leafTier, provSlots)
	if df.dryRun {
		return renderFanOutDryRun(ctx, streams, df, mode, policy, base, orderKeys, flat)
	}
	return execMultiBrief(ctx, streams, df, mode, policy, provSlots, repoRoot, workdir, base, beforeDirty, waveGroups, flat)
}

func validateModeBriefs(mode string, waveGroups [][]subagents.Brief, flat []subagents.Brief) ([]ids.OrderKey, error) {
	if mode == goroutinesMode {
		orderKeys, err := workflow.ValidateGoroutineBriefs(flat)
		if err != nil {
			return nil, err
		}
		for i, b := range flat {
			if err := checkBriefOwns([]subagents.Brief{b}); err != nil {
				return nil, fmt.Errorf("brief %d: %w", i, err)
			}
		}
		return orderKeys, nil
	}
	if mode != "tournament" {
		for i, group := range waveGroups {
			if err := checkBriefOwns(group); err != nil {
				return nil, fmt.Errorf("wave %d: %w", i, err)
			}
		}
	}
	return nil, nil
}

func parseFanOutPolicy(raw string) (workflow.Policy, error) {
	switch p := workflow.Policy(strings.TrimSpace(raw)); p {
	case "", workflow.FailFast:
		return workflow.FailFast, nil
	case workflow.CollectAll:
		return workflow.CollectAll, nil
	case workflow.BestEffort:
		return workflow.BestEffort, nil
	default:
		return "", fmt.Errorf("invalid --policy %q (want fail-fast|collect-all|best-effort)", raw)
	}
}

func parseProviderSlots(raw string) (map[string]int, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	out := map[string]int{}
	for pair := range strings.SplitSeq(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		v = strings.TrimSpace(v)
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); !ok || strings.TrimSpace(k) == "" || err != nil || n <= 0 || fmt.Sprintf("%d", n) != v {
			return nil, fmt.Errorf("invalid --provider-slots entry %q (want provider=N)", pair)
		}
		out[strings.TrimSpace(k)] = n
	}
	return out, nil
}

func defaultAgentsDir(dir string) string {
	return cmp.Or(strings.TrimSpace(dir), filepath.Join(paths.ConfigDir(), "agents"))
}

// applySubtree puts a --runner pi dispatch on its pool tier before roster defaults and route planning.
func applySubtree(ctx context.Context, df *dispatchFlags) error {
	rf := &df.rf
	ask := route.Overlay{
		Agent: route.AgentID(df.agent), Provider: route.ProviderID(rf.Provider), Profile: route.ProfileID(rf.Profile),
		Model: route.ModelID(rf.Model), Runner: route.Runner(strings.ToLower(strings.TrimSpace(rf.Runner))),
		Tier: route.Tier(rf.Tier), Effort: route.Effort(rf.Effort), Pool: route.Pool(rf.Pool),
		Fallback: route.FallbackMode(rf.Fallback), Surface: rf.Surface,
	}
	if strings.EqualFold(string(ask.Agent), "auto") {
		ask.Agent = ""
	}
	sub, ok, err := ChooseSubtree(ctx, SubtreeAsk{
		Route: ask, Parent: ids.DispatchID(strings.TrimSpace(df.parent)), Vault: rf.VaultPath, Tools: df.tools,
		Multi: isMultiBriefDispatch(*df), Splits: strings.TrimSpace(df.mode) != "", Resume: df.session != "" || df.takeover != "",
	})
	if err != nil || !ok {
		return err
	}
	df.subtree = sub
	ov := sub.Overlay(ask)
	rf.TierProvider = ask.Provider == "" && ov.Provider != ""
	df.agent, df.agentType = string(ov.Agent), sub.rosterLabel(df.agentType)
	if sub.Role == route.PoolRoleLeaf {
		df.leafTier = sub.Tier
	}
	rf.Provider, rf.Profile, rf.Model, rf.Runner = string(ov.Provider), string(ov.Profile), string(ov.Model), string(ov.Runner)
	rf.Tier, rf.Effort, rf.Pool, rf.Fallback = string(ov.Tier), string(ov.Effort), string(ov.Pool), string(ov.Fallback)
	rf.Surface = ov.Surface
	addTierAbilities(df, sub.Tier, ov.Runner)
	return nil
}

// addTierAbilities asks for each tier capability the caller did not already ask for.
func addTierAbilities(df *dispatchFlags, tier route.TierPoolSpec, runner route.Runner) {
	for _, plan := range workflow.ParseTierAbilities(tier.Capabilities).AbilityPlans(runner) {
		if slices.ContainsFunc(df.abilities, func(a abilityAsk) bool { return a.Ability == plan.Ability }) {
			continue
		}
		via := subagents.ViaHarness
		if plan.Ability == subagents.AbilityCodeMode && runner != route.RunnerPi {
			via = subagents.ViaNative
		}
		df.abilities = append(slices.Clip(df.abilities), abilityAsk{Ability: plan.Ability, Via: via})
	}
}

func applyDispatchRoster(df *dispatchFlags, errw io.Writer) {
	explicitAuto := strings.EqualFold(strings.TrimSpace(df.agent), "auto")
	if explicitAuto {
		df.agent = ""
	}
	if df.agent == "" && df.agentType == "" && df.role == "" && df.subtree.Role == "" && strings.TrimSpace(df.rf.Task) != "" {
		applyJevAgentSelect(df, explicitAuto, errw)
	}
	if entry := rosterEntry(*df, defaultAgentsDir(df.agentsDir)); entry != nil {
		df.agentType = strings.TrimSpace(entry.Name)
		if df.agent == "" {
			if ag := route.AgentID(strings.ToLower(strings.TrimSpace(entry.Name))); ag.Valid() {
				df.agent = string(ag)
			}
		}
		if df.rf.Model == "" && entry.Model != "" && !entry.OmitClaudeMd && !strings.EqualFold(strings.TrimSpace(entry.Model), "inherit") {
			df.rf.Model = entry.Model
		}
		if df.rf.Provider == "" && entry.Provider != "" {
			df.rf.Provider = entry.Provider
		}
		if df.rf.Pool == "" && entry.Pool != "" {
			df.rf.Pool = entry.Pool
		}
	}
	df.agent = cmp.Or(strings.TrimSpace(df.agent), string(route.AgentClaude))
}

// applyJevAgentSelect runs semantic gating then opt-in System One agent_select, failing open to the default agent.
func applyJevAgentSelect(df *dispatchFlags, explicitAuto bool, errw io.Writer) {
	stateDir := paths.StateDir()
	req := classify.AgentRequest{
		Prompt:    df.rf.Task,
		Role:      df.role,
		Table:     classify.OpenSemanticTable(stateDir),
		AgentsDir: filepath.Join(paths.ConfigDir(), "agents"),
	}
	ep, active, _ := proc.JevGuard(stateDir, "agent-routing")
	if !active && !explicitAuto {
		return
	}
	if v, ok := classify.ClassifyAgentSemantic(req); ok {
		df.agentType, df.agent = v.AgentType, string(v.Agent)
		if errw != nil {
			fmt.Fprintf(errw, "claude-code agents dispatch: semantic agent_select -> %s (cos=%.2f)\n", v.AgentType, v.TopProb)
		}
		return
	}
	if !active {
		if _, held := proc.ActiveTrainingHold(proc.TrainingHoldPath(stateDir)); held {
			return
		}
		if opt, ok := proc.ReadJevOptIn(stateDir); ok && opt.Endpoint != "" {
			ep = opt.Endpoint
		}
	}
	req.Table = nil
	v, err := classify.ClassifyAgent(context.Background(), ep, classify.DefaultAgentTimeout, req)
	if err != nil || !v.Accepted {
		return
	}
	df.agentType = v.AgentType
	df.agent = string(v.Agent)
	if errw != nil {
		fmt.Fprintf(errw, "claude-code agents dispatch: jev agent_select -> %s (p=%.2f)\n", v.AgentType, v.TopProb)
	}
}

func loadMultiBriefGroups(df dispatchFlags, agentsDir, workdir string, streams verb.IO) ([][]subagents.Brief, []subagents.Brief, error) {
	roster := rosterEntry(df, agentsDir)
	if len(df.waves) > 0 {
		groups := make([][]subagents.Brief, len(df.waves))
		var flat []subagents.Brief
		for i, raw := range df.waves {
			var pathsList []string
			for p := range strings.SplitSeq(raw, ",") {
				if s := strings.TrimSpace(p); s != "" {
					pathsList = append(pathsList, s)
				}
			}
			g, err := loadBriefs(pathsList, workdir, streams)
			if err != nil {
				return nil, nil, err
			}
			applyRosterGroup(agentsDir, roster, df.agentType, g)
			if err := fitHTTPBriefs(df.rf.Runner, g); err != nil {
				return nil, nil, err
			}
			groups[i] = g
			flat = append(flat, g...)
		}
		return groups, flat, nil
	}
	g, err := loadBriefs(df.briefs, workdir, streams)
	if err != nil {
		return nil, nil, err
	}
	applyRosterGroup(agentsDir, roster, df.agentType, g)
	if err := fitHTTPBriefs(df.rf.Runner, g); err != nil {
		return nil, nil, err
	}
	return [][]subagents.Brief{g}, g, nil
}

// fitHTTPBriefs propagates --runner http onto unset brief routes and rejects owned write paths http cannot edit.
func fitHTTPBriefs(flagRunner string, briefs []subagents.Brief) error {
	flagHTTP := strings.EqualFold(strings.TrimSpace(flagRunner), string(route.RunnerHTTP))
	for i := range briefs {
		if briefs[i].Route.Runner == "" && flagHTTP {
			briefs[i].Route.Runner = route.RunnerHTTP
		}
		if briefs[i].Route.Runner == route.RunnerHTTP && !briefs[i].ReadOnly && len(briefs[i].Owns) > 0 {
			return fmt.Errorf("brief %d: http runner has no tools and cannot write owned paths", i)
		}
	}
	return nil
}

func briefWrites(b subagents.Brief) bool {
	return !b.ReadOnly && b.Route.Runner != route.RunnerHTTP
}

// rosterEntry is the roster row whose defaults fill the dispatch; a pool tier stands in for it.
func rosterEntry(df dispatchFlags, agentsDir string) *subagents.RosterEntry {
	if df.subtree.Role != "" {
		return nil
	}
	return lookupRosterRole(agentsDir, cmp.Or(strings.TrimSpace(df.agentType), strings.TrimSpace(df.role)))
}

func lookupRosterRole(agentsDir, role string) *subagents.RosterEntry {
	if strings.TrimSpace(role) == "" || strings.TrimSpace(agentsDir) == "" {
		return nil
	}
	entries, _ := skilldoc.LoadRoster(strings.TrimSpace(agentsDir))
	roster := subagents.Roster(entries)
	if entry, ok := roster.Lookup(role); ok {
		return &entry
	}
	if fb := roleRosterFallback(role); fb != "" {
		if entry, ok := roster.Lookup(fb); ok {
			return &entry
		}
	}
	return nil
}

// roleRosterFallback maps canonical BriefRole values onto the default roster agent when no <role>.md exists.
func roleRosterFallback(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "reviewer":
		return "codex"
	case "researcher":
		return "gemini"
	case "implementer":
		return "opencode"
	case "architect":
		return "Plan"
	case "author":
		return "claude"
	default:
		return ""
	}
}

func applyRosterGroup(agentsDir string, fallback *subagents.RosterEntry, flagAgentType string, briefs []subagents.Brief) {
	for i := range briefs {
		if bType := strings.TrimSpace(briefs[i].AgentType); bType != "" {
			if entry := lookupRosterRole(agentsDir, bType); entry != nil {
				entry.ApplyDefaults(&briefs[i])
			}
			continue
		}
		if fallback != nil {
			fallback.ApplyDefaults(&briefs[i])
			continue
		}
		if t := strings.TrimSpace(flagAgentType); t != "" {
			briefs[i].AgentType = t
		}
	}
}

func loadBriefs(pathsList []string, workdir string, streams verb.IO) ([]subagents.Brief, error) {
	briefs := make([]subagents.Brief, 0, len(pathsList))
	stdinUsed := false
	for _, p := range pathsList {
		if p == "-" {
			if stdinUsed {
				return nil, errors.New("--brief - may only be passed once")
			}
			stdinUsed = true
		}
		b, err := readBrief(p, streams.In)
		if err != nil {
			return nil, err
		}
		fillBriefRecall(&b, workdir, streams.Err)
		if _, err := b.Render(); err != nil {
			return nil, fmt.Errorf("--brief %s: %w", p, err)
		}
		briefs = append(briefs, b)
	}
	return briefs, nil
}

func checkBriefOwns(briefs []subagents.Brief) error {
	leaves := make([]lane.CollectLeaf, len(briefs))
	for i, b := range briefs {
		leaves[i] = lane.CollectLeaf{Index: i, ID: b.ID, Owns: b.Owns, ReadOnly: !briefWrites(b)}
	}
	return lane.CheckOwns(leaves)
}

func resolveFanOutBase(ctx context.Context, workdir string, briefs []subagents.Brief, errw io.Writer) (string, string, []string, error) {
	repoRoot, err := paths.RepoRoot(workdir)
	if err != nil {
		if anyWritable(briefs) {
			return "", "", nil, fmt.Errorf("multi-brief write dispatch requires a git checkout: %w", err)
		}
		return "", "", nil, nil
	}
	base := ""
	for _, b := range briefs {
		if s := strings.TrimSpace(b.Base); s != "" {
			base = s
			break
		}
	}
	if base == "" {
		if base, err = gitx.RevParse(ctx, repoRoot, "HEAD^{commit}"); err != nil {
			return "", "", nil, fmt.Errorf("resolve HEAD base: %w", err)
		}
	}
	for i := range briefs {
		if briefs[i].Base == "" && briefWrites(briefs[i]) {
			briefs[i].Base = base
		}
	}
	dirty, err := gitx.StatusPorcelain(ctx, repoRoot)
	if err == nil && len(dirty) > 0 {
		fmt.Fprintf(errw, "claude-code agents dispatch: checkout has %d uncommitted entries; leaves start from %s (notice only)\n",
			len(dirty), shortSHA(base))
	}
	return repoRoot, base, dirty, nil
}

func anyWritable(briefs []subagents.Brief) bool {
	for _, b := range briefs {
		if briefWrites(b) {
			return true
		}
	}
	return false
}

func renderFanOutDryRun(
	ctx context.Context, streams verb.IO, df dispatchFlags, mode string,
	policy workflow.Policy, base string, orderKeys []ids.OrderKey, briefs []subagents.Brief,
) int {
	prev := fanOutPreview{Policy: policy, Slots: df.slots, Base: base, Order: orderKeys, Leaves: make([]fanOutLeafReview, len(briefs))}
	if mode == goroutinesMode {
		prev.Mode = mode
	}
	code := verb.ExitOK
	for i, b := range briefs {
		plan, err := resolveBriefRoute(ctx, b, df)
		if err != nil || len(plan.Hops) == 0 {
			code = verb.ExitRuntime
			fmt.Fprintf(streams.Err, "claude-code agents dispatch: brief %d (%s) has no route: %s\n", i, b.Key, cmp.Or(errString(err), plan.Reason))
		}
		rendered, _ := b.Render()
		prev.Leaves[i] = fanOutLeafReview{Index: i, Brief: b, Plan: plan, Render: rendered}
	}
	if df.rf.Format == "json" {
		if jc := verb.WriteJSONExit(streams, prev); jc != verb.ExitOK {
			return jc
		}
		return code
	}
	if mode == goroutinesMode {
		orderStrs := make([]string, len(orderKeys))
		for i, k := range orderKeys {
			orderStrs[i] = string(k)
		}
		fmt.Fprintf(streams.Out, "goroutines: leaves=%d  policy=%s  base=%s  order=%s\n",
			len(briefs), policy, shortSHA(base), strings.Join(orderStrs, ","))
		for _, l := range prev.Leaves {
			key := cmp.Or(string(l.Brief.Key), fmt.Sprintf("node-%d", l.Index+1))
			formatDispatchRouteText(streams.Out, fmt.Sprintf("leaf %d (%s)", l.Index, key), l.Plan)
		}
		return code
	}
	fmt.Fprintf(streams.Out, "fan-out: leaves=%d  policy=%s  base=%s\n", len(briefs), policy, shortSHA(base))
	for _, l := range prev.Leaves {
		formatDispatchRouteText(streams.Out, fmt.Sprintf("leaf %d", l.Index), l.Plan)
	}
	return code
}

func execMultiBrief(
	ctx context.Context, streams verb.IO, df dispatchFlags, mode string, policy workflow.Policy,
	provSlots map[string]int, repoRoot, workdir, base string, beforeDirty []string,
	waveGroups [][]subagents.Brief, flat []subagents.Brief,
) int {
	reg, closeReg, err := NewDriverRegistry()
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	defer closeReg()
	mgr, err := newFanOutPool(repoRoot, len(flat), streams.Err)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	runner, err := workflow.New(workflow.Config{
		Mint:          func(agent route.AgentID) ids.DispatchID { return NewDispatchID(agent, time.Now()) },
		Slots:         df.slots,
		ProviderSlots: provSlots,
		Hooks:         selectFanOutHooks(df, streams),
		Launch:        labelPoolLaunch(mgr, fanOutLauncher(reg, df, workdir)),
		Lease:         mgr.Lease,
		Diff:          gitx.DiffSince,
		CheckOwns:     checkBriefOwns,
	})
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	preflightFanOut(ctx, df, mgr, base, waveGroups[0], flat, streams.Err)
	res, runErr := runPatternMode(ctx, runner, mgr, df, mode, policy, base, waveGroups, flat)
	report := fanOutReport{
		Status: res.Status, Policy: policy, Base: base, Output: res.Output,
		Leaves: res.Leaves, Consolidation: res.Consolidation, Loop: res.Loop, Error: res.Err,
		CheckoutDrift: checkoutDrift(ctx, repoRoot, beforeDirty),
	}
	if df.collector == "" {
		if report.Delivery, err = deliverFanOut(context.WithoutCancel(ctx), mgr, repoRoot, base, res.Status, res.Consolidation); err != nil {
			fmt.Fprintf(streams.Err, "claude-code agents dispatch: put the edits in the folder: %v\n", err)
		}
	}
	cleanupFanOutPool(context.WithoutCancel(ctx), mgr, streams.Err)
	return writeFanOutReport(streams, df.rf.Format, report, runErr)
}

func labelPoolLaunch(mgr *lane.Pool, launch workflow.LaunchFunc) workflow.LaunchFunc {
	return func(ctx context.Context, b subagents.Brief, dir string, schema []byte) (subagents.Completion, error) {
		mgr.Label(dir, string(b.ID))
		return launch(ctx, b, dir, schema)
	}
}

func rememberApplied(mgr *lane.Pool, report subagents.Consolidation) {
	for _, leaf := range report.Leaves {
		empty := leaf.Apply == status.ApplyEmpty && leaf.Status == status.ResultOK && leaf.Err == nil
		if leaf.Apply == status.ApplyApplied || empty {
			mgr.Accept(string(cmp.Or(leaf.Redispatch, leaf.ID)), empty)
		}
	}
}

func cleanupFanOutPool(ctx context.Context, mgr *lane.Pool, errw io.Writer) {
	if mgr == nil {
		return
	}
	if err := freePoolTrees(ctx, mgr); err != nil {
		fmt.Fprintf(errw, "pool cleanup: idle Pi workers not stopped: %v\n", err)
	}
	report, err := mgr.Cleanup(ctx, workflow.DefaultSlots+1, false)
	for _, skipped := range report.Skipped {
		fmt.Fprintf(errw, "pool cleanup: kept %s: %s\n", skipped.Path, skipped.Reason)
	}
	if report.Pruned != "" {
		fmt.Fprint(errw, report.Pruned)
	}
	if err != nil {
		fmt.Fprintf(errw, "pool cleanup: %v (notice only)\n", err)
	}
}

func runPatternMode(
	ctx context.Context, runner *workflow.Runner, mgr *lane.Pool, df dispatchFlags,
	mode string, policy workflow.Policy, base string,
	waveGroups [][]subagents.Brief, flat []subagents.Brief,
) (workflow.Result[subagents.Handback], error) {
	if mode == "tournament" {
		step, err := workflow.Tournament(runner, workflow.TournamentOptions[subagents.Handback]{}, leafHandbackSteps(runner, flat)...)
		if err != nil {
			return workflow.Result[subagents.Handback]{Status: status.ResultFailed}, err
		}
		return step.Run(ctx, workflow.Brief[subagents.Handback]{Base: base})
	}
	opts := workflow.Options[subagents.Handback]{
		Policy: policy, MinSuccess: df.minSuccess, Merge: mergeHandbacks, Timeout: df.fanOutTimeout,
	}
	if mode == goroutinesMode {
		return runGoroutinesMode(ctx, runner, mgr, df, opts, base, flat)
	}
	if anyWritable(flat) {
		opts.Consolidate = fanOutConsolidator(mgr, df.collector, base)
	}
	if len(waveGroups) == 1 {
		steps := leafHandbackSteps(runner, waveGroups[0])
		fan, err := workflow.FanOut(runner, opts, steps...)
		if err != nil {
			return workflow.Result[subagents.Handback]{Status: status.ResultFailed}, err
		}
		if mode == loopMode {
			fan = workflow.LoopWith(fan, dispatchLoopOptions(df))
		}
		return fan.Run(ctx, workflow.Brief[subagents.Handback]{Base: base})
	}
	waves := make([]workflow.Wave[subagents.Handback], len(waveGroups))
	for i, g := range waveGroups {
		waves[i] = workflow.Wave[subagents.Handback]{Name: fmt.Sprintf("wave-%d", i+1), Steps: leafHandbackSteps(runner, g)}
	}
	wstep, err := workflow.Waves(runner, workflow.WaveOptions[subagents.Handback]{FanOut: opts, NextBase: consolidatedTip}, waves...)
	if err != nil {
		return workflow.Result[subagents.Handback]{Status: status.ResultFailed}, err
	}
	return wstep.Run(ctx, workflow.Brief[subagents.Handback]{Base: base})
}

// Multi-brief --mode constants and default loop round bound.
const (
	goroutinesMode    = "goroutines"
	loopMode          = "loop"
	defaultLoopRounds = 3
)

// checkModeFlags reports incompatible flag combinations for --mode goroutines or --mode loop before launching briefs.
func checkModeFlags(df dispatchFlags, mode string) error {
	if mode == goroutinesMode {
		if len(df.waves) > 0 || len(df.briefs) == 0 {
			return errors.New("--mode goroutines takes one or more --brief and no --wave")
		}
		return nil
	}
	if mode != loopMode {
		return nil
	}
	if len(df.waves) > 0 || len(df.briefs) == 0 {
		return errors.New("--mode loop takes one or more --brief and no --wave")
	}
	if df.maxIter < 1 {
		return fmt.Errorf("--max-iter %d is below 1", df.maxIter)
	}
	if strings.TrimSpace(df.until) == "" {
		return nil
	}
	if _, err := skilldoc.ParseWhen(df.until); err != nil {
		return fmt.Errorf("--until %q: %w", df.until, err)
	}
	return nil
}

func runGoroutinesMode(
	ctx context.Context, runner *workflow.Runner, mgr *lane.Pool, df dispatchFlags,
	opts workflow.Options[subagents.Handback], base string, briefs []subagents.Brief,
) (workflow.Result[subagents.Handback], error) {
	nodes := make([]workflow.GoroutineNode[subagents.Handback], len(briefs))
	for i, b := range briefs {
		nodes[i] = workflow.GoroutineNode[subagents.Handback]{
			Key:   b.Key,
			After: b.After,
			Step:  workflow.Leaf[subagents.Handback, subagents.Handback](runner, b),
		}
	}
	poolOpts := workflow.GoroutinesPoolOptions[subagents.Handback]{FanOut: opts}
	var inc *incrementalConsolidator
	if anyWritable(briefs) {
		inc = newIncrementalConsolidator(mgr, df.collector, base)
		defer inc.close()
		poolOpts.Land = inc.land
		poolOpts.Finalize = inc.finalize
	}
	step, err := workflow.GoroutinesPool(runner, poolOpts, nodes...)
	if err != nil {
		return workflow.Result[subagents.Handback]{Status: status.ResultFailed}, err
	}
	return step.Run(ctx, workflow.Brief[subagents.Handback]{Base: base})
}

type incrementalConsolidator struct {
	mgr         *lane.Pool
	dir         string
	initialBase string
	release     func()
	landed      map[int]subagents.LeafOutcome
	applied     int
}

func newIncrementalConsolidator(mgr *lane.Pool, collectorDir, base string) *incrementalConsolidator {
	return &incrementalConsolidator{
		mgr:         mgr,
		dir:         collectorDir,
		initialBase: base,
		release:     func() {},
		landed:      map[int]subagents.LeafOutcome{},
	}
}

func (c *incrementalConsolidator) close() { c.release() }

func (c *incrementalConsolidator) ensureDir(ctx context.Context, startBase string) error {
	if c.dir != "" {
		if c.initialBase == "" {
			if rev, err := gitx.RevParse(ctx, c.dir, "HEAD^{commit}"); err == nil {
				c.initialBase = rev
			}
		}
		return nil
	}
	dir, release, err := c.mgr.Lease(ctx, cmp.Or(startBase, c.initialBase))
	if err != nil {
		return fmt.Errorf("lease collector: %w", err)
	}
	c.mgr.Label(dir, collectorLabel)
	c.dir, c.release = dir, release
	return nil
}

func (c *incrementalConsolidator) land(
	ctx context.Context, index int, part workflow.Part,
) (string, subagents.LeafOutcome, error) {
	if err := c.ensureDir(ctx, part.Brief.Base); err != nil {
		return "", part.Outcome, err
	}
	opts := lane.CollectOptions{
		Dir: c.dir,
		Redispatch: func(rctx context.Context, _ int, _ subagents.MergeConflict, newBase string) (lane.CollectLeaf, error) {
			p, err := part.Rerun(rctx, newBase)
			if err != nil {
				return lane.CollectLeaf{}, err
			}
			return partToCollectLeaf(index, p), nil
		},
	}
	rep, err := lane.Consolidate(ctx, opts, []lane.CollectLeaf{partToCollectLeaf(index, part)})
	rememberApplied(c.mgr, rep)
	out := part.Outcome
	if len(rep.Leaves) == 1 {
		out = rep.Leaves[0]
	}
	out.Index = index
	c.landed[index] = out
	if out.Apply == status.ApplyApplied {
		c.applied++
	}
	return rep.Tip, out, err
}

func (c *incrementalConsolidator) finalize(ctx context.Context, parts []workflow.Part) (subagents.Consolidation, error) {
	outcomes := make([]subagents.LeafOutcome, len(parts))
	for i, p := range parts {
		if out, ok := c.landed[i]; ok {
			outcomes[i] = out
			continue
		}
		o := p.Outcome
		o.Index = i
		if o.Apply == "" {
			o.Apply = status.ApplyEmpty
		}
		outcomes[i] = o
	}
	st := consolidationStatus(outcomes)
	if c.applied == 0 || c.dir == "" {
		return subagents.Consolidation{
			Schema: subagents.ConsolidationSchema, Status: st,
			Base: c.initialBase, Tip: c.initialBase, Leaves: outcomes,
		}, nil
	}
	gateRep, err := lane.Consolidate(ctx, treeGate(c.dir), nil)
	return subagents.Consolidation{
		Schema: subagents.ConsolidationSchema, Status: st,
		Base: c.initialBase, Tip: gateRep.Tip, Leaves: outcomes,
		Formatted: gateRep.Formatted, Gate: gateRep.Gate,
	}, err
}

func consolidationStatus(outs []subagents.LeafOutcome) status.ResultStatus {
	ok, applied := true, 0
	for _, out := range outs {
		if out.Apply == status.ApplyApplied {
			applied++
		}
		if out.Status != status.ResultOK || (out.Apply != status.ApplyApplied && out.Apply != status.ApplyEmpty) {
			ok = false
		}
	}
	switch {
	case ok:
		return status.ResultOK
	case applied == 0:
		return status.ResultFailed
	default:
		return status.ResultPartial
	}
}

// consolidatedTip returns the previous consolidation's tip, or empty before one exists.
func consolidatedTip(_ context.Context, _ int, prev workflow.Result[subagents.Handback]) (string, error) {
	if c := prev.Consolidation; c != nil {
		return c.Tip, nil
	}
	return "", nil
}

// collectorBase is the revision a round's patches were made against; fallback is the run's first base.
func collectorBase(parts []workflow.Part, fallback string) string {
	for _, p := range parts {
		if !p.Brief.ReadOnly && p.Brief.Base != "" {
			return p.Brief.Base
		}
	}
	return fallback
}

// dispatchLoopOptions turns the loop flags into the pattern's options; a round that wrote hands its tip to the next.
func dispatchLoopOptions(df dispatchFlags) workflow.LoopOptions[subagents.Handback] {
	opts := workflow.LoopOptions[subagents.Handback]{Bound: df.maxIter, Timeout: df.loopTimeout, NextBase: consolidatedTip}
	until, err := skilldoc.ParseWhen(df.until)
	hasUntil := err == nil && strings.TrimSpace(df.until) != ""
	opts.Until = func(round int, res workflow.Result[subagents.Handback]) (bool, error) {
		if res.Output.Done || !hasUntil {
			return res.Output.Done, nil
		}
		return until.Eval(handbackScope(round, res.Output))
	}
	return opts
}

// handbackScope is what --until reads: the round's hand-back fields a When can compare, and the round number.
func handbackScope(round int, h subagents.Handback) skilldoc.MapScope {
	return skilldoc.MapScope{
		"round": round, "status": string(h.Status), "done": h.Done, "summary": h.Summary,
		"unfixed_count": len(h.Unfixed), "files_count": len(h.Files),
	}
}

// stepTail hands a leaf the hand-back of the round or wave before it, and tells a looped leaf how the loop ends.
func stepTail(input json.RawMessage, looped bool) string {
	tail := ""
	if looped {
		tail = "\nThis brief runs in a loop: it is sent again with your hand-back until you set done to true in it.\n"
	}
	var prev subagents.Handback
	if json.Unmarshal(input, &prev) != nil || (prev.Status == "" && prev.Summary == "") {
		return tail
	}
	return tail + "\n" + subagents.PreviousHandback + "; continue from it:\n" + string(input) + "\n"
}

func leafHandbackSteps(runner *workflow.Runner, briefs []subagents.Brief) []workflow.Step[subagents.Handback, subagents.Handback] {
	steps := make([]workflow.Step[subagents.Handback, subagents.Handback], len(briefs))
	for i, b := range briefs {
		steps[i] = workflow.Leaf[subagents.Handback, subagents.Handback](runner, b)
	}
	return steps
}

func newFanOutPool(repoRoot string, count int, errw io.Writer) (*lane.Pool, error) {
	if repoRoot == "" {
		return nil, nil
	}
	return lane.NewPool(repoRoot, lane.PoolOptions{Slots: max(workflow.DefaultSlots+1, count+1), HoldReleased: true, Notices: errw})
}

func fanOutLauncher(reg *drivers.Registry, df dispatchFlags, fallbackDir string) workflow.LaunchFunc {
	leaf := df.leafTier.AgentType != ""
	parent := idsOrEnv(df.parent)
	cached := completedParentLeaves(parent, parent != "")
	spreader := newLeafSpreader(df.leafTier.AgentType == "" || df.leafTier.SpreadProfiles)
	return func(ctx context.Context, b subagents.Brief, workdir string, schema []byte) (subagents.Completion, error) {
		prompt, err := b.Render()
		if err != nil {
			return subagents.Completion{}, err
		}
		prompt += stepTail(b.Input, strings.TrimSpace(df.mode) == loopMode)
		dir := cmp.Or(workdir, fallbackDir)
		tKey := leafTaskKey(cmp.Or(string(b.ID), b.Goal), prompt, dir)
		if d, ok := cached[tKey]; ok {
			return completionFromDispatch(d), nil
		}
		plan, release, err := spreader.plan(func() (route.RoutePlan, error) {
			scoped := df
			scoped.workdir = dir
			return resolveBriefRoute(ctx, b, scoped)
		})
		defer release()
		if err != nil || len(plan.Hops) == 0 {
			return subagents.Completion{}, fmt.Errorf("no route: %s", cmp.Or(plan.Reason, errString(err)))
		}
		preview := bindAbilities(ctx, reg, plan, df)
		tools := df.tools && b.Route.Runner != route.RunnerHTTP &&
			(len(plan.Hops) == 0 || plan.Hops[0].Route.Runner != route.RunnerHTTP)
		res, runErr := RunDispatch(ctx, reg, DispatchRun{
			Plan: plan, abilities: preview.Abilities, Workdir: dir, Prompt: prompt,
			AgentType: b.AgentType, agentsDir: df.agentsDir, Role: b.Role, Owns: b.Owns,
			parent: parent, dispatchID: b.ID, taskKey: tKey,
			subtree: Subtree{Role: route.PoolRoleLeaf, Worker: df.subtree.Worker},
			timeout: cmp.Or(b.Budget.Deadline, df.timeout), maxTurns: cmp.Or(b.Budget.MaxTurns, df.maxTurns), Tools: tools,
			ReadOnly: df.readOnly, OutputSchema: schema, retries: leafRetries(leaf, df.retries, plan.Request.Overlay.Fallback), slotHeld: true,
		})
		if runErr != nil && res.Completion.Status == "" {
			return res.Completion, runErr
		}
		return res.Completion, nil
	}
}

func resolveBriefRoute(ctx context.Context, b subagents.Brief, df dispatchFlags) (route.RoutePlan, error) {
	rf := df.rf
	rf.LocalTier = true
	rf.Affinity = nil
	if df.workdir != "" {
		rf.Affinity = &gateway.RunnerAffinity{Workdir: df.workdir, Tools: df.tools}
	}
	callerNamed := b.Route.Agent != "" || strings.TrimSpace(b.AgentType) != "" || hasCallerAgent(df)
	agent := cmp.Or(string(b.Route.Agent), df.agent, string(route.AgentClaude))
	rf.TierProvider = rf.TierProvider && b.Route.Provider == ""
	rf.Provider = cmp.Or(string(b.Route.Provider), rf.Provider)
	rf.Profile = cmp.Or(string(b.Route.Profile), rf.Profile)
	rf.Model = cmp.Or(string(b.Route.Model), rf.Model)
	rf.Runner = cmp.Or(string(b.Route.Runner), rf.Runner)
	rf.Tier = cmp.Or(string(b.Route.Tier), rf.Tier)
	rf.Effort = cmp.Or(string(b.Route.Effort), rf.Effort)
	rf.Pool = cmp.Or(string(b.Route.Pool), rf.Pool)
	rf.Fallback = cmp.Or(string(b.Route.Fallback), rf.Fallback)
	rf.Surface = cmp.Or(b.Route.Surface, rf.Surface)
	rf.Task = b.Goal
	rf.Batch = true
	rf = gateway.LeafBilling(ctx, route.AgentID(agent), rf, time.Now())
	plan, err := gateway.PlanDispatch(ctx, route.AgentID(agent), gateway.WithProfileProvider(ctx, rf))
	if !callerNamed && strings.EqualFold(strings.TrimSpace(rf.Runner), string(route.RunnerPi)) && (err != nil || len(plan.Hops) == 0) {
		ocRF := gateway.LeafBilling(ctx, route.AgentOpencode, rf, time.Now())
		if ocPlan, ocErr := gateway.PlanDispatch(ctx, route.AgentOpencode, gateway.WithProfileProvider(ctx, ocRF)); len(ocPlan.Hops) > 0 {
			return ocPlan, ocErr
		}
	}
	return plan, err
}

func fanOutConsolidator(mgr *lane.Pool, collectorDir, base string) func(context.Context, []workflow.Part) (subagents.Consolidation, error) {
	return func(ctx context.Context, parts []workflow.Part) (subagents.Consolidation, error) {
		dir := collectorDir
		release := func() {}
		if dir == "" {
			var err error
			if dir, release, err = mgr.Lease(ctx, collectorBase(parts, base)); err != nil {
				return subagents.Consolidation{}, fmt.Errorf("lease collector: %w", err)
			}
			mgr.Label(dir, collectorLabel)
		}
		defer release()
		leaves := partsToCollectLeaves(parts)
		opts := treeGate(dir)
		opts.Redispatch = func(rctx context.Context, index int, _ subagents.MergeConflict, newBase string) (lane.CollectLeaf, error) {
			p, err := parts[index].Rerun(rctx, newBase)
			if err != nil {
				return lane.CollectLeaf{}, err
			}
			return partToCollectLeaf(index, p), nil
		}
		report, err := lane.Consolidate(ctx, opts, leaves)
		rememberApplied(mgr, report)
		return report, err
	}
}

func partsToCollectLeaves(parts []workflow.Part) []lane.CollectLeaf {
	leaves := make([]lane.CollectLeaf, len(parts))
	for i, p := range parts {
		leaves[i] = partToCollectLeaf(i, p)
	}
	return leaves
}

func partToCollectLeaf(index int, p workflow.Part) lane.CollectLeaf {
	return lane.CollectLeaf{
		Index: index, ID: p.Outcome.ID, Owns: p.Brief.Owns, ReadOnly: p.Brief.ReadOnly,
		Base: p.Brief.Base, Patch: p.Patch, Status: p.Outcome.Status,
		Route: p.Outcome.Route, Usage: p.Outcome.Usage, Handback: p.Outcome.Handback, Err: p.Outcome.Err,
	}
}

func mergeHandbacks(a, b subagents.Handback) (subagents.Handback, error) {
	out := subagents.Handback{
		Status:  worseHandbackStatus(a.Status, b.Status),
		Summary: strings.TrimSpace(strings.Join(nonEmptyStrings(a.Summary, b.Summary), "\n")),
		Files:   appendUniqueStrings(a.Files, b.Files),
		Verify:  appendUniqueStrings(a.Verify, b.Verify),
		Unfixed: appendUniqueStrings(a.Unfixed, b.Unfixed),
		Done:    a.Done && b.Done,
		Changes: append(slices.Clone(a.Changes), b.Changes...),
	}
	if out.Unfixed == nil {
		out.Unfixed = []string{}
	}
	return out, nil
}

func worseHandbackStatus(a, b status.HandbackStatus) status.HandbackStatus {
	rank := func(s status.HandbackStatus) int {
		switch s {
		case status.HandbackBlocked:
			return 3
		case status.HandbackNeedsContext:
			return 2
		case status.HandbackWithConcerns:
			return 1
		default:
			return 0
		}
	}
	if rank(b) > rank(a) {
		return b
	}
	return cmp.Or(a, b, status.HandbackDone)
}

func writeFanOutReport(streams verb.IO, format string, report fanOutReport, runErr error) int {
	if runErr != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", runErr)
	}
	code := verb.ExitOK
	if runErr != nil || report.Status != status.ResultOK {
		code = verb.ExitRuntime
	}
	if format == "json" {
		if jc := verb.WriteJSONExit(streams, report); jc != verb.ExitOK {
			return jc
		}
		return code
	}
	fmt.Fprintf(streams.Out, "fan-out: status=%s  policy=%s  leaves=%d\n", report.Status, report.Policy, len(report.Leaves))
	if l := report.Loop; l != nil {
		fmt.Fprintf(streams.Out, "loop: exit=%s  rounds=%d\n", l.Exit, l.Rounds)
	}
	if c := report.Consolidation; c != nil {
		fmt.Fprintf(streams.Out, "consolidation: status=%s  base=%s  tip=%s\n", c.Status, shortSHA(c.Base), shortSHA(c.Tip))
		for _, l := range c.Leaves {
			fmt.Fprintf(streams.Out, "  [%d] %s  status=%s  apply=%s\n", l.Index, l.ID, l.Status, l.Apply)
		}
	}
	writeDelivery(streams.Out, report.Base, report.Delivery)
	if len(report.CheckoutDrift) > 0 {
		fmt.Fprintf(streams.Err, "notice: checkout changed outside leased worktrees (%d entries)\n", len(report.CheckoutDrift))
	}
	return code
}

func checkoutDrift(ctx context.Context, repoRoot string, before []string) []string {
	if repoRoot == "" {
		return nil
	}
	after, err := gitx.StatusPorcelain(ctx, repoRoot)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{}, len(before))
	for _, line := range before {
		seen[line] = struct{}{}
	}
	var drift []string
	for _, line := range after {
		if _, ok := seen[line]; !ok {
			drift = append(drift, line)
		}
	}
	return drift
}

func idsOrEnv(parent string) ids.DispatchID {
	return ids.DispatchID(cmp.Or(strings.TrimSpace(parent), strings.TrimSpace(os.Getenv(DispatchIDEnv))))
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return cmp.Or(sha, "-")
}

func errString(err error) string {
	if err == nil {
		return "no hop"
	}
	return err.Error()
}

func nonEmptyStrings(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func appendUniqueStrings(a, b []string) []string {
	out := slices.Clone(a)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
