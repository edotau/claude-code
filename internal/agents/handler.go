package agents

import (
	"cmp"
	"context"
	"fmt"
	"os"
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
	poolRole     route.PoolRole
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
	trace := Nest(subagents.Trace{Dispatch: id, Parent: run.parent, TaskKey: run.taskKey})
	if run.poolRole == route.PoolRoleMiddle {
		trace.Level = max(trace.Level, 1)
	}
	trace.Worker = run.poolRole == route.PoolRoleLeaf || hops[0].Runner == route.RunnerPi
	env := withScanGateEnv(ChildEnv(id), run.scanGate)
	spec := subagents.LaunchSpec{
		Trace: trace, Route: hops[0],
		Prompt: run.Prompt, Workdir: run.Workdir, Env: env, Tools: run.Tools,
		Abilities: CapDepth(ctx, run.abilities, trace, os.Stderr), AgentType: cmp.Or(run.AgentType, string(hops[0].Agent)),
		Role: run.Role, ReadOnly: run.ReadOnly || run.Role == subagents.RoleReviewer, SessionID: run.sessionID,
		Owner:        HostSession(),
		OutputSchema: run.OutputSchema,
		MaxTurns:     max(0, run.maxTurns),
		Budget:       meter.BudgetSpec{Deadline: run.timeout, MaxTurns: max(0, run.maxTurns)},
	}
	if run.poolRole == route.PoolRoleMiddle {
		for _, ability := range spec.Abilities {
			if ability.Ability == subagents.AbilityFanOut && ability.Applied {
				spec.SystemPrompt = fmt.Sprintf(poolCoordinatorPrompt, id)
			}
		}
	}
	return runConfiguredDispatch(ctx, reg, run, hops, spec)
}

const poolCoordinatorPrompt = `You are the middle coordinator of a two-level dispatch subtree.
Split the task into bounded worker briefs with disjoint ownership and the caller's done check.
Run workers with claude-code agents dispatch --pool-role leaf --runner pi --parent %[1]s.
For agents codemode --swarm, set the request's parent field to %[1]s.
Workers are terminal: do not ask them to start another coordinator or workflow.
Collect their handbacks, verify the combined result, and return the caller's requested output contract.`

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
		_ = settleDispatchContract(cStore, cid, dispatchexec.Result{}, err)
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
	_ = settleDispatchContract(cStore, cid, res, runErr)
	if hold != nil {
		if runErr != nil || res.Completion.Status != status.DispatchOK {
			_ = hold.close()
		} else if run.HoldWait {
			hold.wait(ctx)
		}
	}
	return res, runErr
}

// dispatchIssued holds every id this process has given out, so a burst of dispatches cannot share one.
var dispatchIssued = struct {
	sync.Mutex
	ids map[ids.DispatchID]struct{}
}{ids: map[ids.DispatchID]struct{}{}}

// NewDispatchID stamps now to the millisecond; an id this process already gave out moves to the next free stamp.
func NewDispatchID(agent route.AgentID, now time.Time) ids.DispatchID {
	dispatchIssued.Lock()
	defer dispatchIssued.Unlock()
	for ms := now.UnixMilli(); ; ms++ {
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
