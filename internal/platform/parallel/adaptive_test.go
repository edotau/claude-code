package parallel

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	t := c.now
	c.mu.Unlock()
	return t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func runBatchWithClock(t *testing.T, lim *AdaptiveLimiter, clk *fakeClock, n int, dur time.Duration, out Outcome) {
	t.Helper()
	leases := make([]Lease, n)
	for i := range n {
		l, err := lim.Acquire(t.Context())
		if err != nil {
			t.Fatalf("Acquire[%d]: %v", i, err)
		}
		leases[i] = l
	}
	clk.Advance(dur)
	for i := range leases {
		leases[i].Release(out)
	}
}

func TestAdaptiveSlowStartAndAIMDScaleUp(t *testing.T) {
	clk := newFakeClock()
	lim := NewAdaptiveLimiter(AdaptiveConfig{
		Min: 2, Initial: 4, Max: 12, Cooldown: 100 * time.Millisecond, Now: clk.Now,
	})
	runBatchWithClock(t, lim, clk, 4, 20*time.Millisecond, OutcomeOK)
	if got := lim.Limit(); got != 6 {
		t.Fatalf("after first saturated batch: limit = %d, want 6", got)
	}
	clk.Advance(150 * time.Millisecond)
	runBatchWithClock(t, lim, clk, 6, 20*time.Millisecond, OutcomeOK)
	if got := lim.Limit(); got != 9 {
		t.Fatalf("after second saturated batch: limit = %d, want 9", got)
	}
	st := lim.Stats()
	if st.LastEvent.Reason != ScaleUp || st.PeakLimit != 9 {
		t.Fatalf("stats = %+v, want ScaleUp peak 9", st)
	}
}

func TestAdaptiveThrottleDebounceAndSSTHRESH(t *testing.T) {
	clk := newFakeClock()
	lim := NewAdaptiveLimiter(AdaptiveConfig{
		Min: 2, Initial: 10, Max: 12, Cooldown: 200 * time.Millisecond,
		ThrottleCooldown: 100 * time.Millisecond, Now: clk.Now,
	})
	l1, _ := lim.Acquire(t.Context())
	l2, _ := lim.Acquire(t.Context())
	clk.Advance(10 * time.Millisecond)
	l1.Release(OutcomeThrottle)
	afterFirst := lim.Limit()
	if afterFirst != 7 {
		t.Fatalf("after throttle: limit = %d, want 7", afterFirst)
	}
	// Sibling 429 within ThrottleCooldown must not double-cut.
	clk.Advance(20 * time.Millisecond)
	l2.Release(OutcomeThrottle)
	if got := lim.Limit(); got != afterFirst {
		t.Fatalf("within ThrottleCooldown: limit = %d, want %d", got, afterFirst)
	}
	// Recovery above ssthresh (7) must step +1 (AIMD), not slow-start jump.
	clk.Advance(250 * time.Millisecond)
	runBatchWithClock(t, lim, clk, 7, 15*time.Millisecond, OutcomeOK)
	if got := lim.Limit(); got != 8 {
		t.Fatalf("AIMD probe after throttle: limit = %d, want 8", got)
	}
}

func TestAdaptiveGradientTrimAndIdleDecay(t *testing.T) {
	clk := newFakeClock()
	lim := NewAdaptiveLimiter(AdaptiveConfig{
		Min: 2, Initial: 6, Max: 10, Cooldown: 50 * time.Millisecond, Now: clk.Now,
	})
	runBatchWithClock(t, lim, clk, 4, 10*time.Millisecond, OutcomeOK)
	clk.Advance(100 * time.Millisecond)
	// A 12x latency spike exceeds Gradient2 tolerance and trims one slot without a throttle response.
	runBatchWithClock(t, lim, clk, 6, 120*time.Millisecond, OutcomeOK)
	if got := lim.Limit(); got != 5 {
		t.Fatalf("after latency spike: limit = %d, want 5", got)
	}
	if st := lim.Stats(); st.LastEvent.Reason != ScaleGradient {
		t.Fatalf("last reason = %q, want %q", st.LastEvent.Reason, ScaleGradient)
	}
	clk.Advance(100 * time.Millisecond)
	// Low utilization (< 30%: 1 inflight out of 5) triggers idle decay.
	for range 6 {
		runBatchWithClock(t, lim, clk, 1, 10*time.Millisecond, OutcomeOK)
	}
	if got := lim.Limit(); got >= 5 {
		t.Fatalf("after idle window: limit = %d, want < 5", got)
	}
	if st := lim.Stats(); st.LastEvent.Reason != ScaleIdle {
		t.Fatalf("last reason = %q, want %q", st.LastEvent.Reason, ScaleIdle)
	}
}

func TestAdaptiveIdleDecayAfterMaxSaturation(t *testing.T) {
	clk := newFakeClock()
	lim := NewAdaptiveLimiter(AdaptiveConfig{
		Min: 2, Initial: 6, Max: 6, Cooldown: 10 * time.Millisecond, Now: clk.Now,
	})
	// Saturate at Max=6 (no ScaleUp occurs), then drop to 1 inflight; idle decay must still trigger.
	runBatchWithClock(t, lim, clk, 6, 10*time.Millisecond, OutcomeOK)
	clk.Advance(50 * time.Millisecond)
	for range 6 {
		runBatchWithClock(t, lim, clk, 1, 10*time.Millisecond, OutcomeOK)
	}
	if got := lim.Limit(); got >= 6 {
		t.Fatalf("idle decay after max saturation: limit = %d, want < 6", got)
	}
}

func TestAdaptiveCancelWaiterForwardsPermit(t *testing.T) {
	lim := NewAdaptiveLimiter(AdaptiveConfig{Min: 1, Initial: 1, Max: 1, Cooldown: -1})
	var wg sync.WaitGroup
	for range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Microsecond)
			defer cancel()
			lease, err := lim.Acquire(ctx)
			if err != nil {
				return
			}
			time.Sleep(50 * time.Microsecond)
			lease.Release(OutcomeOK)
		}()
	}
	wg.Wait()
	if lim.Inflight() != 0 || lim.Waiters() != 0 {
		t.Fatalf("leaked state after cancel storm: inflight=%d waiters=%d", lim.Inflight(), lim.Waiters())
	}
}

func TestAdaptiveManualAutoRingStatsAndMap(t *testing.T) {
	clk := newFakeClock()
	lim := NewAdaptiveLimiter(AdaptiveConfig{Min: 1, Initial: 3, Max: 8, Cooldown: -1, Now: clk.Now})
	lim.SetAuto(false)
	lim.SetManual(6)
	if lim.Limit() != 6 {
		t.Fatalf("SetManual(6): limit = %d", lim.Limit())
	}
	for i := range 40 {
		lim.Observe(time.Duration(10+i)*time.Millisecond, 2, i/4, OutcomeOK)
	}
	st := lim.Stats()
	if st.Samples != 40 || st.P95Latency < 45*time.Millisecond || st.LatencyTrend != TrendUp {
		t.Fatalf("ring stats = %+v, want 40 samples, P95>=45ms, LatencyTrend=up", st)
	}
	items := []int{1, 2, 3, 4, 5, 6}
	got, err := MapAdaptive(t.Context(), lim, items, nil, func(_ context.Context, v int) (int, error) {
		return v * 10, nil
	})
	if err != nil || !slices.Equal(got, []int{10, 20, 30, 40, 50, 60}) {
		t.Fatalf("MapAdaptive = (%v, %v)", got, err)
	}
	wantErr := errors.New("boom")
	if _, err := MapAdaptive(t.Context(), lim, items, nil, func(_ context.Context, v int) (int, error) {
		if v == 3 {
			return 0, wantErr
		}
		return v, nil
	}); !errors.Is(err, wantErr) {
		t.Fatalf("MapAdaptive error = %v, want %v", err, wantErr)
	}
}

const maxSimAttempts = 64

type simUpstream struct {
	capacity     int
	throttleAt   int
	baseDelay    time.Duration
	queueStep    time.Duration
	throttleWait time.Duration
}

func (u *simUpstream) call(cur int) (time.Duration, Outcome) {
	if u.throttleAt > 0 && cur > u.throttleAt {
		return u.throttleWait, OutcomeThrottle
	}
	d := u.baseDelay
	if cur > u.capacity {
		extra := cur - u.capacity
		d += time.Duration(extra*extra) * u.queueStep
	}
	return d, OutcomeOK
}

type workloadMetrics struct {
	wall      time.Duration
	p95       time.Duration
	throttles int64
	abandoned int64
}

type simTask struct {
	idx      int
	start    time.Time
	attempts int
}

type simCall struct {
	end   time.Time
	task  *simTask
	lease Lease
	out   Outcome
}

// simRun is a single-goroutine, virtual-time replay of workers contending for a limiter and an upstream.
type simRun struct {
	clk        *fakeClock
	lim        *AdaptiveLimiter
	up         *simUpstream
	total      int
	nextIdx    int
	upInflight int
	calls      []simCall
	waiting    []*simTask
	latencies  []time.Duration
	throttles  int64
	abandoned  int64
	release    func(r *simRun, c simCall)
}

func newSimRun(cfg AdaptiveConfig, total int, up *simUpstream) *simRun {
	clk := newFakeClock()
	cfg.Now = clk.Now
	return &simRun{
		clk: clk, lim: NewAdaptiveLimiter(cfg), up: up, total: total,
		latencies: make([]time.Duration, total),
		release:   func(_ *simRun, c simCall) { c.lease.Release(c.out) },
	}
}

func (r *simRun) enqueueNext() {
	if r.nextIdx >= r.total {
		return
	}
	r.waiting = append(r.waiting, &simTask{idx: r.nextIdx, start: r.clk.Now()})
	r.nextIdx++
}

func (r *simRun) drain() {
	for len(r.waiting) > 0 {
		lease, ok := r.lim.TryAcquire()
		if !ok {
			return
		}
		t := r.waiting[0]
		r.waiting = r.waiting[1:]
		r.upInflight++
		d, out := r.up.call(r.upInflight)
		if out == OutcomeThrottle {
			r.throttles++
		}
		t.attempts++
		r.calls = append(r.calls, simCall{end: r.clk.Now().Add(d), task: t, lease: lease, out: out})
	}
}

func (r *simRun) popEarliest() simCall {
	best := 0
	for i := 1; i < len(r.calls); i++ {
		if r.calls[i].end.Before(r.calls[best].end) {
			best = i
		}
	}
	c := r.calls[best]
	r.calls = slices.Delete(r.calls, best, best+1)
	return c
}

func (r *simRun) finish(c simCall) {
	r.upInflight--
	r.release(r, c)
	if c.out == OutcomeThrottle && c.task.attempts < maxSimAttempts {
		r.waiting = append(r.waiting, c.task)
		return
	}
	if c.out == OutcomeThrottle {
		r.abandoned++
	}
	r.latencies[c.task.idx] = r.clk.Now().Sub(c.task.start)
	r.enqueueNext()
}

func (r *simRun) run(workers int) workloadMetrics {
	start := r.clk.Now()
	for range min(workers, r.total) {
		r.enqueueNext()
	}
	r.drain()
	for len(r.calls) > 0 {
		c := r.popEarliest()
		r.clk.Advance(max(0, c.end.Sub(r.clk.Now())))
		r.finish(c)
		r.drain()
	}
	return summarizeWorkload(r.clk.Now().Sub(start), r.latencies, r.throttles, r.abandoned)
}

func runFixedWorkload(workers, total int, up *simUpstream) workloadMetrics {
	return runLimiterWorkload(AdaptiveConfig{Min: workers, Initial: workers, Max: workers, Cooldown: -1}, total, up)
}

func runLimiterWorkload(cfg AdaptiveConfig, total int, up *simUpstream) workloadMetrics {
	r := newSimRun(cfg, total, up)
	return r.run(r.lim.Max())
}

// runForgeWorkload models forge-core's queue-depth-only 1.5x rule (active/cur > 0.8 && queue > cur).
func runForgeWorkload(initial, maxW, total int, up *simUpstream) workloadMetrics {
	r := newSimRun(AdaptiveConfig{Min: 1, Initial: initial, Max: maxW, Cooldown: -1}, total, up)
	r.lim.SetAuto(false)
	scaled := false
	r.release = func(r *simRun, c simCall) {
		cur := r.lim.Limit()
		if !scaled && r.lim.Inflight()*10 > cur*8 && total-c.task.idx > cur {
			scaled = true
			r.lim.SetManual(min(maxW, int(math.Ceil(float64(cur)*1.5))))
		}
		c.lease.Release(OutcomeIgnore)
	}
	return r.run(maxW)
}

func summarizeWorkload(wall time.Duration, latencies []time.Duration, throttles, abandoned int64) workloadMetrics {
	slices.Sort(latencies)
	p95 := latencies[min(len(latencies)-1, int(math.Ceil(float64(len(latencies))*0.95))-1)]
	return workloadMetrics{wall: wall, p95: p95, throttles: throttles, abandoned: abandoned}
}

func TestAdaptiveOutperformsStaticAndForgeOnBrownoutAndBurst(t *testing.T) {
	burstUp := &simUpstream{capacity: 10, baseDelay: 2 * time.Millisecond, queueStep: time.Millisecond}
	staticBurst := runFixedWorkload(4, 48, burstUp)
	adaptBurst := runLimiterWorkload(AdaptiveConfig{
		Min: 2, Initial: 4, Max: 12, Cooldown: 3 * time.Millisecond,
	}, 48, burstUp)
	if adaptBurst.wall >= staticBurst.wall {
		t.Fatalf("burst: adaptive (%v) not faster than static-4 (%v)", adaptBurst.wall, staticBurst.wall)
	}
	brownUp := &simUpstream{
		capacity: 3, throttleAt: 5, baseDelay: 1200 * time.Microsecond,
		queueStep: 800 * time.Microsecond, throttleWait: 3 * time.Millisecond,
	}
	static12 := runFixedWorkload(12, 48, brownUp)
	forge := runForgeWorkload(6, 12, 48, brownUp)
	adaptBrown := runLimiterWorkload(AdaptiveConfig{
		Min: 2, Initial: 6, Max: 12, Cooldown: 4 * time.Millisecond, ThrottleCooldown: 2 * time.Millisecond,
	}, 48, brownUp)
	t.Logf("burst: static4=%v adaptive=%v | brownout: static12=%+v forge=%+v adaptive=%+v",
		staticBurst.wall, adaptBurst.wall, static12, forge, adaptBrown)
	if adaptBrown.throttles >= static12.throttles || adaptBrown.throttles >= forge.throttles {
		t.Fatalf("brownout throttles: adaptive=%d, static12=%d, forge=%d",
			adaptBrown.throttles, static12.throttles, forge.throttles)
	}
	if adaptBrown.wall >= static12.wall || adaptBrown.p95 >= static12.p95 {
		t.Fatalf("brownout: adaptive=%+v should beat static12=%+v on wall and p95", adaptBrown, static12)
	}
}

func BenchmarkAdaptiveLimiterUncontended(b *testing.B) {
	lim := NewAdaptiveLimiter(AdaptiveConfig{Min: 8, Initial: 8, Max: 8, Cooldown: -1})
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		lease, err := lim.Acquire(ctx)
		if err != nil {
			b.Fatal(err)
		}
		lease.Release(OutcomeOK)
	}
}

func BenchmarkLegacyChannelOnceAcquire(b *testing.B) {
	slots := make(chan struct{}, 8)
	ctx := b.Context()
	acquire := func(ctx context.Context) (func(), error) {
		select {
		case slots <- struct{}{}:
			var once sync.Once
			return func() { once.Do(func() { <-slots }) }, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		release, err := acquire(ctx)
		if err != nil {
			b.Fatal(err)
		}
		release()
	}
}

func BenchmarkAdaptiveLimiterContended(b *testing.B) {
	lim := NewAdaptiveLimiter(AdaptiveConfig{Min: 2, Initial: 4, Max: 8, Cooldown: 10 * time.Millisecond})
	ctx := b.Context()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			lease, err := lim.Acquire(ctx)
			if err != nil {
				b.Error(err)
				return
			}
			lease.Release(OutcomeOK)
		}
	})
}

func BenchmarkAdaptiveBurstVsStatic(b *testing.B) {
	up := &simUpstream{capacity: 10, baseDelay: 2 * time.Millisecond, queueStep: time.Millisecond}
	b.Run("Static5", func(b *testing.B) {
		var wall time.Duration
		for b.Loop() {
			wall += runFixedWorkload(5, 30, up).wall
		}
		b.ReportMetric(float64(wall.Nanoseconds())/float64(b.N), "sim-ns/op")
	})
	b.Run("Adaptive2to12", func(b *testing.B) {
		var wall time.Duration
		for b.Loop() {
			wall += runLimiterWorkload(AdaptiveConfig{Min: 2, Initial: 5, Max: 12, Cooldown: time.Millisecond}, 30, up).wall
		}
		b.ReportMetric(float64(wall.Nanoseconds())/float64(b.N), "sim-ns/op")
	})
}

func BenchmarkAdaptiveBrownoutVsStaticAndForge(b *testing.B) {
	if testing.Short() {
		b.Skip("skipping brownout throttle storm simulation in -short mode")
	}
	up := &simUpstream{
		capacity: 3, throttleAt: 5, baseDelay: 250 * time.Microsecond,
		queueStep: 200 * time.Microsecond, throttleWait: 200 * time.Microsecond,
	}
	b.Run("Static12", func(b *testing.B) {
		var wall time.Duration
		for b.Loop() {
			wall += runFixedWorkload(12, 18, up).wall
		}
		b.ReportMetric(float64(wall.Nanoseconds())/float64(b.N), "sim-ns/op")
	})
	b.Run("Forge1_5x", func(b *testing.B) {
		var wall time.Duration
		for b.Loop() {
			wall += runForgeWorkload(6, 12, 18, up).wall
		}
		b.ReportMetric(float64(wall.Nanoseconds())/float64(b.N), "sim-ns/op")
	})
	b.Run("AdaptiveAIMDGradient2", func(b *testing.B) {
		var wall time.Duration
		for b.Loop() {
			wall += runLimiterWorkload(AdaptiveConfig{
				Min: 2, Initial: 6, Max: 12, Cooldown: time.Millisecond, ThrottleCooldown: 500 * time.Microsecond,
			}, 18, up).wall
		}
		b.ReportMetric(float64(wall.Nanoseconds())/float64(b.N), "sim-ns/op")
	})
}
