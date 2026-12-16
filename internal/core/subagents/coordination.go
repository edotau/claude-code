package subagents

import (
	"encoding/json"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
)

// ClaimKind determines whether a claim's subject is a file path, an OrderID, a lane name or a session id.
type ClaimKind string

// Claim subjects. Concurrency slots are deliberately not claims (C11).
const (
	ClaimFile    ClaimKind = "file"
	ClaimOrder   ClaimKind = "order"
	ClaimLane    ClaimKind = "lane"
	ClaimSession ClaimKind = "session"
)

// IsValid reports a defined claim kind.
func (k ClaimKind) IsValid() bool {
	return k == ClaimFile || k == ClaimOrder || k == ClaimLane || k == ClaimSession
}

// Claim reports who is working on a subject; it never reserves or counts a concurrency slot.
type Claim struct {
	Schema      int       `json:"schema"`
	Kind        ClaimKind `json:"kind"`
	Subject     string    `json:"subject"`
	Holder      string    `json:"holder"`
	AgentID     string    `json:"agent_id,omitempty"` // opaque subagent or dispatch ID, not route.AgentID
	Trace       *Trace    `json:"trace,omitempty"`
	At          time.Time `json:"at"`
	HolderStart string    `json:"holder_start,omitempty"`
	Released    bool      `json:"released,omitempty"` // releases the earlier matching kind, subject and holder
}

// UnmarshalJSON decodes a claim and maps a legacy owner_start row onto HolderStart.
func (c *Claim) UnmarshalJSON(b []byte) error {
	type plain Claim
	aux := struct {
		*plain
		LegacyOwnerStart string `json:"owner_start,omitempty"`
	}{plain: (*plain)(c)}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	if c.HolderStart == "" {
		c.HolderStart = aux.LegacyOwnerStart
	}
	return nil
}

// MessageType identifies a coordination message's purpose.
type MessageType string

// Coordination message types; progress belongs to dispatch activity, not a new heartbeat protocol.
const (
	MessageNote       MessageType = "note"
	MessageStatus     MessageType = "status"
	MessageDone       MessageType = "done"
	MessageQuestion   MessageType = "question"
	MessageAnswer     MessageType = "answer"
	MessageEscalation MessageType = "escalation"
	MessageOverlap    MessageType = "overlap"
	MessageFailure    MessageType = "failure"
)

// IsValid reports a defined coordination message type.
func (t MessageType) IsValid() bool {
	switch t {
	case MessageNote, MessageStatus, MessageDone, MessageQuestion,
		MessageAnswer, MessageEscalation, MessageOverlap, MessageFailure:
		return true
	}
	return false
}

// Message is the shared record for chat logs and per-session notices; Re links an answer to its question.
type Message struct {
	Schema int           `json:"schema"`
	ID     ids.MessageID `json:"id"`
	Seq    int64         `json:"seq"`
	At     time.Time     `json:"at"`
	From   string        `json:"from"`
	To     string        `json:"to,omitempty"`
	Type   MessageType   `json:"type"`
	Trace  *Trace        `json:"trace,omitempty"`
	Re     ids.MessageID `json:"re,omitempty"`
	Text   string        `json:"text"`
	Files  []MsgFile     `json:"files,omitempty"`
}

// MsgFile references an attachment without embedding its bytes in the message log.
type MsgFile struct {
	Path string `json:"path"`
	Name string `json:"name,omitempty"`
}

// Ask records an owner prompt; closed replaces the ambiguous legacy done state.
type Ask struct {
	Schema  int              `json:"schema"`
	At      time.Time        `json:"at"`
	Session string           `json:"session"`
	ID      ids.AskID        `json:"id"`
	Text    string           `json:"text"`
	Status  status.AskStatus `json:"status"`
}

// FailureKind identifies the subsystem reporting a failure.
type FailureKind string

// Failure sources retained by the orchestration catalog.
const (
	FailureAudit             FailureKind = "audit"
	FailureLaneGate          FailureKind = "lane_gate"
	FailurePlanVerify        FailureKind = "plan_verify"
	FailureBench             FailureKind = "bench"
	FailureDispatch          FailureKind = "dispatch"
	FailureContract          FailureKind = "contract"
	FailureProxyDown         FailureKind = "proxy_down"
	FailureProxy5xx          FailureKind = "proxy_5xx"
	FailureHookP95           FailureKind = "hook_p95"
	FailureOverlayUnknownKey FailureKind = "overlay_unknown_key"
)

// IsValid reports a defined failure source.
func (k FailureKind) IsValid() bool {
	switch k {
	case FailureAudit, FailureLaneGate, FailurePlanVerify, FailureBench, FailureDispatch,
		FailureContract, FailureProxyDown, FailureProxy5xx, FailureHookP95, FailureOverlayUnknownKey:
		return true
	}
	return false
}

// Failure is a versioned failure-log row; ID is the reporter's stable dedup key.
type Failure struct {
	Schema  int               `json:"schema"`
	ID      string            `json:"id"`
	Kind    FailureKind       `json:"kind"`
	Subject string            `json:"subject"`
	Summary string            `json:"summary"`
	Log     string            `json:"log,omitempty"`
	At      time.Time         `json:"at"`
	Seq     int64             `json:"seq"`
	Repo    string            `json:"repo,omitempty"`
	Trace   *Trace            `json:"trace,omitempty"`
	Job     ids.DispatchID    `json:"job,omitempty"`
	State   status.WorkStatus `json:"state"`
}
