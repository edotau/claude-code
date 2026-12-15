package subagents

import (
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

// ConsolidationSchema is the version of the Consolidation shape.
const ConsolidationSchema = 1

// DispatchError is a dispatch failure carried as a value: which dispatch, what kind, and the message.
type DispatchError struct {
	ID      ids.DispatchID   `json:"id"`
	Kind    status.ErrorKind `json:"kind"`
	Message string           `json:"message"`
	Cause   error            `json:"-"`
}

// Error renders the failure as one line.
func (e *DispatchError) Error() string {
	return "dispatch " + string(e.ID) + ": " + string(e.Kind) + ": " + e.Message
}

// Unwrap returns the typed error behind the failure, kept in process only.
func (e *DispatchError) Unwrap() error { return e.Cause }

// ConflictHunk is one hunk of a patch that did not apply.
type ConflictHunk struct {
	File   string `json:"file"`
	Header string `json:"header"`
}

// MergeConflict says why a leaf's patch did not apply onto its base.
type MergeConflict struct {
	ID    ids.DispatchID `json:"id"`
	Base  string         `json:"base"`
	Files []string       `json:"files"`
	Hunks []ConflictHunk `json:"hunks,omitempty"`
}

// LeafOutcome is what one fanned-out leaf delivered and how its patch landed.
type LeafOutcome struct {
	Index      int                 `json:"index"`
	ID         ids.DispatchID      `json:"id"`
	Status     status.ResultStatus `json:"status"`
	Apply      status.ApplyStatus  `json:"apply"`
	Route      route.Resolved      `json:"route"`
	Usage      meter.Usage         `json:"usage"`
	Handback   *Handback           `json:"handback,omitempty"` // the leaf's own hand-back, so a coordinator can tell leaves apart
	Touched    []string            `json:"touched,omitempty"`  // paths the patch changed
	Outside    []string            `json:"outside,omitempty"`  // changed paths the leaf does not own
	Conflict   *MergeConflict      `json:"conflict,omitempty"`
	Err        *DispatchError      `json:"err,omitempty"`
	Redispatch ids.DispatchID      `json:"redispatch,omitempty"` // the retry that replaced this leaf
}

// Consolidation is the result of folding every leaf's patch onto one base, then gating and polishing it.
type Consolidation struct {
	Schema int                 `json:"schema"`
	Base   string              `json:"base"`
	Tip    string              `json:"tip,omitempty"`
	Status status.ResultStatus `json:"status"`
	Leaves []LeafOutcome       `json:"leaves"`
	Gate   []Check             `json:"gate,omitempty"`
	Polish *LeafOutcome        `json:"polish,omitempty"`
	// Formatted lists the paths the format step changed, committed as the consolidator's own change.
	Formatted []string `json:"formatted,omitempty"`
}

// LoopOutcome says how a bounded loop of dispatches ended and how many rounds it ran.
type LoopOutcome struct {
	Exit   status.LoopExit `json:"exit"`
	Rounds int             `json:"rounds"`
}
