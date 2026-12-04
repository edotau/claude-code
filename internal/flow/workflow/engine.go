// Package workflow executes typed skill stages through an injected executor, never through dispatch imports.
package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/order"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// Executor is a composable launch boundary, shared with the order scheduler.
type Executor = order.StepExecutor

// Vars is a workflow input map; stage outputs live in a separate scope and never mutate the caller's map.
type Vars map[string]any

// Handler runs a registered builtin or explicit gate; an unanswered gate returns ErrWaiting.
type Handler func(context.Context, skilldoc.Stage, Vars) (any, error)

var ErrWaiting = errors.New("workflow: explicit decision is waiting for its owner")

// Engine dependencies are explicit. PostOrder computes directory hooks; Load resolves includes.
type Engine struct {
	Base        subagents.LaunchSpec
	Concurrency int
	Memory      memo.Store
	OnEvent     func(StreamEvent)
	Resolve     func(context.Context, route.Overlay) (route.Resolved, error)
	Load        func(context.Context, string) (*skilldoc.Doc, error)
	Builtins    map[string]Handler
	Gate        Handler
	PostOrder   func(context.Context, skilldoc.Stage, Vars) ([]Slice, error)
	Check       func(context.Context, skilldoc.Stage, any) ([]subagents.Check, error)
	Template    func(context.Context, skilldoc.Stage, Vars) (string, error)
}

// StageReport preserves every fan-out member and every not-run placeholder in declaration order.
type StageReport struct {
	Key         string                `json:"key"`
	Status      status.WorkStatus     `json:"status"`
	DurationMS  float64               `json:"duration_ms,omitempty"`
	Output      any                   `json:"output,omitempty"`
	Completion  *subagents.Completion `json:"completion,omitempty"`
	Checks      []subagents.Check     `json:"checks,omitempty"`
	Workers     []StageReport         `json:"workers,omitempty"`
	Included    *RunReport            `json:"included,omitempty"`
	NotRun      bool                  `json:"not_run,omitempty"`
	Placeholder string                `json:"placeholder,omitempty"`
	Error       string                `json:"error,omitempty"`
}

// RunReport distinguishes a completed workflow with placeholders from a fully judged success.
type RunReport struct {
	Name       string            `json:"name"`
	Status     status.WorkStatus `json:"status"`
	DurationMS float64           `json:"duration_ms,omitempty"`
	Stages     []StageReport     `json:"stages"`
	Outputs    map[string]any    `json:"outputs"`
}

type execution struct {
	engine  *Engine
	doc     *skilldoc.Doc
	exec    Executor
	base    subagents.LaunchSpec
	root    string
	inputs  Vars
	scope   skilldoc.MapScope
	stack   map[string]bool
	reports map[string]StageReport
}

// Run is the minimal entry point. Use Engine.Run to supply route resolution, builtins, gates or include loading.
func Run(ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor) (RunReport, error) {
	return (&Engine{}).Run(ctx, doc, vars, exec)
}

type noAgentExecutor struct{}

func (noAgentExecutor) RunStep(_ context.Context, _ subagents.LaunchSpec) (subagents.Completion, error) {
	return subagents.Completion{}, errors.New("workflow: agent stage requires an executor")
}

// Run applies input defaults and a shared dispatch bound; stage handlers must be safe for parallel calls.
func (e *Engine) Run(ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor) (RunReport, error) {
	if doc == nil {
		return RunReport{}, errors.New("workflow: document required")
	}
	if exec == nil {
		exec = noAgentExecutor{}
	}
	base := e.Base
	if spec, ok := vars["launch"].(subagents.LaunchSpec); ok {
		base = spec
	}
	if base.Workdir == "" {
		base.Workdir, _ = vars["workdir"].(string)
	}
	cap := e.Concurrency
	if cap <= 0 {
		cap = 5
	}
	bounded := &order.BoundedExecutor{Executor: exec, Concurrency: cap}
	configured := *e
	configured.Concurrency = cap
	if configured.Memory != nil {
		ctx = WithMemory(ctx, configured.Memory)
	}
	return configured.runDoc(ctx, doc, vars, base, bounded, map[string]bool{})
}

func (e *Engine) runDoc(ctx context.Context, doc *skilldoc.Doc, vars Vars, base subagents.LaunchSpec, exec Executor, stack map[string]bool) (RunReport, error) {
	id, err := documentID(doc)
	if err != nil {
		return RunReport{}, err
	}
	if stack[id] {
		return RunReport{}, fmt.Errorf("workflow include cycle at %s", id)
	}
	stack = maps.Clone(stack)
	stack[id] = true
	inputs, err := workflowInputs(doc, vars)
	if err != nil {
		return RunReport{}, err
	}
	rt := &execution{engine: e, doc: doc, base: base, exec: exec, inputs: inputs, stack: stack,
		scope: skilldoc.MapScope{"inputs": map[string]any(inputs)}, reports: map[string]StageReport{}, root: base.Workdir}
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

func (r *execution) run(ctx context.Context) (RunReport, error) {
	started := time.Now()
	out := RunReport{Name: r.doc.Name, Status: status.WorkPassed, Outputs: map[string]any{}, Stages: make([]StageReport, len(r.doc.Stages))}
	deps, err := stageDependencies(r.doc.Stages)
	if err != nil {
		return out, err
	}
	remaining := map[string]bool{}
	for _, st := range r.doc.Stages {
		remaining[st.Key] = true
	}
	for len(remaining) > 0 {
		ready := runnable(r.doc.Stages, deps, remaining, out.Stages)
		if len(ready) == 0 {
			break
		}
		results, _ := parallel.Map(context.WithoutCancel(ctx), max(1, r.engine.Concurrency), ready, func(_ context.Context, i int) (StageReport, error) {
			return r.runStage(ctx, r.doc.Stages[i]), nil
		})
		r.collect(&out, ready, results, remaining)
	}
	for i, stage := range r.doc.Stages {
		if remaining[stage.Key] {
			out.Stages[i] = StageReport{Key: stage.Key, Status: status.WorkBlocked}
		}
	}
	out.Status, err = reportStatus(out.Stages)
	if ctx.Err() != nil {
		out.Status, err = status.WorkCanceled, errors.Join(err, ctx.Err())
	}
	out.DurationMS = float64(time.Since(started)) / float64(time.Millisecond)
	return out, err
}

func (r *execution) collect(out *RunReport, ready []int, results []StageReport, remaining map[string]bool) {
	for n, result := range results {
		out.Stages[ready[n]] = result
		r.reports[result.Key] = result
		if result.Placeholder != "" {
			out.Outputs[result.Key] = map[string]any{"placeholder": result.Placeholder, "not_run": true}
		}
		delete(remaining, result.Key)
		if result.Status == status.WorkPassed && !result.NotRun {
			out.Outputs[result.Key], r.scope[result.Key] = result.Output, result.Output
		}
	}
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
	r.emit(StreamEvent{Kind: EventStageStart, Stage: st.Key})
	var result StageReport
	for attempt := 0; attempt <= stageRetries(st); attempt++ {
		result = r.invoke(ctx, st)
		if retryFinished(result, ctx) {
			break
		}
	}
	result = applyPlaceholder(st, result, ctx)
	elapsed := float64(time.Since(started)) / float64(time.Millisecond)
	result.DurationMS = elapsed
	r.emit(StreamEvent{
		Kind:      EventStageComplete,
		Stage:     st.Key,
		Status:    result.Status,
		ElapsedMS: elapsed,
		Output:    result.Output,
		Error:     result.Error,
	})
	return result
}

func stageRetries(st skilldoc.Stage) int {
	if st.Kind == skilldoc.StageFanOut || st.Order == "post_order" {
		return 0
	}
	return max(0, st.OnFail.Retry)
}

func retryFinished(result StageReport, ctx context.Context) bool {
	return result.Status == status.WorkPassed || result.Status == status.WorkBlocked || ctx.Err() != nil || schemaFailed(result)
}

func (r *execution) shouldRun(st skilldoc.Stage) (bool, error) {
	if st.When != "" {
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
		return r.handler(ctx, st, r.engine.Builtins[st.Use])
	case st.Kind == skilldoc.StageGate:
		if r.engine.Gate == nil {
			return StageReport{Key: st.Key, Status: status.WorkBlocked, Error: ErrWaiting.Error()}
		}
		return r.handler(ctx, st, r.engine.Gate)
	}
	return failedStage(st.Key, fmt.Errorf("unknown stage kind %q", st.Kind), false)
}

func (r *execution) handler(ctx context.Context, st skilldoc.Stage, fn Handler) StageReport {
	if fn == nil {
		return failedStage(st.Key, fmt.Errorf("no builtin %q registered", st.Use), true)
	}
	input, err := r.stageInput(st)
	if err != nil {
		return failedStage(st.Key, err, false)
	}
	if err := validateSchema(r.doc.Dir, st.Input, map[string]any(input)); err != nil {
		return failedStage(st.Key, err, false)
	}
	output, err := fn(ctx, st, input)
	if errors.Is(err, ErrWaiting) {
		return StageReport{Key: st.Key, Status: status.WorkBlocked, Error: err.Error()}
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
	return StageReport{Key: key, Status: state, NotRun: notRun, Error: err.Error()}
}

func reportStatus(stages []StageReport) (status.WorkStatus, error) {
	result := status.WorkPassed
	var errs []error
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
		if st.Error != "" {
			errs = append(errs, fmt.Errorf("stage %s: %s", st.Key, st.Error))
		}
	}
	return result, errors.Join(errs...)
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
	if st.When != "" {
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

func runnable(stages []skilldoc.Stage, deps map[string][]string, remaining map[string]bool, reports []StageReport) []int {
	settled := map[string]StageReport{}
	for _, report := range reports {
		settled[report.Key] = report
	}
	var out []int
	for i, st := range stages {
		if !remaining[st.Key] {
			continue
		}
		ready := true
		for _, dep := range deps[st.Key] {
			report := settled[dep]
			if remaining[dep] || report.Status == status.WorkBlocked {
				ready = false
			}
		}
		if ready {
			out = append(out, i)
		}
	}
	return out
}
