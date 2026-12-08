package pattern

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// Policy says what a fan-out does when a member fails.
type Policy string

// Policies; the zero value is FailFast.
const (
	FailFast   Policy = "fail-fast"   // the first failed member cancels its siblings
	CollectAll Policy = "collect-all" // every member runs to its end; any failure marks the fan-out partial
	BestEffort Policy = "best-effort" // every member runs; succeeds/partial when at least MinSuccess (default 1) deliver
)

// Part is one member as the consolidator sees it; Rerun dispatches the member again on a new base.
type Part struct {
	Brief   subagents.Brief
	Outcome subagents.LeafOutcome
	Patch   string
	Rerun   func(ctx context.Context, base string) (Part, error)
}

// Options shape a fan-out.
type Options[Out any] struct {
	Policy Policy
	// MinSuccess sets the quorum of non-failed members required under BestEffort (default 1 when <= 0).
	MinSuccess int
	// Merge folds two members' outputs in plan order; an error is a conflict and fails the fan-out, never an overwrite.
	Merge func(a, b Out) (Out, error)
	// Consolidate runs once after the merge when set, with one Part per member in plan order.
	Consolidate func(ctx context.Context, parts []Part) (subagents.Consolidation, error)
	// Timeout is the wall clock the members share; one still running then is canceled and fails, the rest are kept.
	// The merge and the consolidator run after it, so finished members are still merged; zero leaves it to ctx.
	Timeout time.Duration
}

// MergeError says the merge of member Index into the members before it failed.
type MergeError struct {
	Index int
	Err   error
}

func (e *MergeError) Error() string {
	return fmt.Sprintf("pattern: merge member %d: %v", e.Index, e.Err)
}

func (e *MergeError) Unwrap() error { return e.Err }

// errFailFast ends a fail-fast errgroup; the member's own failure is kept in its slot.
var errFailFast = errors.New("pattern: a member failed")

// fanOut runs its members in parallel, merges their outputs by index and consolidates once.
type fanOut[In, Out any] struct {
	r     *Runner
	opts  Options[Out]
	steps []Step[In, Out]
	specs []subagents.Brief
}

// FanOut builds the parallel step; owns overlap between members is checked here, before any member can start.
func FanOut[In, Out any](r *Runner, opts Options[Out], steps ...Step[In, Out]) (Step[In, Out], error) {
	if r == nil || len(steps) == 0 {
		return nil, errors.New("pattern: fan-out needs a runner and at least one member")
	}
	if opts.Policy == "" {
		opts.Policy = FailFast
	}
	if opts.Policy != FailFast && opts.Policy != CollectAll && opts.Policy != BestEffort {
		return nil, fmt.Errorf("pattern: unknown fan-out policy %q", opts.Policy)
	}
	if len(steps) > 1 && opts.Merge == nil {
		return nil, errors.New("pattern: a fan-out of several members needs Merge")
	}
	specs := make([]subagents.Brief, len(steps))
	for i, s := range steps {
		spec, ok := specOf(s)
		if s == nil || !ok {
			return nil, fmt.Errorf("pattern: fan-out member %d does not expose its spec", i)
		}
		specs[i] = spec
	}
	if err := r.cfg.CheckOwns(slices.Clone(specs)); err != nil {
		return nil, fmt.Errorf("pattern: fan-out owns: %w", err)
	}
	return &fanOut[In, Out]{r: r, opts: opts, steps: slices.Clone(steps), specs: specs}, nil
}

// Spec is what any member may write.
func (f *fanOut[In, Out]) Spec() (subagents.Brief, bool) { return union(f.specs...), true }

// Run runs the parallel phase, then the merge in plan order, then the consolidator.
func (f *fanOut[In, Out]) Run(ctx context.Context, b Brief[In]) (Result[Out], error) {
	run := copyBrief(b.Brief)
	run.ID = "" // each member mints its own ids
	rawInput, err := json.Marshal(b.Input)
	if err != nil {
		return Result[Out]{Status: status.ResultFailed}, fmt.Errorf("pattern: copy input: %w", err)
	}
	var keep In
	if f.opts.Consolidate != nil {
		if err := json.Unmarshal(rawInput, &keep); err != nil {
			return Result[Out]{Status: status.ResultFailed}, fmt.Errorf("pattern: copy input: %w", err)
		}
	}
	results, errs, err := f.spread(ctx, run, rawInput)
	if err != nil {
		return Result[Out]{Status: status.ResultFailed}, err
	}
	res := gather(results, errs)
	if f.opts.Policy == BestEffort {
		quorum := max(1, f.opts.MinSuccess)
		if countDelivered(results, errs) < quorum {
			res.Status = status.ResultFailed
		}
	}
	if err := errors.Join(errs...); errors.Is(err, ErrStopped) {
		return res, ErrStopped
	}
	if res.Status == status.ResultFailed && f.opts.Policy == BestEffort {
		return res, nil
	}
	if res.Output, err = f.merge(results, errs); err != nil {
		res.Status = status.ResultFailed
		return res, err
	}
	if f.opts.Consolidate == nil {
		return res, nil
	}
	return f.consolidate(ctx, run, keep, results, errs, res)
}

func (f *fanOut[In, Out]) consolidate(
	ctx context.Context, run subagents.Brief, keep In, results []Result[Out], errs []error, res Result[Out],
) (Result[Out], error) {
	if err := ctx.Err(); err != nil {
		return res, err
	}
	parts := make([]Part, len(results))
	for i := range results {
		parts[i] = f.part(i, run, keep, results[i], errs[i])
	}
	c, err := f.opts.Consolidate(ctx, parts)
	if err != nil {
		return res, fmt.Errorf("pattern: consolidate: %w", err)
	}
	res.Consolidation = &c
	res.Status = worse(res.Status, c.Status)
	return res, nil
}

type rawInputAcceptor interface{ acceptsRawInput() bool }

// spread runs every member on its own isolated input; leaves take pre-marshaled JSON directly without N round-trips.
func (f *fanOut[In, Out]) spread(ctx context.Context, run subagents.Brief, rawInput []byte) ([]Result[Out], []error, error) {
	briefs, err := prepareMemberBriefs[In](f.steps, run, rawInput)
	if err != nil {
		return nil, nil, err
	}
	results := make([]Result[Out], len(f.steps))
	errs := make([]error, len(f.steps))
	if f.opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.opts.Timeout)
		defer cancel()
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(len(f.steps), f.r.cfg.Slots)) // members mostly wait on leaf slots; more goroutines buy nothing
	for i, step := range f.steps {
		// One goroutine per member so members overlap; each writes only results[i] and errs[i].
		g.Go(func() error {
			res, err := step.Run(gctx, briefs[i])
			results[i], errs[i] = res, err
			if f.opts.Policy == FailFast && (err != nil || res.Status == status.ResultFailed) {
				return errFailFast
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil && !errors.Is(err, errFailFast) {
		return nil, nil, err
	}
	return results, errs, nil
}

func prepareMemberBriefs[In, Out any](steps []Step[In, Out], run subagents.Brief, rawInput []byte) ([]Brief[In], error) {
	briefs := make([]Brief[In], len(steps))
	emptyObj := bytes.Equal(rawInput, []byte("{}"))
	for i, step := range steps {
		if _, ok := any(step).(rawInputAcceptor); ok {
			briefs[i] = Brief[In]{Brief: copyBrief(run), rawInput: rawInput}
			continue
		}
		var in In
		if !emptyObj {
			if err := json.Unmarshal(rawInput, &in); err != nil {
				return nil, fmt.Errorf("pattern: copy input: %w", err)
			}
		}
		briefs[i] = Brief[In]{Brief: copyBrief(run), Input: in}
	}
	return briefs, nil
}

// gather folds the members' results in plan order; a mix of success and failure is partial, never dropped.
func gather[Out any](results []Result[Out], errs []error) Result[Out] {
	res := Result[Out]{Done: true}
	groups := make([][]subagents.LeafOutcome, len(results))
	delivered, short := false, false
	for i, r := range results {
		groups[i] = memberLeaves(r, errs[i])
		if errs[i] != nil {
			r.Status = status.ResultFailed
		}
		switch r.Status {
		case status.ResultOK:
			delivered = true
		case status.ResultPartial:
			delivered, short = true, true
		default:
			short = true
		}
		if r.Status != status.ResultFailed {
			res.Touched = appendUnique(res.Touched, r.Touched...)
		} else if res.Err == nil {
			res.Err = memberErr(r, errs[i])
		}
		res.Done = res.Done && r.Done && r.Status != status.ResultFailed
	}
	res.Leaves = concatLeaves(groups...)
	switch {
	case delivered && !short:
		res.Status = status.ResultOK
	case delivered:
		res.Status = status.ResultPartial
	default:
		res.Status = status.ResultFailed
	}
	return res
}

// memberLeaves are a member's leaves, plus one failure row when the member's error is on none of them.
func memberLeaves[Out any](r Result[Out], err error) []subagents.LeafOutcome {
	if err == nil {
		return r.Leaves
	}
	for _, o := range r.Leaves {
		if o.Err != nil && o.Err.Message == err.Error() {
			return r.Leaves
		}
	}
	e := subagents.DispatchError{ID: r.ID, Kind: kindOf(err, status.ErrFatal), Message: err.Error()}
	row := subagents.LeafOutcome{ID: r.ID, Status: status.ResultFailed, Apply: status.ApplyEmpty, Err: &e}
	return append(slices.Clone(r.Leaves), row)
}

// memberErr is the error a failed member reports.
func memberErr[Out any](r Result[Out], err error) *subagents.DispatchError {
	if r.Err != nil {
		e := *r.Err
		return &e
	}
	msg := "member failed"
	if err != nil {
		msg = err.Error()
	}
	return &subagents.DispatchError{ID: r.ID, Kind: kindOf(err, status.ErrFatal), Message: msg}
}

// merge folds the outputs of the members that delivered, in index order.
func (f *fanOut[In, Out]) merge(results []Result[Out], errs []error) (Out, error) {
	var out Out
	have := false
	for i, r := range results {
		if errs[i] != nil || r.Status == status.ResultFailed {
			continue
		}
		if !have {
			out, have = r.Output, true
			continue
		}
		m, err := f.opts.Merge(out, r.Output)
		if err != nil {
			return out, &MergeError{Index: i, Err: err}
		}
		out = m
	}
	return out, nil
}

// part is member i as the consolidator sees it.
func (f *fanOut[In, Out]) part(i int, run subagents.Brief, input In, r Result[Out], err error) Part {
	o := subagents.LeafOutcome{ID: r.ID, Status: r.Status, Touched: slices.Clone(r.Touched), Err: r.Err}
	if len(r.Leaves) == 1 {
		o = r.Leaves[0]
	}
	if err != nil {
		o.Status, o.Err = status.ResultFailed, memberErr(r, err)
	}
	if r.Patch == "" {
		o.Apply = status.ApplyEmpty
	}
	o.Index = i
	brief := copyBrief(f.specs[i])
	if run.Base != "" {
		brief.Base = run.Base // the base the member ran on and its patch is against, as Leaf takes it
	}
	return Part{Brief: brief, Outcome: o, Patch: r.Patch, Rerun: f.rerun(i, run, input)}
}

// rerun dispatches member i again on base, with a fresh copy of the input and a fresh dispatch id.
func (f *fanOut[In, Out]) rerun(i int, run subagents.Brief, input In) func(context.Context, string) (Part, error) {
	return func(ctx context.Context, base string) (Part, error) {
		in, err := clone(input)
		if err != nil {
			return Part{}, err
		}
		next := copyBrief(run)
		next.Base = base
		res, err := f.steps[i].Run(ctx, Brief[In]{Brief: next, Input: in})
		return f.part(i, next, input, res, err), err
	}
}
