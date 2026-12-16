package status

// ContractState is where a dispatch contract stands.
type ContractState string

// Contract states: opened, working, verified, closed in order; failed from any state before closed.
const (
	ContractOpened   ContractState = "opened"
	ContractWorking  ContractState = "working"
	ContractVerified ContractState = "verified"
	ContractClosed   ContractState = "closed"
	ContractFailed   ContractState = "failed"
)

// IsValid reports one of the five values.
func (s ContractState) IsValid() bool {
	switch s {
	case ContractOpened, ContractWorking, ContractVerified, ContractClosed, ContractFailed:
		return true
	}
	return false
}

// Terminal reports closed or failed.
func (s ContractState) Terminal() bool { return s == ContractClosed || s == ContractFailed }

// GateStatus is where a plan decision stands; only a person or the owner session answers one.
type GateStatus string

// Gate statuses.
const (
	GateOpen     GateStatus = "open"
	GateAnswered GateStatus = "answered"
	GateDropped  GateStatus = "dropped"
)

// IsValid reports one of the three values.
func (s GateStatus) IsValid() bool { return s == GateOpen || s == GateAnswered || s == GateDropped }

// LaneStatus is where a worktree lane stands outside the land queue.
type LaneStatus string

// Lane statuses; ready means build, vet and review are done.
const (
	LaneOpen    LaneStatus = "open"
	LaneReady   LaneStatus = "ready"
	LaneRemoved LaneStatus = "removed"
)

// IsValid reports one of the three values.
func (s LaneStatus) IsValid() bool { return s == LaneOpen || s == LaneReady || s == LaneRemoved }

// LandStatus is where one queued lane tip stands.
type LandStatus string

// Land statuses.
const (
	LandQueued  LandStatus = "queued"
	LandLanding LandStatus = "landing"
	LandLanded  LandStatus = "landed"
	LandEjected LandStatus = "ejected"
)

// IsValid reports one of the four values.
func (s LandStatus) IsValid() bool {
	return s == LandQueued || s == LandLanding || s == LandLanded || s == LandEjected
}

// Terminal reports landed or ejected.
func (s LandStatus) Terminal() bool { return s == LandLanded || s == LandEjected }

// AskStatus is where an owner prompt stands.
type AskStatus string

// Ask statuses.
const (
	AskOpen   AskStatus = "open"
	AskClosed AskStatus = "closed"
)

// IsValid reports one of the two values.
func (s AskStatus) IsValid() bool { return s == AskOpen || s == AskClosed }
