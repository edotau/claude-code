package ask

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	_ "github.com/edotau/claude-code/internal/driver/copilot/sdk"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/remote/network/remote"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"

	// Vendor CLIs register their roster rows from package init; claude links via review.go, pi via flags.go.
	_ "github.com/edotau/claude-code/internal/driver/codex"
	_ "github.com/edotau/claude-code/internal/driver/copilot"
	_ "github.com/edotau/claude-code/internal/driver/gemini"
	_ "github.com/edotau/claude-code/internal/driver/opencode"
)

// askPage is `ask -h`; the task is the trailing args, or stdin when absent or "-".
var askPage = helptext.Page{
	Usage: "claude-code agents ask [flags] <task | ->",
	About: "Run one task headlessly on an agent and stream its answer; an agent that " +
		"fails falls back per --fallback. With no task, or \"-\", the task is read from stdin.",
	Hint: "A task starting with - must follow `--`. Dispatches log: `agents status`.",
}

// Cmd is `agents ask` with no session id and the `agents ask` page.
func Cmd(args []string) int { return Dispatch(context.Background(), Request{Args: args}, os.Stdout) }

// askRun is one ask invocation: its flags plus what the setup phases resolve.
type askRun struct {
	ctx         context.Context // the run's values: the phases that export lay theirs over a snapshot of the env
	f           *askFlags
	fs          *flag.FlagSet
	line        runConf       // the config flags as parsed: read once, by takeFlags
	lineTyped   []string      // the config flags typed on this line
	conf        runConf       // the run's settings: the overlay's keys, a replayed record's, what the phases resolve
	keys        *flag.FlagSet // conf's keys: Set types one, Explicit reports it typed
	args        []string
	pos         []string  // the task words: what is left once every flag, before or after them, is parsed
	out         io.Writer // where the answer and envelope go: stdout, or a review part's buffer
	ref         string    // the raw selector Prepare resolves; conf.name becomes the agent so envelopes publish it
	ag          string
	persona     *agent.Schema
	defs        map[string]*agent.Schema
	ov          agentconfig.Overlay // the run's one config document: stored, then --overlay, then typed flags (HopAppend)
	typedOv     agentconfig.Overlay // --overlay as typed on this line (ovTyped); its per-run keys count as typed flags
	ovTyped     bool
	inherited   agentconfig.Overlay // the resolved parent document this invocation started under, before its own route
	projected   []string            // the keys typeOverlay set from typedOv; a --retry sets them again
	flagRoute   bool                // --profile / --provider name a route: it replaces every lower layer
	recCoworker route.Route         // the confinement a --retry/--job record ran on
	confined    bool                // the confinement filled the lead: resolveLead treats it as typed
	schema      string
	jobRec      *agent.Record
	prompt      string
	lead        string // profile a routed run leads with (--profile session, --provider, or --profile with --fallback)
	swap        bool   // --fallback was typed and allows another model: a typed model may then be swapped
	auto        string // the workspace databricks:auto picked for this run; "" when the confinement was not an auto pick
	// a --job/--retry record's request, for its rotation and fallback-default marks
	replayed    agent.RunOptions
	carryVerify string              // the verify a carrying parent passed, taken once at start
	reqOv       agentconfig.Overlay // typed Request.Overlay when provided directly instead of --overlay
	hasReqOv    bool
}

// parseAskArgs parses flags in any position; an unknown flag-looking word exits 2, and "--" ends the flags.
func parseAskArgs(fs *flag.FlagSet, args []string) (pos []string, code int, done bool) {
	pos, err := helptext.ParseArgs(fs, args)
	if err == nil {
		return pos, 0, false
	}
	if strings.Contains(err.Error(), "not defined") {
		fmt.Fprintln(os.Stderr, "claude-code: a task that starts with - must follow `--`, e.g. agents ask -- \"-1 is wrong\"")
	}
	return nil, helptext.ExitCode(err), true
}

// Waves runs `ask --waves <plan>` on the raw args; the cli sets it.
var Waves = func([]string) int { return 2 }

// Reap starts the silent cleanup of a real ask and returns its join; the cli sets it.
var Reap = func() func() { return func() {} }

// envFallback is the process or vault fallback mode; unset is router.BareFallback (agents for a bare top-level ask).
func envFallback(ctx context.Context) string {
	mode, origin := router.EffectiveFallback(ctx, "", providers.CustomEnv())
	if origin == "default" {
		return router.BareFallback(ctx)
	}
	return mode
}

// runCtx is Cmd under ctx, whose run values (a parent dispatch id) the new dispatch inherits.
func runCtx(ctx context.Context, args []string, out io.Writer) int {
	return Dispatch(ctx, Request{Args: args}, out)
}

// runAsk executes a non-pipeline Request through the ask setup phases and execution engine.
func runAsk(ctx context.Context, req Request, carried string, out io.Writer) (exit int) {
	fs, f, args, pos, code, done := parseRequest(req, out)
	if done {
		return code
	}
	r := (&askRun{args: args, pos: pos, carryVerify: carried, reqOv: req.Overlay, hasReqOv: req.hasOverlay()}).takeFlags(fs, f)
	c := &r.conf
	if !r.typed("fallback") {
		c.fallback = envFallback(ctx)
		if !router.ValidFallback(c.fallback) {
			return failAskTo(out, f.format, c.name, fmt.Errorf("%s=%q unknown (%s)", router.EnvFallback, c.fallback, strings.Join(route.FallbackModes, "|")), 2)
		}
	}
	if remote.IsSelf(c.host) { // --host naming this machine runs here
		c.host = ""
	}
	if f.format == helptext.Text {
		masked := maskedOut(out)
		defer func() { exit = closeAskOutput(masked, exit) }()
		out = masked
	}
	if f.action != "" { // a typed no-model step: no routing, no agent
		return runAction(ctx, r, out)
	}
	if f.dryRun { // a dry-run pick gets one peek mark, the workspace's included
		ctx = agent.PeekContext(ctx)
	} else {
		defer Reap()() // dryness is final once flags and spec/stdin parse; a dry run reaps nothing
	}
	var stopCache func()
	ctx, stopCache = agent.WithWorkspaceCache(ctx)
	defer stopCache()
	ctx = agent.WithDispatchPreparation(ctx)
	r.ctx, r.out = withContract(withPlanTask(ctx, f.planTask), f.contract), out
	for _, phase := range []func() (int, bool){r.config, r.prelude, r.mergeFlags, r.selectAgent, r.carryMode, r.dispatchMode, r.resolveRecord, r.checkArm, r.resolveLead, r.export} {
		if code, done := phase(); done {
			return code
		}
	}
	return r.execute()
}

var checkAncestry = agent.CheckAncestorDispatch

// markTyped records a model typed on this run; auto asks for rotation and pins nothing.
func markTyped(keys *flag.FlagSet, c *runConf) {
	if helptext.Explicit(keys, "model") {
		auto := agent.IsAuto(c.model)
		c.modelTyped = c.model != "" && !auto
	}
	c.timeoutTyped = c.timeoutTyped || helptext.Explicit(keys, "timeout")
}

// defaultTools turns tools on when neither tools nor noTools was typed; a --job/--retry record then sets its own.
func defaultTools(keys *flag.FlagSet, c *runConf) {
	if !c.noTools && !helptext.Explicit(keys, "tools") {
		c.tools = true
	}
}

func (r *askRun) fail(err error, code int) (int, bool) {
	return failAskTo(r.out, r.f.format, r.conf.name, err, code), true
}

// config loads the overlay once: a typed one's per-run keys type their flags, a stored one folds under them.
func (r *askRun) config() (int, bool) {
	var err error
	if r.ctx, err = jobAncestry(r.ctx, r.f.job); err != nil { // first: the overlay read must see the parent's fence
		return r.fail(err, 1)
	}
	if r.f.recover && r.f.retry != "" {
		if r.ctx, err = recoveryFence(r.ctx, r.f.retry); err != nil {
			return r.fail(err, 1)
		}
	}
	busy := ""
	if r.stdinTaken() {
		busy = "stdin is the overlay, so give the task as an argument"
	}
	ov, typed, inherited, err := r.loadRequestOverlays(busy)
	if err == nil {
		r.inherited = inherited
		err = takeConfig(r, ov, typed)
	}
	if err != nil {
		return r.fail(err, 2)
	}
	r.conf.runner = cmp.Or(r.conf.runner, r.ov.Runner)
	r.ov.Runner = r.conf.runner // carryOverlay hands it to piRunnerAsked
	markTyped(r.keys, &r.conf)  // after typeOverlay: an overlay model or timeout is typed like its flag
	defaultTools(r.keys, &r.conf)
	return 0, false
}

// confinementValue is the fence: overlay's provider[:profile], else a replayed record's; typed route flags drop that.
func confinementValue(r *askRun) (route.Route, error) {
	rec := r.recCoworker
	if r.flagRoute {
		rec = route.Route{}
	}
	return recordConfinement(r.ov.Confinement(), rec)
}

// takeConfig settles the route unit whole and types a typed overlay; a flag and key may repeat a value, never differ.
func takeConfig(r *askRun, ov, typed agentconfig.Overlay) error {
	r.ov = ov
	if err := r.remoteWithHost(); err != nil {
		return err
	}
	f, c := r.f, &r.conf
	fr := flagRoute(c)
	r.flagRoute = !fr.IsZero()
	cmdTyped := r.hasTypedOverlay()
	fence := !cmdTyped && proc.Value(r.ctx, route.OverlayVar) != "" // inherited from a parent dispatch
	r.typedOv = typed
	if cmdTyped {
		if err := flagConflict(r.keys, c, f.identity, fr, typed); err != nil {
			return err
		}
		r.ovTyped = true
		r.projected = typeOverlay(r.keys, typed, nil, true)
	}
	if r.flagRoute && !fence && (!cmdTyped || typed.Provider == "") { // a stored unit yields; a typed one agreed
		r.ov, r.inherited = r.ov.WithoutRoute(), r.inherited.WithoutRoute()
	}
	r.projected = append(r.projected, typeInherited(r.keys, r.ov, nil)...)
	r.ov.Fold(r.keys) // what is left untyped: the stored layer's settings
	return nil
}

// typeInherited types ov's run keys none typed holds (retype: keys a --retry re-sets over the record).
func typeInherited(keys *flag.FlagSet, ov agentconfig.Overlay, retype []string) []string {
	ov.Model, ov.Effort, ov.Fallback, ov.Runner, ov.Host, ov.Agent, ov.Agents = "", "", "", "", "", "", nil
	typedHere := func(n string) bool { return helptext.Explicit(keys, n) && !slices.Contains(retype, n) }
	if typedHere("tools") || typedHere("no-tools") {
		ov.Tools, ov.NoTools = nil, nil // a stored half never refuses a typed flag
	}
	return typeOverlay(keys, settleTools(ov), retype, false)
}

// LoadOverlay is the stored overlay ($COWORKER_OVERLAY, else the vault's) with --overlay value laid over it.
func LoadOverlay(ctx context.Context, value, busy string) (agentconfig.Overlay, error) {
	ov, _, _, err := LoadOverlays(ctx, value, busy)
	return ov, err
}

// LoadOverlays returns the merged, typed, and inherited overlays; "-" fails with busy when set.
func LoadOverlays(ctx context.Context, value, busy string) (merged, typed, inherited agentconfig.Overlay, err error) {
	stored := agentconfig.DispatchOverlayContext(ctx, "")
	switch {
	case busy != "" && cmp.Or(value, stored) == "-":
		from := "--overlay -"
		if value == "" {
			from = route.OverlayVar + "=-"
		}
		return merged, typed, inherited, errors.New(from + ": " + busy)
	case value != "" && stored == "-":
		return merged, typed, inherited, errors.New(route.OverlayVar + "=- with --overlay: stdin is read once, drop one")
	}
	base, err := agentconfig.LoadOverlayFrom(ctx, stored, os.Stdin, false)
	base = localHost(base)
	if err != nil || value == "" {
		return base, typed, base, err
	}
	if typed, err = agentconfig.LoadOverlayFrom(ctx, value, os.Stdin, true); err != nil {
		return merged, agentconfig.Overlay{}, base, err
	}
	if merged, err = base.Derive(settleTools(typed), agentconfig.HopAppend); err != nil {
		return merged, typed, base, fmt.Errorf("overlay: %w", err)
	}
	merged.Schema = cmp.Or(merged.Schema, typed.Schema)
	return localHost(merged), localHost(typed), base, nil
}

// localHost is o with a host naming this machine cleared: it runs here, like --host.
func localHost(o agentconfig.Overlay) agentconfig.Overlay {
	if remote.IsSelf(o.Host) {
		o.Host = ""
	}
	return o
}

// remoteWithHost refuses an overlay remote on a run that goes to --host (typed, or restored from a record).
func (r *askRun) remoteWithHost() error {
	if r.ov.Remote != "" && r.conf.host != "" {
		return fmt.Errorf("overlay %w", agentconfig.ErrRemoteWithHost)
	}
	return nil
}

// export runs once every usage check has passed: the overlay's egress host, and the document for --job relaunches.
func (r *askRun) export() (int, bool) {
	err := r.remoteWithHost()
	if err == nil {
		r.ctx, err = overlayEgress(r.ctx, r.ov.Remote)
	}
	if err == nil {
		r.ctx, err = carryOverlay(r.ctx, carried(r.ov))
	}
	if err == nil { // the merged layers can outgrow the cap each one met: the --job child must read it back
		_, err = agentconfig.LoadOverlayContext(r.ctx, "", nil)
	}
	if err != nil {
		return r.fail(err, 2)
	}
	return 0, false
}

// carried is ov less the per-run text a child never inherits: the record holds it, and the env doc stays under its cap.
func carried(ov agentconfig.Overlay) agentconfig.Overlay {
	ov.SystemPrompt, ov.AppendSystemPrompt, ov.OutputSchema, ov.DebugFile, ov.Agents = "", "", "", "", nil
	return ov
}

// stdinTaken reports the task, a batch or a framed prompt already reading stdin.
func (r *askRun) stdinTaken() bool {
	f := r.f
	return f.stdinFramed || f.batchSrc == "-" || f.brief == "-" || (taskFromStdin(r.pos) && f.retry == "" && f.job == "" && !f.live)
}

// taskFromStdin reports no task positional, or a lone "-".
func taskFromStdin(task []string) bool {
	return len(task) == 0 || (len(task) == 1 && task[0] == "-")
}

// prelude validates the flags.
func (r *askRun) prelude() (int, bool) {
	f, c := r.f, &r.conf
	var err error
	if f.pack, err = askPack(r.fs, f, c.host); err != nil {
		return r.fail(err, 2)
	}
	if err := cmp.Or(checkTypedRoute(f, c, proc.Value(r.ctx, route.OverlayVar)), dryCombos(f), runnerCheck(c.runner), poolCheck(c.pool), agentid.ValidEffort(c.name, c.effort), tierCheck(f, c.tier), planTaskCheck(f), contractHostCheck(f, c.host), askCheckFlags(c.env, c.keepEnv, f.format, c.fallback, f.background, f.job, c.tools, c.noTools)); err != nil {
		return r.fail(err, 2)
	}
	if f.save != "" && (f.background || f.live || f.batchSrc != "") {
		return r.fail(errors.New("--save needs a foreground run: not with --background, --live or --batch"), 2)
	}
	if r.schema, err = resolveOutputSchema(c.outputSchema); err != nil {
		return r.fail(err, 2)
	}
	return 0, false
}

func poolCheck(pool string) error {
	if pool != "" && !agent.IsPool(pool) {
		return fmt.Errorf("--pool %q unknown (%s)", pool, strings.Join(agent.PoolNames, "|"))
	}
	return nil
}

// tierCheck refuses a tier outside the tier list, or on a run that sizes more than one task.
func tierCheck(f *askFlags, tier string) error {
	switch {
	case tier == "":
		return nil
	case !slices.Contains(agent.TierNames(), tier):
		return fmt.Errorf("--tier %q unknown (%s)", tier, strings.Join(agent.TierNames(), "|"))
	case f.batchSrc != "" || f.live || f.loop || f.loopResume != "":
		return errors.New("--tier sizes one task: not with --batch, --live or --loop (put a Tier: line in each brief)")
	}
	return nil
}

var ancestorContext = agent.AncestorContext

// jobAncestry checks ancestry and installs the recovered parent values, except for a --job child, already checked.
func jobAncestry(ctx context.Context, job string) (context.Context, error) {
	if job != "" {
		return ctx, nil
	}
	if err := checkAncestry(ctx); err != nil {
		return ctx, err
	}
	return ancestorContext(ctx), nil
}

// codeModeType turns code mode on for the coworker type, typed so the canonical argv carries it.
func codeModeType(keys *flag.FlagSet, ref string, c *runConf) {
	if ref == agentid.CoworkerType && c.codemode == "" {
		_ = keys.Set("codemode", "on")
	}
}

// selectAgent resolves the --agent selector and checks the flag combinations it enables.
func (r *askRun) selectAgent() (int, bool) {
	f, c := r.f, &r.conf
	var err error
	if r.defs, err = parseAgentDefs(string(c.agents), c.host); err != nil {
		return r.fail(err, 2)
	}
	r.ref = c.name
	if r.ag, r.persona, err = agent.SelectAgent(r.ref, r.defs); err != nil {
		return r.fail(err, 2)
	}
	c.name = r.ag
	codeModeType(r.keys, r.ref, c)
	if err := resolveCodemode(c, r.codemodeRoute()); err != nil {
		return r.fail(err, 2)
	}
	if err := askCheckCombos(r, c.name, f.live, r.persona != nil, c.host, f.background, f.job, f.batchSrc, len(c.env) > 0); err != nil {
		return r.fail(err, 2)
	}
	if err := overlayLocal(r.ov, f.live, c.host); err != nil {
		return r.fail(err, 2)
	}
	if err := r.ov.CheckCloudAgent(c.name); err != nil {
		return r.fail(err, 2)
	}
	if c.host != "" && c.provider != "" { // remote ask carries --profile, never a --provider lead
		return r.fail(errors.New("--host cannot be combined with --provider: name the far side's profile with --profile"), 2)
	}
	return 0, false
}

// checkArm applies the overlay's confinement for the agent and refuses flags leaving it (exit 2; preflight: 1).
func (r *askRun) checkArm() (int, bool) {
	f, c := r.f, &r.conf
	r.ctx = providers.WithIdentity(r.ctx, f.identity)
	agent.SetWorkspaceCacheContext(r.ctx)
	value, err := confinementValue(r)
	if err != nil {
		return r.fail(err, 2)
	}
	value = r.poolValue(cmp.Or(value, typedArm(f, c)))
	agentName, batchLines := confineAgent(r.ov, f, r.ag)
	picks := armAutoPick(r.ctx, value)
	fallback := c.fallback
	if !r.swap && typedModel(c.model) { // an env default never moves a typed model to another agent or arm (R8)
		fallback, c.fallback = route.FallbackNone, route.FallbackNone
	}
	moves := r.typedStart(value, fallback)
	before := r.ctx
	ownUnit := r.origins().Of("unit") == agentconfig.OriginFlag
	// applied here, not in export: CheckArm, ConfineLead and resolveLead read the confinement from the run's values
	ctx, err := ApplyRouteOverlay(r.ctx, value, c.profile, agentName, c.model, fallback)
	if err != nil {
		return refuse(r, err, fallback)
	}
	r.ctx = ctx
	r.markAuto(picks, moves)
	if r.ctx, err = withEndpoint(r.ctx, r.ov.Route()); err != nil {
		return r.fail(err, 2)
	}
	if err := cmp.Or(checkNative(r.nativeFenceCtx(ownUnit, before), c.native), CheckArm(r.ctx, r.ag, c.profile, c.provider, c.model, c.direct)); err != nil {
		return r.fail(err, 2)
	}
	if !batchLines {
		r.confined = confineLead(r.ctx, r.ag, c) || r.confined
	}
	return 0, false
}

// nativeFenceCtx is the context --native checks against: the inherited fence alone when a flag typed the run's unit.
func (r *askRun) nativeFenceCtx(ownUnit bool, before context.Context) context.Context {
	if ownUnit {
		return withValues(before, proc.Values{route.OverlayVar: r.inherited.Doc()})
	}
	return r.ctx
}

// markAuto records an auto-picked workspace, including a replay that keeps the recorded route rather than a new fence.
func (r *askRun) markAuto(picks, moves bool) {
	picks = picks || moves // a typed start retries on the next workspace after a rate limit, like auto
	retryAuto := r.f.retry != "" && r.replayed.AutoArm && !r.flagRoute && r.ov.Confinement().IsZero()
	if !picks && !r.jobAutoArm() && !retryAuto {
		return
	}
	r.auto = router.ArmProfileContext(r.ctx)
	if !picks {
		r.ctx = agent.WithAutoFailover(r.ctx, router.RouteDatabricks)
	}
}

// refuse fails a route refusal; a well-formed ask (exit 1, not --dry-run) also leaves its failed record.
func refuse(r *askRun, err error, fallback string) (int, bool) {
	code := ApplyCode(err)
	if code == 1 && !r.f.dryRun {
		recordRefusal(r, err, fallback)
	}
	return r.fail(err, code)
}

// recordRefusal concludes a job's record, else records a single task with a prompt; a --batch base refusal has none.
func recordRefusal(r *askRun, err error, fallback string) {
	f, c := r.f, &r.conf
	if r.jobRec != nil {
		agent.RecordRefusal(r.ag, r.jobRec.Request, r.jobRec, err)
		return
	}
	if f.batchSrc != "" || f.live {
		return
	}
	_, prompt, perr := r.readPrompt()
	if perr != nil || strings.TrimSpace(prompt) == "" {
		return
	}
	c.timeout = askTimeoutFor(r.keys, r.ov, c.timeout, f.retry, f.job, c.tools, c.model, prompt)
	req, rerr := r.request(prompt)
	if rerr != nil {
		return
	}
	req.Fallback = fallback
	agent.RecordRefusal(r.ag, req, nil, err)
}

// poolValue is value, or the pool confinement for --provider databricks alone, a pool pin, or a model the pin lacks.
func (r *askRun) poolValue(value route.Route) route.Route {
	c := &r.conf
	r.swap = r.typed("fallback") && c.fallback != route.FallbackNone
	auto := route.Route{Provider: router.RouteDatabricks, Profile: route.AutoArm}
	c.native = ownLoginNative(r.ag, c, value)
	switch {
	case !value.IsZero() || c.profile != "" || c.host != "" || r.jobRec != nil || c.native:
	case c.provider == router.RouteDatabricks:
		c.provider = ""
		return auto
	case pinMoves(r):
		return auto
	case poolPinned(r):
		return storedWorkspace(r, auto)
	}
	return value
}

// defaultSpreads reports an untyped ask whose first hop is a Databricks row: it takes the auto pick.
func defaultSpreads(r *askRun) bool {
	if r.pinnedNone() || r.heldAsk() {
		return false
	}
	reg, err := providers.Load()
	if err != nil {
		return false
	}
	q, _, err := agent.RunQuery(r.ctx, reg, agent.ModelQuery{Agent: r.ag, Model: r.conf.model}, "")
	profile := q.Profile
	if profile == "" && err == nil { // a typed model names no row: the session's lead for the agent runs it
		profile, _, err = agent.LeadFor(agent.RouteReq{Agent: r.ag, Model: r.conf.model})
	}
	row := reg.Row(profile)
	return err == nil && row != nil && row.Preset == providers.PresetDatabricks && !agent.OwnLogin(reg, r.ag, profile)
}

// heldAsk reports a live, background, resumed, retried or job launch: it keeps its route.
func (r *askRun) heldAsk() bool {
	f := r.f
	return f.live || f.background || f.session != "" || f.retry != "" || f.job != ""
}

// pinnedNone reports a typed model under a typed fallback none: the run stays on its route.
func (r *askRun) pinnedNone() bool {
	return r.typed("fallback") && r.conf.fallback == route.FallbackNone && typedModel(r.conf.model)
}

// poolPinned reports an unled, unbatched run on a stored pool pin, including held runs.
func poolPinned(r *askRun) bool {
	c := &r.conf
	return c.provider == "" && r.f.batchSrc == "" && agent.PoolPicks(r.ag, c.model, false)
}

// storedWorkspace is the pool pick, except a live or resumed run stays on databricks:<its session's workspace>.
func storedWorkspace(r *askRun, pool route.Route) route.Route {
	reg, err := providers.Load()
	if err != nil || !r.f.live && r.f.session == "" {
		return pool
	}
	q, _, err := agent.RunQuery(r.ctx, reg, agent.ModelQuery{Agent: r.ag}, "")
	if err != nil || q.Profile == "" {
		return pool
	}
	return route.Route{Provider: router.RouteDatabricks, Profile: q.Profile}
}

// pinMoves reports an unled, unbatched run off its pin: a typed model the pin lacks, or a Databricks default.
func pinMoves(r *askRun) bool {
	c := &r.conf
	if c.provider != "" || r.f.batchSrc != "" {
		return false
	}
	return !r.swap && typedModel(c.model) && r.pinLacks(c.model) || defaultSpreads(r)
}

// confineAgent is the agent the confinement is applied for ("" when each batch line confines its own), and that flag.
func confineAgent(ov agentconfig.Overlay, f *askFlags, ag string) (string, bool) {
	if f.batchSrc != "" && ov.Provider != router.RouteDatabricks { // confineLine does each line's agent
		return "", true
	}
	return ag, false
}

// withEndpoint lays the unit's endpoint on ctx's confinement of the same provider: the whole unit reaches ctx.
func withEndpoint(ctx context.Context, unit route.Route) (context.Context, error) {
	if unit.Endpoint == "" {
		return ctx, nil
	}
	own, err := agentconfig.LoadOverlayContext(ctx, "", nil)
	if err != nil || own.Provider != unit.Provider || own.Profile == "" || own.Endpoint == unit.Endpoint {
		return ctx, err
	}
	own.Endpoint = unit.Endpoint
	if err := own.Route().Validate(); err != nil {
		return ctx, err
	}
	return withValues(ctx, proc.Values{route.OverlayVar: own.Doc()}), nil
}

// ApplyCode is the exit code for an ApplyRouteOverlay error: a preflight refusal is 1, the rest usage errors.
func ApplyCode(err error) int {
	if _, ok := errors.AsType[*agent.PreflightError](err); ok {
		return 1
	}
	return 2
}

// confineLead narrows the provider and lead to the overlay's confinement, reporting whether either changed.
func confineLead(ctx context.Context, ag string, c *runConf) bool {
	profile, provider := router.ConfineLeadContext(ctx, ag, c.profile, c.provider)
	changed := profile != c.profile || provider != c.provider
	c.profile, c.provider = profile, provider
	return changed
}

// recordConfinement is the overlay's confinement, else a replayed record's: a retired value errs.
func recordConfinement(own, rec route.Route) (route.Route, error) {
	if !own.IsZero() || rec.IsZero() || rec.Provider == "default" { // an old record's "default" is none
		return own, nil
	}
	if err := rec.CheckProvider(); err != nil {
		return route.Route{}, fmt.Errorf("the replayed record ran under route %q, which no longer exists: pass --overlay with a provider", route.Join(rec.Provider, rec.Profile))
	}
	return rec, nil
}

// fenceTyped: a typed --overlay or route flag confined the run; a --job relaunch keeps what its record says.
func (r *askRun) fenceTyped() bool {
	if r.jobRec != nil {
		return r.jobRec.Request.FenceTyped
	}
	o := r.origins()
	return o.Typed("unit") && !r.ov.Confinement().IsZero() || o.Typed("fence")
}

// fallbackDefaulted: --fallback was not typed, and a --job/--retry replay's record says its mode was a default too.
func (r *askRun) fallbackDefaulted() bool {
	untyped := r.keys != nil && !r.typed("fallback")
	return untyped && (r.f.retry == "" && r.f.job == "" || r.replayed.FallbackDefaulted)
}

// resumeModel keeps a resumed session's model and row; a typed model wins, a replay keeps the record's own route.
func resumeModel(f *askFlags, c *runConf) {
	if c.model != "" {
		return
	}
	profile, model := agent.SessionModel(f.session)
	c.model = model
	if f.retry == "" && f.job == "" {
		c.profile = cmp.Or(c.profile, profile)
	}
}

// codemodeRoute is the unit the run will apply: the overlay's, or the confinement a --retry/--job record restores.
func (r *askRun) codemodeRoute() route.Route {
	rt := r.ov.Route()
	if v, err := confinementValue(r); err == nil && !v.IsZero() {
		rt.Provider, rt.Profile = v.Provider, v.Profile
	}
	return rt
}

// resolveCodemode settles c.codemode and its reason for the resolved agent and route, noting a fall back to off.
func resolveCodemode(c *runConf, rt route.Route) (err error) {
	direct := directRoute(cmp.Or(c.provider, rt.Provider), cmp.Or(c.profile, rt.Profile))
	c.codemode, c.codemodeReason, err = validateCodemode(c.codemode, c.name, c.runner, c.tools, direct)
	noteCodemodeOff(c.name, c.codemodeReason)
	return err
}

// origins computes where each key of the run's overlay came from; nothing stores the result.
func (r *askRun) origins() agentconfig.Provenance {
	typed := agentconfig.Overlay{}
	if r.ovTyped {
		typed = r.typedOv
	}
	return agentconfig.Origins(r.flagOverlayKeys(), typed, r.inherited, r.ov)
}

// request is batchBase plus the single-task fields.
func (r *askRun) request(prompt string) (agent.RunOptions, error) {
	f, c := r.f, &r.conf
	if f.retry == "" && f.job == "" { // a replayed record keeps its own verify
		f.verify = cmp.Or(f.verify, r.carryVerify)
	}
	o, err := r.batchBase()
	if err != nil {
		return o, err
	}
	o.Prompt, o.SessionID, o.Attach, o.DebugFile, o.Pack, o.Agent = prompt, f.session, []string(f.attach), c.debugFile, f.pack, r.ref
	o.Persona, o.Fallback, o.Native, o.Host, o.Rubric, o.Background = r.persona, c.fallback, c.native, c.host, f.rubric, f.background
	o.AutoArm, o.Verify = r.auto != "", f.verify
	return o, nil
}

// routesItself: a record (no route flag typed), the --host end, or no profile/provider leaves the lead to Prepare.
func (r *askRun) routesItself() bool {
	typed := r.typed("profile") || r.typed("provider") || r.typed("fallback") || r.confined
	return !typed || r.conf.host != "" || (r.conf.profile == "" && r.conf.provider == "")
}

// resolveLead turns route flags typed on this command line into a routed lead (agent.LeadFor); a pin keeps --profile.
func (r *askRun) resolveLead() (int, bool) {
	lead, err := narrowLead(r.ag, r.f, &r.conf, !r.routesItself(), fencedWorkspace(r.ctx, &r.conf))
	if err != nil {
		return r.fail(err, 2)
	}
	r.lead = cmp.Or(lead, r.lead)
	return 0, false
}

// fencedWorkspace is the workspace the run's confinement names for a provider-only --provider databricks ask, else "".
func fencedWorkspace(ctx context.Context, c *runConf) string {
	if c.provider != router.RouteDatabricks || c.profile != "" {
		return ""
	}
	if p := router.ArmProfileContext(ctx); p != route.AutoArm {
		return p
	}
	return ""
}

// narrowLead routes c's provider/profile (a fenced workspace first) into a lead and c.profile when routed.
func narrowLead(ag string, f *askFlags, c *runConf, routed bool, fenced string) (string, error) {
	if !routed {
		return "", nil
	}
	fallback := c.fallback
	if f.session != "" { // a resumed session runs one hop
		fallback = route.FallbackNone
	}
	q := agent.RouteReq{Agent: ag, Model: c.model, Profile: cmp.Or(c.profile, fenced), Provider: c.provider, Fallback: fallback}
	lead, provider, err := routedLead(q, agent.VaultAgentIsClaude(ag) || f.live)
	if err != nil {
		return "", err
	}
	c.profile = provider
	return lead, nil
}
