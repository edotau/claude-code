package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/workflow/pattern"
)

// SubWorkflowOptions adapts typed Go input/output values to a declarative skilldoc workflow.
type SubWorkflowOptions[In, Out any] struct {
	// Name overrides the path segment used in nesting paths and traces; defaults to doc.Name.
	Name string
	// MaxDepth caps nested workflow recursion through AsStep; falls back to Engine.MaxDepth then DefaultMaxDepth.
	MaxDepth int
	// OnEvent receives live StreamEvents from the subworkflow in addition to Engine.OnEvent and any parent ctx emitter.
	OnEvent func(StreamEvent)
	// ToVars converts typed In to workflow Vars; nil JSON-marshals In into a map[string]any.
	ToVars func(In) (Vars, error)
	// FromReport extracts typed Out from RunReport; nil JSON-decodes report.Outputs into Out.
	FromReport func(RunReport) (Out, error)
}

type subWorkflowStep[In, Out any] struct {
	eng  *Engine
	doc  *skilldoc.Doc
	exec Executor
	opts SubWorkflowOptions[In, Out]
	spec subagents.Brief
}

// AsStep wraps a declarative workflow Engine + Doc as a strongly typed pattern.Step[In, Out] so workflows compose
// directly inside pattern.Chain, pattern.Loop, pattern.FanOut, pattern.Waves, and pattern.Tournament.
func AsStep[In, Out any](eng *Engine, doc *skilldoc.Doc, exec Executor, opts SubWorkflowOptions[In, Out]) (pattern.Step[In, Out], error) {
	if doc == nil {
		return nil, errors.New("workflow: AsStep requires a non-nil document")
	}
	if eng == nil {
		eng = &Engine{}
	}
	return &subWorkflowStep[In, Out]{
		eng: eng, doc: doc, exec: exec, opts: opts, spec: docBriefSpec(doc),
	}, nil
}

// Spec exposes the workflow's aggregate ReadOnly/Owns so pattern.FanOut and pattern.Waves can check overlap upfront.
func (s *subWorkflowStep[In, Out]) Spec() (subagents.Brief, bool) {
	out := s.spec
	out.Owns = slices.Clone(out.Owns)
	return out, true
}

// Run executes the wrapped workflow, propagating depth, path, trace, and live stream events across the step boundary.
func (s *subWorkflowStep[In, Out]) Run(ctx context.Context, b pattern.Brief[In]) (pattern.Result[Out], error) {
	stepName := s.stepName()
	parentPath, parentDepth := NestingFromContext(ctx)
	nextDepth := parentDepth + 1
	nextPath := append(slices.Clone(parentPath), stepName)
	if limit := s.maxDepth(); nextDepth > limit {
		subErr := &SubWorkflowError{
			Path:  nextPath,
			Stage: stepName,
			Depth: nextDepth,
			Err:   fmt.Errorf("max workflow depth %d exceeded", limit),
		}
		return pattern.Result[Out]{
			Status: status.ResultFailed,
			Err:    &subagents.DispatchError{Kind: status.ErrFatal, Message: subErr.Error()},
		}, nil
	}
	vars, err := s.toVars(b.Input)
	if err != nil {
		return pattern.Result[Out]{Status: status.ResultFailed}, fmt.Errorf("workflow: encode subworkflow input: %w", err)
	}
	eng, subCtx := s.prepareRun(ctx, b.Brief, stepName, nextPath, nextDepth)
	rep, err := eng.runNested(subCtx, s.doc, vars, s.exec, nextPath, nextDepth)
	res := pattern.Result[Out]{Status: mapWorkStatus(rep.Status), Done: rep.Status == status.WorkPassed}
	if err != nil || rep.Status == status.WorkFailed || rep.Status == status.WorkCanceled {
		res.Status = status.ResultFailed
		msg := firstStageError(rep, err)
		res.Err = &subagents.DispatchError{Kind: status.ErrFatal, Message: msg}
		return res, nil
	}
	out, decErr := s.fromReport(rep)
	if decErr != nil {
		res.Status = status.ResultFailed
		res.Err = &subagents.DispatchError{Kind: status.ErrSchema, Message: decErr.Error()}
		return res, nil
	}
	res.Output = out
	return res, nil
}

func (s *subWorkflowStep[In, Out]) stepName() string {
	if name := strings.TrimSpace(s.opts.Name); name != "" {
		return name
	}
	if name := strings.TrimSpace(s.doc.Name); name != "" {
		return name
	}
	return "subworkflow"
}

func (s *subWorkflowStep[In, Out]) maxDepth() int {
	if s.opts.MaxDepth > 0 {
		return s.opts.MaxDepth
	}
	if s.eng.MaxDepth > 0 {
		return s.eng.MaxDepth
	}
	return DefaultMaxDepth
}

func (s *subWorkflowStep[In, Out]) prepareRun(
	ctx context.Context, brief subagents.Brief, stepName string, path []string, depth int,
) (Engine, context.Context) {
	eng := *s.eng
	if trace, ok := TraceFromContext(ctx); ok && eng.Base.Trace.Run == "" {
		eng.Base.Trace = childTrace(trace, stepName)
	}
	if brief.ID != "" && eng.Base.Trace.Parent == "" {
		eng.Base.Trace.Parent = brief.ID
	}
	if brief.Role != "" && eng.Base.Role == "" {
		eng.Base.Role = brief.Role
	}
	if brief.Budget != (meter.BudgetSpec{}) && eng.Base.Budget == (meter.BudgetSpec{}) {
		eng.Base.Budget = brief.Budget
	}
	if merged := chainEventEmitters(path, depth, s.eng.OnEvent, s.opts.OnEvent, EventEmitterFromContext(ctx)); merged != nil {
		eng.OnEvent = merged
	}
	subCtx := WithNesting(ctx, path, depth)
	subCtx = WithTrace(subCtx, eng.Base.Trace)
	return eng, subCtx
}

func chainEventEmitters(path []string, depth int, sinks ...func(StreamEvent)) func(StreamEvent) {
	var active []func(StreamEvent)
	for _, fn := range sinks {
		if fn != nil {
			active = append(active, fn)
		}
	}
	if len(active) == 0 {
		return nil
	}
	return func(ev StreamEvent) {
		if len(ev.Path) == 0 && len(path) > 0 {
			ev.Path = slices.Clone(path)
		}
		if ev.Depth == 0 && depth > 0 {
			ev.Depth = depth
		}
		for _, fn := range active {
			fn(ev)
		}
	}
}

func (s *subWorkflowStep[In, Out]) toVars(in In) (Vars, error) {
	if s.opts.ToVars != nil {
		return s.opts.ToVars(in)
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	vars := Vars{}
	if err := json.Unmarshal(raw, &vars); err != nil {
		return Vars{"input": in}, nil
	}
	return vars, nil
}

func (s *subWorkflowStep[In, Out]) fromReport(rep RunReport) (Out, error) {
	if s.opts.FromReport != nil {
		return s.opts.FromReport(rep)
	}
	var out Out
	raw, err := json.Marshal(rep.Outputs)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("decode subworkflow outputs: %w", err)
	}
	return out, nil
}

func docBriefSpec(doc *skilldoc.Doc) subagents.Brief {
	b := subagents.Brief{Schema: subagents.BriefSchema, Goal: doc.Name, ReadOnly: true}
	for _, st := range doc.Stages {
		if st.ReadOnly && len(st.Owns) == 0 {
			continue
		}
		if len(st.Owns) > 0 || !st.ReadOnly {
			b.ReadOnly = false
			for _, p := range st.Owns {
				if !slices.Contains(b.Owns, p) {
					b.Owns = append(b.Owns, p)
				}
			}
		}
	}
	return b
}

func mapWorkStatus(st status.WorkStatus) status.ResultStatus {
	switch st {
	case status.WorkPassed:
		return status.ResultOK
	case status.WorkBlocked:
		return status.ResultPartial
	default:
		return status.ResultFailed
	}
}

func firstStageError(rep RunReport, err error) string {
	for _, st := range rep.Stages {
		if st.Error != "" {
			return st.Key + ": " + st.Error
		}
	}
	if err != nil {
		return err.Error()
	}
	return "workflow failed"
}

// SubWorkflowStats reports execution metrics and hierarchical coordinates of a SubWorkflow[S].
type SubWorkflowStats struct {
	Name           string        `json:"name"`
	Path           string        `json:"path"`
	Depth          int           `json:"depth"`
	MaxDepth       int           `json:"max_depth"`
	ExecutionCount int64         `json:"execution_count"`
	TotalDuration  time.Duration `json:"total_duration"`
	AvgDuration    time.Duration `json:"avg_duration"`
}

// SubWorkflowOption customizes a SubWorkflow[S] wrapper.
type SubWorkflowOption[S any] func(*SubWorkflow[S])

// WithSubWorkflowMaxDepth sets the recursion limit for nested SubWorkflow calls (default DefaultMaxDepth).
func WithSubWorkflowMaxDepth[S any](depth int) SubWorkflowOption[S] {
	return func(sw *SubWorkflow[S]) {
		if depth > 0 {
			sw.maxDepth = depth
		}
	}
}

// WithSubWorkflowTimeout bounds a single SubWorkflow Dispatch call.
func WithSubWorkflowTimeout[S any](d time.Duration) SubWorkflowOption[S] {
	return func(sw *SubWorkflow[S]) { sw.timeout = d }
}

// WithSubWorkflowParentPath prefixes the hierarchical nesting path when ctx carries no parent path.
func WithSubWorkflowParentPath[S any](path string) SubWorkflowOption[S] {
	return func(sw *SubWorkflow[S]) { sw.parentPath = strings.TrimSpace(path) }
}

// WithSubWorkflowOnEvent attaches a stream event observer that receives enriched events from the wrapped workflow.
func WithSubWorkflowOnEvent[S any](fn func(StreamEvent)) SubWorkflowOption[S] {
	return func(sw *SubWorkflow[S]) { sw.onEvent = fn }
}

// SubWorkflow wraps any Workflow[S] as a composable, depth-guarded, stats-tracking unit implementing both
// Workflow[S] and pattern.Step[S, S].
type SubWorkflow[S any] struct {
	name       string
	inner      Workflow[S]
	parentPath string
	maxDepth   int
	timeout    time.Duration
	onEvent    func(StreamEvent)

	mu            sync.RWMutex
	lastDepth     int
	lastPath      string
	execCount     int64
	totalDuration time.Duration
}

// NewSubWorkflow wraps inner with nesting depth guards, path/event enrichment, timeout, and execution stats.
func NewSubWorkflow[S any](name string, inner Workflow[S], opts ...SubWorkflowOption[S]) *SubWorkflow[S] {
	innerName := ""
	if inner != nil {
		innerName = inner.Name()
	}
	sw := &SubWorkflow[S]{
		name:     cmp.Or(strings.TrimSpace(name), innerName, "subworkflow"),
		inner:    inner,
		maxDepth: DefaultMaxDepth,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(sw)
		}
	}
	return sw
}

// NewSequentialSubWorkflow creates an in-process sequential workflow wrapped as a reusable SubWorkflow[S].
func NewSequentialSubWorkflow[S any](name string, steps ...SequentialStep[S]) *SubWorkflow[S] {
	return NewSubWorkflow(name, NewSequentialOrchestrator(name, steps...))
}

// NewParallelSubWorkflow creates a parallel workflow (single jobs or sequential lanes) wrapped as a SubWorkflow[S].
func NewParallelSubWorkflow[S any](name string, cfg ParallelConfig[S], branches ...ParallelBranch[S]) *SubWorkflow[S] {
	return NewSubWorkflow(name, NewParallelOrchestrator(name, cfg, branches...))
}

// NewLoopSubWorkflow creates a bounded loop workflow wrapped as a reusable SubWorkflow[S].
func NewLoopSubWorkflow[S any](name string, maxIter int, body Workflow[S], hooks LoopHooks[S]) *SubWorkflow[S] {
	return NewSubWorkflow(name, NewLoopWorkflow(name, maxIter, body, hooks))
}

// Name returns the subworkflow's identifier, implementing Workflow[S].
func (sw *SubWorkflow[S]) Name() string { return sw.name }

// Inner exposes the wrapped Workflow[S] for introspection.
func (sw *SubWorkflow[S]) Inner() Workflow[S] { return sw.inner }

// Stats returns thread-safe execution counts, duration averages, and latest nesting coordinates.
func (sw *SubWorkflow[S]) Stats() SubWorkflowStats {
	sw.mu.RLock()
	defer sw.mu.RUnlock()
	var avg time.Duration
	if sw.execCount > 0 {
		avg = sw.totalDuration / time.Duration(sw.execCount)
	}
	path := sw.lastPath
	if path == "" {
		path = sw.defaultPath()
	}
	return SubWorkflowStats{
		Name:           sw.name,
		Path:           path,
		Depth:          sw.lastDepth,
		MaxDepth:       sw.maxDepth,
		ExecutionCount: sw.execCount,
		TotalDuration:  sw.totalDuration,
		AvgDuration:    avg,
	}
}

func (sw *SubWorkflow[S]) defaultPath() string {
	if sw.parentPath == "" {
		return sw.name
	}
	return sw.parentPath + "/" + sw.name
}

// Dispatch executes the wrapped workflow with nesting depth enforcement, timeout, and enriched event propagation.
func (sw *SubWorkflow[S]) Dispatch(ctx context.Context, state S) (S, error) {
	if sw.inner == nil {
		return state, fmt.Errorf("subworkflow %q: inner workflow is nil", sw.name)
	}
	nextPath, nextDepth := sw.nextNesting(ctx)
	if nextDepth > sw.maxDepth {
		return state, &SubWorkflowError{
			Path:  nextPath,
			Stage: sw.name,
			Depth: nextDepth,
			Err:   fmt.Errorf("max workflow depth %d exceeded", sw.maxDepth),
		}
	}
	runCtx := WithNesting(ctx, nextPath, nextDepth)
	if merged := chainEventEmitters(nextPath, nextDepth, sw.onEvent, EventEmitterFromContext(ctx)); merged != nil {
		runCtx = WithEventEmitter(runCtx, merged)
	}
	if sw.timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(runCtx, sw.timeout)
		defer cancel()
	}
	started := time.Now()
	out, err := sw.inner.Dispatch(runCtx, state)
	sw.recordStats(strings.Join(nextPath, "/"), nextDepth, time.Since(started))
	return out, err
}

func (sw *SubWorkflow[S]) nextNesting(ctx context.Context) ([]string, int) {
	parentPath, parentDepth := NestingFromContext(ctx)
	if len(parentPath) == 0 && sw.parentPath != "" {
		parentPath = strings.Split(sw.parentPath, "/")
	}
	return append(slices.Clone(parentPath), sw.name), parentDepth + 1
}

func (sw *SubWorkflow[S]) recordStats(path string, depth int, dur time.Duration) {
	sw.mu.Lock()
	sw.execCount++
	sw.totalDuration += dur
	sw.lastPath = path
	sw.lastDepth = depth
	sw.mu.Unlock()
}

// Run satisfies pattern.Step[S, S] so any SubWorkflow[S] composes directly inside internal/workflow/pattern.
func (sw *SubWorkflow[S]) Run(ctx context.Context, b pattern.Brief[S]) (pattern.Result[S], error) {
	out, err := sw.Dispatch(ctx, b.Input)
	if err != nil {
		return pattern.Result[S]{
			Output: out,
			Status: status.ResultFailed,
			Err:    &subagents.DispatchError{Kind: status.ErrFatal, Message: err.Error()},
		}, nil
	}
	return pattern.Result[S]{Output: out, Status: status.ResultOK, Done: true}, nil
}
