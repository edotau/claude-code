package lane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

const poolStateRef = "refs/lanes-pool/state"

// ErrPoolBusy is an immediate capacity or CAS-contention answer, never a request to wait on another agent.
var ErrPoolBusy = errors.New("lane pool busy")

// A state write another process beat is tried again after a growing pause, for at most stateWriteWait.
const (
	stateRetryMin  = 5 * time.Millisecond
	stateRetryMax  = 250 * time.Millisecond
	stateWriteWait = 30 * time.Second
)

// leaseNoticeAfter is how long Lease waits for a worktree before it says so.
const leaseNoticeAfter = 30 * time.Second

// PoolOptions bounds this pool's requests. Root defaults to ~/worktrees/<repo>; SeedDir is optional.
type PoolOptions struct {
	Root         string
	Slots        int
	CPUBudget    int
	SeedDir      string
	HoldReleased bool
	Notices      io.Writer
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

// Pool serializes its own transitions; across processes each one compares the previous state blob's OID.
type Pool struct {
	repo     string
	options  PoolOptions
	pid      int
	start    string
	host     string
	mu       sync.Mutex
	held     sync.Map
	labels   sync.Map
	accepted sync.Map
	unusable sync.Map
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
	lease, err := m.claim(ctx, tip, weight)
	if err != nil {
		return nil, err
	}
	if err := m.prepare(ctx, lease.Path, tip); err != nil {
		return nil, errors.Join(err, lease.Release(context.WithoutCancel(ctx)))
	}
	return lease, nil
}

// Lease waits for a worktree in use elsewhere to come free; a wait or a failed release is written to Notices.
func (m *Pool) Lease(ctx context.Context, revision string) (string, func(), error) {
	if m == nil {
		return "", nil, errors.New("worktree pool unavailable outside a git repo")
	}
	start, told := time.Now(), false
	for pause := stateRetryMax; ; pause = min(2*pause, 2*time.Second) {
		lease, err := m.TryAcquire(ctx, revision, 1)
		if err == nil {
			return lease.Path, func() {
				if err := lease.Release(context.WithoutCancel(ctx)); err != nil {
					m.notice("worktree %s stays in use until this run ends: %v", lease.Path, err)
				}
			}, nil
		}
		if !errors.Is(err, ErrPoolBusy) {
			return "", nil, err
		}
		if !told && time.Since(start) > leaseNoticeAfter {
			told = true
			m.notice("waiting for a worktree: %v", err)
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-time.After(pause):
		}
	}
}

func (m *Pool) notice(format string, args ...any) {
	if m.options.Notices != nil {
		fmt.Fprintf(m.options.Notices, format+"\n", args...)
	}
}

func (m *Pool) claim(ctx context.Context, tip string, weight int) (*PoolLease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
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
	m.held.Store(slot.Path, token)
	return &PoolLease{Path: slot.Path, Token: token, pool: m}, nil
}

// load starts an unowned idle pool over when its lane root moved (a repository renamed, a new resolver).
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
		if slices.ContainsFunc(state.Slots, func(s PoolSlot) bool { return s.State != "idle" || s.PID != 0 || s.Token != "" }) {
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
		if slot.Host != m.host || slot.PID <= 0 || slot.Start == "" {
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

// available picks a clean idle slot or adds one; only trees in use count against the limit, never leftover work.
func (m *Pool) available(ctx context.Context, state *poolSnapshot, weight int) (int, error) {
	active := 0
	for _, slot := range state.Slots {
		if slot.State == "active" {
			active++
		}
	}
	if active >= m.options.Slots || activeWeight(state) > m.options.CPUBudget-weight {
		return 0, fmt.Errorf("%w: %d worktrees under %s are in use", ErrPoolBusy, active, m.options.Root)
	}
	for i, slot := range state.Slots {
		if _, skip := m.unusable.Load(slot.Path); skip || slot.State != "idle" || slot.PID != 0 || slot.Token != "" {
			continue
		}
		clean, err := m.reusableSlot(ctx, slot)
		if err != nil {
			return 0, err
		}
		if clean {
			return i, nil
		}
		m.unusable.Store(slot.Path, true)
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

func (m *Pool) reusableSlot(ctx context.Context, slot PoolSlot) (bool, error) {
	clean, err := m.reusable(ctx, slot.Path)
	if err != nil || !clean {
		return clean, err
	}
	if _, err := os.Lstat(slot.Path); errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	head, err := gitx.RevParse(ctx, slot.Path, "HEAD")
	return head == slot.Tip, err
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

// Release retains fan-out ownership until cleanup; other pools relinquish the lease without changing the tree.
func (l *PoolLease) Release(ctx context.Context) error {
	m := l.pool
	if m == nil {
		return errors.New("pool lease has no pool")
	}
	return m.update(ctx, func(state *poolSnapshot) error {
		for i := range state.Slots {
			slot := &state.Slots[i]
			if slot.Path != l.Path || slot.Token != l.Token || slot.State != "active" {
				continue
			}
			previous := *slot
			makeIdle(slot)
			if m.options.HoldReleased {
				slot.PID, slot.Start, slot.Host, slot.Token = previous.PID, previous.Start, previous.Host, previous.Token
			}
			return nil
		}
		return fmt.Errorf("pool lease no longer owns %q: %w", l.Path, gitx.ErrConflict)
	})
}

// update applies change to the current state and writes it, again from a fresh read when another process wrote first.
func (m *Pool) update(ctx context.Context, change func(*poolSnapshot) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	giveUp := time.Now().Add(stateWriteWait)
	for pause := stateRetryMin; ; pause = min(2*pause, stateRetryMax) {
		state, old, err := m.load(ctx)
		if err != nil {
			return err
		}
		if err := change(&state); err != nil {
			return err
		}
		_, err = gitx.WriteJSON(ctx, m.repo, poolStateRef, state, old)
		if !errors.Is(err, gitx.ErrConflict) || time.Now().After(giveUp) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(pause):
		}
	}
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
		var reason string
		switch {
		case keep[slot.Path]:
			slots = append(slots, slot)
			continue
		case slot.State != "idle" || slot.PID != 0 || slot.Token != "":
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
		if _, statErr := os.Lstat(path); statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			skipped = append(skipped, SweepSkipped{Path: path, Reason: "slot dropped, inspect tree: " + statErr.Error()})
			continue
		} else if statErr == nil {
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
	} else if err != nil {
		return err.Error()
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

// Warm checks out count worktrees at revision side by side and leaves them idle, for the next leases to reuse.
func (m *Pool) Warm(ctx context.Context, revision string, count int) ([]string, error) {
	plain := &Pool{repo: m.repo, options: m.options, pid: m.pid, start: m.start, host: m.host}
	plain.options.HoldReleased = false
	var mu sync.Mutex
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	return parallel.Map(ctx, count, make([]struct{}, count), func(ctx context.Context, _ struct{}) (string, error) {
		path, release, err := plain.Lease(ctx, revision)
		if err == nil {
			mu.Lock()
			releases = append(releases, release)
			mu.Unlock()
		}
		return path, err
	})
}

func newPoolToken() (string, error) {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(data[:]), nil
}

// Label connects a leaf identity to its latest leased tree, including retries.
func (m *Pool) Label(path, id string) {
	if m != nil && path != "" {
		m.labels.Store(id, path)
	}
}

// Accept records only the attempt whose patch was applied or empty.
func (m *Pool) Accept(id string, empty bool) {
	if m != nil {
		if path, ok := m.labels.Load(id); ok {
			m.accepted.Store(path, !empty)
		}
	}
}

// Cleanup claims idle trees before cleaning, preserving unaccepted work and retaining at most warm clean slots.
func (m *Pool) Cleanup(ctx context.Context, warm int, dryRun bool) (SweepReport, error) {
	report := SweepReport{Schema: 1, DryRun: dryRun}
	state, old, err := m.load(ctx)
	if err != nil {
		return report, err
	}
	m.reap(&state)
	trees, err := gitx.WorktreeList(ctx, m.repo)
	if err != nil {
		return report, err
	}
	m.findOrphanSlots(&state, trees)
	cwds, err := workingDirectories(ctx)
	if err != nil {
		return report, err
	}
	claimed := m.claimCleanup(&state, trees, cwds, &report)
	if !dryRun {
		if _, err := gitx.WriteJSON(ctx, m.repo, poolStateRef, state, old); err != nil {
			return report, err
		}
	}
	var failures error
	for _, slot := range claimed {
		remove, err := m.cleanSlot(ctx, slot, warm, &report)
		if err != nil {
			report.Skipped = append(report.Skipped, SweepSkipped{Path: slot.Path, Reason: err.Error()})
		} else if !remove {
			warm--
		}
		failures = errors.Join(failures, err)
		if !dryRun {
			failures = errors.Join(failures, m.finishCleanup(ctx, slot, remove && err == nil))
		}
	}
	return report, failures
}

func (m *Pool) findOrphanSlots(state *poolSnapshot, trees []gitx.Worktree) {
	for _, tree := range trees {
		slot := PoolSlot{Path: tree.Path, State: "idle"}
		if m.validateSlot(slot) != nil || !tree.Detached {
			continue
		}
		if !slices.ContainsFunc(state.Slots, func(s PoolSlot) bool { return s.Path == tree.Path }) {
			state.Slots = append(state.Slots, slot)
		}
	}
}

func (m *Pool) claimCleanup(state *poolSnapshot, trees []gitx.Worktree, cwds []string, report *SweepReport) []PoolSlot {
	var claimed []PoolSlot
	for i := range state.Slots {
		slot := &state.Slots[i]
		token, own := m.held.Load(slot.Path)
		own = own && token == slot.Token
		reason := ""
		switch {
		case slot.State != "idle" || (!own && (slot.PID != 0 || slot.Token != "")):
			reason = "owner is alive or cannot be verified"
		case slot.Path == m.repo:
			reason = "current worktree"
		case cwdInside(slot.Path, cwds):
			reason = "live process has its working directory inside the worktree"
		}
		for _, tree := range trees {
			if tree.Path == slot.Path && (!tree.Detached || tree.Locked || tree.Bare) {
				reason = "attached, bare or locked worktree"
			}
		}
		if reason != "" {
			report.Skipped = append(report.Skipped, SweepSkipped{Path: slot.Path, Reason: reason})
			continue
		}
		slot.State, slot.PID, slot.Start, slot.Host = "active", m.pid, m.start, m.host
		slot.Token = "cleanup-" + slot.Token
		claimed = append(claimed, *slot)
	}
	return claimed
}

func (m *Pool) cleanSlot(ctx context.Context, slot PoolSlot, warm int, report *SweepReport) (bool, error) {
	if _, err := os.Lstat(slot.Path); errors.Is(err, os.ErrNotExist) {
		report.Removed = append(report.Removed, slot.Path)
		return true, nil
	}
	if err := checkWorkingDirectory(ctx, slot.Path); err != nil {
		return false, err
	}
	accepted, err := m.acceptedSlot(ctx, slot)
	if err != nil {
		return false, err
	}
	status, err := gitx.StatusPorcelain(ctx, slot.Path)
	if err != nil {
		return false, err
	}
	head, err := gitx.RevParse(ctx, slot.Path, "HEAD")
	if err != nil {
		return false, err
	}
	preserve := !accepted && (len(status) != 0 || head != slot.Tip)
	if preserve {
		if err := m.keepSlot(ctx, slot.Path, report); err != nil {
			return false, err
		}
	}
	if accepted && !report.DryRun {
		if err := gitx.Restore(ctx, slot.Path, slot.Tip); err != nil {
			return false, err
		}
		if _, err := proc.Git(ctx, slot.Path, "clean", "-fd"); err != nil {
			return false, err
		}
	}
	if !preserve && warm > 0 {
		return false, nil
	}
	if !report.DryRun {
		if err := gitx.WorktreeRemove(ctx, m.repo, slot.Path, preserve); err != nil {
			return false, err
		}
	}
	report.Removed = append(report.Removed, slot.Path)
	return true, nil
}

func (m *Pool) acceptedSlot(ctx context.Context, slot PoolSlot) (bool, error) {
	applied, known := m.accepted.Load(slot.Path)
	if !known {
		return false, nil
	}
	if applied == true {
		return true, nil
	}
	patch, err := gitx.DiffSince(ctx, slot.Path, slot.Tip)
	return patch == "" && err == nil, err
}

func (m *Pool) keepSlot(ctx context.Context, path string, report *SweepReport) error {
	ref := "refs/lanes-kept/" + strings.TrimPrefix(filepath.Base(path), ".")
	action := "would preserve as"
	if !report.DryRun {
		if err := m.preserveSlot(ctx, path, ref); err != nil {
			return err
		}
		action = "preserved as"
	}
	report.Pruned += fmt.Sprintf("%s: %s %s\n", path, action, ref)
	return nil
}

func (m *Pool) preserveSlot(ctx context.Context, path, ref string) error {
	old, _, err := gitx.ReadRef(ctx, m.repo, ref)
	if err != nil {
		return err
	}
	if _, err := proc.Git(ctx, path, "add", "-A"); err != nil {
		return err
	}
	tree, err := proc.Git(ctx, path, "write-tree")
	if err != nil {
		return err
	}
	args := []string{"commit-tree", strings.TrimSpace(tree), "-p", "HEAD", "-m", "Preserve unlanded pool work"}
	if old != "" {
		args = append(args, "-p", old)
	}
	commit, err := proc.Git(ctx, path, args...)
	if err != nil {
		return err
	}
	return gitx.CASUpdate(ctx, m.repo, ref, strings.TrimSpace(commit), old)
}

func (m *Pool) finishCleanup(ctx context.Context, claimed PoolSlot, remove bool) error {
	return m.update(ctx, func(state *poolSnapshot) error {
		index := slices.IndexFunc(state.Slots, func(s PoolSlot) bool { return s.Path == claimed.Path })
		if index < 0 || state.Slots[index].Token != claimed.Token {
			return fmt.Errorf("cleanup lease changed: %s", claimed.Path)
		}
		if remove {
			state.Slots = slices.Delete(state.Slots, index, index+1)
		} else {
			makeIdle(&state.Slots[index])
		}
		return nil
	})
}
