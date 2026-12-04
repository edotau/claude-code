package telemetry

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

// Recorder stores observations at a caller-selected path and has no in-memory state to synchronize.
type Recorder struct {
	path string
}

// NewRecorder constructs a recorder without opening or creating a file.
func NewRecorder(path string) *Recorder { return &Recorder{path: path} }

// Record appends schema-1 JSONL at mode 0600; zero time becomes now, supplied event times are converted to UTC.
func (r *Recorder) Record(e Event) error {
	return r.RecordBatch([]Event{e})
}

// RecordBatch validates and appends one or more schema-1 JSONL rows under a single open and lock.
func (r *Recorder) RecordBatch(events []Event) error {
	if len(events) == 0 {
		return nil
	}
	now := time.Now().UTC()
	var buf bytes.Buffer
	for _, e := range events {
		if err := validateEvent(e); err != nil {
			return err
		}
		e.Schema = 1
		if e.Timestamp.IsZero() {
			e.Timestamp = now
		} else {
			e.Timestamp = e.Timestamp.UTC()
		}
		data, err := json.Marshal(e)
		if err != nil {
			return errors.New("telemetry: cannot encode event")
		}
		buf.Write(data)
		buf.WriteByte('\n')
	}
	return fsx.AppendLine(r.path, buf.Bytes(), 0o600)
}

func (r *Recorder) walk(since time.Time, visit func(Event)) (err error) {
	file, err := os.Open(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open telemetry: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat telemetry: %w", err)
	}
	return readEvents(io.LimitReader(file, info.Size()), since, visit)
}

// Read a bounded snapshot of complete lines; an unfinished trailing append is not a malformed event.
func readEvents(input io.Reader, since time.Time, visit func(Event)) error {
	reader := bufio.NewReader(input)
	for line := 1; ; line++ {
		data, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read telemetry line %d: %w", line, err)
		}
		var event Event
		if json.Unmarshal(data, &event) != nil {
			return fmt.Errorf("telemetry line %d: invalid JSON event", line)
		}
		if event.Schema != 1 || event.Timestamp.IsZero() {
			return fmt.Errorf("telemetry line %d: unsupported schema or missing timestamp", line)
		}
		if err := validateEvent(event); err != nil {
			return fmt.Errorf("telemetry line %d: %w", line, err)
		}
		if !event.Timestamp.Before(since) {
			visit(event)
		}
	}
}
