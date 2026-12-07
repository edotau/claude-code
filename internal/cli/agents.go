package cli

import (
	"context"
	"flag"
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
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/driver/claude"
	"github.com/edotau/claude-code/internal/driver/codex"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/driver/pi"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
)

// dispatchTokenEnv carries a dispatch hop's proxy token or credential to the pi runner.
const dispatchTokenEnv = "CLAUDE_CODE_DISPATCH_TOKEN"

// piBinName is the executable name of the Pi runner (pi is a runner, never an agent).
const piBinName = "pi"

// dispatchStampLayout is the UTC stamp of ids.DispatchID ("<stamp>-<agent>").
const dispatchStampLayout = "20060102T150405.000"

// NewAgentsVerb returns the top-level "agents" verb; tools are the agent-facing verbs it also runs as subcommands.
func NewAgentsVerb(tools ...Verb) Verb {
	return Verb{
		Name:    "agents",
		Summary: "list abilities, inspect the dispatch tree, dispatch a task",
		Run: func(ctx context.Context, args []string, streams IO) int {
			return runAgents(ctx, args, streams, tools)
		},
	}
}

var agentsValueFlags = []string{
	"agent", "provider", "profile", "model", "runner", "tier", "effort", "pool", "fallback",
	"ability", "format", "dir", "workdir", "timeout", "role", "brief", "parent", "session", "vault",
	"dispatch-id", "from", "type", "to", "text", "limit", "last", "poll",
	"kind", "holder", "agent-id", "subject", "log", "actor", "status", "owner",
}

func runAgents(ctx context.Context, args []string, streams IO, tools []Verb) int {
	if peer, rest := splitPeerFlag(args); peer != "" && len(rest) > 0 {
		return runAgentsPeer(ctx, rest[0], peer, rest[1:], streams)
	}
	spec := agentsSpec()
	for _, t := range tools {
		run := t.Run
		if t.spec != nil {
			run = func(ctx context.Context, a []string, s IO) int {
				return dispatchSubVerb(ctx, a, s, t.spec().under("agents"))
			}
		}
		spec.commands = append(spec.commands, command{name: t.Name, group: "TOOLS", summary: t.Summary, run: run})
	}
	return dispatchSubVerb(ctx, args, streams, spec)
}

func agentsSpec() subVerbSpec {
	return subVerbSpec{
		name:       "agents",
		valueFlags: agentsValueFlags,
		commands: []command{
			{name: "asks", group: "ACTIONS", summary: "post, resolve or list owner asks", run: runCoordAsks},
			{name: "claims", group: "ACTIONS", summary: "add, remove or list advisory file, order and lane claims", run: runCoordClaims},
			{name: "failures", group: "ACTIONS", summary: "report, claim, close or list shared failures", run: runCoordFailures},
			{name: "msg", group: "ACTIONS", summary: "send (@to|#room text), read unread, or show history", run: runCoordMsg},
			{name: "cancel", group: "DISPATCH", summary: "signal running dispatches to stop", run: runAgentsCancel},
			{name: "dispatch", group: "DISPATCH", summary: "resolve a route, bind abilities and run a task", run: runAgentsDispatch, alias: "ask"},
			{name: "result", group: "DISPATCH", summary: "print a dispatch's record and streamed output", run: runAgentsResult},
			{name: "tail", group: "DISPATCH", summary: "stream a dispatch's typed events log", run: runAgentsTail},
			{name: "wait", group: "DISPATCH", summary: "wait for dispatches to finish", run: runAgentsWait},
			{name: "abilities", group: "QUEUE", summary: "list every agent's abilities and the harness implementations", run: runAgentsAbilities},
			{name: "dashboard", group: "QUEUE", summary: "live panels: dispatches, lanes and land queue, proxy, vault, usage", run: runAgentsDashboard},
			{name: "status", group: "QUEUE", summary: "list dispatch records; --reap marks dead running ones", run: runAgentsStatus},
			{name: "trace", group: "QUEUE", summary: "render a span tree with durations and token totals", run: runAgentsTrace},
			{name: "tree", group: "QUEUE", summary: "print the dispatch tree from the dispatch records", run: runAgentsTree},
			{name: "codemode", group: "SETUP", summary: "show or pin CODEMODE in the vault", run: runAgentsCodemode},
			{name: "sync", group: "SETUP", summary: "link every skill into ~/.agents/skills", run: runAgentsSync},
		},
		flags: []helpRow{
			{"--format", "output format: text or json"},
			{"--peer", "run tree, status, wait, msg or dispatch on a paired remote host"},
		},
	}
}

func dispatchDir() string { return filepath.Join(paths.StateDir(), "dispatch") }

// vendorBin resolves a vendor binary on PATH because drivers never search; a miss keeps the bare name.
func vendorBin(name string) string {
	if p, err := lookVendor(name); err == nil {
		return p
	}
	return name
}

// newDriverRegistry wires all six drivers explicitly; the closer stops the opencode pool.
func newDriverRegistry() (*drivers.Registry, func(), error) {
	oc := opencode.New(vendorBin("opencode"), opencode.Options{
		Provider: opencodeProvider,
		Leases:   daemonLeaseClient(context.Background()),
	})
	closeReg := func() { _ = oc.Close() }
	list := []subagents.Driver{
		claude.New(vendorBin("claude")),
		codex.New(vendorBin("codex")),
		copilot.NewDriver(vendorBin("copilot")),
		gemini.New(vendorBin(launch.VendorBin(route.AgentGemini))),
		oc,
	}
	piBin := vendorBin(piBinName)
	piPool := daemonPiPoolRun(context.Background())
	piFacts := coldPiFacts()
	for _, agent := range []route.AgentID{
		route.AgentClaude, route.AgentCodex, route.AgentCopilot, route.AgentGemini, route.AgentOpencode,
	} {
		d, err := pi.New(agent, piBin, pi.Options{KeyEnv: dispatchTokenEnv, PoolRun: piPool, Facts: piFacts, SessionDir: piSessionDir()})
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

func runAgentsAbilities(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("agents abilities", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine("claude-code agents abilities [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "agents abilities", pos, *format); code != -1 {
		return code
	}
	reg, closeReg, err := newDriverRegistry()
	if err != nil {
		return failRuntime(streams, "agents abilities", err)
	}
	defer closeReg()
	report := buildAbilitiesReport(reg)
	if *format == "json" {
		return writeJSONExit(streams, report)
	}
	formatAbilitiesText(streams.Out, report)
	return ExitOK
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
			Runners: nonNilSlice(row.Runners), Verified: row.Verified,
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
			fmt.Fprintln(w, truncate80(line, 80))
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

// treeKeep matches a record on every given filter; an empty filter matches all.
func treeKeep(statuses statusFlag, owner string) func(*subagents.Dispatch) bool {
	return func(d *subagents.Dispatch) bool {
		return (len(statuses) == 0 || slices.Contains(statuses, d.Status)) && (owner == "" || d.Owner == owner)
	}
}

const agentsTreeLine = "claude-code agents tree [--dir D] [--status S[,S]]... [--owner SESSION] [--format text|json]"

func runAgentsTree(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("agents tree", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", dispatchDir(), "dispatch record directory")
	format := fs.String("format", "text", "output format (text|json)")
	var statuses statusFlag
	fs.Var(&statuses, "status", "status to keep: "+joinStatuses(dispatchStatuses)+", repeatable")
	owner := fs.String("owner", "", "keep rows whose owner is this host session ID")
	pos, code := parseFlags(fs, args, streams, usageLine(agentsTreeLine))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "agents tree", pos, *format); code != -1 {
		return code
	}
	built := tree.Build(tree.NewReader(*dir).Read())
	if len(statuses) > 0 || *owner != "" {
		built = tree.Filter(built, treeKeep(statuses, *owner))
	}
	if *format == "json" {
		return writeJSONExit(streams, built)
	}
	if len(built.Groups) == 0 {
		fmt.Fprintln(streams.Out, "no dispatches recorded")
		return ExitOK
	}
	writeLine(streams.Out, tree.FormatText(built, time.Now()))
	return ExitOK
}

type agentsStatusReport struct {
	Records []tree.Record `json:"records"`
	Issues  []tree.Issue  `json:"issues,omitempty"`
	Reaped  []tree.Change `json:"reaped,omitempty"`
}

func runAgentsStatus(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("agents status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", dispatchDir(), "dispatch record directory")
	reap := fs.Bool("reap", false, "mark running records whose process is gone")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams,
		usageLine("claude-code agents status [--reap] [--dir D] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "agents status", pos, *format); code != -1 {
		return code
	}
	var report agentsStatusReport
	if *reap {
		reaped := tree.NewReaper(*dir).Reap()
		report.Reaped, report.Issues = reaped.Changed, reaped.Issues
	}
	read := tree.NewReader(*dir).Read()
	report.Records = nonNilSlice(read.Records)
	report.Issues = append(report.Issues, read.Issues...)
	if *format == "json" {
		return writeJSONExit(streams, report)
	}
	formatAgentsStatusText(streams.Out, report)
	return ExitOK
}

func formatAgentsStatusText(w io.Writer, report agentsStatusReport) {
	for _, ch := range report.Reaped {
		fmt.Fprintln(w, truncate80(fmt.Sprintf("reaped %s: %s -> %s (%s)", ch.ID, ch.From, ch.To, ch.Reason), 80))
	}
	if len(report.Records) == 0 {
		fmt.Fprintln(w, "no dispatches recorded")
	}
	for _, rec := range report.Records {
		if rec.Dispatch == nil {
			fmt.Fprintln(w, truncate80(fmt.Sprintf("%s  unreadable: %s", filepath.Base(rec.File), rec.Error), 80))
			continue
		}
		d := rec.Dispatch
		line := fmt.Sprintf("%-30s %-9s %-9s %s", d.ID, d.Status, d.Route.Agent, d.Route.Model)
		fmt.Fprintln(w, truncate80(line, 80))
	}
	for _, issue := range report.Issues {
		fmt.Fprintln(w, truncate80(fmt.Sprintf("issue %s: %s", filepath.Base(issue.File), issue.Reason), 80))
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
	rf         resolveFlags
	agent      string
	workdir    string
	role       string
	brief      string
	briefText  string
	parent     string
	session    string
	dispatchID string
	timeout    time.Duration
	tools      bool
	background bool
	dryRun     bool
	abilities  abilityFlag
}

const agentsDispatchLine = "claude-code agents dispatch [--agent A] [--provider P] [--profile P] [--model M]\n" +
	"       [--runner R] [--tier T] [--effort E] [--pool P] [--fallback M] [--role R]\n" +
	"       [--brief <file|->] [--parent ID] [--session ID] [--timeout D] [--background] [--direct]\n" +
	"       [--tools=true|false] [--workdir D] [--ability K[=V]]... [--dry-run]\n" +
	"       [--format text|json|stream] -- <task|->"

func newDispatchFlagSet(df *dispatchFlags) *flag.FlagSet {
	fs := flag.NewFlagSet("agents dispatch", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&df.agent, "agent", string(route.AgentClaude), "dispatch agent")
	fs.StringVar(&df.rf.provider, "provider", "", "target provider ID")
	fs.StringVar(&df.rf.profile, "profile", "", "target profile ID")
	fs.StringVar(&df.rf.model, "model", "", "plain model ID or alias")
	fs.StringVar(&df.rf.runner, "runner", "", "execution runner (cli|pi|serve|sdk|http|auto)")
	fs.StringVar(&df.rf.tier, "tier", "", "routing tier (fast|standard|deep|frontier)")
	fs.StringVar(&df.rf.effort, "effort", "", "reasoning effort (minimal|low|medium|high|xhigh)")
	fs.StringVar(&df.rf.pool, "pool", "", "routing pool (auto|claude|native|hybrid|databricks)")
	fs.StringVar(&df.rf.fallback, "fallback", "", "fallback mode (none|pin|agents|all)")
	fs.StringVar(&df.rf.vaultPath, "vault", "", "vault database path")
	fs.BoolVar(&df.rf.direct, "direct", false, "require direct credential exposure")
	fs.StringVar(&df.role, "role", "", "dispatch role label")
	fs.StringVar(&df.brief, "brief", "", "typed brief (YAML or JSON file, or - for stdin); its rendering is the task text")
	fs.StringVar(&df.parent, "parent", "", "parent dispatch ID (default: CLAUDE_CODE_DISPATCH_ID)")
	fs.StringVar(&df.session, "session", "", "resume an existing vendor session ID")
	fs.StringVar(&df.dispatchID, "dispatch-id", "", "internal: pre-assigned dispatch ID")
	fs.DurationVar(&df.timeout, "timeout", 0, "wall-clock deadline for the dispatch")
	fs.BoolVar(&df.tools, "tools", true, "allow the agent to call tools")
	fs.BoolVar(&df.background, "background", false, "start detached and return the dispatch ID")
	fs.Var(&df.abilities, "ability", "ability K[=via]; via is harness (default), native or an agent")
	fs.StringVar(&df.workdir, "workdir", "", "working directory of the run (default: current directory)")
	fs.BoolVar(&df.dryRun, "dry-run", false, "print the RoutePlan and every AbilityPlan, run nothing")
	fs.StringVar(&df.rf.format, "format", "text", "output format (text|json|stream); stream prints events as JSON lines")
	return fs
}

// dispatchPreview is what --dry-run prints: the route, each binding, and the route of any other-agent via.
type dispatchPreview struct {
	Plan      route.RoutePlan         `json:"plan"`
	Abilities []subagents.AbilityPlan `json:"abilities"`
	ViaPlans  []route.RoutePlan       `json:"via_plans,omitempty"`
}

// warnSelfRelay emits a report-only warning when an active dispatch relays back to its own agent (R40: never blocks).
func warnSelfRelay(w io.Writer, agent string) {
	id := strings.TrimSpace(os.Getenv(dispatchIDEnv))
	target := strings.ToLower(strings.TrimSpace(agent))
	if id == "" || target == "" {
		return
	}
	if strings.HasSuffix(strings.ToLower(id), "-"+target) {
		fmt.Fprintf(w, "warning: self-relay detected (%s=%s matches --agent %s)\n", dispatchIDEnv, id, target)
	}
}

func runAgentsDispatch(ctx context.Context, args []string, streams IO) int {
	ctx, stop := cancelOnSignal(ctx)
	defer stop()
	var df dispatchFlags
	pos, code := parseFlags(newDispatchFlagSet(&df), args, streams, usageLine(agentsDispatchLine))
	if code != -1 {
		return code
	}
	if code := resolveDispatchTask(&df, pos, streams); code != -1 {
		return code
	}
	warnSelfRelay(streams.Err, df.agent)
	df.rf.session = df.session // a continued session keeps its login; a new dispatch is spread by load
	in, err := loadPickInput(ctx, df.agent, withProfileProvider(ctx, df.rf))
	if err != nil {
		return failRuntime(streams, "agents dispatch", err)
	}
	plan, planErr := pick.Plan(in)
	reg, closeReg, err := newDriverRegistry()
	if err != nil {
		return failRuntime(streams, "agents dispatch", err)
	}
	defer closeReg()
	preview := bindAbilities(ctx, reg, plan, df)
	if df.dryRun {
		return renderDryRun(streams, preview, planErr, df)
	}
	if planErr != nil || len(plan.Hops) == 0 {
		return failRuntime(streams, "agents dispatch", fmt.Errorf("no route: %s", firstNonEmpty(plan.Reason, "no hop")))
	}
	if df.background {
		if df.rf.format == dispatchStream {
			df.rf.format = "json" // a detached dispatch has nothing to follow here; `agents tail -f` does that
		}
		return launchBackgroundDispatch(streams, preview, df)
	}
	return execDispatch(ctx, streams, reg, preview, df)
}

// renderDryRun adds the rendered brief to the text preview so it can be read without starting a driver.
func renderDryRun(streams IO, preview dispatchPreview, planErr error, df dispatchFlags) int {
	code := renderDispatchPreview(streams, preview, planErr, df.rf.format)
	if df.briefText != "" && df.rf.format == "text" {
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
			preview.ViaPlans = append(preview.ViaPlans, viaRoutePlan(ctx, bound.Agent, df.rf.task))
		}
	}
	return preview
}

// viaRoutePlan resolves where another agent's native ability would run: that agent's own unpinned route.
func viaRoutePlan(ctx context.Context, agent route.AgentID, task string) route.RoutePlan {
	in, err := loadPickInput(ctx, string(agent), resolveFlags{task: task})
	if err != nil {
		return route.RoutePlan{Reason: err.Error()}
	}
	plan, err := pick.Plan(in)
	if err != nil && plan.Reason == "" {
		plan.Reason = err.Error()
	}
	return plan
}

func renderDispatchPreview(streams IO, preview dispatchPreview, planErr error, format string) int {
	code := ExitOK
	if planErr != nil || len(preview.Plan.Hops) == 0 {
		code = ExitRuntime
	}
	if format == "json" {
		if jsonCode := writeJSONExit(streams, preview); jsonCode != ExitOK {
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
		writeLine(w, textx.WrapIndent("reason: "+plan.Reason, 80, 2))
	}
	formatRouteHopsText(w, plan.Hops)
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
	fmt.Fprintln(w, truncate80(line, 80))
	if ap.Switch != nil {
		sw := fmt.Sprintf("  switch: %s %s=%s", ap.Switch.Kind, ap.Switch.Name, ap.Switch.Value)
		fmt.Fprintln(w, truncate80(sw, 80))
	}
	if ap.Reason != "" {
		writeLine(w, textx.WrapIndent("reason: "+ap.Reason, 80, 2))
	}
}

func newDispatchID(agent route.AgentID, now time.Time) ids.DispatchID {
	return ids.DispatchID(now.UTC().Format(dispatchStampLayout) + "-" + string(agent))
}

func execDispatch(
	ctx context.Context, streams IO, reg *drivers.Registry, preview dispatchPreview, df dispatchFlags,
) int {
	workdir, err := resolveDispatchWorkdir(df.workdir)
	if err != nil {
		return failRuntime(streams, "agents dispatch", err)
	}
	finish := startDispatchStream(ctx, streams.Out, &df, preview)
	res, runErr := runDispatch(ctx, reg, dispatchRun{
		plan: preview.Plan, abilities: preview.Abilities, workdir: workdir, prompt: df.rf.task,
		role: subagents.BriefRole(df.role), parent: ids.DispatchID(df.parent),
		sessionID: df.session, dispatchID: ids.DispatchID(df.dispatchID),
		timeout: df.timeout, tools: df.tools,
		retry: preview.Plan.Request.Overlay.Fallback != route.FallbackNone,
	})
	if runErr != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", runErr)
	}
	code := ExitOK
	if runErr != nil || res.Completion.Status != status.DispatchOK {
		code = ExitRuntime
	}
	if df.rf.format == dispatchStream {
		if err := finish(res); err != nil { // a stream that could not be written is not a successful run
			return failRuntime(streams, "agents dispatch", fmt.Errorf("write stream: %w", err))
		}
		return code
	}
	if df.rf.format == "json" {
		if jsonCode := writeJSONExit(streams, res); jsonCode != ExitOK {
			return jsonCode
		}
		return code
	}
	c := res.Completion
	retried := ""
	if len(res.Tries) > len(preview.Plan.Hops) {
		retried = "  retried: same route after a cooldown"
	}
	fmt.Fprintf(streams.Out, "dispatch: %s  status: %s  hop: %d of %d%s%s\n", res.Record.ID, c.Status, res.Hop,
		max(len(preview.Plan.Hops), len(res.Tries)), retried, exposureNote(res.Record.Route))
	if c.Error != "" {
		writeLine(streams.Out, textx.WrapIndent(fmt.Sprintf("error (%s): %s", c.ErrorKind, c.Error), 80, 2))
	}
	writeLine(streams.Out, firstNonEmpty(c.Answer, c.PartialOutput))
	return code
}
