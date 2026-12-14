// Package exec supervises one dispatch: it walks the route hops, runs the watchdogs and writes the record.
package exec

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

// RecordSchema is the dispatch record version written to <dir>/<DispatchID>.json.
const RecordSchema = 2

// Drivers finds the driver for one agent and runner; the caller builds it so dispatch never imports driver packages.
type Drivers interface {
	Lookup(agent route.AgentID, runner route.Runner) (subagents.Driver, bool)
}

// Sink receives each event after it has been appended to the events file.
type Sink func(event.StreamEnvelope)

// PrepareFunc resolves a hop's access (endpoint, proxy token, env) before its driver starts.
type PrepareFunc func(ctx context.Context, spec subagents.LaunchSpec) (subagents.LaunchSpec, error)

// HolderFunc optionally takes ownership of an idle SessionHandle after a successful hop; held=true skips Close.
type HolderFunc func(trace subagents.Trace, h subagents.SessionHandle) (held bool, err error)

// Supervisor runs dispatches whose records and event logs live in one directory.
type Supervisor struct {
	dir     string
	drivers Drivers
	sink    Sink
	prepare PrepareFunc
	holder  HolderFunc
	grace   time.Duration
	pause   time.Duration    // first wait before a login is tried again; it doubles per try and is jittered
	retries int              // extra tries a one-hop standalone dispatch gets on its hop after a failure (WithRetries)
	scrub   *redact.Scrubber // caller-supplied secrets beyond the launch environment; nil adds none
}

// New returns a supervisor writing records under dir; sink may be nil.
func New(dir string, drivers Drivers, sink Sink) *Supervisor {
	return &Supervisor{dir: dir, drivers: drivers, sink: sink, grace: 5 * time.Second, pause: 5 * time.Second}
}

// WithPrepare returns a copy that runs fn before each hop's driver starts.
func (s *Supervisor) WithPrepare(fn PrepareFunc) *Supervisor {
	c := *s
	c.prepare = fn
	return &c
}

// WithRetries returns a copy that tries a failed one-hop dispatch up to n more times on its route, each after a
// cooldown; n below 0 counts as 0.
func (s *Supervisor) WithRetries(n int) *Supervisor {
	c := *s
	c.retries = max(n, 0)
	return &c
}

// WithHolder returns a copy that offers finished handles to fn instead of closing them immediately.
func (s *Supervisor) WithHolder(fn HolderFunc) *Supervisor {
	c := *s
	c.holder = fn
	return &c
}

// RecordPath is where the dispatch record lives.
func (s *Supervisor) RecordPath(id ids.DispatchID) string {
	return filepath.Join(s.dir, string(id)+".json")
}

// EventsPath is where the dispatch's event lines are appended.
func (s *Supervisor) EventsPath(id ids.DispatchID) string {
	return filepath.Join(s.dir, string(id)+".events.jsonl")
}

// HopTry is one hop the walker tried, oldest first.
type HopTry struct {
	N         int                   `json:"n"`
	Route     route.Resolved        `json:"route"`
	Started   bool                  `json:"started"`
	Status    status.DispatchStatus `json:"status"`
	ErrorKind status.ErrorKind      `json:"error_kind,omitempty"`
	Error     string                `json:"error,omitempty"`
	Usage     meter.Usage           `json:"usage,omitzero"`
}

// Result is the terminal record, the completion handed to the owner, and which hop produced them.
type Result struct {
	Record     subagents.Dispatch   `json:"record"`
	Completion subagents.Completion `json:"completion"`
	Hop        int                  `json:"hop"` // 1-based hop whose outcome is the record's
	Tries      []HopTry             `json:"tries"`
	Unusual    TakeoverNote         `json:"unusual,omitempty"` // set by Takeover only
}

// dispatchRun holds the state of one Run call.
type dispatchRun struct {
	sup              *Supervisor
	spec             subagents.LaunchSpec
	rec              subagents.Dispatch
	log              *os.File
	logBuf           *bufio.Writer
	lastFlush        time.Time
	scrub            *redact.Scrubber // nil when the dispatch has nothing to mask
	deadline         time.Time
	lastUsageSave    time.Time
	lastProgressSave time.Time
	dirtySnap        analyze.DirtySnapshot
	ioErrs           []error
}

// Run supervises spec over hops in order; its error reports record I/O only, and Result is valid either way.
func (s *Supervisor) Run(ctx context.Context, spec subagents.LaunchSpec, hops []route.Resolved) (Result, error) {
	id := spec.Trace.Dispatch
	if id == "" || len(hops) == 0 {
		return Result{}, errors.New("exec: a dispatch id in the trace and at least one hop are required")
	}
	if spec.Role == subagents.RoleReviewer {
		for _, hop := range hops {
			if hop.Runner != subagents.ReviewerRunner {
				return Result{}, fmt.Errorf("read-only reviewer requires the %s runner; got %q", subagents.ReviewerRunner, hop.Runner)
			}
		}
		spec.ReadOnly, spec.Tools, spec.Abilities, spec.SessionID = true, false, nil, ""
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return Result{}, fmt.Errorf("exec: create record dir: %w", err)
	}
	log, err := os.OpenFile(s.EventsPath(id), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return Result{}, fmt.Errorf("exec: open events: %w", err)
	}
	start := time.Now()
	scrub := scrubberFor(spec.Env, s.scrub)
	rec, err := baseRecord(spec, hops[0], start, scrub)
	rec.Head = workdirHead(ctx, spec.Workdir)
	r := &dispatchRun{
		sup: s, spec: spec, log: log, logBuf: bufio.NewWriterSize(log, 16<<10), lastProgressSave: start,
		lastFlush: start, rec: rec, scrub: scrub,
	}
	if err != nil {
		r.collect(fmt.Errorf("exec: start token: %w", err))
	}
	if spec.Budget.Deadline > 0 {
		r.deadline = start.Add(spec.Budget.Deadline)
	}
	r.save()
	if (spec.Tools || spec.ReadOnly) && spec.Workdir != "" {
		r.dirtySnap = analyze.SnapshotDirty(ctx, spec.Workdir)
	}
	out, tries := r.walk(ctx, hops)
	out, tries = r.settleAnswer(ctx, out, tries)
	res := r.finish(ctx, out, tries, start)
	r.flushLog()
	r.collect(log.Close())
	return res, errors.Join(r.ioErrs...)
}

// walk tries the hops in order; a standalone dispatch with one hop gets that hop up to retries more times.
func (r *dispatchRun) walk(ctx context.Context, hops []route.Resolved) (hopOutcome, []HopTry) {
	t := r.spec.Trace
	// A stage, a step or a takeover has its own retry loop; a second one here would multiply the tries.
	extra := 0
	if len(hops) == 1 && t.Stage == "" && t.Step == "" && t.TakeoverOf == "" {
		extra = r.sup.retries
	}
	var out hopOutcome
	tries := make([]HopTry, 0, len(hops)+extra)
	for i := 0; i < len(hops)+extra; i++ {
		hop := hops[min(i, len(hops)-1)]
		if i > 0 && !r.cooldown(ctx, hop, tries) {
			break
		}
		out = r.hop(ctx, i+1, hop)
		out.try.Usage = out.usage
		tries = append(tries, out.try)
		if (i+1 < len(hops) && !out.movable(ctx)) || (i+1 >= len(hops) && !out.repeatable(ctx)) {
			break
		}
	}
	return out, tries
}

// cooldown waits before a login that already failed in this dispatch is tried again; another login starts at once.
func (r *dispatchRun) cooldown(ctx context.Context, next route.Resolved, tries []HopTry) bool {
	n, last := 0, tries[len(tries)-1]
	for _, t := range tries {
		if t.Route.Login == next.Login {
			n, last = n+1, t // the wait follows what this login last failed with, not another login's error
		}
	}
	if n == 0 || r.sup.pause <= 0 {
		return ctx.Err() == nil
	}
	d := r.sup.pause << min(n-1, 4)
	if last.ErrorKind == status.ErrRateLimit {
		d *= 6 // a rate limit clears in tens of seconds, not seconds
	}
	d = d/2 + rand.N(d/2+1)
	if !r.deadline.IsZero() && time.Now().Add(d).After(r.deadline) {
		return false // the deadline would end the retry before it starts
	}
	var st stream // the note goes to the event log only; it is no part of either try's output
	r.take(subagents.StreamMsg{Timestamp: time.Now(), Kind: subagents.StreamStatus,
		Text: fmt.Sprintf("retry after %s cooldown (%s)", d.Round(time.Second), last.ErrorKind)}, &st)
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// collect keeps a non-nil record I/O error for Run's return.
func (r *dispatchRun) collect(err error) {
	if err != nil {
		r.ioErrs = append(r.ioErrs, err)
	}
}

// retryable lists the error kinds another route can fix.
func retryable(kind status.ErrorKind) bool {
	switch kind {
	case status.ErrAuth, status.ErrRateLimit, status.ErrQuota, status.ErrTransient, status.ErrTimeout:
		return true
	}
	return false
}

// repeatable reports that the same route may run again: a quota hold outlasts the wait, and a fatal error or a
// timeout never repeats on the same route (owner, 2026-12-13, D2).
func (o hopOutcome) repeatable(ctx context.Context) bool {
	if ctx.Err() != nil || o.try.Status != status.DispatchFailed || (o.limit != nil && o.limit.Budget != meter.BudgetStall) {
		return false
	}
	k := o.try.ErrorKind
	return retryable(k) && k != status.ErrQuota && k != status.ErrTimeout
}

// movable reports that the next hop may run: idle and deadline cutoffs keep their partial work instead.
func (o hopOutcome) movable(ctx context.Context) bool {
	if ctx.Err() != nil || o.try.Status == status.DispatchOK || o.try.Status == status.DispatchCanceled {
		return false
	}
	if !o.try.Started {
		return true
	}
	if o.limit != nil && o.limit.Budget != meter.BudgetStall {
		return false
	}
	return retryable(o.try.ErrorKind)
}
