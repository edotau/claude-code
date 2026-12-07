package meter

import (
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
)

// LimitScope is the window or node a limit counts usage over.
type LimitScope string

// Limit scopes.
const (
	ScopeDay      LimitScope = "day"
	ScopeWeek     LimitScope = "week"
	ScopeMonth    LimitScope = "month"
	ScopeSession  LimitScope = "session"
	ScopeDispatch LimitScope = "dispatch"
	ScopeStage    LimitScope = "stage" // above the dispatch: report only, M5 D5
	ScopeOrder    LimitScope = "order"
	ScopeRun      LimitScope = "run"
)

// Valid reports one of the eight scopes.
func (s LimitScope) Valid() bool {
	switch s {
	case ScopeDay, ScopeWeek, ScopeMonth, ScopeSession, ScopeDispatch, ScopeStage, ScopeOrder, ScopeRun:
		return true
	}
	return false
}

// LimitAction is what reaching a limit does.
type LimitAction string

// Limit actions. M5 D6: report only; nothing is held or refused on a limit.
const (
	ActionReport LimitAction = "report" // recorded and shown; nothing else happens
)

// Valid reports a known action.
func (a LimitAction) Valid() bool { return a == ActionReport }

// Limit is one typed cap; Ceiling is in the budget's unit and 0 means off.
type Limit struct {
	Name     string      `json:"name"`
	Budget   Budget      `json:"budget"`
	Scope    LimitScope  `json:"scope"`
	Provider string      `json:"provider,omitempty"` // empty = every provider
	Profile  string      `json:"profile,omitempty"`  // empty = every profile of the provider
	Ceiling  int64       `json:"ceiling"`
	WarnAt   int64       `json:"warn_at,omitempty"` // 0 = no warning level
	Action   LimitAction `json:"action"`
	Source   string      `json:"source,omitempty"` // where it was authored: default, overlay, env, persona, ...
}

// Off reports that the limit has no ceiling.
func (l Limit) Off() bool { return l.Ceiling <= 0 }

// Eval reads used against the limit over the window [start, end).
func (l Limit) Eval(used int64, start, end time.Time) LimitEval {
	e := LimitEval{Limit: l, Used: used, WindowStart: start, WindowEnd: end}
	if l.Off() {
		return e
	}
	e.Remaining = max(l.Ceiling-used, 0)
	e.Pct = float64(used) * 100 / float64(l.Ceiling)
	e.Exceeded = used >= l.Ceiling
	e.Warning = !e.Exceeded && l.WarnAt > 0 && used >= l.WarnAt
	return e
}

// LimitEval is a limit with its current reading over one window.
type LimitEval struct {
	Limit       Limit     `json:"limit"`
	Used        int64     `json:"used"`
	Remaining   int64     `json:"remaining"`
	Pct         float64   `json:"pct"` // used as a percentage of the ceiling; 0 when the limit is off
	Exceeded    bool      `json:"exceeded,omitempty"`
	Warning     bool      `json:"warning,omitempty"` // at or past WarnAt and not yet exceeded
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
}

// Hit returns the stop detail for an exceeded reading, or false when the limit was not exceeded.
func (e LimitEval) Hit(at time.Time) (LimitHit, bool) {
	if !e.Exceeded {
		return LimitHit{}, false
	}
	return LimitHit{
		Budget:   e.Limit.Budget,
		Limit:    e.Limit.Ceiling,
		Observed: e.Used,
		Unit:     e.Limit.Budget.Unit(),
		Reason:   e.Limit.Name,
		At:       at,
	}, true
}

// LimitHit is the detail of a stop, carried beside the budget on dispatches, completions and envelopes.
type LimitHit struct {
	Budget   Budget    `json:"budget"`
	Limit    int64     `json:"limit"`
	Observed int64     `json:"observed"`
	Unit     string    `json:"unit"`
	Reason   string    `json:"reason,omitempty"`
	At       time.Time `json:"at"`
}

// Hold is a recorded pre-call estimate; under M5 D6 it informs only and never gates a call.
type Hold struct {
	ID              string         `json:"id"` // equals the call id it reserves for
	Provider        string         `json:"provider"`
	Profile         string         `json:"profile,omitempty"`
	Dispatch        ids.DispatchID `json:"dispatch,omitempty"`
	EstimatedMicros MicroUSD       `json:"est_micros"`
	Action          LimitAction    `json:"action"`
	CreatedAt       time.Time      `json:"at"`
	ReleasedAt      time.Time      `json:"released_at,omitzero"`
}

// Open reports that the hold has not been released.
func (h Hold) Open() bool { return h.ReleasedAt.IsZero() }
