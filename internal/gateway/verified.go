package gateway

import (
	"context"
	"path/filepath"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/reachdb"
)

// loadVerifiedCells reads the ok rows of the reach store; a missing or unreadable store yields an empty set.
func loadVerifiedCells(ctx context.Context) map[reach.CellID]bool {
	out := map[reach.CellID]bool{}
	db, err := reachdb.OpenReadOnly(ctx, filepath.Join(paths.StateDir(), "providers", "reach.db"))
	if err != nil {
		return out
	}
	defer func() { _ = db.Close() }()
	checks, err := db.Verified(ctx)
	if err != nil {
		return out
	}
	for _, c := range checks {
		out[c.Cell.ID()] = true
	}
	return out
}
