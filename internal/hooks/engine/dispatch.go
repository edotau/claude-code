package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/observe/telemetry"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// ConcurrentHandler marks a handler that never mutates ToolInput, so it may run in parallel with siblings.
type ConcurrentHandler interface {
	Concurrent() bool
}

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
	Scanner           event.HookScanner // the one verdict source, asked on PreToolUse; nil means no verdicts
	Holder            event.StopHolder
}

// Runner holds handlers in registration order, which is the only order they ever run in.
type Runner struct {
	handlers          []event.HookHandler
	scanner           event.HookScanner
	holder            event.StopHolder
	telemetry         *telemetry.Recorder
	timeout           time.Duration
	promptBudgetBytes int
}

// Run is one handler's observation; Bytes counts the context text that module added within the budget.
type Run struct {
	Module    string
	ElapsedMS float64
	Bytes     int
	Items     []string // what the module's context named; copied from its decision
	Overrun   bool
	Panicked  bool
	Error     string
}

// Result is the composed effect of every handler that ran; only Permission, from the scanner, can stop a call.
type Result struct {
	Event             event.HookEvent
	PermissionMode    string
	Permission        event.PermissionDecision // zero when no scanner answered
	Hold              event.StopHold
	UpdatedInput      map[string]any // full tool input after rewrites; nil when no handler rewrote it
	AdditionalContext string
	SystemMessage     string
	MaskedOutput      any
	Runs              []Run
	Warnings          []string // engine faults (telemetry write, handler metadata panic) for stderr
}

// NewRunner copies the handler list so later changes to the caller's slice cannot reorder a run.
func NewRunner(opts Options, handlers ...event.HookHandler) *Runner {
	r := &Runner{
		handlers:          slices.Clone(handlers),
		scanner:           opts.Scanner,
		holder:            opts.Holder,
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

type matchedHandler struct {
	h          event.HookHandler
	name       string
	concurrent bool
}

type stepResult struct {
	run    Run
	out    outcome
	module string
}

// Run executes every handler registered for in.Event; a failed, panicking or late handler is skipped, never fatal.
func (r *Runner) Run(ctx context.Context, in event.HookInput) Result {
	res := Result{Event: in.Event, PermissionMode: in.PermissionMode}
	var timings []telemetry.HookTiming
	if in.Event == event.PreToolUse && r.scanner != nil {
		var sr stepResult
		res.Permission, sr = r.scan(ctx, in)
		res, timings = r.fold(in, res, sr, timings)
	}
	if res.Permission.Verdict != event.VerdictDeny { // a denied call never runs, so no module prepares it
		res, timings = r.runHandlers(ctx, in, res, timings)
	}
	if in.Event == event.Stop && r.holder != nil {
		res.Hold = askHolder(ctx, r.holder, in)
	}
	if len(timings) > 0 {
		repo := repoName(in.CWD)
		for i := range timings {
			timings[i].Repo = repo
		}
	}
	if err := r.recordBatch(timings); err != nil {
		res.Warnings = append(slices.Clone(res.Warnings), fmt.Sprintf("hook telemetry: %v", err))
	}
	return res
}

// scan asks the scanner about the call as the agent sent it; an error, panic or overrun gives no verdict.
func (r *Runner) scan(ctx context.Context, in event.HookInput) (event.PermissionDecision, stepResult) {
	type answer struct {
		decision event.PermissionDecision
		err      error
	}
	started := time.Now()
	name := r.scanner.Name()
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	done := make(chan answer, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- answer{err: fmt.Errorf("panic: %v", p)}
			}
		}()
		decision, err := r.scanner.Scan(ctx, composeInput(in, Result{}))
		done <- answer{decision: decision, err: err}
	}()
	var got answer
	select {
	case got = <-done:
	case <-ctx.Done():
		got.err = ctx.Err()
	}
	if got.err == nil && got.decision.Gate != string(event.ScanGateOff) && !got.decision.Verdict.IsValid() {
		got.err = fmt.Errorf("verdict %q is not allow, ask or deny", got.decision.Verdict)
	}
	out := handled(event.HookDecision{}, got.err)
	if got.err != nil {
		got.decision = event.PermissionDecision{}
	} else if len(got.decision.Skipped) > 0 { // the verdict stands; the rows it could not judge are reported
		out.health, out.err = healthError, "settings.json rows not applied: "+strings.Join(got.decision.Skipped, ", ")
	}
	elapsed := float64(time.Since(started)) / float64(time.Millisecond)
	run := Run{Module: name, ElapsedMS: elapsed, Overrun: out.overrun, Error: out.err}
	return got.decision, stepResult{module: name, out: out, run: run}
}

// runHandlers runs every handler registered for in.Event in registration order.
func (r *Runner) runHandlers(
	ctx context.Context, in event.HookInput, res Result, timings []telemetry.HookTiming,
) (Result, []telemetry.HookTiming) {
	matched, warnings := r.matchHandlers(in.Event)
	res.Warnings = append(res.Warnings, warnings...)
	for i := 0; i < len(matched); {
		if !canBatch(in.Event, matched, i) {
			sr := r.execOne(ctx, matched[i], composeInput(in, res))
			res, timings = r.fold(in, res, sr, timings)
			i++
			continue
		}
		end := batchEnd(in.Event, matched, i)
		results := r.execBatch(ctx, matched[i:end], composeInput(in, res))
		for _, sr := range results {
			res, timings = r.fold(in, res, sr, timings)
		}
		i = end
	}
	return res, timings
}

func (r *Runner) matchHandlers(ev event.HookEvent) ([]matchedHandler, []string) {
	var matched []matchedHandler
	var warnings []string
	for _, h := range r.handlers {
		if h == nil {
			continue
		}
		name, events, err := describe(h)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		if slices.Contains(events, ev) {
			ch, ok := h.(ConcurrentHandler)
			matched = append(matched, matchedHandler{h: h, name: name, concurrent: ok && ch.Concurrent()})
		}
	}
	return matched, warnings
}

func canBatch(ev event.HookEvent, matched []matchedHandler, start int) bool {
	return batchEnd(ev, matched, start)-start > 1
}

// batchEnd returns the end of a parallelizable run; non-PreToolUse events never mutate ToolInput.
func batchEnd(ev event.HookEvent, matched []matchedHandler, start int) int {
	if ev != event.PreToolUse {
		return len(matched)
	}
	end := start
	for end < len(matched) && matched[end].concurrent {
		end++
	}
	return end
}

func (r *Runner) execBatch(ctx context.Context, batch []matchedHandler, base event.HookInput) []stepResult {
	results := make([]stepResult, len(batch))
	var wg sync.WaitGroup
	for i, m := range batch {
		wg.Add(1)
		inCopy := composeInput(base, Result{})
		go func(idx int, mh matchedHandler, in event.HookInput) {
			defer wg.Done()
			results[idx] = r.execOne(ctx, mh, in)
		}(i, m, inCopy)
	}
	wg.Wait()
	return results
}

func (r *Runner) execOne(ctx context.Context, m matchedHandler, in event.HookInput) stepResult {
	started := time.Now()
	out := r.invoke(ctx, m.h, in)
	return stepResult{
		module: m.name,
		out:    out,
		run: Run{
			Module:    m.name,
			ElapsedMS: float64(time.Since(started)) / float64(time.Millisecond),
			Overrun:   out.overrun,
			Panicked:  out.panicked,
			Error:     out.err,
		},
	}
}

func (r *Runner) fold(
	in event.HookInput, res Result, sr stepResult, timings []telemetry.HookTiming,
) (Result, []telemetry.HookTiming) {
	if sr.out.health == "" {
		res, sr.run.Bytes = mergeDecision(res, sr.out.decision, in.ToolInput, r.promptBudgetBytes)
		sr.run.Items = sr.out.decision.Items
	}
	res.Runs = append(res.Runs, sr.run)
	if r.telemetry != nil {
		timings = append(timings, telemetry.HookTiming{
			Module:     sr.run.Module,
			Event:      string(in.Event),
			ElapsedMS:  sr.run.ElapsedMS,
			BytesAdded: sr.run.Bytes,
			Items:      sr.run.Items,
			Overrun:    sr.run.Overrun,
			Error:      sr.out.health,
			Detail:     errorDetail(sr.run.Error),
			Session:    windowTelemetrySession(in),
		})
	}
	return res, timings
}

// windowTelemetrySession isolates subagent windows so repeat counts track one context window.
func windowTelemetrySession(in event.HookInput) string {
	sid := strings.TrimSpace(in.SessionID)
	if agent := strings.TrimSpace(in.AgentID); sid != "" && agent != "" {
		return sid + "-agent-" + agent
	}
	return sid
}

// repoName is the telemetry row's repo: paths.RepoName of the hook's checkout, or "" outside one.
func repoName(cwd string) string {
	if cwd == "" {
		return ""
	}
	root, err := paths.RepoRoot(cwd)
	if err != nil {
		return ""
	}
	return paths.RepoName(root)
}

// detailLimit bounds an error message kept in telemetry: enough to name the cause, too short to carry a payload.
const detailLimit = 200

var detailScrubber = redact.NewScrubber()

// errorDetail is a hook error made safe to store: secrets scrubbed, one line, at most detailLimit runes.
func errorDetail(msg string) string {
	if msg == "" {
		return ""
	}
	return textx.Truncate(strings.Join(strings.Fields(detailScrubber.String(msg)), " "), detailLimit)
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

// outcome is what one handler call produced; health is empty when its decision may be used.
type outcome struct {
	decision event.HookDecision
	health   string
	err      string
	overrun  bool
	panicked bool
}

// budgeted is a module that states its own deadline for an event; zero keeps the runner's.
type budgeted interface {
	Budget(ev event.HookEvent) time.Duration
}

func (r *Runner) budget(h event.HookHandler, ev event.HookEvent) time.Duration {
	if b, ok := h.(budgeted); ok {
		if d := b.Budget(ev); d > 0 {
			return d
		}
	}
	return r.timeout
}

// Describe lists the modules that run for ev, in order, and the sum of their deadlines.
func (r *Runner) Describe(ev event.HookEvent) (event.CatalogEvent, []string) {
	matched, warnings := r.matchHandlers(ev)
	out := event.CatalogEvent{Event: ev, Modules: make([]string, 0, len(matched)+1)}
	if ev == event.PreToolUse && r.scanner != nil {
		out.Modules = append(out.Modules, r.scanner.Name())
		out.BudgetMS += r.timeout.Milliseconds()
	}
	for _, m := range matched {
		out.Modules = append(out.Modules, m.name)
		out.BudgetMS += r.budget(m.h, ev).Milliseconds()
	}
	return out, warnings
}

// invoke abandons a handler that ignores its deadline; the buffered channel lets that goroutine finish unobserved.
func (r *Runner) invoke(ctx context.Context, h event.HookHandler, in event.HookInput) outcome {
	ctx, cancel := context.WithTimeout(ctx, r.budget(h, in.Event))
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

// recordBatch writes S1 timing and S2 byte rows for all modules in one file lock; nil recorder is a no-op.
func (r *Runner) recordBatch(timings []telemetry.HookTiming) error {
	if r.telemetry == nil || len(timings) == 0 {
		return nil
	}
	return r.telemetry.RecordHooks(timings)
}
