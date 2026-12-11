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

// RunSwarm runs req.Tasks over the shared opencode-pi leaf tier using fanout.go's parent-keyed recovery.
func RunSwarm(ctx context.Context, req SwarmRequest) (SwarmReport, error) {
	if len(req.Tasks) == 0 {
		return SwarmReport{}, errors.New("swarm: at least one task is required")
	}
	baseDir, err := resolveCanonicalDir(req.Workdir)
	if err != nil {
		return SwarmReport{}, err
	}
	parent := idsOrEnv(req.Parent)
	resume := req.Resume == nil || *req.Resume
	cached := completedParentLeaves(parent, resume)
	leaves, pending, err := planSwarmTasks(baseDir, req, cached)
	if err != nil {
		return SwarmReport{}, err
	}
	if len(pending) > 0 {
		if err := executeSwarmLeaves(ctx, parent, pending, leaves); err != nil {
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
		leaves = append(leaves, leafFromDispatch(len(leaves), cmp.Or(d.Trace.TaskKey, string(d.ID)), d, false))
	}
	return buildSwarmReport(parent, leaves)
}

func planSwarmTasks(
	baseDir string, req SwarmRequest, cached map[string]*subagents.Dispatch,
) ([]SwarmLeaf, []swarmPlanTask, error) {
	leaves := make([]SwarmLeaf, len(req.Tasks))
	var pending []swarmPlanTask
	for i, t := range req.Tasks {
		if strings.TrimSpace(t.Brief) == "" {
			return nil, nil, fmt.Errorf("swarm: task %d has empty brief", i)
		}
		key := cmp.Or(strings.TrimSpace(t.Key), fmt.Sprintf("leaf-%d", i))
		taskDir, err := resolveSwarmTaskDir(baseDir, t.Workdir)
		if err != nil {
			return nil, nil, fmt.Errorf("swarm: task %d workdir: %w", i, err)
		}
		tKey := leafTaskKey(key, t.Brief, taskDir)
		if d, ok := cached[tKey]; ok {
			leaves[i] = leafFromDispatch(i, key, d, true)
			continue
		}
		tools := t.Tools == nil || *t.Tools
		schema := cmp.Or(string(bytesTrim(t.Schema)), string(bytesTrim(req.Schema)))
		pending = append(pending, swarmPlanTask{
			index: i, key: key, taskKey: tKey, task: t, workdir: taskDir, schema: json.RawMessage(schema), tools: tools,
		})
	}
	return leaves, pending, nil
}

func executeSwarmLeaves(ctx context.Context, parent ids.DispatchID, pending []swarmPlanTask, out []SwarmLeaf) error {
	reg, closeReg, err := NewDriverRegistry()
	if err != nil {
		return err
	}
	defer closeReg()
	leaf := defaultSwarmLeafTier(ctx)
	spreader := newLeafSpreader(leaf.SpreadProfiles)
	limit := min(len(pending), leaf.EffectiveMaxWorkers(12))
	results, _ := parallel.Map(ctx, limit, pending, func(cctx context.Context, item swarmPlanTask) (SwarmLeaf, error) {
		return runSwarmLeaf(cctx, reg, leaf, parent, spreader, item), nil
	})
	for i, item := range pending {
		out[item.index] = results[i]
	}
	return nil
}

func runSwarmLeaf(
	ctx context.Context, reg *drivers.Registry, leaf route.TierPoolSpec, parent ids.DispatchID,
	spreader *leafSpreader, item swarmPlanTask,
) SwarmLeaf {
	ov := leaf.EffectiveOverlay(route.Overlay{
		Model:  route.ModelID(strings.TrimSpace(item.task.Model)),
		Runner: route.Runner(cmp.Or(strings.TrimSpace(item.task.Runner), string(route.RunnerPi))),
	})
	agent := cmp.Or(string(ov.Agent), leaf.AgentType, string(route.AgentClaude))
	rf := gateway.ResolveFlags{
		Provider: string(ov.Provider), Profile: string(ov.Profile), Model: string(ov.Model),
		Runner: string(ov.Runner), Tier: string(ov.Tier), Effort: string(ov.Effort),
		Pool: string(ov.Pool), Fallback: string(ov.Fallback), Task: item.task.Brief,
		Batch: true, // a dispatch never widens onto a subscription-billed profile
	}
	plan, release, err := spreader.plan(func() (route.RoutePlan, error) {
		return gateway.PlanOrWiden(ctx, route.AgentID(agent), gateway.WithProfileProvider(ctx, rf))
	})
	defer release()
	if err != nil || len(plan.Hops) == 0 {
		return SwarmLeaf{
			Index: item.index, Key: item.key, Status: status.DispatchFailed,
			Error: fmt.Sprintf("no route: %s", cmp.Or(plan.Reason, errString(err))),
		}
	}
	id := NewDispatchID(plan.Hops[0].Route.Agent, time.Now())
	res, runErr := RunDispatch(ctx, reg, DispatchRun{
		Plan: plan, Workdir: item.workdir, Prompt: item.task.Brief,
		AgentType: cmp.Or(leaf.AgentType, string(route.AgentClaude)),
		parent:    parent, dispatchID: id, taskKey: item.taskKey,
		tools: item.tools, OutputSchema: item.schema, retry: true, slotHeld: spreader.spread,
	})
	out := leafFromCompletion(item.index, item.key, id, res.Completion, runErr)
	if out.Route.Agent == "" && len(plan.Hops) > 0 {
		out.Route = plan.Hops[0].Route
	}
	return out
}

func defaultSwarmLeafTier(ctx context.Context) route.TierPoolSpec {
	if topo, err := gateway.PoolTopologyFor(ctx, "", ""); err == nil && topo != nil {
		if topo.Leaf.Route.Runner != "" || topo.Leaf.AgentType != "" || topo.Leaf.MaxWorkers > 0 {
			return topo.Leaf
		}
	}
	return route.TierPoolSpec{
		AgentType: string(route.AgentClaude), WarmWorkers: 2, MaxWorkers: 12, IdleTTLSeconds: 600, SpreadProfiles: true,
		Route: route.Overlay{Runner: route.RunnerPi, Pool: route.PoolDatabricks, Tier: route.TierFast},
	}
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
	st := cmp.Or(c.Status, status.DispatchFailed)
	msg := c.Error
	if msg == "" && err != nil {
		msg = err.Error()
	}
	var hb json.RawMessage
	if len(c.Structured) > 0 && json.Valid(c.Structured) {
		hb = slices.Clone(c.Structured)
	} else if raw := strings.TrimSpace(c.Answer); raw != "" && json.Valid([]byte(raw)) {
		hb = json.RawMessage(raw)
	}
	return SwarmLeaf{
		Index: idx, Key: key, ID: cmp.Or(c.Trace.Dispatch, id), Status: st,
		Route: c.Route, Usage: c.Usage, Answer: cmp.Or(c.Answer, c.PartialOutput), Handback: hb, Error: msg,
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

func resolveCanonicalDir(dir string) (string, error) {
	resolved, err := resolveDispatchWorkdir(dir)
	if err != nil {
		return "", err
	}
	if eval, err := filepath.EvalSymlinks(resolved); err == nil {
		return eval, nil
	}
	return resolved, nil
}

func resolveSwarmTaskDir(baseDir, taskDir string) (string, error) {
	if strings.TrimSpace(taskDir) == "" {
		return baseDir, nil
	}
	if !filepath.IsAbs(taskDir) {
		taskDir = filepath.Join(baseDir, taskDir)
	}
	return resolveCanonicalDir(taskDir)
}

func bytesTrim(raw json.RawMessage) json.RawMessage {
	if trimmed := strings.TrimSpace(string(raw)); trimmed != "" && trimmed != "null" {
		return json.RawMessage(trimmed)
	}
	return nil
}

// leafSpreader serializes planning and login-slot acquisition across concurrent fan-out and swarm leaves.
type leafSpreader struct {
	mu     sync.Mutex
	spread bool
}

func newLeafSpreader(spread bool) *leafSpreader { return &leafSpreader{spread: spread} }

func (s *leafSpreader) plan(planFn func() (route.RoutePlan, error)) (route.RoutePlan, func(), error) {
	if s.spread {
		s.mu.Lock()
	}
	plan, err := planFn()
	release := func() {}
	if s.spread {
		if hop, ok := plan.Primary(); ok {
			release = gateway.HoldLoginSlot(hop.Route.Provider.Login(hop.Route.Profile))
		}
		s.mu.Unlock()
	}
	return plan, release, err
}

// completedParentLeaves indexes completed child dispatch records in state/dispatch/ by Trace.TaskKey.
func completedParentLeaves(parent ids.DispatchID, resume bool) map[string]*subagents.Dispatch {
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

func leafTaskKey(key, brief, workdir string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(brief) + "\x00" + filepath.Clean(workdir)))
	return key + ":" + hex.EncodeToString(sum[:4])
}

func completionFromDispatch(d *subagents.Dispatch) subagents.Completion {
	c := subagents.Completion{
		Trace: d.Trace, Status: d.Status, Route: d.Route, Usage: d.Usage,
		Answer: d.Answer, Error: d.Error, At: d.Time,
	}
	if raw := strings.TrimSpace(d.Answer); raw != "" && json.Valid([]byte(raw)) {
		c.Structured = json.RawMessage(raw)
	}
	return c
}
