package doctor

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/codegraph"
)

// Codegraph reports whether the checkout's graph database exists, how old its last sync is and its rule violations.
// It queries with SyncSkip, which opens the database read-only.
func Codegraph(repoRoot, stateDir string, now func() time.Time) Check {
	return NewCheck("codegraph", "code", func(ctx context.Context) []Finding {
		db, _, _, err := paths.GraphDBPath(stateDir, repoRoot)
		if err != nil {
			return []Finding{finding(StatusSkip, "no graph location for "+repoRoot, err.Error(), "")}
		}
		if _, err := os.Stat(db); err != nil {
			return []Finding{finding(StatusWarn, "graph database missing", db, "claude-code graph sync")}
		}
		res, err := codegraph.NewService(stateDir).Query(ctx, graph.Query{Op: graph.OpCheck, Root: repoRoot, Sync: graph.SyncSkip})
		if err != nil {
			return []Finding{finding(StatusFail, "graph check failed", err.Error(), "")}
		}
		return append([]Finding{ageFinding(res.Snapshot.SyncedAt, now())}, violationFinding(res.Check))
	})
}

func ageFinding(synced, now time.Time) Finding {
	if synced.IsZero() {
		return finding(StatusWarn, "graph has no sync time", "", "claude-code graph sync")
	}
	age := now.Sub(synced).Round(time.Second)
	return finding(StatusOK, fmt.Sprintf("graph synced %s ago", age), synced.Format(time.RFC3339), "")
}

func violationFinding(report *graph.CheckReport) Finding {
	if report == nil {
		return finding(StatusSkip, "graph check returned no report", "", "")
	}
	open := 0
	for _, v := range report.Violations {
		if !v.Waived {
			open++
		}
	}
	if open == 0 {
		return finding(StatusOK, fmt.Sprintf("0 layer violations (%d waived)", report.Waived), "", "")
	}
	return finding(StatusFail, fmt.Sprintf("%d layer violations", open), "", "claude-code graph check")
}
