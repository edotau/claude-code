package coord

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// Record appends or updates a failure record in failures.jsonl.
func (s *Store) Record(f subagents.Failure) error {
	_, err := s.RecordFailure(f)
	return err
}

// RecordFailure appends or updates a failure record in failures.jsonl with a monotonic sequence.
func (s *Store) RecordFailure(f subagents.Failure) (subagents.Failure, error) {
	var recorded subagents.Failure
	err := s.withLock(func() error {
		failures, maxSeq, err := s.readFailures()
		if err != nil {
			return err
		}
		recorded = normalizeFailure(f, maxSeq+1)
		failures = upsertFailure(failures, recorded)
		return s.writeFailures(failures)
	})
	if err != nil {
		return subagents.Failure{}, err
	}
	return recorded, nil
}

// ClaimFailure assigns actor to the failure and marks its state as running.
func (s *Store) ClaimFailure(id string, actor string) error {
	target := strings.TrimSpace(id)
	if target == "" {
		return errors.New("coord: empty failure id")
	}
	holder := strings.TrimSpace(actor)
	if holder == "" {
		return errors.New("coord: empty failure actor")
	}
	return s.withLock(func() error {
		failures, _, err := s.readFailures()
		if err != nil {
			return err
		}
		idx := findFailureIndex(failures, target)
		if idx < 0 {
			return fmt.Errorf("coord: failure %q not found", id)
		}
		failures[idx].Job = ids.DispatchID(holder)
		failures[idx].State = status.WorkRunning
		return s.writeFailures(failures)
	})
}

// Resolve closes an open Ask (when given an ids.AskID or resolution text) or marks a Failure as passed.
func (s *Store) Resolve(id any, resolution ...string) error {
	note := strings.Join(resolution, "\n")
	switch v := id.(type) {
	case ids.AskID:
		if err := s.ResolveAsk(v, note); err == nil || len(resolution) > 0 {
			return err
		}
		return s.ResolveFailure(string(v), note)
	case string:
		if len(resolution) > 0 {
			if err := s.ResolveAsk(ids.AskID(v), note); err == nil {
				return nil
			}
			return s.ResolveFailure(v, note)
		}
		if err := s.ResolveFailure(v, ""); err == nil {
			return nil
		}
		return s.ResolveAsk(ids.AskID(v), "")
	default:
		return fmt.Errorf("coord: unsupported resolve id type %T", id)
	}
}

// ResolveFailure marks the failure as passed and records any remediation note.
func (s *Store) ResolveFailure(id string, note string) error {
	target := strings.TrimSpace(id)
	if target == "" {
		return errors.New("coord: empty failure id")
	}
	return s.withLock(func() error {
		failures, _, err := s.readFailures()
		if err != nil {
			return err
		}
		idx := findFailureIndex(failures, target)
		if idx < 0 {
			return fmt.Errorf("coord: failure %q not found", id)
		}
		failures[idx].State = status.WorkPassed
		if trimmed := strings.TrimSpace(note); trimmed != "" {
			if failures[idx].Log == "" {
				failures[idx].Log = trimmed
			} else {
				failures[idx].Log = failures[idx].Log + "\n" + trimmed
			}
		}
		return s.writeFailures(failures)
	})
}

// Unclaimed returns non-terminal failures that have not yet been claimed by an actor.
func (s *Store) Unclaimed() ([]subagents.Failure, error) {
	if err := s.checkReady(); err != nil {
		return nil, err
	}
	failures, _, err := s.readFailures()
	if err != nil {
		return nil, err
	}
	var out []subagents.Failure
	for _, f := range failures {
		if !f.State.Terminal() && f.State != status.WorkRunning && f.Job == "" {
			out = append(out, f)
		}
	}
	return out, nil
}

// ListFailures returns all failures or only non-terminal open failures.
func (s *Store) ListFailures(onlyOpen bool) ([]subagents.Failure, error) {
	if err := s.checkReady(); err != nil {
		return nil, err
	}
	failures, _, err := s.readFailures()
	if err != nil {
		return nil, err
	}
	if !onlyOpen {
		return failures, nil
	}
	var open []subagents.Failure
	for _, f := range failures {
		if !f.State.Terminal() {
			open = append(open, f)
		}
	}
	return open, nil
}

func (s *Store) readFailures() ([]subagents.Failure, int64, error) {
	path := s.path(failuresFile)
	var rows []subagents.Failure
	var maxSeq int64
	err := statefile.ScanJSONL(path, func(f subagents.Failure) error {
		if f.Seq > maxSeq {
			maxSeq = f.Seq
		}
		rows = append(rows, f)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("coord: read failures: %w", err)
	}
	var merged []subagents.Failure
	for _, f := range rows {
		merged = upsertFailure(merged, f)
	}
	return merged, maxSeq, nil
}

func (s *Store) writeFailures(failures []subagents.Failure) error {
	var buf bytes.Buffer
	for _, f := range failures {
		if f.Schema <= 0 {
			f.Schema = failuresSchema
		}
		line, err := json.Marshal(f)
		if err != nil {
			return fmt.Errorf("coord: encode failure: %w", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return writeJSONAtomic(s.path(failuresFile), buf.Bytes())
}

func upsertFailure(list []subagents.Failure, f subagents.Failure) []subagents.Failure {
	if idx := findFailureIndex(list, f.ID); idx >= 0 {
		list[idx] = f
		return list
	}
	return append(list, f)
}

func findFailureIndex(list []subagents.Failure, id string) int {
	for i := range list {
		if list[i].ID == id {
			return i
		}
	}
	return -1
}

func normalizeFailure(f subagents.Failure, nextSeq int64) subagents.Failure {
	if f.Schema <= 0 {
		f.Schema = failuresSchema
	}
	if f.At.IsZero() {
		f.At = time.Now().UTC()
	} else {
		f.At = f.At.UTC()
	}
	if !f.Kind.IsValid() {
		f.Kind = subagents.FailureDispatch
	}
	if f.Seq <= 0 {
		f.Seq = nextSeq
	}
	if strings.TrimSpace(f.ID) == "" {
		f.ID = string(f.Kind) + "-" + strconv.FormatInt(f.Seq, 10)
	}
	if !f.State.IsValid() {
		f.State = status.WorkPending
	}
	return f
}
