package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// Transition is the append-only checkpoint. Nonaccepted completions never change projected state.
type Transition struct {
	Schema      int                   `json:"schema"`
	Seq         int64                 `json:"seq"`
	At          time.Time             `json:"at"`
	Trace       subagents.Trace       `json:"trace"`
	Kind        string                `json:"kind"`
	From        status.WorkStatus     `json:"from"`
	To          status.WorkStatus     `json:"to"`
	By          subagents.Actor       `json:"by"`
	Why         string                `json:"why,omitempty"`
	SHA         string                `json:"sha,omitempty"`
	Completion  *subagents.Completion `json:"completion,omitempty"`
	Disposition status.Disposition    `json:"disposition,omitempty"`
	Runner      *ResumeRunner         `json:"runner,omitempty"`
}

// UnmarshalJSON reads the legacy owner key into Runner when runner is absent.
func (t *Transition) UnmarshalJSON(b []byte) error {
	type plain Transition
	if err := json.Unmarshal(b, (*plain)(t)); err != nil {
		return err
	}
	var legacy struct {
		Owner *ResumeRunner `json:"owner"`
	}
	if err := json.Unmarshal(b, &legacy); err != nil {
		return err
	}
	if t.Runner == nil {
		t.Runner = legacy.Owner
	}
	return nil
}

// RunStatus is a rebuildable fold, with owner identity carried by the same log as work transitions.
type RunStatus struct {
	Integration *subagents.Integration          `json:"integration,omitempty"`
	Schema      int                             `json:"schema"`
	Run         ids.RunID                       `json:"run"`
	Seq         int64                           `json:"seq"`
	Runner      ResumeRunner                    `json:"runner"`
	Nodes       map[string]status.WorkStatus    `json:"nodes"`
	Active      map[string]subagents.Trace      `json:"active"`
	Completions map[string]subagents.Completion `json:"completions"`
	Updated     time.Time                       `json:"updated"`
}

// RunStore uses a short advisory transaction lock, never a lifetime lock or claim-based concurrency slot.
type RunStore struct {
	dir string
	run ids.RunID
}

func NewRunStore(stateDir string, run ids.RunID) (*RunStore, error) {
	if stateDir == "" || !run.IsValid() {
		return nil, errors.New("run store: state directory and valid run ID required")
	}
	return &RunStore{dir: filepath.Join(stateDir, "runs", string(run)), run: run}, nil
}

func (s *RunStore) Dir() string { return s.dir }

// FinishEvent is one step of a run's end phase (review, fix round, land); the transition log holds only node
// statuses, so these go to finish.jsonl beside it and never take part in replay.
type FinishEvent struct {
	Integration *subagents.Integration `json:"integration,omitempty"`
	Schema      int                    `json:"schema"`
	At          time.Time              `json:"at"`
	Phase       string                 `json:"phase"` // review | fix | land
	Round       int                    `json:"round,omitempty"`
	Seconds     float64                `json:"seconds"`
	Verdict     string                 `json:"verdict,omitempty"`
	Findings    int                    `json:"findings,omitempty"`
	PatchID     string                 `json:"patch_id,omitempty"`
	Changed     bool                   `json:"changed,omitempty"`
	Error       string                 `json:"error,omitempty"`
}

// AppendFinish stamps and appends one end-phase step, timed from start.
func (s *RunStore) AppendFinish(start time.Time, ev FinishEvent) error {
	now := time.Now().UTC()
	ev.Schema, ev.At, ev.Seconds = 1, now, now.Sub(start).Seconds()
	return statefile.AppendJSONL(filepath.Join(s.dir, "finish.jsonl"), ev, 0o600)
}

// TransitionsByOwner returns every logged transition under stateDir/runs whose trace owner is ref, reading only.
func TransitionsByOwner(stateDir string, ref ids.TaskRef) ([]Transition, error) {
	entries, err := os.ReadDir(filepath.Join(stateDir, "runs"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Transition
	var errs []error
	for _, e := range entries {
		id := ids.RunID(e.Name())
		if !e.IsDir() || !id.IsValid() {
			continue
		}
		found, err := ownerTransitions(stateDir, id, ref)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
			continue
		}
		out = append(out, found...)
	}
	return out, errors.Join(errs...)
}

func ownerTransitions(stateDir string, id ids.RunID, ref ids.TaskRef) ([]Transition, error) {
	s, err := NewRunStore(stateDir, id)
	if err != nil {
		return nil, err
	}
	state := s.empty()
	var out []Transition
	err = statefile.ScanJSONL(filepath.Join(s.dir, "log.jsonl"), func(e Transition) error {
		if err := fold(&state, e); err != nil {
			return err
		}
		if e.Trace.Owner == ref {
			out = append(out, e)
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return out, err
}

func (s *RunStore) empty() RunStatus {
	return RunStatus{Schema: 1, Run: s.run, Nodes: map[string]status.WorkStatus{},
		Active: map[string]subagents.Trace{}, Completions: map[string]subagents.Completion{}}
}

// Load replays the authoritative log and repairs a missing or stale status cache under the transaction lock.
func (s *RunStore) Load() (out RunStatus, err error) {
	err = s.locked(func() error {
		var e error
		out, e = s.replay()
		if e != nil {
			return e
		}
		return s.project(out)
	})
	return out, err
}

// Append fills sequence/time/from under the same lock as append and projection; ready is never persisted.
func (s *RunStore) Append(event Transition) error {
	return s.locked(func() error {
		snapshot, err := s.replay()
		if err != nil {
			return err
		}
		if snapshot.Runner.PID != 0 && snapshot.Runner.PID != os.Getpid() {
			return errors.New("run is owned by another process")
		}
		return s.appendLocked(snapshot, event)
	})
}

func (s *RunStore) appendLocked(snapshot RunStatus, event Transition) error {
	key, err := nodeKey(event.Trace, event.Kind, s.run)
	if err != nil {
		return err
	}
	event.Schema, event.Seq, event.At = 1, snapshot.Seq+1, time.Now().UTC()
	event.From = snapshot.Nodes[key]
	if event.From == "" {
		event.From = status.WorkPending
	}
	if event.By == "" {
		event.By = subagents.ActorPlan
	}
	if err := fold(&snapshot, event); err != nil {
		return err
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if len(raw) > 4<<20 {
		return errors.New("run event exceeds 4 MiB")
	}
	path := filepath.Join(s.dir, "log.jsonl")
	if err := fsx.AppendLine(path, raw, 0o600); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	return s.project(snapshot)
}

func (s *RunStore) replay() (RunStatus, error) {
	out := s.empty()
	if err := s.repairTail(); err != nil {
		return out, err
	}
	err := statefile.ScanJSONL(filepath.Join(s.dir, "log.jsonl"), func(e Transition) error { return fold(&out, e) })
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return out, err
}

// A crash can leave an unterminated final append. Only that tail is repaired; interior corruption remains an error.
func (s *RunStore) repairTail() (err error) {
	path := filepath.Join(s.dir, "log.jsonl")
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return repairLogTail(f, info.Size())
}

func repairLogTail(f *os.File, size int64) error {
	if size == 0 {
		return nil
	}
	tail := make([]byte, min(size, int64((4<<20)+1)))
	offset := size - int64(len(tail))
	if _, err := f.ReadAt(tail, offset); err != nil {
		return err
	}
	if tail[len(tail)-1] == '\n' {
		return nil
	}
	last := bytes.LastIndexByte(tail, '\n')
	if last < 0 && offset > 0 {
		return errors.New("run log has an oversized unterminated record")
	}
	if json.Valid(tail[last+1:]) {
		if _, err := f.WriteAt([]byte{'\n'}, size); err != nil {
			return err
		}
	} else if err := f.Truncate(offset + int64(last+1)); err != nil {
		return err
	}
	return f.Sync()
}

// SaveDefinition stores resolved definitions separately from the rebuildable runtime fold.
func (s *RunStore) SaveDefinition(run subagents.Run) error {
	if run.ID != s.run {
		return errors.New("run definition belongs to another store")
	}
	return s.locked(func() error {
		snapshot, err := s.replay()
		if err != nil {
			return err
		}
		if snapshot.Runner.PID != os.Getpid() {
			return errors.New("saving a definition requires run ownership")
		}
		run.Schema, run.RunnerPID, run.RunnerStart = 1, snapshot.Runner.PID, snapshot.Runner.StartTime
		run.Status = snapshot.Nodes[string(run.ID)]
		raw, err := json.MarshalIndent(run, "", "  ")
		if err != nil {
			return err
		}
		return fsx.WriteAtomic(filepath.Join(s.dir, "run.json"), append(raw, '\n'), 0o600)
	})
}

func (s *RunStore) project(snapshot RunStatus) error {
	raw, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(filepath.Join(s.dir, "status.json"), append(raw, '\n'), 0o600)
}

func fold(s *RunStatus, e Transition) error {
	key, err := nodeKey(e.Trace, e.Kind, s.Run)
	if err != nil {
		return err
	}
	if err := validateEvent(s, e, key); err != nil {
		return err
	}
	if e.Completion == nil || e.Disposition == status.DispositionAccepted {
		s.Nodes[key] = e.To
		if e.To == status.WorkRunning {
			s.Active[key] = e.Trace
		} else {
			delete(s.Active, key)
		}
		if e.Completion != nil {
			s.Completions[key] = *e.Completion
		}
	}
	if e.Runner != nil {
		s.Runner = *e.Runner
	}
	s.Seq, s.Updated = e.Seq, e.At
	return nil
}

func validateEvent(s *RunStatus, e Transition, key string) error {
	if !eventHeaderValid(s, e) {
		return fmt.Errorf("invalid run event sequence %d", e.Seq)
	}
	current := s.Nodes[key]
	if current == "" {
		current = status.WorkPending
	}
	if current != e.From {
		return fmt.Errorf("event %d: from %s differs from %s", e.Seq, e.From, current)
	}
	if e.Runner != nil {
		if err := validateRunnerEvent(e); err != nil {
			return err
		}
	}

	if e.Completion != nil {
		return validateCompletion(s, e, key, current)
	}
	if !legalMove(current, e.To, e.Runner != nil) {
		return fmt.Errorf("invalid transition %s -> %s", current, e.To)
	}
	return nil
}

func eventHeaderValid(s *RunStatus, e Transition) bool {
	return e.Schema == 1 && e.Seq == s.Seq+1 && e.To.Logged() && e.By.IsValid()
}

func validateRunnerEvent(e Transition) error {
	if e.Kind != "run" {
		return errors.New("runner change requires a run event")
	}
	if e.To != e.From {
		return errors.New("ownership events cannot change work state")
	}
	return nil
}

func validateCompletion(s *RunStatus, e Transition, key string, current status.WorkStatus) error {
	if !e.Disposition.IsValid() {
		return errors.New("completion missing disposition")
	}
	if e.Disposition != status.DispositionAccepted {
		return nil
	}
	if e.Kind != "step" || !e.Completion.Status.Terminal() {
		return errors.New("accepted completion must terminate a step attempt")
	}
	active, ok := s.Active[key]
	if !ok || active.Dispatch == "" || e.Completion.Trace != active || e.Trace != active {
		return errors.New("accepted completion does not match the active attempt")
	}
	if !legalMove(current, e.To, false) {
		return fmt.Errorf("invalid transition %s -> %s", current, e.To)
	}
	return nil
}

func legalMove(from, to status.WorkStatus, ownership bool) bool {
	if from == to {
		return ownership || from == status.WorkPending
	}
	if from == status.WorkPending && to == status.WorkRunning {
		return true
	} // ready is derived, not logged.
	return from.CanMoveTo(to)
}

func orderTraceValid(t subagents.Trace) bool { return t.Order.IsValid() && t.Order.Run() == t.Run }

func nodeKey(t subagents.Trace, kind string, run ids.RunID) (string, error) {
	if t.Run != run {
		return "", errors.New("trace names another run")
	}
	parts := []struct {
		key   string
		valid bool
		kind  string
	}{
		{string(t.Run), t.Run.IsValid(), "run"},
		{string(t.Order), orderTraceValid(t), "order"},
		{string(t.Stage), t.Stage.IsValid() && t.Stage.Order() == t.Order, "stage"},
		{string(t.Step), t.Step.IsValid() && t.Step.Stage() == t.Stage, "step"},
	}
	found := ""
	for _, part := range parts {
		if found != "" {
			if part.key != "" {
				return "", fmt.Errorf("%s trace contains descendant identity", kind)
			}
			continue
		}
		if !part.valid {
			return "", fmt.Errorf("invalid %s trace", kind)
		}
		if part.kind == kind {
			found = part.key
		}
	}
	if found == "" {
		return "", fmt.Errorf("unknown node kind %s", kind)
	}
	return found, nil
}

// ResumeRunner is a process identity, not merely a recyclable PID.
type ResumeRunner struct {
	PID       int    `json:"pid"`
	StartTime string `json:"start_time"`
}

func CurrentRunner() (ResumeRunner, error) {
	pid := os.Getpid()
	start, err := proc.StartTime(pid)
	return ResumeRunner{PID: pid, StartTime: start}, err
}

func (o ResumeRunner) Alive() bool { return proc.Alive(o.PID, o.StartTime) }

// Ownership reports a live holder without refusing or waiting on it. The caller coordinates with that holder.
type Ownership struct {
	Runner    ResumeRunner
	Acquired  bool
	Inherited bool
}

// Acquire atomically inherits dead owners; even a second caller in this process cannot steal a live run.
func (o ResumeRunner) Acquire(s *RunStore) (result Ownership, err error) {
	if !o.Alive() {
		return result, errors.New("resume: acquiring owner is not alive")
	}
	err = s.locked(func() error {
		snap, err := s.replay()
		if err != nil {
			return err
		}
		result.Runner = snap.Runner
		if snap.Runner.Alive() {
			return nil
		}
		state := snap.Nodes[string(s.run)]
		if state == "" {
			state = status.WorkPending
		}
		why := "claim"
		if snap.Runner.PID != 0 {
			why = "takeover"
		}
		event := Transition{Trace: subagents.Trace{Run: s.run}, Kind: "run", To: state, Why: why, Runner: &o}
		if err := s.appendLocked(snap, event); err != nil {
			return err
		}
		result = Ownership{Runner: o, Acquired: true, Inherited: why == "takeover"}
		return nil
	})
	return result, err
}

// Release changes only matching ownership, leaving work state available to the next owner.
func (o ResumeRunner) Release(s *RunStore) error {
	return s.locked(func() error {
		snap, err := s.replay()
		if err != nil {
			return err
		}
		if snap.Runner != o {
			return nil
		}
		state := snap.Nodes[string(s.run)]
		if state == "" {
			state = status.WorkPending
		}
		return s.appendLocked(snap, Transition{Trace: subagents.Trace{Run: s.run}, Kind: "run", To: state,
			Why: "release", Runner: &ResumeRunner{}})
	})
}

func (s *RunStore) locked(fn func() error) (err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	return fsx.WithFileLock(filepath.Join(s.dir, ".transaction.lock"), fn)
}
