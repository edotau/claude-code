package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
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
	AgentType  string
	PoolRole   route.PoolRole
	ReadOnly   bool
	Route      route.Overlay
	Timeout    time.Duration
	AutoMemory bool
	Uses       []string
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

// LoopReport captures every iteration run by a doc-configured loop and why it stopped.
type LoopReport struct {
	Iterations int             `json:"iterations"`
	Exit       status.LoopExit `json:"exit"`
	History    []RunReport     `json:"history"`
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
	doc, handlers := DAG(name, items...)
	doc.Front.Parallel = string(policy)
	return doc, handlers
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
			AgentType: s.AgentType, PoolRole: s.PoolRole,
			ReadOnly: s.ReadOnly, Route: s.Route, Timeout: s.Timeout, AutoMemory: s.AutoMemory,
			Uses: slices.Clone(s.Uses), Needs: slices.Clone(s.Needs), When: s.When,
			InputFrom: maps.Clone(s.InputFrom), OnFail: s.OnFail,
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

func (e *Engine) runLoop(
	ctx context.Context, doc *skilldoc.Doc, vars Vars, base subagents.LaunchSpec,
	exec Executor, stack map[string]bool, path []string, depth int, schemas *schemaCache,
) (RunReport, error) {
	started := time.Now()
	lp := doc.Front.Loop
	untils, err := parseLoopUntils(lp.Until)
	if err != nil {
		return RunReport{Name: doc.Name, Status: status.WorkFailed, Loop: &LoopReport{Exit: status.LoopError}}, err
	}
	unchangedPath := splitRef(lp.Unchanged)
	var (
		history    []RunReport
		last       RunReport
		totalUsage meter.Usage
		totalSpend meter.Spend
		prevVal    any
		hasPrev    bool
		exit       = status.LoopMaxIter
		finalErr   error
	)
	for iter := 1; iter <= lp.MaxIter; iter++ {
		if ctx.Err() != nil {
			exit, finalErr = status.LoopCanceled, ctx.Err()
			break
		}
		inputs, err := loopRoundInputs(doc, vars, iter, last.Outputs)
		if err != nil {
			exit, finalErr = status.LoopError, err
			break
		}
		e.emitLoopEvent(doc, EventIterationStart, path, depth, iter, "", 0, "")
		rep, repErr := e.runPass(withIteration(ctx, iter), doc, inputs, base, exec, stack, path, depth, schemas)
		e.emitLoopEvent(doc, EventIterationComplete, path, depth, iter, rep.Status, rep.DurationMS, errString(repErr))
		history = append(history, rep)
		last = rep
		totalUsage = totalUsage.Add(rep.Usage)
		totalSpend = totalSpend.Add(rep.Spend)
		scope := roundScope(rep.Outputs, inputs)
		var stop bool
		exit, stop, finalErr = loopStop(ctx, rep, repErr, scope, untils, unchangedPath, &prevVal, &hasPrev)
		if stop {
			break
		}
	}
	return finalizeLoopReport(doc.Name, last, history, totalUsage, totalSpend, exit, started), finalErr
}

func parseLoopUntils(exprs []string) ([]skilldoc.When, error) {
	untils := make([]skilldoc.When, 0, len(exprs))
	for _, expr := range exprs {
		w, err := skilldoc.ParseWhen(expr)
		if err != nil {
			return nil, fmt.Errorf("workflow: parse loop.until %q: %w", expr, err)
		}
		untils = append(untils, w)
	}
	return untils, nil
}

func loopRoundInputs(doc *skilldoc.Doc, vars Vars, iter int, prev map[string]any) (Vars, error) {
	cur := cloneVars(vars)
	cur["iteration"] = iter
	if iter > 1 {
		cur["prev"] = prev
	}
	return workflowInputs(doc, cur)
}

func roundScope(outputs map[string]any, inputs Vars) skilldoc.MapScope {
	scope := maps.Clone(outputs)
	if scope == nil {
		scope = map[string]any{}
	}
	scope["inputs"] = map[string]any(inputs)
	return skilldoc.MapScope(scope)
}

func loopStop(
	ctx context.Context, rep RunReport, repErr error, scope skilldoc.MapScope,
	untils []skilldoc.When, unchangedPath []string, prevVal *any, hasPrev *bool,
) (status.LoopExit, bool, error) {
	if ctx.Err() != nil {
		return status.LoopCanceled, true, errors.Join(repErr, ctx.Err())
	}
	if rep.Status == status.WorkFailed || rep.Status == status.WorkBlocked || rep.Status == status.WorkStopped {
		return status.LoopStageFailed, true, repErr
	}
	if repErr != nil {
		return status.LoopError, true, repErr
	}
	for _, u := range untils {
		ok, err := u.Eval(scope)
		if err != nil {
			return status.LoopError, true, err
		}
		if ok {
			return status.LoopUntil, true, nil
		}
	}
	if len(unchangedPath) > 0 {
		val, found := scope.Lookup(unchangedPath)
		if found && *hasPrev && reflect.DeepEqual(val, *prevVal) {
			return status.LoopUnchanged, true, nil
		}
		*prevVal, *hasPrev = val, found
	}
	return status.LoopMaxIter, false, nil
}

func finalizeLoopReport(
	name string, last RunReport, history []RunReport,
	usage meter.Usage, spend meter.Spend, exit status.LoopExit, started time.Time,
) RunReport {
	if last.Name == "" {
		last.Name = name
	}
	switch exit {
	case status.LoopCanceled:
		last.Status = status.WorkCanceled
	case status.LoopError:
		last.Status = status.WorkFailed
	}
	last.Usage = usage
	last.Spend = spend
	last.DurationMS = float64(time.Since(started)) / float64(time.Millisecond)
	last.Loop = &LoopReport{Iterations: len(history), Exit: exit, History: history}
	return last
}

func splitRef(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	return strings.Split(raw, ".")
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (e *Engine) emitLoopEvent(
	doc *skilldoc.Doc, kind EventKind, path []string, depth, iter int,
	st status.WorkStatus, elapsed float64, errText string,
) {
	if e.OnEvent == nil {
		return
	}
	name := ""
	if doc != nil {
		name = doc.Name
	}
	e.OnEvent(StreamEvent{
		Kind: kind, Workflow: name, Path: slices.Clone(path), Depth: depth,
		Iteration: iter, Status: st, ElapsedMS: elapsed, Error: errText, At: time.Now().UTC(),
	})
}

func cloneVars(vars Vars) Vars {
	cur := maps.Clone(vars)
	if cur == nil {
		return Vars{}
	}
	return cur
}
