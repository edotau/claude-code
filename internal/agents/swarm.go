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
	"sync/atomic"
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
	Key       string          `json:"key,omitempty"`
	Brief     string          `json:"brief"`
	Workdir   string          `json:"workdir,omitempty"`
	Schema    json.RawMessage `json:"schema,omitempty"`
	Model     string          `json:"model,omitempty"`
	Runner    string          `json:"runner,omitempty"`
	Role      string          `json:"role,omitempty"`
	Lens      string          `json:"lens,omitempty"`
	Tools     *bool           `json:"tools,omitempty"`
	ReadOnly  *bool           `json:"read_only,omitempty"`
	MaxTurns  int             `json:"max_turns,omitempty"`
	TimeoutMS int             `json:"timeout_ms,omitempty"`
}

// SwarmRequest runs a batch of leaf tasks under an optional parent dispatch with state/dispatch recovery.
type SwarmRequest struct {
	Parent         string          `json:"parent,omitempty"`
	Workdir        string          `json:"workdir,omitempty"`
	Preset         string          `json:"preset,omitempty"`
	Intent         string          `json:"intent,omitempty"`
	Context        string          `json:"context,omitempty"`
	Schema         json.RawMessage `json:"schema,omitempty"`
	ReadOnly       *bool           `json:"read_only,omitempty"`
	Resume         *bool           `json:"resume,omitempty"`
	Concurrency    int             `json:"concurrency,omitempty"`
	MaxConcurrency int             `json:"max_concurrency,omitempty"`
	TimeoutMS      int             `json:"timeout_ms,omitempty"`
	Tasks          []SwarmTask     `json:"tasks"`
}

// SwarmScaling reports adaptive concurrency bounds and throttling telemetry for a batch swarm run.
type SwarmScaling struct {
	Initial   int   `json:"initial"`
	Final     int   `json:"final"`
	Peak      int   `json:"peak"`
	Max       int   `json:"max"`
	Throttled int64 `json:"throttled,omitempty"`
	Scaled    int64 `json:"scaled,omitempty"`
}

// SwarmLeaf is one leaf result returned by RunSwarm or ListSwarmChildren.
type SwarmLeaf struct {
	Index     int                   `json:"index"`
	Key       string                `json:"key"`
	Lens      string                `json:"lens,omitempty"`
	ID        ids.DispatchID        `json:"id,omitempty"`
	Reused    bool                  `json:"reused,omitempty"`
	Status    status.DispatchStatus `json:"status"`
	ErrorKind status.ErrorKind      `json:"error_kind,omitempty"`
	Route     route.Resolved        `json:"route,omitzero"`
	Usage     meter.Usage           `json:"usage,omitzero"`
	Answer    string                `json:"answer,omitempty"`
	Handback  json.RawMessage       `json:"handback,omitempty"`
	Error     string                `json:"error,omitempty"`
}

// SwarmReport summarizes a batch Pi swarm execution or parent-keyed recovery query.
type SwarmReport struct {
	Parent        ids.DispatchID `json:"parent,omitempty"`
	Preset        string         `json:"preset,omitempty"`
	Total         int            `json:"total"`
	OK            int            `json:"ok"`
	Reused        int            `json:"reused"`
	Failed        int            `json:"failed"`
	Scaling       *SwarmScaling  `json:"scaling,omitempty"`
	Findings      []SwarmFinding `json:"findings,omitempty"`
	OpenQuestions []string       `json:"open_questions,omitempty"`
	Leaves        []SwarmLeaf    `json:"leaves"`
}

type swarmPlanTask struct {
	index    int
	key      string
	lens     string
	role     subagents.BriefRole
	taskKey  string
	prompt   string
	task     SwarmTask
	workdir  string
	schema   json.RawMessage
	tools    bool
	readOnly bool
	maxTurns int
	timeout  time.Duration
}

// RunSwarm runs req.Tasks over the shared opencode-pi leaf tier using parent-keyed recovery and adaptive concurrency.
func RunSwarm(ctx context.Context, req SwarmRequest) (SwarmReport, error) {
	req, err := expandSwarmPreset(req)
	if err != nil {
		return SwarmReport{}, err
	}
	if len(req.Tasks) == 0 {
		return SwarmReport{}, errors.New("swarm: at least one task is required")
	}
	if req.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutMS)*time.Millisecond)
		defer cancel()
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
	var scaling *SwarmScaling
	if len(pending) > 0 {
		if scaling, err = executeSwarmLeaves(ctx, parent, req, pending, leaves); err != nil {
			return SwarmReport{}, err
		}
	}
	return buildSwarmReport(parent, req.Preset, leaves, scaling), nil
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
		leaves = append(leaves, leafFromDispatch(len(leaves), cmp.Or(d.Trace.TaskKey, string(d.ID)), "", d, false))
	}
	return buildSwarmReport(parent, "", leaves, nil)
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
		plan, err := buildSwarmPlanTask(i, key, taskDir, req, t)
		if err != nil {
			return nil, nil, err
		}
		if d, ok := cached[plan.taskKey]; ok {
			leaves[i] = leafFromDispatch(i, key, plan.lens, d, true)
			continue
		}
		pending = append(pending, plan)
	}
	return leaves, pending, nil
}

func buildSwarmPlanTask(i int, key, taskDir string, req SwarmRequest, t SwarmTask) (swarmPlanTask, error) {
	role := subagents.BriefRole(strings.TrimSpace(t.Role))
	readOnly := (req.ReadOnly != nil && *req.ReadOnly) || (t.ReadOnly != nil && *t.ReadOnly) ||
		role == subagents.RoleReviewer
	tools := t.Tools == nil || *t.Tools
	if role == subagents.RoleReviewer {
		tools = false
	}
	prompt := composeSwarmBrief(req, t)
	schema := cmp.Or(string(bytesTrim(t.Schema)), string(bytesTrim(req.Schema)))
	lens := strings.TrimSpace(t.Lens)
	var timeout time.Duration
	if t.TimeoutMS > 0 {
		timeout = time.Duration(t.TimeoutMS) * time.Millisecond
	}
	return swarmPlanTask{
		index: i, key: key, lens: lens, role: role,
		taskKey:  swarmTaskKey(key, prompt, taskDir, req.Preset, readOnly),
		prompt:   prompt,
		task:     t,
		workdir:  taskDir,
		schema:   json.RawMessage(schema),
		tools:    tools,
		readOnly: readOnly,
		maxTurns: max(0, t.MaxTurns),
		timeout:  timeout,
	}, nil
}

func executeSwarmLeaves(
	ctx context.Context, parent ids.DispatchID, req SwarmRequest, pending []swarmPlanTask, out []SwarmLeaf,
) (*SwarmScaling, error) {
	reg, closeReg, err := NewDriverRegistry()
	if err != nil {
		return nil, err
	}
	defer closeReg()
	leaf := defaultSwarmLeafTier(ctx)
	spreader := newLeafSpreader(leaf.SpreadProfiles)
	lim := newSwarmLimiter(req, leaf, len(pending))
	scaling := executeSwarmWith(ctx, lim, pending, out, func(cctx context.Context, item swarmPlanTask) SwarmLeaf {
		return runSwarmLeaf(cctx, reg, leaf, parent, spreader, item)
	})
	return scaling, nil
}

func newSwarmLimiter(req SwarmRequest, leaf route.TierPoolSpec, count int) *parallel.AdaptiveLimiter {
	tierMax := leaf.EffectiveMaxWorkers(12)
	maxW := min(count, tierMax)
	if req.MaxConcurrency > 0 {
		maxW = min(maxW, req.MaxConcurrency)
	}
	if req.Concurrency > 0 && req.MaxConcurrency <= 0 {
		maxW = min(maxW, req.Concurrency)
	}
	maxW = max(1, maxW)
	initW := req.Concurrency
	if initW <= 0 {
		initW = min(6, maxW)
	}
	initW = min(maxW, max(1, initW))
	minW := min(initW, max(1, leaf.WarmWorkers))
	if req.Concurrency > 0 && req.MaxConcurrency <= 0 {
		minW = initW
	}
	return parallel.NewAdaptiveLimiter(parallel.AdaptiveConfig{
		Min: minW, Initial: initW, Max: maxW, Cooldown: time.Second,
	})
}

// executeSwarmWith bounds pending tasks by lim and always populates every out[item.index] safely on cancellation.
func executeSwarmWith(
	ctx context.Context, lim *parallel.AdaptiveLimiter, pending []swarmPlanTask,
	out []SwarmLeaf, runFn func(context.Context, swarmPlanTask) SwarmLeaf,
) *SwarmScaling {
	initLimit := lim.Limit()
	workers := min(max(1, lim.Max()), len(pending))
	var cursor atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for {
				idx := int(cursor.Add(1) - 1)
				if idx >= len(pending) {
					return
				}
				item := pending[idx]
				if err := ctx.Err(); err != nil {
					out[item.index] = canceledSwarmLeaf(item, err)
					continue
				}
				lease, err := lim.Acquire(ctx)
				if err != nil {
					out[item.index] = canceledSwarmLeaf(item, err)
					continue
				}
				res := runFn(ctx, item)
				lease.Release(classifySwarmLeaf(res))
				out[item.index] = res
			}
		})
	}
	wg.Wait()
	st := lim.Stats()
	return &SwarmScaling{
		Initial: initLimit, Final: st.Limit, Peak: st.PeakLimit,
		Max: st.Max, Throttled: st.Throttled, Scaled: st.Scaled,
	}
}

func canceledSwarmLeaf(item swarmPlanTask, err error) SwarmLeaf {
	kind := status.ErrCanceled
	if errors.Is(err, context.DeadlineExceeded) {
		kind = status.ErrTimeout
	}
	return SwarmLeaf{
		Index: item.index, Key: item.key, Lens: item.lens,
		Status: status.DispatchCanceled, ErrorKind: kind, Error: errString(err),
	}
}

func classifySwarmLeaf(leaf SwarmLeaf) parallel.Outcome {
	if leaf.Status == status.DispatchCanceled {
		return parallel.OutcomeIgnore
	}
	switch leaf.ErrorKind {
	case status.ErrRateLimit, status.ErrQuota, status.ErrTimeout, status.ErrTransient:
		return parallel.OutcomeThrottle
	}
	if leaf.Status == status.DispatchOK {
		return parallel.OutcomeOK
	}
	lower := strings.ToLower(leaf.Error)
	if strings.Contains(lower, "429") || strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests") || strings.Contains(lower, "quota") {
		return parallel.OutcomeThrottle
	}
	return parallel.OutcomeError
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
		Pool: string(ov.Pool), Fallback: string(ov.Fallback), Task: item.prompt,
		Batch: true, // a dispatch never widens onto a subscription-billed profile
	}
	plan, release, err := spreader.plan(func() (route.RoutePlan, error) {
		return gateway.PlanOrWiden(ctx, route.AgentID(agent), gateway.WithProfileProvider(ctx, rf))
	})
	defer release()
	if err != nil || len(plan.Hops) == 0 {
		return SwarmLeaf{
			Index: item.index, Key: item.key, Lens: item.lens, Status: status.DispatchFailed,
			Error: fmt.Sprintf("no route: %s", cmp.Or(plan.Reason, errString(err))),
		}
	}
	id := NewDispatchID(plan.Hops[0].Route.Agent, time.Now())
	res, runErr := RunDispatch(ctx, reg, DispatchRun{
		Plan: plan, Workdir: item.workdir, Prompt: item.prompt,
		AgentType: cmp.Or(leaf.AgentType, string(route.AgentClaude)),
		Role:      item.role, ReadOnly: item.readOnly,
		parent: parent, dispatchID: id, taskKey: item.taskKey, subtree: Subtree{Role: route.PoolRoleLeaf},
		Tools: item.tools, OutputSchema: item.schema,
		maxTurns: item.maxTurns, timeout: item.timeout,
		retries: 1, slotHeld: spreader.spread,
	})
	out := leafFromCompletion(item.index, item.key, item.lens, id, res.Completion, runErr)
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

func leafFromDispatch(idx int, key, lens string, d *subagents.Dispatch, reused bool) SwarmLeaf {
	leaf := SwarmLeaf{
		Index: idx, Key: key, Lens: lens, ID: d.ID, Reused: reused, Status: d.Status,
		ErrorKind: d.ErrorKind, Route: d.Route, Usage: d.Usage, Answer: d.Answer, Error: d.Error,
	}
	if raw := strings.TrimSpace(d.Answer); raw != "" && json.Valid([]byte(raw)) {
		leaf.Handback = json.RawMessage(raw)
	}
	return leaf
}

func leafFromCompletion(idx int, key, lens string, id ids.DispatchID, c subagents.Completion, err error) SwarmLeaf {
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
		Index: idx, Key: key, Lens: lens, ID: cmp.Or(c.Trace.Dispatch, id), Status: st,
		ErrorKind: c.ErrorKind, Route: c.Route, Usage: c.Usage,
		Answer: cmp.Or(c.Answer, c.PartialOutput), Handback: hb, Error: msg,
	}
}

func buildSwarmReport(parent ids.DispatchID, preset string, leaves []SwarmLeaf, scaling *SwarmScaling) SwarmReport {
	rep := SwarmReport{Parent: parent, Preset: preset, Total: len(leaves), Scaling: scaling, Leaves: leaves}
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
	rep.Findings, rep.OpenQuestions = collectSwarmFindings(leaves)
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

func swarmTaskKey(key, prompt, workdir, preset string, readOnly bool) string {
	if preset == "" && !readOnly {
		return leafTaskKey(key, prompt, workdir)
	}
	ro := "rw"
	if readOnly {
		ro = "ro"
	}
	raw := strings.TrimSpace(prompt) + "\x00" + filepath.Clean(workdir) + "\x00" + preset + "\x00" + ro
	sum := sha256.Sum256([]byte(raw))
	return key + ":" + hex.EncodeToString(sum[:4])
}

func completionFromDispatch(d *subagents.Dispatch) subagents.Completion {
	c := subagents.Completion{
		Trace: d.Trace, Status: d.Status, ErrorKind: d.ErrorKind, Route: d.Route, Usage: d.Usage,
		Answer: d.Answer, Error: d.Error, At: d.Time,
	}
	if raw := strings.TrimSpace(d.Answer); raw != "" && json.Valid([]byte(raw)) {
		c.Structured = json.RawMessage(raw)
	}
	return c
}
