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
	parent       ids.DispatchID
	sessionID    string
	dispatchID   ids.DispatchID
	taskKey      string
	timeout      time.Duration
	maxTurns     int
	Tools        bool // the leaf gets the agent's native tools; false runs it answer-only
	scanGate     string
	OutputSchema []byte
	Owns         []string
	ContractDir  string
	Live         bool
	LiveDir      string
	HoldWait     bool // when true, wait for a held live session to expire or cancel before returning
	retry        bool // a failed one-hop dispatch runs once more after a cooldown; callers with their own loop leave it off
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
	parent := run.parent
	if parent == "" {
		parent = ids.DispatchID(strings.TrimSpace(os.Getenv(DispatchIDEnv)))
	}
	env, depth := ChildEnv(id)
	env = withScanGateEnv(env, run.scanGate)
	spec := subagents.LaunchSpec{
		Trace: subagents.Trace{Dispatch: id, Parent: parent, Depth: depth, TaskKey: run.taskKey}, Route: hops[0],
		Prompt: run.Prompt, Workdir: run.Workdir, Env: env, Tools: run.Tools,
		Abilities: CapDepth(ctx, run.abilities, depth, os.Stderr), AgentType: cmp.Or(run.AgentType, string(hops[0].Agent)),
		Role: run.Role, ReadOnly: run.Role == subagents.RoleReviewer, SessionID: run.sessionID,
		Owner:        HostSession(),
		OutputSchema: run.OutputSchema,
		MaxTurns:     max(0, run.maxTurns),
		Budget:       meter.BudgetSpec{Deadline: run.timeout, MaxTurns: max(0, run.maxTurns)},
	}
	return runConfiguredDispatch(ctx, reg, run, hops, spec)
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
	if entry, ok := roster.Lookup(target); ok {
		wantContract := run.Role != "" || len(run.OutputSchema) > 0
		entry.ApplyToSpec(&spec, roster, wantContract)
	}
	if spec.Tools && spec.Workdir != "" && len(run.Owns) > 0 {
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
		WithPrepare(gateway.PrepareDispatchHop).WithRetry(run.retry)
	if hold != nil {
		sup = sup.WithHolder(hold.holder)
	}
	res, runErr := sup.Run(ctx, spec, hops)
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

// dispatchStamps is the last millisecond stamp issued per agent, so a burst of dispatches cannot share an id.
var dispatchStamps = struct {
	sync.Mutex
	last map[route.AgentID]int64
}{last: map[route.AgentID]int64{}}

// dispatchBurstMS bounds how far a stamp is pushed past the clock; a caller's older fixed time is left as given.
const dispatchBurstMS = 100

// NewDispatchID stamps now to the millisecond; a stamp this process already gave the agent moves to the next free one.
func NewDispatchID(agent route.AgentID, now time.Time) ids.DispatchID {
	ms := now.UnixMilli()
	dispatchStamps.Lock()
	if last := dispatchStamps.last[agent]; ms <= last && last-ms < dispatchBurstMS {
		ms = last + 1
	}
	dispatchStamps.last[agent] = max(ms, dispatchStamps.last[agent])
	dispatchStamps.Unlock()
	return ids.DispatchID(time.UnixMilli(ms).UTC().Format(dispatchStampLayout) + "-" + string(agent))
}
