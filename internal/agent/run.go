// Package agent runs one headless task on an agent (claude, codex, gemini, opencode, copilot) under one retry loop.
package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/agent/pack"
	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/remote/network/remote"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// Client assembles and executes recorded agent dispatches.
type Client struct {
	Launcher Launcher
	Alias    func(task string) string
	Refresh  func(ctx context.Context, account string) bool
	Notify   func(string)
}

// NewClient accepts classification and refresh seams without depending on their CLI implementations.
func NewClient(alias func(string) string, refresh func(context.Context, string) bool, notify func(string)) *Client {
	return &Client{Launcher: defaultLauncher, Alias: alias, Refresh: refresh, Notify: notify}
}

// Prepared is a routed, recorded dispatch that has not started.
type Prepared struct {
	Opts   RunOptions
	Record Record
	Chain  Chain
	Route  RoutePlan // the shadow route plan; zero when it failed to build
	remote Engine
	pack   *packFile // the staged context pack; written by Exec, removed after the run
}

type dispatchPrepKey struct {
	workdir string
	config  string
	route   route.Route
}

// dispatchPrep holds only immutable inputs, never a routed plan, credentials, claims or task text.
type dispatchPrep struct {
	tree   func() func() (string, string)
	rubric func() (string, error)
}

type dispatchPrepCache struct {
	mu      sync.Mutex
	ctx     context.Context
	entries map[dispatchPrepKey]*dispatchPrep
}

type dispatchPrepContextKey struct{}

// WithDispatchPreparation snapshots git roots and rubric files for one request; a new scope observes changed files.
func WithDispatchPreparation(ctx context.Context) context.Context {
	return context.WithValue(ctx, dispatchPrepContextKey{}, &dispatchPrepCache{
		ctx: ctx, entries: make(map[dispatchPrepKey]*dispatchPrep),
	})
}

func sharedDispatchPrep(ctx context.Context, o RunOptions) *dispatchPrep {
	cache, _ := ctx.Value(dispatchPrepContextKey{}).(*dispatchPrepCache)
	if cache == nil {
		return nil
	}
	workdir, err := filepath.Abs(o.WorkDir)
	if err != nil {
		return nil // normal preparation reports path errors
	}
	rubric, err := filepath.Abs(o.Rubric)
	if err != nil {
		return nil
	}
	overlay := proc.Value(valuesContext(ctx, o.Values), route.OverlayVar)
	config := fmt.Sprintf("%q", []string{overlay, rubric, o.Agent, o.Model, o.Lead, o.Host, o.Runner})
	key := dispatchPrepKey{workdir, textutil.SHA256Hex([]byte(config)), o.EffectiveRoute()}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if p := cache.entries[key]; p != nil {
		return p
	}
	p := &dispatchPrep{
		tree: sync.OnceValue(func() func() (string, string) { return startTreeAndRepo(cache.ctx, workdir) }),
		rubric: sync.OnceValues(func() (string, error) {
			body, err := os.ReadFile(rubric)
			return string(body), err
		}),
	}
	cache.entries[key] = p
	return p
}

// Prepare routes the raw task before applying its rubric and claiming a dispatch record.
func (c *Client) Prepare(ctx context.Context, o RunOptions, claim *Record) (*Prepared, error) {
	prep := sharedDispatchPrep(ctx, o)
	if claim == nil && o.Host == "" { // the record's git lookup overlaps Plan's routing, even on a cache miss
		var join func() (string, string)
		if prep != nil {
			join = prep.tree()
		} else {
			join = startTreeAndRepo(ctx, o.WorkDir)
		}
		ctx = context.WithValue(ctx, treeKey{}, join)
	}
	o, r, ch, err := c.Plan(ctx, o)
	if err != nil {
		return nil, keepPlan(ch.Plan, err)
	}
	ctx, _ = RunValues(ctx, o.Values)
	ctx = context.WithValue(ctx, runTimeoutKey{}, o.Timeout)
	p := &Prepared{Chain: ch}
	if ch.Plan != nil {
		p.Route = *ch.Plan
	}
	if o.Host != "" {
		p.remote = r
	}
	if o, err = withRubric(o, prep); err != nil {
		return nil, keepPlan(ch.Plan, err)
	}
	if err := c.finishPrepare(ctx, p, o, claim); err != nil {
		return nil, keepPlan(ch.Plan, err)
	}
	return p, nil
}

// PrepareError is a Prepare failure that kept the route plan built before it.
type PrepareError struct {
	Plan *RoutePlan
	Err  error
}

func (e *PrepareError) Error() string { return e.Err.Error() }

func (e *PrepareError) Unwrap() error { return e.Err }

// PlanOfError is the route plan a failed Prepare built, if any.
func PlanOfError(err error) (*RoutePlan, bool) {
	if pe, ok := errors.AsType[*PrepareError](err); ok && pe.Plan != nil {
		return pe.Plan, true
	}
	return nil, false
}

// keepPlan wraps err with plan when one was built.
func keepPlan(plan *RoutePlan, err error) error {
	if plan == nil {
		return err
	}
	return &PrepareError{Plan: plan, Err: err}
}

// Plan is Prepare's routing half: defaults, model word, direct refusal, engine and chain; it claims nothing.
func (c *Client) Plan(ctx context.Context, o RunOptions) (RunOptions, Engine, Chain, error) {
	ctx, o.Values = RunValues(ctx, o.Values)
	ctx = context.WithValue(ctx, runTimeoutKey{}, o.Timeout)
	o, err := c.planOptions(ctx, o)
	if err != nil {
		return o, nil, Chain{}, err
	}
	ctx, o, rotated, r, err := planEngine(ctx, o)
	if err != nil {
		return o, nil, Chain{}, err
	}
	ch, err := c.planChain(ctx, r, o)
	ch = rotated.onto(ch)
	if err != nil {
		return o, r, ch, err
	}
	if err := refusePersona(r.Caps(), r.Name(), o.Persona); err != nil {
		return o, r, ch, clientUsageError{err}
	}
	return o, r, ch, err
}

// stampPlan records the admitted plan; a claimed (job) record keeps its own policy and only gains a missing plan.
func stampPlan(rec *Record, plan *RoutePlan, claimed bool) {
	switch {
	case plan == nil:
	case !claimed:
		rec.RoutePlan, rec.FallbackPolicy = plan, plan.Fallback.Mode()
		rec.Request.FallbackDefaulted = !plan.Fallback.Typed()
	case rec.RoutePlan == nil:
		rec.RoutePlan = plan
	}
}

// finishPrepare sets p's options and dispatch record, then packs o's workspace context into the prompt.
func (c *Client) finishPrepare(ctx context.Context, p *Prepared, o RunOptions, claim *Record) error {
	if o.Pack != nil && p.remote != nil {
		return clientUsageError{errors.New("--dirs/--files/--diff: not with --host")}
	}
	p.Opts = o
	var err error
	if p.Record, err = c.record(ctx, o, claim); err != nil {
		return err
	}
	stampPlan(&p.Record, p.Chain.Plan, claim != nil)
	p.Record.Preflight = p.Chain.Preflight
	if len(p.Chain.Dispatches) > 0 {
		p.Record.Account = p.Chain.Dispatches[0].Account
	}
	if o.Pack == nil {
		return nil
	}
	if err := c.packPrompt(ctx, p); err != nil { // the record is already claimed on disk: close it
		p.Record.finishSave(wire.Result{Agent: o.Agent, Status: wire.StatusError}, err, time.Since(p.Record.Time), c.Notify)
		return err
	}
	return nil
}

// hostEngine is the remote engine for o.Host.
func hostEngine(o RunOptions) (Engine, error) {
	if err := textutil.ValidHost(o.Host); err != nil {
		return nil, err
	}
	return newRemoteEngine(o.Agent, o.Host, remote.Bin(), o.Fallback), nil
}

// withRubric is o with its prompt wrapped in o.Rubric, when one is set.
func withRubric(o RunOptions, prep *dispatchPrep) (RunOptions, error) {
	if o.Rubric == "" {
		return o, nil
	}
	if prep == nil {
		var err error
		o.Prompt, err = rubricPrompt(o.Rubric, o.Prompt)
		return o, err
	}
	standard, err := prep.rubric()
	if err != nil {
		return o, fmt.Errorf("rubric: %w", err)
	}
	prompt := rubricLead + assets.AgentRubricBody(standard, o.Prompt)
	if len(prompt) > MaxStdinPromptBytes {
		return o, fmt.Errorf("rubric: composed prompt is %d bytes, over the %d limit", len(prompt), MaxStdinPromptBytes)
	}
	o.Prompt = prompt
	return o, nil
}

// withDefaults fills the agent, fallback and launcher defaults and resolves o.Agent to its agent.
func (c *Client) withDefaults(o RunOptions) (RunOptions, error) {
	raw, src := router.FallbackSetting(valuesContext(context.Background(), o.Values), "")
	pol, err := router.PolicyOf(raw, src)
	if o.Fallback == "" && err != nil {
		return o, clientUsageError{err}
	}
	fallback := pol.Mode()
	if src == router.PolicyDefault {
		fallback = router.BareFallback(valuesContext(context.Background(), o.Values))
	}
	o.FallbackDefaulted = o.FallbackDefaulted || o.Fallback == "" // the env default filled below is no typed mode
	// cmp.Or evaluates every argument, so the classifier is asked only when no agent was typed.
	if o.Agent == "" {
		o.Agent = cmp.Or(JevAgent(o.Prompt), "claude")
	}
	o.Fallback, o.Launcher = cmp.Or(o.Fallback, fallback), c.Launcher
	if o.SessionID != "" {
		o.Fallback = route.FallbackNone
	}
	o = foldAuto(o)
	if err := c.resolve(&o); err != nil {
		return o, err
	}
	o, err = runBudgets(valuesContext(context.Background(), o.Values), o)
	if err != nil {
		return o, clientUsageError{err}
	}
	return o, nil
}

// Record builds the dispatch record for o without routing, persona refusal or rubric (live sessions, review jobs).
func (c *Client) Record(ctx context.Context, o RunOptions, claim *Record) (Record, error) {
	ctx, o.Values = RunValues(ctx, o.Values)
	o, err := c.withDefaults(o)
	if err != nil {
		return Record{}, err
	}
	return c.record(ctx, o, claim)
}

// resolve maps o.Agent (roster name, agents key, vendor:name or definition file) to its agent and applies it.
func (c *Client) resolve(o *RunOptions) error {
	if _, ok := LookupSchema(o.Agent); ok && len(o.Agents) == 0 { // a plain roster agent, not a definition selector
		return nil
	}
	name, err := SelectAndOverlay(o.Agent, o.Agents, o)
	if err != nil {
		return clientUsageError{err}
	}
	o.Agent = name
	return nil // an explicit persona (a --retry record) survives a plain roster name
}

// SelectAndOverlay resolves ref to its agent and, for a definition, records the persona and fills unset options.
func SelectAndOverlay(ref string, agents map[string]*Schema, o *RunOptions) (name string, err error) {
	name, def, err := SelectAgent(ref, agents)
	if err != nil {
		return "", err
	}
	if def != nil {
		model := def.Model
		if model == "inherit" { // the definition has no model of its own
			model = ""
		}
		o.Persona = def
		o.Model, o.Provider, o.Effort = cmp.Or(o.Model, model), cmp.Or(o.Provider, def.Profile), cmp.Or(o.Effort, def.Effort)
	}
	o.Effort = cmp.Or(o.Effort, models.EffortMedium)
	return name, nil
}

type clientUsageError struct{ error }

func (e clientUsageError) Unwrap() error { return e.error }

func (clientUsageError) ExitCode() int { return 2 }

// route is Resolve on o: o.Provider is a pinned backend, o.Lead a resolved lead, --host one remote dispatch.
func (c *Client) route(ctx context.Context, r Engine, o RunOptions) (Chain, error) {
	chain, _, err := Resolve(ctx, RouteReq{Agent: o.Agent, Model: o.Model, AliasHint: c.alias(ctx, o.Prompt), Task: o.Prompt,
		Profile: o.Provider, Lead: o.Lead, Fallback: o.Fallback, WorkDir: o.WorkDir, Native: o.Native, Pinned: true,
		Host: o.Host != "", Resumed: o.SessionID != "", Engine: r, Refresh: c.Refresh, AutoModel: o.AutoModel, Tools: o.Tools,
		Opts: o})
	return chain, err
}

func (c *Client) alias(ctx context.Context, prompt string) string {
	if plan, _ := PlanOf(ctx); plan.Tier.Alias != "" {
		return plan.Tier.Alias
	}
	return HopAlias(prompt, c.Alias)
}

// HopAlias is the tier alias every hop of a dispatch takes: TaskTier's (the lead's), else classify's, else "".
func HopAlias(prompt string, classify func(string) string) string {
	if alias, _ := TaskTier(prompt); alias != "" {
		return alias
	}
	if classify != nil {
		return classify(WithoutReviewLoop(prompt))
	}
	return ""
}

func (c *Client) record(ctx context.Context, o RunOptions, claim *Record) (Record, error) {
	dir := o.WorkDir
	if o.Host != "" {
		dir = ""
	}
	rec, err := buildAskRecord(ctx, o.Agent, o, claim, dir, o.Background)
	if err != nil {
		return Record{}, err
	}
	rec.Request.Launcher = c.Launcher
	startJev(ctx, rec.ID, o.Prompt)
	if claim == nil {
		rec.FallbackPolicy = o.Fallback
		if o.Host != "" {
			rec.Host = o.Host
		}
	}
	return rec, nil
}

// Exec runs a prepared dispatch, leaving initial record saving and background spawning to the caller.
func (c *Client) Exec(ctx context.Context, p *Prepared, out wire.Sink, d RunRecordedOpts) (wire.Result, error) {
	if out == nil {
		out = wire.Discard
	}
	if d.Notify == nil {
		d.Notify = c.Notify
	}
	ctx, _ = RunValues(ctx, p.Opts.Values)
	ctx = withUnsetEnv(ctx, p.Opts.Unset)
	if pl := p.Chain.Plan; pl != nil {
		ctx = withPlan(ctx, *pl) // the hop guard and token scope read the admitted plan's fence
	}
	ctx = context.WithValue(ctx, repickBudgetKey{}, &p.Opts.Repicks)
	if p.pack != nil {
		if err := p.pack.write(); err != nil {
			res := wire.Result{Agent: p.Chain.Want, Status: wire.StatusError, DispatchID: p.Record.ID}
			p.Record.finishSave(res, err, time.Since(p.Record.Time), d.Notify)
			return res, err
		}
		defer p.pack.remove()
	}
	res, err := runRecorded(ctx, &p.Record, out, d, func(ctx context.Context, sink wire.Sink) (wire.Result, error) {
		if p.remote != nil {
			res, err := p.remote.Run(ctx, p.Opts, sink)
			return p.verified(ctx, res, err, d.Notify), err
		}
		wrote := func() (*[]string, *[]string) { return nil, nil } // a toolless run observes nothing
		if !p.Opts.NoTools {
			wrote = watchWrites(ctx, p.Opts.WorkDir, p.Record.Tree)
		}
		res, err := runWithFallback(ctx, p.Chain, p.Opts, sink, d.Notify)
		p.Record.Wrote, p.Record.PreDirtyTouched = wrote()
		dropSharedWrites(&p.Record)
		p.Record.Wrote = mergeWritten(p.Record.Wrote, res.Written, p.Opts.WorkDir)
		return p.verified(ctx, res, err, d.Notify), err
	})
	res.DispatchID = p.Record.ID
	return res, err
}

// Run prepares, saves and executes one dispatch; a nil output discards the caller's stream.
func (c *Client) Run(ctx context.Context, o RunOptions, out wire.Sink) (wire.Result, error) {
	p, err := c.Prepare(ctx, o, nil)
	if err != nil {
		return wire.Result{Agent: cmp.Or(o.Agent, "claude"), Status: wire.StatusError}, err
	}
	if err := p.Record.Save(); err != nil && c.Notify != nil { // fail-open: the log never gates the run
		c.Notify(fmt.Sprintf("dispatch %s record not saved before the run: %v", p.Record.ID, err))
	}
	return c.Exec(ctx, p, out, RunRecordedOpts{})
}

// Run is runEngine plus one repair rerun when the typed return missed its schema.
func Run(ctx context.Context, r Engine, req RunOptions, sink wire.Sink, notify func(string)) (wire.Result, error) {
	res, err := runEngine(ctx, r, req, sink, notify)
	if err == nil || !wire.IsSchemaError(err) || !wire.IsHandbackSchema(req.OutputSchema) || ctx.Err() != nil {
		return res, err
	}
	again, err2 := runEngine(ctx, r, repairOptions(req, r.Name(), err, cmp.Or(string(res.Structured), res.Answer)), sink, notify)
	total := wire.Usage{ // both runs count toward budgets and the token ledger
		InputTokens: res.Usage.InputTokens + again.Usage.InputTokens, OutputTokens: res.Usage.OutputTokens + again.Usage.OutputTokens,
		CacheCreationTokens: res.Usage.CacheCreationTokens + again.Usage.CacheCreationTokens,
		CacheReadTokens:     res.Usage.CacheReadTokens + again.Usage.CacheReadTokens, CostUSD: res.Usage.CostUSD + again.Usage.CostUSD,
	}
	if err2 == nil {
		res.Status, res.Usage, res.Turns = again.Status, total, res.Turns+again.Turns
		res.Structured, res.Handback, res.SchemaUnchecked = again.Structured, again.Handback, again.SchemaUnchecked
		res.Answer = again.Answer
		return res, nil
	}
	res.Usage, res.Status, res.Handback = total, wire.StatusPartial, nil // the answer is kept; the handback is reported missing
	return res, err
}

// runEngine drops unsupported fields loudly, then runs r under DefaultPolicy with req.Timeout per attempt.
func runEngine(ctx context.Context, r Engine, req RunOptions, sink wire.Sink, notify func(string)) (wire.Result, error) {
	ctx, req.Values = RunValues(ctx, req.Values)
	if sink == nil {
		sink = wire.Discard
	}
	req, err := checkRun(r, req)
	if err != nil {
		return wire.Result{Agent: r.Name(), Status: wire.StatusError, NotStarted: true}, retry.Fatal(r.Name(), err)
	}
	req, dropped, emulated := applyCaps(r.Caps(), req)
	req = withCodemodeEnv(r.Name(), req)
	res := wire.Result{Agent: r.Name(), Status: wire.StatusError, Dropped: dropped, Emulated: emulated}
	// a no-tools one-shot answers from the provider's API, so it needs no agent binary up front
	if !req.NoTools {
		if err := r.Available(); err != nil {
			res.NotStarted = true
			return res, retry.Fatal(r.Name(), err)
		}
	}
	p := runPolicy(ctx, req, notify)
	refresh, recoverErr := recoveryRefresh(r, req)
	p.Recover = recoverSession(refresh)
	start := time.Now()
	state := runState{res: res, req: req, dropped: dropped, emulated: emulated}
	p.GiveUp = func(e *retry.Error) bool {
		return !e.RetryNow && e.Kind == retry.KindRateLimit && !e.Progressed &&
			req.YieldFallback != nil && req.YieldFallback(state.res, e)
	}
	e := retry.Do(ctx, p, func(actx context.Context, attempt int) *retry.Error {
		state.attempts = attempt
		return state.attempt(ctx, actx, r, sink, notify)
	})
	return state.finish(r.Name(), start, e, *recoverErr)
}

// recoveryRefresh refreshes r's provider credential (nil without command or sealed auth); *error is the last failure.
func recoveryRefresh(r Engine, req RunOptions) (func(context.Context) error, *error) {
	var recoverErr error
	t, ok := recoveryTarget(r, req)
	if !ok || (t.Provider.Auth.Command == "" && !t.Provider.Auth.Sealed()) {
		return nil, &recoverErr
	}
	return func(ctx context.Context) error {
		_, recoverErr = providers.Refresh(ctx, t.Provider)
		return recoverErr
	}, &recoverErr
}

// recoveryTarget is the provider a run bills: an external CLI's own pick (pin, session, gate), else the flags'.
func recoveryTarget(r Engine, req RunOptions) (providers.Target, bool) {
	if s, ok := LookupSchema(r.Name()); ok && s.External() {
		t, own, _, err := s.targetPeek(req)
		return t, err == nil && !own && t.Provider != nil
	}
	_, t, err := ResolveRequestTarget(req)
	return t, err == nil && t.Provider != nil
}

// briefHeader is the prompt up to its first blank line, where the rendered brief carries Owned:.
func briefHeader(prompt string) string {
	head, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n\n")
	return head
}

func refuseToollessEdit(req RunOptions) error {
	if len(ParseOwned(briefHeader(req.Prompt))) > 0 && !IsReadOnlyBrief(req.Prompt) && !req.Tools {
		return errors.New("edit brief (Owned: files) needs tools: pass --tools, or add Mode: read-only")
	}
	return nil
}

// checkAnswer validates the structured answer (native or emulated) and marks an empty one partial.
func checkAnswer(res *wire.Result, schema, name string) *retry.Error {
	var e *retry.Error
	if schema != "" {
		typed := wire.IsHandbackSchema(schema)
		if typed {
			structureHandback(res)
		}
		if e = checkStructured(res, schema, name); e != nil && typed && name == "pi" {
			e = piProseReturn(res, schema, name, e)
		}
		if e == nil && typed {
			adoptHandback(res)
		}
	}
	if e == nil && emptyAnswer(*res) {
		progressed := res.Usage.OutputTokens > 0 // output was produced but no answer: do not rerun it elsewhere
		e = &retry.Error{Kind: retry.KindTransient, Agent: name, Progressed: progressed, Err: errors.New("empty answer")}
		res.Status = StatusOf(e)
	}
	return e
}

// piProseReturn rechecks a Pi run that ended on prose after failed handback calls, with a return built from it.
func piProseReturn(res *wire.Result, schema, name string, failed *retry.Error) *retry.Error {
	if !proseHandback(res) {
		return failed
	}
	res.Status = wire.StatusOK
	return checkStructured(res, schema, name)
}

// emptyAnswer: transport success with no answer is not a finished task.
func emptyAnswer(res wire.Result) bool {
	return strings.TrimSpace(res.Answer) == "" && len(res.Structured) == 0
}

// checkRun refuses what r can't do, then adds the review-loop rule to a hop that can write.
func checkRun(r Engine, req RunOptions) (RunOptions, error) {
	if err := refuseToollessEdit(req); err != nil {
		return req, err
	}
	if err := refusePersona(r.Caps(), r.Name(), req.Persona); err != nil {
		return req, err
	}
	req.Prompt = hopPrompt(req)
	return req, nil
}

type runState struct {
	res               wire.Result
	req               RunOptions
	dropped, emulated []string
	attempts          int
	failed            []*retry.Error
	started           bool // some attempt got past its guard and the engine's own pre-start checks
}

func (s *runState) note(e *retry.Error) *retry.Error {
	s.failed = append(s.failed, retry.WithoutEarlier(e))
	return e
}

func recheckPermit(ctx context.Context) *retry.Error {
	if h := retry.Held(ctx); h != nil && h.Recheck != nil {
		if skip := h.Recheck(); skip != nil {
			skip.Terminal = true
			return skip
		}
	}
	return nil
}

func (s *runState) attempt(ctx, actx context.Context, r Engine, sink wire.Sink, notify func(string)) *retry.Error {
	// Every attempt resumes after a possible idle: another task may have marked the account dead.
	if skip := recheckPermit(ctx); skip != nil {
		return s.note(skip)
	}
	actx, gerr := guardAttempt(actx, r, s.req)
	if gerr != nil {
		return s.note(gerr)
	}
	cw := &wire.RunSink{Sink: sink, Agent: r.Name()}
	req := s.req
	req.Values = s.req.Values.Merge(nil)
	out, err := r.Run(actx, req, cw)
	// Preserve the actual agent named by a delegating engine.
	out.Agent, out.Dropped, out.Emulated = cmp.Or(out.Agent, s.res.Agent), append(slices.Clone(s.dropped), out.Dropped...), append(slices.Clone(s.emulated), out.Emulated...)
	if _, ok := errors.AsType[notStartedError](err); ok {
		out.NotStarted = true
	}
	s.res = out
	s.started = s.started || !out.NotStarted
	e := retry.Classify(r.Name(), err, cw.Progressed)
	markProxyRefusal(ctx, e, err)
	salvageStreamed(e, cw, &s.res)
	fallToNextAlias(r, &s.req, e, notify)
	if e != nil {
		_ = s.note(e)
	}
	return e
}

// salvageStreamed preserves text already streamed when a deadline, idle or cancel cut clears Answer.
func salvageStreamed(e *retry.Error, cw *wire.RunSink, res *wire.Result) {
	if e == nil || !e.Progressed || strings.TrimSpace(res.Answer) != "" {
		return
	}
	if errors.Is(e, context.DeadlineExceeded) || errors.Is(e, ErrStalled) || errors.Is(e, ErrSilent) || errors.Is(e, context.Canceled) {
		res.Answer = cw.Streamed()
	}
}

func (s *runState) finish(name string, start time.Time, e *retry.Error, recoverErr error) (wire.Result, error) {
	res := s.res
	res.DurationMs = time.Since(start).Milliseconds()
	res.Status = StatusOf(e)
	if res.Transport == nil {
		res.Transport = &wire.Transport{}
	}
	res.Transport.Attempts = s.attempts
	res.NotStarted = e != nil && !s.started
	if e == nil {
		res.Recovered = s.failed
		e = checkAnswer(&res, s.req.OutputSchema, name)
	}
	if e != nil {
		e.Agent = cmp.Or(e.Agent, name)
		condemnAuth(e, recoverErr)
		if s.req.Direct && e.Kind == retry.KindAuth && e.Progressed {
			e.Err = fmt.Errorf("%w (the static --direct token probably expired; drop --direct, the default is routed "+
				"through the proxy, which keeps tokens fresh)", e.Err)
		}
		return res, e
	}
	return res, nil
}

// AttemptTimeoutFor is req's per-attempt deadline: its timeout, else the tools default, else the policy default.
func AttemptTimeoutFor(req RunOptions) time.Duration {
	switch {
	case req.Timeout > 0:
		return req.Timeout
	case req.Tools:
		return ToolsTimeoutFor(req.Model, "")
	}
	return retry.DefaultPolicy().AttemptTimeout
}

// runPolicy is DefaultPolicy under req's timeout, ctx's cooldown key and ctx's permit.
func runPolicy(ctx context.Context, req RunOptions, notify func(string)) retry.Policy {
	p := retry.DefaultPolicy()
	p.AttemptTimeout = AttemptTimeoutFor(req)
	p.Notify = notify
	p.Key, _ = ctx.Value(coolKey{}).(string)
	if h := retry.Held(ctx); h != nil {
		p.Idle = h.Idle
	}
	return p
}

// DefaultToolsTimeout is the wall time of a standard tools run; FrontierToolsTimeout applies to frontier models/tiers.
const (
	DefaultToolsTimeout  = 45 * time.Minute
	FrontierToolsTimeout = 90 * time.Minute
)

// ToolsTimeoutFor returns FrontierToolsTimeout for frontier tiers or models (fable/opus/astra/argon), else 45m.
func ToolsTimeoutFor(model, tier string) time.Duration {
	if strings.EqualFold(strings.TrimSpace(tier), "frontier") || isFrontierModel(model) {
		return FrontierToolsTimeout
	}
	return DefaultToolsTimeout
}

func isFrontierModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	for _, tok := range []string{"fable", "opus", "astra", "argon"} {
		if strings.Contains(m, tok) {
			return true
		}
	}
	return false
}

// RunOptions is one task. Model may be a model alias, a model id, or provider:model.
type repickBudgetKey struct{}

func repickSpent(ctx context.Context, count int) int {
	if spent, ok := ctx.Value(repickBudgetKey{}).(*int); ok {
		*spent = max(*spent, count)
		return *spent
	}
	return count
}

type triedPicksKey struct{}

// withTriedPicks marks models this ask's re-pick must not choose again; no hold is written for them.
func withTriedPicks(ctx context.Context, tried []string) context.Context {
	return context.WithValue(ctx, triedPicksKey{}, slices.Clone(tried))
}

func askTriedPicks(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	tried, _ := ctx.Value(triedPicksKey{}).([]string)
	return tried
}

type RunOptions struct {
	Repicks                                             int         `json:"-"`
	BudgetUSD                                           *float64    `json:"-"`
	BudgetCredits                                       *int        `json:"-"`
	Values                                              proc.Values `json:"-"`
	Prompt, Model, Provider, Effort, WorkDir, SessionID string
	Lead                                                string     `json:",omitempty"` // lead profile for the pick; "" = its pin leads
	Attach                                              []string   // absolute file paths, task text precedes them
	KeepEnv                                             []string   // names the credential scrub must not drop, from --keep-env
	Tools, Autonomous, EnableMemory, Direct             bool       // Direct: agent keeps the provider route, skips the router
	Fleet                                               bool       // copilot only: run in fleet mode (parallel subagents)
	Codemode                                            string     `json:"codemode,omitempty"`        // off|on|only: the agent's code mode (agentid.CodeMode row)
	CodemodeReason                                      string     `json:"codemode_reason,omitempty"` // why a requested code mode runs off
	Runner                                              string     `json:"runner,omitempty"`          // the typed --runner (pi|cli), so a replay keeps it
	GoogleTools                                         []string   `json:"google_tools,omitempty"`    // gemini: --google-tools
	NoTools                                             bool       // claude only: answer from the provider directly, no claude process
	HTTPDirect                                          bool       `json:"-"` // explicit --tools=false: prefer in-process HTTP one-shot when supported
	NoPersist                                           bool       // claude, codex: no session persistence
	DebugFile                                           string     // claude, gemini: debug log at <path>
	SystemPrompt, AppendSystemPrompt                    string     // replace / extend the system prompt; native on claude, codex, copilot, opencode, emulated elsewhere
	Env                                                 []string   `json:"-"`                   // KEY=VALUE for the child, layered last; never logged
	EnvNames                                            []string   `json:"env_names,omitempty"` // the names of Env, all the dispatch log keeps
	Unset                                               []string   `json:"-"`                   // names dropped from the child's inherited env (an overlay's unset); never logged
	OverlaySet                                          []string   `json:"-"`                   // names an overlay file sets; refused where the route sets them
	OverlayUnset                                        []string   `json:"-"`                   // names an overlay file unsets; refused like OverlaySet
	OutputSchema                                        string     // JSON Schema text the answer must satisfy
	Identity                                            string     `json:"identity,omitempty"` // --user ("user"): the identity a live holder applies
	Persona                                             *Schema    `json:"persona,omitempty"`  // claude: native agent definition; others: emulated
	Pack                                                *pack.Spec `json:"pack,omitempty"`     // inline workspace files into Prompt at Prepare; the record keeps the spec, not the bytes
	Timeout                                             time.Duration
	TimeoutTyped                                        bool               `json:"timeout_typed,omitempty"` // --timeout was typed: its cutoff says nothing about the model
	Launcher                                            Launcher           `json:"-"`                       // claude only: resolves the launch plan
	Agent                                               string             `json:"-"`
	Agents                                              map[string]*Schema `json:"-"`
	Fallback                                            string             `json:"-"`
	Account                                             string             `json:"-"` // the overlay account key: a GitHub login or profile
	CellModel                                           bool               `json:"-"`
	Typed1M                                             bool               `json:"-"`                     // the caller typed [1m]; a cell's bare model still runs at 1M where it can
	ModelTyped                                          bool               `json:"model_typed,omitempty"` // Model came from the user's --model; kept so --job and --retry stay typed
	AutoModel                                           bool               `json:"auto_model,omitempty"`  // --model auto: ResolveRun picks per task, over the record's model
	Native                                              bool               `json:"native,omitempty"`      // opencode: skip the hub ladder; --retry replays it
	Host                                                string             `json:"-"`
	Rubric                                              string             `json:"-"`
	Background                                          bool               `json:"-"`
	Verify                                              string             `json:"verify,omitempty"`     // a spec's verify line, run in Go after an answered run
	AutoArm                                             bool               `json:"auto_arm,omitempty"`   // the workspace was an auto pick: a --job child may move on a 429
	Carry                                               bool               `json:"carry,omitempty"`      // ask --carry: runs CarryArgv as a plain child; the depth exemption keys on it
	CarryArgv                                           []string           `json:"carry_argv,omitempty"` // the inner ask line --carry runs; the task rides stdin, never this argv
	ReviewLoop                                          bool               `json:",omitempty"`           // ask's code-writing candidate: checkRun adds the rule per hop that can write

	// YieldFallback lets workspace retry handle a failed dispatch before the requested chain continues.
	YieldFallback func(wire.Result, error) bool `json:"-"`

	// Route is the whole route when set; readers fall back to Provider, Account and CellRoute.
	Route route.Route `json:"route,omitzero"`
	// CellRoute is the registry row a router-pinned ladder cell runs on; it outranks Provider. Per hop, never stored.
	CellRoute route.Route `json:"-"`

	// FallbackDefaulted: Fallback is ask's env default, not typed; any other none (a flag, code, an old record) holds.
	FallbackDefaulted bool `json:"fallback_defaulted,omitempty"`
	// FenceTyped: a typed --overlay or route flag confined the run, so the last-resort row stays off it.
	FenceTyped bool `json:"fence_typed,omitempty"`
	// A --job relaunch recomputes its origins from these; the record is trusted whole (a same-user forger: out of scope).
	TypedFlags       []string `json:"typed_flags,omitempty"`
	InheritedOverlay string   `json:"inherited_overlay,omitempty"`
	// Rotated: Lead and Model are a role rotation's pick, so a --job or --retry replay leads with them again.
	Rotated bool `json:"rotated,omitempty"`
	// Pool names a tier-pool set (claude, native, hybrid, databricks, auto) when --pool was typed or --agent was omitted.
	Pool string `json:"pool,omitempty"`
	// AgentTyped: Agent came from the user's --agent, so a --pool typed alongside it still keeps this agent.
	AgentTyped bool `json:"-"`
}

// readLegacyProvider moves an older record's "provider:profile" Provider into Route, leaving the profile in Provider.
func (o *RunOptions) readLegacyProvider() {
	if legacy := route.ParseLegacy(o.Provider); o.Route.IsZero() && legacy.Provider != "" && strings.Contains(o.Provider, ":") {
		o.Route, o.Provider = legacy, legacy.Profile
	}
}

// EffectiveRoute is Route when set, else built from the legacy Provider, Account and the cell's row.
func (o RunOptions) EffectiveRoute() route.Route {
	if !o.Route.IsZero() {
		return o.Route
	}
	r := route.FromWord(o.Provider)
	if r.IsZero() {
		r = o.CellRoute
	}
	if !r.IsZero() {
		r.Account = o.Account
	}
	return r
}

// StatusOf maps the classified failure to the envelope status: quota, deadline after output is partial, else stalled/error.
func StatusOf(e *retry.Error) string {
	switch {
	case e == nil:
		return wire.StatusOK
	case e.Kind == retry.KindQuota:
		return wire.StatusQuota
	case errors.Is(e, context.DeadlineExceeded) && e.Progressed && !errors.Is(e, ErrStalled) && !errors.Is(e, ErrSilent):
		return wire.StatusPartial
	case errors.Is(e, context.DeadlineExceeded), errors.Is(e, ErrStalled), errors.Is(e, ErrSilent):
		return wire.StatusStalled
	case e.Progressed:
		return wire.StatusPartial
	}
	return wire.StatusError
}

// checkStructured fills res's structured answer; a schema failure also sets res.Status.
func checkStructured(res *wire.Result, schema, agentName string) *retry.Error {
	raw := cmp.Or(string(res.Structured), res.Answer)
	if wire.IsHandbackSchema(schema) {
		raw, _ = wire.RepairHandbackFor(raw, schema)
	}
	var verr error
	if res.Structured, res.SchemaUnchecked, verr = wire.Structured(raw, schema); verr != nil {
		e := &retry.Error{Kind: retry.KindFatal, Agent: agentName, Err: verr}
		res.Status = StatusOf(e)
		return e
	}
	return nil
}

// packReserveTokens is the output headroom in the prompt-cap rule: window − 32k − 10%.
const packReserveTokens = 32_000

// packBytesNum/packBytesDen is dense code's worst case (~2.4 bytes/token): a byte budget never overruns the window.
const packBytesNum, packBytesDen = 12, 5

// packFile is a staged pack the agent reads instead of the prompt (CLI.PackVia == PackFile).
type packFile struct{ path, body string }

func (f *packFile) write() error {
	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("pack file: %w", err)
	}
	out, err := os.OpenFile(f.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("pack file: %w", err)
	}
	_, err = out.WriteString(f.body)
	if err = errors.Join(err, out.Close()); err != nil {
		return fmt.Errorf("pack file: %w", errors.Join(err, os.Remove(f.path)))
	}
	return nil
}

func (f *packFile) remove() { _ = os.Remove(f.path) }

// packBudget is d's byte budget: its model window under the prompt-cap rule, then its transport cap unless a file.
func packBudget(d Dispatch, req RunOptions, viaFile bool) (budget int, note string) {
	s := SchemaFor(d.Agent.Name())
	model := d.Model
	var prov *providers.Provider
	if t, _, _, err := s.targetPeek(req); err == nil { // quiet: the dispatch already printed its note
		prov = t.Provider
		model = cmp.Or(model, t.Model)
	}
	if model == "" {
		note = d.Agent.Name() + ": model unknown; packing to the 200K-token default window"
	}
	budget = models.PromptTokens(providers.Window(prov, model), packReserveTokens) * packBytesNum / packBytesDen
	if n := cmp.Or(s.CLI.PromptMaxBytes, s.CLI.PromptVia.MaxBytes()); n > 0 && n < budget && !viaFile {
		budget, note = n, fmt.Sprintf("%s: %s prompt cap %d KB (the prompt rides one process argument)", d.Agent.Name(), s.CLI.PromptVia.String(), n/1024)
	}
	return budget, note
}

// packPrompt packs p.Opts.Pack for the lead, drops later dispatches it would not fit, then inlines it or stages a file.
func (c *Client) packPrompt(ctx context.Context, p *Prepared) error {
	o := p.Opts
	if len(p.Chain.Dispatches) == 0 {
		return nil // routing already recorded why nothing can run
	}
	cwd, err := filepath.Abs(o.WorkDir) // "" is the process cwd; the child starts inside it, so the prompt path must be absolute
	if err != nil {
		return clientUsageError{err}
	}
	lead := p.Chain.Dispatches[0]
	viaFile := SchemaFor(lead.Agent.Name()).CLI.PackVia == PackFile
	budget, note := packBudget(lead, o, viaFile)
	packed, err := batchPackBuild(ctx, *o.Pack, o.Prompt, cwd, budget)
	if err != nil {
		return clientUsageError{err}
	}
	if note != "" && len(packed.Left) > 0 {
		note += fmt.Sprintf(": kept %d KB, left out %d files (%s); --max-file-bytes lifts the per-file cap, not this total",
			len(packed.Prompt)/1024, len(packed.Left), strings.Join(packed.Left[:min(len(packed.Left), 5)], ", "))
	}
	notes := append(packed.Notes, note)
	if viaFile {
		p.pack = &packFile{path: filepath.Join(paths.PackDir(), pack.FilePrefix+p.Record.ID+".md"), body: packed.Prompt}
		p.Opts.Prompt = o.Prompt + "\n\nThe workspace context for this task is in " + p.pack.path +
			". Read that file in full with your file tools before answering."
		p.Opts.Tools, p.Record.Request.Tools = true, true
		notes = append(notes, fmt.Sprintf("%s: pack (%d KB) is read from a file; tools are on for this run to read it",
			lead.Agent.Name(), len(packed.Prompt)/1024))
	} else {
		p.Opts.Prompt = packed.Prompt
	}
	for _, n := range notes {
		if n != "" && c.Notify != nil {
			c.Notify(n)
		}
	}
	p.Chain = fitChain(p.Chain, len(packed.Prompt), o, viaFile)
	return nil
}

// fitChain keeps the lead and every later dispatch whose budget holds n bytes (no transport cap when viaFile).
func fitChain(c Chain, n int, o RunOptions, viaFile bool) Chain {
	out := c // keeps Preflight and requested; only the dispatch list and skips change
	out.Dispatches, out.Skipped = c.Dispatches[:1:1], slices.Clone(c.Skipped)
	for _, d := range c.Dispatches[1:] {
		if b, _ := packBudget(d, o, viaFile); b < n {
			out.Skipped = append(out.Skipped, fmt.Sprintf("%s: packed prompt (%d KB) is over its %d KB budget", d.Agent.Name(), n/1024, b/1024))
			continue
		}
		out.Dispatches = append(out.Dispatches, d)
	}
	return out
}

// FormatStreamJSON is the --format value for the newline-delimited event stream.
const FormatStreamJSON = "stream-json"

// Formats is every allowed --format value.
var Formats = []string{"text", "json", FormatStreamJSON}

func runBudgets(ctx context.Context, o RunOptions) (RunOptions, error) {
	overlay, err := agentconfig.LoadOverlayContext(ctx, "", nil)
	if err != nil {
		return o, err
	}
	if err := overlay.ValidateBudgets(o.Agent); err != nil {
		return o, err
	}
	o.BudgetUSD, o.BudgetCredits = overlay.BudgetUSD, overlay.BudgetCredits
	return o, nil
}

// canonPath resolves symlinks so /tmp and /private/tmp dedup; a gone path stays Clean.
func canonPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// mergeWritten adds the paths the agent's own events proved it wrote to wrote, even on a shared tree.
func mergeWritten(wrote *[]string, proven []string, workDir string) *[]string {
	if len(proven) == 0 {
		return wrote
	}
	var all []string
	if wrote != nil {
		all = slices.DeleteFunc(slices.Clone(*wrote), func(p string) bool { return p == WroteTruncated })
	}
	all = append(all, proven...)
	for i, p := range all {
		if !filepath.IsAbs(p) {
			p = filepath.Join(workDir, p)
		}
		all[i] = canonPath(p)
	}
	slices.Sort(all)
	return capPaths(slices.Compact(all))
}

// tally counts the tool calls and text bytes a run streamed, so a cut-off error can say what was lost.
type tally struct {
	wire.Sink
	live                                   *activityLog
	tokens                                 *tokenFeed
	tools, geminiTools, toolProgress, text atomic.Int64
	last                                   atomic.Value // the last event's type, with its tool name: where a budget end stopped
	mu                                     sync.Mutex
	stats                                  map[string]ToolStat
}

// ToolStat is one tool's calls, failed calls and total run milliseconds in a dispatch.
type ToolStat struct {
	Calls  int   `json:"calls"`
	Errors int   `json:"errors,omitempty"`
	Ms     int64 `json:"ms,omitempty"`
}

// ToolStats maps a tool name to its stats; names and numbers only, never arguments.
type ToolStats map[string]ToolStat

func (t *tally) addStat(ev wire.Event) {
	if ev.Tool == nil || ev.Tool.Name == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stats == nil {
		t.stats = map[string]ToolStat{}
	}
	s := t.stats[ev.Tool.Name]
	if ev.Type == wire.EventToolUse {
		s.Calls++
	} else {
		s.Ms += ev.DurationMs
		if ev.Status != "" && !strings.HasPrefix(ev.Status, "completed") { // error, denied, "failed (exit 1)"
			s.Errors++
		}
	}
	t.stats[ev.Tool.Name] = s
}

func (t *tally) toolStats() ToolStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return maps.Clone(t.stats)
}

func (t *tally) lastEvent() string {
	s, _ := t.last.Load().(string)
	return cmp.Or(s, "none")
}

func (t *tally) Emit(ev wire.Event) error {
	last := ev.Type
	if ev.Tool != nil && ev.Tool.Name != "" {
		last += " " + ev.Tool.Name
	}
	t.last.Store(last)
	switch ev.Type {
	case wire.EventToolResult:
		t.addStat(ev)
	case wire.EventToolUse:
		t.addStat(ev)
		if ev.Agent == "gemini" {
			t.geminiTools.Add(1)
		} else {
			t.tools.Add(1)
		}
	case wire.EventProgress:
		if ev.Agent == "gemini" && ev.Tool != nil {
			t.toolProgress.Add(1)
		}
	case wire.EventText:
		t.text.Add(int64(len(ev.Text)))
	}
	t.tokens.note(ev.Usage)
	t.live.note(ev, t.toolCount())
	return t.Sink.Emit(ev)
}

func (t *tally) toolCount() int64 {
	return t.tools.Load() + max(t.geminiTools.Load(), t.toolProgress.Load())
}

// Activity is a running dispatch's progress; it never holds text, commands, paths or briefs.
type Activity struct {
	Usage  wire.Usage `json:"usage,omitzero"`
	Tools  int64      `json:"tools"`
	ToolMs int64      `json:"tool_ms,omitempty"` // the last finished tool's duration
	Last   time.Time  `json:"last"`
}

var activityEvery = 2 * time.Second

type activityLog struct {
	mu      sync.Mutex
	current Activity
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
}

func startActivity(id string, feed *tokenFeed) *activityLog {
	a := &activityLog{stop: make(chan struct{}), done: make(chan struct{})}
	ticker := time.NewTicker(activityEvery)
	go func() {
		defer close(a.done)
		defer ticker.Stop()
		var saved Activity
		for {
			select {
			case <-a.stop:
				return
			case <-ticker.C:
				a.save(id, &saved)
				feed.poll(id, time.Now())
			}
		}
	}()
	return a
}

func (a *activityLog) note(ev wire.Event, tools int64) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.current.Tools, a.current.Last = tools, time.Now().UTC()
	if ev.Type == wire.EventToolResult {
		a.current.ToolMs = ev.DurationMs
	}
	if ev.Usage != nil && ev.Usage.Total() >= a.current.Usage.Total() { // a retried attempt restarts at 0
		a.current.Usage = *ev.Usage
	}
}

func (a *activityLog) save(id string, saved *Activity) {
	a.mu.Lock()
	current := a.current
	a.mu.Unlock()
	if current == *saved {
		return
	}
	_, applied, err := updateRecord(id, func(r Record) (Record, bool) {
		if r.Status != "running" {
			return r, false
		}
		r.Activity = &current
		return r, true
	})
	if err == nil && applied {
		*saved = current
	}
}

func (a *activityLog) close() {
	if a == nil {
		return
	}
	a.once.Do(func() { close(a.stop) })
	<-a.done
}
