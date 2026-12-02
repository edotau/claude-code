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
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/remote/egress"
	"github.com/edotau/claude-code/internal/routing/jev"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
)

// hostBatchProxy gives a bare batch its own phase proxy; a batch whose lines or env name a group already has one.
func hostBatchProxy(ctx context.Context, id string, tasks []batchTask) func() {
	bare := func(t batchTask) bool { return t.Group == "" && t.Err == nil }
	if !slices.ContainsFunc(tasks, bare) || agent.InheritedProxyLive(ctx) {
		return func() {}
	}
	group, closeProxy := agent.HostPhaseProxy(ctx, strings.ToLower(id))
	for i := range tasks {
		if bare(tasks[i]) {
			tasks[i].Group = group
		}
	}
	return closeProxy
}

// defaultJobs is the default pool size: min(4, GOMAXPROCS).
func defaultJobs() int { return min(4, runtime.GOMAXPROCS(0)) }

// batchOpts are the ask flags that apply to a whole --batch run; Identity is the --user value, empty when unset.
type batchOpts struct {
	Jobs            int
	FailFast        bool
	Agent, Fallback string
	Native          bool
	Auto            string // the workspace databricks:auto picked for the batch; "" when the confinement was not an auto pick
	Identity        string
	Swap            bool // --fallback was typed and allows another model
	TimeoutHeld     bool // a typed --timeout or an overlay timeout holds the deadline: no tools default
	Reg             *providers.Registry
	Pending         map[string]int // lines already given a workspace: the load the in-flight markers do not show yet
}

// buildTask validates one line like the ask flags and attaches the routing step; routing waits for Prepare.
func buildTask(ctx context.Context, l parsedLine, o batchOpts, base agent.RunOptions, cwd string,
	seen map[string]bool, newClient func() *agent.Client) (batchTask, error) {
	base.Fallback, base.Native = o.Fallback, o.Native
	t, err := parseTask(l, o.Agent, base, o.TimeoutHeld, cwd, seen)
	if err != nil {
		return t, err
	}
	req := t.Req
	req.Agent = t.Agent
	if req, err = confineLine(ctx, t.Agent, req); err != nil {
		return t, fmt.Errorf("line %d: %w", l.N, err)
	}
	req = agent.MarkReviewLoop(req) // the line's own agent, tools and permissions decide
	if req, t.arm, err = probeBatchArm(l.N, t.Agent, l.Task.Profile, base.Provider, o, req); err != nil {
		return t, err
	}
	t.Req = req
	cl := newClient()
	t.Prepare = func(ctx context.Context) (*agent.Prepared, error) {
		var p *agent.Prepared
		var err error
		if t.arm != nil {
			p, err = t.arm.prepare(ctx, cl, req, nil)
		} else {
			p, err = cl.Prepare(ctx, req, nil)
		}
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", l.N, err)
		}
		return p, nil
	}
	return t, nil
}

func probeBatchArm(n int, agentName, lineProfile, baseProvider string, o batchOpts, req agent.RunOptions) (agent.RunOptions, *armRetry, error) {
	if o.Auto == "" || cmp.Or(lineProfile, baseProvider) != "" || !req.Route.IsZero() {
		return req, nil, nil
	}
	o.Swap = !req.FallbackDefaulted && req.Fallback != route.FallbackNone
	pick, err := linePick(agentName, req.Model, o)
	if err != nil {
		return req, nil, fmt.Errorf("line %d: %w", n, err)
	}
	req.AutoArm, req.Lead, req.Provider = true, "", ""
	arm := &armRetry{agentName: agentName, model: req.Model, strict: !o.Swap && typedModel(req.Model), tried: []string{pick}}
	return arm.probe(req), arm, nil
}

// linePick is the workspace for one batch line: the shared pick when the batch has no counter, else its own.
func linePick(agentName, model string, o batchOpts) (string, error) {
	if o.Pending == nil || o.Reg == nil {
		return o.Auto, nil
	}
	q := armQuery{AgentName: agentName, Model: model, Strict: !o.Swap && typedModel(model), Pending: o.Pending}
	return reportPick(pickWith(o.Reg, q, time.Now()))
}

// runBatch runs a task per line on the pool (a bad line fails alone); 0 all ok, 2 every line model-refused, else 1.
func runBatch(ctx context.Context, lines []parsedLine, o batchOpts, base agent.RunOptions,
	newClient func() *agent.Client, out io.Writer) (id string, code int) {
	ctx = providers.WithIdentity(ctx, o.Identity)
	cwd, err := os.Getwd() // resolved once here: a pool goroutine must never fall back to the process cwd
	if err != nil {
		fmt.Fprintf(os.Stderr, "claude-code: ask: %v\n", err)
		return "", 1
	}
	seen := map[string]bool{}
	tasks := make([]batchTask, 0, len(lines))
	usage := 0
	for _, l := range lines {
		t, err := buildTask(ctx, l, o, base, cwd, seen, newClient)
		if err != nil {
			t.Err = err
			fmt.Fprintf(os.Stderr, "claude-code: ask: %v\n", err)
		}
		if errors.Is(err, providers.ErrModelSpec) || errors.Is(err, errColonForm) {
			usage++
		}
		tasks = append(tasks, t)
	}
	id = newID()
	defer hostBatchProxy(ctx, id, tasks)()
	po := poolOptions{ID: id, Jobs: o.Jobs, FailFast: o.FailFast, Out: out, Log: os.Stderr}
	switch {
	case runTasks(ctx, tasks, po):
		return id, 0
	case usage == len(tasks):
		return id, 2
	}
	return id, 1
}

// poolOptions configures runTasks; Out is read when runTasks is called, so a swapped os.Stdout is honored.
type poolOptions struct {
	ID       string    // stamped on every envelope as batch_id
	Jobs     int       // dispatches run at once; <= 0 means defaultJobs
	FailFast bool      // the first failed task cancels every queued and running one
	Out      io.Writer // one envelope JSON per line, in completion order
	Log      io.Writer // per-task progress lines tagged with the task id; nil discards
}

type batchOutput struct {
	ID string `json:"id"`
	wire.Envelope
}

type batchDone struct {
	i   int
	env wire.Envelope
	ok  bool
}

// batchRun is the state shared by a batch's workers: the serialized log writer, the limiter.
type batchRun struct {
	o        poolOptions
	logM     sync.Mutex
	lim      *retry.Limiter
	stop     func() // cancels the batch
	jev      map[string][]agent.JevPair
	finished []chan struct{}
}

// jevByTask logs Open-Jev's "does B need A" answers on both tasks' records; confident yes answers order B after A.
func jevByTask(ctx context.Context, tasks []batchTask) map[string][]agent.JevPair {
	if len(tasks) < 2 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	briefs := make([]string, len(tasks))
	for i, t := range tasks {
		briefs[i] = t.Req.Prompt
	}
	out := map[string][]agent.JevPair{}
	for _, p := range agent.JevPairs(ctx, briefs) {
		out[tasks[p.A].ID] = append(out[tasks[p.A].ID], p)
		out[tasks[p.B].ID] = append(out[tasks[p.B].ID], p)
	}
	return out
}

// waitDeps waits for every earlier task a < i that Open-Jev says i confidently needs before i claims a slot.
func (b *batchRun) waitDeps(ctx context.Context, t batchTask, i int) error {
	for _, p := range b.jev[t.ID] {
		if p.B == i && p.Warning == "" && p.Needs == "yes" && p.Confidence >= jev.Confident {
			select {
			case <-b.finished[p.A]:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

var ensureTunnel = egress.Ensure

// prewarmTunnel starts the batch's egress tunnel once while setup runs; errors are the real request's to report.
func prewarmTunnel(ctx context.Context, host string, n int) {
	if n < 2 || host == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, _ = ensureTunnel(ctx, host)
	}()
}

// runTasks streams one envelope per task to o.Out as each finishes; true only if every task was ok.
func runTasks(ctx context.Context, tasks []batchTask, o poolOptions) bool {
	jobs := max(cmp.Or(o.Jobs, defaultJobs()), 1)
	bctx, cancel := context.WithCancel(agent.WithBatchPrep(ctx))
	defer cancel()
	bctx = agent.WithDispatchPreparation(bctx)
	prewarmTunnel(bctx, egress.HostContext(bctx), len(tasks))
	finished := make([]chan struct{}, len(tasks))
	for i := range finished {
		finished[i] = make(chan struct{})
	}
	b := &batchRun{o: o, lim: retry.NewBatchLimiter(jobs), stop: cancel, jev: jevByTask(bctx, tasks), finished: finished}
	allOK := true
	emit := func(env wire.Envelope, ok bool) {
		env.BatchID = o.ID
		if o.Out != nil && json.NewEncoder(o.Out).Encode(batchOutput{ID: env.TaskID, Envelope: maskEnvelope(env)}) != nil {
			cancel() // nobody reads stdout any more: stop spending tokens
			ok = false
		}
		if !ok {
			allOK = false
			if o.FailFast && cancelsBatch(env) {
				cancel()
			}
		}
	}
	done := make(chan batchDone, len(tasks))
	var queue []int
	for i, t := range tasks {
		if t.Err != nil {
			close(finished[i])
			emit(taskFailure(t, t.Err), false)
			continue
		}
		queue = append(queue, i)
	}
	go b.feed(bctx, tasks, queue, done)
	for d := range done {
		emit(d.env, d.ok)
	}
	return allOK
}

// feed claims the queue in input order; tasks with confident dependencies wait in their own goroutine before claiming.
func (b *batchRun) feed(ctx context.Context, tasks []batchTask, queue []int, done chan<- batchDone) {
	var wg sync.WaitGroup
	defer func() { wg.Wait(); close(done) }()
	for _, i := range queue {
		t := tasks[i]
		if b.hasDeps(t, i) {
			wg.Go(func() { b.waitAndClaim(ctx, &wg, t, i, done) })
			continue
		}
		b.claim(ctx, &wg, t, i, done)
	}
}

func (b *batchRun) hasDeps(t batchTask, i int) bool {
	for _, p := range b.jev[t.ID] {
		if p.B == i && p.Warning == "" && p.Needs == "yes" && p.Confidence >= jev.Confident {
			return true
		}
	}
	return false
}

func (b *batchRun) waitAndClaim(ctx context.Context, wg *sync.WaitGroup, t batchTask, i int, done chan<- batchDone) {
	if err := b.waitDeps(ctx, t, i); err != nil {
		b.failBeforeStart(ctx, ctx, t, i, err, done, false)
		return
	}
	b.claim(ctx, wg, t, i, done)
}

// claim reserves a slot for t, then prepares and runs it in its own goroutine.
func (b *batchRun) claim(ctx context.Context, wg *sync.WaitGroup, t batchTask, i int, done chan<- batchDone) {
	sl, err := b.lim.Reserve(ctx)
	sctx := retry.WithBatchSlot(ctx, b.lim, sl) // settle needs the limiter to free the slot
	if err != nil {
		b.failBeforeStart(ctx, sctx, t, i, err, done, false)
		return
	}
	wg.Go(func() { b.execute(ctx, sctx, t, i, done) })
}

// execute prepares and runs t on its reserved slot and reports to done.
func (b *batchRun) execute(ctx, sctx context.Context, t batchTask, i int, done chan<- batchDone) {
	prepared, err := prepareTask(ctx, t)
	if err != nil {
		b.failBeforeStart(ctx, sctx, t, i, err, done, true)
		return
	}
	defer close(b.finished[i])
	defer retry.Settle(sctx)
	env, ok := b.run(sctx, t, prepared)
	done <- batchDone{i, env, ok}
}

// prepareTask runs t.Prepare; a panic becomes the same fatal error a panicking run reports, so one task fails alone.
func prepareTask(ctx context.Context, t batchTask) (p *agent.Prepared, err error) {
	defer func() {
		if r := recover(); r != nil {
			p, err = nil, retry.Fatal(t.Agent, fmt.Errorf("panic: %v", r))
		}
	}()
	return t.Prepare(ctx)
}

// failBeforeStart reports t as failed before it ran; stopFirst stops a FailFast batch before Settle frees the slot.
func (b *batchRun) failBeforeStart(ctx, sctx context.Context, t batchTask, i int, err error, done chan<- batchDone, stopFirst bool) {
	cancelled := ctx.Err() != nil
	if cancelled {
		err = fmt.Errorf("cancelled before start: %w", context.Canceled)
	}
	stop := func() {
		if b.o.FailFast && !cancelled {
			b.stop() // before the next task is considered, so it never starts
		}
	}
	if stopFirst {
		stop()
		retry.Settle(sctx)
	} else {
		retry.Settle(sctx)
		stop()
	}
	close(b.finished[i])
	done <- batchDone{i, taskFailure(t, err), false}
}

// taskFailure is the error envelope of a task that never ran.
func taskFailure(t batchTask, err error) wire.Envelope {
	env := wire.FailureEnvelope(t.Agent, err)
	env.TaskID = t.ID
	return env
}

// cancelsBatch reports whether a failed envelope should cancel a fail-fast batch: a cancellation itself does not.
func cancelsBatch(env wire.Envelope) bool { return env.Error == nil || env.Error.Kind != "canceled" }

// logf writes one progress line tagged with the task id.
func (b *batchRun) logf(id, format string, a ...any) {
	if b.o.Log == nil {
		return
	}
	b.logM.Lock()
	defer b.logM.Unlock()
	fmt.Fprintf(b.o.Log, "ask[%s]: %s\n", id, fmt.Sprintf(format, a...))
}

// run executes one task with its own stream, log sink and dispatch record; a panic becomes an error envelope.
func (b *batchRun) run(ctx context.Context, t batchTask, p *agent.Prepared) (env wire.Envelope, ok bool) {
	rec := &p.Record
	rec.TaskID, rec.BatchID, rec.PlanTask = t.ID, b.o.ID, t.Plan
	rec.JevPairs = b.jev[t.ID]
	ctx = agent.WithBatchRun(ctx, b.lim)
	if t.Group != "" {
		ctx = agent.WithProxyGroup(ctx, t.Group)
	}
	if b.o.FailFast {
		ctx = retry.WithFailFast(ctx, b.stop)
	}
	start := time.Now()
	defer func() { // runs after the recover below has set env: any failed task cancels before its slot is settled
		if !ok && b.o.FailFast && cancelsBatch(env) {
			b.stop()
		}
	}()
	defer b.recoverTask(t, rec, start, &env, &ok)
	if err := rec.Save(); err != nil { // fail-open: the log is for replay and forensics, never a gate on the run
		b.logf(t.ID, "dispatch record %s not saved: %v", rec.ID, err)
	}
	p, res, err := b.runTask(ctx, t, p)
	rec = &p.Record
	for _, d := range res.Dropped {
		b.logf(t.ID, "%s", droppedNote(d, res.Agent))
	}
	b.logf(t.ID, "dispatch %s", rec.ID)
	env = agent.EnvelopeOf(res, err, res.DispatchID)
	env.TaskID = t.ID
	return env, err == nil && env.Status == wire.StatusOK
}

// runTask shares the workspace retry with foreground asks while keeping fail-fast at the task boundary.
func (b *batchRun) runTask(ctx context.Context, t batchTask, p *agent.Prepared) (*agent.Prepared, wire.Result, error) {
	cl := taskClient(p, func(s string) { b.logf(t.ID, "%s", s) })
	arm := t.arm != nil && p.Opts.Agent == t.Agent
	exec := func(ctx context.Context, p *agent.Prepared) (wire.Result, error) {
		p.Record.TaskID, p.Record.BatchID, p.Record.PlanTask = t.ID, b.o.ID, t.Plan
		return cl.Exec(ctx, p, wire.Discard, agent.RunRecordedOpts{Hold: arm})
	}
	if arm { // like a foreground ask: every workspace attempt shares one record, concluded once with all hops
		ctx = retry.WithFailFast(ctx, func() {})
		t.arm.record = &p.Record
		p, res, err := t.arm.attempts(ctx, cl, p, p.Opts, exec)
		return p, res, p.Record.Conclude(res, err, agent.RunRecordedOpts{Notify: cl.Notify})
	}
	res, err := exec(ctx, p)
	return p, res, err
}

// taskClient is the dispatch client of one batch task: progress goes to notify, a prepared launcher wins.
func taskClient(p *agent.Prepared, notify func(string)) *agent.Client {
	cl := agent.NewClient(nil, nil, notify)
	if p.Opts.Launcher != nil {
		cl.Launcher = p.Opts.Launcher
	}
	return cl
}

// recoverTask, deferred by run, turns a panic into a finished record and an error envelope in *env and *ok.
func (b *batchRun) recoverTask(t batchTask, rec *agent.Record, start time.Time, env *wire.Envelope, ok *bool) {
	r := recover()
	if r == nil {
		return
	}
	err := retry.Fatal(t.Agent, fmt.Errorf("panic: %v", r))
	rec.Finish(wire.Result{Agent: t.Agent, Status: wire.StatusError}, err, time.Since(start))
	if serr := rec.Save(); serr != nil {
		b.logf(t.ID, "dispatch record %s not saved: %v", rec.ID, serr)
	}
	*env, *ok = wire.NewEnvelope(wire.Result{Agent: t.Agent, Status: wire.StatusError}, err, rec.ID), false
	env.TaskID = t.ID
}

// batchExclusive are the ask flags that make no sense on a batch of independent tasks.
var batchExclusive = []string{"retry", "job", "background", "session", "attach", "rubric", "debug-file"}

// runAskBatch runs the JSONL tasks in src (a file, or "-" for stdin) on a bounded pool, one envelope per line.
func runAskBatch(ctx context.Context, r *askRun, src string, o batchOpts, base agent.RunOptions) int {
	if err := checkBatchFlags(r, o); err != nil {
		return failAskCode("text", o.Agent, err, 2)
	}
	return runAskBatchInput(ctx, src, o, base)
}

func checkBatchFlags(r *askRun, o batchOpts) error {
	var bad error
	if r.fs.NArg() > 0 {
		bad = errors.New("--batch takes tasks from the JSONL source, not a positional task")
	}
	for _, f := range batchExclusive {
		if r.typed(f) {
			bad = fmt.Errorf("--batch cannot be combined with --%s", f)
		}
	}
	if bad == nil {
		bad = checkBatchRun(r.fs, o)
	}
	return bad
}

// checkBatchRun rejects a non-JSON --format and a --jobs below 1.
func checkBatchRun(fs *flag.FlagSet, o batchOpts) error {
	if helptext.Explicit(fs, "format") && fs.Lookup("format").Value.String() != helptext.JSON {
		return errors.New("--batch always prints JSON envelopes; drop --format or pass --format json")
	}
	if o.Jobs < 1 {
		return fmt.Errorf("--jobs %d: need at least 1", o.Jobs)
	}
	return nil
}

func runAskBatchInput(ctx context.Context, src string, o batchOpts, base agent.RunOptions) int {
	in := io.Reader(os.Stdin)
	if src != "-" {
		f, err := os.Open(src)
		if err != nil {
			return failAskCode("text", o.Agent, fmt.Errorf("--batch: %w", err), 2)
		}
		defer f.Close()
		in = f
	}
	lines, err := readTaskLines(in)
	if err != nil {
		return failAskCode("text", o.Agent, fmt.Errorf("--batch: %w", err), 2)
	}
	if len(lines) == 0 {
		return failAskCode("text", o.Agent, errors.New("--batch: no tasks in the input"), 2)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGPIPE) // a closed stdout cancels
	defer stop()
	id, code := runBatch(ctx, lines, o, base, newClient, os.Stdout)
	if code != 0 {
		fmt.Fprintf(os.Stderr, "ask: %s: not every task was ok\n", id)
	}
	return code
}
