package analyze

import (
	"context"
	"sync"
	"time"
)

const (
	quiescePoll        = 5 * time.Second
	defaultQuiesceWait = time.Minute
)

// quietRun is one measurement with the host load around it and whether other work overlapped it.
type quietRun struct {
	run           BenchRun
	before, after HostLoad
	contended     bool
}

func probeLoad(ctx context.Context, probe HostProbe) HostLoad {
	if probe == nil {
		return HostLoad{}
	}
	return probe(ctx)
}

func waitQuiet(ctx context.Context, probe HostProbe, wait time.Duration) HostLoad {
	load := probeLoad(ctx, probe)
	if probe == nil || !load.Busy() {
		return load
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	tick := time.NewTicker(quiescePoll)
	defer tick.Stop()
	for load.Busy() {
		select {
		case <-ctx.Done():
			return load
		case <-timer.C:
			return load
		case <-tick.C:
			load = probe(ctx)
		}
	}
	return load
}

func watchBusy(ctx context.Context, probe HostProbe) func() bool {
	if probe == nil {
		return func() bool { return false }
	}
	var (
		seen bool
		wg   sync.WaitGroup
	)
	done := make(chan struct{})
	wg.Go(func() {
		tick := time.NewTicker(quiescePoll)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				seen = seen || probe(ctx).Busy()
			}
		}
	})
	return func() bool {
		close(done)
		wg.Wait()
		return seen
	}
}

func measureWatched(ctx context.Context, probe HostProbe, wait time.Duration, run func() (BenchRun, error)) (quietRun, error) {
	q := quietRun{before: waitQuiet(ctx, probe, wait)}
	stop := watchBusy(ctx, probe)
	r, err := run()
	seen := stop()
	if err != nil {
		return quietRun{}, err
	}
	q.run, q.after = r, probeLoad(ctx, probe)
	q.contended = q.before.Busy() || seen || q.after.Busy()
	return q, nil
}

func runQuiet(ctx context.Context, probe HostProbe, wait time.Duration, run func() (BenchRun, error)) (quietRun, error) {
	q, err := measureWatched(ctx, probe, wait, run)
	if err != nil || !q.contended {
		return q, err
	}
	return measureWatched(ctx, probe, wait, run)
}
