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

// Scan is one log pass: Malformed non-event lines, Faults (failed hook rows since), FaultErr (first strict reject).
type Scan struct {
	Malformed int
	Faults    []Event
	FaultErr  error
}

// Scan feeds visit each decodable event in one read; a missing log gives an empty Scan, the error is open/read failure.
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
