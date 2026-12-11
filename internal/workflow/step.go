// Package pattern composes typed leaves into chains, bounded loops, branches and fan-outs behind one Run method.
package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// Brief is a step's run input: the run's dispatch fields and the typed input.
type Brief[In any] struct {
	subagents.Brief
	Input    In     // shadows subagents.Brief.Input, which a leaf fills with this value marshalled
	rawInput []byte // optional pre-marshalled JSON of Input supplied by FanOut to leaf steps
}

// Result is what a step delivered; a failure is a value (Status failed, Err set), not a Go error.
type Result[Out any] struct {
	ID      ids.DispatchID           `json:"id,omitempty"` // empty for a step made of several leaves
	Output  Out                      `json:"output"`
	Status  status.ResultStatus      `json:"status"`
	Done    bool                     `json:"done,omitempty"` // the leaf's typed hand-back asked a loop to end
	Patch   string                   `json:"patch,omitempty"`
	Touched []string                 `json:"touched,omitempty"`
	Err     *subagents.DispatchError `json:"err,omitempty"`
	// Leaves lists every leaf under the step in plan order, failures included.
	Leaves        []subagents.LeafOutcome  `json:"leaves"`
	Consolidation *subagents.Consolidation `json:"consolidation,omitempty"`
	Loop          *subagents.LoopOutcome   `json:"loop,omitempty"` // set by a loop step: why it ended, after how many rounds
}

// Step is the one entry point; every pattern returns a Step, so patterns compose.
// Run returns a Go error only when the step could not run as built (stop, slot timeout, merge conflict, bad plan).
type Step[In, Out any] interface {
	Run(ctx context.Context, b Brief[In]) (Result[Out], error)
}

// Specer exposes what a step may write, so a fan-out can check owns before any member starts.
// ok is false when the step cannot say; FanOut refuses such a member rather than skip the check.
type Specer interface {
	Spec() (spec subagents.Brief, ok bool)
}

// specOf reads a step's spec; a step built outside this package that does not implement Specer has none.
func specOf(step any) (subagents.Brief, bool) {
	s, ok := step.(Specer)
	if !ok {
		return subagents.Brief{}, false
	}
	return s.Spec()
}

// union folds the specs of steps that may run in one member into the one brief the owns check sees.
func union(specs ...subagents.Brief) subagents.Brief {
	u := subagents.Brief{Schema: subagents.BriefSchema, ReadOnly: true}
	for _, s := range specs {
		if s.ReadOnly {
			continue
		}
		u.ReadOnly = false
		u.Owns = appendUnique(u.Owns, s.Owns...)
		if u.Base == "" {
			u.Base = s.Base
		}
	}
	return u
}

// copyBrief deep-copies every non-empty slice and map of a brief, so no two leaves share backing storage.
func copyBrief(b subagents.Brief) subagents.Brief {
	b.Owns = slices.Clone(b.Owns)
	b.Context = slices.Clone(b.Context)
	b.RuledOut = slices.Clone(b.RuledOut)
	b.Recall = slices.Clone(b.Recall)
	if len(b.Route.Env) > 0 {
		b.Route.Env = maps.Clone(b.Route.Env)
	}
	b.Input = bytes.Clone(b.Input)
	return b
}

// clone deep-copies a typed input through JSON, the same encoding a leaf hands to its launch.
func clone[T any](v T) (T, error) {
	var out T
	raw, err := json.Marshal(v)
	if err != nil {
		return out, fmt.Errorf("pattern: copy input: %w", err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("pattern: copy input: %w", err)
	}
	return out, nil
}

// recast carries a result across a type change; the output is dropped because it has the wrong type.
func recast[Out, X any](r Result[X]) Result[Out] {
	return Result[Out]{
		ID: r.ID, Status: r.Status, Done: r.Done, Patch: r.Patch, Touched: r.Touched, Err: r.Err,
		Leaves: r.Leaves, Consolidation: r.Consolidation, Loop: r.Loop,
	}
}

// concatLeaves joins leaf lists in plan order and numbers them by position.
func concatLeaves(groups ...[]subagents.LeafOutcome) []subagents.LeafOutcome {
	total := 0
	for _, g := range groups {
		total += len(g)
	}
	out := make([]subagents.LeafOutcome, 0, total)
	for _, g := range groups {
		for _, o := range g {
			o.Index = len(out)
			o.Touched = slices.Clone(o.Touched)
			out = append(out, o)
		}
	}
	return out
}

// severity orders statuses; an unset status counts as ok because only a leaf sets one.
var severity = map[status.ResultStatus]int{status.ResultOK: 0, status.ResultPartial: 1, status.ResultFailed: 2}

// worse returns the status that delivered less.
func worse(a, b status.ResultStatus) status.ResultStatus {
	if severity[b] > severity[a] {
		return b
	}
	return a
}

// appendUnique appends the values not already present, keeping first-seen order.
func appendUnique(dst []string, values ...string) []string {
	for _, v := range values {
		if !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

// branch runs the one target its pick names.
type branch[K comparable, In, Out any] struct {
	pick    func(In) K
	all     []K
	targets map[K]Step[In, Out]
}

// Branch runs the target that pick names for the input; K is a Go enum and all lists every value of it.
// A value of all without a target, or a target whose key is not in all, is a construction error.
func Branch[K comparable, In, Out any](
	pick func(In) K, all []K, targets map[K]Step[In, Out],
) (Step[In, Out], error) {
	if pick == nil || len(all) == 0 {
		return nil, errors.New("pattern: branch needs a pick function and every value of its key")
	}
	for _, k := range all {
		if targets[k] == nil {
			return nil, fmt.Errorf("pattern: branch has no target for %v", k)
		}
	}
	for k := range targets {
		if !slices.Contains(all, k) {
			return nil, fmt.Errorf("pattern: branch target %v is not a value of its key", k)
		}
	}
	return branch[K, In, Out]{pick: pick, all: slices.Clone(all), targets: maps.Clone(targets)}, nil
}

// Run picks on a copy of the input, so pick cannot change what the target receives.
func (br branch[K, In, Out]) Run(ctx context.Context, b Brief[In]) (Result[Out], error) {
	in, err := clone(b.Input)
	if err != nil {
		return Result[Out]{Status: status.ResultFailed}, err
	}
	k := br.pick(in)
	target, ok := br.targets[k]
	if !ok {
		return Result[Out]{Status: status.ResultFailed}, fmt.Errorf("pattern: branch picked %v, which has no target", k)
	}
	return target.Run(ctx, b)
}

// Spec is what any target may write, since any may be picked.
func (br branch[K, In, Out]) Spec() (subagents.Brief, bool) {
	specs := make([]subagents.Brief, 0, len(br.all))
	ok := true
	for _, k := range br.all {
		s, has := specOf(br.targets[k])
		specs = append(specs, s)
		ok = ok && has
	}
	return union(specs...), ok
}

// chain runs first, then second on first's output.
type chain[A, B, C any] struct {
	first  Step[A, B]
	second Step[B, C]
}

// Chain runs first, then second on its output; the types meet at B, so a mismatched chain does not compile.
// A failed first step ends the chain; Patch and Touched are the last step's, Leaves lists both steps' leaves.
func Chain[A, B, C any](first Step[A, B], second Step[B, C]) Step[A, C] {
	return chain[A, B, C]{first: first, second: second}
}

// Run runs both steps in order; each mints its own dispatch ids.
func (c chain[A, B, C]) Run(ctx context.Context, b Brief[A]) (Result[C], error) {
	run := b.Brief
	run.ID = ""
	r1, err := c.first.Run(ctx, Brief[A]{Brief: run, Input: b.Input})
	if err != nil || r1.Status == status.ResultFailed {
		return recast[C](r1), err
	}
	r2, err := c.second.Run(ctx, Brief[B]{Brief: run, Input: r1.Output})
	r2.Leaves = concatLeaves(r1.Leaves, r2.Leaves)
	r2.Status = worse(r1.Status, r2.Status)
	r2.ID = ""
	return r2, err
}

// Spec is what either step may write.
func (c chain[A, B, C]) Spec() (subagents.Brief, bool) {
	s1, ok1 := specOf(c.first)
	s2, ok2 := specOf(c.second)
	return union(s1, s2), ok1 && ok2
}

// LoopOptions bounds a loop and says when it may end before the bound.
type LoopOptions[T any] struct {
	Bound   int           // the most rounds to run; below 1 fails at Run
	Timeout time.Duration // wall clock for all rounds together; zero leaves the limit to ctx
	// Until is read after every round that did not fail; true ends the loop, as a result's Done always does.
	Until func(round int, res Result[T]) (bool, error)
	// NextBase optionally resolves the git base of the next round, so a round that wrote starts from its result.
	NextBase func(ctx context.Context, round int, prev Result[T]) (string, error)
}

// loop runs body on its own output until a round ends it or the bound is reached.
type loop[T any] struct {
	body Step[T, T]
	opts LoopOptions[T]
}

// Loop runs body on its own output until a result is Done, fails, or bound rounds ran; a bound below 1 fails at Run.
// The result is the last round's, with every round's leaves; Done false after bound rounds says the bound ended it.
func Loop[T any](body Step[T, T], bound int) Step[T, T] {
	return LoopWith(body, LoopOptions[T]{Bound: bound})
}

// LoopWith is Loop with a stop condition, a wall-clock limit and a base per round; Result.Loop says how it ended.
func LoopWith[T any](body Step[T, T], opts LoopOptions[T]) Step[T, T] {
	return loop[T]{body: body, opts: opts}
}

// Run runs the rounds in order; each round's leaves mint their own dispatch ids.
func (l loop[T]) Run(ctx context.Context, b Brief[T]) (Result[T], error) {
	if l.opts.Bound < 1 {
		return Result[T]{Status: status.ResultFailed}, fmt.Errorf("pattern: loop bound %d is below 1", l.opts.Bound)
	}
	if l.opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, l.opts.Timeout)
		defer cancel()
	}
	run := b.Brief
	run.ID = ""
	in := b.Input
	var rounds [][]subagents.LeafOutcome
	var res Result[T]
	for round := 1; round <= l.opts.Bound; round++ {
		if ctx.Err() != nil { // no round starts on a spent context, so no dispatch is minted for it
			return interrupted(res, round-1, ctx.Err()), nil
		}
		var err error
		res, err = l.body.Run(ctx, Brief[T]{Brief: run, Input: in})
		rounds = append(rounds, res.Leaves)
		res.Leaves = concatLeaves(rounds...)
		exit, stop, err := l.stop(ctx, round, res, err)
		if !stop && round < l.opts.Bound {
			exit, stop, err = l.advance(ctx, round, res, &run)
		}
		if stop {
			res.Loop = &subagents.LoopOutcome{Exit: exit, Rounds: round}
			return res, err
		}
		in = res.Output
	}
	res.Loop = &subagents.LoopOutcome{Exit: status.LoopMaxIter, Rounds: l.opts.Bound}
	return res, nil
}

// stop reads one finished round: whether it ends the loop, and why.
func (l loop[T]) stop(ctx context.Context, round int, res Result[T], err error) (status.LoopExit, bool, error) {
	switch {
	case ctx.Err() != nil && (err != nil || res.Status == status.ResultFailed):
		return status.LoopCanceled, true, err // the spent context cut this round
	case err != nil:
		return status.LoopError, true, err
	case res.Status == status.ResultFailed:
		return status.LoopStageFailed, true, nil
	case res.Done:
		return status.LoopUntil, true, nil
	case l.opts.Until == nil:
		return "", false, nil
	}
	met, err := l.opts.Until(round, res)
	if err != nil {
		return status.LoopError, true, fmt.Errorf("pattern: loop until after round %d: %w", round, err)
	}
	return status.LoopUntil, met, nil
}

// advance moves the run brief to the next round's base when the loop has a NextBase.
func (l loop[T]) advance(ctx context.Context, round int, res Result[T], run *subagents.Brief) (status.LoopExit, bool, error) {
	if l.opts.NextBase == nil {
		return "", false, nil
	}
	base, err := l.opts.NextBase(ctx, round, res)
	if err != nil {
		return status.LoopError, true, fmt.Errorf("pattern: loop round %d next base: %w", round, err)
	}
	if base != "" {
		run.Base = base
	}
	return "", false, nil
}

// interrupted is the result of a loop cut between rounds: the last round's, no longer whole, or a failure before any.
func interrupted[T any](last Result[T], rounds int, cause error) Result[T] {
	if rounds == 0 {
		last = failed[T]("", kindOf(cause, status.ErrCanceled), cause)
		last.Leaves = nil // no leaf ran
	}
	last.Status = worse(last.Status, status.ResultPartial)
	last.Loop = &subagents.LoopOutcome{Exit: status.LoopCanceled, Rounds: rounds}
	return last
}

// Spec is what the body may write.
func (l loop[T]) Spec() (subagents.Brief, bool) { return specOf(l.body) }

// UntilFunc decides whether LoopWith should stop after round delivered res (true stops the loop).
type UntilFunc[T any] = func(round int, res Result[T]) (bool, error)

// UntilAll stops only when every non-nil condition returns true; returns false when no conditions are given.
func UntilAll[T any](conds ...UntilFunc[T]) UntilFunc[T] {
	return func(round int, res Result[T]) (bool, error) {
		checked := 0
		for _, c := range conds {
			if c == nil {
				continue
			}
			checked++
			ok, err := c(round, res)
			if err != nil || !ok {
				return false, err
			}
		}
		return checked > 0, nil
	}
}

// UntilAny stops as soon as any non-nil condition returns true.
func UntilAny[T any](conds ...UntilFunc[T]) UntilFunc[T] {
	return func(round int, res Result[T]) (bool, error) {
		for _, c := range conds {
			if c == nil {
				continue
			}
			ok, err := c(round, res)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	}
}

// UntilNot inverts cond; a nil cond never stops the loop.
func UntilNot[T any](cond UntilFunc[T]) UntilFunc[T] {
	return func(round int, res Result[T]) (bool, error) {
		if cond == nil {
			return false, nil
		}
		ok, err := cond(round, res)
		if err != nil {
			return false, err
		}
		return !ok, nil
	}
}

// UntilMatch stops when pred returns true for the round's typed output.
func UntilMatch[T any](pred func(T) bool) UntilFunc[T] {
	return func(_ int, res Result[T]) (bool, error) {
		return pred != nil && pred(res.Output), nil
	}
}

// UntilMinRounds prevents early exit until at least minRounds have completed, then evaluates cond.
func UntilMinRounds[T any](minRounds int, cond UntilFunc[T]) UntilFunc[T] {
	return func(round int, res Result[T]) (bool, error) {
		if round < minRounds || cond == nil {
			return false, nil
		}
		return cond(round, res)
	}
}

// UntilTokens stops once cumulative token usage across all leaves in res reaches or exceeds maxTokens.
// Stateless and safe to reuse across runs because LoopWith accumulates all rounds' leaves into res.Leaves.
func UntilTokens[T any](maxTokens int64) UntilFunc[T] {
	return func(_ int, res Result[T]) (bool, error) {
		if maxTokens <= 0 {
			return false, nil
		}
		var total meter.Usage
		for _, leaf := range res.Leaves {
			total = total.Add(leaf.Usage)
		}
		return total.TotalTokens() >= maxTokens, nil
	}
}

// UntilUnchanged stops when two consecutive rounds produce the same key (JSON-marshalled output when key is nil).
// Resets automatically at round 1 so a LoopWith step can be reused across sequential runs.
func UntilUnchanged[T any](key func(T) string) UntilFunc[T] {
	var mu sync.Mutex
	var prev string
	var hasPrev bool
	return func(round int, res Result[T]) (bool, error) {
		cur, err := outputKey(res.Output, key)
		if err != nil {
			return false, err
		}
		mu.Lock()
		defer mu.Unlock()
		if round <= 1 {
			prev, hasPrev = cur, true
			return false, nil
		}
		same := hasPrev && cur == prev
		prev, hasPrev = cur, true
		return same, nil
	}
}

func outputKey[T any](v T, key func(T) string) (string, error) {
	if key != nil {
		return key(v), nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
