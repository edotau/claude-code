package auth

import (
	"context"
	"fmt"

	"github.com/edotau/claude-code/internal/store/vault"
)

// Opener opens the vault for one access; write asks for the read-write open, and release closes the store.
// A nil store with a nil error means there is no vault, as with NewAcquirer(nil, ...).
type Opener func(ctx context.Context, write bool) (store *vault.Store, release func(), err error)

// fixedOpener serves one caller-owned store, which the caller closes; a nil store is no vault.
func fixedOpener(v *vault.Store) Opener {
	if v == nil {
		return nil
	}
	return func(context.Context, bool) (*vault.Store, func(), error) { return v, func() {}, nil }
}

// handle is one call's vault access, used by one goroutine: opened on first use and dropped before a source runs.
type handle struct {
	open    Opener
	store   *vault.Store
	write   bool
	opened  bool
	release func()
}

// get returns the open store, opening it on first use; a read reuses a write open, a write replaces a read open.
func (h *handle) get(ctx context.Context, write bool) (*vault.Store, error) {
	if h == nil || h.open == nil {
		return nil, nil
	}
	if h.opened && (h.write || !write || h.store == nil) {
		return h.store, nil
	}
	h.drop()
	store, release, err := h.open(ctx, write)
	if err != nil {
		return nil, fmt.Errorf("open vault: %w", err)
	}
	h.store, h.write, h.release, h.opened = store, write, release, true
	return store, nil
}

// drop closes the store, if open, so a token command or HTTP mint runs without holding the vault's file lock.
func (h *handle) drop() {
	if h == nil || !h.opened {
		return
	}
	if h.release != nil {
		h.release()
	}
	h.store, h.write, h.release, h.opened = nil, false, nil, false
}
