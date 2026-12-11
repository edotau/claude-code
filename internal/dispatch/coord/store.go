// Package coord persists multi-session coordination logs and cursors under <stateDir>/coord/.
package coord

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

const (
	coordSubdir    = "coord"
	cursorsSubdir  = "cursors"
	messagesFile   = "messages.jsonl"
	lockFile       = ".coord.lock"
	claimsFile     = "claims.jsonl"
	asksFile       = "asks.jsonl"
	failuresFile   = "failures.jsonl"
	coordSchema    = 2
	failuresSchema = 1
	filePerm       = 0o600
	dirPerm        = 0o755
)

// Store manages coordination logs and per-recipient cursors under <stateDir>/coord/.
type Store struct {
	dir string
	mu  sync.Mutex
}

// NewStore returns a coordination store rooted at <stateDir>/coord/.
func NewStore(stateDir string) *Store {
	clean := strings.TrimSpace(stateDir)
	if clean == "" {
		return &Store{}
	}
	return &Store{dir: filepath.Join(filepath.Clean(clean), coordSubdir)}
}

// Dir returns the store's coordination directory path.
func (s *Store) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

func (s *Store) checkReady() error {
	if s == nil || s.dir == "" {
		return errors.New("coord: empty store directory")
	}
	return nil
}

func (s *Store) path(parts ...string) string {
	all := make([]string, 0, len(parts)+1)
	all = append(all, s.dir)
	all = append(all, parts...)
	return filepath.Join(all...)
}

// withLock serializes mutations in-process and, by flock, across the hook daemon and CLI processes sharing the dir.
func (s *Store) withLock(fn func() error) error {
	if err := s.checkReady(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.dir, dirPerm); err != nil {
		return fmt.Errorf("coord: create dir %q: %w", s.dir, err)
	}
	return fsx.WithFileLock(s.path(lockFile), fn)
}

func writeJSONAtomic(path string, data []byte) error {
	if len(data) == 0 || data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	return fsx.WriteAtomic(path, data, filePerm)
}
