package servers

import (
	"context"
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/ids"
)

// Warm workers share one proxy token across dispatches, so turns pass dispatch, try, and agent_type in headers.
const (
	HeaderDispatch      = "X-Harness-Dispatch"
	HeaderTry           = "X-Harness-Try"
	HeaderAgentType     = "X-Harness-Agent-Type"
	HeaderTargetProfile = "X-Harness-Target-Profile"
)

// Lease is one use of a leased server; /d/<Lease> proxies to Dispatch, Slot is empty when cold, Holder exit frees it.
type Lease struct {
	ID        string         `json:"id"`
	Lease     string         `json:"lease"`
	Dispatch  ids.DispatchID `json:"dispatch"`
	Owner     ids.TaskRef    `json:"owner,omitempty"`
	Try       int            `json:"try,omitempty"`
	AgentType string         `json:"agent_type,omitempty"`
	Profile   string         `json:"profile,omitempty"`
	Slot      string         `json:"slot"`
	Holder    Holder         `json:"holder"`
	Status    LeaseStatus    `json:"status"`
	Path      LeasePath      `json:"path,omitempty"`
}

// LeaseRequest asks for a guarded server session for one run; Env is the caller's full child environment.
type LeaseRequest struct {
	Dispatch  ids.DispatchID  `json:"dispatch"`
	Owner     ids.TaskRef     `json:"owner,omitempty"`
	Try       int             `json:"try,omitempty"`
	AgentType string          `json:"agent_type,omitempty"`
	Profile   string          `json:"profile,omitempty"`
	Bin       string          `json:"bin"`
	Dir       string          `json:"dir"`
	Env       []string        `json:"env"`
	Holder    Holder          `json:"holder"`
	Session   json.RawMessage `json:"session,omitempty"`
}

// LeaseGrant is a proven session; Password and Nonce are never recorded; check Nonce at ProofPath before attaching.
type LeaseGrant struct {
	Lease     Lease  `json:"lease"`
	Base      string `json:"base"`
	Password  string `json:"password"`
	ProofPath string `json:"proof_path"`
	Nonce     string `json:"nonce"`
	Warm      bool   `json:"warm"`
}

// LeaseManager hands out sessions on leased servers; Lease falls back to cold, Release(drop) deletes the session.
type LeaseManager interface {
	Lease(ctx context.Context, req LeaseRequest) (LeaseGrant, error)
	Release(ctx context.Context, lease string, drop bool) error
	Leases(ctx context.Context) ([]Lease, error)
}
