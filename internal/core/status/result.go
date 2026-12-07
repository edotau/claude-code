package status

// ResultStatus is how much of a leaf's task its result delivers.
type ResultStatus string

// Result statuses.
const (
	ResultOK      ResultStatus = "ok"
	ResultPartial ResultStatus = "partial"
	ResultFailed  ResultStatus = "failed"
)

// IsValid reports one of the three values.
func (s ResultStatus) IsValid() bool {
	return s == ResultOK || s == ResultPartial || s == ResultFailed
}

// ApplyStatus is what happened when a leaf's patch was applied onto the base.
type ApplyStatus string

// Apply statuses.
const (
	ApplyApplied  ApplyStatus = "applied"
	ApplyConflict ApplyStatus = "conflict"
	ApplyRejected ApplyStatus = "rejected" // the patch touched paths the leaf does not own
	ApplyEmpty    ApplyStatus = "empty"    // the leaf changed nothing
)

// IsValid reports one of the four values.
func (s ApplyStatus) IsValid() bool {
	switch s {
	case ApplyApplied, ApplyConflict, ApplyRejected, ApplyEmpty:
		return true
	}
	return false
}
