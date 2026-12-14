// Package status holds the one status vocabulary per kind of record (standard library only).
package status

// WorkStatus is where a run, order, stage, step or failure job stands.
type WorkStatus string

// Work statuses. WorkReady is derived from dependencies and is never written to a log.
const (
	WorkPending  WorkStatus = "pending"  // defined; dependencies not yet passed
	WorkReady    WorkStatus = "ready"    // every dependency passed, no gate or hold
	WorkBlocked  WorkStatus = "blocked"  // an open gate, a hold, or a claim the owner chose to wait on
	WorkRunning  WorkStatus = "running"  // a dispatch is in flight or the owner is working it
	WorkPassed   WorkStatus = "passed"   // judged good
	WorkFailed   WorkStatus = "failed"   // judged not good; a repair or retry may follow
	WorkStopped  WorkStatus = "stopped"  // ended cleanly without a verdict
	WorkSkipped  WorkStatus = "skipped"  // never started because a dependency did not pass
	WorkCanceled WorkStatus = "canceled" // stopped on request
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
	JobPending JobStatus = "pending" // queued or dispatched, not started
	JobRunning JobStatus = "running" // a worker holds it
	JobPassed  JobStatus = "passed"  // finished; see JobOutcome
	JobFailed  JobStatus = "failed"  // finished with an error
	JobStopped JobStatus = "stopped" // canceled or superseded by a newer job with the same key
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

// Job outcomes.
const (
	OutcomeChanged   JobOutcome = "changed"   // files changed
	OutcomeUnchanged JobOutcome = "unchanged" // nothing to write
	OutcomeFallback  JobOutcome = "fallback"  // the tools-on run did the work; the typed batch did not apply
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
