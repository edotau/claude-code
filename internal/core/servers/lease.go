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

// Lease is one use of a leased server, seen from the server side; Owner is the plan task the dispatch works on.
type Lease struct {
	ID        string         `json:"id"`       // the server's session id
	Lease     string         `json:"lease"`    // the lease tag; the proxy path /d/<tag> maps to Dispatch
	Dispatch  ids.DispatchID `json:"dispatch"` // the dispatch this lease serves
	Owner     ids.TaskRef    `json:"owner,omitempty"`
	Try       int            `json:"try,omitempty"`        // dispatch retry attempt
	AgentType string         `json:"agent_type,omitempty"` // canonical roster agent type for logs and views
	Profile   string         `json:"profile,omitempty"`    // target route profile for warm-slot proxy routing
	Slot      string         `json:"slot"`                 // the warm server's tag; empty for a cold per-run server
	Holder    Holder         `json:"holder"`               // the leasing process; its exit frees the lease
	Status    LeaseStatus    `json:"status"`
	Path      LeasePath      `json:"path,omitempty"` // leased on a warm server, or cold after a warm miss
}

// LeaseRequest asks for a guarded server session for one run; Owner is the plan task the dispatch works on.
type LeaseRequest struct {
	Dispatch  ids.DispatchID  `json:"dispatch"`
	Owner     ids.TaskRef     `json:"owner,omitempty"`
	Try       int             `json:"try,omitempty"`
	AgentType string          `json:"agent_type,omitempty"`
	Profile   string          `json:"profile,omitempty"` // target route profile carried into the granted Lease
	Bin       string          `json:"bin"`               // the server binary
	Dir       string          `json:"dir"`               // the run's working directory
	Env       []string        `json:"env"`               // the full child environment of the caller
	Holder    Holder          `json:"holder"`
	Session   json.RawMessage `json:"session,omitempty"` // opaque driver session options
}

// LeaseGrant is a proven session; the caller checks Nonce at ProofPath itself before it attaches a run.
type LeaseGrant struct {
	Lease     Lease  `json:"lease"`
	Base      string `json:"base"`       // the server's base URL
	Password  string `json:"password"`   // the server's per-process password; never written to a record
	ProofPath string `json:"proof_path"` // where the guard plugin answers
	Nonce     string `json:"nonce"`      // the value the plugin must write there; never written to a record
	Warm      bool   `json:"warm"`       // true for a session on a warm server, false for a cold per-run server
}

// LeaseManager hands out sessions on leased servers; a driver implements it and the daemon receives it at startup.
type LeaseManager interface {
	// Lease returns a proven session, falling back to a cold server when no warm seat is free.
	Lease(ctx context.Context, req LeaseRequest) (LeaseGrant, error)
	// Release ends the lease; drop deletes the session because the caller's run failed or kept no state.
	Release(ctx context.Context, lease string, drop bool) error
	// Leases lists the leases the manager holds now.
	Leases(ctx context.Context) ([]Lease, error)
}
