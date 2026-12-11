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

// Executor is a composable launch boundary, shared with the order scheduler.

// Vars is a workflow input map; stage outputs live in a separate scope and never mutate the caller's map.
type Vars map[string]any

// Handler runs a registered builtin or explicit gate; an unanswered gate returns ErrWaiting.
type Handler func(context.Context, skilldoc.Stage, Vars) (any, error)

var (
	ErrWaiting   = errors.New("workflow: explicit decision is waiting for its owner")
	ErrEarlyExit = errors.New("workflow: early exit requested")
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
	RetryBackoff   time.Duration // first pause between tries of one stage; 0 is 2s, negative is none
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
	LimitsHit     []meter.LimitEval        `json:"limits_hit,omitempty"` // report-only limits the dispatch reached; nothing is cut off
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
	cap := max(1, e.Concurrency)
	if e.Concurrency <= 0 {
		cap = 5
		if e.Pool != nil {
			cap = e.Pool.Leaf.EffectiveMaxWorkers(5)
		}
	}
	bounded := &BoundedExecutor{Executor: exec, Concurrency: cap}
	configured := *e
	configured.Concurrency = cap
	if configured.Logger == nil {
		configured.Logger = logx.Default().Component("workflow")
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
	if onDelta != nil {
		if sse, ok := c.exec.(subagents.StreamStepExecutor); ok {
			comp, err = sse.RunStepStream(ctx, spec, func(msg subagents.StreamMsg) {
				if msg.Kind == subagents.StreamText && msg.Text != "" {
					onDelta(msg.Text)
				}
			})
		} else {
			comp, err = c.exec.RunStep(ctx, spec)
		}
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
	inputs := maps.Clone(vars)
	if inputs == nil {
		inputs = Vars{}
	}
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

type stageDone struct {
	idx int
	rep StageReport
}

func (r *execution) run(ctx context.Context) (RunReport, error) {
	started := time.Now()
	if len(r.doc.Stages) == 1 {
		return r.runSingleStage(ctx, started, r.doc.Stages[0])
	}
	out := RunReport{Name: r.doc.Name, Status: status.WorkPassed, Outputs: map[string]any{}, Stages: make([]StageReport, len(r.doc.Stages))}
	deps, err := stageDependencies(r.doc.Stages)
	if err != nil {
		return out, err
	}
	remaining := make(map[string]bool, len(r.doc.Stages))
	for _, st := range r.doc.Stages {
		remaining[st.Key] = true
	}
	earlyExit, failedFast, failedStage := r.runReadyQueue(ctx, deps, remaining, &out)
	for i, stage := range r.doc.Stages {
		if remaining[stage.Key] {
			switch {
			case failedFast:
				out.Stages[i] = StageReport{
					Key:    stage.Key,
					Status: status.WorkSkipped,
					NotRun: true,
					Error:  fmt.Sprintf("skipped after stage %s failed", failedStage),
				}
			case earlyExit:
				out.Stages[i] = StageReport{Key: stage.Key, Status: status.WorkSkipped}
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
		return out, err
	}
	rep := r.runStage(ctx, st)
	if errors.Is(rep.Cause, ErrEarlyExit) {
		rep.Status, rep.Error, rep.NotRun = status.WorkPassed, "", false
	}
	failedFast := r.parallelPolicy() == ParallelFailFast && isHardStageFailure(rep)
	out.Stages[0] = rep
	r.reports[rep.Key] = rep
	if rep.Placeholder != "" {
		out.Outputs[rep.Key] = map[string]any{"placeholder": rep.Placeholder, "not_run": true}
	}
	if rep.Status == status.WorkPassed && !rep.NotRun {
		out.Outputs[rep.Key], r.scope[rep.Key] = rep.Output, rep.Output
	}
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
			return fmt.Errorf("unknown held stage %q", target)
		}
	}
	if len(st.Needs) > 0 || len(refs) > 0 || len(st.Holds) > 0 {
		return errors.New("workflow has unknown dependencies or a stage cycle")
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
	ctx context.Context, deps map[string][]string, remaining map[string]bool, out *RunReport,
) (earlyExit bool, failedFast bool, failedStage string) {
	runCtx, cancelBranch := context.WithCancelCause(ctx)
	defer cancelBranch(nil)
	inFlight := make(map[string]bool, len(r.doc.Stages))
	critDepth := computeCriticalDepths(deps)
	var doneCh chan stageDone
	ready := make([]int, 0, len(r.doc.Stages))
	limit := max(1, r.engine.Concurrency)
	for len(remaining) > 0 {
		if !earlyExit && !failedFast && runCtx.Err() == nil {
			ready = orderReadyByDepth(runnable(ready[:0], r.doc.Stages, deps, remaining, inFlight, r.reports), r.doc.Stages, critDepth, limit-len(inFlight))
			if len(inFlight) == 0 && len(ready) == 1 {
				idx := ready[0]
				rep := r.runStage(runCtx, r.doc.Stages[idx])
				earlyExit, failedFast, failedStage = r.settleStage(
					out, idx, rep, remaining, earlyExit, failedFast, failedStage, cancelBranch,
				)
				continue
			}
			for _, idx := range ready {
				if len(inFlight) >= limit {
					break
				}
				if doneCh == nil {
					doneCh = make(chan stageDone, max(1, len(r.doc.Stages)))
				}
				st := r.doc.Stages[idx]
				inFlight[st.Key] = true
				snap := r.snapshotForStage()
				go func(i int, stage skilldoc.Stage, view *execution) {
					doneCh <- stageDone{idx: i, rep: view.runStage(runCtx, stage)}
				}(idx, st, snap)
			}
		}
		if len(inFlight) == 0 {
			break
		}
		ev := <-doneCh
		delete(inFlight, ev.rep.Key)
		earlyExit, failedFast, failedStage = r.settleStage(
			out, ev.idx, ev.rep, remaining, earlyExit, failedFast, failedStage, cancelBranch,
		)
	}
	return earlyExit, failedFast, failedStage
}

func (r *execution) settleStage(
	out *RunReport, idx int, rep StageReport, remaining map[string]bool,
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
	r.recordStage(out, idx, rep, remaining)
	return earlyExit, failedFast, failedStage
}

func isHardStageFailure(rep StageReport) bool {
	if rep.Placeholder != "" || rep.Status == status.WorkPassed || rep.Status == status.WorkSkipped || rep.Status == status.WorkBlocked {
		return false
	}
	return true
}

func (r *execution) snapshotForStage() *execution {
	cp := *r
	cp.scope = maps.Clone(r.scope)
	cp.reports = maps.Clone(r.reports)
	return &cp
}

func (r *execution) recordStage(out *RunReport, idx int, result StageReport, remaining map[string]bool) {
	out.Stages[idx] = result
	r.reports[result.Key] = result
	if result.Placeholder != "" {
		out.Outputs[result.Key] = map[string]any{"placeholder": result.Placeholder, "not_run": true}
	}
	delete(remaining, result.Key)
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
		result = r.invoke(sctx, st)
		if attempt >= retries || retryFinished(result, sctx) || !r.cooldown(sctx, st.Key, attempt) {
			break
		}
	}
	result = applyPlaceholder(st, result, sctx, r.parallelPolicy())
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
	ctx = WithNesting(ctx, append(slices.Clone(r.path), st.Key), r.depth)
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

func stageDependencies(stages []skilldoc.Stage) (map[string][]string, error) {
	deps := map[string][]string{}
	for _, st := range stages {
		if _, ok := deps[st.Key]; ok || !ids.StageKey(st.Key).IsValid() || st.Key == "inputs" {
			return nil, fmt.Errorf("invalid or duplicate stage %q", st.Key)
		}
		if err := stagePolicy(st); err != nil {
			return nil, err
		}
		deps[st.Key] = append([]string(nil), st.Needs...)
	}
	for _, st := range stages {
		refs, err := stageRefs(st)
		if err != nil {
			return nil, err
		}
		deps[st.Key] = append(deps[st.Key], refs...)
		for _, target := range st.Holds {
			if _, ok := deps[target]; !ok {
				return nil, fmt.Errorf("unknown held stage %q", target)
			}
			deps[target] = append(deps[target], st.Key)
		}
	}
	return deps, validateStageDAG(deps)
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
	refs := []string{st.Over}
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

func validateStageDAG(deps map[string][]string) error {
	done := map[string]bool{}
	for len(done) < len(deps) {
		changed := false
		for key, parents := range deps {
			if done[key] {
				continue
			}
			ready := true
			for _, parent := range parents {
				if !done[parent] {
					ready = false
				}
			}
			if ready {
				done[key], changed = true, true
			}
		}
		if !changed {
			return errors.New("workflow has unknown dependencies or a stage cycle")
		}
	}
	return nil
}

func orderReadyByDepth(ready []int, stages []skilldoc.Stage, critDepth map[string]int, free int) []int {
	if len(ready) > 1 && len(ready) > free {
		slices.SortStableFunc(ready, func(a, b int) int {
			return cmp.Compare(critDepth[stages[b].Key], critDepth[stages[a].Key])
		})
	}
	return ready
}

func runnable(
	dst []int, stages []skilldoc.Stage, deps map[string][]string, remaining, inFlight map[string]bool, reports map[string]StageReport,
) []int {
	out := dst
	for i, st := range stages {
		if !remaining[st.Key] || inFlight[st.Key] {
			continue
		}
		ready := true
		for _, dep := range deps[st.Key] {
			if remaining[dep] || reports[dep].Status == status.WorkBlocked {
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
	retryBackoff    = 2 * time.Second // first pause between tries of one stage; doubles up to retryCap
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
	d = d/2 + rand.N(d/2+1) // jitter spreads simultaneous slices apart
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

// computeCriticalDepths returns each node's longest downstream chain length (1 for sinks) on an acyclic graph.
func computeCriticalDepths(deps map[string][]string) map[string]int {
	children := make(map[string][]string, len(deps))
	for node, parents := range deps {
		for _, p := range parents {
			children[p] = append(children[p], node)
		}
	}
	depths := make(map[string]int, len(deps))
	var visit func(string) int
	visit = func(node string) int {
		if d, ok := depths[node]; ok {
			return d
		}
		best := 1
		for _, ch := range children[node] {
			if cand := 1 + visit(ch); cand > best {
				best = cand
			}
		}
		depths[node] = best
		return best
	}
	for node := range deps {
		visit(node)
	}
	return depths
}
