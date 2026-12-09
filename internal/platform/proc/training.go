package proc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const trainingHoldSchema = 1

// TrainingHold records an active local GPU/MPS training process guarded by PID and start token.
type TrainingHold struct {
	Schema     int       `json:"schema"`
	PID        int       `json:"pid"`
	StartTime  string    `json:"start_time"`
	Label      string    `json:"label,omitempty"`
	AcquiredAt time.Time `json:"acquired_at"`
}

// Summary formats the live hold owner for skip reasons, doctor findings, and CLI status output.
func (h TrainingHold) Summary() string {
	label := strings.TrimSpace(h.Label)
	if label == "" {
		return fmt.Sprintf("pid %d", h.PID)
	}
	return fmt.Sprintf("pid %d: %s", h.PID, label)
}

// TrainingHoldPath returns the state file path for local training holds under stateDir.
func TrainingHoldPath(stateDir string) string {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "providers", "training.json")
}

// AcquireTrainingHold records a live PID and start token at path so harness callers bypass local MPS inference.
func AcquireTrainingHold(path string, pid int, label string) (TrainingHold, error) {
	if strings.TrimSpace(path) == "" {
		return TrainingHold{}, errors.New("proc: empty training hold path")
	}
	if pid <= 0 {
		pid = os.Getpid()
	}
	start, err := StartTime(pid)
	if err != nil {
		return TrainingHold{}, fmt.Errorf("proc: read start time for pid %d: %w", pid, err)
	}
	if !Alive(pid, start) {
		return TrainingHold{}, fmt.Errorf("proc: pid %d is not live", pid)
	}
	hold := TrainingHold{
		Schema:     trainingHoldSchema,
		PID:        pid,
		StartTime:  start,
		Label:      strings.TrimSpace(label),
		AcquiredAt: time.Now().UTC(),
	}
	raw, err := json.MarshalIndent(hold, "", "  ")
	if err != nil {
		return TrainingHold{}, fmt.Errorf("proc: marshal training hold: %w", err)
	}
	if err := writeAtomicHold(path, append(raw, '\n')); err != nil {
		return TrainingHold{}, err
	}
	return hold, nil
}

// ReleaseTrainingHold removes path; when pid > 0 it refuses to clobber a hold owned by a different live PID.
func ReleaseTrainingHold(path string, pid int) (bool, error) {
	if strings.TrimSpace(path) == "" {
		return false, errors.New("proc: empty training hold path")
	}
	hold, ok, err := readTrainingHold(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if ok && pid > 0 && hold.PID != pid && Alive(hold.PID, hold.StartTime) {
		return false, fmt.Errorf("proc: training hold is owned by live pid %d", hold.PID)
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("proc: remove training hold: %w", err)
	}
	return true, nil
}

// ActiveTrainingHold reports whether path holds a currently live process; it never mutates disk.
func ActiveTrainingHold(path string) (TrainingHold, bool) {
	if strings.TrimSpace(path) == "" {
		return TrainingHold{}, false
	}
	hold, ok, err := readTrainingHold(path)
	if err != nil || !ok {
		return TrainingHold{}, false
	}
	if !Alive(hold.PID, hold.StartTime) {
		return TrainingHold{}, false
	}
	return hold, true
}

func readTrainingHold(path string) (TrainingHold, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return TrainingHold{}, false, err
	}
	var hold TrainingHold
	if err := json.Unmarshal(raw, &hold); err != nil {
		return TrainingHold{}, false, nil
	}
	if hold.Schema != trainingHoldSchema || hold.PID <= 0 || hold.StartTime == "" {
		return TrainingHold{}, false, nil
	}
	return hold, true, nil
}

func writeAtomicHold(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("proc: create training hold dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".training-*.tmp")
	if err != nil {
		return fmt.Errorf("proc: create temp training hold: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("proc: write training hold: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("proc: chmod training hold: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("proc: close training hold: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return fmt.Errorf("proc: rename training hold: %w", err)
	}
	return nil
}
