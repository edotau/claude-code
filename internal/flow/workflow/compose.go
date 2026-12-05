package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// ParallelPolicy controls whether a parallel workflow fails on any member error or keeps partial results.
type ParallelPolicy string

const (
	ParallelAllMustPass ParallelPolicy = "all"
	ParallelFailFast    ParallelPolicy = "fail_fast"
	ParallelBestEffort  ParallelPolicy = "best_effort"
)

// Step describes one Go-authored stage for Sequential, Parallel, or DAG builders.
type Step struct {
	Key        string
	Kind       skilldoc.StageKind
	Use        string
	Include    string
	Prose      string
	ReadOnly   bool
	Route      route.Overlay
	Timeout    time.Duration
	AutoMemory bool
	Handler    Handler
	Needs      []string
	When       string
	InputFrom  map[string]string
	OnFail     skilldoc.OnFail
}

// SubWorkflowStep creates a declarative include step referencing another workflow document.
func SubWorkflowStep(key, includePath string, needs ...string) Step {
	return Step{Key: key, Include: includePath, Needs: slices.Clone(needs)}
}

// AgentStep creates a declarative agent stage with an inline prompt.
func AgentStep(key, prose string, needs ...string) Step {
	return Step{Key: key, Kind: skilldoc.StageAgent, Prose: prose, ReadOnly: true, Needs: slices.Clone(needs)}
}

// LoopCondition decides whether another iteration should run given the 1-based iteration count and last report.
type LoopCondition func(ctx context.Context, iteration int, last RunReport) (bool, error)

// LoopReport captures every iteration run by RunLoop and why the loop stopped.
type LoopReport struct {
	Iterations int         `json:"iterations"`
	Converged  bool        `json:"converged"`
	StopReason string      `json:"stop_reason,omitempty"`
	Last       RunReport   `json:"last"`
	History    []RunReport `json:"history"`
}

// Sequential builds a doc and handler map where each step depends on the previous step.
func Sequential(name string, steps ...Step) (*skilldoc.Doc, map[string]Handler) {
	chained := make([]Step, len(steps))
	copy(chained, steps)
	for i := 1; i < len(chained); i++ {
		chained[i].Needs = append(slices.Clone(chained[i].Needs), chained[i-1].Key)
	}
	return DAG(name, chained...)
}

// Parallel builds a doc and handler map whose steps run concurrently under policy.
func Parallel(name string, policy ParallelPolicy, steps ...Step) (*skilldoc.Doc, map[string]Handler) {
	items := make([]Step, len(steps))
	copy(items, steps)
	if policy == ParallelBestEffort {
		for i := range items {
			if items[i].OnFail.Then == "" {
				items[i].OnFail = skilldoc.OnFail{Then: "placeholder", Text: "partial"}
			}
		}
	}
	return DAG(name, items...)
}

// DAG builds a declarative skilldoc.Doc and matching handler map from Go-authored steps.
func DAG(name string, steps ...Step) (*skilldoc.Doc, map[string]Handler) {
	doc := &skilldoc.Doc{Name: name, Stages: make([]skilldoc.Stage, len(steps))}
	handlers := make(map[string]Handler, len(steps))
	for i, s := range steps {
		kind := s.Kind
		if kind == "" {
			kind = skilldoc.StageBuiltin
		}
		use := s.Use
		if use == "" && kind == skilldoc.StageBuiltin && s.Include == "" {
			use = s.Key
		}
		if s.Handler != nil && use != "" {
			handlers[use] = s.Handler
		}
		st := skilldoc.Stage{
			Key: s.Key, Kind: kind, Use: use, Include: s.Include, Prose: s.Prose,
			ReadOnly: s.ReadOnly, Route: s.Route, Timeout: s.Timeout, AutoMemory: s.AutoMemory,
			Needs: slices.Clone(s.Needs), When: s.When, InputFrom: maps.Clone(s.InputFrom), OnFail: s.OnFail,
		}
		if s.When != "" {
			if w, err := skilldoc.ParseWhen(s.When); err == nil {
				st.Cond = &w
			}
		}
		doc.Stages[i] = st
	}
	return doc, handlers
}

// RunLoop executes doc up to maxIter times until cond returns false, outputs["converged"] is true, or ctx cancels.
func (e *Engine) RunLoop(
	ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor, maxIter int, cond LoopCondition,
) (LoopReport, error) {
	if maxIter <= 0 {
		return LoopReport{}, errors.New("workflow: maxIter must be positive")
	}
	ctx = ensureLoopSession(ctx, vars)
	var out LoopReport
	cur := cloneVars(vars)
	for iter := 1; iter <= maxIter; iter++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		cur["iteration"] = iter
		rep, err := e.runLoopIteration(ctx, doc, cur, exec, iter)
		out.Iterations, out.Last = iter, rep
		out.History = append(out.History, rep)
		if err != nil {
			out.StopReason = "error"
			return out, fmt.Errorf("workflow loop iteration %d: %w", iter, err)
		}
		if rep.Status != status.WorkPassed {
			out.StopReason = "stage_failed"
			return out, nil
		}
		cur["prev"] = rep.Outputs
		if converged(rep.Outputs) {
			out.Converged, out.StopReason = true, "converged"
			return out, nil
		}
		if stop, reason, err := evalLoopCond(ctx, cond, iter, rep); err != nil {
			return out, err
		} else if stop {
			out.Converged, out.StopReason = reason != "no_progress", reason
			return out, nil
		}
	}
	out.StopReason = "max_iter"
	return out, nil
}

func ensureLoopSession(ctx context.Context, vars Vars) context.Context {
	if SessionFromContext(ctx) != "" {
		return ctx
	}
	sid, _ := vars["session_id"].(string)
	if sid == "" {
		sid = fmt.Sprintf("loop-%d", time.Now().UnixNano())
	}
	return WithSession(ctx, sid)
}

func (e *Engine) runLoopIteration(
	ctx context.Context, doc *skilldoc.Doc, cur Vars, exec Executor, iter int,
) (RunReport, error) {
	e.emitLoopEvent(doc, EventIterationStart, iter, "", 0, "")
	rep, err := e.Run(withIteration(ctx, iter), doc, cur, exec)
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	e.emitLoopEvent(doc, EventIterationComplete, iter, rep.Status, rep.DurationMS, errText)
	return rep, err
}

func (e *Engine) emitLoopEvent(
	doc *skilldoc.Doc, kind EventKind, iter int, st status.WorkStatus, elapsed float64, errText string,
) {
	if e.OnEvent == nil {
		return
	}
	name := ""
	if doc != nil {
		name = doc.Name
	}
	e.OnEvent(StreamEvent{
		Kind: kind, Workflow: name, Iteration: iter, Status: st,
		ElapsedMS: elapsed, Error: errText, At: time.Now().UTC(),
	})
}

func cloneVars(vars Vars) Vars {
	cur := maps.Clone(vars)
	if cur == nil {
		return Vars{}
	}
	return cur
}

func evalLoopCond(ctx context.Context, cond LoopCondition, iter int, rep RunReport) (bool, string, error) {
	if cond == nil {
		return false, "", nil
	}
	cont, err := cond(ctx, iter, rep)
	if errors.Is(err, ErrNoProgress) {
		return true, "no_progress", nil
	}
	if err != nil {
		return false, "", err
	}
	if !cont {
		return true, "until", nil
	}
	return false, "", nil
}

// ErrNoProgress signals that a loop round produced no new diff/patch progress and should stop early.
var ErrNoProgress = errors.New("workflow: loop made no progress between iterations")

// UntilWhen builds a LoopCondition that stops (returns false) as soon as expr evaluates true against round outputs.
func UntilWhen(expr string) (LoopCondition, error) {
	w, err := skilldoc.ParseWhen(expr)
	if err != nil {
		return nil, fmt.Errorf("workflow: parse --until %q: %w", expr, err)
	}
	return func(_ context.Context, _ int, last RunReport) (bool, error) {
		done, evalErr := w.Eval(skilldoc.MapScope(last.Outputs))
		if evalErr != nil {
			return false, evalErr
		}
		return !done, nil
	}, nil
}

// StopOnSamePatch stops a review-fix loop early with ErrNoProgress when two consecutive rounds see the same patch_id.
func StopOnSamePatch() LoopCondition {
	prevPatch := ""
	return func(_ context.Context, iter int, last RunReport) (bool, error) {
		patch := extractPatchID(last.Outputs)
		if iter > 1 && patch != "" && patch == prevPatch {
			return false, ErrNoProgress
		}
		prevPatch = patch
		return true, nil
	}
}

// CombineConditions runs conds in order, stopping as soon as any returns false or an error.
func CombineConditions(conds ...LoopCondition) LoopCondition {
	return func(ctx context.Context, iter int, last RunReport) (bool, error) {
		for _, c := range conds {
			if c == nil {
				continue
			}
			cont, err := c(ctx, iter, last)
			if err != nil || !cont {
				return cont, err
			}
		}
		return true, nil
	}
}

func extractPatchID(outputs map[string]any) string {
	for _, key := range []string{"review", "scope"} {
		if m, ok := outputs[key].(map[string]any); ok {
			if pid, ok := m["patch_id"].(string); ok && pid != "" {
				return pid
			}
		}
	}
	if pid, ok := outputs["patch_id"].(string); ok {
		return pid
	}
	return ""
}

func converged(outputs map[string]any) bool {
	if done, ok := outputs["converged"].(bool); ok && done {
		return true
	}
	for _, val := range outputs {
		if m, ok := val.(map[string]any); ok {
			if done, ok := m["converged"].(bool); ok && done {
				return true
			}
		}
	}
	return false
}
