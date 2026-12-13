package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

// leaf launches one agent; its spec is copied at construction and never changes.
type leaf[In, Out any] struct {
	r      *Runner
	spec   subagents.Brief
	schema []byte               // JSON Schema of Out, handed to Launch
	check  *jsonschema.Resolved // the same schema, to validate the structured answer
	err    error                // why Out has no schema; every Run fails with it
}

// Leaf is a step that launches one agent with spec; the run brief supplies the input, and Base and ID when set.
// The other fields of the run brief are ignored: the spec says what the leaf does.
func Leaf[In, Out any](r *Runner, spec subagents.Brief) Step[In, Out] {
	l := &leaf[In, Out]{r: r, spec: copyBrief(spec)}
	l.schema, l.check, l.err = outputSchema[Out]()
	return l
}

// Spec returns a copy of the leaf's brief.
func (l *leaf[In, Out]) Spec() (subagents.Brief, bool) { return copyBrief(l.spec), true }

// Run takes a slot, launches, and returns a failure as a value; err is set only when the leaf never launched.
func (l *leaf[In, Out]) Run(ctx context.Context, b Brief[In]) (Result[Out], error) {
	brief, err := l.brief(b)
	if err != nil {
		return failed[Out](brief.ID, status.ErrUsage, err), err
	}
	slot, err := l.r.acquire(ctx, brief.ID, brief.Route)
	if err != nil {
		res := failed[Out](brief.ID, kindOf(err, status.ErrFatal), err)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return res, nil // the caller canceled; the failure value says so
		}
		return res, err
	}
	defer l.r.release(&slot)
	res := l.launch(ctx, brief)
	slot.outcome = classifyLeafOutcome(res)
	return res, nil
}

func classifyLeafOutcome[Out any](res Result[Out]) parallel.Outcome {
	if res.Status == status.ResultOK || res.Status == status.ResultPartial {
		return parallel.OutcomeOK
	}
	if res.Err == nil {
		return parallel.OutcomeError
	}
	switch res.Err.Kind {
	case status.ErrCanceled:
		return parallel.OutcomeIgnore
	case status.ErrRateLimit, status.ErrQuota, status.ErrTransient, status.ErrTimeout:
		return parallel.OutcomeThrottle
	default:
		return parallel.OutcomeError
	}
}

// acceptsRawInput marks leaf steps that only need the marshaled JSON bytes of Input.
func (l *leaf[In, Out]) acceptsRawInput() bool { return true }

// brief builds the leaf's own copy of its brief, with the typed input marshalled into Input.
func (l *leaf[In, Out]) brief(b Brief[In]) (subagents.Brief, error) {
	out := copyBrief(l.spec)
	out.Schema = subagents.BriefSchema
	out.ID = b.ID
	if out.ID == "" {
		out.ID = l.r.mint(out.Route.Agent)
	}
	if b.Base != "" {
		out.Base = b.Base
	}
	if l.err != nil {
		return out, l.err
	}
	if len(b.rawInput) > 0 {
		out.Input = bytes.Clone(b.rawInput)
		return out, nil
	}
	raw, err := json.Marshal(b.Input)
	if err != nil {
		return out, fmt.Errorf("pattern: marshal input of %s: %w", out.ID, err)
	}
	out.Input = raw
	return out, nil
}

// launch runs the leaf under its own context and the hooks; the context is canceled before launch returns.
func (l *leaf[In, Out]) launch(parent context.Context, brief subagents.Brief) (res Result[Out]) {
	ctx, cancel := leafContext(parent, brief.Budget.Deadline)
	defer cancel()
	// AfterFunc's goroutine runs only when Stop fires, to cancel this leaf; stopWatch drops it when the leaf ends.
	stopWatch := context.AfterFunc(l.r.halt, cancel)
	defer stopWatch()
	h := l.r.cfg.Hooks
	if h.Before != nil {
		h.Before(ctx, brief.ID, copyBrief(brief))
	}
	if h.Error != nil || h.After != nil {
		defer func() {
			o := outcome(res, brief.ID)
			if o.Err != nil && h.Error != nil {
				h.Error(ctx, brief.ID, *o.Err)
			}
			if h.After != nil {
				h.After(ctx, brief.ID, o)
			}
		}()
	}
	return l.attempt(ctx, brief)
}

// leafContext bounds a leaf by its budget's deadline when it has one.
func leafContext(parent context.Context, deadline time.Duration) (context.Context, context.CancelFunc) {
	if deadline > 0 {
		return context.WithTimeout(parent, deadline)
	}
	return context.WithCancel(parent)
}

// attempt leases, launches, decodes and diffs, retrying on a Spillover route after Cooldown on 429/quota/transient.
func (l *leaf[In, Out]) attempt(ctx context.Context, brief subagents.Brief) Result[Out] {
	maxTries := 0
	if l.r.cfg.Spillover != nil {
		maxTries = max(1, l.r.cfg.MaxSpillovers)
	}
	for try := 0; ; try++ {
		res := l.attemptOnce(ctx, brief, maxTries > 0)
		if res.Status != status.ResultFailed || l.r.halted() || try >= maxTries || res.Err == nil || !isSpilloverKind(res.Err.Kind) {
			return res
		}
		next, ok := l.r.cfg.Spillover(ctx, brief.Route, res.Err.Kind)
		if !ok {
			return res
		}
		if err := l.r.waitCooldown(ctx); err != nil {
			return failed[Out](brief.ID, kindOf(err, status.ErrCanceled), err)
		}
		brief.Route = next
	}
}

func isSpilloverKind(k status.ErrorKind) bool {
	return k == status.ErrRateLimit || k == status.ErrQuota || k == status.ErrTransient
}

func (l *leaf[In, Out]) attemptOnce(ctx context.Context, brief subagents.Brief, copyForRetry bool) Result[Out] {
	dir, release, err := l.workdir(ctx, brief)
	if err != nil {
		return failed[Out](brief.ID, kindOf(err, status.ErrFatal), fmt.Errorf("lease %s: %w", brief.Base, err))
	}
	if release != nil {
		defer release()
	}
	launchBrief := brief
	if copyForRetry {
		launchBrief = copyBrief(brief)
	}
	c, err := l.r.cfg.Launch(ctx, launchBrief, dir, l.schema)
	switch {
	case l.r.halted():
		return failed[Out](brief.ID, status.ErrCanceled, ErrStopped)
	case err != nil:
		return failed[Out](brief.ID, kindOf(err, status.ErrFatal), err)
	case c.Status != status.DispatchOK:
		return failed[Out](brief.ID, completionKind(c), fmt.Errorf("dispatch %s: %s", c.Status, c.Error))
	}
	out, err := l.decode(c.Structured)
	if err != nil {
		return failed[Out](brief.ID, status.ErrSchema, err)
	}
	patch := ""
	if dir != "" {
		if patch, err = l.r.cfg.Diff(ctx, dir, brief.Base); err != nil {
			return failed[Out](brief.ID, kindOf(err, status.ErrFatal), fmt.Errorf("diff against %s: %w", brief.Base, err))
		}
	}
	if l.r.halted() {
		return failed[Out](brief.ID, status.ErrCanceled, ErrStopped)
	}
	return succeeded(brief.ID, c, out, patch)
}

// workdir leases a detached worktree at Base for a leaf that writes; a read-only leaf or one without Base gets none.
func (l *leaf[In, Out]) workdir(ctx context.Context, brief subagents.Brief) (string, func(), error) {
	if brief.ReadOnly || brief.Base == "" {
		return "", nil, nil
	}
	dir, release, err := l.r.cfg.Lease(ctx, brief.Base)
	if err != nil {
		return "", nil, err
	}
	return dir, release, nil
}

// decode validates the structured answer against Out's schema, then decodes it; free text is never read.
func (l *leaf[In, Out]) decode(raw json.RawMessage) (Out, error) {
	var out Out
	if len(raw) == 0 {
		return out, errors.New("the leaf returned no structured output")
	}
	var inst any
	if err := json.Unmarshal(raw, &inst); err != nil {
		return out, fmt.Errorf("structured output is not JSON: %w", err)
	}
	if err := l.check.Validate(inst); err != nil {
		return out, fmt.Errorf("structured output does not match the schema: %w", err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("decode structured output: %w", err)
	}
	return out, nil
}

// closedTypes are string types with a fixed set of values; reflection alone would let a leaf write any word.
var closedTypes = map[reflect.Type]*jsonschema.Schema{
	reflect.TypeFor[status.HandbackStatus](): {Type: "string", Enum: []any{
		string(status.HandbackDone), string(status.HandbackWithConcerns),
		string(status.HandbackNeedsContext), string(status.HandbackBlocked),
	}},
}

type cachedOutputSchema struct {
	raw   []byte
	check *jsonschema.Resolved
	err   error
}

// outputSchemas caches immutable derived JSON schemas per static Go reflect.Type across leaf constructions.
var outputSchemas sync.Map

// HandbackSchema is the JSON Schema of subagents.Handback that a plan order's leaf answers in, as a fan-out leaf does.
func HandbackSchema() ([]byte, error) {
	raw, _, err := outputSchema[subagents.Handback]()
	return bytes.Clone(raw), err
}

// outputSchema derives and caches the JSON Schema of Out from its Go type.
func outputSchema[Out any]() ([]byte, *jsonschema.Resolved, error) {
	key := reflect.TypeFor[Out]()
	if v, ok := outputSchemas.Load(key); ok {
		entry := v.(cachedOutputSchema)
		return entry.raw, entry.check, entry.err
	}
	entry := buildOutputSchema[Out]()
	actual, _ := outputSchemas.LoadOrStore(key, entry)
	res := actual.(cachedOutputSchema)
	return res.raw, res.check, res.err
}

func buildOutputSchema[Out any]() cachedOutputSchema {
	s, err := jsonschema.For[Out](&jsonschema.ForOptions{TypeSchemas: closedTypes})
	if err != nil {
		return cachedOutputSchema{err: fmt.Errorf("pattern: output schema: %w", err)}
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return cachedOutputSchema{err: fmt.Errorf("pattern: output schema: %w", err)}
	}
	rs, err := s.Resolve(nil)
	if err != nil {
		return cachedOutputSchema{err: fmt.Errorf("pattern: output schema: %w", err)}
	}
	return cachedOutputSchema{raw: raw, check: rs}
}

// succeeded builds the result of a leaf that answered; a blocked hand-back delivered only part of the task.
func succeeded[Out any](id ids.DispatchID, c subagents.Completion, out Out, patch string) Result[Out] {
	st := status.ResultOK
	done := false
	if h := c.Handback; h != nil {
		done = h.Done
		if h.Status == status.HandbackBlocked || h.Status == status.HandbackNeedsContext {
			st = status.ResultPartial
		}
	}
	touched := touchedPaths(patch)
	o := subagents.LeafOutcome{ID: id, Status: st, Route: c.Route, Usage: c.Usage, Handback: c.Handback, Touched: touched}
	if patch == "" {
		o.Apply = status.ApplyEmpty // a non-empty patch has no apply status until the consolidator applies it
	}
	return Result[Out]{
		ID: id, Output: out, Status: st, Done: done, Patch: patch, Touched: slices.Clone(touched),
		Leaves: []subagents.LeafOutcome{o},
	}
}

// failed builds the failure value of one leaf.
func failed[Out any](id ids.DispatchID, kind status.ErrorKind, err error) Result[Out] {
	e := subagents.DispatchError{ID: id, Kind: kind, Message: err.Error()}
	leafErr := e
	o := subagents.LeafOutcome{ID: id, Status: status.ResultFailed, Apply: status.ApplyEmpty, Err: &leafErr}
	return Result[Out]{ID: id, Status: status.ResultFailed, Err: &e, Leaves: []subagents.LeafOutcome{o}}
}

// outcome is the one leaf outcome of a leaf result; a result lost to a panic reads as a fatal failure.
func outcome[Out any](res Result[Out], id ids.DispatchID) subagents.LeafOutcome {
	if len(res.Leaves) == 1 {
		return res.Leaves[0]
	}
	e := subagents.DispatchError{ID: id, Kind: status.ErrFatal, Message: "the leaf ended without a result"}
	return subagents.LeafOutcome{ID: id, Status: status.ResultFailed, Apply: status.ApplyEmpty, Err: &e}
}

// kindOf classifies a Go error as a dispatch error kind.
func kindOf(err error, fallback status.ErrorKind) status.ErrorKind {
	var slot *SlotTimeoutError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &slot):
		return status.ErrTimeout
	case errors.Is(err, context.Canceled), errors.Is(err, ErrStopped):
		return status.ErrCanceled
	}
	return fallback
}

// completionKind is the error kind a failed completion carries, or fatal when it carries none.
func completionKind(c subagents.Completion) status.ErrorKind {
	if c.ErrorKind.IsValid() {
		return c.ErrorKind
	}
	if c.Status == status.DispatchCanceled {
		return status.ErrCanceled
	}
	return status.ErrFatal
}

// touchedPaths lists the paths a git patch changes, both sides of a rename or copy, in patch order.
func touchedPaths(patch string) []string {
	var out []string
	for line := range strings.SplitSeq(patch, "\n") {
		for _, prefix := range []string{"rename from ", "rename to ", "copy from ", "copy to "} {
			if p, ok := strings.CutPrefix(line, prefix); ok {
				out = appendUnique(out, p)
			}
		}
		// "diff --git a/P b/P" names an edited, added or deleted path twice; a rename's two sides come above.
		if rest, ok := strings.CutPrefix(line, "diff --git a/"); ok && len(rest) > 3 && (len(rest)-3)%2 == 0 {
			n := (len(rest) - 3) / 2
			if rest[n:n+3] == " b/" && rest[:n] == rest[n+3:] {
				out = appendUnique(out, rest[:n])
			}
		}
	}
	return out
}

// LeafOption customizes a leaf's Brief without requiring callers to fill every subagents.Brief field by hand.
type LeafOption func(*subagents.Brief)

// LeafWith builds a typed Leaf step from a goal and functional options; OutputSchema is derived automatically from Out.
func LeafWith[In, Out any](r *Runner, goal string, opts ...LeafOption) Step[In, Out] {
	spec := subagents.Brief{Schema: subagents.BriefSchema, Goal: goal}
	for _, opt := range opts {
		if opt != nil {
			opt(&spec)
		}
	}
	return Leaf[In, Out](r, spec)
}

// WithRoute sets the leaf's provider/model/profile/runner route overlay.
func WithRoute(ov route.Overlay) LeafOption {
	return func(b *subagents.Brief) { b.Route = ov }
}

// WithAgent sets the target vendor agent on the leaf's route overlay.
func WithAgent(agent route.AgentID) LeafOption {
	return func(b *subagents.Brief) { b.Route.Agent = agent }
}

// WithOwns declares the file paths or globs the leaf is allowed to edit (marks ReadOnly false).
func WithOwns(paths ...string) LeafOption {
	return func(b *subagents.Brief) {
		b.ReadOnly = false
		b.Owns = appendUnique(b.Owns, paths...)
	}
}

// WithReadOnly marks the leaf read-only and clears any owned write paths.
func WithReadOnly() LeafOption {
	return func(b *subagents.Brief) {
		b.ReadOnly = true
		b.Owns = nil
	}
}

// WithBase sets the git base revision for the leaf's isolated worktree lease.
func WithBase(rev string) LeafOption {
	return func(b *subagents.Brief) { b.Base = rev }
}

// WithContext adds read-only context paths the leaf should inspect.
func WithContext(paths ...string) LeafOption {
	return func(b *subagents.Brief) { b.Context = appendUnique(b.Context, paths...) }
}

// WithRuledOut records approaches already tried so the leaf does not repeat them.
func WithRuledOut(items ...string) LeafOption {
	return func(b *subagents.Brief) { b.RuledOut = append(slices.Clone(b.RuledOut), items...) }
}

// WithDeadline bounds the leaf's execution time.
func WithDeadline(d time.Duration) LeafOption {
	return func(b *subagents.Brief) { b.Budget.Deadline = d }
}

// WithRoster applies unset typed defaults from an agents/*.md roster entry onto the leaf brief.
func WithRoster(entry subagents.RosterEntry) LeafOption {
	return func(b *subagents.Brief) { entry.ApplyDefaults(b) }
}

// WithKey assigns the leaf's DAG order key so downstream nodes can reference it in After.
func WithKey(key ids.OrderKey) LeafOption {
	return func(b *subagents.Brief) { b.Key = key }
}

// WithAfter declares upstream DAG node keys that must pass before this leaf starts.
func WithAfter(keys ...ids.OrderKey) LeafOption {
	return func(b *subagents.Brief) { b.After = append(slices.Clone(b.After), keys...) }
}
