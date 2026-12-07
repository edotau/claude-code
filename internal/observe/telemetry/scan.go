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
)

// Scan is what one pass over a log found: lines that are not JSON events, and the hook faults the strict reader finds.
type Scan struct {
	Malformed int
	// Faults are the hook rows that failed at or after since, as HookFaults lists them.
	Faults []Event
	// FaultErr is the first line the strict reader rejects; Faults stop there, as in HookFaults.
	FaultErr error
}

// Scan reads the log once and feeds visit every line that decodes as an event, so a caller gets its own aggregate and
// HookFaults from one decode; a missing log yields an empty Scan. The error is an open or read failure.
func (r *Recorder) Scan(since time.Time, visit func(Event)) (scan Scan, err error) {
	file, err := os.Open(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return scan, nil
	}
	if err != nil {
		return scan, fmt.Errorf("open telemetry: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return scan, fmt.Errorf("stat telemetry: %w", err)
	}
	reader := bufio.NewReader(io.LimitReader(file, info.Size()))
	for line := 1; ; line++ {
		data, readErr := reader.ReadBytes('\n')
		complete := readErr == nil
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return scan, fmt.Errorf("read telemetry line %d: %w", line, readErr)
		}
		scan.line(data, line, complete, since, visit)
		if !complete {
			return scan, nil
		}
	}
}

// line folds one line; an unfinished trailing append is for the lenient reader only, as in readEvents.
func (s *Scan) line(data []byte, line int, complete bool, since time.Time, visit func(Event)) {
	var event Event
	decodeErr := json.Unmarshal(data, &event)
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 {
		if decodeErr != nil {
			s.Malformed++
		} else {
			visit(event)
		}
	}
	if !complete || s.FaultErr != nil {
		return
	}
	if err := strictCheck(event, decodeErr, line); err != nil {
		s.FaultErr = err
		return
	}
	if !event.Timestamp.Before(since) && event.Kind == "hook" && event.Error != "" {
		s.Faults = append(s.Faults, event)
	}
}

func strictCheck(event Event, decodeErr error, line int) error {
	switch {
	case decodeErr != nil:
		return fmt.Errorf("telemetry line %d: invalid JSON event", line)
	case event.Schema != 1 || event.Timestamp.IsZero():
		return fmt.Errorf("telemetry line %d: unsupported schema or missing timestamp", line)
	}
	if err := validateEvent(event); err != nil {
		return fmt.Errorf("telemetry line %d: %w", line, err)
	}
	return nil
}
