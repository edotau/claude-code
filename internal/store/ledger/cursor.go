package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

// LedgerCursorSource is the cursor key under which Store.Follow tracks the ledger JSONL file.
const LedgerCursorSource = "ledger"

const upsertCursorSQL = `
INSERT INTO cursors (source, path, offset, mtime_ns, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(source) DO UPDATE SET
	path = excluded.path,
	offset = excluded.offset,
	mtime_ns = excluded.mtime_ns,
	updated_at = excluded.updated_at
`

// Cursor records the byte offset and modification time reached in a JSONL log or transcript source.
type Cursor struct {
	Source    string    `json:"source"`
	Path      string    `json:"path"`
	Offset    int64     `json:"offset"`
	MtimeNS   int64     `json:"mtime_ns"`
	UpdatedAt time.Time `json:"updated_at"`
}

// GetCursor looks up the saved import cursor for source.
func (s *Store) GetCursor(ctx context.Context, source string) (Cursor, bool, error) {
	if s == nil || s.db == nil {
		return Cursor{}, false, errors.New("ledger: nil store")
	}
	var (
		c         Cursor
		updatedAt string
	)
	err := s.db.QueryRowContext(
		ctx,
		`SELECT source, path, offset, mtime_ns, updated_at FROM cursors WHERE source = ?`,
		source,
	).Scan(&c.Source, &c.Path, &c.Offset, &c.MtimeNS, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Cursor{}, false, nil
		}
		return Cursor{}, false, fmt.Errorf("ledger: get cursor %q: %w", source, err)
	}
	c.UpdatedAt = parseTS(updatedAt)
	return c, true, nil
}

// SetCursor upserts c into the cursors table.
func (s *Store) SetCursor(ctx context.Context, c Cursor) error {
	if s == nil || s.db == nil {
		return errors.New("ledger: nil store")
	}
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		return setCursorTx(ctx, tx, c)
	})
}

func setCursorTx(ctx context.Context, tx *sql.Tx, c Cursor) error {
	if c.Source == "" {
		return errors.New("ledger: empty cursor source")
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = time.Now().UTC()
	} else {
		c.UpdatedAt = c.UpdatedAt.UTC()
	}
	_, err := tx.ExecContext(
		ctx,
		upsertCursorSQL,
		c.Source,
		c.Path,
		c.Offset,
		c.MtimeNS,
		formatTS(c.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("ledger: set cursor %q: %w", c.Source, err)
	}
	return nil
}
