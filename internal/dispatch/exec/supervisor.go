// Package exec supervises one dispatch: it walks the route hops, runs the watchdogs and writes the record.
package exec

import (
	"context"
	"errors"
	"fmt"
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

// Supervisor runs dispatches whose records and event logs live in one directory.
type Supervisor struct {
	dir     string
	drivers Drivers
	sink    Sink
	prepare PrepareFunc
	grace   time.Duration
	scrub   *redact.Scrubber // caller-supplied secrets beyond the launch environment; nil adds none
}

// New returns a supervisor writing records under dir; sink may be nil.
func New(dir string, drivers Drivers, sink Sink) *Supervisor {
	return &Supervisor{dir: dir, drivers: drivers, sink: sink, grace: 5 * time.Second}
}

// WithPrepare returns a copy that runs fn before each hop's driver starts.
func (s *Supervisor) WithPrepare(fn PrepareFunc) *Supervisor {
	c := *s
	c.prepare = fn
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
	sup       *Supervisor
	spec      subagents.LaunchSpec
	rec       subagents.Dispatch
	log       *os.File
	scrub     *redact.Scrubber // nil when the dispatch has nothing to mask
	deadline  time.Time
	lastSaved time.Time
	ioErrs    []error
}

// Run supervises spec over hops in order; its error reports record I/O only, and Result is valid either way.
func (s *Supervisor) Run(ctx context.Context, spec subagents.LaunchSpec, hops []route.Resolved) (Result, error) {
	id := spec.Trace.Dispatch
	if id == "" || len(hops) == 0 {
		return Result{}, errors.New("exec: a dispatch id in the trace and at least one hop are required")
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
	r := &dispatchRun{sup: s, spec: spec, log: log, rec: rec, scrub: scrub}
	if err != nil {
		r.collect(fmt.Errorf("exec: start token: %w", err))
	}
	if spec.Budget.Deadline > 0 {
		r.deadline = start.Add(spec.Budget.Deadline)
	}
	r.save()
	var out hopOutcome
	tries := make([]HopTry, 0, len(hops))
	for i, hop := range hops {
		out = r.hop(ctx, i+1, hop)
		tries = append(tries, out.try)
		if !out.movable(ctx) {
			break
		}
	}
	res := r.finish(ctx, out, tries, start)
	r.collect(log.Close())
	return res, errors.Join(r.ioErrs...)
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
