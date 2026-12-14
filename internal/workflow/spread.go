package workflow

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/edotau/claude-code/internal/core/ids"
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
	g.SetLimit(f.r.AdmissionLimit(len(f.steps))) // allow bulkhead headroom without unbounded fan-out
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
	return mergeDelivered(f.opts.Merge, results, errs)
}

// part is member i as the consolidator sees it.
func (f *fanOut[In, Out]) part(i int, run subagents.Brief, input In, r Result[Out], err error) Part {
	return buildMemberPart(i, f.specs[i], run, f.steps[i], input, r, err)
}

func buildMemberPart[In, Out any](
	i int, spec, run subagents.Brief, step Step[In, Out], input In, r Result[Out], err error,
) Part {
	o := subagents.LeafOutcome{ID: r.ID, Status: r.Status, Touched: slices.Clone(r.Touched), Err: r.Err}
	if len(r.Leaves) == 1 {
		o = r.Leaves[0]
	}
	if err != nil {
		o.Status, o.Err = status.ResultFailed, memberErr(r, err)
	}
	if r.Patch == "" && o.Apply == "" {
		o.Apply = status.ApplyEmpty
	}
	o.Index = i
	brief := copyBrief(spec)
	if run.Base != "" {
		brief.Base = run.Base // the base the member ran on and its patch is against, as Leaf takes it
	}
	rerun := func(ctx context.Context, base string) (Part, error) {
		in, cloneErr := clone(input)
		if cloneErr != nil {
			return Part{}, cloneErr
		}
		next := copyBrief(run)
		next.ID = ""
		next.Base = base
		res, runErr := step.Run(ctx, Brief[In]{Brief: next, Input: in})
		return buildMemberPart(i, spec, next, step, input, res, runErr), runErr
	}
	return Part{Brief: brief, Outcome: o, Patch: r.Patch, Rerun: rerun}
}

// Wave is one concurrent layer of independent steps whose owns are disjoint within the wave.
type Wave[T any] struct {
	Name  string
	Steps []Step[T, T]
	Opts  *Options[T] // nil inherits WaveOptions.FanOut
}

// WaveOptions configures multi-wave execution across dependent waves.
type WaveOptions[T any] struct {
	FanOut Options[T]
	// NextBase optionally resolves the git base revision for the next wave after waveIdx completes and consolidates.
	NextBase func(ctx context.Context, waveIdx int, prev Result[T]) (string, error)
}

type wavesStep[T any] struct {
	waves []Step[T, T]
	specs []subagents.Brief
	opts  WaveOptions[T]
}

// Waves validates every wave's disjoint ownership upfront, then executes waves sequentially with parallel fan-out
// inside each wave and typed output + base-revision handoff between waves.
func Waves[T any](r *Runner, opts WaveOptions[T], waves ...Wave[T]) (Step[T, T], error) {
	if r == nil || len(waves) == 0 {
		return nil, errors.New("pattern: waves needs a runner and at least one wave")
	}
	built := make([]Step[T, T], len(waves))
	specs := make([]subagents.Brief, len(waves))
	for i, w := range waves {
		if len(w.Steps) == 0 {
			return nil, fmt.Errorf("pattern: wave %d has no steps", i)
		}
		fo := opts.FanOut
		if w.Opts != nil {
			fo = *w.Opts
		}
		step, err := FanOut(r, fo, w.Steps...)
		if err != nil {
			return nil, fmt.Errorf("pattern: wave %d: %w", i, err)
		}
		built[i] = step
		specs[i], _ = specOf(step)
	}
	return &wavesStep[T]{waves: built, specs: specs, opts: opts}, nil
}

// Spec is the union of what every wave may write.
func (w *wavesStep[T]) Spec() (subagents.Brief, bool) { return union(w.specs...), true }

// Run executes each wave in order, stopping on failure or cancellation and threading Output and NextBase forward.
func (w *wavesStep[T]) Run(ctx context.Context, b Brief[T]) (Result[T], error) {
	run := copyBrief(b.Brief)
	run.ID = ""
	in := b.Input
	var allLeaves [][]subagents.LeafOutcome
	var touched []string
	var last Result[T]
	overall := status.ResultOK
	for i, wave := range w.waves {
		res, err := wave.Run(ctx, Brief[T]{Brief: copyBrief(run), Input: in})
		allLeaves = append(allLeaves, res.Leaves)
		touched = appendUnique(touched, res.Touched...)
		overall = worse(overall, res.Status)
		last = res
		last.Status = overall
		last.ID = ""
		if err != nil || res.Status == status.ResultFailed {
			last.Leaves = concatLeaves(allLeaves...)
			last.Touched = slices.Clone(touched)
			return last, err
		}
		in = res.Output
		if w.opts.NextBase != nil && i+1 < len(w.waves) {
			nextBase, err := w.opts.NextBase(ctx, i, res)
			if err != nil {
				last.Status = status.ResultFailed
				last.Leaves = concatLeaves(allLeaves...)
				last.Touched = slices.Clone(touched)
				return last, fmt.Errorf("pattern: wave %d next base: %w", i, err)
			}
			if nextBase != "" {
				run.Base = nextBase
			}
		}
	}
	last.Leaves = concatLeaves(allLeaves...)
	last.Touched = slices.Clone(touched)
	return last, nil
}

func countDelivered[Out any](results []Result[Out], errs []error) int {
	n := 0
	for i, r := range results {
		if errs[i] == nil && r.Status != status.ResultFailed {
			n++
		}
	}
	return n
}

// Candidate is one non-failed tournament contestant handed to the judge.
type Candidate[Out any] struct {
	Index  int
	Result Result[Out]
}

// TournamentOptions configures how Tournament selects a single winner from concurrent isolated candidates.
type TournamentOptions[Out any] struct {
	// Judge receives all non-failed candidates in plan order and returns the winning Candidate.Index.
	// When nil, the first succeeded candidate in plan order wins.
	Judge func(ctx context.Context, candidates []Candidate[Out]) (int, error)
}

type tournament[In, Out any] struct {
	r          *Runner
	opts       TournamentOptions[Out]
	candidates []Step[In, Out]
	specs      []subagents.Brief
}

// Tournament races candidate steps concurrently in isolated worktrees and returns the single judge-selected winner.
// Unlike FanOut, candidates may target overlapping owns because only one winner's patch is kept.
func Tournament[In, Out any](r *Runner, opts TournamentOptions[Out], candidates ...Step[In, Out]) (Step[In, Out], error) {
	if r == nil || len(candidates) == 0 {
		return nil, errors.New("pattern: tournament needs a runner and at least one candidate")
	}
	specs := make([]subagents.Brief, len(candidates))
	for i, c := range candidates {
		spec, ok := specOf(c)
		if c == nil || !ok {
			return nil, fmt.Errorf("pattern: tournament candidate %d does not expose its spec", i)
		}
		specs[i] = spec
	}
	return &tournament[In, Out]{r: r, opts: opts, candidates: slices.Clone(candidates), specs: specs}, nil
}

// Spec is the union of what any candidate may write.
func (t *tournament[In, Out]) Spec() (subagents.Brief, bool) { return union(t.specs...), true }

// Run launches all candidates concurrently, runs Judge over succeeded contestants, and returns the winning result.
func (t *tournament[In, Out]) Run(ctx context.Context, b Brief[In]) (Result[Out], error) {
	run := copyBrief(b.Brief)
	run.ID = ""
	rawInput, err := json.Marshal(b.Input)
	if err != nil {
		return Result[Out]{Status: status.ResultFailed}, fmt.Errorf("pattern: copy input: %w", err)
	}
	briefs, err := prepareMemberBriefs[In](t.candidates, run, rawInput)
	if err != nil {
		return Result[Out]{Status: status.ResultFailed}, err
	}
	results, errs := t.race(ctx, briefs)
	if err := errors.Join(errs...); errors.Is(err, ErrStopped) {
		return gather(results, errs), ErrStopped
	}
	return t.pickWinner(ctx, results, errs)
}

func (t *tournament[In, Out]) race(ctx context.Context, briefs []Brief[In]) ([]Result[Out], []error) {
	results := make([]Result[Out], len(t.candidates))
	errs := make([]error, len(t.candidates))
	var g errgroup.Group
	g.SetLimit(min(len(t.candidates), t.r.cfg.Slots))
	for i, cand := range t.candidates {
		g.Go(func() error {
			results[i], errs[i] = cand.Run(ctx, briefs[i])
			return nil
		})
	}
	_ = g.Wait()
	return results, errs
}

func (t *tournament[In, Out]) pickWinner(ctx context.Context, results []Result[Out], errs []error) (Result[Out], error) {
	allLeaves := make([][]subagents.LeafOutcome, len(results))
	var delivered []Candidate[Out]
	for i, r := range results {
		allLeaves[i] = memberLeaves(r, errs[i])
		if errs[i] == nil && r.Status != status.ResultFailed {
			delivered = append(delivered, Candidate[Out]{Index: i, Result: r})
		}
	}
	if len(delivered) == 0 {
		out := gather(results, errs)
		out.Status = status.ResultFailed
		return out, nil
	}
	winIdx := delivered[0].Index
	if t.opts.Judge != nil {
		idx, err := t.opts.Judge(ctx, slices.Clone(delivered))
		if err != nil {
			out := gather(results, errs)
			out.Status = status.ResultFailed
			return out, fmt.Errorf("pattern: tournament judge: %w", err)
		}
		if idx < 0 || idx >= len(results) || errs[idx] != nil || results[idx].Status == status.ResultFailed {
			return Result[Out]{Status: status.ResultFailed, Leaves: concatLeaves(allLeaves...)},
				fmt.Errorf("pattern: tournament judge selected invalid candidate %d", idx)
		}
		winIdx = idx
	}
	win := results[winIdx]
	win.Leaves = concatLeaves(allLeaves...)
	return win, nil
}

// GoroutineNode is one keyed step in a barrier-free GoroutinesPool; empty Key/After inherit from Step's Spec brief.
type GoroutineNode[T any] struct {
	Key   ids.OrderKey
	After []ids.OrderKey
	Step  Step[T, T]
}

// GoroutinesPoolOptions configures a barrier-free slot-filling GoroutinesPool.
type GoroutinesPoolOptions[T any] struct {
	FanOut   Options[T]
	Land     func(ctx context.Context, index int, part Part) (string, subagents.LeafOutcome, error)
	Finalize func(ctx context.Context, parts []Part) (subagents.Consolidation, error)
}

// ValidateGoroutineBriefs validates brief keys, After dependencies, and acyclicity, returning critical-path key order.
func ValidateGoroutineBriefs(briefs []subagents.Brief) ([]ids.OrderKey, error) {
	_, ordered, err := buildBriefTopology(briefs)
	return ordered, err
}

func buildBriefTopology(briefs []subagents.Brief) (*dagTopology, []ids.OrderKey, error) {
	if len(briefs) == 0 {
		return nil, nil, errors.New("pattern: goroutines needs at least one brief")
	}
	keys := make([]string, len(briefs))
	byKey := make(map[string]int, len(briefs))
	for i, b := range briefs {
		k := cmp.Or(ids.OrderKey(strings.TrimSpace(string(b.Key))), ids.OrderKey(fmt.Sprintf("node-%d", i+1)))
		if !k.IsValid() {
			return nil, nil, fmt.Errorf("pattern: goroutines node %d invalid key %q", i, k)
		}
		if _, dup := byKey[string(k)]; dup {
			return nil, nil, fmt.Errorf("pattern: goroutines duplicate key %q", k)
		}
		keys[i], byKey[string(k)] = string(k), i
	}
	parents, children, err := linkDAGIndices("pattern: goroutines", keys, byKey, func(i int) []string {
		out := make([]string, len(briefs[i].After))
		for j, dep := range briefs[i].After {
			out[j] = string(dep)
		}
		return out
	})
	if err != nil {
		return nil, nil, err
	}
	depths, err := computeIndexedDepths("pattern: goroutines", children)
	if err != nil {
		return nil, nil, err
	}
	order := orderByDepth(depths)
	orderedKeys := make([]ids.OrderKey, len(order))
	for i, idx := range order {
		orderedKeys[i] = ids.OrderKey(keys[idx])
	}
	return &dagTopology{keys: keys, parents: parents, children: children, depths: depths, order: order}, orderedKeys, nil
}

type goroutinesPool[T any] struct {
	r     *Runner
	opts  GoroutinesPoolOptions[T]
	steps []Step[T, T]
	specs []subagents.Brief
	topo  *dagTopology
}

// GoroutinesPool schedules steps barrier-free across bounded slots as After dependencies and live Owns locks clear.
func GoroutinesPool[T any](r *Runner, opts GoroutinesPoolOptions[T], nodes ...GoroutineNode[T]) (Step[T, T], error) {
	if r == nil || len(nodes) == 0 {
		return nil, errors.New("pattern: goroutines needs a runner and at least one node")
	}
	if opts.FanOut.Policy == "" {
		opts.FanOut.Policy = FailFast
	}
	p := opts.FanOut.Policy
	if p != FailFast && p != CollectAll && p != BestEffort {
		return nil, fmt.Errorf("pattern: unknown goroutines policy %q", p)
	}
	if len(nodes) > 1 && opts.FanOut.Merge == nil {
		return nil, errors.New("pattern: goroutines of several nodes needs Merge")
	}
	steps := make([]Step[T, T], len(nodes))
	specs := make([]subagents.Brief, len(nodes))
	for i, n := range nodes {
		spec, ok := specOf(n.Step)
		if n.Step == nil || !ok {
			return nil, fmt.Errorf("pattern: goroutines node %d does not expose its spec", i)
		}
		if n.Key != "" {
			spec.Key = n.Key
		}
		if len(n.After) > 0 {
			spec.After = slices.Clone(n.After)
		}
		if err := r.cfg.CheckOwns([]subagents.Brief{spec}); err != nil {
			return nil, fmt.Errorf("pattern: goroutines node %d owns: %w", i, err)
		}
		steps[i], specs[i] = n.Step, spec
	}
	topo, _, err := buildBriefTopology(specs)
	if err != nil {
		return nil, err
	}
	return &goroutinesPool[T]{r: r, opts: opts, steps: steps, specs: specs, topo: topo}, nil
}

// Spec is the union of what any node may write.
func (g *goroutinesPool[T]) Spec() (subagents.Brief, bool) { return union(g.specs...), true }

// Run schedules nodes barrier-free, lands writable patches incrementally, merges outputs, and finalizes once.
func (g *goroutinesPool[T]) Run(ctx context.Context, b Brief[T]) (Result[T], error) {
	run := copyBrief(b.Brief)
	run.ID = ""
	rawInput, err := json.Marshal(b.Input)
	if err != nil {
		return Result[T]{Status: status.ResultFailed}, fmt.Errorf("pattern: copy input: %w", err)
	}
	pr := g.newPoolRun(ctx, run, rawInput)
	defer pr.close()
	for {
		done, inline, err := pr.schedule()
		if err != nil {
			return Result[T]{Status: status.ResultFailed}, err
		}
		if inline {
			pr.settle(done)
			continue
		}
		if pr.running == 0 {
			break
		}
		pr.settle(<-pr.doneCh)
	}
	return g.finishRun(ctx, pr)
}

func (g *goroutinesPool[T]) finishRun(ctx context.Context, pr *poolRun[T]) (Result[T], error) {
	res := gather(pr.results, pr.errs)
	if g.opts.FanOut.Policy == BestEffort {
		if countDelivered(pr.results, pr.errs) < max(1, g.opts.FanOut.MinSuccess) {
			res.Status = status.ResultFailed
		}
	}
	if err := errors.Join(pr.errs...); errors.Is(err, ErrStopped) {
		return res, ErrStopped
	}
	if pr.fatalErr != nil {
		res.Status = status.ResultFailed
		return res, pr.fatalErr
	}
	if res.Status == status.ResultFailed && g.opts.FanOut.Policy == BestEffort {
		return res, nil
	}
	out, err := mergeDelivered(g.opts.FanOut.Merge, pr.results, pr.errs)
	if err != nil {
		res.Status = status.ResultFailed
		return res, err
	}
	res.Output = out
	return g.finalize(ctx, pr.parts, res)
}

func mergeDelivered[Out any](mergeFn func(a, b Out) (Out, error), results []Result[Out], errs []error) (Out, error) {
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
		m, err := mergeFn(out, r.Output)
		if err != nil {
			return out, &MergeError{Index: i, Err: err}
		}
		out = m
	}
	return out, nil
}

func (g *goroutinesPool[T]) finalize(ctx context.Context, parts []Part, res Result[T]) (Result[T], error) {
	fn := g.opts.Finalize
	if fn == nil {
		fn = g.opts.FanOut.Consolidate
	}
	if fn == nil {
		return res, nil
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	c, err := fn(ctx, parts)
	if err != nil {
		return res, fmt.Errorf("pattern: consolidate: %w", err)
	}
	res.Consolidation = &c
	res.Status = worse(res.Status, c.Status)
	return res, nil
}

func (g *goroutinesPool[T]) part(i int, base string, input T, r Result[T], err error) Part {
	run := copyBrief(g.specs[i])
	run.ID = ""
	if base != "" {
		run.Base = base
	}
	return buildMemberPart(i, g.specs[i], run, g.steps[i], input, r, err)
}

type poolDone[T any] struct {
	idx int
	res Result[T]
	err error
}

type poolRun[T any] struct {
	g            *goroutinesPool[T]
	run          subagents.Brief
	rawInput     []byte
	collectorTip string
	needParts    bool
	states       []uint8
	readyBuf     []int
	results      []Result[T]
	errs         []error
	inputs       []T
	bases        []string
	parts        []Part
	running      int
	limit        int
	halted       bool
	fatalErr     error
	doneCh       chan poolDone[T]
	runCtx       context.Context
	cancelTime   context.CancelFunc
	fanCtx       context.Context
	cancelFail   context.CancelCauseFunc
}

func (g *goroutinesPool[T]) newPoolRun(ctx context.Context, run subagents.Brief, rawInput []byte) *poolRun[T] {
	n := len(g.steps)
	limit := g.r.AdmissionLimit(n)
	needParts := g.opts.Land != nil || g.opts.Finalize != nil || g.opts.FanOut.Consolidate != nil
	runCtx, cancelTime := parallelContext(ctx, g.opts.FanOut.Timeout)
	fanCtx, cancelFail := context.WithCancelCause(runCtx)
	pr := &poolRun[T]{
		g: g, run: run, rawInput: rawInput, collectorTip: run.Base, needParts: needParts,
		states: make([]uint8, n), readyBuf: make([]int, 0, limit),
		results: make([]Result[T], n), errs: make([]error, n),
		limit: limit, doneCh: make(chan poolDone[T], limit),
		runCtx: runCtx, cancelTime: cancelTime, fanCtx: fanCtx, cancelFail: cancelFail,
	}
	if needParts {
		pr.inputs = make([]T, n)
		pr.bases = make([]string, n)
		pr.parts = make([]Part, n)
	}
	return pr
}

func (p *poolRun[T]) close() {
	p.cancelFail(nil)
	p.cancelTime()
}

func (p *poolRun[T]) schedule() (poolDone[T], bool, error) {
	p.readyBuf = p.readyBuf[:0]
	for _, idx := range p.g.topo.order {
		if p.states[idx] != nodePending || !p.depsPassed(idx) || p.ownsLocked(idx, p.readyBuf) {
			continue
		}
		if p.halted || p.fanCtx.Err() != nil {
			p.markCanceled(idx, cmp.Or(p.fanCtx.Err(), context.Canceled))
			continue
		}
		if p.running+len(p.readyBuf) < p.limit {
			p.readyBuf = append(p.readyBuf, idx)
		}
	}
	if p.running == 0 && len(p.readyBuf) == 1 {
		idx := p.readyBuf[0]
		nb, inVal, err := p.nodeBrief(idx)
		if err != nil {
			return poolDone[T]{}, false, err
		}
		p.recordLaunch(idx, nb.Base, inVal)
		res, runErr := p.g.steps[idx].Run(p.fanCtx, nb)
		return poolDone[T]{idx: idx, res: res, err: runErr}, true, nil
	}
	for _, idx := range p.readyBuf {
		nb, inVal, err := p.nodeBrief(idx)
		if err != nil {
			return poolDone[T]{}, false, err
		}
		p.launch(idx, nb, inVal)
	}
	return poolDone[T]{}, false, nil
}

func (p *poolRun[T]) depsPassed(idx int) bool {
	for _, parent := range p.g.topo.parents[idx] {
		if p.states[parent] != nodePassed {
			return false
		}
	}
	return true
}

func (p *poolRun[T]) ownsLocked(idx int, staged []int) bool {
	cand := p.g.specs[idx]
	if cand.ReadOnly {
		return false
	}
	return hasActiveConflict(p.states, staged, func(otherIdx int) bool {
		return p.pairConflicts(otherIdx, cand)
	})
}

func (p *poolRun[T]) pairConflicts(otherIdx int, cand subagents.Brief) bool {
	other := p.g.specs[otherIdx]
	if other.ReadOnly {
		return false
	}
	if len(overlapEvidence(other.Owns, cand.Owns)) > 0 {
		return true
	}
	return p.g.r.cfg.CheckOwns([]subagents.Brief{other, cand}) != nil
}

func (p *poolRun[T]) nodeBrief(idx int) (Brief[T], T, error) {
	nodeRun := copyBrief(p.run)
	if p.collectorTip != "" {
		nodeRun.Base = p.collectorTip
	}
	_, takesRaw := any(p.g.steps[idx]).(rawInputAcceptor)
	parents := p.g.topo.parents[idx]
	var inVal T
	if len(parents) == 0 {
		if (!takesRaw || p.needParts) && !bytes.Equal(p.rawInput, []byte("{}")) {
			if err := json.Unmarshal(p.rawInput, &inVal); err != nil {
				return Brief[T]{}, inVal, fmt.Errorf("pattern: copy input: %w", err)
			}
		}
		if takesRaw {
			return Brief[T]{Brief: nodeRun, rawInput: p.rawInput}, inVal, nil
		}
		return Brief[T]{Brief: nodeRun, Input: inVal}, inVal, nil
	}
	folded := p.results[parents[0]].Output
	for _, dep := range parents[1:] {
		var err error
		if folded, err = p.g.opts.FanOut.Merge(folded, p.results[dep].Output); err != nil {
			return Brief[T]{}, inVal, &MergeError{Index: dep, Err: err}
		}
	}
	p.appendParentContext(&nodeRun, parents)
	raw, err := json.Marshal(folded)
	if err != nil {
		return Brief[T]{}, inVal, fmt.Errorf("pattern: copy input: %w", err)
	}
	if !takesRaw || p.needParts {
		if err := json.Unmarshal(raw, &inVal); err != nil {
			return Brief[T]{}, inVal, fmt.Errorf("pattern: copy input: %w", err)
		}
	}
	if takesRaw {
		return Brief[T]{Brief: nodeRun, rawInput: raw}, inVal, nil
	}
	return Brief[T]{Brief: nodeRun, Input: inVal}, inVal, nil
}

func (p *poolRun[T]) appendParentContext(nodeRun *subagents.Brief, parents []int) {
	var extra []string
	for _, dep := range parents {
		hb, ok := any(p.results[dep].Output).(subagents.Handback)
		if !ok {
			continue
		}
		key := p.g.topo.keys[dep]
		if s := strings.TrimSpace(hb.Summary); s != "" {
			extra = append(extra, fmt.Sprintf("Predecessor %s: %s", key, s))
		}
		for _, ch := range hb.Changes {
			if a := strings.TrimSpace(ch.Assumption); a != "" {
				extra = append(extra, fmt.Sprintf("Predecessor %s (%s): %s", key, ch.File, a))
			}
		}
	}
	if len(extra) > 0 {
		nodeRun.Context = slices.Concat(nodeRun.Context, extra)
	}
}

func (p *poolRun[T]) recordLaunch(idx int, base string, inVal T) {
	p.states[idx] = nodeRunning
	if p.needParts {
		p.inputs[idx] = inVal
		p.bases[idx] = base
	}
	p.running++
}

func (p *poolRun[T]) launch(idx int, nb Brief[T], inVal T) {
	p.recordLaunch(idx, nb.Base, inVal)
	step := p.g.steps[idx]
	go func() {
		res, err := step.Run(p.fanCtx, nb)
		p.doneCh <- poolDone[T]{idx: idx, res: res, err: err}
	}()
}

func (p *poolRun[T]) settle(done poolDone[T]) {
	p.running--
	idx := done.idx
	p.results[idx], p.errs[idx] = done.res, done.err
	if p.needParts {
		p.parts[idx] = p.g.part(idx, p.bases[idx], p.inputs[idx], done.res, done.err)
	}
	if done.err == nil && done.res.Status != status.ResultFailed {
		p.landPatch(idx)
	}
	if p.errs[idx] == nil && p.results[idx].Status != status.ResultFailed {
		p.states[idx] = nodePassed
		return
	}
	p.states[idx] = nodeFailed
	if p.g.opts.FanOut.Policy == FailFast {
		p.halted = true
		p.cancelFail(errFailFast)
		for i, st := range p.states {
			if st == nodePending {
				p.markCanceled(i, context.Canceled)
			}
		}
		return
	}
	p.blockSubtree(idx, p.g.topo.keys[idx])
}

func (p *poolRun[T]) landPatch(idx int) {
	if p.g.specs[idx].ReadOnly || strings.TrimSpace(p.results[idx].Patch) == "" || p.g.opts.Land == nil {
		return
	}
	nextTip, out, err := p.g.opts.Land(p.runCtx, idx, p.parts[idx])
	out.Index = idx
	p.parts[idx].Outcome = out
	p.results[idx].Leaves = []subagents.LeafOutcome{out}
	if err != nil {
		p.fatalErr = fmt.Errorf("pattern: land node %d: %w", idx, err)
		p.results[idx].Status = status.ResultFailed
		return
	}
	if out.Apply != status.ApplyApplied && out.Apply != status.ApplyEmpty {
		p.results[idx].Status = status.ResultFailed
		p.results[idx].Err = out.Err
		return
	}
	if nextTip != "" {
		p.collectorTip = nextTip
	}
}

func (p *poolRun[T]) markCanceled(idx int, cause error) {
	p.states[idx] = nodeCanceled
	p.results[idx] = failed[T]("", status.ErrCanceled, cause)
	if p.needParts {
		var zero T
		p.parts[idx] = p.g.part(idx, p.collectorTip, zero, p.results[idx], nil)
	}
}

func (p *poolRun[T]) blockSubtree(idx int, failedKey string) {
	cause := fmt.Errorf("skipped: upstream dependency %s failed", failedKey)
	walkPendingSubtree(p.g.topo.children, p.states, idx, func(child int) {
		p.states[child] = nodeBlocked
		p.results[child] = failed[T]("", status.ErrCanceled, cause)
		if p.needParts {
			var zero T
			p.parts[child] = p.g.part(child, p.collectorTip, zero, p.results[child], nil)
		}
	})
}
