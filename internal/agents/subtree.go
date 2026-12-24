package agents

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/hooks/guide"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/workflow"
)

// Subtree is the pool tier a --runner pi dispatch takes, its workers' route, and whether its middle splits the task.
type Subtree struct {
	Role   route.PoolRole
	Tier   route.TierPoolSpec
	Worker route.Overlay
	Split  bool
}

// SubtreeAsk picks a dispatch's tier: route, parent, tools and shape; Splits asks for a split, NoMiddle for a leaf.
type SubtreeAsk struct {
	Route    route.Overlay
	Parent   ids.DispatchID
	Vault    string
	Tools    bool
	Multi    bool
	Splits   bool
	NoMiddle bool
	Resume   bool
}

// ChooseSubtree puts a --runner pi dispatch on the middle tier at a sub-tree root and on the leaf tier under a middle.
func ChooseSubtree(ctx context.Context, ask SubtreeAsk) (Subtree, bool, error) {
	if ask.Route.Runner != route.RunnerPi || ask.Resume {
		return Subtree{}, false, nil
	}
	topo, err := gateway.PoolTopologyFor(ctx, ask.Vault, "")
	if err != nil || topo == nil {
		return Subtree{}, false, err
	}
	worker := ask.Route
	if strings.EqualFold(string(worker.Agent), "auto") {
		worker.Agent = ""
	}
	worker.Agent = cmp.Or(worker.Agent, route.AgentID(topo.Leaf.AgentType))
	role := subtreeRole(ask, *topo)
	return Subtree{Role: role, Tier: topo.Tier(role), Worker: worker, Split: ask.Splits}, true, nil
}

// subtreeRole runs a middle's worker, and one task on a named model, as a leaf; any other call opens a sub-tree (D1).
func subtreeRole(ask SubtreeAsk, topo route.PoolTopology) route.PoolRole {
	t := Nest(subagents.Trace{Parent: ask.Parent})
	oneTask := ask.Route.Model != "" && !ask.Splits
	if !ask.Tools || ask.Multi || oneTask || ask.NoMiddle || t.Depth >= topo.EffectiveMaxDepth() {
		return route.PoolRoleLeaf
	}
	if t.Parent == "" {
		return route.PoolRoleMiddle
	}
	if p, err := readDispatchFile(DispatchDir(), t.Parent); err == nil && isMiddle(p.Trace) {
		return route.PoolRoleLeaf
	}
	return route.PoolRoleMiddle
}

// isMiddle reports a sub-tree's coordinator: the root of its own sub-tree at level 1, not a worker.
func isMiddle(t subagents.Trace) bool {
	return t.Root == t.Dispatch && t.Level == 1 && !t.Worker
}

// Overlay is the route this dispatch runs on: the tier under the caller's ask, which a middle keeps only pool-wide.
func (s Subtree) Overlay(ask route.Overlay) route.Overlay {
	if s.Role == route.PoolRoleMiddle {
		ask = route.Overlay{Pool: ask.Pool, Fallback: ask.Fallback, Surface: ask.Surface, Direct: ask.Direct}
	}
	ov := s.Tier.EffectiveOverlay(ask)
	if s.Role == route.PoolRoleLeaf {
		ov.Runner = route.RunnerPi
	}
	return ov
}

// rosterLabel preserves the requested identity through the coordinator and its worker.
func (s Subtree) rosterLabel(requested string) string {
	label := strings.TrimSpace(requested)
	if label != "" && !strings.EqualFold(label, string(route.RunnerPi)) {
		return label
	}
	if s.Worker.Agent.Valid() {
		return string(s.Worker.Agent)
	}
	return s.Tier.AgentType
}

// AbilityPlans are the tier's capabilities, bound for the route this dispatch runs on.
func (s Subtree) AbilityPlans(reg *DriverRegistry, hop route.Resolved) []subagents.AbilityPlan {
	var out []subagents.AbilityPlan
	for _, plan := range workflow.ParseTierAbilities(s.Tier.Capabilities).AbilityPlans(hop.Runner) {
		via := subagents.ViaHarness
		if plan.Ability == subagents.AbilityCodeMode && hop.Runner != route.RunnerPi {
			via = subagents.ViaNative
		}
		out = append(out, reg.Bind(plan.Ability, via, hop))
	}
	return out
}

// InSubtree runs the dispatch as s's tier; a middle gets the coordinator brief and its abilities.
func (r DispatchRun) InSubtree(reg *DriverRegistry, s Subtree) DispatchRun {
	r.subtree = s
	r.AgentType = s.rosterLabel(r.AgentType)
	if len(r.Plan.Hops) > 0 && len(r.abilities) == 0 {
		r.abilities = s.AbilityPlans(reg, r.Plan.Hops[0].Route)
	}
	return r
}

// defaultsToPi reports a single tools task that named no route and whose own plan would start on the pi runner.
func defaultsToPi(ctx context.Context, df dispatchFlags) bool {
	rf := df.rf
	if rf.Runner != "" || rf.Provider != "" || rf.Profile != "" || !df.tools || df.live || df.session != "" ||
		df.takeover != "" || isMultiBriefDispatch(df) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(df.agent), "auto") || strings.TrimSpace(df.agent) == "" {
		df.agent = string(route.AgentClaude)
	}
	plan, err := planAgentsDispatch(ctx, &df, true)
	hop, ok := plan.Primary()
	return err == nil && ok && hop.Route.Runner == route.RunnerPi
}

// MiddleInstalled reports whether the opencode binary the middle runs on is installed.
func MiddleInstalled() bool { return paths.NativeBinary(string(route.AgentOpencode)) != "" }

// middleUnready says why the planned middle cannot run: opencode is not installed or its route has no hop; else "".
func middleUnready(ctx context.Context, df dispatchFlags) string {
	if !MiddleInstalled() {
		return "opencode is not installed"
	}
	plan, err := planAgentsDispatch(ctx, &df, true)
	if err != nil || len(plan.Hops) == 0 {
		return cmp.Or(errString(err), plan.Reason, "its route has no hop")
	}
	return ""
}

// fallBackFromMiddle reruns the tier choice with no middle: straight on pi, or the caller's own route if pi has none.
func fallBackFromMiddle(ctx context.Context, df *dispatchFlags, asked dispatchFlags, defaulted bool, why string, w io.Writer) error {
	leaf := asked
	leaf.noMiddle, leaf.rf.Runner = true, string(route.RunnerPi)
	if err := applySubtree(ctx, &leaf); err != nil {
		return err
	}
	probe := leaf
	plan, err := planAgentsDispatch(ctx, &probe, true)
	to := "pi directly, with no coordinator watching it"
	switch routed := err == nil && len(plan.Hops) > 0; {
	case routed:
	case defaulted:
		leaf, to = asked, "the route as asked"
	default:
		to = "pi directly, which has no route either"
	}
	*df = leaf
	fmt.Fprintf(w, "claude-code agents dispatch: the opencode middle cannot run (%s): running on %s (notice only)\n",
		textx.Truncate(strings.Join(strings.Fields(why), " "), 160), to)
	return nil
}

// coordinatorPrompt briefs a middle: one worker or a split as classified, on the caller's route, restarted once.
func coordinatorPrompt(id ids.DispatchID, w route.Overlay, workerTimeout time.Duration, split bool) string {
	flags := []string{"--agent " + string(w.Agent), "--runner pi", "--parent " + string(id),
		"--timeout " + workerTimeout.String()}
	for _, kv := range [][2]string{{"--pool", string(w.Pool)}, {"--provider", string(w.Provider)},
		{"--profile", string(w.Profile)}, {"--model", string(w.Model)}, {"--tier", string(w.Tier)},
		{"--effort", string(w.Effort)}} {
		if kv[1] != "" {
			flags = append(flags, kv[0]+" "+kv[1])
		}
	}
	plan := coordinatorOne
	if split {
		plan = coordinatorSplit
	}
	if w.Model != "" {
		plan += " The caller chose the model " + string(w.Model) + ", and only a worker runs on it."
	}
	return fmt.Sprintf(coordinatorBrief, plan, strings.Join(flags, " "))
}

// The middle's first instruction, set by the task's classification: one worker, or one worker per part.
const (
	coordinatorOne = "This task was classified as one part. Give it unchanged to one worker and do not split it or " +
		"do it yourself: you are here to watch that worker for a timeout or an exit with no result, and to check what it returns."
	coordinatorSplit = "This task was classified as several parts. Split it into worker briefs with disjoint owned " +
		"files and the caller's done check, and run them at once. Never answer or edit from your own work."
)

// coordinatorBrief is the middle's system prompt; its verbs are the classified plan and the worker dispatch flags.
const coordinatorBrief = `You are the middle coordinator of a two-level dispatch sub-tree.
%s
Start each worker with: claude-code agents dispatch %s -- <brief>
A worker that stops on its deadline, or exits with no result, is started once more with the time left; after a second
failure, split its part or report it in unfixed.
When stuck or short on time, batch reads, checks and restarts in one code-mode call (run_goroutines, run_script).
Workers are terminal: never ask one to start another coordinator or workflow.
Worker briefs own only paths inside your Owns; a path outside them is handed back in needs_owns, yours or a worker's.
Collect the hand-backs, verify the combined result, and return the caller's requested output contract.`

// fansOut reports a task classified as several parts: a medium or high complexity tier, or owned paths in 2+ folders.
func fansOut(task string, owns []string) bool {
	goal := task
	if g := subagents.BriefText(task).Brief().Goal; g != "" {
		goal = g
	}
	if tier := guide.ComplexityTier(goal); tier == "medium" || tier == "high" {
		return true
	}
	dirs := map[string]bool{}
	for _, own := range owns {
		dirs[path.Dir(strings.TrimSuffix(filepath.ToSlash(own), "/**"))] = true
	}
	return len(dirs) >= 2
}

// workerTimeout gives each worker half of the middle's remaining time, so one restart fits before its deadline.
func workerTimeout(ctx context.Context, total time.Duration) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		left := time.Until(dl)
		if total <= 0 || left < total {
			total = left
		}
	}
	if total <= 0 {
		total = 30 * time.Minute
	}
	return max(total/2, time.Minute).Round(time.Second)
}

// middleFault says how a middle failed its task: no model call before it ended, or an ok end with no worker started.
func middleFault(res dispatchexec.Result) string {
	done := res.Completion
	switch {
	case done.Status != status.DispatchOK && done.Usage.Requests == 0:
		return "ended before its first model call"
	case done.Status == status.DispatchOK && !startedWorker(DispatchDir(), res.Record.ID):
		return "ended without starting a worker"
	}
	return ""
}

// startedWorker reports a record under dir whose parent is id; ids sort by start time, so only later names are read.
func startedWorker(dir string, id ids.DispatchID) bool {
	entries, err := os.ReadDir(dir)
	if err != nil || id == "" {
		return true
	}
	from, _ := slices.BinarySearchFunc(entries, string(id), func(e os.DirEntry, name string) int {
		return strings.Compare(e.Name(), name)
	})
	for _, e := range entries[from:] {
		name, isRecord := strings.CutSuffix(e.Name(), ".json")
		if !isRecord {
			continue
		}
		if rec, err := readDispatchFile(dir, ids.DispatchID(name)); err == nil && rec.Trace.Parent == id {
			return true
		}
	}
	return false
}
