// Package workflow executes typed skill stages through an injected executor, never through dispatch imports.
package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// Vars is a workflow input map; stage outputs live in a separate scope and never mutate the caller's map.
type Vars map[string]any

// Handler runs a registered builtin or explicit gate; an unanswered gate returns ErrWaiting.
type Handler func(context.Context, skilldoc.Stage, Vars) (any, error)

var (
	ErrWaiting            = errors.New("workflow: explicit decision is waiting for its owner")
	ErrEarlyExit          = errors.New("workflow: early exit requested")
	defaultWorkflowLogger = sync.OnceValue(func() *logx.Logger { return logx.Default().Component("workflow") })
)

// Engine dependencies are explicit. PostOrder computes directory hooks; Load resolves includes.
type Engine struct {
	Base           subagents.LaunchSpec
	Roster         subagents.Roster
	AgentsDir      string
	Concurrency    int
	ParallelPolicy ParallelPolicy
	Timeout        time.Duration
	StageTimeout   time.Duration
	RetryBackoff   time.Duration
	MaxDepth       int
	Pool           *route.PoolTopology
	AutoMemory     bool
	Memory         memo.Store
	Tools          capability.ToolInvoker
	Logger         *logx.Logger
	OnEvent        func(StreamEvent)
	Resolve        func(context.Context, route.Overlay) (route.Resolved, error)
	Load           func(context.Context, string) (*skilldoc.Doc, error)
	Builtins       map[string]Handler
	Gate           Handler
	PostOrder      func(context.Context, skilldoc.Stage, Vars) ([]Slice, error)
	Consolidate    func(context.Context, skilldoc.Stage, []Slice, []StageReport) (*subagents.Consolidation, error)
	Check          func(context.Context, skilldoc.Stage, any) ([]subagents.Check, error)
	Template       func(context.Context, skilldoc.Stage, Vars) (string, error)
}

// StageReport preserves every fan-out member and every not-run placeholder in declaration order.
type StageReport struct {
	Key           string                   `json:"key"`
	Status        status.WorkStatus        `json:"status"`
	AgentType     string                   `json:"agent_type,omitempty"`
	Provider      string                   `json:"provider,omitempty"`
	Runner        string                   `json:"runner,omitempty"`
	Model         string                   `json:"model,omitempty"`
	DurationMS    float64                  `json:"duration_ms,omitempty"`
	Output        any                      `json:"output,omitempty"`
	Completion    *subagents.Completion    `json:"completion,omitempty"`
	Checks        []subagents.Check        `json:"checks,omitempty"`
	LimitsHit     []meter.LimitEval        `json:"limits_hit,omitempty"`
	Workers       []StageReport            `json:"workers,omitempty"`
	Consolidation *subagents.Consolidation `json:"consolidation,omitempty"`
	Included      *RunReport               `json:"included,omitempty"`
	NotRun        bool                     `json:"not_run,omitempty"`
	Placeholder   string                   `json:"placeholder,omitempty"`
	Error         string                   `json:"error,omitempty"`
	Cause         error                    `json:"-"`
}

// RunReport distinguishes a completed workflow with placeholders from a fully judged success.
type RunReport struct {
	Name       string            `json:"name"`
	Status     status.WorkStatus `json:"status"`
	DurationMS float64           `json:"duration_ms,omitempty"`
	Usage      meter.Usage       `json:"usage,omitzero"`
	Spend      meter.Spend       `json:"spend,omitzero"`
	Stages     []StageReport     `json:"stages"`
	Outputs    map[string]any    `json:"outputs"`
	Loop       *LoopReport       `json:"loop,omitempty"`
}

type execution struct {
	engine    *Engine
	doc       *skilldoc.Doc
	exec      Executor
	base      subagents.LaunchSpec
	root      string
	inputs    Vars
	scope     skilldoc.MapScope
	stack     map[string]bool
	reports   map[string]StageReport
	path      []string
	depth     int
	iteration int
	sessionID string
	schemas   *schemaCache
}

// Run is the minimal entry point. Use Engine.Run to supply route resolution, builtins, gates or include loading.
func Run(ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor) (RunReport, error) {
	return (&Engine{}).Run(ctx, doc, vars, exec)
}

type noAgentExecutor struct{}

func (noAgentExecutor) RunStep(_ context.Context, _ subagents.LaunchSpec) (subagents.Completion, error) {
	return subagents.Completion{}, errors.New("workflow: agent stage requires an executor")
}

// Run applies input defaults, timeout, shared dispatch bound, and context capabilities.
func (e *Engine) Run(ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor) (RunReport, error) {
	return e.runNested(ctx, doc, vars, exec, nil, 0)
}

func (e *Engine) runNested(
	ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor, path []string, depth int,
) (RunReport, error) {
	if doc == nil {
		return RunReport{}, errors.New("workflow: document required")
	}
	if e.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.Timeout)
		defer cancel()
	}
	if exec == nil {
		exec = noAgentExecutor{}
	}
	base := resolveBaseLaunchSpec(e.Base, vars)
	bounded := buildBoundedExecutor(e, exec)
	configured := *e
	configured.Concurrency = bounded.Concurrency
	if configured.Logger == nil {
		configured.Logger = defaultWorkflowLogger()
	}
	if configured.Pool != nil && configured.RetryBackoff == 0 {
		configured.RetryBackoff = configured.Pool.Cooldown()
	}
	if len(configured.Roster) == 0 && strings.TrimSpace(configured.AgentsDir) != "" {
		entries, _ := skilldoc.LoadRoster(strings.TrimSpace(configured.AgentsDir))
		configured.Roster = subagents.Roster(entries)
	}
	ctx = configured.bindContext(ctx, vars, base, bounded)
	return configured.runDoc(ctx, doc, vars, base, bounded, map[string]bool{}, path, depth, newSchemaCache())
}

func buildBoundedExecutor(e *Engine, exec Executor) *BoundedExecutor {
	if e.Concurrency > 0 {
		return &BoundedExecutor{Executor: exec, Concurrency: e.Concurrency}
	}
	if e.Pool == nil {
		return &BoundedExecutor{Executor: exec, Concurrency: 5}
	}
	maxCap := e.Pool.Leaf.EffectiveMaxWorkers(12)
	minCap := min(maxCap, max(1, e.Pool.Leaf.WarmWorkers))
	initCap := min(maxCap, max(minCap, 5))
	return &BoundedExecutor{
		Executor:       exec,
		MinConcurrency: minCap,
		Concurrency:    initCap,
		MaxConcurrency: maxCap,
		Cooldown:       e.Pool.Cooldown(),
	}
}

func resolveBaseLaunchSpec(base subagents.LaunchSpec, vars Vars) subagents.LaunchSpec {
	if spec, ok := vars["launch"].(subagents.LaunchSpec); ok {
		base = spec
	}
	if base.Workdir == "" {
		base.Workdir, _ = vars["workdir"].(string)
	}
	return base
}

func (e *Engine) bindContext(
	ctx context.Context, vars Vars, base subagents.LaunchSpec, bounded *BoundedExecutor,
) context.Context {
	if e.Memory != nil {
		ctx = WithMemory(ctx, e.Memory)
	}
	if e.Tools != nil {
		ctx = WithTools(ctx, e.Tools)
	}
	sid := SessionFromContext(ctx)
	if sid == "" {
		if v, ok := vars["session_id"].(string); ok && strings.TrimSpace(v) != "" {
			sid = strings.TrimSpace(v)
		} else {
			sid = "run-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		}
		ctx = WithSession(ctx, sid)
	}
	ctx = WithLimiter(ctx, bounded.Acquire)
	ctx = WithPromptCaller(ctx, enginePromptCaller{engine: e, base: base, exec: bounded})
	if e.OnEvent != nil {
		ctx = WithEventEmitter(ctx, e.OnEvent)
	}
	return ctx
}

type enginePromptCaller struct {
	engine *Engine
	base   subagents.LaunchSpec
	exec   Executor
	stage  *skilldoc.Stage
	run    *execution
}

func (c enginePromptCaller) Prompt(ctx context.Context, systemPrompt, input string) (string, error) {
	return c.promptWithStageStream(ctx, systemPrompt, input, nil, true)
}

func (c enginePromptCaller) PromptStream(
	ctx context.Context, systemPrompt, input string, onDelta func(string),
) (string, error) {
	return c.promptWithStageStream(ctx, systemPrompt, input, onDelta, false)
}

func (c enginePromptCaller) promptWithStageStream(
	ctx context.Context, systemPrompt, input string, onDelta func(string), emitStageDelta bool,
) (string, error) {
	spec := c.base
	spec.SystemPrompt = systemPrompt
	spec.Prompt = input
	if c.stage != nil && c.run != nil && c.engine.Resolve != nil {
		resolved, err := c.run.resolveRoute(ctx, c.run.doc.Front.Route.Merge(c.stage.Route))
		if err != nil {
			return "", err
		}
		spec.Route = resolved
	} else if !spec.Route.Valid() && c.engine.Resolve != nil {
		resolved, err := c.engine.Resolve(ctx, route.Overlay{Runner: route.RunnerPi})
		if err != nil {
			return "", err
		}
		spec.Route = resolved
	}
	if spec.Route.Agent != "" {
		spec.Trace.Dispatch = dispatchID(spec.Route.Agent)
	}
	if emitStageDelta && onDelta == nil && c.stage != nil && c.run != nil && c.engine.OnEvent != nil {
		key, model := c.stage.Key, spec.Route.DisplayModel()
		onDelta = func(delta string) {
			c.run.emit(StreamEvent{Kind: EventStageDelta, Stage: key, Model: model, Delta: delta})
		}
	}
	return c.execPromptSpec(ctx, spec, onDelta)
}

func (c enginePromptCaller) execPromptSpec(
	ctx context.Context, spec subagents.LaunchSpec, onDelta func(string),
) (string, error) {
	var comp subagents.Completion
	var err error
	if sse, ok := c.exec.(subagents.StreamStepExecutor); onDelta != nil && ok {
		comp, err = sse.RunStepStream(ctx, spec, func(msg subagents.StreamMsg) {
			if msg.Kind == subagents.StreamText && msg.Text != "" {
				onDelta(msg.Text)
			}
		})
	} else {
		comp, err = c.exec.RunStep(ctx, spec)
	}
	if err != nil {
		return "", err
	}
	if comp.Status != status.DispatchOK {
		return "", fmt.Errorf("prompt caller failed (%s): %s", comp.Status, comp.Error)
	}
	return comp.Answer, nil
}

func (r *execution) bindStageCaller(ctx context.Context, st skilldoc.Stage) context.Context {
	cp := st
	return WithPromptCaller(ctx, enginePromptCaller{
		engine: r.engine, base: r.base, exec: r.exec, stage: &cp, run: r,
	})
}

func (e *Engine) runDoc(
	ctx context.Context, doc *skilldoc.Doc, vars Vars, base subagents.LaunchSpec,
	exec Executor, stack map[string]bool, path []string, depth int, schemas *schemaCache,
) (RunReport, error) {
	id, err := documentID(doc)
	if err != nil {
		return RunReport{}, err
	}
	if stack[id] {
		return RunReport{}, fmt.Errorf("workflow include cycle at %s", id)
	}
	stack = maps.Clone(stack)
	stack[id] = true
	if doc.Front.Loop.MaxIter >= 2 {
		return e.runLoop(ctx, doc, vars, base, exec, stack, path, depth, schemas)
	}
	inputs, err := workflowInputs(doc, vars)
	if err != nil {
		return RunReport{}, err
	}
	return e.runPass(ctx, doc, inputs, base, exec, stack, path, depth, schemas)
}

func (e *Engine) runPass(
	ctx context.Context, doc *skilldoc.Doc, inputs Vars, base subagents.LaunchSpec,
	exec Executor, stack map[string]bool, path []string, depth int, schemas *schemaCache,
) (RunReport, error) {
	rt := &execution{
		engine: e, doc: doc, base: base, exec: exec, inputs: inputs, stack: stack,
		scope: skilldoc.MapScope{"inputs": map[string]any(inputs)}, reports: map[string]StageReport{},
		root: base.Workdir, path: slices.Clone(path), depth: depth,
		iteration: iterationFromContext(ctx), sessionID: SessionFromContext(ctx), schemas: schemas,
	}
	return rt.run(ctx)
}

func workflowInputs(doc *skilldoc.Doc, vars Vars) (Vars, error) {
	inputs := cloneVars(vars)
	for key, spec := range doc.Front.Inputs {
		if _, ok := inputs[key]; !ok && spec.Default != nil {
			inputs[key] = spec.Default
		}
		if _, ok := inputs[key]; !ok && spec.Required {
			return nil, fmt.Errorf("workflow %s: missing input %s", doc.Name, key)
		}
	}
	for _, problem := range doc.Problems {
		if problem.Level == skilldoc.LevelHigh {
			return nil, fmt.Errorf("workflow %s: %s", doc.Name, problem.Msg)
		}
	}
	return inputs, nil
}

const (
	stageStatePending uint8 = iota
	stageStateRunning
	stageStateDone
	stageStateBlocked
)

func (r *execution) run(ctx context.Context) (RunReport, error) {
	started := time.Now()
	if len(r.doc.Stages) == 1 {
		return r.runSingleStage(ctx, started, r.doc.Stages[0])
	}
	out := RunReport{Name: r.doc.Name, Status: status.WorkPassed, Outputs: make(map[string]any, len(r.doc.Stages)), Stages: make([]StageReport, len(r.doc.Stages))}
	parents, critDepth, err := indexStageDAG(r.doc.Stages)
	if err != nil {
		out.Status = status.WorkFailed
		return out, err
	}
	states := make([]uint8, len(r.doc.Stages))
	earlyExit, failedFast, failedKey := r.runReadyQueue(ctx, parents, critDepth, states, &out)
	for i, stage := range r.doc.Stages {
		if states[i] == stageStatePending {
			switch {
			case failedFast:
				out.Stages[i] = StageReport{
					Key:    stage.Key,
					Status: status.WorkSkipped,
					NotRun: true,
					Error:  fmt.Sprintf("skipped after stage %s failed", failedKey),
				}
			case earlyExit:
				out.Stages[i] = StageReport{Key: stage.Key, Status: status.WorkSkipped}
			case ctx.Err() != nil:
				out.Stages[i] = failedStage(stage.Key, ctx.Err(), true)
			default:
				out.Stages[i] = StageReport{Key: stage.Key, Status: status.WorkBlocked}
			}
			if out.Stages[i].Status == status.WorkSkipped {
				r.emit(StreamEvent{Kind: EventStageComplete, Stage: stage.Key, Status: status.WorkSkipped, Error: out.Stages[i].Error})
			}
		}
	}
	out.Usage, out.Spend = rollupMeters(out.Stages)
	out.Status, err = reportStatus(out.Stages, failedFast && ctx.Err() == nil)
	if ctx.Err() != nil {
		out.Status, err = status.WorkCanceled, errors.Join(err, ctx.Err())
	}
	out.DurationMS = float64(time.Since(started)) / float64(time.Millisecond)
	return out, err
}

func (r *execution) runSingleStage(ctx context.Context, started time.Time, st skilldoc.Stage) (RunReport, error) {
	out := RunReport{Name: r.doc.Name, Status: status.WorkPassed, Outputs: make(map[string]any, 1), Stages: make([]StageReport, 1)}
	if err := validateSingleStage(st); err != nil {
		out.Status = status.WorkFailed
		return out, err
	}
	rep := r.runStage(ctx, st)
	if errors.Is(rep.Cause, ErrEarlyExit) {
		rep.Status, rep.Error, rep.NotRun = status.WorkPassed, "", false
	}
	failedFast := r.parallelPolicy() == ParallelFailFast && isHardStageFailure(rep)
	r.recordStage(&out, 0, rep)
	out.Usage, out.Spend = rollupMeters(out.Stages)
	var err error
	out.Status, err = reportStatus(out.Stages, failedFast && ctx.Err() == nil)
	if ctx.Err() != nil {
		out.Status, err = status.WorkCanceled, errors.Join(err, ctx.Err())
	}
	out.DurationMS = float64(time.Since(started)) / float64(time.Millisecond)
	return out, err
}

func validateSingleStage(st skilldoc.Stage) error {
	if !ids.StageKey(st.Key).IsValid() || st.Key == "inputs" {
		return fmt.Errorf("invalid or duplicate stage %q", st.Key)
	}
	if err := stagePolicy(st); err != nil {
		return err
	}
	refs, err := stageRefs(st)
	if err != nil {
		return err
	}
	for _, target := range st.Holds {
		if target != st.Key {
			return fmt.Errorf("stage %q holds unknown stage %q", st.Key, target)
		}
	}
	if others := slices.Concat(st.Needs, refs, st.Holds); len(others) > 0 {
		return fmt.Errorf("stage %q depends on %s, but it is the workflow's only stage", st.Key, strings.Join(others, ", "))
	}
	return nil
}

func (r *execution) parallelPolicy() ParallelPolicy {
	if r.engine.ParallelPolicy != "" {
		return r.engine.ParallelPolicy
	}
	if r.doc != nil && r.doc.Front.Parallel != "" {
		return ParallelPolicy(r.doc.Front.Parallel)
	}
	return ParallelAllMustPass
}

func (r *execution) runReadyQueue(
	ctx context.Context, parents [][]int, critDepth []int, states []uint8, out *RunReport,
) (earlyExit bool, failedFast bool, failedStage string) {
	runCtx, cancelBranch := context.WithCancelCause(ctx)
	defer cancelBranch(nil)
	var doneCh chan int
	inFlight, unresolved := 0, len(r.doc.Stages)
	ready := make([]int, 0, len(r.doc.Stages))
	limit := max(1, r.engine.Concurrency)
	for unresolved > 0 {
		if !earlyExit && !failedFast && runCtx.Err() == nil {
			ready = orderIndexedReady(runnableIndexed(ready[:0], parents, states), critDepth, limit-inFlight)
			if inFlight == 0 && len(ready) == 1 {
				idx := ready[0]
				rep := r.runStage(runCtx, r.doc.Stages[idx])
				unresolved--
				earlyExit, failedFast, failedStage = r.settleStage(out, idx, rep, states, earlyExit, failedFast, failedStage, cancelBranch)
				continue
			}
			for _, idx := range ready {
				if inFlight >= limit {
					break
				}
				if doneCh == nil {
					doneCh = make(chan int, min(limit, len(r.doc.Stages)))
				}
				states[idx] = stageStateRunning
				inFlight++
				r.launchStageAsync(runCtx, idx, out, doneCh)
			}
		}
		if inFlight == 0 {
			break
		}
		idx := <-doneCh
		inFlight--
		unresolved--
		earlyExit, failedFast, failedStage = r.settleStage(out, idx, out.Stages[idx], states, earlyExit, failedFast, failedStage, cancelBranch)
	}
	return earlyExit, failedFast, failedStage
}

func (r *execution) launchStageAsync(ctx context.Context, idx int, out *RunReport, doneCh chan<- int) {
	st := r.doc.Stages[idx]
	snap := r.snapshotForStage(st)
	go func() {
		out.Stages[idx] = snap.runStage(ctx, st)
		doneCh <- idx
	}()
}

func (r *execution) settleStage(
	out *RunReport, idx int, rep StageReport, states []uint8,
	earlyExit, failedFast bool, failedStage string, cancelBranch context.CancelCauseFunc,
) (bool, bool, string) {
	if errors.Is(rep.Cause, ErrEarlyExit) {
		earlyExit = true
		rep.Status, rep.Error, rep.NotRun = status.WorkPassed, "", false
	} else if r.parallelPolicy() == ParallelFailFast && isHardStageFailure(rep) {
		failedFast = true
		if failedStage == "" {
			failedStage = rep.Key
		}
		cancelBranch(rep.Cause)
	}
	r.recordStage(out, idx, rep)
	if rep.Status == status.WorkBlocked {
		states[idx] = stageStateBlocked
	} else {
		states[idx] = stageStateDone
	}
	return earlyExit, failedFast, failedStage
}

func isHardStageFailure(rep StageReport) bool {
	return rep.Placeholder == "" && rep.Status != status.WorkPassed && rep.Status != status.WorkSkipped && rep.Status != status.WorkBlocked
}

func (r *execution) snapshotForStage(st skilldoc.Stage) *execution {
	cp := *r
	if stageReadsScope(st) {
		cp.scope = maps.Clone(r.scope)
	} else {
		cp.scope = nil
	}
	if len(r.reports) > 0 && (len(st.Needs) > 0 || st.Kind == skilldoc.StageFanOut || st.Order == "post_order") {
		cp.reports = maps.Clone(r.reports)
	} else {
		cp.reports = nil
	}
	return &cp
}

func stageReadsScope(st skilldoc.Stage) bool {
	return st.Cond != nil || st.When != "" || len(st.InputFrom) > 0 || st.Over != "" ||
		st.Include != "" || st.Kind == skilldoc.StageAgent || st.Kind == skilldoc.StageFanOut || st.Order == "post_order"
}

func (r *execution) recordStage(out *RunReport, idx int, result StageReport) {
	out.Stages[idx] = result
	r.reports[result.Key] = result
	if result.Placeholder != "" {
		stand := map[string]any{"placeholder": result.Placeholder, "not_run": true}
		out.Outputs[result.Key], r.scope[result.Key] = stand, stand
	}
	if result.Status == status.WorkPassed && !result.NotRun {
		out.Outputs[result.Key], r.scope[result.Key] = result.Output, result.Output
	}
}

func rollupMeters(stages []StageReport) (meter.Usage, meter.Spend) {
	var usage meter.Usage
	var spend meter.Spend
	for _, st := range stages {
		if st.Completion != nil {
			usage = usage.Add(st.Completion.Usage)
			spend = spend.Add(st.Completion.Spend)
		}
		if st.Included != nil {
			usage = usage.Add(st.Included.Usage)
			spend = spend.Add(st.Included.Spend)
		}
		if len(st.Workers) > 0 {
			wu, ws := rollupMeters(st.Workers)
			usage = usage.Add(wu)
			spend = spend.Add(ws)
		}
	}
	return usage, spend
}

func accumulateRetryMeters(result, previous StageReport) StageReport {
	usage, spend := rollupMeters([]StageReport{previous})
	if usage == (meter.Usage{}) && spend == (meter.Spend{}) {
		return result
	}
	var completion subagents.Completion
	if result.Completion != nil {
		completion = *result.Completion
	}
	completion.Usage = completion.Usage.Add(usage)
	completion.Spend = completion.Spend.Add(spend)
	result.Completion = &completion
	return result
}

func (r *execution) runStage(ctx context.Context, st skilldoc.Stage) StageReport {
	if err := ctx.Err(); err != nil {
		return failedStage(st.Key, err, true)
	}
	run, err := r.shouldRun(st)
	if err != nil {
		return failedStage(st.Key, err, false)
	}
	if !run {
		rep := StageReport{Key: st.Key, Status: status.WorkSkipped}
		r.emit(StreamEvent{Kind: EventStageComplete, Stage: st.Key, Status: rep.Status})
		return rep
	}
	started := time.Now()
	r.emit(StreamEvent{
		Kind:      EventStageStart,
		Stage:     st.Key,
		AgentType: cmp.Or(st.AgentType, string(st.Route.Agent)),
	})
	sctx, cancel := r.stageContext(ctx, st)
	defer cancel()
	var result StageReport
	retries := r.stageRetries(st)
	for attempt := 0; ; attempt++ {
		result = accumulateRetryMeters(r.invoke(sctx, st), result)
		if attempt >= retries || retryFinished(result, sctx) || !r.cooldown(sctx, st.Key, attempt) {
			break
		}
	}
	result = applyPlaceholder(st, result, ctx, r.parallelPolicy())
	return r.finalizeStage(ctx, st, result, started)
}

func (r *execution) finalizeStage(
	ctx context.Context, st skilldoc.Stage, result StageReport, started time.Time,
) StageReport {
	if result.Status == status.WorkPassed && !result.NotRun {
		r.recordStageMemory(ctx, st, result)
	}
	result.DurationMS = float64(time.Since(started)) / float64(time.Millisecond)
	r.emit(StreamEvent{
		Kind:      EventStageComplete,
		Stage:     st.Key,
		AgentType: result.AgentType,
		Runner:    result.Runner,
		Model:     result.Model,
		Status:    result.Status,
		ElapsedMS: result.DurationMS,
		Output:    result.Output,
		Error:     result.Error,
	})
	return result
}

func (r *execution) stageContext(ctx context.Context, st skilldoc.Stage) (context.Context, context.CancelFunc) {
	d := st.Timeout
	if d <= 0 {
		d = r.engine.StageTimeout
	}
	if d > 0 {
		return context.WithTimeout(ctx, d)
	}
	return ctx, func() {}
}

func (r *execution) stageRetries(st skilldoc.Stage) int {
	if st.Kind == skilldoc.StageFanOut || st.Order == "post_order" {
		return 0
	}
	return r.retryLimit(st)
}

func retryFinished(result StageReport, ctx context.Context) bool {
	if result.Status == status.WorkPassed || result.Status == status.WorkBlocked || ctx.Err() != nil || schemaFailed(result) {
		return true
	}
	if errors.Is(result.Cause, ErrEarlyExit) {
		return true
	}
	var te *capability.ToolError
	return errors.As(result.Cause, &te) && te.Fatal()
}

func (r *execution) shouldRun(st skilldoc.Stage) (bool, error) {
	if st.Cond != nil {
		ok, err := st.Cond.Eval(r.scope)
		if err != nil || !ok {
			return ok, err
		}
	} else if st.When != "" {
		cond, err := skilldoc.ParseWhen(st.When)
		if err != nil {
			return false, err
		}
		ok, err := cond.Eval(r.scope)
		if err != nil || !ok {
			return ok, err
		}
	}
	for _, dep := range st.Needs {
		report := r.reports[dep]
		if report.Status != status.WorkPassed && report.Placeholder == "" {
			return false, nil
		}
	}
	return true, nil
}

func (r *execution) invoke(ctx context.Context, st skilldoc.Stage) StageReport {
	switch {
	case st.Include != "":
		return r.include(ctx, st)
	case st.Kind == skilldoc.StageFanOut:
		return r.fanOut(ctx, st)
	case st.Order == "post_order":
		return r.postOrder(ctx, st)
	case st.Kind == skilldoc.StageAgent:
		return r.agent(ctx, st, nil)
	case st.Kind == skilldoc.StageBuiltin:
		if fn := r.engine.Builtins[st.Use]; fn != nil {
			return r.handler(ctx, st, fn)
		}
		if r.engine.Tools != nil {
			return r.toolCall(ctx, st)
		}
		return r.handler(ctx, st, nil)
	case st.Kind == skilldoc.StageGate:
		if r.engine.Gate == nil {
			return StageReport{Key: st.Key, Status: status.WorkBlocked, Error: ErrWaiting.Error()}
		}
		return r.handler(ctx, st, r.engine.Gate)
	}
	return failedStage(st.Key, fmt.Errorf("unknown stage kind %q", st.Kind), false)
}

func (r *execution) withStageNesting(ctx context.Context, st skilldoc.Stage) context.Context {
	nextPath := make([]string, len(r.path)+1)
	copy(nextPath, r.path)
	nextPath[len(r.path)] = st.Key
	ctx = withOwnedNesting(ctx, nextPath, r.depth)
	if r.base.Trace == (subagents.Trace{}) && ctx.Value(traceCtxKey{}) == nil {
		return ctx
	}
	return WithTrace(ctx, childTrace(r.base.Trace, st.Key))
}

func (r *execution) toolCall(ctx context.Context, st skilldoc.Stage) StageReport {
	ctx = r.withStageNesting(ctx, st)
	if r.engine.Resolve != nil || r.engine.OnEvent != nil {
		ctx = r.bindStageCaller(ctx, st)
	}
	input, err := r.stageInput(st)
	if err != nil {
		return failedStage(st.Key, err, false)
	}
	if err := r.validateSchema(r.doc.Dir, st.Input, map[string]any(input)); err != nil {
		return failedStage(st.Key, err, false)
	}
	r.emit(StreamEvent{Kind: EventToolCall, Stage: st.Key, ToolName: st.Use})
	out, err := r.engine.Tools.CallTool(ctx, st.Use, map[string]any(input))
	r.emit(StreamEvent{Kind: EventToolResult, Stage: st.Key, ToolName: st.Use})
	if err != nil {
		return failedStage(st.Key, err, true)
	}
	return r.checkOutput(ctx, st, StageReport{Key: st.Key, Status: status.WorkPassed, Output: out})
}

func (r *execution) handler(ctx context.Context, st skilldoc.Stage, fn Handler) StageReport {
	ctx = r.withStageNesting(ctx, st)
	if r.engine.Resolve != nil || r.engine.OnEvent != nil {
		ctx = r.bindStageCaller(ctx, st)
	}
	if fn == nil {
		return failedStage(st.Key, fmt.Errorf("no builtin %q registered", st.Use), true)
	}
	input, err := r.stageInput(st)
	if err != nil {
		return failedStage(st.Key, err, false)
	}
	if err := r.validateSchema(r.doc.Dir, st.Input, map[string]any(input)); err != nil {
		return failedStage(st.Key, err, false)
	}
	if st.Kind == skilldoc.StageBuiltin {
		r.emit(StreamEvent{Kind: EventToolCall, Stage: st.Key, ToolName: st.Use})
	}
	output, err := fn(ctx, st, input)
	if st.Kind == skilldoc.StageBuiltin {
		r.emit(StreamEvent{Kind: EventToolResult, Stage: st.Key, ToolName: st.Use})
	}
	if errors.Is(err, ErrWaiting) {
		return StageReport{Key: st.Key, Status: status.WorkBlocked, Error: err.Error(), Cause: err}
	}
	if errors.Is(err, ErrEarlyExit) {
		return StageReport{Key: st.Key, Status: status.WorkPassed, Output: output, Cause: err}
	}
	if err != nil {
		return failedStage(st.Key, err, true)
	}
	report := StageReport{Key: st.Key, Status: status.WorkPassed, Output: output}
	return r.checkOutput(ctx, st, report)
}

func failedStage(key string, err error, notRun bool) StageReport {
	state := status.WorkFailed
	if notRun {
		state = status.WorkStopped
	}
	if errors.Is(err, context.Canceled) {
		state = status.WorkCanceled
	}
	return StageReport{Key: key, Status: state, NotRun: notRun, Error: err.Error(), Cause: err}
}

func reportStatus(stages []StageReport, dropSiblingCancels bool) (status.WorkStatus, error) {
	result := status.WorkPassed
	var realErrs, cancelErrs []error
	for _, st := range stages {
		if st.Placeholder != "" || st.Status == status.WorkSkipped || st.Status == status.WorkPassed {
			continue
		}
		if st.Status == status.WorkBlocked {
			if result == status.WorkPassed {
				result = status.WorkBlocked
			}
			continue
		}
		result = status.WorkFailed
		var stErr error
		if st.Cause != nil {
			stErr = fmt.Errorf("stage %s: %w", st.Key, st.Cause)
		} else if st.Error != "" {
			stErr = fmt.Errorf("stage %s: %s", st.Key, st.Error)
		}
		if stErr == nil {
			continue
		}
		if st.Status == status.WorkCanceled && errors.Is(st.Cause, context.Canceled) {
			cancelErrs = append(cancelErrs, stErr)
		} else {
			realErrs = append(realErrs, stErr)
		}
	}
	if dropSiblingCancels && len(realErrs) > 0 {
		return result, errors.Join(realErrs...)
	}
	return result, errors.Join(append(realErrs, cancelErrs...)...)
}

func indexStageDAG(stages []skilldoc.Stage) ([][]int, []int, error) {
	keyIdx := make(map[string]int, len(stages))
	for i, st := range stages {
		if _, ok := keyIdx[st.Key]; ok || !ids.StageKey(st.Key).IsValid() || st.Key == "inputs" {
			return nil, nil, fmt.Errorf("invalid or duplicate stage %q", st.Key)
		}
		if err := stagePolicy(st); err != nil {
			return nil, nil, err
		}
		keyIdx[st.Key] = i
	}
	parents, children, err := linkStageDAG(stages, keyIdx)
	if err != nil {
		return nil, nil, err
	}
	depths, err := computeIndexedDepths("workflow", children)
	if cycle, ok := errors.AsType[*cycleError](err); ok {
		return nil, nil, fmt.Errorf("%w through stage %q", err, stages[cycle.node].Key)
	}
	if err != nil {
		return nil, nil, err
	}
	return parents, depths, nil
}

func linkStageDAG(stages []skilldoc.Stage, keyIdx map[string]int) ([][]int, [][]int, error) {
	parents := make([][]int, len(stages))
	children := make([][]int, len(stages))
	addEdge := func(from, to int) error {
		if from == to {
			return fmt.Errorf("stage %q depends on itself", stages[to].Key)
		}
		if !slices.Contains(parents[to], from) {
			parents[to] = append(parents[to], from)
			children[from] = append(children[from], to)
		}
		return nil
	}
	for i, st := range stages {
		for _, dep := range st.Needs {
			pIdx, ok := keyIdx[dep]
			if !ok {
				return nil, nil, fmt.Errorf("stage %q depends on unknown stage %q", st.Key, dep)
			}
			if err := addEdge(pIdx, i); err != nil {
				return nil, nil, err
			}
		}
		refs, err := stageRefs(st)
		if err != nil {
			return nil, nil, err
		}
		for _, ref := range refs {
			pIdx, ok := keyIdx[ref]
			if !ok {
				return nil, nil, fmt.Errorf("stage %q depends on unknown stage %q", st.Key, ref)
			}
			if err := addEdge(pIdx, i); err != nil {
				return nil, nil, err
			}
		}
		for _, target := range st.Holds {
			tIdx, ok := keyIdx[target]
			if !ok {
				return nil, nil, fmt.Errorf("stage %q holds unknown stage %q", st.Key, target)
			}
			if err := addEdge(i, tIdx); err != nil {
				return nil, nil, err
			}
		}
	}
	return parents, children, nil
}

func stagePolicy(st skilldoc.Stage) error {
	if st.OnFail.Retry < 0 || st.MaxParallel < 0 {
		return fmt.Errorf("stage %s: negative retry or parallel count", st.Key)
	}
	switch st.OnFail.Then {
	case "", "fail":
	case "placeholder":
		if st.OnFail.Text == "" {
			return fmt.Errorf("stage %s: placeholder requires text", st.Key)
		}
	default:
		return fmt.Errorf("stage %s: unsupported on_fail policy %q", st.Key, st.OnFail.Then)
	}
	return nil
}

func stageRefs(st skilldoc.Stage) ([]string, error) {
	if st.Over == "" && len(st.InputFrom) == 0 && st.Cond == nil && st.When == "" {
		return nil, nil
	}
	refs := make([]string, 0, 1+len(st.InputFrom))
	if st.Over != "" {
		refs = append(refs, st.Over)
	}
	for _, ref := range st.InputFrom {
		if !strings.HasPrefix(ref, "file(") {
			refs = append(refs, ref)
		}
	}
	if st.Cond != nil {
		for _, term := range st.Cond.Terms {
			refs = append(refs, term.Ref[0])
		}
	} else if st.When != "" {
		w, err := skilldoc.ParseWhen(st.When)
		if err != nil {
			return nil, err
		}
		for _, term := range w.Terms {
			refs = append(refs, term.Ref[0])
		}
	}
	var out []string
	for _, ref := range refs {
		head, _, _ := strings.Cut(ref, ".")
		if head != "" && head != "inputs" && head != st.Key {
			out = append(out, head)
		}
	}
	return out, nil
}

func orderIndexedReady(ready []int, critDepth []int, free int) []int {
	if len(ready) > 1 && len(ready) > free {
		slices.SortStableFunc(ready, func(a, b int) int {
			return cmp.Compare(critDepth[b], critDepth[a])
		})
	}
	return ready
}

func runnableIndexed(dst []int, parents [][]int, states []uint8) []int {
	out := dst
	for i := range states {
		if states[i] != stageStatePending {
			continue
		}
		ready := true
		for _, dep := range parents[i] {
			if states[dep] != stageStateDone {
				ready = false
				break
			}
		}
		if ready {
			out = append(out, i)
		}
	}
	return out
}

const (
	maxStageRetries = 5
	retryBackoff    = 2 * time.Second
	retryCap        = time.Minute
)

// retryLimit is the stage's retry count capped at maxStageRetries; a clamp is reported on the event stream.
func (r *execution) retryLimit(st skilldoc.Stage) int {
	n := max(0, st.OnFail.Retry)
	if n > maxStageRetries {
		r.emit(StreamEvent{Kind: EventStageStatus, Stage: st.Key, Delta: fmt.Sprintf("on_fail retry %d clamped to %d", n, maxStageRetries)})
		return maxStageRetries
	}
	return n
}

// cooldown waits before the next try of a failed stage; it returns false when the context ended first.
func (r *execution) cooldown(ctx context.Context, key string, attempt int) bool {
	d := r.engine.RetryBackoff
	if d == 0 {
		d = retryBackoff
	}
	if d < 0 {
		return ctx.Err() == nil
	}
	d = min(d<<min(attempt, 10), retryCap)
	d = d/2 + rand.N(d/2+1)
	r.emit(StreamEvent{Kind: EventStageStatus, Stage: key, Status: status.WorkRunning,
		Delta: fmt.Sprintf("retry %d after %s cooldown", attempt+1, d.Round(time.Millisecond))})
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
