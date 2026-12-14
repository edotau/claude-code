package parallel

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Outcome classifies one leased execution for adaptive concurrency feedback.
type Outcome uint8

const (
	OutcomeOK Outcome = iota
	OutcomeThrottle
	OutcomeError
	OutcomeIgnore
)

// ScaleReason describes why an AdaptiveLimiter changed its concurrency limit.
type ScaleReason string

const (
	ScaleNone     ScaleReason = "hold"
	ScaleUp       ScaleReason = "scale_up"
	ScaleThrottle ScaleReason = "throttle_backoff"
	ScaleGradient ScaleReason = "latency_gradient"
	ScaleIdle     ScaleReason = "idle_decay"
	ScaleManual   ScaleReason = "manual"
)

// Trend summarizes the recent direction of latency or queue samples.
type Trend string

const (
	TrendStable Trend = "stable"
	TrendUp     Trend = "increasing"
	TrendDown   Trend = "decreasing"
)

// ScaleEvent records one concurrency adjustment in the limiter's fixed ring buffer.
type ScaleEvent struct {
	At       time.Time   `json:"at"`
	From     int         `json:"from"`
	To       int         `json:"to"`
	Reason   ScaleReason `json:"reason"`
	Gradient float64     `json:"gradient"`
}

// AdaptiveConfig configures bounds, cooldowns, and AIMD + Gradient2 thresholds for AdaptiveLimiter.
type AdaptiveConfig struct {
	Min              int
	Initial          int
	Max              int
	Cooldown         time.Duration // default 500ms; negative disables scale-up/gradient/idle cooldown
	ThrottleCooldown time.Duration // anti-stampede debounce for concurrent 429s; default min(Cooldown/4, 150ms)
	TargetGradient   float64       // minimum gradient required to scale up (default 0.72)
	TrimGradient     float64       // gradient below which latency queueing trims limit by 1 (default 0.58)
	BackoffFactor    float64       // multiplicative shed factor on throttle/idle (default 0.70)
	Now              func() time.Time
}

// AdaptiveStats is a point-in-time snapshot of limiter occupancy, latency EWMAs, and scaling activity.
type AdaptiveStats struct {
	Limit        int           `json:"limit"`
	PeakLimit    int           `json:"peak_limit"`
	Min          int           `json:"min"`
	Max          int           `json:"max"`
	Inflight     int           `json:"inflight"`
	Waiters      int           `json:"waiters"`
	Auto         bool          `json:"auto"`
	Gradient     float64       `json:"gradient"`
	MinRTT       time.Duration `json:"min_rtt"`
	ShortRTT     time.Duration `json:"short_rtt"`
	LongRTT      time.Duration `json:"long_rtt"`
	AvgLatency   time.Duration `json:"avg_latency"`
	P95Latency   time.Duration `json:"p95_latency"`
	Utilization  float64       `json:"utilization"`
	SuccessRate  float64       `json:"success_rate"`
	Samples      int64         `json:"samples"`
	Throttled    int64         `json:"throttled"`
	Scaled       int64         `json:"scaled"`
	LatencyTrend Trend         `json:"latency_trend"`
	QueueTrend   Trend         `json:"queue_trend"`
	LastEvent    ScaleEvent    `json:"last_event,omitzero"`
}

const (
	adaptiveRingSize = 32
	shortEWMAAlpha   = 0.25
	longEWMAAlpha    = 0.05
	minRTTDrift      = 0.005
)

type adaptiveSample struct {
	durNano  int64
	inflight int
	limit    int
	waiters  int
	outcome  Outcome
}

type adaptiveWaiter struct {
	ch      chan struct{}
	granted bool
}

var waiterPool = sync.Pool{
	New: func() any { return &adaptiveWaiter{ch: make(chan struct{}, 1)} },
}

func acquireWaiter() *adaptiveWaiter {
	w := waiterPool.Get().(*adaptiveWaiter)
	w.granted = false
	select {
	case <-w.ch:
	default:
	}
	return w
}

func releaseWaiter(w *adaptiveWaiter) {
	w.granted = false
	waiterPool.Put(w)
}

// Lease is a value-type concurrency permit returned by AdaptiveLimiter.Acquire.
type Lease struct {
	lim       *AdaptiveLimiter
	startNano int64
}

// Release returns the permit and reports the execution outcome; repeat calls on the same Lease are no-ops.
func (l *Lease) Release(outcome Outcome) {
	if l.lim == nil {
		return
	}
	lim := l.lim
	l.lim = nil
	lim.release(l.startNano, outcome)
}

// AdaptiveLimiter dynamically bounds concurrency using AIMD slow-start and Netflix Gradient2 latency feedback.
type AdaptiveLimiter struct {
	minLimit             int
	maxLimit             int
	cooldownNano         int64
	throttleCooldownNano int64
	targetGradient       float64
	trimGradient         float64
	backoffFactor        float64
	nowFn                func() time.Time
	epoch                time.Time

	limitShadow atomic.Int32

	mu               sync.Mutex
	curLimit         int
	peakLimit        int
	ssthresh         int
	auto             bool
	inflight         int
	peakInflight     int
	waiters          []*adaptiveWaiter
	waitHead         int
	minRTT           float64
	shortEWMA        float64
	longEWMA         float64
	gradient         float64
	okTotal          int64
	sampleTotal      int64
	throttleTotal    int64
	scaleTotal       int64
	winTotal         int
	winOK            int
	hasScaled        bool
	lastScaleNano    int64
	hasThrottled     bool
	lastThrottleNano int64
	samples          [adaptiveRingSize]adaptiveSample
	sampleCount      int
	sampleNext       int
	events           [adaptiveRingSize]ScaleEvent
	eventCount       int
	eventNext        int
}

// NewAdaptiveLimiter constructs an AdaptiveLimiter clamped to [Min .. Max] starting at Initial.
func NewAdaptiveLimiter(cfg AdaptiveConfig) *AdaptiveLimiter {
	minL := max(1, cfg.Min)
	maxL := cfg.Max
	if maxL <= 0 {
		maxL = max(minL, cfg.Initial)
	}
	maxL = max(minL, maxL)
	initL := cfg.Initial
	if initL <= 0 {
		initL = minL
	}
	initL = min(maxL, max(minL, initL))
	cooldown, throttleCD := resolveAdaptiveCooldowns(cfg)
	targetG, trimG, backoff := resolveAdaptiveThresholds(cfg)
	l := &AdaptiveLimiter{
		minLimit: minL, maxLimit: maxL,
		cooldownNano: cooldown.Nanoseconds(), throttleCooldownNano: throttleCD.Nanoseconds(),
		targetGradient: targetG, trimGradient: trimG, backoffFactor: backoff, nowFn: cfg.Now,
		curLimit: initL, peakLimit: initL, ssthresh: maxL, auto: true, gradient: 1.0,
	}
	if cfg.Now == nil {
		l.epoch = time.Now()
	}
	l.limitShadow.Store(int32(initL))
	return l
}

func resolveAdaptiveCooldowns(cfg AdaptiveConfig) (time.Duration, time.Duration) {
	cooldown := cfg.Cooldown
	switch {
	case cooldown == 0:
		cooldown = 500 * time.Millisecond
	case cooldown < 0:
		cooldown = 0
	}
	throttleCD := cfg.ThrottleCooldown
	switch {
	case throttleCD < 0:
		throttleCD = 0
	case throttleCD == 0 && cooldown > 0:
		throttleCD = min(cooldown/4, 150*time.Millisecond)
	}
	return cooldown, throttleCD
}

func resolveAdaptiveThresholds(cfg AdaptiveConfig) (float64, float64, float64) {
	targetG := cfg.TargetGradient
	if targetG <= 0 || targetG > 1 {
		targetG = 0.72
	}
	trimG := cfg.TrimGradient
	if trimG <= 0 || trimG >= targetG {
		trimG = min(0.58, targetG*0.8)
	}
	backoff := cfg.BackoffFactor
	if backoff <= 0 || backoff >= 1 {
		backoff = 0.70
	}
	return targetG, trimG, backoff
}

// Limit returns the current concurrency limit without locking.
func (l *AdaptiveLimiter) Limit() int { return int(l.limitShadow.Load()) }

// Min returns the configured lower concurrency bound.
func (l *AdaptiveLimiter) Min() int { return l.minLimit }

// Max returns the configured upper concurrency bound.
func (l *AdaptiveLimiter) Max() int { return l.maxLimit }

// Inflight returns the number of currently held leases.
func (l *AdaptiveLimiter) Inflight() int {
	l.mu.Lock()
	n := l.inflight
	l.mu.Unlock()
	return n
}

// Waiters returns the number of goroutines queued for a lease.
func (l *AdaptiveLimiter) Waiters() int {
	l.mu.Lock()
	n := len(l.waiters) - l.waitHead
	l.mu.Unlock()
	return n
}

// SetAuto enables or disables automatic scaling transitions.
func (l *AdaptiveLimiter) SetAuto(enabled bool) {
	l.mu.Lock()
	l.auto = enabled
	l.mu.Unlock()
}

// SetManual pins the concurrency limit to n (clamped to [Min .. Max]), waking waiters if raised.
func (l *AdaptiveLimiter) SetManual(n int) {
	now := l.nowNano()
	l.mu.Lock()
	next := min(l.maxLimit, max(l.minLimit, n))
	if next != l.curLimit {
		l.applyScaleLocked(now, next, ScaleManual)
	}
	l.wakeLocked()
	l.mu.Unlock()
}

// TryAcquire claims a lease immediately without blocking; returns (Lease, true) if capacity is free.
func (l *AdaptiveLimiter) TryAcquire() (Lease, bool) {
	start := l.startClock(l.minLimit < l.maxLimit)
	l.mu.Lock()
	if l.inflight >= l.curLimit {
		l.mu.Unlock()
		return Lease{}, false
	}
	l.inflight++
	if l.inflight > l.peakInflight {
		l.peakInflight = l.inflight
	}
	l.mu.Unlock()
	return Lease{lim: l, startNano: start}, true
}

// Acquire reserves one concurrency lease, blocking FIFO until capacity opens or ctx ends.
func (l *AdaptiveLimiter) Acquire(ctx context.Context) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	start := l.startClock(l.minLimit < l.maxLimit)
	l.mu.Lock()
	if l.inflight < l.curLimit {
		l.inflight++
		if l.inflight > l.peakInflight {
			l.peakInflight = l.inflight
		}
		l.mu.Unlock()
		return Lease{lim: l, startNano: start}, nil
	}
	w := acquireWaiter()
	l.waiters = append(l.waiters, w)
	adaptive := l.auto && l.minLimit < l.maxLimit
	l.mu.Unlock()
	return l.awaitWaiter(ctx, w, adaptive)
}

// AcquireFunc wraps Acquire in a single-use release callback for legacy limiter hooks.
func (l *AdaptiveLimiter) AcquireFunc(ctx context.Context) (func(), error) {
	lease, err := l.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	var done atomic.Bool
	return func() {
		if done.CompareAndSwap(false, true) {
			lease.Release(OutcomeIgnore)
		}
	}, nil
}

// Observe feeds an external scheduler's completion telemetry into the same AIMD + Gradient2 law.
func (l *AdaptiveLimiter) Observe(dur time.Duration, inflight, waiters int, outcome Outcome) {
	if outcome == OutcomeIgnore {
		return
	}
	now := l.nowNano()
	l.mu.Lock()
	if inflight > l.peakInflight {
		l.peakInflight = inflight
	}
	l.recordAndEvaluateLocked(now, dur.Nanoseconds(), inflight, waiters, outcome)
	l.wakeLocked()
	l.mu.Unlock()
}

func (l *AdaptiveLimiter) awaitWaiter(ctx context.Context, w *adaptiveWaiter, adaptive bool) (Lease, error) {
	select {
	case <-w.ch:
		releaseWaiter(w)
		if err := ctx.Err(); err != nil {
			l.release(0, OutcomeIgnore)
			return Lease{}, err
		}
		return Lease{lim: l, startNano: l.startClock(adaptive)}, nil
	case <-ctx.Done():
		l.cancelWaiter(w)
		return Lease{}, ctx.Err()
	}
}

func (l *AdaptiveLimiter) cancelWaiter(w *adaptiveWaiter) {
	l.mu.Lock()
	if w.granted {
		// Release already handed a slot to w; drain its buffered token and forward capacity.
		<-w.ch
		l.inflight--
		l.wakeLocked()
	} else {
		l.removeWaiterLocked(w)
	}
	l.mu.Unlock()
	releaseWaiter(w)
}

func (l *AdaptiveLimiter) removeWaiterLocked(target *adaptiveWaiter) {
	for i := l.waitHead; i < len(l.waiters); i++ {
		if l.waiters[i] != target {
			continue
		}
		copy(l.waiters[i:], l.waiters[i+1:])
		last := len(l.waiters) - 1
		l.waiters[last] = nil
		l.waiters = l.waiters[:last]
		l.compactWaitersLocked()
		return
	}
}

func (l *AdaptiveLimiter) wakeLocked() {
	for l.inflight < l.curLimit && l.waitHead < len(l.waiters) {
		w := l.waiters[l.waitHead]
		l.waiters[l.waitHead] = nil
		l.waitHead++
		w.granted = true
		l.inflight++
		if l.inflight > l.peakInflight {
			l.peakInflight = l.inflight
		}
		w.ch <- struct{}{}
	}
	l.compactWaitersLocked()
}

func (l *AdaptiveLimiter) compactWaitersLocked() {
	if l.waitHead == len(l.waiters) {
		l.waiters = l.waiters[:0]
		l.waitHead = 0
		return
	}
	if l.waitHead >= 32 && l.waitHead*2 >= len(l.waiters) {
		n := copy(l.waiters, l.waiters[l.waitHead:])
		clear(l.waiters[n:])
		l.waiters = l.waiters[:n]
		l.waitHead = 0
	}
}

func (l *AdaptiveLimiter) release(startNano int64, outcome Outcome) {
	now := l.startClock(outcome != OutcomeIgnore)
	l.mu.Lock()
	prevInflight := l.inflight
	if l.inflight > 0 {
		l.inflight--
	}
	if outcome != OutcomeIgnore {
		var durNano int64
		if startNano > 0 && now > startNano {
			durNano = now - startNano
		}
		l.recordAndEvaluateLocked(now, durNano, prevInflight, len(l.waiters)-l.waitHead, outcome)
	}
	l.wakeLocked()
	l.mu.Unlock()
}

func (l *AdaptiveLimiter) recordAndEvaluateLocked(
	now, durNano int64, inflight, waiters int, outcome Outcome,
) {
	l.sampleTotal++
	l.winTotal++
	switch outcome {
	case OutcomeOK:
		l.winOK++
		l.updateRTTLocked(durNano)
	case OutcomeThrottle:
		l.winOK = 0
		l.throttleTotal++
	case OutcomeError:
		l.winOK = 0
	}
	l.samples[l.sampleNext] = adaptiveSample{
		durNano: durNano, inflight: inflight, limit: l.curLimit, waiters: waiters, outcome: outcome,
	}
	l.sampleNext = (l.sampleNext + 1) % adaptiveRingSize
	if l.sampleCount < adaptiveRingSize {
		l.sampleCount++
	}
	if !l.auto || l.minLimit >= l.maxLimit {
		return
	}
	next, reason := l.decideScaleLocked(now, waiters, outcome)
	if reason != ScaleNone && next != l.curLimit {
		l.applyScaleLocked(now, next, reason)
	}
}

func (l *AdaptiveLimiter) updateRTTLocked(durNano int64) {
	if durNano <= 0 {
		return
	}
	d := float64(durNano)
	l.okTotal++
	if l.okTotal == 1 {
		l.minRTT, l.shortEWMA, l.longEWMA, l.gradient = d, d, d, 1.0
		return
	}
	if d < l.minRTT {
		l.minRTT = d
	} else {
		l.minRTT += (d - l.minRTT) * minRTTDrift
	}
	l.shortEWMA += shortEWMAAlpha * (d - l.shortEWMA)
	l.longEWMA += longEWMAAlpha * (d - l.longEWMA)
	if l.longEWMA > 0 && l.shortEWMA > 0 {
		l.gradient = min(1.0, max(0.5, 1.5*l.longEWMA/l.shortEWMA))
	}
}

func (l *AdaptiveLimiter) decideScaleLocked(now int64, waiters int, outcome Outcome) (int, ScaleReason) {
	cur := l.curLimit
	errStorm := l.recentErrorStormLocked(max(4, cur))
	if outcome == OutcomeThrottle || errStorm {
		if l.inThrottleCooldownLocked(now) {
			return cur, ScaleNone
		}
		l.hasThrottled, l.lastThrottleNano = true, now
		l.ssthresh = max(l.minLimit, int(float64(cur)*l.backoffFactor))
		next := max(l.minLimit, min(cur-1, l.ssthresh))
		return next, ScaleThrottle
	}
	if l.inCooldownLocked(now) {
		return cur, ScaleNone
	}
	if outcome == OutcomeOK && l.winOK >= max(3, cur) && l.gradient < l.trimGradient && cur > l.minLimit {
		return max(l.minLimit, cur-1), ScaleGradient
	}
	saturated := l.peakInflight >= cur || waiters > 0
	if outcome == OutcomeOK && saturated && l.winOK >= cur &&
		l.gradient >= l.targetGradient && cur < l.maxLimit {
		step := 1
		if cur < l.ssthresh {
			step = max(1, min(cur/2, l.ssthresh-cur))
		}
		return min(l.maxLimit, cur+step), ScaleUp
	}
	idleWin := max(4, cur)
	if cur > l.minLimit && l.winTotal >= idleWin && waiters == 0 && l.recentPeakInflightLocked(idleWin)*10 < cur*3 {
		return max(l.minLimit, int(float64(cur)*l.backoffFactor)), ScaleIdle
	}
	return cur, ScaleNone
}

func (l *AdaptiveLimiter) recentErrorStormLocked(window int) bool {
	n := min(l.sampleCount, min(window, adaptiveRingSize))
	if n < 4 {
		return false
	}
	errors := 0
	for i := 1; i <= n; i++ {
		idx := (l.sampleNext - i + adaptiveRingSize) % adaptiveRingSize
		if l.samples[idx].outcome == OutcomeError {
			errors++
		}
	}
	return errors*2 > n
}

func (l *AdaptiveLimiter) recentPeakInflightLocked(window int) int {
	n := min(l.sampleCount, min(window, adaptiveRingSize))
	peak := l.inflight
	for i := 1; i <= n; i++ {
		idx := (l.sampleNext - i + adaptiveRingSize) % adaptiveRingSize
		if l.samples[idx].inflight > peak {
			peak = l.samples[idx].inflight
		}
	}
	return peak
}

func (l *AdaptiveLimiter) applyScaleLocked(now int64, next int, reason ScaleReason) {
	prev := l.curLimit
	l.curLimit = next
	l.limitShadow.Store(int32(next))
	if next > l.peakLimit {
		l.peakLimit = next
	}
	l.scaleTotal++
	l.hasScaled, l.lastScaleNano = true, now
	l.winTotal, l.winOK = 0, 0
	l.peakInflight = l.inflight
	at := time.Unix(0, now)
	if l.nowFn == nil {
		at = l.epoch.Add(time.Duration(now))
	}
	l.events[l.eventNext] = ScaleEvent{
		At: at.UTC(), From: prev, To: next, Reason: reason, Gradient: l.gradient,
	}
	l.eventNext = (l.eventNext + 1) % adaptiveRingSize
	if l.eventCount < adaptiveRingSize {
		l.eventCount++
	}
}

func (l *AdaptiveLimiter) inCooldownLocked(now int64) bool {
	return l.hasScaled && l.cooldownNano > 0 && now-l.lastScaleNano < l.cooldownNano
}

func (l *AdaptiveLimiter) inThrottleCooldownLocked(now int64) bool {
	return l.hasThrottled && l.throttleCooldownNano > 0 && now-l.lastThrottleNano < l.throttleCooldownNano
}

func (l *AdaptiveLimiter) startClock(adaptive bool) int64 {
	if !adaptive {
		return 0
	}
	return l.nowNano()
}

func (l *AdaptiveLimiter) nowNano() int64 {
	if l.nowFn != nil {
		return l.nowFn().UnixNano()
	}
	return time.Since(l.epoch).Nanoseconds()
}

// Stats returns a consistent telemetry snapshot including P95 latency and OLS trends over the sample ring.
func (l *AdaptiveLimiter) Stats() AdaptiveStats {
	l.mu.Lock()
	st := AdaptiveStats{
		Limit: l.curLimit, PeakLimit: l.peakLimit, Min: l.minLimit, Max: l.maxLimit,
		Inflight: l.inflight, Waiters: len(l.waiters) - l.waitHead, Auto: l.auto,
		Gradient: l.gradient, MinRTT: time.Duration(l.minRTT), ShortRTT: time.Duration(l.shortEWMA),
		LongRTT: time.Duration(l.longEWMA), Samples: l.sampleTotal,
		Throttled: l.throttleTotal, Scaled: l.scaleTotal,
		LatencyTrend: TrendStable, QueueTrend: TrendStable,
	}
	if l.eventCount > 0 {
		lastIdx := (l.eventNext - 1 + adaptiveRingSize) % adaptiveRingSize
		st.LastEvent = l.events[lastIdx]
	}
	var snap [adaptiveRingSize]adaptiveSample
	n := copyRingSamples(snap[:], &l.samples, l.sampleCount, l.sampleNext)
	l.mu.Unlock()
	if n > 0 {
		populateSampleStats(&st, snap[:n])
	}
	return st
}

func copyRingSamples(dst []adaptiveSample, ring *[adaptiveRingSize]adaptiveSample, count, next int) int {
	if count == 0 {
		return 0
	}
	start := 0
	if count == adaptiveRingSize {
		start = next
	}
	for i := range count {
		dst[i] = ring[(start+i)%adaptiveRingSize]
	}
	return count
}

func populateSampleStats(st *AdaptiveStats, samples []adaptiveSample) {
	var durs [adaptiveRingSize]int64
	var latVals, qVals [adaptiveRingSize]float64
	var sumDur int64
	var utilSum float64
	okCount, durCount := 0, 0
	for i, s := range samples {
		if s.outcome == OutcomeOK {
			okCount++
		}
		if s.limit > 0 {
			utilSum += float64(s.inflight) / float64(s.limit)
		}
		if s.durNano > 0 {
			durs[durCount] = s.durNano
			latVals[durCount] = float64(s.durNano)
			sumDur += s.durNano
			durCount++
		}
		qVals[i] = float64(s.waiters)
	}
	st.SuccessRate = float64(okCount) / float64(len(samples))
	st.Utilization = utilSum / float64(len(samples))
	st.QueueTrend = linearTrend(qVals[:len(samples)], 0.15)
	if durCount > 0 {
		st.AvgLatency = time.Duration(sumDur / int64(durCount))
		st.LatencyTrend = linearTrend(latVals[:durCount], 0.08)
		slices.Sort(durs[:durCount])
		p95Idx := min(durCount-1, int(math.Ceil(float64(durCount)*0.95))-1)
		st.P95Latency = time.Duration(durs[max(0, p95Idx)])
	}
}

func linearTrend(vals []float64, relThreshold float64) Trend {
	n := len(vals)
	if n < 4 {
		return TrendStable
	}
	var sumX, sumY, sumXY, sumX2 float64
	for i, y := range vals {
		x := float64(i)
		sumX += x
		sumY += y
		sumXY += x * y
		sumX2 += x * x
	}
	fn := float64(n)
	denom := fn*sumX2 - sumX*sumX
	if denom == 0 {
		return TrendStable
	}
	slope := (fn*sumXY - sumX*sumY) / denom
	mean := sumY / fn
	band := max(1e-9, math.Abs(mean)*relThreshold/fn)
	if slope > band {
		return TrendUp
	}
	if slope < -band {
		return TrendDown
	}
	return TrendStable
}

// MapAdaptive runs fn across items bounded by lim, preserving order and canceling siblings on error.
func MapAdaptive[In, Out any](
	ctx context.Context, lim *AdaptiveLimiter, items []In,
	classify func(Out, error) Outcome, fn func(context.Context, In) (Out, error),
) ([]Out, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if lim == nil {
		return Map(ctx, 0, items, fn)
	}
	out := make([]Out, len(items))
	if len(items) == 0 {
		return out, nil
	}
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
	for range workerCount(lim.Max(), len(items)) {
		group.Go(func() {
			mapAdaptiveWorker(ctx, lim, jobs, items, out, classify, fn, fail)
		})
	}
	sendJobs(ctx, jobs, len(items))
	group.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func mapAdaptiveWorker[In, Out any](
	ctx context.Context, lim *AdaptiveLimiter, jobs <-chan int, items []In, out []Out,
	classify func(Out, error) Outcome, fn func(context.Context, In) (Out, error), fail func(error),
) {
	for index := range jobs {
		lease, err := lim.Acquire(ctx)
		if err != nil {
			return
		}
		value, runErr := fn(ctx, items[index])
		lease.Release(classifyAdaptiveOutcome(classify, value, runErr))
		if runErr != nil {
			fail(runErr)
			return
		}
		out[index] = value
	}
}

func classifyAdaptiveOutcome[Out any](classify func(Out, error) Outcome, val Out, err error) Outcome {
	if classify != nil {
		return classify(val, err)
	}
	if err == nil {
		return OutcomeOK
	}
	if errors.Is(err, context.Canceled) {
		return OutcomeIgnore
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return OutcomeThrottle
	}
	return OutcomeError
}
