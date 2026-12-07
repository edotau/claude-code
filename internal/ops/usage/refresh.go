package usage

import (
	"context"
	"errors"
	"time"

	"github.com/edotau/claude-code/internal/observe/price"
	"github.com/edotau/claude-code/internal/store/ledger"
)

// SyncCursorSource is the cursor key whose UpdatedAt is when the last complete Sync finished.
const SyncCursorSource = "usage-sync"

// Import refresh bounds (D11 names no interval): a report older than StaleAfter re-imports for at most RefreshBudget.
const (
	StaleAfter    = 5 * time.Minute
	RefreshBudget = 3 * time.Second // a report must stay quick; an unfinished import resumes on the next report
)

// Refresh says whether a report refreshed the import and what that run did; it never fails the report.
type Refresh struct {
	Ran      bool        `json:"ran"`
	LastSync time.Time   `json:"last_sync,omitzero"` // when the previous complete sync finished; zero = never
	Summary  SyncSummary `json:"summary"`
	TimedOut bool        `json:"timed_out,omitempty"`
	Error    string      `json:"error,omitempty"`
}

// RefreshIfStale runs Sync when the last complete one is older than StaleAfter, bounded by RefreshBudget.
func RefreshIfStale(ctx context.Context, store *ledger.Store, table *price.Table, now time.Time) Refresh {
	last := time.Time{}
	if cur, ok, err := store.GetCursor(ctx, SyncCursorSource); err == nil && ok {
		last = cur.UpdatedAt
	}
	if !last.IsZero() && now.Sub(last) < StaleAfter {
		return Refresh{LastSync: last}
	}
	runCtx, cancel := context.WithTimeout(ctx, RefreshBudget)
	defer cancel()
	summary, err := Sync(runCtx, store, table, nil)
	out := Refresh{Ran: true, LastSync: last, Summary: summary}
	if err != nil {
		out.TimedOut = errors.Is(err, context.DeadlineExceeded)
		out.Error = err.Error()
	}
	return out
}
