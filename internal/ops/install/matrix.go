package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/store/reachdb"
)

// MatrixFreshWindow matches discovery's 7-day freshness window before install and doctor warn.
const MatrixFreshWindow = 7 * 24 * time.Hour

// MatrixNote reports when the Databricks reach matrix is missing, unreadable, empty, or stale; empty means fresh.
func MatrixNote(ctx context.Context, configDir string, now time.Time) string {
	path := filepath.Join(configDir, "state", "providers", "reach.db")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return "Databricks routing matrix missing; run 'claude-code gateway models --discover'"
	}
	db, err := reachdb.OpenReadOnly(ctx, path)
	if err != nil {
		return "Databricks routing matrix unreadable; run 'claude-code gateway models --discover'"
	}
	defer func() { _ = db.Close() }()
	checks, err := db.Verified(ctx)
	if err != nil {
		return "Databricks routing matrix unreadable; run 'claude-code gateway models --discover'"
	}
	if len(checks) == 0 {
		return "Databricks routing matrix has 0 verified cells; run 'claude-code gateway models --discover'"
	}
	newest := checks[0].CheckedAt
	for _, c := range checks[1:] {
		if c.CheckedAt.After(newest) {
			newest = c.CheckedAt
		}
	}
	if now.Sub(newest) >= MatrixFreshWindow {
		return fmt.Sprintf("Databricks routing matrix stale (last checked %s); run 'claude-code gateway models --discover'",
			newest.UTC().Format(time.DateOnly))
	}
	return ""
}
