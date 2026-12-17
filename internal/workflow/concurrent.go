package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

// ConcurrentState carries shared input variables, per-task outputs, metrics, and task records for a single agent.
type ConcurrentState struct {
	Vars         Vars                   `json:"vars,omitempty"`
	Outputs      map[string]any         `json:"outputs,omitempty"`
	Records      []ConcurrentTaskRecord `json:"records,omitempty"`
	Metrics      *DAGMetrics            `json:"metrics,omitempty"`
	caps         *HandlerCapabilities
	rt           *concurrentRuntime
	dedupe       *singleflight.Group
	outKey       string
	outVal       any
	hasOut       bool
	deduplicated bool
	hedged       bool
}

// ConcurrentTaskRecord captures one task's terminal status, output, duration, pattern flags, and error message.
type ConcurrentTaskRecord struct {
	Key          string            `json:"key"`
	Status       status.WorkStatus `json:"status"`
	Output       any               `json:"output,omitempty"`
	Attempts     int               `json:"attempts,omitempty"`
	DurationMS   int64             `json:"duration_ms"`
	Deduplicated bool              `json:"deduplicated,omitempty"`
	Hedged       bool              `json:"hedged,omitempty"`
	Error        string            `json:"error,omitempty"`
}

// ConcurrentTaskInput gives a task isolated snapshots of workflow vars, upstream After outputs, and shared handles.
type ConcurrentTaskInput struct {
	Key  string
	Vars Vars
	Deps map[string]any
	Caps *HandlerCapabilities
}

// ConcurrentTaskFunc executes one concurrent task inside a single ConcurrentAgent worker without subagent spawns.
type ConcurrentTaskFunc func(ctx context.Context, in ConcurrentTaskInput) (any, error)

// ConcurrentTask is one node in a ConcurrentAgent's barrier-free goroutine DAG.
type ConcurrentTask struct {
	Key        string
	After      []string
	Owns       []string
	Reads      []string
	ReadOnly   bool
	Remember   bool
	Trigger    TriggerRule
	Quorum     int
	Weight     int
	Pool       string
	RaceGroup  string
	FirstK     int
	HedgeAfter time.Duration
	HedgeRun   ConcurrentTaskFunc
	DedupeKey  string
	Retries    int
	RetryDelay time.Duration
	Timeout    time.Duration
	When       func(ConcurrentState) bool
	Run        ConcurrentTaskFunc
}

// ConcurrentFuncTask builds a ConcurrentTask from a ConcurrentTaskFunc and optional upstream After keys.
func ConcurrentFuncTask(key string, fn ConcurrentTaskFunc, after ...string) ConcurrentTask {
	return ConcurrentTask{Key: strings.TrimSpace(key), After: slices.Clone(after), Run: fn}
}

// ConcurrentToolTask builds a ConcurrentTask that invokes toolName on the single agent's shared ToolInvoker.
func ConcurrentToolTask(
	key, toolName string, buildArgs func(ConcurrentTaskInput) (map[string]any, error), after ...string,
) ConcurrentTask {
	tool := strings.TrimSpace(toolName)
	return ConcurrentTask{
		Key:   strings.TrimSpace(key),
		After: slices.Clone(after),
		Run: func(ctx context.Context, in ConcurrentTaskInput) (any, error) {
			if in.Caps == nil || in.Caps.Tools == nil {
				return nil, fmt.Errorf("concurrent agent: tool %q requested without a ToolInvoker", tool)
			}
			var args map[string]any
			if buildArgs != nil {
				var err error
				if args, err = buildArgs(in); err != nil {
					return nil, err
				}
			}
			return in.Caps.Tools.CallTool(ctx, tool, args)
		},
	}
}

// ConcurrentPromptTask builds a ConcurrentTask that calls the single agent's PromptCaller directly without subagents.
func ConcurrentPromptTask(
	key, systemPrompt string, buildPrompt func(ConcurrentTaskInput) (string, error), after ...string,
) ConcurrentTask {
	return ConcurrentTask{
		Key:      strings.TrimSpace(key),
		After:    slices.Clone(after),
		ReadOnly: true,
		Run: func(ctx context.Context, in ConcurrentTaskInput) (any, error) {
			if in.Caps == nil || in.Caps.LLM == nil {
				return nil, errors.New("concurrent agent: prompt task requested without a PromptCaller")
			}
			prompt := ""
			if buildPrompt != nil {
				var err error
				if prompt, err = buildPrompt(in); err != nil {
					return nil, err
				}
			}
			return in.Caps.LLM.Prompt(ctx, systemPrompt, prompt)
		},
	}
}

// ConcurrentAgentConfig configures a single-agent concurrent goroutine worker.
type ConcurrentAgentConfig struct {
	Policy            ParallelPolicy
	MinConcurrency    int
	Concurrency       int
	MaxConcurrency    int
	PoolLimits        map[string]int
	Cooldown          time.Duration
	Timeout           time.Duration
	UseContextLimiter bool
	AutoMemory        bool
	ClassifyErr       func(error) parallel.Outcome
	Capabilities      HandlerCapabilities
}

// ConcurrentAgent executes non-sequential tasks concurrently in Go goroutines for a single agent without subagents.
type ConcurrentAgent struct {
	name       string
	cfg        ConcurrentAgentConfig
	taskCount  int
	orch       *GoroutinesOrchestrator[ConcurrentState]
	compileErr error
	mu         sync.RWMutex
}

// NewConcurrentAgent constructs a single-agent concurrent worker implementing Workflow[ConcurrentState].
func NewConcurrentAgent(name string, cfg ConcurrentAgentConfig, tasks ...ConcurrentTask) *ConcurrentAgent {
	if cfg.Policy == "" {
		cfg.Policy = ParallelAllMustPass
	}
	n := cmp.Or(strings.TrimSpace(name), "concurrent-agent")
	orch, err := compileConcurrentOrchestrator(n, cfg, tasks)
	return &ConcurrentAgent{name: n, cfg: cfg, taskCount: len(tasks), orch: orch, compileErr: err}
}

// Name returns the concurrent agent's identifier, implementing Workflow[ConcurrentState].
func (a *ConcurrentAgent) Name() string {
	return a.name
}

// Stop clears registered tasks.
func (a *ConcurrentAgent) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.taskCount = 0
	a.orch = nil
	a.compileErr = fmt.Errorf("concurrent agent %q: no tasks defined", a.name)
}

// AdaptiveStats returns the latest adaptive limiter metrics when MaxConcurrency > Concurrency was enabled.
func (a *ConcurrentAgent) AdaptiveStats() (parallel.AdaptiveStats, bool) {
	a.mu.RLock()
	orch := a.orch
	a.mu.RUnlock()
	if orch == nil {
		return parallel.AdaptiveStats{}, false
	}
	return orch.AdaptiveStats()
}

// Execute runs all registered tasks concurrently on vars and returns the accumulated ConcurrentState.
func (a *ConcurrentAgent) Execute(ctx context.Context, vars Vars) (ConcurrentState, error) {
	return a.Dispatch(ctx, ConcurrentState{Vars: vars})
}

// Dispatch implements Workflow[ConcurrentState] by scheduling tasks through a cached GoroutinesOrchestrator.
func (a *ConcurrentAgent) Dispatch(ctx context.Context, initial ConcurrentState) (ConcurrentState, error) {
	a.mu.RLock()
	orch, taskCount, err := a.orch, a.taskCount, a.compileErr
	a.mu.RUnlock()
	if err != nil {
		return initial, err
	}
	base := initConcurrentBase(ctx, initial, taskCount, a.cfg.Capabilities)
	started := time.Now()
	out, settled, topo, raceCanceled, runErr := orch.dispatchResults(ctx, base, true)
	metrics := computeDAGMetrics(
		topo, settled, time.Since(started).Milliseconds(),
		int(base.rt.dedupeHits.Load()), raceCanceled, int(base.rt.hedgedWins.Load()),
	)
	out.Metrics = &metrics
	out.caps, out.rt, out.dedupe, out.outKey, out.outVal, out.hasOut = nil, nil, nil, "", nil, false
	out.Records = appendConcurrentRecords(initial.Records, settled)
	return out, runErr
}

func initConcurrentBase(
	ctx context.Context, initial ConcurrentState, taskCount int, caps HandlerCapabilities,
) ConcurrentState {
	outputs := make(map[string]any, len(initial.Outputs)+taskCount)
	maps.Copy(outputs, initial.Outputs)
	var vars Vars
	if len(initial.Vars) > 0 {
		vars = maps.Clone(initial.Vars)
	}
	return ConcurrentState{
		Vars:    vars,
		Outputs: outputs,
		caps:    resolveConcurrentCaps(ctx, caps),
		rt:      &concurrentRuntime{rootCtx: ctx},
		dedupe:  &singleflight.Group{},
	}
}

func appendConcurrentRecords(
	existing []ConcurrentTaskRecord, settled []GoroutineTaskResult[ConcurrentState],
) []ConcurrentTaskRecord {
	records := make([]ConcurrentTaskRecord, len(existing), len(existing)+len(settled))
	copy(records, existing)
	for _, res := range settled {
		rec := ConcurrentTaskRecord{
			Key:          res.Key,
			Status:       res.Status,
			Attempts:     res.Attempts,
			DurationMS:   res.Duration.Milliseconds(),
			Deduplicated: res.State.deduplicated,
			Hedged:       res.State.hedged,
		}
		if res.State.hasOut && res.State.outKey == res.Key {
			rec.Output = res.State.outVal
		}
		if res.Err != nil {
			rec.Error = res.Err.Error()
		}
		records = append(records, rec)
	}
	return records
}

func compileConcurrentOrchestrator(
	name string, cfg ConcurrentAgentConfig, tasks []ConcurrentTask,
) (*GoroutinesOrchestrator[ConcurrentState], error) {
	if len(tasks) == 0 {
		return nil, fmt.Errorf("concurrent agent %q: no tasks defined", name)
	}
	dagTasks := make([]GoroutineTask[ConcurrentState], len(tasks))
	for i, t := range tasks {
		if t.Run == nil {
			return nil, fmt.Errorf("concurrent agent %q: nil handler for task %q", name, t.Key)
		}
		key := cmp.Or(strings.TrimSpace(t.Key), fmt.Sprintf("task-%d", i+1))
		dagTasks[i] = adaptConcurrentTask(key, t, cfg.AutoMemory)
	}
	return NewGoroutinesOrchestrator(name, GoroutinesConfig[ConcurrentState]{
		Policy:            cfg.Policy,
		MinConcurrency:    cfg.MinConcurrency,
		Concurrency:       cfg.Concurrency,
		MaxConcurrency:    cfg.MaxConcurrency,
		PoolLimits:        cfg.PoolLimits,
		Cooldown:          cfg.Cooldown,
		Timeout:           cfg.Timeout,
		UseContextLimiter: cfg.UseContextLimiter,
		ClassifyErr:       cfg.ClassifyErr,
		Clone:             cloneConcurrentState,
		Fold: func(live ConcurrentState, done GoroutineTaskResult[ConcurrentState]) (ConcurrentState, error) {
			if done.State.hasOut {
				if live.rt != nil {
					live.rt.outMu.Lock()
					live.Outputs[done.Key] = done.State.outVal
					live.rt.outMu.Unlock()
				} else {
					live.Outputs[done.Key] = done.State.outVal
				}
			}
			return live, nil
		},
	}, dagTasks...), nil
}

func resolveConcurrentCaps(ctx context.Context, base HandlerCapabilities) *HandlerCapabilities {
	caps := base
	if caps.LLM == nil {
		caps.LLM = PromptCallerFromContext(ctx)
	}
	if caps.Tools == nil {
		caps.Tools = ToolsFromContext(ctx)
	}
	if caps.Memory == nil {
		caps.Memory = MemoryFromContext(ctx)
	}
	if strings.TrimSpace(caps.SessionID) == "" {
		caps.SessionID = cmp.Or(SessionFromContext(ctx), "concurrent")
	}
	return &caps
}

func adaptConcurrentTask(key string, t ConcurrentTask, autoMem bool) GoroutineTask[ConcurrentState] {
	var after []string
	for _, raw := range t.After {
		if k := strings.TrimSpace(raw); k != "" {
			after = append(after, k)
		}
	}
	remember := autoMem || t.Remember
	fn, hedgeFn := t.Run, t.HedgeRun
	hedgeAfter, dedupeKey, taskTimeout := t.HedgeAfter, strings.TrimSpace(t.DedupeKey), t.Timeout
	return GoroutineTask[ConcurrentState]{
		Key:        key,
		After:      after,
		Owns:       slices.Clone(t.Owns),
		Reads:      slices.Clone(t.Reads),
		ReadOnly:   t.ReadOnly,
		Trigger:    t.Trigger,
		Quorum:     t.Quorum,
		Weight:     t.Weight,
		Pool:       strings.TrimSpace(t.Pool),
		RaceGroup:  strings.TrimSpace(t.RaceGroup),
		FirstK:     t.FirstK,
		Retries:    t.Retries,
		RetryDelay: t.RetryDelay,
		When:       t.When,
		Workflow: FuncWorkflow(key, func(ctx context.Context, st ConcurrentState) (ConcurrentState, error) {
			if taskTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, taskTimeout)
				defer cancel()
			}
			deps := snapshotConcurrentDeps(st, after)
			in := ConcurrentTaskInput{Key: key, Vars: st.Vars, Deps: deps, Caps: st.caps}
			out, hedged, deduped, err := execConcurrentLeaf(ctx, st, dedupeKey, hedgeAfter, fn, hedgeFn, in)
			st.hedged, st.deduplicated = hedged, deduped
			if err != nil && !errors.Is(err, ErrEarlyExit) {
				return st, err
			}
			st.outKey, st.outVal, st.hasOut = key, out, true
			if remember {
				rememberConcurrentOutput(ctx, st.caps, key, out)
			}
			return st, err
		}),
	}
}

func snapshotConcurrentDeps(st ConcurrentState, after []string) map[string]any {
	if len(after) == 0 {
		return nil
	}
	deps := make(map[string]any, len(after))
	if st.rt != nil {
		st.rt.outMu.RLock()
		defer st.rt.outMu.RUnlock()
	}
	for _, dep := range after {
		if val, ok := st.Outputs[dep]; ok {
			deps[dep] = cloneConcurrentValue(val)
		}
	}
	return deps
}

type dedupeOutcome struct {
	val    any
	hedged bool
}

func cloneConcurrentValue(v any) any {
	switch cur := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(cur))
		for k, val := range cur {
			out[k] = cloneConcurrentValue(val)
		}
		return out
	case []any:
		out := make([]any, len(cur))
		for i, val := range cur {
			out[i] = cloneConcurrentValue(val)
		}
		return out
	case []string:
		return slices.Clone(cur)
	default:
		return v
	}
}

func execConcurrentLeaf(
	ctx context.Context, st ConcurrentState, dedupeKey string, hedgeAfter time.Duration,
	fn, hedgeFn ConcurrentTaskFunc, in ConcurrentTaskInput,
) (out any, hedged, deduped bool, err error) {
	if dedupeKey != "" && st.dedupe != nil {
		return execDedupedLeaf(ctx, st, dedupeKey, hedgeAfter, fn, hedgeFn, in)
	}
	val, h, err := runHedgedFunc(ctx, hedgeAfter, fn, hedgeFn, in)
	if h && st.rt != nil {
		st.rt.hedgedWins.Add(1)
	}
	return val, h, false, err
}

func execDedupedLeaf(
	ctx context.Context, st ConcurrentState, dedupeKey string, hedgeAfter time.Duration,
	fn, hedgeFn ConcurrentTaskFunc, in ConcurrentTaskInput,
) (out any, hedged, deduped bool, err error) {
	var flight *dedupeFlight
	flightCtx := context.WithoutCancel(ctx)
	if st.rt != nil {
		flight, flightCtx = st.rt.acquireFlight(dedupeKey, ctx)
	}
	var leader atomic.Bool
	ch := st.dedupe.DoChan(dedupeKey, func() (any, error) {
		leader.Store(true)
		if st.rt != nil {
			defer st.rt.releaseFlight(dedupeKey, flight, true)
		}
		v, h, e := runHedgedFunc(flightCtx, hedgeAfter, fn, hedgeFn, in)
		if h && st.rt != nil {
			st.rt.hedgedWins.Add(1)
		}
		return dedupeOutcome{val: v, hedged: h}, e
	})
	select {
	case <-ctx.Done():
		if st.rt != nil {
			st.rt.releaseFlight(dedupeKey, flight, false)
		}
		return nil, false, false, ctx.Err()
	case res := <-ch:
		if !leader.Load() && st.rt != nil {
			st.rt.releaseFlight(dedupeKey, flight, false)
		}
		if res.Shared && !leader.Load() {
			deduped = true
			if st.rt != nil {
				st.rt.dedupeHits.Add(1)
			}
		}
		got, _ := res.Val.(dedupeOutcome)
		return cloneConcurrentValue(got.val), got.hedged, deduped, res.Err
	}
}

func rememberConcurrentOutput(ctx context.Context, caps *HandlerCapabilities, key string, out any) {
	ws, ok := caps.WorkingMemory()
	if !ok || out == nil {
		return
	}
	raw, err := json.Marshal(out)
	if err != nil || len(raw) == 0 {
		return
	}
	body := string(raw)
	if len(body) > 600 {
		body = body[:600] + "..."
	}
	_ = ws.Remember(ctx, caps.SessionID, memo.Entry{
		Title: "task:" + key, Body: body, Path: key, Kind: memo.EntryNote,
	})
}

func cloneConcurrentState(st ConcurrentState) ConcurrentState {
	if st.rt != nil {
		return ConcurrentState{
			Vars:    cloneVars(st.Vars),
			Outputs: st.Outputs,
			caps:    st.caps,
			rt:      st.rt,
			dedupe:  st.dedupe,
		}
	}
	var vars Vars
	if len(st.Vars) > 0 {
		vars = maps.Clone(st.Vars)
	}
	var outputs map[string]any
	if len(st.Outputs) > 0 {
		outputs = maps.Clone(st.Outputs)
	}
	return ConcurrentState{
		Vars:    vars,
		Outputs: outputs,
		caps:    st.caps,
	}
}
