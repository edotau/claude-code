package audit

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// Logger appends to one JSONL path; construction performs no I/O.
type Logger struct {
	path string
}

// NewLogger uses the caller's state path, without consulting global configuration.
func NewLogger(path string) *Logger { return &Logger{path: path} }

// Record validates metadata and stamps schema 1; zero time becomes now, supplied event times are converted to UTC.
func (l *Logger) Record(e Entry) error {
	if err := validateEntry(e); err != nil {
		return err
	}
	e.Schema = 1
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now()
	}
	e.Timestamp = e.Timestamp.UTC()
	data, err := json.Marshal(e)
	if err != nil {
		return errors.New("audit: cannot encode entry")
	}
	return fsx.AppendLine(l.path, data, 0o600)
}

// Tail returns the last limit entries with Timestamp >= since in append order; nonpositive limits return all.
func (l *Logger) Tail(since time.Time, limit int) ([]Entry, error) {
	entries := make([]Entry, 0)
	next := 0
	err := l.walk(since, func(e Entry) {
		if limit <= 0 || len(entries) < limit {
			entries = append(entries, e)
			return
		}
		entries[next] = e
		next = (next + 1) % limit
	})
	if err != nil {
		return nil, err
	}
	if next != 0 {
		entries = append(entries[next:], entries[:next]...)
	}
	return entries, nil
}

// Counts folds matching entries without retaining the log in memory.
func (l *Logger) Counts(since time.Time) (map[Action]int, error) {
	counts := make(map[Action]int)
	if err := l.walk(since, func(e Entry) { counts[e.Action]++ }); err != nil {
		return nil, err
	}
	return counts, nil
}

// A missing log is empty; malformed complete records produce errors rather than incomplete reports.
func (l *Logger) walk(since time.Time, visit func(Entry)) (err error) {
	file, err := os.Open(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open audit: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat audit: %w", err)
	}
	return readEntries(io.LimitReader(file, info.Size()), since, visit)
}

// Snapshot the current length and consume only whole lines; a concurrent append cannot make a report chase writers.
func readEntries(input io.Reader, since time.Time, visit func(Entry)) error {
	reader := bufio.NewReader(input)
	for line := 1; ; line++ {
		data, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read audit line %d: %w", line, err)
		}
		var entry Entry
		if json.Unmarshal(data, &entry) != nil {
			return fmt.Errorf("audit line %d: invalid JSON entry", line)
		}
		if entry.Schema != 1 || entry.Timestamp.IsZero() {
			return fmt.Errorf("audit line %d: unsupported schema or missing timestamp", line)
		}
		if err := validateEntry(entry); err != nil {
			return fmt.Errorf("audit line %d: %w", line, err)
		}
		if !entry.Timestamp.Before(since) {
			entry.Timestamp = entry.Timestamp.UTC()
			visit(entry)
		}
	}
}
