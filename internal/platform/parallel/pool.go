package parallel

import (
	"context"
	"runtime"
	"sync"
)

// Map preserves input order; an error cancels siblings and discards all partial results.
func Map[In, Out any](ctx context.Context, workers int, items []In, fn func(context.Context, In) (Out, error)) ([]Out, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]Out, len(items))
	if len(items) == 0 {
		return out, nil
	}
	err := runWorkers(ctx, workerCount(workers, len(items)), len(items), func(ctx context.Context, jobs <-chan int, fail func(error)) {
		mapWorker(ctx, jobs, items, out, fn, fail)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// runWorkers feeds count job indexes to workers goroutines; the first failure cancels the rest and is returned.
func runWorkers(ctx context.Context, workers, count int, work func(context.Context, <-chan int, func(error))) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var firstErr error
	var once sync.Once
	fail := func(err error) {
		once.Do(func() {
			firstErr = err
			cancel()
		})
	}
	jobs := make(chan int)
	var group sync.WaitGroup
	for range workers {
		group.Go(func() { work(ctx, jobs, fail) })
	}
	sendJobs(ctx, jobs, count)
	group.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func ForEach[In any](ctx context.Context, workers int, items []In, fn func(context.Context, In) error) error {
	_, err := Map(ctx, workers, items, func(ctx context.Context, item In) (struct{}, error) {
		return struct{}{}, fn(ctx, item)
	})
	return err
}

func workerCount(workers, count int) int {
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	return min(workers, count)
}

func sendJobs(ctx context.Context, jobs chan<- int, count int) {
	defer close(jobs)
	for index := range count {
		select {
		case <-ctx.Done():
			return
		case jobs <- index:
		}
	}
}

func mapWorker[In, Out any](ctx context.Context, jobs <-chan int, items []In, out []Out,
	fn func(context.Context, In) (Out, error), fail func(error),
) {
	for index := range jobs {
		if ctx.Err() != nil {
			return
		}
		value, err := fn(ctx, items[index])
		if err != nil {
			fail(err)
			return
		}
		out[index] = value
	}
}
