package subagents

import (
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

// LaneRole distinguishes an editing lane from the lane collecting a phase's changes.
type LaneRole string

// Lane roles.
const (
	LaneWork      LaneRole = "work"
	LaneCollector LaneRole = "collector"
	LaneReview    LaneRole = "review"
)

// IsValid reports a defined lane role.
func (r LaneRole) IsValid() bool { return r == LaneWork || r == LaneCollector || r == LaneReview }

// Lane is worktree metadata; queue progress lives on LandItem, not Lane.Status.
type Lane struct {
	Schema    int               `json:"schema"`
	Name      ids.LaneName      `json:"name"`
	Trace     Trace             `json:"trace"`
	Path      string            `json:"path"`
	Branch    string            `json:"branch"`
	Base      string            `json:"base"`
	Target    string            `json:"target"`
	Session   string            `json:"session"`
	Route     *route.Resolved   `json:"route,omitempty"`
	Port      int               `json:"port,omitempty"`
	Owns      []string          `json:"owns,omitempty"`
	Role      LaneRole          `json:"role"`
	Parents   []ids.LaneName    `json:"parents,omitempty"`
	Status    status.LaneStatus `json:"status"`
	CreatedAt time.Time         `json:"created_at"`
}

// LandItem is one queued tip; re-queueing a lane creates another item and receipt.
type LandItem struct {
	Ref        ids.QueueRef            `json:"ref"`
	Lane       ids.LaneName            `json:"lane"`
	TipOID     string                  `json:"tip_oid"`
	BaseOID    string                  `json:"base_oid"`
	Parents    []ids.LaneName          `json:"parents,omitempty"`
	ParentTips map[ids.LaneName]string `json:"parent_tips,omitempty"`
	Status     status.LandStatus       `json:"status"`
	QueuedAt   time.Time               `json:"queued_at"`
}

// EjectReason names why an attempted landing did not land.
type EjectReason string

// Ejection reasons.
const (
	EjectConflict      EjectReason = "conflict"
	EjectGateFailed    EjectReason = "gate_failed"
	EjectReviewBlocked EjectReason = "review_blocked"
	EjectNewTests      EjectReason = "new_tests"
	EjectError         EjectReason = "error"
)

// IsValid reports a defined ejection reason.
func (r EjectReason) IsValid() bool {
	switch r {
	case EjectConflict, EjectGateFailed, EjectReviewBlocked, EjectNewTests, EjectError:
		return true
	}
	return false
}

// LandReceipt is the versioned result stored in git refs and the landed JSONL ledger, never Markdown.
type LandReceipt struct {
	Schema      int               `json:"schema"`
	Trace       Trace             `json:"trace"`
	Ref         ids.QueueRef      `json:"ref"`
	Lane        ids.LaneName      `json:"lane"`
	TipOID      string            `json:"tip_oid"`
	BeforeOID   string            `json:"before_oid"`
	AfterOID    string            `json:"after_oid,omitempty"`
	Result      status.LandStatus `json:"result"` // landed or ejected; not the lane's lifecycle status
	Reason      EjectReason       `json:"reason,omitempty"`
	Detail      string            `json:"detail,omitempty"`
	ResolverDir string            `json:"resolver_dir,omitempty"`
	At          time.Time         `json:"at"`
}
