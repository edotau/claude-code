package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// LockReason is the git worktree lock reason applied to warm pool slots.
const LockReason = "lanes:pool"

// Config configures a warm detached worktree Pool.
type Config struct {
	MainDir   string
	PoolDir   string
	Slots     int
	CPUBudget int
}

// Slot represents a leased warm worktree directory and its allocated CPU budget.
type Slot struct {
	ID       int
	Dir      string
	Budget   int // Budget = allocated -p / GOMAXPROCS for this acquisition
	released atomic.Bool
}

// Pool manages a fixed number of warm detached git worktree slots and CPU budget.
type Pool struct {
	cfg       Config
	slots     chan int
	cpu       *Weighted
	mu        sync.Mutex
	provMu    sync.Mutex
	ready     map[int]bool
	closed    bool
	closeOnce sync.Once
	closedCh  chan struct{}
}

// New initializes a Pool with slot channels and a CPU Weighted semaphore.
func New(cfg Config) (*Pool, error) {
	if strings.TrimSpace(cfg.MainDir) == "" {
		return nil, errors.New("pool: MainDir is required")
	}
	if strings.TrimSpace(cfg.PoolDir) == "" {
		cfg.PoolDir = defaultPoolDir(cfg.MainDir)
	}
	if cfg.Slots <= 0 {
		cfg.Slots = min(8, max(2, runtime.NumCPU()/4))
	}
	if cfg.CPUBudget <= 0 {
		cfg.CPUBudget = max(1, runtime.NumCPU())
	}
	p := &Pool{
		cfg:      cfg,
		slots:    make(chan int, cfg.Slots),
		cpu:      NewWeighted(int64(cfg.CPUBudget)),
		ready:    make(map[int]bool, cfg.Slots),
		closedCh: make(chan struct{}),
	}
	for i := range cfg.Slots {
		p.slots <- i
	}
	return p, nil
}

// Size returns the total number of worktree slots in the pool.
func (p *Pool) Size() int {
	return p.cfg.Slots
}

// CPUBudget returns the total CPU budget managed by the pool.
func (p *Pool) CPUBudget() int {
	return p.cfg.CPUBudget
}

// Acquire leases a free Slot and CPU weight (clamped to [1, CPUBudget]).
func (p *Pool) Acquire(ctx context.Context, weight int) (*Slot, error) {
	if err := p.checkOpen(); err != nil {
		return nil, err
	}
	weight = min(p.cfg.CPUBudget, max(1, weight))
	slotID, err := p.acquireSlotID(ctx)
	if err != nil {
		return nil, err
	}
	if err := p.cpu.Acquire(ctx, int64(weight)); err != nil {
		p.slots <- slotID
		return nil, err
	}
	dir := p.slotDir(slotID)
	if err := p.ensureSlot(ctx, slotID, dir); err != nil {
		p.cpu.Release(int64(weight))
		p.slots <- slotID
		return nil, err
	}
	return &Slot{ID: slotID, Dir: dir, Budget: weight}, nil
}

// Release returns both the allocated CPU weight and the Slot back to the pool.
func (p *Pool) Release(s *Slot) {
	if s == nil || !s.released.CompareAndSwap(false, true) {
		return
	}
	if s.Budget > 0 {
		p.cpu.Release(int64(s.Budget))
		s.Budget = 0
	}
	p.slots <- s.ID
}

// Checkout performs an incremental force-checkout to commitOID and cleans untracked files.
func (p *Pool) Checkout(ctx context.Context, s *Slot, commitOID string) error {
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return errors.New("pool: invalid slot for checkout")
	}
	if strings.TrimSpace(commitOID) == "" {
		return errors.New("pool: commitOID is required for checkout")
	}
	if err := runGit(ctx, s.Dir, "checkout", "--detach", "--force", "-q", commitOID); err != nil {
		return fmt.Errorf("pool: checkout %s in slot %d: %w", commitOID, s.ID, err)
	}
	// CRITICAL: no -x flag so ignored build caches and venvs survive across rungs.
	if err := runGit(ctx, s.Dir, "clean", "-fdq"); err != nil {
		return fmt.Errorf("pool: clean slot %d: %w", s.ID, err)
	}
	return nil
}

// EnsureAll eagerly provisions all slot worktrees in the pool.
func (p *Pool) EnsureAll(ctx context.Context) error {
	if err := p.checkOpen(); err != nil {
		return err
	}
	for i := range p.cfg.Slots {
		if err := p.ensureSlot(ctx, i, p.slotDir(i)); err != nil {
			return err
		}
	}
	return nil
}

// Close marks the pool closed without deleting warm worktree directories on disk.
func (p *Pool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeOnce.Do(func() {
		p.closed = true
		close(p.closedCh)
	})
	return nil
}

func (p *Pool) checkOpen() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrPoolClosed
	}
	return nil
}

func (p *Pool) acquireSlotID(ctx context.Context) (int, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-p.closedCh:
		return 0, ErrPoolClosed
	case id := <-p.slots:
		if err := p.checkOpen(); err != nil {
			p.slots <- id
			return 0, err
		}
		return id, nil
	}
}

func (p *Pool) slotDir(id int) string {
	return filepath.Join(p.cfg.PoolDir, fmt.Sprintf("slot-%d", id))
}

func defaultPoolDir(mainDir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := runGitOutput(ctx, mainDir, "rev-parse", "--git-common-dir")
	if err != nil {
		return filepath.Join(mainDir, ".git", "lanes-pool")
	}
	common := strings.TrimSpace(out)
	if common == "" {
		return filepath.Join(mainDir, ".git", "lanes-pool")
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(mainDir, common)
	}
	return filepath.Join(filepath.Clean(common), "lanes-pool")
}

func (p *Pool) isSlotReady(id int, dir string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false, ErrPoolClosed
	}
	return p.ready[id] && hasGitFile(dir), nil
}

func (p *Pool) ensureSlot(ctx context.Context, id int, dir string) error {
	if ready, err := p.isSlotReady(id, dir); err != nil || ready {
		return err
	}
	p.provMu.Lock()
	defer p.provMu.Unlock()
	if ready, err := p.isSlotReady(id, dir); err != nil || ready {
		return err
	}
	if err := os.MkdirAll(p.cfg.PoolDir, 0o755); err != nil {
		return fmt.Errorf("pool: mkdir pool dir: %w", err)
	}
	if !hasGitFile(dir) {
		if err := provisionWorktree(ctx, p.cfg.MainDir, dir); err != nil {
			return err
		}
	}
	p.mu.Lock()
	p.ready[id] = true
	p.mu.Unlock()
	return nil
}

func hasGitFile(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func provisionWorktree(ctx context.Context, mainDir, slotDir string) error {
	if _, err := os.Lstat(slotDir); err == nil && !hasGitFile(slotDir) {
		if err := os.RemoveAll(slotDir); err != nil {
			return fmt.Errorf("pool: clean stale slot %s: %w", slotDir, err)
		}
	}
	if err := runGit(ctx, mainDir, "worktree", "add", "--detach", "--no-checkout", slotDir, "HEAD"); err != nil {
		return fmt.Errorf("pool: worktree add %s: %w", slotDir, err)
	}
	if err := runGit(ctx, mainDir, "worktree", "lock", "--reason", LockReason, slotDir); err != nil {
		if !strings.Contains(err.Error(), "already locked") {
			return fmt.Errorf("pool: worktree lock %s: %w", slotDir, err)
		}
	}
	return nil
}

func runGit(ctx context.Context, dir string, args ...string) error {
	_, err := runGitOutput(ctx, dir, args...)
	return err
}

func runGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	fullArgs := make([]string, 0, 5+len(args))
	fullArgs = append(fullArgs, "-C", dir, "-c", "gc.auto=0", "-c", "maintenance.auto=false")
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = append(gitSanitizedEnv(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

func gitSanitizedEnv() []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw)+1)
	for _, kv := range raw {
		if strings.HasPrefix(kv, "GIT_DIR=") ||
			strings.HasPrefix(kv, "GIT_WORK_TREE=") ||
			strings.HasPrefix(kv, "GIT_INDEX_FILE=") ||
			strings.HasPrefix(kv, "GIT_COMMON_DIR=") ||
			strings.HasPrefix(kv, "GIT_PREFIX=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}
