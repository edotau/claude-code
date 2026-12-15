package coord

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
)

const (
	finishedSubdir = "finished"
	finishedSchema = 1
)

// FinishedRun is the end of a background dispatch that the session which started it has not been told of yet.
type FinishedRun struct {
	Schema int                   `json:"schema"`
	ID     ids.DispatchID        `json:"id"`
	Status status.DispatchStatus `json:"status"`
	Agent  string                `json:"agent,omitempty"`
	Model  string                `json:"model,omitempty"`
	Error  string                `json:"error,omitempty"`
	At     time.Time             `json:"at"`
}

func (s *Store) finishedDir(session string) string {
	return s.path(finishedSubdir, sanitizeToken(session))
}

// PostFinished keeps run for session until TakeFinished or DropFinished clears it.
func (s *Store) PostFinished(session string, run FinishedRun) error {
	if err := s.checkReady(); err != nil || session == "" {
		return err
	}
	run.Schema = finishedSchema
	raw, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("coord: finished run: %w", err)
	}
	dir := s.finishedDir(session)
	return s.withLock(func() error {
		if err := os.MkdirAll(dir, dirPerm); err != nil {
			return fmt.Errorf("coord: create dir %q: %w", dir, err)
		}
		return writeJSONAtomic(filepath.Join(dir, sanitizeToken(string(run.ID))+".json"), raw)
	})
}

// TakeFinished returns the session's untold runs and clears them under the store lock, so each is reported once.
func (s *Store) TakeFinished(session string) []FinishedRun {
	if s.checkReady() != nil || session == "" {
		return nil
	}
	dir := s.finishedDir(session)
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	var out []FinishedRun
	_ = s.withLock(func() error {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			raw, err := os.ReadFile(path)
			if err != nil || os.Remove(path) != nil {
				continue
			}
			var run FinishedRun
			if json.Unmarshal(raw, &run) == nil && run.ID != "" {
				out = append(out, run)
			}
		}
		return os.Remove(dir)
	})
	return out
}

// DropFinished clears one run's notice once its session has read the result itself.
func (s *Store) DropFinished(session string, id ids.DispatchID) {
	if s.checkReady() == nil && session != "" {
		_ = os.Remove(filepath.Join(s.finishedDir(session), sanitizeToken(string(id))+".json"))
	}
}
