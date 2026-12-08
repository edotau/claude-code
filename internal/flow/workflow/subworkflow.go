package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/pattern"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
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
