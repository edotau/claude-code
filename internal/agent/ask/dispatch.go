package ask

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	usagepkg "github.com/edotau/claude-code/internal/dev/usage"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/remote/network/remote"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// RouteFlags holds the ask flags the wave runner shares: --overlay and --fallback.
type RouteFlags struct{ fallback, overlay string }

// RouteFlagNames are the route flags ask, waves and gateway register with the same help text.
var RouteFlagNames = []string{"model", "profile", "provider", "fallback", "overlay"}

// RegisterRouteFlags adds the wave runner's route flags to fs through ask's own definitions.
func RegisterRouteFlags(fs *flag.FlagSet) *RouteFlags {
	r := &RouteFlags{}
	registerFallbackFlag(fs, &r.fallback)
	registerOverlayFlag(fs, &r.overlay)
	return r
}

// sharedRouteHelp is each RouteFlagNames entry's usage; fallback and overlay keep ask's own definitions.
var sharedRouteHelp = map[string]string{
	"model":    "alias (opus), version (opus-5-5) or wire id",
	"profile":  "profile, or session; leads, then the pin (--fallback none pins)",
	"provider": "lead on this provider's signed-in profile; falls back like --fallback",
}

// RegisterSharedRouteFlags registers the RouteFlagNames subset asked for, bound to dst in that order.
func RegisterSharedRouteFlags(fs *flag.FlagSet, names []string, dst ...*string) {
	for i, name := range names {
		switch name {
		case "fallback":
			registerFallbackFlag(fs, dst[i])
		case "overlay":
			registerOverlayFlag(fs, dst[i])
		default:
			fs.StringVar(dst[i], name, "", sharedRouteHelp[name])
		}
	}
}

// Args re-emits the route flags as a single --overlay document, so a child ask run routes as the caller did.
func (r *RouteFlags) Args() ([]string, error) {
	if r.overlay == "-" {
		return nil, errors.New("--overlay - reads stdin, which a batch child needs; pass a file or inline JSON")
	}
	if r.fallback == "" {
		if r.overlay == "" {
			return nil, nil
		}
		return []string{"--overlay", r.overlay}, nil
	}
	var base agentconfig.Overlay
	if r.overlay != "" {
		var err error
		if base, err = agentconfig.LoadOverlayFrom(context.Background(), r.overlay, nil, true); err != nil {
			return nil, err
		}
	}
	ov, err := base.Derive(agentconfig.Overlay{Fallback: r.fallback}, agentconfig.HopAppend)
	if err != nil {
		return nil, err
	}
	return []string{"--overlay", ov.Doc()}, nil
}

// FailSpawn finishes a record whose spawn failed so it never shows as running; a failed save joins the returned error.
func FailSpawn(rec *agent.Record, err error) error {
	cur, _, uerr := agent.UpdateRunning(rec.ID, func(r agent.Record) agent.Record { // only a still-running record
		r.Finish(wire.Result{}, err, time.Since(r.Time))
		return r
	})
	if errors.Is(uerr, os.ErrNotExist) { // never saved: write it settled
		rec.Finish(wire.Result{}, err, time.Since(rec.Time))
		uerr = rec.Save()
	} else if uerr == nil {
		*rec = cur
	}
	if uerr != nil {
		err = errors.Join(err, fmt.Errorf("save failed dispatch %s: %w", rec.ID, uerr))
	}
	return err
}

// RouteRefresh re-fetches a stale account for a pick; a var so tests stay offline.
var RouteRefresh = usagepkg.RefreshAccount

// NewClient builds the dispatch client; RouteRefresh is the offline-able account refresh.
func NewClient() *agent.Client {
	return agent.NewClient(router.RuleClassifier{}.Alias, RouteRefresh,
		func(s string) { fmt.Fprintln(os.Stderr, "ask:", s) })
}

// applyRecordTo copies a logged dispatch's request onto r's settings via ReplayOverlay; env notes go to errw.
func (r *askRun) applyRecordTo(rec agent.Record, errw io.Writer) error {
	ov, _, err := rec.ReplayOverlay(nil, agentconfig.Overlay{})
	if err != nil {
		return err
	}
	f, c, u := r.f, &r.conf, ov.Route()
	name := rec.Agent
	if name == agentid.Pi { // a coworker job records the pi runner; --agent takes the coworker type, never a runner
		name = agentid.CoworkerType
	}
	c.name, c.profile, c.model, c.effort = name, replayedProfile(rec.Request.Provider, u), cmp.Or(ov.Model, rec.Request.Model), rec.Request.Effort
	f.workdir, f.session, c.tools, c.timeout = rec.Request.WorkDir, rec.Request.SessionID, rec.Request.Tools, rec.Request.Timeout
	f.attach, c.autonomous, c.fleet, c.enableMemory = attachFlag(rec.Request.Attach), rec.Request.Autonomous, rec.Request.Fleet, rec.Request.EnableMemory
	c.keepEnv, c.direct, c.noTools = rec.Request.KeepEnv, rec.Request.Direct, rec.Request.NoTools
	c.noPersist, c.debugFile = rec.Request.NoPersist, rec.Request.DebugFile
	c.systemPrompt, c.appendSystemPrompt, c.outputSchema = rec.Request.SystemPrompt, rec.Request.AppendSystemPrompt, rec.Request.OutputSchema
	c.host, c.codemode, f.verify = rec.Host, rec.Request.Codemode, rec.Request.Verify
	if rec.Request.Runner != "" { // records from before the field keep this run's runner
		c.runner = rec.Request.Runner
	}
	if len(rec.Request.GoogleTools) > 0 {
		c.googleTools = strings.Join(rec.Request.GoogleTools, ",")
	}
	c.native, f.pack, r.persona = rec.Request.Native, rec.Request.Pack, rec.Request.Persona
	if fb := cmp.Or(ov.Fallback, rec.FallbackPolicy); fb != "" { // records from before the field keep this run's default
		c.fallback = fb
	}
	if !u.IsZero() { // the workspace the run was confined to; an overlay provider still wins (checkArm)
		r.recCoworker = u
	}
	if len(rec.Request.EnvNames) > 0 {
		fmt.Fprintf(errw, "ask: the logged run set env %s; values are not stored, so pass --env or --overlay again\n", strings.Join(rec.Request.EnvNames, ","))
	}
	return nil
}

// replayedProfile is the profile a replay leads on: a recorded one follows the unit that answered, unset stays unset.
func replayedProfile(recorded string, u route.Route) string {
	if recorded == "" || u.Profile == "" || u.Profile == route.AutoArm {
		return recorded
	}
	return u.Profile
}

// piRunnerTyped: this line typed runner pi, which cannot carry a recorded --user identity.
func (r *askRun) piRunnerTyped() bool {
	return r.conf.runner == route.RunnerPi && (r.typed("runner") || r.typedOv.Runner != "")
}

// mergeRecordOverlay replays rec's stored overlay limits and unit under any keys typed on this command line.
func (r *askRun) mergeRecordOverlay(rec agent.Record) error {
	typed := agentconfig.Overlay{}
	if r.ovTyped {
		typed = r.typedOv
	}
	ov, _, err := rec.ReplayOverlay(r.flagOverlayKeys(), typed)
	if err != nil {
		return err
	}
	limits := agentconfig.Overlay{MaxChildren: ov.MaxChildren, MaxTreeTokens: ov.MaxTreeTokens,
		MaxDepth: ov.MaxDepth, BudgetUSD: ov.BudgetUSD, BudgetCredits: ov.BudgetCredits}
	if r.ov, err = r.ov.Derive(limits, agentconfig.HopFallback); err != nil {
		return err
	}
	if !r.flagRoute && (!r.ovTyped || r.typedOv.Route().IsZero()) {
		r.ov.Endpoint = cmp.Or(r.ov.Endpoint, ov.Endpoint)
		r.ov.Account = cmp.Or(r.ov.Account, ov.Account)
	}
	if !helptext.Explicit(r.fs, "user") { // --user is what reaches the credentials: a typed overlay's beats the record's
		r.f.identity = cmp.Or(typed.Identity, providers.UserIdentity(rec.Request.Identity))
		if !r.flagRoute && !r.piRunnerTyped() { // a typed route is a new unit; a typed pi runner takes no recorded identity
			r.f.identity = cmp.Or(r.f.identity, ov.Identity)
		}
	}
	return nil
}

func (r *askRun) flagOverlayKeys() []string {
	var keys []string
	for _, name := range r.f.cli {
		if k, ok := askKeys[name]; ok {
			keys = append(keys, k)
		}
	}
	return keys
}

// retypeOverlay sets the typed --overlay's and parent fence's keys again after a --retry re-parse.
func (r *askRun) retypeOverlay() {
	if r.ovTyped {
		typeOverlay(r.keys, r.typedOv, r.projected, true)
	}
	typeInherited(r.keys, r.ov, r.projected) // the parent's fence keys beat the record; typed flags beat both
	if r.ov.Timeout != "" && !r.origins().Typed("timeout") {
		r.conf.timeoutTyped = false // an inherited deadline replaced the record's, typed or not
	}
}

// resolveRecord reads the task and applies a --job or --retry record over the flags.
func (r *askRun) resolveRecord() (int, bool) {
	f, c := r.f, &r.conf
	r.prompt = strings.Join(r.pos, " ")
	typedTools := c.googleTools
	if rc, done := r.applyRecord(); done {
		return rc, true
	}
	c.googleTools = cmp.Or(typedTools, c.googleTools) // a typed list beats the record's
	var err error
	markTyped(r.keys, c) // again: applyRecord loaded the record's model; a model typed on this run beats it
	resumeModel(f, c)
	if rc, done := r.guardResubmit(); done {
		return rc, true
	}
	if err := recordTools(f, c); err != nil {
		return r.fail(err, 2)
	}
	if r.ref, r.ag, err = askReselect(r.ref, r.ag, &c.name, &r.persona, r.defs); err != nil {
		return r.fail(err, 2)
	}
	if err := resolveAskHost(r.ov, f, c); err != nil {
		return r.fail(err, 2)
	}
	r.ov.Runner = cmp.Or(c.runner, r.ov.Runner) // a replayed record's runner reaches the chain too
	if err := cmp.Or(finalGoogleTools(c, typedTools), r.replayCodemode()); err != nil {
		return r.fail(err, 2)
	}
	if c.outputSchema != "" { // re-resolve: a --retry/--job record may hold a resolved schema
		if r.schema, err = resolveOutputSchema(c.outputSchema); err != nil {
			return r.fail(err, 2)
		}
	}
	return 0, false
}

// replayCodemode rechecks --codemode after a --retry/--job record replaced the agent, route and mode.
func (r *askRun) replayCodemode() error {
	if r.f.retry == "" && r.f.job == "" {
		return nil
	}
	return resolveCodemode(&r.conf, r.codemodeRoute())
}

// recordTools refuses the tools pair a --job/--retry record completes.
func recordTools(f *askFlags, c *runConf) error {
	if err := askExclusive(f.background, f.job, c.tools, c.noTools); err != nil {
		return fmt.Errorf("%w: the replayed record sets one; type it off (--tools=false or --no-tools=false)", err)
	}
	return nil
}

// resumes reports whether a retry by agent name may reuse rec's session: its own, and one the agent saved.
func resumes(rec agent.Record, name string) bool {
	own := (rec.RanAs == "" || rec.RanAs == rec.Agent) && name == rec.Agent // never another agent's session
	return own && (rec.Agent != "pi" || rec.Request.SessionID != "")        // pi runs --no-session unless one was named
}

// applyRecord applies a --job record, else a --retry record under the overlay's fold.
func (r *askRun) applyRecord() (int, bool) {
	f := r.f
	var rc int
	var done bool
	if r.jobRec, rc, done = loadAskJob(r); done {
		return rc, true
	}
	if r.jobRec != nil {
		r.ctx = jobRetried(r.ctx, *r.jobRec)
		return r.takeRecordFence(r.jobRec.Request) // a --job record already holds the fold
	}
	if rc, done = loadAskRetry(r); done {
		return rc, true
	}
	if f.recover {
		if rc, done := r.recoverRetry(); done {
			return rc, true
		}
	}
	if rc, done := r.applyRetryRecord(); done {
		return rc, true
	}
	r.ov.Fold(r.keys) // the overlay beats a --retry record
	return 0, false
}

func (r *askRun) applyRetryRecord() (int, bool) {
	f, c := r.f, &r.conf
	if f.retry == "" {
		return 0, false
	}
	rec, err := agent.LoadRecord(f.retry)
	if err != nil {
		return r.fail(err, 1)
	}
	if err := r.mergeRecordOverlay(rec); err != nil {
		return r.fail(err, 2)
	}
	r.ctx = retryLineage(r.ctx, rec)
	if resumes(rec, c.name) && !f.recover && !helptext.Explicit(r.fs, "session") {
		f.session = cmp.Or(rec.SessionID, f.session)
	}
	return 0, false
}

// jobRetried makes a background retry's child replay the plan its parent took from the retried run.
func jobRetried(ctx context.Context, rec agent.Record) context.Context {
	if rec.RetryOf == "" {
		return ctx
	}
	return agent.WithRetried(ctx, agent.Retried{ID: rec.RetryOf, Plan: rec.RoutePlan})
}

// takeRecordFence restores a --job relaunch's typed flags, stored overlay limits, and parent document.
func (r *askRun) takeRecordFence(req agent.RunOptions) (int, bool) {
	if r.jobRec != nil {
		if err := r.mergeRecordOverlay(*r.jobRec); err != nil {
			return r.fail(err, 2)
		}
	}
	r.f.cli, r.inherited = req.TypedFlags, agentconfig.Overlay{}
	if req.InheritedOverlay == "" { // never the env: a relaunch's own context holds the parent's route, not its fence
		return 0, false
	}
	inherited, err := agentconfig.LoadOverlayFrom(r.ctx, req.InheritedOverlay, nil, false)
	if err != nil {
		return r.fail(fmt.Errorf("--job record: inherited overlay: %w", err), 2)
	}
	r.inherited = inherited
	return 0, false
}

// resolveAskHost re-checks the overlay against --host and resolves it; a --retry/--job record may carry a --host.
func resolveAskHost(ov agentconfig.Overlay, f *askFlags, c *runConf) error {
	if err := overlayLocal(ov, f.live, c.host); err != nil {
		return err
	}
	var err error
	if c.host, err = remote.ResolveAuto(c.host); err != nil { // here: a --retry re-parse may have typed auto again
		return fmt.Errorf("%s %w", remote.Flag, err)
	}
	if remote.IsSelf(c.host) { // --host naming this machine runs here
		c.host = ""
	}
	return nil
}

// loadAskJob loads a --job record for a background run continuation; rc/done are set only on an early return.
func loadAskJob(r *askRun) (rec *agent.Record, rc int, done bool) {
	f, c := r.f, &r.conf
	if f.job == "" {
		return nil, 0, false
	}
	claimed, err := agent.ClaimJob(f.job) // claims the record for this process
	if errors.Is(err, agent.ErrJobNotFresh) {
		return nil, failAskCode(f.format, c.name, err, 2), true
	}
	if err != nil {
		return nil, failAsk(f.format, c.name, err), true
	}
	if err := r.applyRecordTo(claimed, os.Stderr); err != nil {
		return nil, failAskCode(f.format, c.name, err, 2), true
	}
	c.modelTyped, c.timeoutTyped = claimed.Request.ModelTyped, claimed.Request.TimeoutTyped
	r.lead, r.replayed = claimed.Request.Lead, claimed.Request // the detached child leads with the profile the parent resolved
	r.prompt, f.rubric = claimed.Request.Prompt, ""
	return &claimed, 0, false
}

// loadAskRetry loads a --retry record, re-applies flags typed here, and marks r.ctx with the retried id and plan.
func loadAskRetry(r *askRun) (rc int, done bool) {
	f, c := r.f, &r.conf
	if f.retry == "" {
		return 0, false
	}
	rec, err := agent.LoadRecord(f.retry)
	if err != nil {
		return failAsk(f.format, c.name, err), true
	}
	// The logged request wins; only flags typed on this command line override it.
	if err := r.applyRecordTo(rec, os.Stderr); err != nil {
		return failAskCode(f.format, c.name, err, 2), true
	}
	c.modelTyped, c.timeoutTyped = rec.Request.ModelTyped, rec.Request.TimeoutTyped
	r.lead, r.replayed = replayedProfile(rec.Request.Lead, r.recCoworker), rec.Request // the routed lead is not a flag: the replay leads with it
	clearTyped(r)
	if _, err := helptext.ParseArgs(r.fs, r.args); err != nil { // re-apply explicit flags over the record
		return failAskCode(f.format, c.name, err, 2), true
	}
	r.typeLine()
	r.retypeOverlay() // before the cut-off move and the plan read them, like the flags just re-parsed
	if err := retryWorkdir(r.fs, &f.workdir, c.host, rec); err != nil {
		return failAskCode(f.format, c.name, err, 2), true
	}
	r.prompt, f.rubric = cmp.Or(r.prompt, rec.Request.Prompt), "" // a typed task replaces the logged one
	fmt.Fprintf(os.Stderr, "ask: retrying %s (%s, was %s)\n", rec.ID, rec.Agent, rec.Status)
	moved := moveOffCutoff(r, rec, os.Stderr, "")
	r.ctx = withPlanTask(r.ctx, cmp.Or(planTaskOf(r.ctx), rec.PlanTask)) // the retry counts against the same task
	r.ctx = agent.WithRetried(r.ctx, agent.Retried{ID: rec.ID, Plan: replayPlan(r.keys, rec, moved)})
	return 0, false
}

// replayPlan is rec's plan for its retry: a cut-off workspace never leads, a claude move is its runner (D5).
func replayPlan(keys *flag.FlagSet, rec agent.Record, moved bool) *agent.RoutePlan {
	if rec.RoutePlan == nil {
		return nil // a record from before route_plan replays as today
	}
	p := *rec.RoutePlan // PlanRoute reads only the replayed fields; slices are replaced, never mutated
	if rec.CutOff() {
		p.Pool, p.Admitted = nil, nil
	}
	if moved {
		p.Agent, p.Barred = agentid.Claude, "a cut-off retry runs claude's own CLI"
		p.Runners = []agent.Runner{{Kind: agent.RunnerCLI, Agent: agentid.Claude}}
	}
	if helptext.Explicit(keys, "runner") {
		p.Runners = nil
	}
	if helptext.Explicit(keys, "fallback") {
		p.Fallback = router.Policy{}
	}
	if helptext.Explicit(keys, "profile") || helptext.Explicit(keys, "provider") {
		p.Pool, p.Admitted, p.Fence, p.Fenced = nil, nil, route.Fence{}, false
	}
	return &p
}

// retryWorkdir pins a retry to the directory the run used (its cwd, tree, else repo) and checks it exists.
func retryWorkdir(fs *flag.FlagSet, workdir *string, host string, rec agent.Record) error {
	if helptext.Explicit(fs, "workdir") || host != "" { // a remote path is not checkable here
		return nil
	}
	dir := cmp.Or(rec.Cwd, rec.Request.WorkDir, rec.Tree, rec.Repo) // Cwd is absolute; a logged --workdir may be relative
	if dir == "" {
		return nil
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("--retry %s: the logged directory %s no longer exists; pass --workdir <dir> on the retry", rec.ID, dir)
	}
	*workdir = dir
	return nil
}

// keepReason names why a retry stays on its cut-off route, "" when it may move.
func keepReason(typedModel, noFallback bool, ran string) string {
	switch {
	case typedModel:
		return "a typed model; drop --model or add --agent claude to move it"
	case noFallback:
		return "--fallback none; add --agent claude to move it"
	case ran == "claude":
		return "claude failed; add --agent <other> to move it"
	}
	return ""
}

// moveOffCutoff sends a cut-off run's retry to claude when nothing typed pins the route, else says how to move.
func moveOffCutoff(r *askRun, rec agent.Record, errw io.Writer, ago string) (moved bool) {
	if !rec.CutOff() || rec.BudgetKind != "" || (ago == "" && r.typed("agent")) { // a resubmit always types --agent; a budget end never moves
		return false
	}
	c := &r.conf
	ran := cmp.Or(rec.RanAs, rec.Agent)
	auto := agent.IsAuto(c.model) // typed auto asks for rotation, not a pin
	typed, none := c.modelTyped || r.typed("model") && !auto, c.fallback == route.FallbackNone
	id := rec.ID + ago
	if why := keepReason(typed, none, ran); why != "" {
		fmt.Fprintf(errw, "ask: %s cut off (%s) on %s; this retry keeps it (%s)\n", id, rec.Cutoff, ran, why)
		return false
	}
	c.name, c.model, r.lead, r.recCoworker = "claude", "", "", route.Route{}
	force := "--agent " + ran + " forces the original"
	if ago != "" {
		force = "--model or --fallback none keeps the original"
	}
	fmt.Fprintf(errw, "ask: %s cut off (%s) on %s; retrying on claude (%s)\n", id, rec.Cutoff, ran, force)
	return true
}

// guardResubmit reads a plain ask's task early (stdin once) so a resubmit of a recent cutoff can leave its route.
func (r *askRun) guardResubmit() (int, bool) {
	f, c := r.f, &r.conf
	if f.retry != "" || f.job != "" || f.stdinFramed || f.live || r.persona != nil {
		return 0, false
	}
	prompt, err := ResolveAskPrompt(r.prompt)
	if err != nil {
		return failAsk(f.format, c.name, err), true
	}
	r.prompt = prompt // stdin is read once; execute takes it from here
	guardResubmit(r, prompt, os.Stderr, time.Now())
	return 0, false
}

// retryLineage rejoins the retried run's parent only within the caller's own tree, or top-level while it still runs.
func retryLineage(ctx context.Context, rec agent.Record) context.Context {
	if rec.Parent == "" {
		return ctx
	}
	_, values := agent.RunValues(ctx, nil)
	caller := values[proc.DispatchIDEnv]
	if caller == rec.ID { // agents send resumes a run as its own child
		return ctx
	}
	p, err := agent.LoadRecord(rec.Parent)
	if err != nil || (caller == "" && !p.Alive()) || (caller != "" && !inLineage(caller, rec.Parent)) {
		return ctx
	}
	// The parent's own depth, not the caller's, so the rerun lands at parent depth+1.
	depth := strconv.Itoa(p.Depth)
	return proc.WithValues(ctx, values.Merge(proc.Values{proc.DispatchIDEnv: rec.Parent, proc.DispatchDepthEnv: depth}))
}

// inLineage reports whether id is caller or one of its recorded ancestors.
func inLineage(caller, id string) bool {
	for n := 0; caller != "" && n < 64; n++ { // bounded so a corrupt parent cycle cannot spin
		if caller == id {
			return true
		}
		rec, err := agent.LoadRecord(caller)
		if err != nil {
			return false
		}
		caller = rec.Parent
	}
	return false
}

// guardResubmit applies moveOffCutoff to a plain ask whose agent, model and task cut off within the last hour.
func guardResubmit(r *askRun, prompt string, errw io.Writer, now time.Time) {
	e, ok := agent.RecentCutoff(agent.CutoffKey(r.conf.name, r.conf.model, prompt), now)
	if !ok {
		return
	}
	moveOffCutoff(r, agent.Record{ID: e.ID, Agent: e.Agent, Cutoff: e.Kind}, errw, " ("+now.Sub(e.Time).Truncate(time.Second).String()+" ago)")
}

// clearTyped drops the record's lead and attachments for flags typed on this command line; the re-parse sets them.
func clearTyped(r *askRun) {
	r.fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "profile", "provider": // an explicit route on this command line replaces the logged lead
			r.lead = ""
		case "attach":
			r.f.attach = nil
		}
	})
}

// recoverKey carries a *recoverClaim: the dispatch a --recover targets and whether this run holds its marker.
type recoverKey struct{}

type recoverClaim struct {
	from  string
	nonce string // the claim's attempt: this run's own, or the watchdog's, handed down in ResumeNonceEnv
	held  bool
	err   error // a failed adoption: the run must not start (startAsk reads it)
}

func recoverOf(ctx context.Context) *recoverClaim {
	c, _ := ctx.Value(recoverKey{}).(*recoverClaim)
	return c
}

// claimRecover takes the one recovery claim on a dispatch, or joins the watchdog's launching one by its nonce.
func claimRecover(ctx context.Context) error {
	c := recoverOf(ctx)
	if c == nil {
		return nil
	}
	rec, err := agent.LoadRecord(c.from)
	if err != nil {
		return err
	}
	if nonce := os.Getenv(agent.ResumeNonceEnv); nonce != "" {
		_ = proc.Unsetenv(agent.ResumeNonceEnv) // this run adopts it once; its children never inherit it
		if !rec.ClaimedBy(nonce) {
			return fmt.Errorf("dispatch %s: the watchdog's claim is gone", c.from)
		}
		c.nonce, c.held = nonce, true
		return nil
	}
	got, nonce, err := agent.ClaimResend(rec.ID) // gate and claim in one record-lock section (10.4)
	if errors.Is(err, agent.ErrHolderLive) {
		return cmp.Or(checkResumable(got), err)
	}
	if err != nil {
		return err
	}
	c.nonce, c.held = nonce, true
	return nil
}

// finishRecover adopts the claim as the new dispatch id before anything starts; a failure is kept in c.err.
func finishRecover(ctx context.Context, id string) {
	if c := recoverOf(ctx); c != nil && c.held {
		c.err = agent.AdoptResend(c.from, c.nonce, id)
	}
}

// releaseRecover drops a --recover claim this run took and never adopted, so a failed start can be retried.
func releaseRecover(ctx context.Context) {
	if c := recoverOf(ctx); c != nil && c.held {
		_ = agent.ReleaseResend(c.from, c.nonce) // an adopted or watchdog-launching claim is not this run's to drop
	}
}

// recoverRetry turns a --retry into a recovery: swap in RecoveryPrompt and start a fresh session; the claim is later.
func (r *askRun) recoverRetry() (int, bool) {
	f := r.f
	if f.retry == "" {
		return r.fail(errors.New("--recover needs --retry <id>"), 2)
	}
	rec, err := agent.LoadRecord(f.retry)
	if err != nil {
		return r.fail(err, 1)
	}
	if rec.Alive() {
		return r.fail(checkResumable(rec), 1)
	}
	r.ctx = context.WithValue(r.ctx, recoverKey{}, &recoverClaim{from: rec.ID})
	if !helptext.Explicit(r.fs, "session") {
		f.session = "" // never inherit the cut-off turn's session
	}
	if r.prompt != rec.Request.Prompt { // a typed task replaces the logged one: nothing to recover into
		return 0, false
	}
	p, err := agent.RecoveryPrompt(rec, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ask: --recover: %v; plain retry\n", err)
		return 0, false
	}
	r.prompt = p
	fmt.Fprintf(os.Stderr, "ask: recovering %s on a fresh session\n", rec.ID)
	return 0, false
}

// maxSchemaBytes caps an --output-schema file.
const maxSchemaBytes = 1 << 20

// resolveOutputSchema reads --output-schema as inline JSON when it starts with "{", else a file, and checks it parses.
func resolveOutputSchema(arg string) (string, error) {
	if arg == "" {
		return "", nil
	}
	body := strings.TrimSpace(arg)
	if !strings.HasPrefix(body, "{") {
		data, err := paths.ReadPrefix(arg, maxSchemaBytes+1)
		if err != nil {
			return "", fmt.Errorf("--output-schema: %w", err)
		}
		if len(data) > maxSchemaBytes {
			return "", fmt.Errorf("--output-schema: %s is over the %d byte limit", arg, maxSchemaBytes)
		}
		body = strings.TrimSpace(string(data))
	}
	var probe map[string]any
	if err := json.Unmarshal([]byte(body), &probe); err != nil {
		return "", fmt.Errorf("--output-schema: not a JSON object: %w", err)
	}
	if probe == nil { // "null" decodes into a nil map without error
		return "", errors.New("--output-schema: not a JSON object: got null")
	}
	return body, nil
}
