package sweep

import (
	"context"
	"errors"
	"sync"

	"github.com/edotau/claude-code/internal/lanes/refs"
)

// Worker runs sweeps serially on a background goroutine.
type Worker struct {
	rw   *refs.Writer
	base SweepOptions
	jobs chan SweepOptions
	done chan struct{}
	mu   sync.Mutex
	shut bool
	errs []error
}

// NewWorker starts a worker; Enqueue options overlay baseOpt.
func NewWorker(rw *refs.Writer, baseOpt SweepOptions) *Worker {
	w := &Worker{rw: rw, base: baseOpt, jobs: make(chan SweepOptions, 16), done: make(chan struct{})}
	go w.loop()
	return w
}

// Enqueue schedules a sweep; it reports false when closed or the queue is full.
func (w *Worker) Enqueue(opt SweepOptions) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.shut {
		return false
	}
	select {
	case w.jobs <- merge(w.base, opt):
		return true
	default:
		return false
	}
}

// Close drains queued sweeps, stops the worker and returns the joined errors.
func (w *Worker) Close() error {
	w.mu.Lock()
	if !w.shut {
		w.shut = true
		close(w.jobs)
	}
	w.mu.Unlock()
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	return errors.Join(w.errs...)
}

func (w *Worker) loop() {
	defer close(w.done)
	for opt := range w.jobs {
		res, err := Sweep(context.Background(), w.rw, opt)
		w.mu.Lock()
		w.errs = append(w.errs, err)
		w.errs = append(w.errs, res.Errors...)
		w.mu.Unlock()
	}
}

// merge overlays non-zero fields of o onto b.
func merge(b, o SweepOptions) SweepOptions {
	setStr := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	setStr(&b.MainDir, o.MainDir)
	setStr(&b.LanesRoot, o.LanesRoot)
	setStr(&b.CommonGitDir, o.CommonGitDir)
	setStr(&b.TargetRef, o.TargetRef)
	b.Force = b.Force || o.Force
	b.DeleteBranches = b.DeleteBranches || o.DeleteBranches
	b.DryRun = b.DryRun || o.DryRun
	b.KeepFresh = b.KeepFresh || o.KeepFresh
	if o.OnlyNames != nil {
		b.OnlyNames = o.OnlyNames
	}
	if o.IsInUse != nil {
		b.IsInUse = o.IsInUse
	}
	return b
}
