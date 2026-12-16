package event

import "context"

// StopHold is the one Stop-time hold: Hold keeps the session working with Reason; Notice only informs the owner.
type StopHold struct {
	Hold   bool
	Reason string
	Notice string
}

// StopHolder answers whether a session may stop; the open-items ledger is its only implementation (owner, 2026-12-16).
type StopHolder interface {
	Hold(ctx context.Context, in HookInput) StopHold
}
