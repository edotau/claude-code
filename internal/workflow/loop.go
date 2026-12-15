package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// Loop iteration bounds shared by reusable state-chaining workflows: default 3 rounds, clamped to 1..5.
const (
	MinLoopIterations     = 1
	DefaultLoopIterations = 3
	MaxLoopIterations     = 5
)

// ClampLoopIterations bounds loop iterations to 1..MaxLoopIterations (defaulting <= 0 to 3).
func ClampLoopIterations(n int) int {
	if n <= 0 {
		return DefaultLoopIterations
	}
	if n > MaxLoopIterations {
		return MaxLoopIterations
	}
	return n
}

// LoopResult delivers the final typed state and error from an asynchronous LoopOrchestrator run.
type LoopResult[S any] struct {
	State S
	Err   error
}

// LoopHandler executes one state-chaining iteration and returns the updated state for the next round.
type LoopHandler[S any] func(ctx context.Context, state S) (S, error)

// LoopHooks customizes normalization, lifecycle transitions, completion, and checkpoint persistence.
type LoopHooks[S any] struct {
	Normalize       func(state S, maxIter int) S
	IsDone          func(state S) bool
	OnRunning       func(state S, iter int) S
	OnComplete      func(state S) S
	OnCancel        func(state S, err error) S
	OnFailed        func(state S, iter int, err error) S
	OnMaxIterations func(state S) S
	Persist         func(state S) error
}

// LoopOrchestrator runs one handler in a bounded state-chaining loop until IsDone or MaxIterations.
type LoopOrchestrator[S any] struct {
	name          string
	maxIterations int
	handler       LoopHandler[S]
	hooks         LoopHooks[S]
	mu            sync.RWMutex
}

// NewLoopOrchestrator constructs a generic single-handler loop orchestrator clamped to 1..5 rounds.
func NewLoopOrchestrator[S any](
	name string, maxIterations int, handler LoopHandler[S], hooks LoopHooks[S],
) *LoopOrchestrator[S] {
	return &LoopOrchestrator[S]{
		name:          name,
		maxIterations: ClampLoopIterations(maxIterations),
		handler:       handler,
		hooks:         hooks,
	}
}

// NewLoopWorkflow constructs a LoopOrchestrator whose body is any Workflow[S].
func NewLoopWorkflow[S any](
	name string, maxIterations int, body Workflow[S], hooks LoopHooks[S],
) *LoopOrchestrator[S] {
	var handler LoopHandler[S]
	if body != nil {
		handler = body.Dispatch
	}
	return NewLoopOrchestrator(name, maxIterations, handler, hooks)
}

// Name returns the loop orchestrator's identifier, implementing Workflow[S].
func (o *LoopOrchestrator[S]) Name() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.name
}

// SetMaxIterations updates the iteration ceiling for subsequent Dispatch calls (clamped to 1..5).
func (o *LoopOrchestrator[S]) SetMaxIterations(n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.maxIterations = ClampLoopIterations(n)
}

// StartAsync runs Dispatch on a background goroutine so sequential callers proceed without blocking.
func (o *LoopOrchestrator[S]) StartAsync(ctx context.Context, initial S) <-chan LoopResult[S] {
	ch := make(chan LoopResult[S], 1)
	go func() {
		st, err := o.Dispatch(ctx, initial)
		ch <- LoopResult[S]{State: st, Err: err}
		close(ch)
	}()
	return ch
}

// Dispatch chains handler outputs across iterations until completion, cancellation, error, or max iterations.
func (o *LoopOrchestrator[S]) Dispatch(ctx context.Context, initial S) (S, error) {
	o.mu.RLock()
	name, maxIter, handler, hooks := o.name, o.maxIterations, o.handler, o.hooks
	o.mu.RUnlock()
	if handler == nil {
		return initial, errors.New("loop orchestrator: handler is required")
	}
	state := applyNormalize(hooks, initial, maxIter)
	if hooks.IsDone != nil && hooks.IsDone(state) {
		return finishLoopState(hooks, state, hooks.OnComplete)
	}
	for iter := 1; iter <= maxIter; iter++ {
		if ctx.Err() != nil {
			state, err := failLoopState(hooks, state, ctx.Err(), hooks.OnCancel)
			return state, errors.Join(ctx.Err(), err)
		}
		var err error
		state, err = startLoopRound(hooks, state, iter)
		if err != nil {
			return state, fmt.Errorf("loop agent %s (iteration %d) persist running state: %w", name, iter, err)
		}
		next, err := handler(ctx, state)
		if err != nil {
			return failLoopIter(hooks, name, state, iter, err)
		}
		next = applyNormalize(hooks, next, maxIter)
		if hooks.IsDone != nil && hooks.IsDone(next) {
			return finishLoopState(hooks, next, hooks.OnComplete)
		}
		state, err = persistState(hooks, next)
		if err != nil {
			return state, fmt.Errorf("loop agent %s (iteration %d) persist state: %w", name, iter, err)
		}
	}
	return finishLoopState(hooks, state, hooks.OnMaxIterations)
}

func applyNormalize[S any](hooks LoopHooks[S], state S, maxIter int) S {
	if hooks.Normalize != nil {
		return hooks.Normalize(state, maxIter)
	}
	return state
}

func startLoopRound[S any](hooks LoopHooks[S], state S, iter int) (S, error) {
	if hooks.OnRunning != nil {
		state = hooks.OnRunning(state, iter)
	}
	return persistState(hooks, state)
}

func finishLoopState[S any](hooks LoopHooks[S], state S, transform func(S) S) (S, error) {
	if transform != nil {
		state = transform(state)
	}
	return persistState(hooks, state)
}

func failLoopState[S any](hooks LoopHooks[S], state S, err error, transform func(S, error) S) (S, error) {
	if transform != nil {
		state = transform(state, err)
	}
	return persistState(hooks, state)
}

func failLoopIter[S any](hooks LoopHooks[S], name string, state S, iter int, err error) (S, error) {
	if hooks.OnFailed != nil {
		state = hooks.OnFailed(state, iter, err)
	}
	state, persistErr := persistState(hooks, state)
	failErr := fmt.Errorf("loop agent %s (iteration %d) failed: %w", name, iter, err)
	if persistErr != nil {
		persistErr = fmt.Errorf("loop agent %s (iteration %d) persist failed state: %w", name, iter, persistErr)
	}
	return state, errors.Join(failErr, persistErr)
}

func persistState[S any](hooks LoopHooks[S], state S) (S, error) {
	if hooks.Persist != nil {
		return state, hooks.Persist(state)
	}
	return state, nil
}

// WriteStateJSON atomically persists any JSON-serializable loop state at path.
func WriteStateJSON[S any](path string, state S) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(path, append(raw, '\n'), 0o600)
}

// ReadStateJSON loads a persisted JSON loop state from path; ok is false when absent.
func ReadStateJSON[S any](path string) (S, bool, error) {
	var zero S
	if strings.TrimSpace(path) == "" {
		return zero, false, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	var st S
	if err := json.Unmarshal(raw, &st); err != nil {
		return zero, false, err
	}
	return st, true, nil
}

// LoopReport captures every iteration run by a doc-configured loop and why it stopped.
type LoopReport struct {
	Iterations int             `json:"iterations"`
	Exit       status.LoopExit `json:"exit"`
	History    []RunReport     `json:"history"`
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
