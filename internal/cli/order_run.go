package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/plan"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

const planRunUsage = "claude-code plan run [--dry-run] [--concurrency N] [--workdir DIR] [--format text|json] <file>"

type planRunPreview struct {
	Plan   ids.PlanID       `json:"plan"`
	RunID  ids.RunID        `json:"run_id"`
	Waves  [][]ids.OrderKey `json:"waves"`
	Ready  []ids.OrderKey   `json:"ready"`
	Edges  []subagents.Edge `json:"edges,omitempty"`
	Orders int              `json:"orders"`
}

func runPlanRun(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("plan run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "compute DAG waves and ready frontier without running orders")
	concurrency := fs.Int("concurrency", 2, "maximum orders running concurrently")
	workdir := fs.String("workdir", "", "working directory for order dispatches")
	stateDir := fs.String("state-dir", "", "state directory override for run logs")
	format := fs.String("format", "text", "output format (text|json)")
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
	if *dryRun {
		return renderPlanRunPreview(streams, *format, doc, runID, dag, states)
	}
	return executePlanRun(ctx, streams, doc, orders, runID, *concurrency, *workdir, cmp.Or(*stateDir, paths.StateDir()), *format)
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
	dag *workflow.OrderDAG, states map[ids.OrderKey]status.WorkStatus,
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
		Plan: doc.ID, RunID: runID, Waves: waves, Ready: readyKeys, Edges: dag.Edges(), Orders: len(doc.Tasks),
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
	return verb.ExitOK
}

func executePlanRun(
	ctx context.Context, streams verb.IO, doc plan.PlanDoc, orders []subagents.Order,
	runID ids.RunID, concurrency int, workdir, stateDir, format string,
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
	dir := workflow.ResolveWorkdir(workdir)
	sched := &workflow.Scheduler{
		Store: store, Concurrency: concurrency, Gates: doc.Gates,
		RunOrder: func(octx context.Context, ord subagents.Order, _ subagents.Trace) (subagents.Completion, error) {
			return runScheduledOrder(octx, reg, dir, ord)
		},
	}
	out, err := sched.Run(ctx, subagents.Run{Schema: 1, ID: runID, Plan: doc.ID, Orders: orders})
	if format == "json" {
		if code := verb.WriteJSONExit(streams, out); code != verb.ExitOK {
			return code
		}
		if err != nil {
			return verb.ExitRuntime
		}
		return verb.ExitOK
	}
	fmt.Fprintf(streams.Out, "run %s (%s): %s (%d nodes)\n", out.Run, doc.ID, out.Nodes[string(runID)], len(out.Nodes))
	if err != nil {
		return verb.FailRuntime(streams, "plan run", err)
	}
	return verb.ExitOK
}

func runScheduledOrder(
	ctx context.Context, reg *agents.DriverRegistry, workdir string, ord subagents.Order,
) (subagents.Completion, error) {
	rf := gateway.ResolveFlags{
		Provider: string(ord.Route.Provider), Profile: string(ord.Route.Profile),
		Model: string(ord.Route.Model), Runner: string(ord.Route.Runner),
		Tier: string(ord.Route.Tier), Effort: string(ord.Route.Effort),
		Pool: string(ord.Route.Pool), Fallback: string(ord.Route.Fallback),
		Direct: ord.Route.Direct, Batch: true, Task: orderPrompt(ord),
	}
	rp, err := gateway.PlanOrWiden(ctx, ord.Route.Agent, gateway.WithProfileProvider(ctx, rf))
	if err != nil {
		return subagents.Completion{Status: status.DispatchFailed, Error: err.Error()}, err
	}
	role := subagents.RoleAuthor
	if ord.Brief != nil && ord.Brief.Role != "" {
		role = ord.Brief.Role
	}
	res, err := agents.RunDispatch(ctx, reg, agents.DispatchRun{
		Plan: rp, Workdir: workdir, Prompt: rf.Task, Owns: ord.Owns, Role: role,
	})
	return res.Completion, err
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
	if rendered, err := b.Render(); err == nil && strings.TrimSpace(rendered) != "" {
		return rendered
	}
	return title
}
