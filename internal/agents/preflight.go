package agents

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/workflow"
)

// preflightWorkers bounds how many routes or warm-ups one preflight asks for at once.
const preflightWorkers = 8

// fanOutSlots is how many leaves run at once: the configured workers, and never less than the caps asked for.
func fanOutSlots(ctx context.Context, tier route.TierPoolSpec, perProvider map[string]int) int {
	asked := 0
	for _, n := range perProvider {
		asked += n
	}
	if tier.MaxWorkers == 0 {
		if topo, err := gateway.PoolTopologyFor(ctx, "", ""); err == nil && topo != nil {
			tier = topo.Leaf
		}
	}
	return max(cmp.Or(tier.MaxWorkers, workflow.DefaultSlots), asked)
}

// preflightFanOut resolves every route and warms the first leaves' worktrees and Pi workers before any leaf starts.
func preflightFanOut(
	ctx context.Context, df dispatchFlags, mgr *lane.Pool, base string, first, flat []subagents.Brief, errw io.Writer,
) {
	start := time.Now()
	ready := slices.DeleteFunc(slices.Clone(first), func(b subagents.Brief) bool { return len(b.After) > 0 })
	ready = ready[:min(df.slots, len(ready))]
	writers := slices.DeleteFunc(slices.Clone(ready), func(b subagents.Brief) bool { return b.ReadOnly })
	warmed := make(chan []string, 1)
	go func() {
		var trees []string
		var err error
		if mgr != nil && base != "" && len(writers) > 0 {
			trees, err = mgr.Warm(ctx, base, len(writers))
		}
		if err != nil {
			fmt.Fprintf(errw, "preflight: worktrees not warmed, leaves make their own: %v\n", err)
		}
		warmed <- trees
	}()
	pi := preflightRoutes(ctx, df, flat, errw)
	trees := <-warmed
	var pools daemon.WarmReply
	if !slices.ContainsFunc(writers, func(b subagents.Brief) bool { return !pi[b.Key] }) {
		pools = preflightPi(ctx, trees)
	}
	fmt.Fprintf(errw, "preflight: %d runs, %d at once; %d worktrees ready, Pi workers: %d ready, %d starting (%s)\n",
		len(flat), min(df.slots, len(flat)), len(trees), pools.Ready, pools.Started, time.Since(start).Round(time.Millisecond))
}

// preflightPi asks for one warm Pi worker in each worktree.
func preflightPi(ctx context.Context, trees []string) daemon.WarmReply {
	var sum daemon.WarmReply
	replies, _ := parallel.Map(ctx, preflightWorkers, trees, func(ctx context.Context, dir string) (daemon.WarmReply, error) {
		return gateway.WarmDaemonPiPool(ctx, dir, 1), nil
	})
	for _, r := range replies {
		sum.Ready, sum.Started = sum.Ready+r.Ready, sum.Started+r.Started
	}
	return sum
}

// preflightRoutes names each brief that has no route and returns the keys of those that run on Pi.
func preflightRoutes(ctx context.Context, df dispatchFlags, briefs []subagents.Brief, errw io.Writer) map[ids.OrderKey]bool {
	plans, _ := parallel.Map(ctx, preflightWorkers, briefs, func(ctx context.Context, b subagents.Brief) (route.RoutePlan, error) {
		plan, err := resolveBriefRoute(ctx, b, df)
		if err != nil {
			plan.Reason = err.Error()
		}
		return plan, nil
	})
	pi := map[ids.OrderKey]bool{}
	for i, plan := range plans {
		if len(plan.Hops) == 0 {
			fmt.Fprintf(errw, "preflight: brief %d (%s) has no route: %s\n", i, briefs[i].Key, plan.Reason)
			continue
		}
		pi[briefs[i].Key] = plan.Hops[0].Route.Runner == route.RunnerPi
	}
	return pi
}

// freePoolTrees stops the idle Pi workers in the pool's unused worktrees, so a cleanup can remove them.
func freePoolTrees(ctx context.Context, mgr *lane.Pool) error {
	slots, err := mgr.List(ctx)
	if err != nil {
		return err
	}
	var dirs []string
	for _, slot := range slots {
		if slot.State == "idle" {
			dirs = append(dirs, slot.Path)
		}
	}
	return gateway.DropDaemonPi(ctx, dirs)
}

// SweepWorktrees stops the idle Pi workers in repo's linked worktrees, then removes the worktrees nobody uses.
func SweepWorktrees(ctx context.Context, repo string, dryRun bool) (lane.SweepReport, error) {
	if trees, err := gitx.WorktreeList(ctx, repo); err == nil && !dryRun && len(trees) > 1 {
		dirs := make([]string, 0, len(trees)-1)
		for _, tree := range trees[1:] {
			dirs = append(dirs, tree.Path)
		}
		_ = gateway.DropDaemonPi(ctx, dirs)
	}
	return lane.Sweep(ctx, repo, lane.SweepOptions{DryRun: dryRun})
}
