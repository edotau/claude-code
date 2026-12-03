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
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// dispatchMode handles --partition-plan, --loop, and --batch, ending before a single task is built.
func (r *askRun) dispatchMode() (int, bool) {
	f := r.f
	if code, done := r.partitionMode(); done {
		return code, true
	}
	if code, done := r.loopMode(); done {
		return code, true
	}
	if f.batchSrc != "" { // --batch picks once from base flags; a single task checks after its record
		if code, done := r.checkArm(); done {
			return code, true
		}
		return r.runBatch()
	}
	if err := batchOnlyFlags(r.fs); err != nil {
		return r.fail(err, 2)
	}
	return 0, false
}

// batchInputs is what --batch and --loop need from the flags: the pool options and the base request.
func batchInputs(r *askRun) (o batchOpts, base agent.RunOptions, code int, done bool) {
	c := &r.conf
	if code, done := r.resolveLead(); done { // validates --provider/--profile and sets r.lead for batchBase
		return o, base, code, true
	}
	if err := googleToolsCheck(c); err != nil { // batchBase reads the list without a parse error; check it here
		code, done = r.fail(err, 2)
		return o, base, code, done
	}
	o = r.batchOpts()
	if r.auto != "" {
		o.Reg, _ = providers.Load() // a failed load keeps the batch's shared pick
	}
	ov, err := resolveOverlay(r.ov, false)
	if err != nil {
		code, done = r.fail(err, 2)
		return o, base, code, done
	}
	if code, done := r.export(); done {
		return o, base, code, true
	}
	base, err = r.batchBase()
	if err != nil {
		code, done = r.fail(err, 2)
		return o, base, code, done
	}
	return o, base.ApplyOverlay(r.ctx, ov), 0, false
}

// batchOpts is the pool options the flags give --batch and --loop; TimeoutHeld is read from them, never re-derived.
func (r *askRun) batchOpts() batchOpts {
	f, c := r.f, &r.conf
	return batchOpts{Jobs: f.jobs, FailFast: f.failFast, Agent: r.ref, Fallback: c.fallback, Native: c.native, Auto: r.auto, Identity: f.identity,
		Swap: r.swap, Pending: map[string]int{}, TimeoutHeld: timeoutHeld(r.keys, r.ov)}
}

// runBatch runs --batch to completion; every path ends the run.
func (r *askRun) runBatch() (int, bool) {
	o, base, code, done := batchInputs(r)
	if done {
		return code, true
	}
	return runAskBatch(r.ctx, r, r.f.batchSrc, o, base), true
}

// batchOnlyFlags refuses the first --batch-only flag typed without --batch.
func batchOnlyFlags(fs *flag.FlagSet) error {
	for _, name := range []string{"jobs", "fail-fast"} {
		if helptext.Explicit(fs, name) {
			return fmt.Errorf("--%s needs --batch", name)
		}
	}
	return nil
}

func (r *askRun) batchBase() (agent.RunOptions, error) {
	f, c := r.f, &r.conf
	googleTools, err := googleToolNames(c.googleTools)
	if err != nil {
		return agent.RunOptions{}, err
	}
	_, values := agent.RunValues(r.ctx, nil)
	return agent.RunOptions{Model: c.model, ModelTyped: c.modelTyped, Provider: c.profile, Account: r.ov.Account, Lead: r.lead, Effort: c.effort, WorkDir: f.workdir, Tools: c.tools, NoTools: c.noTools, HTTPDirect: !c.tools && r.typed("tools"),
		Timeout: c.timeout, TimeoutTyped: c.timeoutTyped, KeepEnv: c.keepEnv, Autonomous: c.autonomous, Fleet: c.fleet, Codemode: c.codemode, CodemodeReason: c.codemodeReason, Runner: cmp.Or(c.runner, r.ov.Runner), GoogleTools: googleTools, EnableMemory: c.enableMemory, Direct: c.direct,
		NoPersist: c.noPersist, SystemPrompt: c.systemPrompt, AppendSystemPrompt: c.appendSystemPrompt,
		Env: c.env, OutputSchema: r.schema, Agents: r.defs, Values: values, Rotated: r.replayed.Rotated,
		Pool:              r.askPool(),
		AgentTyped:        r.typed("agent"),
		FallbackDefaulted: r.fallbackDefaulted(),
		FenceTyped:        r.fenceTyped(), TypedFlags: r.f.cli, InheritedOverlay: r.inherited.Doc()}, nil
}

func (r *askRun) askPool() string {
	if r.f.retry != "" || r.f.job != "" || r.persona != nil {
		return ""
	}
	if r.conf.pool != "" {
		return r.conf.pool
	}
	if r.typed("agent") {
		return ""
	}
	return agent.DefaultPool()
}

// envelopeCapture captures the typed wire.Envelope written by writeEnvelope without JSON encoding.
type envelopeCapture struct {
	env wire.Envelope
}

func (c *envelopeCapture) Write(p []byte) (int, error) { return len(p), nil }

func (c *envelopeCapture) WriteEnvelope(env wire.Envelope) error {
	c.env = env
	return nil
}

// runOne executes one single-task Request and returns its typed masked wire.Envelope and exit code.
func runOne(ctx context.Context, req Request) (wire.Envelope, int) {
	req.Format = helptext.JSON
	var sink envelopeCapture
	rc := Dispatch(ctx, req, &sink)
	return sink.env, rc
}

// execute starts a live session or runs the one task.
func (r *askRun) execute() int {
	f, c := r.f, &r.conf
	if f.live {
		return startLive(r.ctx, r, c.name, f.identity, f.format)
	}
	if r.jobRec != nil && r.jobRec.Live {
		return agent.RunHolder(r.jobRec, newClient().Launcher)
	}
	framed, prompt, err := r.readPrompt()
	if err != nil {
		return failAskTo(r.out, f.format, c.name, err, 1)
	}
	if strings.TrimSpace(prompt) == "" {
		r.fs.Usage()
		printAskFailureTo(r.out, f.format, c.name, errors.New("no task: give a prompt, or \"-\" to read stdin"))
		return 2
	}
	join := r.joinRecall(framed != nil, prompt)
	ctx, stop := signal.NotifyContext(r.ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP) // a kill finalizes the record
	defer stop()
	if framed != nil { // the remote end of `ask --host`: stdin closing means the local side cancelled or vanished
		go func() { _, _ = io.Copy(io.Discard, framed); stop() }()
	}
	c.timeout = askTimeoutFor(r.keys, r.ov, c.timeout, f.retry, f.job, c.tools, c.model, prompt)
	warnAskMemory(r.ag, c.enableMemory)
	c.debugFile = absDebugFile(c.debugFile)
	req, err := r.request(join())
	if err != nil {
		return failAskTo(r.out, f.format, c.name, err, 1)
	}
	return r.prepareAndRun(ctx, req)
}

// joinRecall runs memory recall on foreground and --job runs, skipping the --background parent and retries.
func (r *askRun) joinRecall(framed bool, prompt string) func() string {
	if framed || r.f.dryRun || r.f.background || (r.jobRec != nil && r.jobRec.RetryOf != "") {
		return func() string { return prompt }
	}
	if r.jobRec != nil {
		prompt = agent.WithoutReviewLoop(prompt)
	}
	jobRec := r.jobRec
	r.jobRec = nil
	defer func() { r.jobRec = jobRec }()
	joinMem := r.startRecall(prompt)
	joinGuide := r.startGuidance(prompt)
	return func() string { return joinGuide(joinMem()) }
}

// prepareAndRun arms and probes req, layers the overlay over it, prepares the dispatch, then detaches or runs it.
func (r *askRun) prepareAndRun(ctx context.Context, req agent.RunOptions) int {
	run := r.armRun()
	req = agent.MarkReviewLoop(req)
	if run != nil {
		req = run.probe(req)
	}
	ctx = r.dryCtx(ctx, req.Prompt)
	defer releaseRecover(ctx)
	return r.askPrepare(ctx, req, run)
}

// overlayedReq applies the resolved overlay to req and checks the agent can run it.
func (r *askRun) overlayedReq(ctx context.Context, req agent.RunOptions) (agent.RunOptions, error) {
	f, c := r.f, &r.conf
	ov, err := resolveOverlay(r.ov, f.background)
	if err != nil {
		return req, err
	}
	req = req.ApplyOverlay(ctx, ov)
	return req, agent.CheckCapabilities(c.name, req)
}

// askPrepare prepares the dispatch, then detaches or runs it and reports.
func (r *askRun) askPrepare(ctx context.Context, req agent.RunOptions, run *armRetry) int {
	f, c := r.f, &r.conf
	req, err := r.overlayedReq(ctx, req)
	if err != nil {
		return failAskTo(r.out, f.format, c.name, err, 2)
	}
	cl := newClient()
	ctx = providers.WithIdentity(ctx, f.identity)                           // unset: a paired row tries its SP first
	req.Identity = cmp.Or(f.identity, providers.UserIdentity(req.Identity)) // recorded: replay/reboot keeps a typed --user
	if dry, ok := ctx.Value(dryKey{}).(dryDoc); ok {
		return dryRun(ctx, req, dry, f.format, r.out)
	}
	if err := claimRecover(ctx); err != nil {
		return failAskTo(r.out, f.format, c.name, err, 1)
	}
	prepared, err := prepareRun(ctx, cl, req, r.jobRec, run)
	if err != nil {
		return failAskTo(r.out, f.format, c.name, err, prepareExitCode(err))
	}
	if err := takeClaim(r.jobRec, prepared.Record.ID); err != nil {
		if r.jobRec != nil {
			agent.RecordRefusal(r.jobRec.Agent, req, r.jobRec, err)
		}
		return failAskTo(r.out, f.format, c.name, err, 1)
	}
	finishRecover(ctx, prepared.Record.ID)
	if err := startAsk(ctx, r.jobRec, &prepared.Record); err != nil {
		return failAskTo(r.out, f.format, c.name, err, 1)
	}
	markRetryOf(ctx, &prepared.Record, f.background)
	saveErr := startPrepared(cl, prepared, f.background)
	if f.background {
		return spawnHeld(ctx, r.argvFlags(), prepared, c.native, f.format, c.name, saveErr)
	}
	if code, unsaved := unsavedHeld(ctx, prepared.Record, f.format, saveErr); unsaved {
		return code
	}
	return runSettled(ctx, cl, prepared, req, run, r.jobRec != nil, f.format, f.save, r.out)
}

// takeClaim clears the inherited dispatch claim and, unless this is a --job, claims it for id.
func takeClaim(jobRec *agent.Record, id string) error {
	claim := os.Getenv(agent.DispatchClaimEnv)
	if err := proc.Unsetenv(agent.DispatchClaimEnv); err != nil {
		return err
	}
	if jobRec != nil {
		return nil
	}
	return agent.ClaimDispatchID(claim, id)
}

// markRetryOf names the retried run on a background retry's record, for its --job child.
func markRetryOf(ctx context.Context, rec *agent.Record, background bool) {
	if r, ok := agent.RetriedOf(ctx); ok && background {
		rec.RetryOf = r.ID
	}
}

// startPrepared prints p's preflight lines and saves its record; a failed save is warned about unless background.
func startPrepared(cl *agent.Client, p *agent.Prepared, background bool) error {
	for _, l := range p.Chain.Preflight.Lines() {
		fmt.Fprintln(os.Stderr, "preflight:", l)
	}
	cl.Notify = quietPrinted(cl.Notify, p.Chain.Preflight)
	err := p.Record.Save()
	if err != nil && !background {
		fmt.Fprintf(os.Stderr, "ask: warning: dispatch record not saved, --retry may not find it: %v\n", err)
	}
	return err
}

// quietPrinted drops the skip entries notify would repeat after pf's preflight: lines; other messages pass.
func quietPrinted(notify func(string), pf *agent.Preflight) func(string) {
	if notify == nil || pf == nil || len(pf.Failed) == 0 {
		return notify
	}
	return func(s string) {
		rest, ok := strings.CutPrefix(s, agent.SkippedLead)
		if !ok {
			notify(s)
			return
		}
		kept := slices.DeleteFunc(strings.Split(rest, "; "), func(e string) bool {
			return slices.ContainsFunc(pf.Failed, func(f agent.Finding) bool { return strings.HasSuffix(e, ": preflight "+f.String()) })
		})
		if len(kept) > 0 {
			notify(agent.SkippedLead + strings.Join(kept, "; "))
		}
	}
}

func warnAskMemory(ag string, enableMemory bool) {
	if s, ok := agent.LookupSchema(ag); enableMemory && ok && s.CLI.Caps.Memory == agent.None {
		fmt.Fprintf(os.Stderr, "ask: --enable-memory has no effect on the %s agent (copilot only)\n", ag)
	}
}

// prepareExitCode is the code a Prepare error names, else 1.
func prepareExitCode(err error) int {
	if _, ok := errors.AsType[*agent.UnacceptedError](err); ok || errors.Is(err, providers.ErrModelSpec) {
		return 2
	}
	if usage, ok := errors.AsType[interface {
		error
		ExitCode() int
	}](err); ok {
		return usage.ExitCode()
	}
	return 1
}

func prepareRun(ctx context.Context, cl *agent.Client, req agent.RunOptions, jobRec *agent.Record, run *armRetry) (*agent.Prepared, error) {
	err := ctx.Err()
	var prepared *agent.Prepared
	if err == nil {
		go warmMask() // resolve the vault key while Prepare runs
		prepared, err = run.prepare(ctx, cl, req, jobRec)
	}
	if err != nil && jobRec != nil {
		agent.RecordRefusal(jobRec.Agent, req, jobRec, err)
	}
	return prepared, err
}

// askSpawn detaches a prepared dispatch as a background job; its child starts from the run values it was prepared with.
func askSpawn(ctx context.Context, typed []*flag.Flag, prepared *agent.Prepared, native bool, format, name string) int {
	if prepared.Opts.Values != nil {
		ctx = proc.WithValues(ctx, prepared.Opts.Values)
	}
	if err := agent.SpawnContext(ctx, &prepared.Record, backgroundExtraFlags(typed, prepared.Opts.Fallback, native)); err != nil {
		return failAsk(format, name, failSpawn(&prepared.Record, err))
	}
	if err := reportBackgroundStart(format, prepared.Record); err != nil {
		return helptext.Fail("%s: job %s started; write job id: %v", name, prepared.Record.ID, err)
	}
	return 0
}

// stdoutSink is the sink behind stdout for format: streamed text, nothing (json prints one envelope), or NDJSON.
func stdoutSink(format, dispatchID string) wire.Sink { return sinkTo(os.Stdout, format, dispatchID) }

// sinkTo is stdoutSink writing to out.
func sinkTo(out io.Writer, format, dispatchID string) wire.Sink {
	switch format {
	case helptext.JSON:
		return wire.Discard
	case agent.FormatStreamJSON:
		return maskedEvents{wire.NewJSONLSink(out, dispatchID)}
	}
	return wire.NewTextSink(out)
}

// backgroundExtraFlags carries explicit routing and identity flags over to the spawned --job child.
func backgroundExtraFlags(typed []*flag.Flag, fallback string, native bool) []string {
	var extra []string
	for _, f := range typed {
		switch f.Name {
		case "user":
			if f.Value.String() == providers.IdentityUser {
				extra = append(extra, "--user")
			}
		case "fallback":
			extra = append(extra, "--fallback", fallback)
		case "native":
			if native {
				extra = append(extra, "--native")
			}
		}
	}
	return extra
}

// reportBackgroundStart tells the caller how to track a detached job.
func reportBackgroundStart(format string, rec agent.Record) error {
	if format == helptext.JSON {
		return json.NewEncoder(os.Stdout).Encode(struct {
			ID  string `json:"id"`
			Log string `json:"log"`
		}{rec.ID, rec.Log})
	}
	_, err := fmt.Printf("job %s started — claude-code agents status|result|cancel %s\n", rec.ID, rec.ID)
	return err
}

// failAsk reports a pre-run failure; with --format json it prints the same envelope a run would.
func failAsk(format, agentName string, err error) int {
	return failAskTo(os.Stdout, format, agentName, err, 1)
}

// failAskCode is failAsk exiting with code (2 for a usage error).
func failAskCode(format, agentName string, err error, code int) int {
	return failAskTo(os.Stdout, format, agentName, err, code)
}

// verbFail prints a verb-prefixed error to stderr and returns code.
func verbFail(verb string, code int, format string, args ...any) int {
	prefix := "ask"
	if verb == "dispatch" {
		prefix = "agents dispatch"
	}
	msg := fmt.Sprintf(format, args...)
	if code == helptext.ExitUsage {
		return helptext.FailUsage("%s: %s", prefix, msg)
	}
	helptext.Fail("%s: %s", prefix, msg)
	return code
}

// failAskTo writes the failure envelope to w (default os.Stdout) and returns code.
func failAskTo(w io.Writer, format, agentName string, err error, code int) int {
	return failVerbTo("ask", w, format, agentName, err, code)
}

// failVerbTo is failAskTo with the stderr line prefixed for verb.
func failVerbTo(verb string, w io.Writer, format, agentName string, err error, code int) int {
	printAskFailureTo(w, format, agentName, err)
	return verbFail(verb, code, "%v", err)
}

// printAskFailureTo prints the typed failure envelope on w (default os.Stdout) when format is json.
func printAskFailureTo(w io.Writer, format, agentName string, err error) {
	if w == nil {
		w = os.Stdout
	}
	var werr error
	switch format {
	case helptext.JSON:
		werr = writeEnvelope(w, wire.FailureEnvelope(agentName, err))
	case agent.FormatStreamJSON:
		werr = sinkTo(w, format, "").Emit(wire.ResultEvent(wire.FailureEnvelope(agentName, err)))
	}
	if werr != nil {
		fmt.Fprintf(os.Stderr, "ask: failure envelope not written to stdout: %v\n", werr)
	}
}
