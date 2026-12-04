// Package ledger persists usage rows in a lock-free JSONL append log and indexes them in SQLite WAL.
package ledger

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// SchemaVersion is the meter.UsageRow schema every writer stamps (JSONL log and importers alike).
const SchemaVersion = 1

// Log is a lock-free JSONL append log of usage rows.
type Log struct {
	path string
}

// NewLog returns a JSONL log handle for path.
func NewLog(path string) *Log {
	return &Log{path: path}
}

// Path returns the filesystem path of the JSONL log.
func (l *Log) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Append normalizes row, marshals compact JSON, and appends one line under an advisory file lock.
func (l *Log) Append(row meter.UsageRow) error {
	if l == nil || l.path == "" {
		return errors.New("ledger: empty log path")
	}
	row = normalizeRow(row)
	data, err := json.Marshal(row)
	if err != nil {
		return fmt.Errorf("ledger: marshal usage row: %w", err)
	}
	return fsx.AppendLine(l.path, data, 0o600)
}

// ReadFrom streams complete JSONL rows starting at byte offset and returns the new byte offset.
// If the file shrank below offset, reading restarts at 0; partial trailing lines are left for the next call.
func (l *Log) ReadFrom(offset int64, fn func(row meter.UsageRow, nextOffset int64) error) (int64, error) {
	if l == nil || l.path == "" {
		return 0, errors.New("ledger: empty log path")
	}
	file, err := os.Open(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return offset, fmt.Errorf("ledger: open log %q: %w", l.path, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return offset, fmt.Errorf("ledger: stat log %q: %w", l.path, err)
	}
	if offset < 0 || info.Size() < offset {
		offset = 0
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return offset, fmt.Errorf("ledger: seek log %q: %w", l.path, err)
	}
	return readLinesFrom(bufio.NewReader(file), offset, fn)
}

func readLinesFrom(r *bufio.Reader, cur int64, fn func(meter.UsageRow, int64) error) (int64, error) {
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Leave cur before an unfinished trailing fragment without a terminating newline.
				return cur, nil
			}
			return cur, fmt.Errorf("ledger: read log at %d: %w", cur, err)
		}
		next := cur + int64(len(line))
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			cur = next
			continue
		}
		var row meter.UsageRow
		if err := json.Unmarshal(trimmed, &row); err != nil {
			return cur, fmt.Errorf("ledger: decode row at %d: %w", cur, err)
		}
		if fn != nil {
			if err := fn(normalizeRow(row), next); err != nil {
				return cur, err
			}
		}
		cur = next
	}
}

func normalizeRow(row meter.UsageRow) meter.UsageRow {
	if row.Schema == 0 {
		row.Schema = SchemaVersion
	}
	if row.Timestamp.IsZero() {
		row.Timestamp = time.Now().UTC()
	} else {
		row.Timestamp = row.Timestamp.UTC()
	}
	if row.Spend.Billing == "" && row.Billing != "" {
		row.Spend.Billing = row.Billing
	}
	if row.Billing == "" && row.Spend.Billing != "" {
		row.Billing = row.Spend.Billing
	}
	// Only api rows cost money: a charge on a subscription or free row is its list equivalent, so it moves to shadow.
	if row.Billing == meter.BillingSubscription || row.Billing == meter.BillingFree {
		if row.Spend.ShadowMicros == 0 {
			row.Spend.ShadowMicros = row.Spend.USDMicros
		}
		row.Spend.USDMicros = 0
	}
	return row
}
