package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/observe/telemetry"
)

// Defaults: a per-handler deadline and the one context byte budget every module on an event shares (S2).
const (
	DefaultTimeout           = 500 * time.Millisecond
	DefaultPromptBudgetBytes = 8192
)

// Health words written to telemetry instead of raw error text, which could carry payload content.
const (
	healthOverrun = "overrun"
	healthPanic   = "panic"
	healthError   = "error"
)

// Options configures a Runner; zero values select the defaults and a nil Telemetry records nothing.
type Options struct {
	Telemetry         *telemetry.Recorder
	Timeout           time.Duration
	PromptBudgetBytes int
}

// Runner holds handlers in registration order, which is the only order they ever run in.
type Runner struct {
	handlers          []event.HookHandler
	telemetry         *telemetry.Recorder
	timeout           time.Duration
	promptBudgetBytes int
}

// Run is one handler's observation; Bytes counts the context text that module added within the budget.
type Run struct {
	Module    string
	ElapsedMS float64
	Bytes     int
	Overrun   bool
	Panicked  bool
	Error     string
}

// Result is the composed, non-blocking effect of every handler that ran; it carries no deny or ask decision.
type Result struct {
	Event             event.HookEvent
	UpdatedInput      map[string]any // full tool input after rewrites; nil when no handler rewrote it
	AdditionalContext string
	SystemMessage     string
	MaskedOutput      string
	Runs              []Run
	Warnings          []string // engine faults (telemetry write, handler metadata panic) for stderr
}

// NewRunner copies the handler list so later changes to the caller's slice cannot reorder a run.
func NewRunner(opts Options, handlers ...event.HookHandler) *Runner {
	r := &Runner{
		handlers:          slices.Clone(handlers),
		telemetry:         opts.Telemetry,
		timeout:           opts.Timeout,
		promptBudgetBytes: opts.PromptBudgetBytes,
	}
	if r.timeout <= 0 {
		r.timeout = DefaultTimeout
	}
	if r.promptBudgetBytes <= 0 {
		r.promptBudgetBytes = DefaultPromptBudgetBytes
	}
	return r
}

// Run executes every handler registered for in.Event; a failed, panicking or late handler is skipped, never fatal.
func (r *Runner) Run(ctx context.Context, in event.HookInput) Result {
	res := Result{Event: in.Event}
	for _, h := range r.handlers {
		if h == nil {
			continue
		}
		name, events, err := describe(h)
		if err != nil {
			res.Warnings = append(res.Warnings, err.Error())
			continue
		}
		if slices.Contains(events, in.Event) {
			res = r.step(ctx, h, name, in, res)
		}
	}
	return res
}

// describe guards Name and Events because a panic in handler metadata must not stop the remaining handlers.
func describe(h event.HookHandler) (name string, events []event.HookEvent, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("hook handler %T: metadata panic: %v", h, p)
		}
	}()
	return h.Name(), h.Events(), nil
}

// step runs one handler on the input composed so far and folds its decision in only when it finished cleanly.
func (r *Runner) step(ctx context.Context, h event.HookHandler, name string, in event.HookInput, res Result) Result {
	started := time.Now()
	out := r.invoke(ctx, h, composeInput(in, res))
	run := Run{
		Module:    name,
		ElapsedMS: float64(time.Since(started)) / float64(time.Millisecond),
		Overrun:   out.overrun,
		Panicked:  out.panicked,
		Error:     out.err,
	}
	if out.health == "" {
		res, run.Bytes = mergeDecision(res, out.decision, in.ToolInput, r.promptBudgetBytes)
	}
	res.Runs = append(slices.Clone(res.Runs), run)
	if err := r.record(run, in.Event, out.health); err != nil {
		res.Warnings = append(slices.Clone(res.Warnings), fmt.Sprintf("hook %s: telemetry: %v", name, err))
	}
	return res
}

// outcome is what one handler call produced; health is empty when its decision may be used.
type outcome struct {
	decision event.HookDecision
	health   string
	err      string
	overrun  bool
	panicked bool
}

// invoke abandons a handler that ignores its deadline; the buffered channel lets that goroutine finish unobserved.
func (r *Runner) invoke(ctx context.Context, h event.HookHandler, in event.HookInput) outcome {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- outcome{health: healthPanic, panicked: true, err: fmt.Sprintf("panic: %v", p)}
			}
		}()
		decision, err := h.Handle(ctx, in)
		done <- handled(decision, err)
	}()
	select {
	case out := <-done:
		return out
	case <-ctx.Done():
		return handled(event.HookDecision{}, ctx.Err())
	}
}

// handled classifies a returned error; a deadline error counts as an overrun, any other as a plain error.
func handled(decision event.HookDecision, err error) outcome {
	if err == nil {
		return outcome{decision: decision}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return outcome{health: healthOverrun, overrun: true, err: err.Error()}
	}
	return outcome{health: healthError, err: err.Error()}
}

// record writes the S1 timing and S2 byte row for one module; without a recorder it is a no-op.
func (r *Runner) record(run Run, ev event.HookEvent, health string) error {
	if r.telemetry == nil {
		return nil
	}
	return r.telemetry.RecordHook(telemetry.HookTiming{
		Module:     run.Module,
		Event:      string(ev),
		ElapsedMS:  run.ElapsedMS,
		BytesAdded: run.Bytes,
		Overrun:    run.Overrun,
		Error:      health,
	})
}
