// Package pool manages a warm pool of detached git worktree slots and a
// CPU-budgeted weighted semaphore for speculative test execution ladders.
package pool

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

type waiter struct {
	n     int64
	ready chan struct{}
}

// Weighted is a FIFO-fair weighted semaphore bounding concurrent CPU usage.
type Weighted struct {
	mu      sync.Mutex
	limit   int64
	used    int64
	waiters []*waiter
}

// NewWeighted creates a new Weighted semaphore with the given maximum capacity.
func NewWeighted(limit int64) *Weighted {
	if limit < 1 {
		limit = 1
	}
	return &Weighted{limit: limit}
}

// Limit returns the maximum capacity of the semaphore.
func (w *Weighted) Limit() int64 {
	return w.limit
}

// Available returns the currently unallocated capacity of the semaphore.
func (w *Weighted) Available() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.limit - w.used
}

// TryAcquire attempts to acquire n units without blocking.
func (w *Weighted) TryAcquire(n int64) bool {
	if n < 0 || n > w.limit {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.waiters) == 0 && w.limit-w.used >= n {
		w.used += n
		return true
	}
	return false
}

// Acquire blocks until n units are available or ctx is done, in FIFO order.
func (w *Weighted) Acquire(ctx context.Context, n int64) error {
	if n < 0 || n > w.limit {
		return fmt.Errorf("pool: semaphore acquire weight %d out of range [0, %d]", n, w.limit)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	if len(w.waiters) == 0 && w.limit-w.used >= n {
		w.used += n
		w.mu.Unlock()
		return nil
	}
	wt := &waiter{n: n, ready: make(chan struct{})}
	w.waiters = append(w.waiters, wt)
	w.mu.Unlock()

	select {
	case <-wt.ready:
		return nil
	case <-ctx.Done():
		w.cancelWaiter(wt)
		return ctx.Err()
	}
}

// Release returns n units to the semaphore and wakes eligible FIFO waiters.
func (w *Weighted) Release(n int64) {
	if n < 0 {
		panic("pool: semaphore release with negative weight")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.used -= n
	if w.used < 0 {
		w.used = 0
		panic("pool: semaphore released more than held")
	}
	w.notifyWaiters()
}

func (w *Weighted) cancelWaiter(wt *waiter) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, cur := range w.waiters {
		if cur == wt {
			w.waiters = append(w.waiters[:i], w.waiters[i+1:]...)
			if i == 0 {
				w.notifyWaiters()
			}
			return
		}
	}
	// Already notified before lock acquired; return the granted weight.
	w.used -= wt.n
	w.notifyWaiters()
}

func (w *Weighted) notifyWaiters() {
	for len(w.waiters) > 0 {
		head := w.waiters[0]
		if w.limit-w.used < head.n {
			break
		}
		w.used += head.n
		w.waiters = w.waiters[1:]
		close(head.ready)
	}
}

// ErrPoolClosed indicates an operation on a closed Pool.
var ErrPoolClosed = errors.New("pool: worktree pool is closed")
