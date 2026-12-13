package workflow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

// Defaults of a Runner.
const (
	DefaultSlots    = 4
	DefaultSlotWait = 15 * time.Minute
	DefaultCooldown = 2 * time.Second
)

// stampLayout is the UTC stamp of ids.DispatchID ("<stamp>-<agent>"), as internal/agents mints it.
const stampLayout = "20060102T150405.000"

// LaunchFunc runs one leaf in workdir ("" for the caller's directory) and asks for output matching schema.
type LaunchFunc func(ctx context.Context, b subagents.Brief, workdir string, schema []byte) (subagents.Completion, error)

// LeaseFunc checks out a detached worktree at base; release returns it.
type LeaseFunc func(ctx context.Context, base string) (dir string, release func(), err error)

// DiffFunc computes the patch of dir against base; the harness writes it, never the model.
type DiffFunc func(ctx context.Context, dir, base string) (string, error)

// OwnsFunc reports an overlap of owned paths between briefs that run at the same time.
type OwnsFunc func(briefs []subagents.Brief) error

// Hooks run synchronously around each leaf with the leaf's context; a nil hook is not called.
type Hooks struct {
	Before func(ctx context.Context, id ids.DispatchID, b subagents.Brief)
	After  func(ctx context.Context, id ids.DispatchID, o subagents.LeafOutcome) // always runs once Before ran
	Error  func(ctx context.Context, id ids.DispatchID, e subagents.DispatchError)
}

// SpilloverFunc selects a fallback route when a leaf fails with rate-limit, quota, or transient errors.
type SpilloverFunc func(ctx context.Context, failed route.Overlay, kind status.ErrorKind) (route.Overlay, bool)

// Config is what the cli layer wires in; this package imports no launcher.
type Config struct {
	Slots         int            // leaves running at once in this process; DefaultSlots when zero
	MinSlots      int            // optional adaptive lower bound when MaxSlots > Slots
	MaxSlots      int            // optional adaptive upper bound; when > Slots, AIMD+Gradient2 governs concurrency
	SlotWait      time.Duration  // how long a leaf waits for a slot; DefaultSlotWait when zero
	ProviderSlots map[string]int // optional per-"provider/profile" or per-"provider" concurrency caps
	Spillover     SpilloverFunc  // optional fallback route selector on rate-limit/quota/transient failures
	Cooldown      time.Duration  // pause before spillover retry; DefaultCooldown when zero, negative disables wait
	MaxSpillovers int            // spillover retries per leaf when Spillover is set (default 1 when <= 0)
	Hooks         Hooks
	Launch        LaunchFunc
	Lease         LeaseFunc
	Diff          DiffFunc
	CheckOwns     OwnsFunc
}

// ErrStopped is returned by a step that the runner's Stop ended or refused to start.
var ErrStopped = errors.New("pattern: runner stopped")

// SlotTimeoutError says a leaf waited longer than SlotWait for a slot and never launched.
type SlotTimeoutError struct {
	ID   ids.DispatchID
	Wait time.Duration
}

func (e *SlotTimeoutError) Error() string {
	return fmt.Sprintf("pattern: leaf %s waited %s for a slot", e.ID, e.Wait)
}

// Runner is the one process limiter and stop switch; build it once per process with New and pass it in.
type Runner struct {
	cfg         Config
	capSlots    int
	adaptive    *parallel.AdaptiveLimiter
	slots       chan int                 // free slot numbers; only a running leaf holds one, never a coordinator
	providerSem map[string]chan struct{} // optional per-provider/profile concurrency semaphores
	// halt is the stop channel (halt.Done()); a context so a leaf's own context can follow it without a watcher.
	halt       context.Context
	cancelHalt context.CancelFunc
	wg         sync.WaitGroup
	stopMu     sync.RWMutex
	stopped    bool
	running    []ids.DispatchID // running[i] is written only by the holder of slot i under stopMu.RLock
	lastMS     atomic.Int64     // last minted UTC epoch ms, so two leaves never share an id
}

type slotLease struct {
	index   int
	sem     chan struct{}
	lease   parallel.Lease
	outcome parallel.Outcome
}

// AdmissionLimit bounds active scheduler goroutines so per-provider bulkheads do not cause head-of-line blocking
// of ready leaves targeting other providers while global slots still cap concurrent execution.
func (r *Runner) AdmissionLimit(total int) int {
	if total <= 0 {
		return 0
	}
	if len(r.providerSem) == 0 {
		return min(total, r.capSlots)
	}
	return min(total, max(r.capSlots*4, 16))
}

// AdaptiveStats returns live adaptive limiter metrics, or a static snapshot when MaxSlots is not set.
func (r *Runner) AdaptiveStats() parallel.AdaptiveStats {
	if r.adaptive != nil {
		return r.adaptive.Stats()
	}
	return parallel.AdaptiveStats{Limit: r.capSlots, PeakLimit: r.capSlots, Min: r.capSlots, Max: r.capSlots}
}

// New checks the wired functions and builds the runner.
func New(cfg Config) (*Runner, error) {
	if cfg.Launch == nil || cfg.Lease == nil || cfg.Diff == nil || cfg.CheckOwns == nil {
		return nil, errors.New("pattern: Launch, Lease, Diff and CheckOwns are required")
	}
	if cfg.Slots < 0 || cfg.MinSlots < 0 || cfg.MaxSlots < 0 || cfg.SlotWait < 0 {
		return nil, fmt.Errorf("pattern: negative slots %d or slot wait %s", cfg.Slots, cfg.SlotWait)
	}
	if cfg.Slots == 0 {
		cfg.Slots = DefaultSlots
	}
	if cfg.SlotWait == 0 {
		cfg.SlotWait = DefaultSlotWait
	}
	capSlots := max(cfg.Slots, cfg.MaxSlots)
	r := &Runner{cfg: cfg, capSlots: capSlots, slots: make(chan int, capSlots), running: make([]ids.DispatchID, capSlots)}
	if cfg.MaxSlots > cfg.Slots {
		r.adaptive = parallel.NewAdaptiveLimiter(parallel.AdaptiveConfig{
			Min: cmp.Or(cfg.MinSlots, min(2, cfg.Slots)), Initial: cfg.Slots, Max: cfg.MaxSlots, Cooldown: cfg.Cooldown,
		})
	}
	if len(cfg.ProviderSlots) > 0 {
		r.providerSem = make(map[string]chan struct{}, len(cfg.ProviderSlots))
		for k, cap := range cfg.ProviderSlots {
			if cap > 0 {
				r.providerSem[k] = make(chan struct{}, cap)
			}
		}
	}
	r.halt, r.cancelHalt = context.WithCancel(context.Background())
	for i := range capSlots {
		r.slots <- i
	}
	return r, nil
}

// Stop cancels the running leaves, which discard their patches, waits for them, and returns their ids sorted.
// A leaf that has not launched yet never will; Stop is final for the runner.
func (r *Runner) Stop() []ids.DispatchID {
	r.stopMu.Lock()
	r.stopped = true
	r.cancelHalt()
	var out []ids.DispatchID
	for _, id := range r.running {
		if id != "" {
			out = append(out, id)
		}
	}
	r.stopMu.Unlock()
	r.wg.Wait()
	slices.Sort(out)
	return out
}

func (r *Runner) semFor(ov route.Overlay) chan struct{} {
	if len(r.providerSem) == 0 || ov.Provider == "" {
		return nil
	}
	if ov.Profile != "" {
		if sem, ok := r.providerSem[string(ov.Provider)+"/"+string(ov.Profile)]; ok {
			return sem
		}
	}
	return r.providerSem[string(ov.Provider)]
}

// acquire takes a global slot (and provider semaphore when configured) for id, taking a 0-alloc fast path
// before allocating a SlotWait timer when a slot is immediately free.
func (r *Runner) acquire(ctx context.Context, id ids.DispatchID, ov route.Overlay) (slotLease, error) {
	if r.halted() {
		return slotLease{}, ErrStopped
	}
	sem := r.semFor(ov)
	if lease, ok, err := r.tryAcquireFast(id, sem); ok || err != nil {
		return lease, err
	}
	return r.acquireSlow(ctx, id, sem)
}

func (r *Runner) tryAcquireFast(id ids.DispatchID, sem chan struct{}) (slotLease, bool, error) {
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			return slotLease{}, false, nil
		}
	}
	var aLease parallel.Lease
	if r.adaptive != nil {
		var ok bool
		if aLease, ok = r.adaptive.TryAcquire(); !ok {
			releaseSem(sem)
			return slotLease{}, false, nil
		}
	}
	select {
	case i := <-r.slots:
		s, err := r.claimSlot(i, id, sem, aLease)
		return s, true, err
	default:
		aLease.Release(parallel.OutcomeIgnore)
		releaseSem(sem)
		return slotLease{}, false, nil
	}
}

func (r *Runner) acquireSlow(ctx context.Context, id ids.DispatchID, sem chan struct{}) (slotLease, error) {
	t := time.NewTimer(r.cfg.SlotWait)
	defer t.Stop()
	// Acquire per-provider bulkhead before global adaptive/slot permits so a saturated provider never starves others.
	if sem != nil {
		if err := r.acquireSem(ctx, id, t, sem); err != nil {
			return slotLease{}, err
		}
	}
	var aLease parallel.Lease
	if r.adaptive != nil {
		var err error
		if aLease, err = r.acquireAdaptive(ctx, id); err != nil {
			releaseSem(sem)
			return slotLease{}, err
		}
	}
	select {
	case i := <-r.slots:
		return r.claimSlot(i, id, sem, aLease)
	case <-r.halt.Done():
		aLease.Release(parallel.OutcomeIgnore)
		releaseSem(sem)
		return slotLease{}, ErrStopped
	case <-ctx.Done():
		aLease.Release(parallel.OutcomeIgnore)
		releaseSem(sem)
		return slotLease{}, ctx.Err()
	case <-t.C:
		aLease.Release(parallel.OutcomeIgnore)
		releaseSem(sem)
		return slotLease{}, &SlotTimeoutError{ID: id, Wait: r.cfg.SlotWait}
	}
}

func (r *Runner) acquireAdaptive(ctx context.Context, id ids.DispatchID) (parallel.Lease, error) {
	waitCtx, cancel := context.WithTimeout(ctx, r.cfg.SlotWait)
	defer cancel()
	stopHalt := context.AfterFunc(r.halt, cancel)
	defer stopHalt()
	lease, err := r.adaptive.Acquire(waitCtx)
	if err == nil {
		return lease, nil
	}
	if r.halted() {
		return parallel.Lease{}, ErrStopped
	}
	if ctx.Err() != nil {
		return parallel.Lease{}, ctx.Err()
	}
	return parallel.Lease{}, &SlotTimeoutError{ID: id, Wait: r.cfg.SlotWait}
}

func (r *Runner) claimSlot(i int, id ids.DispatchID, sem chan struct{}, aLease parallel.Lease) (slotLease, error) {
	r.stopMu.RLock()
	if r.stopped {
		r.stopMu.RUnlock()
		r.slots <- i
		releaseSem(sem)
		aLease.Release(parallel.OutcomeIgnore)
		return slotLease{}, ErrStopped
	}
	r.running[i] = id
	r.wg.Add(1)
	r.stopMu.RUnlock()
	return slotLease{index: i, sem: sem, lease: aLease, outcome: parallel.OutcomeIgnore}, nil
}

func (r *Runner) acquireSem(ctx context.Context, id ids.DispatchID, t *time.Timer, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-r.halt.Done():
		return ErrStopped
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return &SlotTimeoutError{ID: id, Wait: r.cfg.SlotWait}
	}
}

func releaseSem(sem chan struct{}) {
	if sem != nil {
		<-sem
	}
}

// release frees lease's global slot, optional provider semaphore, and reports outcome to AdaptiveLimiter.
func (r *Runner) release(lease *slotLease) {
	r.stopMu.RLock()
	r.running[lease.index] = ""
	r.stopMu.RUnlock()
	r.slots <- lease.index
	releaseSem(lease.sem)
	lease.lease.Release(lease.outcome)
	r.wg.Done()
}

func (r *Runner) waitCooldown(ctx context.Context) error {
	d := r.cfg.Cooldown
	if d < 0 {
		return nil
	}
	if d == 0 {
		d = DefaultCooldown
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-r.halt.Done():
		return ErrStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

// halted reports that Stop ran.
func (r *Runner) halted() bool { return r.halt.Err() != nil }

// mint stamps a dispatch id unique in this process: a stamp equal to the last one moves on by a millisecond.
func (r *Runner) mint(agent route.AgentID) ids.DispatchID {
	name := string(agent)
	if name == "" {
		name = "leaf"
	}
	nowMS := time.Now().UTC().UnixMilli()
	for {
		prev := r.lastMS.Load()
		next := nowMS
		if next <= prev {
			next = prev + 1
		}
		if r.lastMS.CompareAndSwap(prev, next) {
			nowMS = next
			break
		}
	}
	var buf [48]byte
	b := time.UnixMilli(nowMS).UTC().AppendFormat(buf[:0], stampLayout)
	b = append(b, '-')
	b = append(b, name...)
	return ids.DispatchID(b)
}
