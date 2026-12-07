// Package telemetry records observations about hooks and dispatches; overruns never stop work.
package telemetry

import (
	"errors"
	"math"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
)

// Event is the JSONL carrier; hook dimensions are Kind=hook, Name=module, SubKind=hook event.
type Event struct {
	Schema     int                   `json:"schema"`
	Timestamp  time.Time             `json:"at"`
	Kind       string                `json:"kind"`
	Name       string                `json:"name"`
	SubKind    string                `json:"sub_kind,omitempty"`
	ElapsedMS  float64               `json:"elapsed_ms"`
	Bytes      int                   `json:"bytes"`
	Items      []string              `json:"items,omitempty"` // section ids or note names offered; optional, schema stays 1
	Overrun    bool                  `json:"overrun,omitempty"`
	Error      string                `json:"error,omitempty"`   // Sanitized diagnostic text, never credentials.
	Detail     string                `json:"detail,omitempty"`  // A hook error's scrubbed, bounded message.
	Session    string                `json:"session,omitempty"` // Full session id; joins a row to session.json.
	Repo       string                `json:"repo,omitempty"`    // paths.RepoName of the hook's cwd; optional, so schema stays 1.
	DispatchID ids.DispatchID        `json:"dispatch,omitempty"`
	Agent      string                `json:"agent,omitempty"`
	Runner     string                `json:"runner,omitempty"`
	Model      string                `json:"model,omitempty"`
	Status     status.DispatchStatus `json:"status,omitempty"`
}

// HookTiming is one module's contribution to a hook invocation, including the bytes it added to the prompt.
type HookTiming struct {
	Module     string
	Event      string
	ElapsedMS  float64
	BytesAdded int
	Items      []string
	Overrun    bool
	Error      string
	Detail     string
	Session    string
	Repo       string
}

// DispatchTiming is one dispatch's observed wall time and outcome; Status uses the shared status vocabulary.
type DispatchTiming struct {
	DispatchID ids.DispatchID
	Agent      string
	Runner     string
	Model      string
	ElapsedMS  float64
	Status     status.DispatchStatus
}

// RecordHook preserves the module/event pair for per-hook p95 and byte-contribution reports.
func (r *Recorder) RecordHook(h HookTiming) error {
	return r.Record(hookEvent(h))
}

// RecordHooks appends a batch of hook timings under a single file open and flock.
func (r *Recorder) RecordHooks(hooks []HookTiming) error {
	if len(hooks) == 0 {
		return nil
	}
	events := make([]Event, len(hooks))
	for i, h := range hooks {
		events[i] = hookEvent(h)
	}
	return r.RecordBatch(events)
}

func hookEvent(h HookTiming) Event {
	return Event{
		Kind: "hook", Name: h.Module, SubKind: h.Event, ElapsedMS: h.ElapsedMS,
		Bytes: h.BytesAdded, Items: h.Items, Overrun: h.Overrun, Error: h.Error, Detail: h.Detail, Session: h.Session, Repo: h.Repo,
	}
}

// RecordDispatch retains the model and runner so reports do not mix different execution routes.
func (r *Recorder) RecordDispatch(d DispatchTiming) error {
	return r.Record(Event{
		Kind: "dispatch", Name: d.Agent, SubKind: d.Runner, ElapsedMS: d.ElapsedMS,
		DispatchID: d.DispatchID, Agent: d.Agent, Runner: d.Runner, Model: d.Model, Status: d.Status,
	})
}

func validateEvent(e Event) error {
	if strings.TrimSpace(e.Kind) == "" || strings.TrimSpace(e.Name) == "" {
		return errors.New("telemetry: kind and name are required")
	}
	if !validMeasurements(e) {
		return errors.New("telemetry: elapsed time and bytes must be finite and nonnegative")
	}
	if e.Status != "" && !e.Status.IsValid() {
		return errors.New("telemetry: invalid dispatch status")
	}
	if e.DispatchID != "" && !e.DispatchID.IsValid() {
		return errors.New("telemetry: invalid dispatch id")
	}
	return nil
}

func validMeasurements(e Event) bool {
	return e.ElapsedMS >= 0 && !math.IsNaN(e.ElapsedMS) && !math.IsInf(e.ElapsedMS, 0) && e.Bytes >= 0
}
