package order

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// ResumeOwner is a process identity, not merely a recyclable PID.
type ResumeOwner struct {
	PID       int    `json:"pid"`
	StartTime string `json:"start_time"`
}

func CurrentOwner() (ResumeOwner, error) {
	pid := os.Getpid()
	start, err := proc.StartTime(pid)
	return ResumeOwner{PID: pid, StartTime: start}, err
}

func (o ResumeOwner) Alive() bool { return proc.Alive(o.PID, o.StartTime) }

// Ownership reports a live holder without refusing or waiting on it. The caller coordinates with that holder.
type Ownership struct {
	Owner     ResumeOwner
	Acquired  bool
	Inherited bool
}

// Acquire atomically inherits dead owners; even a second caller in this process cannot steal a live run.
func (o ResumeOwner) Acquire(s *RunStore) (result Ownership, err error) {
	if !o.Alive() {
		return result, errors.New("resume: acquiring owner is not alive")
	}
	err = s.locked(func() error {
		snap, err := s.replay()
		if err != nil {
			return err
		}
		result.Owner = snap.Owner
		if snap.Owner.Alive() {
			return nil
		}
		state := snap.Nodes[string(s.run)]
		if state == "" {
			state = status.WorkPending
		}
		why := "claim"
		if snap.Owner.PID != 0 {
			why = "takeover"
		}
		event := Transition{Trace: subagents.Trace{Run: s.run}, Kind: "run", To: state, Why: why, Owner: &o}
		if err := s.appendLocked(snap, event); err != nil {
			return err
		}
		result = Ownership{Owner: o, Acquired: true, Inherited: why == "takeover"}
		return nil
	})
	return result, err
}

// Release changes only matching ownership, leaving work state available to the next owner.
func (o ResumeOwner) Release(s *RunStore) error {
	return s.locked(func() error {
		snap, err := s.replay()
		if err != nil {
			return err
		}
		if snap.Owner != o {
			return nil
		}
		state := snap.Nodes[string(s.run)]
		if state == "" {
			state = status.WorkPending
		}
		return s.appendLocked(snap, Transition{Trace: subagents.Trace{Run: s.run}, Kind: "run", To: state,
			Why: "release", Owner: &ResumeOwner{}})
	})
}

func (s *RunStore) locked(fn func() error) (err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	return withRunLock(filepath.Join(s.dir, ".transaction.lock"), fn)
}
