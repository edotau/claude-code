// Package slots accounts for per-login concurrency; a Slot is never an orchestration file/order/lane claim.
package slots

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/routing"
)

const DefaultPerLoginCap = 24

var ErrCapacity = errors.New("login concurrency capacity reached")

// Slot identifies one live owner by both PID and start token, protecting against PID reuse.
type Slot struct {
	ID         string         `json:"id"`
	Login      route.LoginID  `json:"login"`
	Dispatch   ids.DispatchID `json:"dispatch,omitempty"`
	PID        int            `json:"pid"`
	StartTime  string         `json:"start_time"`
	AcquiredAt time.Time      `json:"acquired_at"`
}

type diskState struct {
	Schema   int                      `json:"schema"`
	Slots    []Slot                   `json:"slots"`
	Last     map[route.LoginID]uint64 `json:"last"`
	Sequence uint64                   `json:"sequence"`
}

// Snapshot is an I/O-free view. Last advances only on a successful acquisition, not on preview picks.
type Snapshot struct {
	Slots []Slot
	Last  map[route.LoginID]uint64
	Cap   int
}

// Manager keeps a captured view plus the location of the shared, atomically replaced state file.
type Manager struct {
	mu    sync.RWMutex
	path  string
	cap   int
	state diskState
}

// NewManager loads and reaps a pool. An empty directory creates an explicitly in-memory pool.
func NewManager(dir string, perLoginCap int) (*Manager, error) {
	m := OpenLazy(dir, perLoginCap)
	if err := m.Refresh(); err != nil {
		return nil, err
	}
	return m, nil
}

// OpenLazy binds a Manager to dir without an initial Refresh; Acquire and Release read fresh state under lock.
func OpenLazy(dir string, perLoginCap int) *Manager {
	if perLoginCap <= 0 {
		perLoginCap = DefaultPerLoginCap
	}
	m := &Manager{cap: perLoginCap, state: newState()}
	if dir != "" {
		m.path = filepath.Join(dir, "pool.json")
	}
	return m
}

func newState() diskState {
	return diskState{Schema: 1, Slots: []Slot{}, Last: make(map[route.LoginID]uint64)}
}

// Refresh reloads and reaps dead owners. Planning must use Snapshot, never Refresh.
func (m *Manager) Refresh() error {
	return m.update(func(state *diskState) error { return nil })
}

// Acquire atomically rechecks live capacity. Missing owner/time/ID fields are filled for this process.
func (m *Manager) Acquire(slot Slot) (Slot, error) {
	if m == nil {
		return Slot{}, errors.New("slots: nil manager")
	}
	slot, err := prepareSlot(slot)
	if err != nil {
		return Slot{}, err
	}
	err = m.update(func(state *diskState) error {
		for _, existing := range state.Slots {
			if existing.ID == slot.ID {
				return fmt.Errorf("slot %q already exists", slot.ID)
			}
		}
		view := Snapshot{Slots: state.Slots, Cap: m.cap}
		if view.InFlight(slot.Login) >= m.cap {
			return fmt.Errorf("%w: %s (%d)", ErrCapacity, slot.Login, m.cap)
		}
		if state.Sequence == ^uint64(0) {
			return errors.New("slots: acquisition sequence exhausted")
		}
		state.Slots = append(state.Slots, slot)
		state.Sequence++
		state.Last[slot.Login] = state.Sequence
		return nil
	})
	if err != nil {
		return Slot{}, err
	}
	return slot, nil
}

func prepareSlot(slot Slot) (Slot, error) {
	if !slot.Login.Valid() || (slot.Dispatch != "" && !slot.Dispatch.IsValid()) {
		return Slot{}, errors.New("slots: invalid login or dispatch")
	}
	if slot.PID == 0 {
		slot.PID = os.Getpid()
	}
	if slot.StartTime == "" {
		start, err := proc.StartTime(slot.PID)
		if err != nil {
			return Slot{}, err
		}
		slot.StartTime = start
	}
	if !proc.Alive(slot.PID, slot.StartTime) {
		return Slot{}, fmt.Errorf("slots: owner PID %d and start token are not live", slot.PID)
	}
	return stampSlot(slot)
}

func stampSlot(slot Slot) (Slot, error) {
	if slot.ID == "" {
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return Slot{}, err
		}
		slot.ID = hex.EncodeToString(random[:])
	}
	if slot.AcquiredAt.IsZero() {
		slot.AcquiredAt = time.Now().UTC()
	}
	return slot, nil
}

// Release is idempotent and removes only the named slot; unrelated live acquisitions are retained.
func (m *Manager) Release(id string) error {
	if id == "" {
		return errors.New("slots: empty release ID")
	}
	return m.update(func(state *diskState) error {
		state.Slots = slices.DeleteFunc(state.Slots, func(slot Slot) bool { return slot.ID == id })
		return nil
	})
}

func (m *Manager) update(change func(*diskState) error) error {
	if m == nil {
		return errors.New("slots: nil manager")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.path == "" {
		state := cloneState(m.state)
		reap(&state)
		if err := change(&state); err != nil {
			return err
		}
		m.state = state
		return nil
	}
	return routing.WithFileLock(m.path+".lock", func() error {
		state, err := readPool(m.path)
		if err != nil {
			return err
		}
		beforeSlots := len(state.Slots)
		beforeSeq := state.Sequence
		reap(&state)
		if err := change(&state); err != nil {
			return err
		}
		if len(state.Slots) != beforeSlots || state.Sequence != beforeSeq {
			raw, err := json.Marshal(state)
			if err != nil {
				return err
			}
			if err := fsx.WriteAtomicNoSync(m.path, append(raw, '\n'), 0o600); err != nil {
				return err
			}
		}
		m.state = state
		return nil
	})
}

// readPool decodes the state file into a zero value so null or a missing schema cannot reset accounting.
func readPool(path string) (diskState, error) {
	state := newState()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	state = diskState{}
	if err := json.Unmarshal(raw, &state); err != nil {
		return state, fmt.Errorf("slot state: %w", err)
	}
	if state.Schema != 1 {
		return state, fmt.Errorf("slot state: unsupported schema %d", state.Schema)
	}
	if state.Last == nil {
		state.Last = make(map[route.LoginID]uint64)
	}
	return state, validatePool(state)
}

func validatePool(state diskState) error {
	seen := make(map[string]bool)
	for _, slot := range state.Slots {
		if slot.ID == "" || seen[slot.ID] || !slot.Login.Valid() || slot.PID <= 0 || slot.StartTime == "" {
			return fmt.Errorf("slot state: invalid or duplicate slot %q", slot.ID)
		}
		seen[slot.ID] = true
	}
	for login, sequence := range state.Last {
		if !login.Valid() || sequence > state.Sequence {
			return fmt.Errorf("slot state: invalid rotation mark for %q", login)
		}
	}
	return nil
}

func cloneState(state diskState) diskState {
	state.Slots = slices.Clone(state.Slots)
	state.Last = maps.Clone(state.Last)
	return state
}

func reap(state *diskState) {
	type owner struct {
		pid   int
		start string
	}
	live := make(map[owner]bool)
	state.Slots = slices.DeleteFunc(state.Slots, func(slot Slot) bool {
		key := owner{slot.PID, slot.StartTime}
		alive, checked := live[key]
		if !checked {
			alive = proc.Alive(slot.PID, slot.StartTime)
			live[key] = alive
		}
		return !alive
	})
}

// Snapshot captures counts and rotation together; it never touches disk or checks process liveness.
func (m *Manager) Snapshot() Snapshot {
	if m == nil {
		return Snapshot{Cap: DefaultPerLoginCap}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return Snapshot{Slots: slices.Clone(m.state.Slots), Last: maps.Clone(m.state.Last), Cap: m.cap}
}

// List returns the captured slots. Refresh explicitly before planning to observe other processes.
func (m *Manager) List() []Slot { return m.Snapshot().Slots }

func (m *Manager) InFlight(login route.LoginID) int { return m.Snapshot().InFlight(login) }

func (s Snapshot) InFlight(login route.LoginID) int {
	count := 0
	for _, slot := range s.Slots {
		if slot.Login == login {
			count++
		}
	}
	return count
}

// PickLeastLoaded breaks load ties by oldest committed acquisition, then caller order; it never advances state.
func (s Snapshot) PickLeastLoaded(logins []route.LoginID) route.LoginID {
	var best route.LoginID
	load := int(^uint(0) >> 1)
	cap := s.Cap
	if cap <= 0 {
		cap = DefaultPerLoginCap
	}
	for _, login := range logins {
		if !login.Valid() {
			continue
		}
		n := s.InFlight(login)
		if n >= cap || n > load {
			continue
		}
		if best == "" || n < load || s.Last[login] < s.Last[best] {
			best, load = login, n
		}
	}
	return best
}

// PickLeastLoaded uses the same pure selection as a captured planner view.
func (m *Manager) PickLeastLoaded(logins []route.LoginID) route.LoginID {
	return m.Snapshot().PickLeastLoaded(logins)
}
