package contract

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/store/statefile"
)

const SchemaVersion = 1

const formatName = "dispatch-contract"

// Store serializes its calls; the owning session must share one Store for writes to a directory.
type Store struct {
	mu       sync.Mutex
	dir      string
	registry *statefile.Registry
}

// NewStore uses only the supplied directory, so reopening never depends on ambient harness state.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("contract directory is empty")
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("contract directory: %w", err)
	}
	r := statefile.NewRegistry()
	if err := r.Register(statefile.Format{
		Name: formatName, Owner: "internal/dispatch/contract", Kind: statefile.KindRecord,
		Glob: "*.json", Version: SchemaVersion,
	}); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absolute, 0o700); err != nil {
		return nil, fmt.Errorf("contract directory: %w", err)
	}
	return &Store{dir: absolute, registry: r}, nil
}

// Open fixes agreement fields; caller-supplied runtime fields cannot fabricate a lifecycle history.
func (s *Store) Open(agreement Contract) (Contract, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := Contract{
		Schema: SchemaVersion, TermPolicy: agreement.TermPolicy, ID: agreement.ID, Trace: agreement.Trace,
		Parent: agreement.Parent, Scope: agreement.Scope, Owner: agreement.Owner, Terms: agreement.Terms,
		Limits: agreement.Limits, Holders: []ids.DispatchID{agreement.ID.Dispatch()}, State: status.ContractOpened,
	}
	if c.Trace.Dispatch == "" {
		c.Trace.Dispatch = c.ID.Dispatch()
	}
	if c.Parent != "" && c.Trace.Parent == "" {
		c.Trace.Parent = c.Parent.Dispatch()
	}
	if c.Terms == nil {
		c.Terms = []Term{}
	}
	if err := validateRecord(c); err != nil {
		return Contract{}, err
	}
	if _, err := os.Stat(s.path(c.ID)); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = os.ErrExist
		}
		return Contract{}, fmt.Errorf("open contract %s: %w", c.ID, err)
	}
	if err := s.write(c); err != nil {
		return Contract{}, err
	}
	return c, nil
}

// Get reads a fresh value so callers cannot mutate the stored terms through shared slices.
func (s *Store) Get(id ids.ContractID) (Contract, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read(id)
}

func (s *Store) path(id ids.ContractID) string {
	return filepath.Join(s.dir, string(id)+".json")
}

func (s *Store) read(id ids.ContractID) (Contract, error) {
	if !id.IsValid() {
		return Contract{}, fmt.Errorf("invalid contract id %q", id)
	}
	c, err := statefile.ReadJSON[Contract](s.registry, formatName, s.path(id))
	if err != nil {
		return Contract{}, err
	}
	if c.ID != id {
		return Contract{}, fmt.Errorf("contract file %s contains id %q", id, c.ID)
	}
	if err := validateRecord(c); err != nil {
		return Contract{}, fmt.Errorf("read contract %s: %w", id, err)
	}
	return c, nil
}

func (s *Store) write(c Contract) error {
	return statefile.WriteJSON(s.registry, formatName, s.path(c.ID), c, 0o600)
}

func (s *Store) update(id ids.ContractID, change func(*Contract) error) (Contract, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.read(id)
	if err != nil {
		return Contract{}, err
	}
	if err := change(&c); err != nil {
		return Contract{}, err
	}
	if err := s.write(c); err != nil {
		return Contract{}, err
	}
	return c, nil
}
