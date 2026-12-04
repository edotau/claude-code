package memo

import (
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
)

// OpKind names one mutation or maintenance operation on the memory bank.
type OpKind string

// Memory bank operation kinds.
const (
	OpUpsert  OpKind = "upsert"
	OpAppend  OpKind = "append"
	OpDelete  OpKind = "delete"
	OpPrune   OpKind = "prune"
	OpDistil  OpKind = "distil"
	OpReindex OpKind = "reindex"
)

// IsValid reports whether k is one of the six defined operation kinds.
func (k OpKind) IsValid() bool {
	switch k {
	case OpUpsert, OpAppend, OpDelete, OpPrune, OpDistil, OpReindex:
		return true
	}
	return false
}

// Op is one atomic change inside a memory write or maintenance batch.
type Op struct {
	Kind   OpKind `json:"kind"`
	Path   string `json:"path,omitempty"`
	Note   *Note  `json:"note,omitempty"`
	Entry  *Entry `json:"entry,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// IsValid reports whether the operation has a valid kind.
func (o Op) IsValid() bool { return o.Kind.IsValid() }

// Batch groups a set of memory operations executed together under a job or run.
type Batch struct {
	ID        string            `json:"id"`
	Run       ids.RunID         `json:"run,omitempty"`
	Dispatch  ids.DispatchID    `json:"dispatch,omitempty"`
	Ops       []Op              `json:"ops,omitempty"`
	Status    status.JobStatus  `json:"status"`
	Outcome   status.JobOutcome `json:"outcome,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

// IsValid reports whether the batch has an id, valid status and valid operations.
func (b Batch) IsValid() bool {
	if b.ID == "" || !b.Status.IsValid() {
		return false
	}
	for _, op := range b.Ops {
		if !op.IsValid() {
			return false
		}
	}
	return true
}

// Candidate is a raw captured learning (DECISION:, BUG:, NEXT:, NOTE:) pending reflection.
type Candidate struct {
	ID         string    `json:"id"`
	Kind       EntryKind `json:"kind"`
	Text       string    `json:"text"`
	Repo       string    `json:"repo,omitempty"`
	SourcePath string    `json:"source_path,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	CapturedAt time.Time `json:"captured_at"`
	Promoted   bool      `json:"promoted,omitempty"`
}

// IsValid reports whether the candidate has an id, valid entry kind and non-empty text.
func (c Candidate) IsValid() bool {
	return c.ID != "" && c.Kind.IsValid() && c.Text != ""
}
