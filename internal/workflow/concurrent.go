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
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

// ConcurrentState carries shared input variables, per-task outputs, and task execution records for a single agent.
type ConcurrentState struct {
	Vars    Vars                   `json:"vars,omitempty"`
	Outputs map[string]any         `json:"outputs,omitempty"`
	Records []ConcurrentTaskRecord `json:"records,omitempty"`
	caps    *HandlerCapabilities
	outKey  string
	outVal  any
	hasOut  bool
}

// ConcurrentTaskRecord captures one task's terminal status, output, duration, and error message.
type ConcurrentTaskRecord struct {
	Key        string            `json:"key"`
	Status     status.WorkStatus `json:"status"`
	Output     any               `json:"output,omitempty"`
	Attempts   int               `json:"attempts,omitempty"`
	DurationMS int64             `json:"duration_ms"`
	Error      string            `json:"error,omitempty"`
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
	ReadOnly   bool
	Remember   bool
	Trigger    TriggerRule
	Retries    int
	RetryDelay time.Duration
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
	Cooldown          time.Duration
	Timeout           time.Duration
	UseContextLimiter bool
	AutoMemory        bool
	ClassifyErr       func(error) parallel.Outcome
	Capabilities      HandlerCapabilities
}

// ConcurrentAgent executes non-sequential tasks concurrently in Go goroutines for a single agent without subagents.
type ConcurrentAgent struct {
	name  string
	cfg   ConcurrentAgentConfig
	tasks []ConcurrentTask
	orch  *GoroutinesOrchestrator[ConcurrentState]
	mu    sync.RWMutex
}

// NewConcurrentAgent constructs a single-agent concurrent worker implementing Workflow[ConcurrentState].
func NewConcurrentAgent(name string, cfg ConcurrentAgentConfig, tasks ...ConcurrentTask) *ConcurrentAgent {
	if cfg.Policy == "" {
		cfg.Policy = ParallelAllMustPass
	}
	n := cmp.Or(strings.TrimSpace(name), "concurrent-agent")
	cloned := slices.Clone(tasks)
	orch, _ := compileConcurrentOrchestrator(n, cfg, cloned)
	return &ConcurrentAgent{name: n, cfg: cfg, tasks: cloned, orch: orch}
}

// Name returns the concurrent agent's identifier, implementing Workflow[ConcurrentState].
func (a *ConcurrentAgent) Name() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.name
}

// RegisterTask appends one concurrent task node to the agent.
func (a *ConcurrentAgent) RegisterTask(t ConcurrentTask) error {
	if t.Run == nil {
		return fmt.Errorf("concurrent agent: nil handler for task %q", t.Key)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tasks = append(a.tasks, t)
	a.orch = nil
	return nil
}

// Stop clears registered tasks.
func (a *ConcurrentAgent) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tasks = nil
	a.orch = nil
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
	orch, taskCount, err := a.orchestrator()
	if err != nil {
		return initial, err
	}
	base := cloneConcurrentState(initial)
	if base.Outputs == nil {
		base.Outputs = make(map[string]any, taskCount)
	}
	base.caps = resolveConcurrentCaps(ctx, a.cfg.Capabilities)
	out, settled, runErr := orch.dispatchResults(ctx, base, true)
	out.caps, out.outKey, out.outVal, out.hasOut = nil, "", nil, false
	records := make([]ConcurrentTaskRecord, len(initial.Records), len(initial.Records)+len(settled))
	copy(records, initial.Records)
	for _, res := range settled {
		rec := ConcurrentTaskRecord{
			Key:        res.Key,
			Status:     res.Status,
			Attempts:   res.Attempts,
			DurationMS: res.Duration.Milliseconds(),
		}
		if res.State.hasOut && res.State.outKey == res.Key {
			rec.Output = res.State.outVal
		}
		if res.Err != nil {
			rec.Error = res.Err.Error()
		}
		records = append(records, rec)
	}
	out.Records = records
	return out, runErr
}

func (a *ConcurrentAgent) orchestrator() (*GoroutinesOrchestrator[ConcurrentState], int, error) {
	a.mu.RLock()
	orch, n := a.orch, len(a.tasks)
	a.mu.RUnlock()
	if orch != nil {
		return orch, n, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.orch == nil {
		built, err := compileConcurrentOrchestrator(a.name, a.cfg, a.tasks)
		if err != nil {
			return nil, 0, err
		}
		a.orch = built
	}
	return a.orch, len(a.tasks), nil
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
		Cooldown:          cfg.Cooldown,
		Timeout:           cfg.Timeout,
		UseContextLimiter: cfg.UseContextLimiter,
		ClassifyErr:       cfg.ClassifyErr,
		Clone:             cloneConcurrentState,
		Fold: func(live ConcurrentState, done GoroutineTaskResult[ConcurrentState]) (ConcurrentState, error) {
			if done.State.hasOut {
				live.Outputs[done.Key] = done.State.outVal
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
	fn := t.Run
	return GoroutineTask[ConcurrentState]{
		Key:        key,
		After:      after,
		Owns:       slices.Clone(t.Owns),
		ReadOnly:   t.ReadOnly,
		Trigger:    t.Trigger,
		Retries:    t.Retries,
		RetryDelay: t.RetryDelay,
		When:       t.When,
		Workflow: FuncWorkflow(key, func(ctx context.Context, st ConcurrentState) (ConcurrentState, error) {
			var deps map[string]any
			if len(after) > 0 {
				deps = make(map[string]any, len(after))
				for _, dep := range after {
					if val, ok := st.Outputs[dep]; ok {
						deps[dep] = val
					}
				}
			}
			out, err := fn(ctx, ConcurrentTaskInput{Key: key, Vars: st.Vars, Deps: deps, Caps: st.caps})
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
