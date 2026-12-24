package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/dispatch/plan"
	"github.com/edotau/claude-code/internal/dispatch/review"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

const planRunUsage = "claude-code plan run [--dry-run] [--ignore-preflight] [--doc-sweep] [--concurrency N]\n" +
	"       [--workdir DIR] [--format text|json] <file>"

type planRunPreview struct {
	Schema    int              `json:"schema"`
	Plan      ids.PlanID       `json:"plan"`
	RunID     ids.RunID        `json:"run_id"`
	Waves     [][]ids.OrderKey `json:"waves"`
	Ready     []ids.OrderKey   `json:"ready"`
	Edges     []subagents.Edge `json:"edges,omitempty"`
	Orders    int              `json:"orders"`
	Preflight []preflightRow   `json:"preflight"`
}

// preflightRow is one open order's route as plan run resolves it; Note names a fallback, Reason says why none.
type preflightRow struct {
	Order  ids.OrderKey  `json:"order"`
	Agent  route.AgentID `json:"agent,omitempty"`
	Served route.ModelID `json:"served,omitempty"`
	Login  route.LoginID `json:"login,omitempty"`
	Note   string        `json:"note,omitempty"`
	Reason string        `json:"reason,omitempty"`
}

func runPlanRun(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("plan run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "compute DAG waves and ready frontier without running orders")
	concurrency := fs.Int("concurrency", 2, "maximum orders running concurrently")
	workdir := fs.String("workdir", "", "working directory for order dispatches")
	stateDir := fs.String("state-dir", "", "state directory override for run logs")
	format := fs.String("format", "text", "output format (text|json)")
	ignore := fs.Bool("ignore-preflight", false, "start even when an open order has no route (owner override)")
	docSweep := fs.Bool("doc-sweep", false, "run doc-sweep workflow on the collector before end review")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(planRunUsage))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || (*format != "text" && *format != "json") || *concurrency < 1 {
		verb.PaintUsage(streams.Err, verb.UsageLine(planRunUsage))
		return verb.ExitUsage
	}
	doc, err := plan.Read(pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "plan run", err)
	}
	orders, states, err := planOrders(doc)
	if err != nil {
		return verb.FailRuntime(streams, "plan run", err)
	}
	dag, err := workflow.NewOrderDAG(orders)
	if err != nil {
		return verb.FailRuntime(streams, "plan run", err)
	}
	runID := newPlanRunID(time.Now())
	rows := preflightOrders(ctx, orders, states)
	if *dryRun {
		return renderPlanRunPreview(streams, *format, doc, runID, dag, states, rows)
	}
	if code := reportPreflight(streams, doc.ID, rows, *ignore); code != -1 {
		return code
	}
	return executePlanRun(ctx, streams, doc, orders, runID, *concurrency, *workdir, cmp.Or(*stateDir, paths.StateDir()), *format, *docSweep)
}

func planOrders(doc plan.PlanDoc) ([]subagents.Order, map[ids.OrderKey]status.WorkStatus, error) {
	if len(doc.Tasks) == 0 {
		return nil, nil, fmt.Errorf("plan %s has no tasks", doc.ID)
	}
	orders := make([]subagents.Order, len(doc.Tasks))
	states := make(map[ids.OrderKey]status.WorkStatus, len(doc.Tasks))
	for i, t := range doc.Tasks {
		orders[i] = t.Order()
		states[t.ID] = plan.NormalizeStatus(t.Status)
	}
	return orders, states, nil
}

func newPlanRunID(now time.Time) ids.RunID {
	stamp := now.UTC().Format("20060102T150405.000")
	return ids.RunID("run-" + stamp + "-" + fmt.Sprintf("%06x", now.UnixNano()&0xffffff))
}

func renderPlanRunPreview(
	streams verb.IO, format string, doc plan.PlanDoc, runID ids.RunID,
	dag *workflow.OrderDAG, states map[ids.OrderKey]status.WorkStatus, rows []preflightRow,
) int {
	waves, err := dag.Waves()
	if err != nil {
		return verb.FailRuntime(streams, "plan run", err)
	}
	readyOrders := dag.ReadyOrders(states, doc.Gates)
	readyKeys := make([]ids.OrderKey, len(readyOrders))
	for i, o := range readyOrders {
		readyKeys[i] = o.Key
	}
	prev := planRunPreview{
		Schema: 1, Plan: doc.ID, RunID: runID, Waves: waves, Ready: readyKeys, Edges: dag.Edges(), Orders: len(doc.Tasks),
		Preflight: rows,
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, prev)
	}
	fmt.Fprintf(streams.Out, "%s (%s): %d orders, %d waves, %d ready\n", doc.ID, runID, prev.Orders, len(waves), len(readyKeys))
	for i, w := range waves {
		parts := make([]string, len(w))
		for j, k := range w {
			parts[j] = string(k)
		}
		fmt.Fprintln(streams.Out, textx.Truncate(fmt.Sprintf("  wave %d: %s", i+1, strings.Join(parts, ", ")), 80))
	}
	writePreflight(streams.Out, rows)
	return verb.ExitOK
}

func executePlanRun(
	ctx context.Context, streams verb.IO, doc plan.PlanDoc, orders []subagents.Order,
	runID ids.RunID, concurrency int, workdir, stateDir, format string, docSweep bool,
) int {
	store, err := workflow.NewRunStore(stateDir, runID)
	if err != nil {
		return verb.FailRuntime(streams, "plan run", err)
	}
	reg, closeReg, err := agents.NewDriverRegistry()
	if err != nil {
		return verb.FailRuntime(streams, "plan run", err)
	}
	defer closeReg()
	lanes, err := newPlanLanes(ctx, workflow.ResolveWorkdir(workdir), doc)
	if err != nil {
		return verb.FailRuntime(streams, "plan run", err)
	}
	lanes.store = store
	lanes.docSweep = docSweep
	sched := &workflow.Scheduler{
		PrepareOrder: lanes.prepareOrder,
		Store:        store, Concurrency: concurrency, Gates: doc.Gates, Land: lanes.land,
		RunOrder: func(octx context.Context, ord subagents.Order, t subagents.Trace) (subagents.Completion, error) {
			ln, err := lanes.open(octx, ord)
			if err != nil {
				return subagents.Completion{Status: status.DispatchFailed, Error: err.Error()}, err
			}
			return runScheduledOrder(octx, reg, ln.Path, ord, t.Owner, streams.Err)
		},
	}
	out, err := sched.Run(ctx, subagents.Run{Schema: 1, ID: runID, Plan: doc.ID, Orders: orders})
	notPassed := out.Nodes[string(runID)] != status.WorkPassed
	err = errors.Join(err, lanes.integrate(ctx, streams.Err, notPassed, &out))
	return renderPlanResult(streams, format, doc.ID, out, err)
}

func (p *planLanes) integrate(ctx context.Context, output io.Writer, partial bool, out *workflow.RunStatus) error {
	p.integration = subagents.Integration{Status: "retained", Partial: partial, Collector: p.collector.Branch}
	started := time.Now()
	err := p.finish(ctx, output)
	out.Integration = &p.integration
	if logErr := p.store.AppendFinish(started, workflow.FinishEvent{Phase: "integration", Integration: out.Integration}); logErr != nil {
		fmt.Fprintf(output, "record integration: %v\n", logErr)
	}
	return err
}

func renderPlanResult(streams verb.IO, format string, id ids.PlanID, out workflow.RunStatus, err error) int {
	notPassed := out.Integration.Partial
	if format == "json" {
		if code := verb.WriteJSONExit(streams, out); code != verb.ExitOK {
			return code
		}
		if err != nil || notPassed {
			return verb.ExitRuntime
		}
		return verb.ExitOK
	}
	fmt.Fprintf(streams.Out, "run %s (%s): %s (%d nodes)\n", out.Run, id, out.Nodes[string(out.Run)], len(out.Nodes))
	fmt.Fprintf(streams.Out, "collector %s: %s partial=%t reviewed=%s landed=%s\n", out.Integration.Collector,
		out.Integration.Status, notPassed, out.Integration.Reviewed, out.Integration.Landed)
	if err != nil {
		return verb.FailRuntime(streams, "plan run", err)
	}
	if notPassed {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

const (
	defaultOrderDeadline    = 30 * time.Minute
	regressionOrderDeadline = 45 * time.Minute
	defaultOrderLandWait    = 10 * time.Minute
	regressionOrderLandWait = 20 * time.Minute
)

// orderHasRegressionTests reports whether ord runs tagged regression or race suites that need longer timers.
func orderHasRegressionTests(ord subagents.Order) bool {
	signals := []string{"-tags=regression", "-tags regression", "_regression_test.go", "-race"}
	fields := []string{ord.Verify}
	fields = append(fields, ord.Owns...)
	if ord.Brief != nil {
		fields = append(fields, ord.Brief.Goal, ord.Brief.DoneCheck)
	}
	for _, field := range fields {
		lower := strings.ToLower(field)
		for _, sig := range signals {
			if strings.Contains(lower, sig) {
				return true
			}
		}
	}
	return false
}

// orderDeadline extends the default order timeout when an order runs tagged regression or race suites.
func orderDeadline(ord subagents.Order) time.Duration {
	if ord.Budget.Deadline > 0 {
		return ord.Budget.Deadline
	}
	if orderHasRegressionTests(ord) {
		return regressionOrderDeadline
	}
	return defaultOrderDeadline
}

// orderLandWait extends the merge-train wait timeout when an order's verify gate includes regression or race suites.
func orderLandWait(ord subagents.Order) time.Duration {
	if orderHasRegressionTests(ord) {
		return regressionOrderLandWait
	}
	return defaultOrderLandWait
}

func runScheduledOrder(
	ctx context.Context, reg *agents.DriverRegistry, workdir string, ord subagents.Order, owner ids.TaskRef, notices io.Writer,
) (subagents.Completion, error) {
	ctx, cancel := context.WithTimeout(ctx, orderDeadline(ord))
	defer cancel()
	task := orderPrompt(ord)
	rp, sub, note, err := planOrderRoute(ctx, ord, task, workdir)
	if err != nil {
		return subagents.Completion{Status: status.DispatchFailed, Error: err.Error()}, err
	}
	if note != "" {
		fmt.Fprintf(notices, "plan run: order %s: %s (notice only)\n", ord.Key, note)
	}
	role := subagents.RoleAuthor
	if ord.Brief != nil && ord.Brief.Role != "" {
		role = ord.Brief.Role
	}
	schema, err := workflow.HandbackSchema()
	if err != nil {
		return subagents.Completion{Status: status.DispatchFailed, Error: err.Error()}, err
	}
	run := agents.DispatchRun{
		Plan: rp, Workdir: workdir, Prompt: task, Owner: owner, Owns: ord.Owns, Role: role, Tools: true, OutputSchema: schema,
	}
	if sub.Role != "" {
		run = run.InSubtree(reg, sub)
	}
	res, err := agents.RunDispatch(ctx, reg, run)
	return res.Completion, err
}

// planOrderRoute plans an order through the sub-tree's middle; with no usable middle it plans pi, then its own route.
func planOrderRoute(
	ctx context.Context, ord subagents.Order, task, workdir string,
) (rp route.RoutePlan, sub agents.Subtree, note string, err error) {
	ask := ord.Route
	ask.Runner = cmp.Or(ask.Runner, route.RunnerPi)
	rp, sub, err = planOrderTier(ctx, ask, agents.SubtreeAsk{Route: ask, Tools: true, Splits: true}, task, workdir)
	why := orderRouteFault(rp, err)
	if !agents.MiddleInstalled() {
		why = "opencode is not installed"
	}
	if sub.Role != route.PoolRoleMiddle || why == "" {
		return rp, sub, "", err
	}
	note = "the opencode middle cannot run (" + textx.Truncate(strings.Join(strings.Fields(why), " "), 160) + "): running on "
	rp, sub, err = planOrderTier(ctx, ask, agents.SubtreeAsk{Route: ask, Tools: true, NoMiddle: true}, task, workdir)
	if orderRouteFault(rp, err) == "" || ord.Route.Runner != "" {
		return rp, sub, note + "pi directly, with no coordinator watching it", err
	}
	rp, sub, err = planOrderTier(ctx, ord.Route, agents.SubtreeAsk{Route: ord.Route}, task, workdir)
	return rp, sub, note + "the order's own route", err
}

// orderRouteFault says why a planned order cannot run, or "" when its plan has a hop.
func orderRouteFault(rp route.RoutePlan, err error) string {
	if err != nil {
		return err.Error()
	}
	if len(rp.Hops) > 0 {
		return ""
	}
	return cmp.Or(rp.Reason, skipText(rp.Skipped), "no route")
}

// planOrderTier plans ask on the tier pick chooses for it; an ask off the pi runner is planned as it stands.
func planOrderTier(
	ctx context.Context, ask route.Overlay, pick agents.SubtreeAsk, task, workdir string,
) (route.RoutePlan, agents.Subtree, error) {
	sub, inSubtree, err := agents.ChooseSubtree(ctx, pick)
	if err != nil {
		return route.RoutePlan{}, agents.Subtree{}, err
	}
	named := ask.Provider != ""
	if inSubtree {
		ask = sub.Overlay(ask)
	}
	flags := gateway.ResolveFlags{
		Provider: string(ask.Provider), Profile: string(ask.Profile), Model: string(ask.Model), Runner: string(ask.Runner),
		Tier: string(ask.Tier), Effort: string(ask.Effort), Pool: string(ask.Pool), Fallback: string(ask.Fallback),
		Surface: ask.Surface, Direct: ask.Direct, Batch: true, Task: task, TierProvider: !named && ask.Provider != "",
	}
	if workdir != "" {
		flags.Affinity = &gateway.RunnerAffinity{Workdir: workdir, Tools: true}
	}
	resolved, err := gateway.PlanDispatch(ctx, ask.Agent, gateway.WithProfileProvider(ctx, flags))
	return resolved, sub, err
}

// preflightOrders plans each order not passed or struck as runScheduledOrder will, so a missing route shows first.
func preflightOrders(ctx context.Context, orders []subagents.Order, states map[ids.OrderKey]status.WorkStatus) []preflightRow {
	var rows []preflightRow
	for _, ord := range orders {
		if st := states[ord.Key]; st == status.WorkPassed || st == status.WorkCanceled {
			continue
		}
		row := preflightRow{Order: ord.Key, Agent: ord.Route.Agent}
		rp, _, note, err := planOrderRoute(ctx, ord, orderPrompt(ord), "")
		if row.Reason = orderRouteFault(rp, err); row.Reason == "" {
			hop, _ := rp.Primary()
			row.Agent, row.Served, row.Login = hop.Route.Agent, cmp.Or(hop.Route.Served, hop.Route.Model), hop.Route.Login
			row.Note = note
		}
		rows = append(rows, row)
	}
	return rows
}

// skipText joins the planner's first skip reasons so an empty plan says which gate dropped each candidate.
func skipText(skipped []route.SkipReason) string {
	parts := make([]string, 0, min(len(skipped), 3))
	for _, s := range skipped[:min(len(skipped), 3)] {
		parts = append(parts, s.Gate+": "+s.Reason)
	}
	return strings.Join(parts, "; ")
}

// reportPreflight prints the preflight, fails the plan when an open order has no route, and returns -1 to go on.
func reportPreflight(streams verb.IO, planID ids.PlanID, rows []preflightRow, ignore bool) int {
	unresolved := 0
	for _, r := range rows {
		if r.Reason != "" {
			unresolved++
		}
	}
	if unresolved == 0 {
		return -1
	}
	writePreflight(streams.Err, rows)
	if ignore {
		fmt.Fprintf(streams.Err, "plan run: %d order(s) have no route; starting anyway (--ignore-preflight)\n", unresolved)
		return -1
	}
	fmt.Fprintf(streams.Err, "plan run %s: %d order(s) have no route; nothing started. Fix the route or login, "+
		"or pass --ignore-preflight\n", planID, unresolved)
	return verb.ExitRuntime
}

func writePreflight(w io.Writer, rows []preflightRow) {
	if len(rows) == 0 {
		return
	}
	fmt.Fprintln(w, "  preflight:")
	for _, r := range rows {
		if r.Reason == "" {
			fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("    %s %s → %s on %s", r.Order, r.Agent, r.Served, r.Login), 120))
			if r.Note != "" {
				verb.WriteLine(w, textx.WrapIndent(r.Note, 100, 8))
			}
			continue
		}
		fmt.Fprintf(w, "    %s %s: no route\n", r.Order, r.Agent)
		verb.WriteLine(w, textx.WrapIndent(strings.Join(strings.Fields(r.Reason), " "), 100, 8))
	}
}

// orderPrompt renders the task's brief, filling what a plan's scalar brief leaves out from the order itself.
func orderPrompt(ord subagents.Order) string {
	title := strings.TrimSpace(fmt.Sprintf("Order %s: %s", ord.Key, ord.Title))
	b := subagents.Brief{Schema: subagents.BriefSchema}
	if ord.Brief != nil {
		b = *ord.Brief
	}
	b.Goal = cmp.Or(strings.TrimSpace(b.Goal), title)
	if len(b.Owns) == 0 {
		b.Owns, b.ReadOnly = ord.Owns, b.ReadOnly || len(ord.Owns) == 0
	}
	b.DoneCheck = cmp.Or(strings.TrimSpace(b.DoneCheck), strings.TrimSpace(ord.Verify), "hand back status done")
	if len(ord.Predecessors) > 0 {
		b.Context = append([]string(nil), b.Context...)
		for _, prior := range ord.Predecessors {
			line := fmt.Sprintf("Predecessor %s at %s; check: %s; reported: %s; unresolved: %s",
				prior.Key, prior.Commit, prior.Check, prior.Summary, strings.Join(prior.Unfixed, "; "))
			if len(prior.Decisions) > 0 {
				line += "; decisions: " + strings.Join(prior.Decisions, "; ")
			}
			b.Context = append(b.Context, line)
		}
	}
	if rendered, err := b.Render(); err == nil && strings.TrimSpace(rendered) != "" {
		return rendered
	}
	return title
}

// planLanes gives each order its own lane off the collector; poolSeen trees pre-date the run and are never removed.
type planLanes struct {
	tasks       map[ids.OrderKey]plan.Task
	integration subagents.Integration
	repo        string
	doc         plan.PlanDoc
	collector   subagents.Lane
	store       *workflow.RunStore
	docSweep    bool
	mu          sync.Mutex
	lanes       map[ids.OrderKey]subagents.Lane
	poolSeen    map[string]bool
	poolKnown   bool
}

func newPlanLanes(ctx context.Context, repo string, doc plan.PlanDoc) (*planLanes, error) {
	collector, err := lane.Create(ctx, lane.CreateOpts{
		Repo: repo, Slug: ids.LaneName(doc.ID.Slug() + "-collector"), Role: subagents.LaneCollector, Reuse: true,
	})
	if err != nil {
		return nil, fmt.Errorf("collector lane: %w", err)
	}
	p := &planLanes{repo: repo, doc: doc, collector: collector, lanes: map[ids.OrderKey]subagents.Lane{},
		poolSeen: map[string]bool{}}
	p.tasks = make(map[ids.OrderKey]plan.Task, len(doc.Tasks))
	for _, task := range doc.Tasks {
		p.tasks[task.ID] = task
	}
	if pool, err := lane.NewPool(repo, lane.PoolOptions{}); err == nil {
		slots, err := pool.List(ctx)
		for _, slot := range slots {
			p.poolSeen[slot.Path] = true
		}
		p.poolKnown = err == nil
	}
	p.syncCollector(ctx)
	return p, nil
}

// syncCollector fast-forwards or cleanly merges target into the collector without failing a passed task (R40).
func (p *planLanes) syncCollector(ctx context.Context) {
	start := time.Now()
	res, err := lane.SyncTarget(ctx, p.repo, p.collector, p.collector.Target)
	changed := res.Action == "fast_forwarded" || res.Action == "merged_target"
	reason := ""
	if res.Action == "conflict_deferred" {
		reason = "conflict deferred: " + strings.Join(res.ConflictedFiles, ", ")
	}
	p.note(start, workflow.FinishEvent{Phase: "sync", Changed: changed, Error: errText(err, reason)})
}

// sweepPool removes the pool trees the train created during this run; failures are reported, never returned (R40).
func (p *planLanes) sweepPool(ctx context.Context, w io.Writer) {
	if !p.poolKnown {
		fmt.Fprintln(w, "plan run: pool cleanup skipped: the pool could not be listed when the run began")
		return
	}
	pool, err := lane.NewPool(p.repo, lane.PoolOptions{})
	if err == nil {
		var removed []string
		var skipped []lane.SweepSkipped
		removed, skipped, err = pool.Discard(ctx, p.poolSeen)
		for _, path := range removed {
			fmt.Fprintf(w, "plan run: removed pool worktree %s\n", path)
		}
		for _, s := range skipped {
			fmt.Fprintf(w, "plan run: kept pool worktree %s (%s)\n", s.Path, s.Reason)
		}
	}
	if err != nil {
		fmt.Fprintf(w, "plan run: pool cleanup: %v\n", err)
	}
}

// open cuts the order's lane from the collector's tip, or reuses a kept lane of that name, and lands on the collector.
func (p *planLanes) open(ctx context.Context, ord subagents.Order) (subagents.Lane, error) {
	ln, err := lane.Create(ctx, lane.CreateOpts{
		Repo: p.repo, Slug: p.doc.ID.Lane(ord.Key), Target: p.collector.Branch, Owns: ord.Owns,
		Reuse: true, Trace: subagents.Trace{Owner: p.doc.ID.Task(ord.Key), Lane: p.doc.ID.Lane(ord.Key)},
	})
	if err != nil {
		return ln, fmt.Errorf("order %s lane: %w", ord.Key, err)
	}
	if ln, err = p.syncOwns(ctx, ln, ord.Owns); err != nil {
		return ln, fmt.Errorf("order %s lane owns: %w", ord.Key, err)
	}
	p.mu.Lock()
	p.lanes[ord.Key] = ln
	p.mu.Unlock()
	return ln, nil
}

// syncOwns rewrites a reused lane's recorded Owns to the re-dispatched order's so a widened order lands its edits.
func (p *planLanes) syncOwns(ctx context.Context, ln subagents.Lane, owns []string) (subagents.Lane, error) {
	if slices.Equal(ln.Owns, owns) {
		return ln, nil
	}
	record, oid, ok, err := lane.Load(ctx, p.repo, ln.Name)
	if err != nil || !ok {
		return ln, err
	}
	record.Owns = slices.Clone(owns)
	if _, err := gitx.WriteJSON(ctx, p.repo, lane.MetaRef(ln.Name), record, oid); err != nil {
		return ln, err
	}
	ln.Owns = record.Owns
	return ln, nil
}

// land commits an order's edits, lands them on the collector via the train, ticks its task and removes the lane.
func (p *planLanes) land(ctx context.Context, ord subagents.Order, completion subagents.Completion) error {
	p.mu.Lock()
	ln, ok := p.lanes[ord.Key]
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("order %s has no lane", ord.Key)
	}
	msg := textx.Truncate(fmt.Sprintf("chore(plan): %s %s %s", p.doc.ID.Slug(), ord.Key, ord.Title), 72) + "\n\n" + p.doc.ID.Task(ord.Key).Trailer()
	item, err := p.evidence(ord)
	if err != nil {
		return err
	}
	deliverySummary(&item, ord, completion)
	d, err := lane.Deliver(ctx, lane.DeliverOpts{Repo: p.repo, Lane: ln, Message: msg, Gate: ord.Verify,
		Wait: orderLandWait(ord),
		BeforeEnqueue: func(tip string) error {
			item.Tip = tip
			return p.saveEvidence(item)
		}})
	if d.Ejected {
		item.Pending = false
		err = errors.Join(err, p.saveEvidence(item))
	}
	if err != nil || !d.Landed {
		return errors.Join(err, fmt.Errorf("order %s not landed (%s); its lane stays at %s", ord.Key, d.Reason, ln.Path))
	}
	item.Commit = d.Tip
	if err := p.completeOrder(item); err != nil {
		return err
	}
	err = lane.Remove(ctx, p.repo, string(ln.Name), false)
	p.syncCollector(ctx)
	return err
}

// finish reviews target..collector, fixes MEDIUM+ findings up to maxReviewFixRounds, and lands the collector on SHIP.
func (p *planLanes) finish(ctx context.Context, w io.Writer) error {
	defer p.sweepPool(context.WithoutCancel(ctx), w)
	p.syncCollector(ctx)
	tip, err := gitx.RevParse(ctx, p.repo, "refs/heads/"+p.collector.Branch+"^{commit}")
	if err != nil {
		return err
	}
	if done, err := gitx.IsAncestor(ctx, p.repo, tip, "refs/heads/"+p.collector.Target); err != nil || done {
		if done {
			p.integration.Status, p.integration.Landed = "already_integrated", tip
		}
		return err
	}
	p.checkOrSweepDocs(ctx, w)
	rev, err := p.reviewAndFix(ctx, w)
	p.integration.Reviewed = rev.Reviewed
	if err != nil {
		return err
	}
	if !reviewShipped(rev) {
		fmt.Fprintf(w, "plan run: review of %s..%s has open findings; collector left at %s\n", p.collector.Target,
			p.collector.Branch, p.collector.Path)
		review.FormatText(w, rev)
		return nil
	}
	msg := textx.Truncate("chore(plan): land "+p.doc.ID.Slug(), 72)
	start := time.Now()
	targetRef := "refs/heads/" + p.collector.Target + "^{commit}"
	before, err := gitx.RevParse(ctx, p.repo, targetRef)
	if err != nil {
		return err
	}
	d, err := lane.Deliver(ctx, lane.DeliverOpts{Repo: p.repo, Lane: p.collector, Message: msg, Reviewed: rev.Reviewed})
	p.note(start, workflow.FinishEvent{Phase: "land", Changed: d.Landed, Error: errText(err, d.Reason)})
	if err != nil || !d.Landed {
		return errors.Join(err, fmt.Errorf("collector not landed on %s (%s)", p.collector.Target, d.Reason))
	}
	p.integration.Status, p.integration.Landed = "landed", d.Tip
	after, err := gitx.RevParse(ctx, p.repo, targetRef)
	if err != nil {
		return err
	}
	releaseHeldFixes(ctx, p.repo, before, after, w)
	fmt.Fprintf(w, "plan run: landed %s on %s\n", p.collector.Branch, p.collector.Target)
	return lane.Remove(ctx, p.repo, string(p.collector.Name), false)
}

// checkOrSweepDocs scans collector comment violations report-only, or runs doc-sweep when --doc-sweep is set.
func (p *planLanes) checkOrSweepDocs(ctx context.Context, w io.Writer) {
	base, err := gitx.MergeBase(ctx, p.repo, p.collector.Target, p.collector.Branch)
	if err != nil {
		return
	}
	files, err := review.ChangedSinceBase(ctx, p.collector.Path, base)
	if err != nil || len(files) == 0 {
		return
	}
	start := time.Now()
	rep, err := analyze.CheckComments(ctx, analyze.CommentScanOptions{Root: p.collector.Path, Paths: files})
	p.note(start, workflow.FinishEvent{Phase: "doc-sweep", Findings: len(rep.Violations), Error: errText(err, "")})
	if err != nil || len(rep.Violations) == 0 {
		return
	}
	if !p.docSweep {
		fmt.Fprintf(w, "plan run: doc-sweep scan found %d comment violation(s) on %s (pass --doc-sweep to clean up)\n",
			len(rep.Violations), p.collector.Branch)
		return
	}
	sweepStart := time.Now()
	ds := defaultDocSweepFlags()
	ds.diffRef, ds.target, ds.land = base+".."+p.collector.Branch, p.collector.Branch, true
	ds.opts = workflow.RunOpts{Format: "text", Workdir: p.collector.Path}
	code := runDocSweep(ctx, defaultGraphBackend(), ds, verb.IO{Out: w, Err: w})
	reason := ""
	if code != verb.ExitOK {
		reason = fmt.Sprintf("exit %d", code)
	}
	p.note(sweepStart, workflow.FinishEvent{Phase: "doc-sweep", Changed: code == verb.ExitOK, Error: reason})
}

// reviewAndFix reviews the collector and runs fixer rounds until SHIP, maxReviewFixRounds or a no-change round.
func (p *planLanes) reviewAndFix(ctx context.Context, w io.Writer) (subagents.Review, error) {
	base, err := gitx.MergeBase(ctx, p.repo, p.collector.Target, p.collector.Branch)
	if err != nil {
		return subagents.Review{}, err
	}
	cfg := review.Config{Repo: p.collector.Path, Base: base, Head: p.collector.Branch, Rounds: 1, Bar: status.SeverityMedium,
		Owner: p.doc.ID.Task("review")}
	for round := 1; ; round++ {
		start := time.Now()
		rev, err := execReviewLoop(ctx, cfg, 0)
		p.note(start, reviewFinishEvent(round, rev, err))
		if err != nil {
			return rev, fmt.Errorf("review %s..%s: %w; collector left at %s", cfg.Base, cfg.Head, err, p.collector.Path)
		}
		edited, err := commitReviewerEdits(ctx, p.collector.Path,
			textx.Truncate(fmt.Sprintf("fix(plan): %s reviewer fixes %d", p.doc.ID.Slug(), round), 72), p.doc.ID.Task("review").Trailer())
		if err != nil || round > maxReviewFixRounds || (reviewShipped(rev) && !edited) {
			return rev, err
		}
		if reviewShipped(rev) {
			fmt.Fprintf(w, "plan run: the reviewer's fixes are committed on %s; reviewing them\n", p.collector.Branch)
			continue
		}
		start = time.Now()
		changed, err := p.fixCollector(ctx, base, round)
		changed = changed || edited
		p.note(start, workflow.FinishEvent{Phase: "fix", Round: round, Changed: changed, Error: errText(err, "")})
		if err != nil || !changed {
			fmt.Fprintf(w, "plan run: fix round %d/%d left %s unchanged (err=%v)\n", round, maxReviewFixRounds,
				p.collector.Branch, err)
			return rev, nil
		}
		fmt.Fprintf(w, "plan run: fix round %d/%d committed on %s; reviewing again\n", round, maxReviewFixRounds,
			p.collector.Branch)
	}
}

// fixCollector runs one reviewer-fixer in the collector, commits its edits and reports whether the tip moved.
func (p *planLanes) fixCollector(ctx context.Context, base string, round int) (bool, error) {
	ref := "refs/heads/" + p.collector.Branch + "^{commit}"
	before, err := gitx.RevParse(ctx, p.repo, ref)
	if err != nil {
		return false, err
	}
	rep, err := dispatchReviewFix(ctx, reviewFixArgs{
		repo: p.repo, base: base, head: p.collector.Branch, lane: string(p.collector.Name),
		workdir: p.collector.Path, pool: string(route.PoolDatabricks), level: defaultReviewFixLevel,
		maxFindings: review.DefaultMaxFindings, maxIter: maxReviewFixRounds, syncRun: true,
	}, "")
	if err != nil || !rep.Started {
		return false, err
	}
	msg := textx.Truncate(fmt.Sprintf("fix(plan): %s review round %d", p.doc.ID.Slug(), round), 72) + "\n\n" + p.doc.ID.Task("review").Trailer()
	if _, err := lane.Commit(ctx, p.collector.Path, msg); err != nil && !errors.Is(err, lane.ErrNothingToCommit) {
		return false, err
	}
	after, err := gitx.RevParse(ctx, p.repo, ref)
	return err == nil && after != before, err
}

// note records one end-phase step beside the run's log; a failed write never fails the run (R40).
func (p *planLanes) note(start time.Time, ev workflow.FinishEvent) {
	if p.store != nil {
		_ = p.store.AppendFinish(start, ev)
	}
}

func reviewFinishEvent(round int, rev subagents.Review, err error) workflow.FinishEvent {
	ev := workflow.FinishEvent{Phase: "review", Round: round, Error: errText(err, "")}
	if n := len(rev.Rounds); n > 0 {
		last := rev.Rounds[n-1]
		ev.Verdict, ev.Findings, ev.PatchID = string(last.Verdict), len(last.Findings), last.ReviewedPatchID
	}
	return ev
}

// errText is the error's text, else the fallback reason a step gave for not finishing.
func errText(err error, reason string) string {
	if err != nil {
		return err.Error()
	}
	return reason
}

func reviewShipped(rev subagents.Review) bool {
	n := len(rev.Rounds)
	return n > 0 && rev.Rounds[n-1].Verdict == status.ReviewShip
}
