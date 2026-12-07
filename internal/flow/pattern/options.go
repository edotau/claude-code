package pattern

import (
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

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
