package agents

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/workflow"
)

// DispatchRun is one supervised task: the plan's hops in order, in workdir, with this process's environment.
type DispatchRun struct {
	Plan         route.RoutePlan
	abilities    []subagents.AbilityPlan
	Workdir      string
	Prompt       string
	AgentType    string
	agentsDir    string
	Role         subagents.BriefRole
	subtree      Subtree
	parent       ids.DispatchID
	sessionID    string
	takeoverOf   ids.DispatchID // set: run as a takeover of that record (exec.Supervisor.Takeover)
	dispatchID   ids.DispatchID
	taskKey      string
	timeout      time.Duration
	maxTurns     int
	Tools        bool // the leaf gets the agent's native tools; false runs it answer-only
	ReadOnly     bool // enforces read-only tool clamping and dirty-snapshot checks even when Tools is true
	scanGate     string
	OutputSchema []byte
	Owns         []string
	Owner        ids.TaskRef
	ContractDir  string
	Live         bool
	LiveDir      string
	HoldWait     bool // when true, wait for a held live session to expire or cancel before returning
	retries      int  // extra tries of a failed one-hop dispatch, each after a cooldown; callers with their own loop pass 0
	slotHeld     bool // true when the caller's leafSpreader already acquired the login slot
}

func RunDispatch(ctx context.Context, reg *drivers.Registry, run DispatchRun) (dispatchexec.Result, error) {
	hops := make([]route.Resolved, 0, len(run.Plan.Hops))
	for _, hop := range run.Plan.Hops {
		hops = append(hops, hop.Route)
	}
	if len(hops) == 0 {
		return dispatchexec.Result{}, fmt.Errorf("no route: %s", cmp.Or(run.Plan.Reason, "no hop"))
	}
	if !run.slotHeld && hops[0].Login.Valid() {
		releaseSlot := gateway.HoldLoginSlot(hops[0].Login)
		defer releaseSlot()
	}
	id := run.dispatchID
	if id == "" {
		id = NewDispatchID(hops[0].Agent, time.Now())
	}
	trace := placeInSubtree(Nest(subagents.Trace{Dispatch: id, Parent: run.parent, TaskKey: run.taskKey, Owner: run.Owner}),
		run.subtree.Role, hops[0].Runner)
	readOnly := run.ReadOnly || readOnlyInherited()
	env := withReadOnlyEnv(withOwnerEnv(withScanGateEnv(ChildEnv(id), run.scanGate), trace.Owner), readOnly)
	spec := subagents.LaunchSpec{
		Trace: trace, Route: hops[0],
		Prompt: run.Prompt, Workdir: run.Workdir, Env: env, Tools: run.Tools,
		Abilities: CapDepth(ctx, run.abilities, trace, os.Stderr), AgentType: cmp.Or(run.AgentType, string(hops[0].Agent)),
		Role: run.Role, ReadOnly: readOnly, Live: run.Live, SessionID: run.sessionID,
		Owner:        HostSession(),
		OutputSchema: run.OutputSchema,
		MaxTurns:     max(0, run.maxTurns),
		Budget:       meter.BudgetSpec{Deadline: run.timeout, MaxTurns: max(0, run.maxTurns)},
	}
	if run.subtree.Role == route.PoolRoleMiddle && !fanOutCapped(spec.Abilities) {
		split := run.subtree.Split || fansOut(run.Prompt, run.Owns)
		spec.SystemPrompt = coordinatorPrompt(id, run.subtree.Worker, workerTimeout(ctx, run.timeout), split)
	}
	return runConfiguredDispatch(ctx, reg, run, hops, spec)
}

// withOwnerEnv replaces any owner entry in env with the plan task's ref when it is valid.
func withOwnerEnv(env []string, owner ids.TaskRef) []string {
	if !owner.IsValid() {
		return env
	}
	prefix := subagents.OwnerEnv + "="
	out := slices.DeleteFunc(slices.Clone(env), func(e string) bool { return strings.HasPrefix(e, prefix) })
	return append(out, prefix+string(owner))
}

// placeInSubtree roots a middle's own sub-tree at level 1 and marks a leaf or pi run as a worker.
func placeInSubtree(t subagents.Trace, role route.PoolRole, runner route.Runner) subagents.Trace {
	if role == route.PoolRoleMiddle {
		t.Root, t.Level, t.Worker = t.Dispatch, 1, false
		return t
	}
	t.Worker = role == route.PoolRoleLeaf || runner == route.RunnerPi
	return t
}

// fanOutCapped reports a fan_out ability CapDepth turned off, so the dispatch runs as a leaf.
func fanOutCapped(plans []subagents.AbilityPlan) bool {
	return slices.ContainsFunc(plans, func(p subagents.AbilityPlan) bool {
		return p.Ability == subagents.AbilityFanOut && !p.Applied
	})
}

// hostSessionEnv is the variable Claude Code gives its tool processes: the session a dispatch is started from.
const hostSessionEnv = "CLAUDE_CODE_SESSION_ID"

// HostSession is the owner every launch spec built here carries, so a workflow stage is attributed like a dispatch.
func HostSession() string { return strings.TrimSpace(os.Getenv(hostSessionEnv)) }

// exposureNote labels a route whose child can read the upstream credential; proxy and none add nothing.
func exposureNote(r route.Resolved) string {
	if r.Exposure != string(reach.ExposureRealCredential) {
		return ""
	}
	return "  exposure: " + r.Exposure
}

// runConfiguredDispatch applies the matched roster contract onto spec and supervises dispatch hops.
func runConfiguredDispatch(
	ctx context.Context, reg *drivers.Registry, run DispatchRun, hops []route.Resolved, spec subagents.LaunchSpec,
) (dispatchexec.Result, error) {
	roster := workflow.LoadRosterDir(defaultAgentsDir(run.agentsDir))
	target := cmp.Or(strings.TrimSpace(run.AgentType), string(hops[0].Agent))
	if run.subtree.Role == route.PoolRoleMiddle {
		target = cmp.Or(run.subtree.Tier.AgentType, string(hops[0].Agent))
	}
	if entry, ok := roster.Lookup(target); ok {
		wantContract := run.Role != "" || len(run.OutputSchema) > 0
		entry.ApplyToSpec(&spec, roster, wantContract)
	}
	if spec.Tools && spec.Workdir != "" && len(run.Owns) > 0 {
		spec.ExpectEdit = !spec.ReadOnly && (run.Role == subagents.RoleAuthor || run.Role == subagents.RoleRepair)
		spec.Prompt = workflow.AppendOwnedContext(ctx, "", paths.RepoRootOrDir(spec.Workdir), spec.Prompt, run.Owns)
	}
	cStore, cid, err := openDispatchContract(run, spec.Trace.Dispatch, hops[0])
	if err != nil {
		return dispatchexec.Result{}, err
	}
	hold, err := liveHolderFor(run)
	if err != nil {
		reportUnsettled(cid, settleDispatchContract(cStore, cid, dispatchexec.Result{}, err))
		return dispatchexec.Result{}, err
	}
	sup := dispatchexec.New(DispatchDir(), reg, nil).
		WithPrepare(gateway.PrepareDispatchHop).WithRetries(run.retries)
	if hold != nil {
		sup = sup.WithHolder(hold.holder)
	}
	var res dispatchexec.Result
	var runErr error
	if run.takeoverOf != "" {
		res, runErr = sup.Takeover(ctx, run.takeoverOf, spec, hops)
	} else {
		res, runErr = sup.Run(ctx, spec, hops)
	}
	reportUnsettled(cid, settleDispatchContract(cStore, cid, res, runErr))
	if hold != nil {
		if runErr != nil || res.Completion.Status != status.DispatchOK {
			_ = hold.close()
		} else if run.HoldWait {
			hold.wait(ctx, res.Record.SessionID)
		}
	}
	return res, runErr
}

// dispatchIssued holds every id this process has given out, so a burst of dispatches cannot share one.
var dispatchIssued = struct {
	sync.Mutex
	ids map[ids.DispatchID]struct{}
}{ids: map[ids.DispatchID]struct{}{}}

// stampFile holds the last stamp any process gave out, so two started in one millisecond never share a record.
const stampFile = ".last-stamp"

// claimStamp returns now, or the stamp after the last one claimed in dir; without the file it returns now as is.
func claimStamp(dir string, now int64) int64 {
	path, stamp := filepath.Join(dir, stampFile), now
	_ = fsx.WithFileLock(path, func() error {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		last, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if last >= now && last < now+time.Minute.Milliseconds() {
			stamp = last + 1
		}
		return os.WriteFile(path, strconv.AppendInt(nil, stamp, 10), 0o600)
	})
	return stamp
}

// NewDispatchID stamps now to the millisecond; an id already given out, by any process, moves to the next free stamp.
func NewDispatchID(agent route.AgentID, now time.Time) ids.DispatchID {
	dispatchIssued.Lock()
	defer dispatchIssued.Unlock()
	for ms := claimStamp(DispatchDir(), now.UnixMilli()); ; ms++ {
		id := ids.DispatchID(time.UnixMilli(ms).UTC().Format(dispatchStampLayout) + "-" + string(agent))
		if _, taken := dispatchIssued.ids[id]; !taken {
			dispatchIssued.ids[id] = struct{}{}
			return id
		}
	}
}

// maxRetries caps --retries: every extra try waits a cooldown and repeats the whole run.
const maxRetries = 3

// dispatchRetries is a single dispatch's extra tries: the --retries value within 0..maxRetries, and none when the
// caller passed --fallback none.
func dispatchRetries(n int, fallback route.FallbackMode) int {
	if fallback == route.FallbackNone {
		return 0
	}
	return min(max(n, 0), maxRetries)
}

// leafRetries keeps a fan-out leaf's extra try even under --fallback none, as before; others follow dispatchRetries.
func leafRetries(leaf bool, n int, fallback route.FallbackMode) int {
	if leaf {
		return min(max(n, 0), maxRetries)
	}
	return dispatchRetries(n, fallback)
}
