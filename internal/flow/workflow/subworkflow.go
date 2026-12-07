package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/pattern"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// SubWorkflowOptions adapts typed Go input/output values to a declarative skilldoc workflow.
type SubWorkflowOptions[In, Out any] struct {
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

// Run executes the wrapped workflow and maps its RunReport into a typed pattern.Result[Out].
func (s *subWorkflowStep[In, Out]) Run(ctx context.Context, b pattern.Brief[In]) (pattern.Result[Out], error) {
	vars, err := s.toVars(b.Input)
	if err != nil {
		return pattern.Result[Out]{Status: status.ResultFailed}, fmt.Errorf("workflow: encode subworkflow input: %w", err)
	}
	rep, err := s.eng.Run(ctx, s.doc, vars, s.exec)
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
