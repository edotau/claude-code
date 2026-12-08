// Package pattern composes typed leaves into chains, bounded loops, branches and fan-outs behind one Run method.
package pattern

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/edotau/claude-code/internal/core/ids"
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
