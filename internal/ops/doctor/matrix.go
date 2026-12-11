package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/store/reachdb"
)

const matrixFreshWindow = 7 * 24 * time.Hour

const matrixDiscoverFix = "claude-code gateway models --discover"

// Matrix reports whether state/providers/reach.db exists, holds verified cells, and was checked within 7 days.
func Matrix(reachDBPath string, now func() time.Time) Check {
	return NewCheck("matrix", "providers", func(ctx context.Context) []Finding {
		if _, err := os.Stat(reachDBPath); errors.Is(err, os.ErrNotExist) {
			return []Finding{finding(StatusWarn, "Databricks routing matrix missing", reachDBPath, matrixDiscoverFix)}
		}
		db, err := reachdb.OpenReadOnly(ctx, reachDBPath)
		if err != nil {
			return []Finding{finding(StatusFail, "Databricks routing matrix unreadable", err.Error(), matrixDiscoverFix)}
		}
		defer func() { _ = db.Close() }()
		checks, err := db.Verified(ctx)
		if err != nil {
			return []Finding{finding(StatusFail, "Databricks routing matrix query failed", err.Error(), matrixDiscoverFix)}
		}
		if len(checks) == 0 {
			return []Finding{finding(StatusWarn, "Databricks routing matrix has 0 verified cells", reachDBPath, matrixDiscoverFix)}
		}
		newest := checks[0].CheckedAt
		for _, c := range checks[1:] {
			if c.CheckedAt.After(newest) {
				newest = c.CheckedAt
			}
		}
		if now().Sub(newest) >= matrixFreshWindow {
			msg := fmt.Sprintf("Databricks routing matrix stale (%d verified cells, last checked %s)",
				len(checks), newest.UTC().Format(time.DateOnly))
			return []Finding{finding(StatusWarn, msg, reachDBPath, matrixDiscoverFix)}
		}
		msg := fmt.Sprintf("Databricks routing matrix: %d verified cells (checked %s)",
			len(checks), newest.UTC().Format(time.DateOnly))
		return []Finding{finding(StatusOK, msg, "", "")}
	})
}
