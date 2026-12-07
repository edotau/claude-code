package pattern

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// Defaults of a Runner.
const (
	DefaultSlots    = 4
	DefaultSlotWait = 15 * time.Minute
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

// Config is what the cli layer wires in; this package imports no launcher.
type Config struct {
	Slots     int           // leaves running at once in this process; DefaultSlots when zero
	SlotWait  time.Duration // how long a leaf waits for a slot; DefaultSlotWait when zero
	Hooks     Hooks
	Launch    LaunchFunc
	Lease     LeaseFunc
	Diff      DiffFunc
	CheckOwns OwnsFunc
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
	cfg   Config
	slots chan int // free slot numbers; only a running leaf holds one, never a coordinator
	// halt is the stop channel (halt.Done()); a context so a leaf's own context can follow it without a watcher.
	halt       context.Context
	cancelHalt context.CancelFunc
	wg         sync.WaitGroup
	mu         sync.Mutex
	stopped    bool
	running    []ids.DispatchID // running[i] is written only by the holder of slot i, under mu
	last       time.Time        // last minted stamp, so two leaves never share an id
}

// New checks the wired functions and builds the runner.
func New(cfg Config) (*Runner, error) {
	if cfg.Launch == nil || cfg.Lease == nil || cfg.Diff == nil || cfg.CheckOwns == nil {
		return nil, errors.New("pattern: Launch, Lease, Diff and CheckOwns are required")
	}
	if cfg.Slots < 0 || cfg.SlotWait < 0 {
		return nil, fmt.Errorf("pattern: negative slots %d or slot wait %s", cfg.Slots, cfg.SlotWait)
	}
	if cfg.Slots == 0 {
		cfg.Slots = DefaultSlots
	}
	if cfg.SlotWait == 0 {
		cfg.SlotWait = DefaultSlotWait
	}
	r := &Runner{cfg: cfg, slots: make(chan int, cfg.Slots), running: make([]ids.DispatchID, cfg.Slots)}
	r.halt, r.cancelHalt = context.WithCancel(context.Background())
	for i := range cfg.Slots {
		r.slots <- i
	}
	return r, nil
}

// Stop cancels the running leaves, which discard their patches, waits for them, and returns their ids sorted.
// A leaf that has not launched yet never will; Stop is final for the runner.
func (r *Runner) Stop() []ids.DispatchID {
	r.mu.Lock()
	r.stopped = true
	r.cancelHalt()
	var out []ids.DispatchID
	for _, id := range r.running {
		if id != "" {
			out = append(out, id)
		}
	}
	r.mu.Unlock()
	r.wg.Wait()
	slices.Sort(out)
	return out
}

// acquire takes a slot for id; the stop check and the WaitGroup add share mu, so no Add follows Stop's Wait.
func (r *Runner) acquire(ctx context.Context, id ids.DispatchID) (int, error) {
	t := time.NewTimer(r.cfg.SlotWait)
	defer t.Stop()
	select {
	case i := <-r.slots:
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.stopped {
			r.slots <- i
			return -1, ErrStopped
		}
		r.running[i] = id
		r.wg.Add(1)
		return i, nil
	case <-r.halt.Done():
		return -1, ErrStopped
	case <-ctx.Done():
		return -1, ctx.Err()
	case <-t.C:
		return -1, &SlotTimeoutError{ID: id, Wait: r.cfg.SlotWait}
	}
}

// release frees slot i.
func (r *Runner) release(i int) {
	r.mu.Lock()
	r.running[i] = ""
	r.mu.Unlock()
	r.slots <- i
	r.wg.Done()
}

// halted reports that Stop ran.
func (r *Runner) halted() bool { return r.halt.Err() != nil }

// mint stamps a dispatch id unique in this process: a stamp equal to the last one moves on by a millisecond.
func (r *Runner) mint(agent route.AgentID) ids.DispatchID {
	name := string(agent)
	if name == "" {
		name = "leaf"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC().Truncate(time.Millisecond)
	if !now.After(r.last) {
		now = r.last.Add(time.Millisecond)
	}
	r.last = now
	return ids.DispatchID(now.Format(stampLayout) + "-" + name)
}
