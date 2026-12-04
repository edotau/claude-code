package proxy

import (
	"context"
	"time"
)

// LeasePath and ReleasePath are the daemon's warm opencode serve routes, behind the same secret check as SessionPath.
const (
	LeasePath   = "/internal/opencode/lease"
	ReleasePath = "/internal/opencode/release"
)

// LeaseTagPrefix opens a warm server's /d/<tag>: the daemon maps it to the dispatch its current lease serves.
const LeaseTagPrefix = "lease-"

// LeaseRequest asks for a gated `opencode serve` for one run: the binary, its gate dir and full child env.
type LeaseRequest struct {
	Bin string   `json:"bin"`
	Dir string   `json:"dir"`
	Env []string `json:"env"`
	PID int      `json:"pid"` // the leasing process; its exit frees the lease
}

// LeaseReply is a proven warm pair session; the caller verifies Nonce at ProofPath itself before it attaches a run.
type LeaseReply struct {
	ID        string `json:"id"`
	Base      string `json:"base"`
	Password  string `json:"password"`
	ProofPath string `json:"proof_path"`
	Nonce     string `json:"nonce"`
	Warm      bool   `json:"warm"`              // true for a session leased from the daemon's warm pair
	Session   string `json:"session,omitempty"` // the proven session on a warm pair server the run continues
}

// ReleaseRequest ends lease ID (its session on the warm pair); Drop marks that the caller's run failed.
type ReleaseRequest struct {
	ID   string `json:"id"`
	Drop bool   `json:"drop,omitempty"`
}

// leaseTimeout bounds a lease ask (seat wait, location load, session create, env and proof share one 30s deadline).
const leaseTimeout = 30 * time.Second

// LeaseOpencode asks the running daemon for a warm gated server; no daemon or an older one is an error (go cold).
func LeaseOpencode(ctx context.Context, in LeaseRequest) (LeaseReply, error) {
	var out LeaseReply
	err := postInternal(ctx, LeasePath, in, &out, leaseTimeout)
	return out, err
}

// ReleaseOpencode ends lease id's session on the daemon's warm pair.
func ReleaseOpencode(ctx context.Context, id string, drop bool) error {
	return postInternal(ctx, ReleasePath, ReleaseRequest{ID: id, Drop: drop}, nil, sessionTimeout)
}

// postInternal POSTs body to the running daemon's path with the router secret; it never starts a daemon.
func postInternal(ctx context.Context, path string, body, out any, timeout time.Duration) error {
	st, err := readLiveState()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := verifyHolder(ctx, st); err != nil {
		return err
	}
	secret, err := ClientSecret()
	if err != nil {
		return err
	}
	return sendSession(ctx, Base(st.Port)+path, path, secret, body, out)
}
