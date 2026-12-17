// Package coord persists multi-session coordination logs and cursors under <stateDir>/coord/.
package coord

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/store/statefile"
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

// ClaimsPath is the file the store keeps active claims in; a reader can skip work while its mtime holds still.
func (s *Store) ClaimsPath() string {
	if s == nil {
		return ""
	}
	return s.path(claimsFile)
}

func (s *Store) checkReady() error {
	if s == nil || s.dir == "" {
		return errors.New("coord: empty store directory")
	}
	return nil
}

func (s *Store) path(parts ...string) string {
	return filepath.Join(s.dir, filepath.Join(parts...))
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

// scanRows decodes every JSONL row in path, returning nil rows when the file does not exist yet.
func scanRows[T any](path, label string) ([]T, error) {
	var rows []T
	err := statefile.ScanJSONL(path, func(v T) error {
		rows = append(rows, v)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("coord: %s: %w", label, err)
	}
	return rows, nil
}

// writeRows encodes rows as JSONL with each schema defaulted, then atomically replaces path.
func writeRows[T any](path, label string, rows []T, schema func(*T)) error {
	data, err := encodeRows(label, rows, schema)
	if err != nil {
		return err
	}
	return writeJSONAtomic(path, data)
}

// encodeRows renders rows as JSONL with each schema defaulted.
func encodeRows[T any](label string, rows []T, schema func(*T)) ([]byte, error) {
	var buf bytes.Buffer
	for _, r := range rows {
		schema(&r)
		line, err := json.Marshal(r)
		if err != nil {
			return nil, fmt.Errorf("coord: encode %s: %w", label, err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}
