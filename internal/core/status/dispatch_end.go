package status

// DispatchStatus is where one dispatch, hop result, envelope, event or tree row stands.
type DispatchStatus string

// Dispatch statuses.
const (
	DispatchRunning  DispatchStatus = "running"
	DispatchOK       DispatchStatus = "ok"       // ran to its end and answered
	DispatchFailed   DispatchStatus = "failed"   // see the error kind and the budget
	DispatchCanceled DispatchStatus = "canceled" // stopped on request
	DispatchLost     DispatchStatus = "lost"     // the process is gone and left no terminal record
)

// IsValid reports one of the five values.
func (s DispatchStatus) IsValid() bool {
	switch s {
	case DispatchRunning, DispatchOK, DispatchFailed, DispatchCanceled, DispatchLost:
		return true
	}
	return false
}

// Terminal reports any status but running; a lost dispatch may still write ok or failed later.
func (s DispatchStatus) Terminal() bool { return s.IsValid() && s != DispatchRunning }

// CanMoveTo reports whether the state machine has an edge from s to next; "" is a record not yet written.
func (s DispatchStatus) CanMoveTo(next DispatchStatus) bool {
	switch s {
	case "":
		return next == DispatchRunning
	case DispatchRunning:
		return next.Terminal()
	case DispatchLost:
		return next == DispatchOK || next == DispatchFailed
	}
	return false
}

// ErrorKind says how a dispatch or an upstream call failed.
type ErrorKind string

// Error kinds.
const (
	ErrAuth      ErrorKind = "auth"
	ErrRateLimit ErrorKind = "rate_limit"
	ErrTransient ErrorKind = "transient"
	ErrFatal     ErrorKind = "fatal"
	ErrQuota     ErrorKind = "quota"
	ErrTimeout   ErrorKind = "timeout"
	ErrCanceled  ErrorKind = "canceled"
	ErrUsage     ErrorKind = "usage"
	ErrSchema    ErrorKind = "schema"
	ErrContext   ErrorKind = "context" // the prompt did not fit the model's context window
)

// IsValid reports one of the ten values.
func (k ErrorKind) IsValid() bool {
	switch k {
	case ErrAuth, ErrRateLimit, ErrTransient, ErrFatal, ErrQuota, ErrTimeout, ErrCanceled, ErrUsage, ErrSchema, ErrContext:
		return true
	}
	return false
}

// FailKind says what a failed dispatch blames.
type FailKind string

// Fail kinds.
const (
	FailAvailability FailKind = "availability"
	FailQuality      FailKind = "quality"
	FailPolicy       FailKind = "policy"
	FailCanceled     FailKind = "canceled"
)

// IsValid reports one of the four values.
func (k FailKind) IsValid() bool {
	return k == FailAvailability || k == FailQuality || k == FailPolicy || k == FailCanceled
}

// Disposition says what the owner did with a delivered completion.
type Disposition string

// Dispositions.
const (
	DispositionAccepted  Disposition = "accepted"
	DispositionStale     Disposition = "stale"
	DispositionDuplicate Disposition = "duplicate"
	DispositionInvalid   Disposition = "invalid"
)

// IsValid reports one of the four values.
func (d Disposition) IsValid() bool {
	switch d {
	case DispositionAccepted, DispositionStale, DispositionDuplicate, DispositionInvalid:
		return true
	}
	return false
}

// CancelPhase is a step of a dispatch's cancel machine.
type CancelPhase string

// Cancel phases, in order.
const (
	CancelCanceling CancelPhase = "canceling"
	CancelSignaled  CancelPhase = "signaled"
	CancelCanceled  CancelPhase = "canceled"
)

// IsValid reports one of the three values.
func (p CancelPhase) IsValid() bool {
	return p == CancelCanceling || p == CancelSignaled || p == CancelCanceled
}

// ResendPhase is a step of a dispatch's re-send machine.
type ResendPhase string

// Resend phases, in order.
const (
	ResendClaimed   ResendPhase = "claimed"
	ResendLaunching ResendPhase = "launching"
	ResendAdopted   ResendPhase = "adopted"
)

// IsValid reports one of the three values.
func (p ResendPhase) IsValid() bool {
	return p == ResendClaimed || p == ResendLaunching || p == ResendAdopted
}
