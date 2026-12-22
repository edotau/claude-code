package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

// tsLayout formats UTC timestamps with fixed 9-digit fractional seconds so lexicographical SQL order matches time.
const tsLayout = "2006-01-02T15:04:05.000000000Z"

const rowColumnsSQL = ` (
	id, ts, day, source, agent, provider, profile, model, billing,
	input_tokens, output_tokens, cache_read, cache_write, reasoning, requests,
	usd_micros, shadow_micros, run_id, dispatch_id, session_id, duration_ms,
	tries_json, losses_json, price_ref, estimated, try
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// insertIgnoreRowSQL serves the append log, live and replayed: the first row under an id is the row.
const insertIgnoreRowSQL = `INSERT OR IGNORE INTO usage_rows` + rowColumnsSQL

// upsertRowSQL serves imports of vendor stores, whose records are rewritten in place and never enter the log.
const upsertRowSQL = `INSERT INTO usage_rows` + rowColumnsSQL + `
ON CONFLICT(id) DO UPDATE SET
	ts = excluded.ts,
	day = excluded.day,
	source = excluded.source,
	agent = excluded.agent,
	provider = excluded.provider,
	profile = excluded.profile,
	model = excluded.model,
	billing = excluded.billing,
	input_tokens = excluded.input_tokens,
	output_tokens = excluded.output_tokens,
	cache_read = excluded.cache_read,
	cache_write = excluded.cache_write,
	reasoning = excluded.reasoning,
	requests = excluded.requests,
	usd_micros = excluded.usd_micros,
	shadow_micros = excluded.shadow_micros,
	run_id = excluded.run_id,
	dispatch_id = excluded.dispatch_id,
	session_id = excluded.session_id,
	duration_ms = excluded.duration_ms,
	tries_json = excluded.tries_json,
	losses_json = excluded.losses_json,
	price_ref = excluded.price_ref,
	estimated = excluded.estimated,
	try = excluded.try
`

// AppendAndIndex indexes and logs row in one transaction; a row whose id is already indexed is a no-op, not logged.
func (s *Store) AppendAndIndex(ctx context.Context, row meter.UsageRow) error {
	if s == nil || s.db == nil {
		return errors.New("ledger: nil store")
	}
	row = normalizeRow(row)
	if row.ID == "" {
		return errors.New("ledger: empty usage row id")
	}
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		inserted, err := insertIgnoreRowTx(ctx, tx, row)
		if err != nil || !inserted || s.logPath == "" {
			return err
		}
		return NewLog(s.appendPath(row.Timestamp)).Append(row)
	})
}

// Follow tails every ledger file (the single-file log and each yearly file) from its saved cursor and indexes new rows.
func (s *Store) Follow(ctx context.Context) (indexed int, err error) {
	if s == nil || s.db == nil {
		return 0, errors.New("ledger: nil store")
	}
	if s.logPath == "" {
		return 0, nil
	}
	files, err := s.logFiles()
	if err != nil {
		return 0, err
	}
	for _, file := range files {
		n, err := s.followFile(ctx, file)
		indexed += n
		if err != nil {
			return indexed, err
		}
	}
	return indexed, nil
}

func (s *Store) followFile(ctx context.Context, file logFile) (indexed int, err error) {
	info, err := os.Stat(file.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("ledger: stat log %q: %w", file.path, err)
	}
	cur, ok, err := s.GetCursor(ctx, file.source)
	if err != nil {
		return 0, err
	}
	offset := startOffset(cur, ok, file.path, info.Size())
	if ok && cur.Path == file.path && offset == info.Size() && cur.MtimeNS == info.ModTime().UnixNano() {
		return 0, nil
	}
	err = sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		nextOffset, count, err := followTx(ctx, tx, file.path, offset)
		if err != nil {
			return err
		}
		indexed = count
		return setCursorTx(ctx, tx, Cursor{
			Source:    file.source,
			Path:      file.path,
			Offset:    nextOffset,
			MtimeNS:   info.ModTime().UnixNano(),
			UpdatedAt: time.Now().UTC(),
		})
	})
	return indexed, err
}

func startOffset(cur Cursor, ok bool, logPath string, size int64) int64 {
	if !ok || cur.Path != logPath || cur.Offset < 0 || cur.Offset > size {
		return 0
	}
	return cur.Offset
}

func followTx(ctx context.Context, tx *sql.Tx, logPath string, offset int64) (int64, int, error) {
	indexed := 0
	nextOffset, err := NewLog(logPath).ReadFrom(offset, func(row meter.UsageRow, _ int64) error {
		inserted, err := insertIgnoreRowTx(ctx, tx, row)
		if err != nil {
			return err
		}
		if inserted {
			indexed++
		}
		return nil
	})
	return nextOffset, indexed, err
}

// PruneDuplicateUsage deletes proxied-model transcript rows and transcript/wire rows shadowed by a proxy row.
func (s *Store) PruneDuplicateUsage(ctx context.Context) (int, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("ledger: nil store")
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM usage_rows WHERE
 (source = ?1 AND (LOWER(model) LIKE 'system.ai.%' OR LOWER(model) LIKE 'databricks-%'))
 OR (source IN (?1, ?2) AND dispatch_id IS NOT NULL AND dispatch_id <> '' AND EXISTS (
  SELECT 1 FROM usage_rows p WHERE p.dispatch_id = usage_rows.dispatch_id AND p.source = ?3
  AND (COALESCE(p.requests, 0) > 0 OR COALESCE(p.input_tokens, 0) + COALESCE(p.output_tokens, 0)
   + COALESCE(p.cache_read, 0) + COALESCE(p.cache_write, 0) + COALESCE(p.reasoning, 0) > 0)))`,
		string(meter.SourceTranscript), string(meter.SourceWire), string(meter.SourceProxy))
	if err != nil {
		return 0, fmt.Errorf("ledger: prune duplicate usage: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("ledger: prune duplicate usage: %w", err)
	}
	return int(n), nil
}

// UpsertRows upserts imported rows (never logged) inside one SQLite transaction and returns the number processed.
func (s *Store) UpsertRows(ctx context.Context, rows []meter.UsageRow) (int, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("ledger: nil store")
	}
	if len(rows) == 0 {
		return 0, nil
	}
	count := 0
	err := sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, row := range rows {
			if err := upsertRowTx(ctx, tx, normalizeRow(row)); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func upsertRowTx(ctx context.Context, tx *sql.Tx, row meter.UsageRow) error {
	args, err := rowArgs(row)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, upsertRowSQL, args...); err != nil {
		return fmt.Errorf("ledger: upsert row %q: %w", row.ID, err)
	}
	return nil
}

func insertIgnoreRowTx(ctx context.Context, tx *sql.Tx, row meter.UsageRow) (bool, error) {
	args, err := rowArgs(row)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, insertIgnoreRowSQL, args...)
	if err != nil {
		return false, fmt.Errorf("ledger: insert row %q: %w", row.ID, err)
	}
	n, err := res.RowsAffected()
	return err == nil && n > 0, nil
}

func rowArgs(row meter.UsageRow) ([]any, error) {
	row = normalizeRow(row)
	if row.ID == "" {
		return nil, errors.New("ledger: empty usage row id")
	}
	triesJSON, err := marshalOptionalSlice(row.Tries)
	if err != nil {
		return nil, fmt.Errorf("ledger: marshal tries for %q: %w", row.ID, err)
	}
	lossesJSON, err := marshalOptionalSlice(row.Losses)
	if err != nil {
		return nil, fmt.Errorf("ledger: marshal losses for %q: %w", row.ID, err)
	}
	return []any{
		row.ID,
		formatTS(row.Timestamp),
		row.Timestamp.UTC().Format(meter.DayLayout),
		string(row.Source),
		row.Agent,
		row.Provider,
		row.Profile,
		row.Model,
		string(row.Billing),
		row.Usage.InputTokens,
		row.Usage.OutputTokens,
		row.Usage.CacheReadTokens,
		row.Usage.CacheWriteTokens,
		row.Usage.ReasoningTokens,
		row.Usage.Requests,
		int64(row.Spend.USDMicros),
		int64(row.Spend.ShadowMicros),
		string(row.Run),
		string(row.Dispatch),
		row.SessionID,
		row.DurationMS,
		triesJSON,
		lossesJSON,
		row.Spend.PriceRef,
		row.Spend.Estimated,
		row.Try,
	}, nil
}

func marshalOptionalSlice[T any](items []T) (string, error) {
	if len(items) == 0 {
		return "", nil
	}
	data, err := json.Marshal(items)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func formatTS(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(tsLayout)
}

func parseTS(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC()
	}
	return time.Time{}
}
