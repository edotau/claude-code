package gateway

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/reachdb"
)

// reachRows is one snapshot of the reach store's ok rows; planning, the session set and the model picker share it,
// so one launch never acts on two versions of the matrix.
type reachRows struct {
	checks []reach.Check
	cells  map[reach.CellID]bool
}

// reachCache holds the snapshot of the store as last read; the stamp covers the database and its write-ahead log.
var reachCache struct {
	mu    sync.Mutex
	stamp [2]fileStamp
	rows  *reachRows
}

// verifiedRows reads the ok rows once per process and again only when the store's files change, so a plan made
// inside the proxy does not open the database.
func verifiedRows(ctx context.Context) (*reachRows, error) {
	path := filepath.Join(paths.StateDir(), "providers", "reach.db")
	stamp := [2]fileStamp{statFileStamp(path), statFileStamp(path + "-wal")}
	reachCache.mu.Lock()
	defer reachCache.mu.Unlock()
	if reachCache.rows != nil && reachCache.stamp == stamp {
		return reachCache.rows, nil
	}
	db, err := reachdb.OpenReadOnly(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("no verified profiles (%w); run claude-code gateway models --discover", err)
	}
	defer func() { _ = db.Close() }()
	checks, err := db.Verified(ctx)
	if err != nil {
		return nil, err
	}
	rows := &reachRows{checks: checks, cells: make(map[reach.CellID]bool, len(checks))}
	for _, c := range checks {
		rows.cells[c.Cell.ID()] = true
	}
	reachCache.rows, reachCache.stamp = rows, stamp
	return rows, nil
}

// loadVerifiedCells is the planner's view of the snapshot; a missing or unreadable store yields an empty set, which
// leaves every Databricks cell out rather than falling back to a listing.
func loadVerifiedCells(ctx context.Context) map[reach.CellID]bool {
	rows, err := verifiedRows(ctx)
	if err != nil {
		return map[reach.CellID]bool{}
	}
	return rows.cells
}
