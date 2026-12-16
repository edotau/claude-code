// Package status holds the one status vocabulary per kind of record (standard library only).
package status

// WorkStatus is where a run, order, stage, step or failure job stands.
type WorkStatus string

// Work statuses; ready is derived from dependencies and never logged, blocked is an open gate or hold.
const (
	WorkPending  WorkStatus = "pending"
	WorkReady    WorkStatus = "ready"
	WorkBlocked  WorkStatus = "blocked"
	WorkRunning  WorkStatus = "running"
	WorkPassed   WorkStatus = "passed"
	WorkFailed   WorkStatus = "failed"
	WorkStopped  WorkStatus = "stopped"
	WorkSkipped  WorkStatus = "skipped"
	WorkCanceled WorkStatus = "canceled"
)

// IsValid reports one of the nine values.
func (s WorkStatus) IsValid() bool {
	switch s {
	case WorkPending, WorkReady, WorkBlocked, WorkRunning, WorkPassed, WorkFailed, WorkStopped, WorkSkipped, WorkCanceled:
		return true
	}
	return false
}

// Terminal reports a status no work is in flight for and none is waiting to start.
func (s WorkStatus) Terminal() bool {
	switch s {
	case WorkPassed, WorkFailed, WorkStopped, WorkSkipped, WorkCanceled:
		return true
	}
	return false
}

// Logged reports a status that may be stored; WorkReady is computed on read.
func (s WorkStatus) Logged() bool { return s.IsValid() && s != WorkReady }

// CanMoveTo reports whether the state machine has an edge from s to next.
func (s WorkStatus) CanMoveTo(next WorkStatus) bool {
	if next == WorkCanceled {
		switch s {
		case WorkPending, WorkReady, WorkBlocked, WorkRunning:
			return true
		}
		return false
	}
	switch s {
	case WorkPending:
		return next == WorkReady || next == WorkBlocked || next == WorkSkipped
	case WorkBlocked:
		return next == WorkPending || next == WorkSkipped
	case WorkReady:
		return next == WorkRunning
	case WorkRunning:
		return next == WorkPassed || next == WorkFailed || next == WorkStopped
	case WorkFailed, WorkStopped:
		return next == WorkRunning
	case WorkPassed, WorkSkipped:
		return next == WorkPending
	}
	return false
}

// JobStatus is where a background job (memory update, dream, failure repair) stands.
type JobStatus string

// Job statuses share their words with WorkStatus so running and passed mean one thing everywhere.
const (
	JobPending JobStatus = "pending"
	JobRunning JobStatus = "running"
	JobPassed  JobStatus = "passed"
	JobFailed  JobStatus = "failed"
	JobStopped JobStatus = "stopped"
)

// IsValid reports one of the five values.
func (s JobStatus) IsValid() bool {
	switch s {
	case JobPending, JobRunning, JobPassed, JobFailed, JobStopped:
		return true
	}
	return false
}

// Terminal reports a finished job.
func (s JobStatus) Terminal() bool { return s == JobPassed || s == JobFailed || s == JobStopped }

// JobOutcome says what a passed job did; it is set only with JobPassed.
type JobOutcome string

// Job outcomes; fallback means the tools-on run did the work and the typed batch did not apply.
const (
	OutcomeChanged   JobOutcome = "changed"
	OutcomeUnchanged JobOutcome = "unchanged"
	OutcomeFallback  JobOutcome = "fallback"
)

// IsValid reports one of the three values.
func (o JobOutcome) IsValid() bool {
	return o == OutcomeChanged || o == OutcomeUnchanged || o == OutcomeFallback
}

// LoopExit says why a workflow loop or a pattern loop terminated.
type LoopExit string

// Loop exit reasons.
const (
	LoopMaxIter     LoopExit = "max_iter"
	LoopUntil       LoopExit = "until"
	LoopUnchanged   LoopExit = "unchanged"
	LoopStageFailed LoopExit = "stage_failed"
	LoopError       LoopExit = "error"
	LoopCanceled    LoopExit = "canceled"
)

// IsValid reports one of the six loop exit values.
func (e LoopExit) IsValid() bool {
	switch e {
	case LoopMaxIter, LoopUntil, LoopUnchanged, LoopStageFailed, LoopError, LoopCanceled:
		return true
	}
	return false
}
