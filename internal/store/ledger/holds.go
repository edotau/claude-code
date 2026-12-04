package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

const upsertHoldSQL = `
INSERT INTO holds (
	id, provider, profile, dispatch_id, estimated_micros, action, created_at, released_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	provider = excluded.provider,
	profile = excluded.profile,
	dispatch_id = excluded.dispatch_id,
	estimated_micros = excluded.estimated_micros,
	action = excluded.action,
	created_at = excluded.created_at,
	released_at = excluded.released_at
`

// RecordHold records a report-only pre-call hold estimate (M5 D6: informs only, never blocks).
func (s *Store) RecordHold(ctx context.Context, h meter.Hold) error {
	if s == nil || s.db == nil {
		return errors.New("ledger: nil store")
	}
	if h.ID == "" {
		return errors.New("ledger: empty hold id")
	}
	if h.Action == "" {
		h.Action = meter.ActionReport
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = time.Now().UTC()
	} else {
		h.CreatedAt = h.CreatedAt.UTC()
	}
	releasedAt := formatTS(h.ReleasedAt)
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(
			ctx,
			upsertHoldSQL,
			h.ID,
			h.Provider,
			h.Profile,
			string(h.Dispatch),
			int64(h.EstimatedMicros),
			string(h.Action),
			formatTS(h.CreatedAt),
			releasedAt,
		)
		if err != nil {
			return fmt.Errorf("ledger: record hold %q: %w", h.ID, err)
		}
		return nil
	})
}

// ReleaseHold marks hold id released at the current UTC time if it is still open.
func (s *Store) ReleaseHold(ctx context.Context, id string) error {
	if s == nil || s.db == nil {
		return errors.New("ledger: nil store")
	}
	if id == "" {
		return errors.New("ledger: empty hold id")
	}
	now := formatTS(time.Now().UTC())
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(
			ctx,
			`UPDATE holds SET released_at = ? WHERE id = ? AND (released_at IS NULL OR released_at = '')`,
			now,
			id,
		)
		if err != nil {
			return fmt.Errorf("ledger: release hold %q: %w", id, err)
		}
		return nil
	})
}

// ActiveHolds returns unreleased holds matching provider and profile (empty strings match any).
func (s *Store) ActiveHolds(ctx context.Context, provider, profile string) ([]meter.Hold, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("ledger: nil store")
	}
	clauses := []string{"(released_at IS NULL OR released_at = '')"}
	var args []any
	clauses, args = appendEq(clauses, args, "provider", provider)
	clauses, args = appendEq(clauses, args, "profile", profile)
	query := `
SELECT
	id, COALESCE(provider, ''), COALESCE(profile, ''), COALESCE(dispatch_id, ''),
	COALESCE(estimated_micros, 0), COALESCE(action, ''),
	COALESCE(created_at, ''), COALESCE(released_at, '')
FROM holds
WHERE ` + strings.Join(clauses, " AND ") + `
ORDER BY created_at ASC, id ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ledger: query active holds: %w", err)
	}
	defer rows.Close()

	var out []meter.Hold
	for rows.Next() {
		h, err := scanHold(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func scanHold(rows *sql.Rows) (meter.Hold, error) {
	var (
		h                              meter.Hold
		dispatchID, action             string
		createdAt, releasedAt          string
		estMicros                      int64
	)
	err := rows.Scan(
		&h.ID,
		&h.Provider,
		&h.Profile,
		&dispatchID,
		&estMicros,
		&action,
		&createdAt,
		&releasedAt,
	)
	if err != nil {
		return meter.Hold{}, fmt.Errorf("ledger: scan hold: %w", err)
	}
	h.Dispatch = ids.DispatchID(dispatchID)
	h.EstimatedMicros = meter.MicroUSD(estMicros)
	h.Action = meter.LimitAction(action)
	if h.Action == "" {
		h.Action = meter.ActionReport
	}
	h.CreatedAt = parseTS(createdAt)
	h.ReleasedAt = parseTS(releasedAt)
	return h, nil
}
