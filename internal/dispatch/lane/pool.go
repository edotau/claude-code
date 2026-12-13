package lane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

const poolStateRef = "refs/lanes-pool/state"

// ErrPoolBusy is an immediate capacity or CAS-contention answer, never a request to wait on another agent.
var ErrPoolBusy = errors.New("lane pool busy")

// ErrPoolFull is an ErrPoolBusy no wait can clear: no slot is in use, and every idle one is dirty or locked.
var ErrPoolFull = fmt.Errorf("%w: no pool worktree is free and none is in use", ErrPoolBusy)

// PoolOptions bounds this pool's requests. Root defaults to ~/worktrees/<repo>; SeedDir is optional.
type PoolOptions struct {
	Root      string
	Slots     int
	CPUBudget int
	SeedDir   string
}

// PoolSlot is the persisted ownership record. State is active or idle; a PID is always paired with its start token.
type PoolSlot struct {
	Path   string `json:"path"`
	State  string `json:"state"`
	PID    int    `json:"pid,omitempty"`
	Start  string `json:"start,omitempty"`
	Host   string `json:"host,omitempty"`
	Token  string `json:"token,omitempty"`
	Weight int    `json:"weight,omitempty"`
	Tip    string `json:"tip,omitempty"`
}

type poolSnapshot struct {
	Schema int        `json:"schema"`
	Root   string     `json:"root"`
	Slots  []PoolSlot `json:"slots"`
}

// Pool has no cross-session mutex; every ownership transition compares the previous state blob's OID.
type Pool struct {
	repo    string
	options PoolOptions
	pid     int
	start   string
	host    string
}

// PoolLease identifies exactly one acquisition. Release cannot clear a newer owner's token.
type PoolLease struct {
	Path  string
	Token string
	pool  *Pool
}

// DefaultRoot is ~/worktrees/<repo name>, the name paths.RepoName gives the main checkout and every linked lane.
func DefaultRoot(repo string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "worktrees", paths.RepoName(repo)), nil
}

// NewPool captures stable process identity without creating files or acquiring a pool slot.
func NewPool(repo string, options PoolOptions) (*Pool, error) {
	var err error
	if options.Root == "" {
		options.Root, err = DefaultRoot(repo)
		if err != nil {
			return nil, err
		}
	}
	options.Root, err = fsx.Canonical(options.Root)
	if err != nil {
		return nil, err
	}
	repo, err = fsx.Canonical(repo)
	if err != nil {
		return nil, err
	}
	if options.Slots <= 0 {
		options.Slots = runtime.NumCPU()
	}
	if options.CPUBudget <= 0 {
		options.CPUBudget = runtime.NumCPU()
	}
	start, err := proc.StartTime(os.Getpid())
	if err != nil {
		return nil, err
	}
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	return &Pool{repo: repo, options: options, pid: os.Getpid(), start: start, host: host}, nil
}

// List returns a liveness-adjusted view without writing; unknown or foreign-host owners remain active.
func (m *Pool) List(ctx context.Context) ([]PoolSlot, error) {
	state, _, err := m.load(ctx)
	if err != nil {
		return nil, err
	}
	m.reap(&state)
	return state.Slots, nil
}

// TryAcquire claims once and returns immediately on contention. It never cleans or discards dirty work.
func (m *Pool) TryAcquire(ctx context.Context, revision string, weight int) (*PoolLease, error) {
	if weight <= 0 {
		weight = 1
	}
	tip, err := gitx.RevParse(ctx, m.repo, revision+"^{commit}")
	if err != nil {
		return nil, err
	}
	state, old, err := m.load(ctx)
	if err != nil {
		return nil, err
	}
	m.reap(&state)
	index, err := m.available(ctx, &state, weight)
	if err != nil {
		return nil, err
	}
	token, err := newPoolToken()
	if err != nil {
		return nil, err
	}
	slot := &state.Slots[index]
	*slot = PoolSlot{Path: slot.Path, State: "active", PID: m.pid, Start: m.start, Host: m.host,
		Token: token, Weight: weight, Tip: tip}
	if _, err := gitx.WriteJSON(ctx, m.repo, poolStateRef, state, old); err != nil {
		if errors.Is(err, gitx.ErrConflict) {
			return nil, errors.Join(ErrPoolBusy, err)
		}
		return nil, err
	}
	lease := &PoolLease{Path: slot.Path, Token: token, pool: m}
	if err := m.prepare(ctx, slot.Path, tip); err != nil {
		return nil, errors.Join(err, lease.Release(context.WithoutCancel(ctx)))
	}
	return lease, nil
}

func (m *Pool) load(ctx context.Context) (poolSnapshot, string, error) {
	var state poolSnapshot
	oid, exists, err := gitx.ReadJSON(ctx, m.repo, poolStateRef, &state)
	if err != nil {
		return state, oid, err
	}
	if !exists {
		zero, err := gitx.ZeroOID(ctx, m.repo)
		return poolSnapshot{Schema: 1, Root: m.options.Root}, zero, err
	}
	if state.Schema != 1 {
		return state, oid, errors.New("pool state schema differs from this pool")
	}
	if state.Root != m.options.Root {
		// The lane root moved (a repository renamed, a new resolver): an idle pool starts over under the new root.
		if slices.ContainsFunc(state.Slots, func(s PoolSlot) bool { return s.State != "idle" }) {
			return state, oid, fmt.Errorf("pool state belongs to root %q, where a slot is still active", state.Root)
		}
		return poolSnapshot{Schema: 1, Root: m.options.Root}, oid, nil
	}
	for _, slot := range state.Slots {
		if err := m.validateSlot(slot); err != nil {
			return state, oid, err
		}
	}
	return state, oid, nil
}

func (m *Pool) validateSlot(slot PoolSlot) error {
	within, err := fsx.Within(m.options.Root, slot.Path)
	if err != nil {
		return err
	}
	if !within || filepath.Dir(slot.Path) != m.options.Root || !strings.HasPrefix(filepath.Base(slot.Path), ".pool-") {
		return fmt.Errorf("pool slot outside its root: %q", slot.Path)
	}
	if slot.State != "active" && slot.State != "idle" {
		return fmt.Errorf("unknown pool slot state %q", slot.State)
	}
	return nil
}

func (m *Pool) reap(state *poolSnapshot) {
	for i := range state.Slots {
		slot := &state.Slots[i]
		if slot.State != "active" || slot.Host != m.host || slot.PID <= 0 || slot.Start == "" {
			continue
		}
		if !proc.Alive(slot.PID, slot.Start) {
			makeIdle(slot)
		}
	}
}

func makeIdle(slot *PoolSlot) {
	slot.State = "idle"
	slot.PID, slot.Weight = 0, 0
	slot.Start, slot.Host, slot.Token = "", "", ""
}

func (m *Pool) available(ctx context.Context, state *poolSnapshot, weight int) (int, error) {
	if weight > m.options.CPUBudget || activeWeight(state) > m.options.CPUBudget-weight {
		return 0, ErrPoolBusy
	}
	for i, slot := range state.Slots {
		if slot.State != "idle" {
			continue
		}
		clean, err := m.reusable(ctx, slot.Path)
		if err != nil {
			return 0, err
		}
		if clean {
			return i, nil
		}
	}
	if len(state.Slots) >= m.options.Slots {
		if activeWeight(state) == 0 { // the pool never cleans a worktree, so nothing here will free one
			return 0, fmt.Errorf("%w: all %d under %s hold uncommitted work", ErrPoolFull, len(state.Slots), m.options.Root)
		}
		return 0, ErrPoolBusy
	}
	token, err := newPoolToken()
	if err != nil {
		return 0, err
	}
	path := filepath.Join(m.options.Root, ".pool-"+token)
	state.Slots = append(state.Slots, PoolSlot{Path: path, State: "idle"})
	return len(state.Slots) - 1, nil
}

func activeWeight(state *poolSnapshot) int {
	used := 0
	for _, slot := range state.Slots {
		if slot.State == "active" {
			used += max(1, slot.Weight)
		}
	}
	return used
}

func (m *Pool) reusable(ctx context.Context, path string) (bool, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	trees, err := gitx.WorktreeList(ctx, m.repo)
	if err != nil {
		return false, err
	}
	for _, tree := range trees {
		if tree.Path == path && tree.Detached && !tree.Locked {
			status, err := gitx.StatusPorcelain(ctx, path)
			return len(status) == 0, err
		}
	}
	return false, nil
}

func (m *Pool) prepare(ctx context.Context, path, tip string) error {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(m.options.Root, 0o755); err != nil {
			return err
		}
		if err := gitx.WorktreeAdd(ctx, m.repo, gitx.AddSpec{Path: path, Base: tip, Detach: true}); err != nil {
			return err
		}
		if m.options.SeedDir != "" {
			return Seed(ctx, m.options.SeedDir, path)
		}
		return nil
	}
	clean, err := m.reusable(ctx, path)
	if err != nil || !clean {
		return errors.Join(err, fmt.Errorf("pool worktree is no longer reusable: %s", path))
	}
	return gitx.CheckoutDetached(ctx, path, tip)
}

// Release relinquishes only this lease; dirty work remains on disk and is skipped by future acquisitions.
func (l *PoolLease) Release(ctx context.Context) error {
	m := l.pool
	if m == nil {
		return errors.New("pool lease has no pool")
	}
	state, old, err := m.load(ctx)
	if err != nil {
		return err
	}
	for i := range state.Slots {
		slot := &state.Slots[i]
		if slot.Path != l.Path || slot.Token != l.Token {
			continue
		}
		makeIdle(slot)
		_, err := gitx.WriteJSON(ctx, m.repo, poolStateRef, state, old)
		return err
	}
	return fmt.Errorf("pool lease no longer owns %q: %w", l.Path, gitx.ErrConflict)
}

// Discard removes this pool's idle, clean worktrees outside keep and drops their slots. Active slots (a live owner,
// or a foreign host's) and dirty trees stay; each one that stays or fails is returned in skipped with its reason.
func (m *Pool) Discard(ctx context.Context, keep map[string]bool) (removed []string, skipped []SweepSkipped, err error) {
	state, old, err := m.load(ctx)
	if err != nil {
		return nil, nil, err
	}
	m.reap(&state)
	var slots []PoolSlot
	var drop []string
	for _, slot := range state.Slots {
		reason := ""
		switch {
		case keep[slot.Path]:
			slots = append(slots, slot)
			continue
		case slot.State != "idle":
			reason = "owner is alive"
		default:
			reason = m.mustStay(ctx, slot.Path)
		}
		if reason != "" {
			slots = append(slots, slot)
			skipped = append(skipped, SweepSkipped{Path: slot.Path, Reason: reason})
			continue
		}
		drop = append(drop, slot.Path)
	}
	state.Slots = slots
	// The slots leave the state before any tree is deleted, so no acquirer can claim a tree that is going away.
	if _, err := gitx.WriteJSON(ctx, m.repo, poolStateRef, state, old); err != nil {
		return nil, skipped, err
	}
	for _, path := range drop {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			if rmErr := gitx.WorktreeRemove(ctx, m.repo, path, false); rmErr != nil {
				skipped = append(skipped, SweepSkipped{Path: path, Reason: "slot dropped, tree left: " + rmErr.Error()})
				continue
			}
		}
		removed = append(removed, path)
	}
	return removed, skipped, nil
}

// mustStay returns why an idle tree is not discarded, or "" when it is clean or already gone.
func (m *Pool) mustStay(ctx context.Context, path string) string {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return ""
	}
	clean, err := m.reusable(ctx, path)
	if err != nil {
		return err.Error()
	}
	if !clean {
		return "dirty or locked worktree"
	}
	return ""
}

// Warm prepares up to count idle slots, returning immediately if capacity is in use by another process.
func (m *Pool) Warm(ctx context.Context, revision string, count int) (err error) {
	var leases []*PoolLease
	defer func() {
		for _, lease := range leases {
			err = errors.Join(err, lease.Release(context.WithoutCancel(ctx)))
		}
	}()
	for range count {
		lease, err := m.TryAcquire(ctx, revision, 1)
		if err != nil {
			return err
		}
		leases = append(leases, lease)
	}
	return nil
}

func newPoolToken() (string, error) {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(data[:]), nil
}
