// Package agents holds the agents verb: dispatch, its jobs and views, coordination messages, peers and devices.
package agents

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/driver/claude"
	"github.com/edotau/claude-code/internal/driver/codex"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/driver/pi"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/verb"
)

// dispatchStampLayout is the UTC stamp of ids.DispatchID ("<stamp>-<agent>").
const dispatchStampLayout = "20060102T150405.000"

// NewVerb returns the "agents" verb; sync runs `agents sync`, tools are the verbs it also runs as subcommands.
func NewVerb(sync verb.Handler, tools ...verb.Verb) verb.Verb {
	return verb.Verb{
		Name:    "agents",
		Summary: "list abilities, inspect the dispatch tree, dispatch a task",
		Run: func(ctx context.Context, args []string, streams verb.IO) int {
			return runAgents(ctx, args, streams, sync, tools)
		},
	}
}

// NewDispatchVerbs returns top-level "ask" and "dispatch" shorthands forwarding to `agents dispatch`.
func NewDispatchVerbs() []verb.Verb {
	return []verb.Verb{
		{Name: "ask", Summary: "resolve a route, bind abilities and run a task", Run: runAgentsDispatch},
		{Name: "dispatch", Summary: "resolve a route, bind abilities and run a task", Run: runAgentsDispatch},
	}
}

var agentsValueFlags = []string{
	"agent", "agent-type", "agents-dir", "provider", "profile", "model", "runner", "tier", "effort", "pool", "fallback", "surface",
	"scan-gate", "ability", "format", "dir", "workdir", "timeout", "max-turns", "retries", "role", "brief", "policy", "collector",
	"role", "brief", "context", "wave", "mode", "policy", "min-success", "provider-slots", "collector",
	"parent", "session", "takeover", "vault",
	"dispatch-id", "from", "type", "to", "text", "limit", "last", "poll",
	"kind", "holder", "agent-id", "subject", "log", "actor", "status", "owner",
	"servers", "call", "store", "load", "swarm", "close", "summary",
	"scope", "conflict", "plugin-name", "rollback",
}

func runAgents(ctx context.Context, args []string, streams verb.IO, sync verb.Handler, tools []verb.Verb) int {
	if peer, rest := splitPeerFlag(args); peer != "" && len(rest) > 0 {
		return runAgentsPeer(ctx, rest[0], peer, rest[1:], streams)
	}
	spec := agentsSpec()
	// sync links skills with the install verb's steps, so it lives beside that verb and is passed in.
	spec.Commands = append(spec.Commands, verb.Command{Name: "sync", Group: "SETUP", Summary: "link skills into ~/.agents/skills; sync agent hook files", Run: sync})
	for _, t := range tools {
		run := t.Run
		if t.Spec != nil {
			run = func(ctx context.Context, a []string, s verb.IO) int {
				return verb.Dispatch(ctx, a, s, t.Spec().Under("agents"))
			}
		}
		spec.Commands = append(spec.Commands, verb.Command{Name: t.Name, Group: "TOOLS", Summary: t.Summary, Run: run})
	}
	return verb.Dispatch(ctx, args, streams, spec)
}

func agentsSpec() verb.Spec {
	return verb.Spec{
		Name:       "agents",
		ValueFlags: agentsValueFlags,
		Commands: []verb.Command{
			{Name: "asks", Group: "ACTIONS", Summary: "post, resolve or list owner asks", Run: runCoordAsks},
			{Name: "claims", Group: "ACTIONS", Summary: "add, remove or list advisory file, order and lane claims", Run: runCoordClaims},
			{Name: "failures", Group: "ACTIONS", Summary: "report, claim, close or list shared failures", Run: runCoordFailures},
			{Name: "chatroom", Group: "ACTIONS", Summary: "send (@to|#room text), watch history, or serve --mcp", Run: runChatroom},
			{Name: "msg", Unlisted: true, Run: runCoordMsg},
			{Name: "cancel", Group: "DISPATCH", Summary: "signal running dispatches to stop", Run: runAgentsCancel},
			{Name: "dispatch", Group: "DISPATCH", Summary: "resolve a route, bind abilities and run a task", Run: runAgentsDispatch, Alias: "ask"},
			{Name: "result", Group: "DISPATCH", Summary: "print a dispatch's record and streamed output", Run: runAgentsResult},
			{Name: "steer", Group: "DISPATCH", Summary: "steer or interrupt a live held dispatch over its socket", Run: runAgentsSteer},
			{Name: "tail", Group: "DISPATCH", Summary: "stream a dispatch's typed events log", Run: runAgentsTail},
			{Name: "wait", Group: "DISPATCH", Summary: "wait for dispatches to finish", Run: runAgentsWait},
			{Name: "abilities", Group: "QUEUE", Summary: "list every agent's abilities and the harness implementations", Run: runAgentsAbilities},
			{Name: "contracts", Group: "QUEUE", Summary: "list or close dispatch file-ownership contracts", Run: runAgentsContracts},
			{Name: "dashboard", Group: "QUEUE", Summary: "live agents panels; --tree prints the dispatch tree alone", Run: runAgentsDashboard},
			{Name: "tree", Unlisted: true, Run: runAgentsTreeRoute},
			{Name: "status", Group: "QUEUE", Summary: "list dispatch records; --reap marks dead running ones", Run: runAgentsStatus},
			{Name: "trace", Group: "QUEUE", Summary: "render a span tree with durations and token totals", Run: runAgentsTrace},
			{Name: "codemode", Group: "SETUP", Summary: "show or pin CODEMODE, run a script (--exec), or serve MCP (--mcp)", Run: runAgentsCodemode},
			{Name: "copy", Group: "SETUP", Args: "[<from>:<to>]", Summary: "copy MCP servers, skills, commands, subagents and rules between agents", Run: RunCopy, Alias: "migrate"},
		},
		Flags: []verb.HelpRow{
			{Name: "--format", Summary: "output format: text or json"},
			{Name: "--peer", Summary: "run dashboard --tree, status, wait, msg or dispatch on a paired remote host"},
		},
	}
}

// DriverRegistry aliases drivers.Registry so cli callers can pass it without duplicating driver wiring.
type DriverRegistry = drivers.Registry

// NewDriverRegistry wires all six drivers explicitly; the closer stops the opencode pool.
func NewDriverRegistry() (*drivers.Registry, func(), error) {
	oc := opencode.New(gateway.VendorBin("opencode"), opencode.Options{
		Provider: gateway.OpencodeProvider,
		Leases:   gateway.DaemonLeaseClient(context.Background()),
	})
	closeReg := func() { _ = oc.Close() }
	list := []subagents.Driver{
		claude.New(gateway.VendorBin("claude")),
		codex.New(gateway.VendorBin("codex")),
		copilot.NewDriver(gateway.VendorBin("copilot")),
		gemini.New(gateway.VendorBin(launch.VendorBin(route.AgentGemini))),
		oc,
	}
	piBin := gateway.VendorBin(gateway.PiBinName)
	piPool := gateway.DaemonPiPoolRun(context.Background())
	piSteer := gateway.DaemonPiPoolSteer(context.Background())
	piIPC, closeIPC := newPiIPCHandlers(gateway.PiHookBin())
	closeReg = func() {
		closeIPC()
		_ = oc.Close()
	}
	piFacts := gateway.ColdPiFacts()
	for _, agent := range []route.AgentID{
		route.AgentClaude, route.AgentCodex, route.AgentCopilot, route.AgentGemini, route.AgentOpencode,
	} {
		d, err := pi.New(agent, piBin, pi.Options{KeyEnv: launch.DispatchTokenEnv, PoolRun: piPool, PoolSteer: piSteer,
			IPC: piIPC, Facts: piFacts, SessionDir: gateway.PiSessionDir(), Instructions: gateway.PiInstructionFiles(),
			HookBin: gateway.PiHookBin()})
		if err != nil {
			closeReg()
			return nil, nil, err
		}
		list = append(list, d)
	}
	reg, err := drivers.New(list...)
	if err != nil {
		closeReg()
		return nil, nil, err
	}
	return reg, closeReg, nil
}

type abilityCell struct {
	Ability    subagents.Ability `json:"ability"`
	Native     bool              `json:"native"`
	Switch     *subagents.Switch `json:"switch,omitempty"`
	DirectOnly bool              `json:"direct_only"`
	Runners    []route.Runner    `json:"runners"`
	Verified   bool              `json:"verified"`
}

type agentAbilities struct {
	Agent route.AgentID `json:"agent"`
	Rows  []abilityCell `json:"rows"`
}

type harnessAbility struct {
	Ability subagents.Ability `json:"ability"`
	Runners []route.Runner    `json:"runners"`
}

type abilitiesReport struct {
	Agents  []agentAbilities `json:"agents"`
	Harness []harnessAbility `json:"harness"`
}

var allAbilities = []subagents.Ability{
	subagents.AbilityFanOut, subagents.AbilityCodeMode, subagents.AbilityCodeOnly,
}

var allRunners = []route.Runner{
	route.RunnerCLI, route.RunnerPi, route.RunnerServe, route.RunnerSDK, route.RunnerHTTP,
}

func runAgentsAbilities(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents abilities", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code agents abilities [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents abilities", pos, *format); code != -1 {
		return code
	}
	reg, closeReg, err := NewDriverRegistry()
	if err != nil {
		return verb.FailRuntime(streams, "agents abilities", err)
	}
	defer closeReg()
	report := buildAbilitiesReport(reg)
	if *format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	formatAbilitiesText(streams.Out, report)
	return verb.ExitOK
}

// buildAbilitiesReport lists the five agents by three abilities plus the harness implementations (pi is a runner).
func buildAbilitiesReport(reg *drivers.Registry) abilitiesReport {
	listed := reg.Abilities()
	report := abilitiesReport{Agents: make([]agentAbilities, 0, len(listed))}
	for _, ar := range listed {
		entry := agentAbilities{Agent: ar.Agent}
		for _, ability := range allAbilities {
			entry.Rows = append(entry.Rows, abilityCells(ability, ar.Rows)...)
		}
		report.Agents = append(report.Agents, entry)
	}
	for _, ability := range allAbilities {
		h := harnessAbility{Ability: ability, Runners: []route.Runner{}}
		for _, runner := range allRunners {
			if reg.Bind(ability, subagents.ViaHarness, route.Resolved{Runner: runner}).Applied {
				h.Runners = append(h.Runners, runner)
			}
		}
		report.Harness = append(report.Harness, h)
	}
	return report
}

// abilityCells returns the agent's native rows for one ability, or one non-native row so the table stays full.
func abilityCells(ability subagents.Ability, rows []subagents.AbilityRow) []abilityCell {
	var out []abilityCell
	for _, row := range rows {
		if row.Ability != ability {
			continue
		}
		sw := row.Switch
		out = append(out, abilityCell{
			Ability: ability, Native: true, Switch: &sw, DirectOnly: row.DirectOnly,
			Runners: verb.NonNilSlice(row.Runners), Verified: row.Verified,
		})
	}
	if len(out) == 0 {
		out = append(out, abilityCell{Ability: ability, Runners: []route.Runner{}})
	}
	return out
}

func formatAbilitiesText(w io.Writer, report abilitiesReport) {
	fmt.Fprintf(w, "%-9s %-10s %-12s %-9s %-8s %s\n", "AGENT", "ABILITY", "SWITCH", "VERIFIED", "DIRECT", "RUNNERS")
	for _, agent := range report.Agents {
		for _, c := range agent.Rows {
			sw, runners := "-", "-"
			if c.Switch != nil {
				sw, runners = string(c.Switch.Kind), joinRunners(c.Runners)
			}
			line := fmt.Sprintf("%-9s %-10s %-12s %-9t %-8t %s",
				agent.Agent, c.Ability, sw, c.Verified, c.DirectOnly, runners)
			fmt.Fprintln(w, textx.Truncate(line, 80))
		}
	}
	for _, h := range report.Harness {
		fmt.Fprintf(w, "%-9s %-10s %-12s %-9s %-8s %s\n", "harness", h.Ability, "-", "-", "-", joinRunners(h.Runners))
	}
}

func joinRunners(runners []route.Runner) string {
	if len(runners) == 0 {
		return "any"
	}
	parts := make([]string, len(runners))
	for i, r := range runners {
		parts[i] = string(r)
	}
	return strings.Join(parts, ",")
}

var dispatchStatuses = []status.DispatchStatus{
	status.DispatchRunning, status.DispatchOK, status.DispatchFailed, status.DispatchCanceled, status.DispatchLost,
}

// statusFlag is a repeatable, comma-separated --status; Set refuses a value outside the record status enum.
type statusFlag []status.DispatchStatus

func (f *statusFlag) String() string { return fmt.Sprint(*f) }

func (f *statusFlag) Set(raw string) error {
	for part := range strings.SplitSeq(raw, ",") {
		s := status.DispatchStatus(strings.TrimSpace(part))
		if !s.IsValid() {
			return fmt.Errorf("invalid status %q (want %s)", s, joinStatuses(dispatchStatuses))
		}
		*f = append(*f, s)
	}
	return nil
}

func joinStatuses(list []status.DispatchStatus) string {
	parts := make([]string, len(list))
	for i, s := range list {
		parts[i] = string(s)
	}
	return strings.Join(parts, "|")
}

type agentsStatusReport struct {
	Records []tree.Record `json:"records"`
	Issues  []tree.Issue  `json:"issues,omitempty"`
	Reaped  []tree.Change `json:"reaped,omitempty"`
}

func runAgentsStatus(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", DispatchDir(), "dispatch record directory")
	reap := fs.Bool("reap", false, "mark running records whose process is gone")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams,
		verb.UsageLine("claude-code agents status [--reap] [--dir D] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents status", pos, *format); code != -1 {
		return code
	}
	var report agentsStatusReport
	if *reap {
		reaped := tree.NewReaper(*dir).Reap()
		report.Reaped, report.Issues = reaped.Changed, reaped.Issues
		takeOverLost(*dir, reaped.Changed)
	}
	read := tree.NewReader(*dir).Read()
	report.Records = verb.NonNilSlice(read.Records)
	report.Issues = append(report.Issues, read.Issues...)
	if *format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	formatAgentsStatusText(streams.Out, report)
	return verb.ExitOK
}

func formatAgentsStatusText(w io.Writer, report agentsStatusReport) {
	for _, ch := range report.Reaped {
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("reaped %s: %s -> %s (%s)", ch.ID, ch.From, ch.To, ch.Reason), 80))
	}
	if len(report.Records) == 0 {
		fmt.Fprintln(w, "no dispatches recorded")
	}
	for _, rec := range report.Records {
		if rec.Dispatch == nil {
			fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("%s  unreadable: %s", filepath.Base(rec.File), rec.Error), 80))
			continue
		}
		formatAgentsStatusRow(w, rec.Dispatch)
	}
	for _, issue := range report.Issues {
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("issue %s: %s", filepath.Base(issue.File), issue.Reason), 80))
	}
}

// abilityAsk is one --ability K[=V]; an omitted via binds the harness implementation.
type abilityAsk struct {
	Ability subagents.Ability
	Via     subagents.Via
}

type abilityFlag []abilityAsk

func (f *abilityFlag) String() string { return fmt.Sprint(*f) }

func (f *abilityFlag) Set(raw string) error {
	name, via, _ := strings.Cut(raw, "=")
	if name == "" {
		return fmt.Errorf("empty ability in %q", raw)
	}
	*f = append(*f, abilityAsk{Ability: subagents.Ability(name), Via: subagents.Via(via)})
	return nil
}

type dispatchFlags struct {
	rf            gateway.ResolveFlags
	agent         string
	agentType     string
	agentsDir     string
	workdir       string
	role          string
	briefs        briefFlag
	contexts      briefFlag
	waves         briefFlag
	mode          string
	policy        string
	minSuccess    int
	maxIter       int
	until         string
	loopTimeout   time.Duration
	fanOutTimeout time.Duration
	providerSlots string
	subtree       Subtree
	leafTier      route.TierPoolSpec
	collector     string
	briefText     string
	parent        string
	session       string
	takeover      string
	dispatchID    string
	timeout       time.Duration
	maxTurns      int
	retries       int
	tools         bool
	scanGate      string
	background    bool
	live          bool
	owns          []string
	dryRun        bool
	stream        bool
	abilities     abilityFlag
}

const agentsDispatchLine = "claude-code agents dispatch [--agent A] [--provider P] [--profile P] [--model M]\n" +
	"       [--runner R] [--tier T] [--effort E] [--pool P] [--fallback M]\n" +
	"       [--role R] [--agent-type T] [--agents-dir D]\n" +
	"       [--brief <file|->]... [--wave <a,b>]... [--mode fan-out|goroutines|tournament|loop]\n" +
	"       [--max-iter N] [--until EXPR] [--loop-timeout D] [--fanout-timeout D]\n" +
	"       [--policy fail-fast|collect-all|best-effort] [--min-success N]\n" +
	"       [--provider-slots P=N,...] [--collector D]\n" +
	"       [--parent ID] [--session ID] [--takeover ID] [--timeout D] [--max-turns N] [--background] [--direct]\n" +
	"       [--scan-gate M] [--tools=true|false] [--workdir D] [--context NAME]... [--ability K[=V]]...\n" +
	"       [--dry-run] [--stream] [--format text|json|stream] -- <task|->"

func newDispatchFlagSet(df *dispatchFlags) *flag.FlagSet {
	fs := flag.NewFlagSet("agents dispatch", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&df.agent, "agent", "", "dispatch agent (default: claude)")
	fs.StringVar(&df.agentType, "agent-type", "", "roster agent type label (inherits agents/<type>.md defaults when present)")
	fs.StringVar(&df.agentsDir, "agents-dir", "", "roster directory of <agent>.md definitions (default: <config>/agents)")
	fs.StringVar(&df.rf.Provider, "provider", "", "target provider ID")
	fs.StringVar(&df.rf.Profile, "profile", "", "target profile ID")
	fs.StringVar(&df.rf.Account, "account", "", "target account handle (e.g. @edotau)")
	fs.StringVar(&df.rf.Auth, "auth", "", "target auth mode (oauth|apikey|cli|key|pat|m2m|none)")
	fs.BoolVar(&df.rf.OAuth, "oauth", false, "select user/subscription OAuth profiles (cli|oauth)")
	fs.BoolVar(&df.rf.APIKey, "apikey", false, "select API-key/PAT profiles (key|pat)")
	fs.StringVar(&df.rf.Model, "model", "", "plain model ID or alias")
	fs.StringVar(&df.rf.Runner, "runner", "", "execution runner (cli|pi|serve|sdk|http|auto)")
	fs.StringVar(&df.rf.Tier, "tier", "", "routing tier (fast|standard|deep|frontier)")
	fs.StringVar(&df.rf.Effort, "effort", "", "reasoning effort (minimal|low|medium|high|xhigh)")
	fs.StringVar(&df.rf.Pool, "pool", "", "routing pool (auto|claude|native|hybrid|databricks)")
	fs.StringVar(&df.rf.Fallback, "fallback", "", "fallback mode (none|pin|pool|agents|all)")
	fs.StringVar((*string)(&df.rf.Surface), "surface", "", "endpoint surface (serving|gateway|direct|proxy|cli)")
	fs.StringVar(&df.rf.VaultPath, "vault", "", "vault database path")
	fs.BoolVar(&df.rf.Direct, "direct", false, "require direct credential exposure")
	fs.StringVar(&df.role, "role", "", "dispatch role label (inherits agents/<role>.md defaults when present)")
	bindMultiBriefFlags(fs, df)
	fs.StringVar(&df.parent, "parent", "", "parent dispatch ID (default: CLAUDE_CODE_DISPATCH_ID)")
	fs.StringVar(&df.session, "session", "", "resume an existing vendor session ID")
	fs.StringVar(&df.takeover, "takeover", "", "continue a stopped or lost dispatch ID in its workdir, lane and session")
	fs.StringVar(&df.dispatchID, "dispatch-id", "", "internal: pre-assigned dispatch ID")
	fs.DurationVar(&df.timeout, "timeout", 0, "wall-clock deadline for the dispatch")
	fs.IntVar(&df.maxTurns, "max-turns", 0, "tool-turn cap for runners that pace turns (0 = roster default)")
	fs.IntVar(&df.retries, "retries", 1, "extra tries of a failed one-hop dispatch, 0-3 (0 with --fallback none)")
	fs.BoolVar(&df.tools, "tools", true, "allow the agent to call tools")
	fs.StringVar(&df.scanGate, "scan-gate", "", "PreToolUse scan gate mode (auto|on|strict|off)")
	fs.BoolVar(&df.background, "background", false, "start detached and return the dispatch ID")
	fs.BoolVar(&df.live, "live", false, "hold the dispatch handle open on a local Unix socket for steering")
	fs.Var(&df.abilities, "ability", "ability K[=via]; via is harness (default), native or an agent")
	fs.Var(&df.contexts, "context", "named YAML shell-context pack from contexts/<name>.yaml (repeatable)")
	fs.StringVar(&df.workdir, "workdir", "", "working directory of the run (default: current directory)")
	fs.BoolVar(&df.dryRun, "dry-run", false, "print the RoutePlan and every AbilityPlan, run nothing")
	fs.BoolVar(&df.stream, "stream", false, "stream live human progress to stderr (or set CLAUDE_CODE_STREAM=1)")
	fs.StringVar(&df.rf.Format, "format", "text", "output format (text|json|stream); stream prints events as JSON lines")
	return fs
}

func bindMultiBriefFlags(fs *flag.FlagSet, df *dispatchFlags) {
	fs.Var(&df.briefs, "brief", "typed brief (YAML or JSON file, or - for stdin); repeat to fan out and consolidate")
	fs.Var(&df.waves, "wave", "comma-separated brief files for one wave (repeatable; runs waves sequentially)")
	fs.StringVar(&df.mode, "mode", "", "brief mode (goroutines|fan-out|tournament|loop); defaults to goroutines for --brief, fan-out for --wave")
	fs.IntVar(&df.maxIter, "max-iter", defaultLoopRounds, "most rounds under --mode loop")
	fs.StringVar(&df.until, "until", "", "end --mode loop when this holds on a round's hand-back (e.g. 'unfixed_count == 0')")
	fs.DurationVar(&df.loopTimeout, "loop-timeout", 0, "wall-clock limit for all rounds under --mode loop (0 = none)")
	fs.DurationVar(&df.fanOutTimeout, "fanout-timeout", 0,
		"wall-clock limit the leaves of one fan-out share (each wave, each loop round); finished leaves are kept (0 = none)")
	fs.StringVar(&df.policy, "policy", "fail-fast", "multi-brief policy (fail-fast|collect-all|best-effort)")
	fs.IntVar(&df.minSuccess, "min-success", 0, "minimum succeeded leaves required under --policy best-effort")
	fs.StringVar(&df.providerSlots, "provider-slots", "", "per-provider concurrency caps (e.g. databricks=2,anthropic=4)")
	fs.StringVar(&df.collector, "collector", "", "clean collector worktree path for multi-brief consolidation")
}

// dispatchPreview is what --dry-run prints: the route, each binding, and the route of any other-agent via.
type dispatchPreview struct {
	Plan      route.RoutePlan         `json:"plan"`
	Abilities []subagents.AbilityPlan `json:"abilities"`
	ViaPlans  []route.RoutePlan       `json:"via_plans,omitempty"`
}

func runAgentsDispatch(ctx context.Context, args []string, streams verb.IO) int {
	ctx, stop := cancelOnSignal(ctx)
	defer stop()
	var df dispatchFlags
	pos, code := verb.ParseFlags(newDispatchFlagSet(&df), args, streams, verb.UsageLine(agentsDispatchLine))
	if code != -1 {
		return code
	}
	if df.scanGate != "" {
		mode, ok := normalizeScanGate(df.scanGate)
		if !ok {
			fmt.Fprintf(streams.Err, "claude-code agents dispatch: invalid --scan-gate %q (want auto|on|strict|off)\n", df.scanGate)
			return verb.ExitUsage
		}
		df.scanGate = mode
	}
	if err := applySubtreeNoted(ctx, &df, streams.Err); err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
		return verb.ExitUsage
	}
	if isMultiBriefDispatch(df) {
		return runMultiBriefDispatch(ctx, streams, df)
	}
	callerNamedAgent := hasCallerAgent(df)
	if code := resolveDispatchTask(&df, pos, streams); code != -1 {
		return code
	}
	WarnSelfRelay(streams.Err, df.agent)
	plan, planErr := planAgentsDispatch(ctx, &df, callerNamedAgent)
	reg, closeReg, err := NewDriverRegistry()
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	defer closeReg()
	preview := bindAbilities(ctx, reg, plan, df)
	if df.dryRun {
		return renderDryRun(streams, preview, planErr, df)
	}
	if planErr != nil || len(plan.Hops) == 0 {
		return verb.FailRuntime(streams, "agents dispatch", fmt.Errorf("no route: %s", cmp.Or(plan.Reason, "no hop")))
	}
	if df.background {
		if df.rf.Format == dispatchStream {
			df.rf.Format = "json" // a detached dispatch has nothing to follow here; `agents tail -f` does that
		}
		return launchBackgroundDispatch(streams, preview, df)
	}
	return execDispatch(ctx, streams, reg, preview, df)
}

func isMultiBriefDispatch(df dispatchFlags) bool {
	m := strings.TrimSpace(df.mode)
	return len(df.briefs) >= 2 || len(df.waves) > 0 || m == loopMode || m == goroutinesMode
}

// applySubtreeNoted applies the sub-tree tier and says when it replaced the agent and runner the caller asked for.
func applySubtreeNoted(ctx context.Context, df *dispatchFlags, w io.Writer) error {
	asked := *df
	if err := applySubtree(ctx, df); err != nil {
		return err
	}
	if df.subtree.Role != route.PoolRoleMiddle || (df.agent == asked.agent && df.rf.Runner == asked.rf.Runner) {
		return nil
	}
	fmt.Fprintf(w, "claude-code agents dispatch: --runner pi opens a sub-tree: planned as %s on %s (the middle); "+
		"its workers run agent %s on pi; pass --tools=false to run %s on pi directly (notice only)\n",
		df.agent, df.rf.Runner, cmp.Or(asked.agent, "auto"), cmp.Or(asked.agent, "the agent"))
	return nil
}

func hasCallerAgent(df dispatchFlags) bool {
	agent := strings.TrimSpace(df.agent)
	return (agent != "" && !strings.EqualFold(agent, "auto")) ||
		strings.TrimSpace(df.agentType) != "" ||
		strings.TrimSpace(df.role) != "" ||
		df.subtree.Role != ""
}

func planAgentsDispatch(ctx context.Context, df *dispatchFlags, callerNamedAgent bool) (route.RoutePlan, error) {
	df.rf.Session, df.rf.Batch = df.session, true // a continued session keeps its login; no widening onto a subscription
	df.rf = gateway.LeafBilling(ctx, route.AgentID(df.agent), df.rf, time.Now())
	plan, planErr := gateway.PlanOrWiden(ctx, route.AgentID(df.agent), gateway.WithProfileProvider(ctx, df.rf))
	return widenPiToOpencode(ctx, df, callerNamedAgent, plan, planErr)
}

// widenPiToOpencode routes an unpinned --runner pi dispatch through opencode when claude has no route.
func widenPiToOpencode(
	ctx context.Context, df *dispatchFlags, callerNamedAgent bool, plan route.RoutePlan, planErr error,
) (route.RoutePlan, error) {
	if callerNamedAgent || !strings.EqualFold(strings.TrimSpace(df.rf.Runner), string(route.RunnerPi)) ||
		(planErr == nil && len(plan.Hops) > 0) {
		return plan, planErr
	}
	rf := gateway.LeafBilling(ctx, route.AgentOpencode, df.rf, time.Now())
	ocPlan, ocErr := gateway.PlanOrWiden(ctx, route.AgentOpencode, gateway.WithProfileProvider(ctx, rf))
	if len(ocPlan.Hops) > 0 {
		df.agent = string(route.AgentOpencode)
		return ocPlan, ocErr
	}
	return plan, planErr
}

// renderDryRun adds the rendered brief to the text preview so it can be read without starting a driver.
func renderDryRun(streams verb.IO, preview dispatchPreview, planErr error, df dispatchFlags) int {
	code := renderDispatchPreview(streams, preview, planErr, df.rf.Format)
	if df.briefText != "" && df.rf.Format == "text" {
		fmt.Fprintf(streams.Out, "brief:\n%s", df.briefText)
	}
	return code
}

// bindAbilities binds each asked ability on the primary hop and resolves the route of any other-agent via.
func bindAbilities(ctx context.Context, reg *drivers.Registry, plan route.RoutePlan, df dispatchFlags) dispatchPreview {
	preview := dispatchPreview{Plan: plan, Abilities: []subagents.AbilityPlan{}}
	primary, _ := plan.Primary()
	for _, ask := range df.abilities {
		bound := reg.Bind(ask.Ability, ask.Via, primary.Route)
		preview.Abilities = append(preview.Abilities, bound)
		if bound.Agent != "" && bound.Agent != primary.Route.Agent {
			preview.ViaPlans = append(preview.ViaPlans, viaRoutePlan(ctx, bound.Agent, df.rf.Task))
		}
	}
	return preview
}

// viaRoutePlan resolves where another agent's native ability would run: that agent's own unpinned route.
func viaRoutePlan(ctx context.Context, agent route.AgentID, task string) route.RoutePlan {
	in, err := gateway.LoadPickInput(ctx, string(agent), gateway.ResolveFlags{Task: task})
	if err != nil {
		return route.RoutePlan{Reason: err.Error()}
	}
	plan, err := pick.Plan(in)
	if err != nil && plan.Reason == "" {
		plan.Reason = err.Error()
	}
	return plan
}

func renderDispatchPreview(streams verb.IO, preview dispatchPreview, planErr error, format string) int {
	code := verb.ExitOK
	if planErr != nil || len(preview.Plan.Hops) == 0 {
		code = verb.ExitRuntime
	}
	if format == "json" {
		if jsonCode := verb.WriteJSONExit(streams, preview); jsonCode != verb.ExitOK {
			return jsonCode
		}
		return code
	}
	formatDispatchRouteText(streams.Out, "route", preview.Plan)
	for _, ap := range preview.Abilities {
		formatAbilityPlanText(streams.Out, ap)
	}
	for _, vp := range preview.ViaPlans {
		formatDispatchRouteText(streams.Out, "via route", vp)
	}
	return code
}

// formatDispatchRouteText prints the hops only; the skipped list is `gateway resolve`'s (or --format json).
func formatDispatchRouteText(w io.Writer, label string, plan route.RoutePlan) {
	fmt.Fprintf(w, "%s: agent=%s  hops: %d  skipped: %d\n",
		label, plan.Request.Overlay.Agent, len(plan.Hops), len(plan.Skipped))
	if plan.Reason != "" {
		verb.WriteLine(w, textx.WrapIndent("reason: "+plan.Reason, 80, 2))
	}
	gateway.FormatRouteHopsText(w, plan.Hops)
}

func formatAbilityPlanText(w io.Writer, ap subagents.AbilityPlan) {
	used := string(ap.Used)
	if used == "" {
		used = "-"
	}
	line := fmt.Sprintf("ability: %s  asked: %s  used: %s  applied: %t", ap.Ability, ap.Asked, used, ap.Applied)
	if ap.Agent != "" {
		line += "  agent: " + string(ap.Agent)
	}
	fmt.Fprintln(w, textx.Truncate(line, 80))
	if ap.Switch != nil {
		sw := fmt.Sprintf("  switch: %s %s=%s", ap.Switch.Kind, ap.Switch.Name, ap.Switch.Value)
		fmt.Fprintln(w, textx.Truncate(sw, 80))
	}
	if ap.Reason != "" {
		verb.WriteLine(w, textx.WrapIndent("reason: "+ap.Reason, 80, 2))
	}
}

func execDispatch(
	ctx context.Context, streams verb.IO, reg *drivers.Registry, preview dispatchPreview, df dispatchFlags,
) int {
	workdir, err := resolveDispatchWorkdir(df.workdir)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	finish := startDispatchStream(ctx, streams, &df, preview)
	res, runErr := RunDispatch(ctx, reg, DispatchRun{
		Plan: preview.Plan, abilities: preview.Abilities, Workdir: workdir, Prompt: df.rf.Task,
		AgentType: df.agentType, agentsDir: df.agentsDir, Role: subagents.BriefRole(df.role), parent: ids.DispatchID(df.parent),
		subtree:   df.subtree,
		sessionID: df.session, dispatchID: ids.DispatchID(df.dispatchID), takeoverOf: ids.DispatchID(df.takeover),
		timeout: df.timeout, maxTurns: df.maxTurns, Tools: df.tools, scanGate: df.scanGate, Owns: df.owns, Live: df.live, HoldWait: df.live,
		retries: dispatchRetries(df.retries, preview.Plan.Request.Overlay.Fallback),
	})
	if runErr != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", runErr)
	}
	code := verb.ExitOK
	if runErr != nil || res.Completion.Status != status.DispatchOK {
		code = verb.ExitRuntime
	}
	finishErr := finish(res)
	if df.rf.Format == dispatchStream {
		if finishErr != nil { // a stream that could not be written is not a successful run
			return verb.FailRuntime(streams, "agents dispatch", fmt.Errorf("write stream: %w", finishErr))
		}
		return code
	}
	if df.rf.Format == "json" {
		if jsonCode := verb.WriteJSONExit(streams, res); jsonCode != verb.ExitOK {
			return jsonCode
		}
		return code
	}
	writeDispatchTextResult(streams.Out, preview, res)
	return code
}
