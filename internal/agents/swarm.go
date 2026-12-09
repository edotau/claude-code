package agents

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
)

// SwarmTask is one leaf task in a batch Pi swarm request.
type SwarmTask struct {
	Key     string          `json:"key,omitempty"`
	Brief   string          `json:"brief"`
	Workdir string          `json:"workdir,omitempty"`
	Schema  json.RawMessage `json:"schema,omitempty"`
	Model   string          `json:"model,omitempty"`
	Runner  string          `json:"runner,omitempty"`
	Tools   *bool           `json:"tools,omitempty"`
}

// SwarmRequest runs a batch of leaf tasks under an optional parent dispatch with state/dispatch recovery.
type SwarmRequest struct {
	Parent  string          `json:"parent,omitempty"`
	Workdir string          `json:"workdir,omitempty"`
	Schema  json.RawMessage `json:"schema,omitempty"`
	Resume  *bool           `json:"resume,omitempty"`
	Tasks   []SwarmTask     `json:"tasks"`
}

// SwarmLeaf is one leaf result returned by RunSwarm or ListSwarmChildren.
type SwarmLeaf struct {
	Index    int                   `json:"index"`
	Key      string                `json:"key"`
	ID       ids.DispatchID        `json:"id,omitempty"`
	Reused   bool                  `json:"reused,omitempty"`
	Status   status.DispatchStatus `json:"status"`
	Route    route.Resolved        `json:"route,omitzero"`
	Usage    meter.Usage           `json:"usage,omitzero"`
	Answer   string                `json:"answer,omitempty"`
	Handback json.RawMessage       `json:"handback,omitempty"`
	Error    string                `json:"error,omitempty"`
}

// SwarmReport summarizes a batch Pi swarm execution or parent-keyed recovery query.
type SwarmReport struct {
	Parent ids.DispatchID `json:"parent,omitempty"`
	Total  int            `json:"total"`
	OK     int            `json:"ok"`
	Reused int            `json:"reused"`
	Failed int            `json:"failed"`
	Leaves []SwarmLeaf    `json:"leaves"`
}

type swarmPlanTask struct {
	index   int
	key     string
	taskKey string
	task    SwarmTask
	workdir string
	schema  json.RawMessage
	tools   bool
}

type swarmRunner struct {
	reg        *drivers.Registry
	leaf       route.TierPoolSpec
	parent     ids.DispatchID
	planLock   sync.Mutex
	spread     bool
	dispatches string
}

// RunSwarm runs req.Tasks on the Pi leaf tier (reusing completed parent-keyed leaves when Resume is enabled).
func RunSwarm(ctx context.Context, req SwarmRequest) (SwarmReport, error) {
	if len(req.Tasks) == 0 {
		return SwarmReport{}, errors.New("swarm: at least one task is required")
	}
	baseDir, err := resolveDispatchWorkdir(req.Workdir)
	if err != nil {
		return SwarmReport{}, err
	}
	if eval, err := filepath.EvalSymlinks(baseDir); err == nil {
		baseDir = eval
	}
	parent := idsOrEnv(req.Parent)
	resume := req.Resume == nil || *req.Resume
	cached := loadCompletedSwarmLeaves(parent, resume)
	leaves := make([]SwarmLeaf, len(req.Tasks))
	var pending []swarmPlanTask
	for i, t := range req.Tasks {
		if strings.TrimSpace(t.Brief) == "" {
			return SwarmReport{}, fmt.Errorf("swarm: task %d has empty brief", i)
		}
		key := cmp.Or(strings.TrimSpace(t.Key), fmt.Sprintf("leaf-%d", i))
		taskDir, err := resolveSwarmTaskDir(baseDir, t.Workdir)
		if err != nil {
			return SwarmReport{}, fmt.Errorf("swarm: task %d workdir: %w", i, err)
		}
		tKey := swarmTaskKey(key, t.Brief, taskDir)
		if d, ok := cached[tKey]; ok {
			leaves[i] = leafFromDispatch(i, key, d, true)
			continue
		}
		tools := true
		if t.Tools != nil {
			tools = *t.Tools
		}
		schema := bytesTrim(t.Schema)
		if len(schema) == 0 {
			schema = bytesTrim(req.Schema)
		}
		pending = append(pending, swarmPlanTask{
			index: i, key: key, taskKey: tKey, task: t, workdir: taskDir, schema: schema, tools: tools,
		})
	}
	if len(pending) > 0 {
		if err := runPendingSwarm(ctx, parent, pending, leaves); err != nil {
			return SwarmReport{}, err
		}
	}
	return buildSwarmReport(parent, leaves), nil
}

// ListSwarmChildren reads all persisted dispatch records in DispatchDir whose Trace.Parent equals parent.
func ListSwarmChildren(parent ids.DispatchID) SwarmReport {
	if parent == "" {
		return SwarmReport{}
	}
	read := tree.NewReader(DispatchDir()).Read()
	var leaves []SwarmLeaf
	for _, rec := range read.Records {
		d := rec.Dispatch
		if d == nil || d.Trace.Parent != parent {
			continue
		}
		key := cmp.Or(d.Trace.TaskKey, string(d.ID))
		leaves = append(leaves, leafFromDispatch(len(leaves), key, d, false))
	}
	return buildSwarmReport(parent, leaves)
}

func runPendingSwarm(ctx context.Context, parent ids.DispatchID, pending []swarmPlanTask, out []SwarmLeaf) error {
	reg, closeReg, err := NewDriverRegistry()
	if err != nil {
		return err
	}
	defer closeReg()
	leaf := defaultSwarmLeafTier(ctx)
	sr := &swarmRunner{
		reg: reg, leaf: leaf, parent: parent, spread: leaf.SpreadProfiles, dispatches: DispatchDir(),
	}
	limit := min(len(pending), leaf.EffectiveMaxWorkers(12))
	results, _ := parallel.Map(ctx, limit, pending, func(cctx context.Context, item swarmPlanTask) (SwarmLeaf, error) {
		return sr.runOne(cctx, item), nil
	})
	for i, item := range pending {
		out[item.index] = results[i]
	}
	return nil
}

func (r *swarmRunner) runOne(ctx context.Context, item swarmPlanTask) SwarmLeaf {
	plan, release, err := r.planLeaf(ctx, item)
	defer release()
	if err != nil || len(plan.Hops) == 0 {
		return SwarmLeaf{
			Index: item.index, Key: item.key, Status: status.DispatchFailed,
			Error: fmt.Sprintf("no route: %s", cmp.Or(plan.Reason, errString(err))),
		}
	}
	id := NewDispatchID("leaf", time.Now())
	res, runErr := RunDispatch(ctx, r.reg, DispatchRun{
		Plan: plan, Workdir: item.workdir, Prompt: item.task.Brief,
		agentType: cmp.Or(r.leaf.AgentType, string(route.AgentClaude)),
		parent:    r.parent, dispatchID: id, taskKey: item.taskKey,
		tools: item.tools, OutputSchema: item.schema, retry: true,
	})
	leaf := leafFromCompletion(item.index, item.key, id, res.Completion, runErr)
	if leaf.Route.Agent == "" && len(plan.Hops) > 0 {
		leaf.Route = plan.Hops[0].Route
	}
	return leaf
}

func (r *swarmRunner) planLeaf(ctx context.Context, item swarmPlanTask) (route.RoutePlan, func(), error) {
	if r.spread {
		r.planLock.Lock()
	}
	rf := swarmResolveFlags(r.leaf, item.task)
	agent := cmp.Or(string(r.leaf.Route.Agent), r.leaf.AgentType, string(route.AgentClaude))
	in, err := gateway.LoadPickInput(ctx, agent, gateway.WithProfileProvider(ctx, rf))
	if err != nil {
		if r.spread {
			r.planLock.Unlock()
		}
		return route.RoutePlan{Reason: err.Error()}, func() {}, err
	}
	plan, err := pick.Plan(in)
	release := func() {}
	if r.spread {
		if hop, ok := plan.Primary(); ok {
			release = gateway.HoldLoginSlot(hop.Route.Provider.Login(hop.Route.Profile))
		}
		r.planLock.Unlock()
	}
	return plan, release, err
}

func defaultSwarmLeafTier(ctx context.Context) route.TierPoolSpec {
	if topo, err := gateway.PoolTopologyFor(ctx, "", ""); err == nil && topo != nil {
		if topo.Leaf.Route.Runner != "" || topo.Leaf.AgentType != "" || topo.Leaf.MaxWorkers > 0 {
			return topo.Leaf
		}
	}
	return route.TierPoolSpec{
		AgentType:      string(route.AgentClaude),
		Route:          route.Overlay{Runner: route.RunnerPi, Pool: route.PoolDatabricks, Tier: route.TierFast},
		WarmWorkers:    2,
		MaxWorkers:     12,
		IdleTTLSeconds: 600,
		SpreadProfiles: true,
	}
}

func swarmResolveFlags(leaf route.TierPoolSpec, t SwarmTask) gateway.ResolveFlags {
	ov := leaf.EffectiveOverlay(route.Overlay{
		Model:  route.ModelID(strings.TrimSpace(t.Model)),
		Runner: route.Runner(cmp.Or(strings.TrimSpace(t.Runner), string(route.RunnerPi))),
	})
	return gateway.ResolveFlags{
		Provider: string(ov.Provider),
		Profile:  string(ov.Profile),
		Model:    string(ov.Model),
		Runner:   string(ov.Runner),
		Tier:     string(ov.Tier),
		Effort:   string(ov.Effort),
		Pool:     string(ov.Pool),
		Fallback: string(ov.Fallback),
		Task:     t.Brief,
	}
}

func loadCompletedSwarmLeaves(parent ids.DispatchID, resume bool) map[string]*subagents.Dispatch {
	out := map[string]*subagents.Dispatch{}
	if !resume || parent == "" {
		return out
	}
	read := tree.NewReader(DispatchDir()).Read()
	for _, rec := range read.Records {
		d := rec.Dispatch
		if d == nil || d.Trace.Parent != parent || d.Trace.TaskKey == "" || d.Status != status.DispatchOK {
			continue
		}
		if prev, ok := out[d.Trace.TaskKey]; !ok || d.Time.After(prev.Time) {
			out[d.Trace.TaskKey] = d
		}
	}
	return out
}

func leafFromDispatch(idx int, key string, d *subagents.Dispatch, reused bool) SwarmLeaf {
	leaf := SwarmLeaf{
		Index: idx, Key: key, ID: d.ID, Reused: reused, Status: d.Status,
		Route: d.Route, Usage: d.Usage, Answer: d.Answer, Error: d.Error,
	}
	if raw := strings.TrimSpace(d.Answer); raw != "" && json.Valid([]byte(raw)) {
		leaf.Handback = json.RawMessage(raw)
	}
	return leaf
}

func leafFromCompletion(idx int, key string, id ids.DispatchID, c subagents.Completion, err error) SwarmLeaf {
	st := c.Status
	if st == "" {
		st = status.DispatchFailed
	}
	msg := c.Error
	if msg == "" && err != nil {
		msg = err.Error()
	}
	ans := cmp.Or(c.Answer, c.PartialOutput)
	var hb json.RawMessage
	if len(c.Structured) > 0 && json.Valid(c.Structured) {
		hb = slices.Clone(c.Structured)
	} else if raw := strings.TrimSpace(c.Answer); raw != "" && json.Valid([]byte(raw)) {
		hb = json.RawMessage(raw)
	}
	return SwarmLeaf{
		Index: idx, Key: key, ID: cmp.Or(c.Trace.Dispatch, id),
		Status: st, Route: c.Route, Usage: c.Usage, Answer: ans, Handback: hb, Error: msg,
	}
}

func buildSwarmReport(parent ids.DispatchID, leaves []SwarmLeaf) SwarmReport {
	rep := SwarmReport{Parent: parent, Total: len(leaves), Leaves: leaves}
	for _, l := range leaves {
		if l.Reused {
			rep.Reused++
		}
		if l.Status == status.DispatchOK {
			rep.OK++
		} else {
			rep.Failed++
		}
	}
	return rep
}

func swarmTaskKey(key, brief, workdir string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(brief) + "\x00" + filepath.Clean(workdir)))
	return key + ":" + hex.EncodeToString(sum[:4])
}

func resolveSwarmTaskDir(baseDir, taskDir string) (string, error) {
	if strings.TrimSpace(taskDir) == "" {
		return baseDir, nil
	}
	if !filepath.IsAbs(taskDir) {
		taskDir = filepath.Join(baseDir, taskDir)
	}
	dir, err := resolveDispatchWorkdir(taskDir)
	if err != nil {
		return "", err
	}
	if eval, err := filepath.EvalSymlinks(dir); err == nil {
		dir = eval
	}
	return dir, nil
}

func bytesTrim(raw json.RawMessage) json.RawMessage {
	if trimmed := strings.TrimSpace(string(raw)); trimmed != "" && trimmed != "null" {
		return json.RawMessage(trimmed)
	}
	return nil
}
