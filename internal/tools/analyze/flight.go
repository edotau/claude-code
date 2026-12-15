package analyze

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"runtime/trace"
	"strings"
	"time"
)

// RuntimeSnapshot summarizes live Go heap, scheduler tail latency, mutex wait, and goroutine-leak checks.
type RuntimeSnapshot struct {
	HeapAllocBytes    uint64  `json:"heap_alloc_bytes,omitempty"`
	SchedLatencyP95MS float64 `json:"sched_latency_p95_ms,omitempty"`
	MutexWaitMS       float64 `json:"mutex_wait_ms,omitempty"`
	Goroutines        int     `json:"goroutines"`
	GoroutineLeaks    int     `json:"goroutine_leaks,omitempty"`
}

// CaptureRuntimeSnapshot reads stdlib runtime/metrics counters and Go's goroutineleak profile when available.
func CaptureRuntimeSnapshot() RuntimeSnapshot {
	samples := []metrics.Sample{
		{Name: "/gc/heap/allocs:bytes"},
		{Name: "/sched/latencies:seconds"},
		{Name: "/sync/mutex/wait/total:seconds"},
	}
	metrics.Read(samples)
	snap := RuntimeSnapshot{Goroutines: runtime.NumGoroutine()}
	if samples[0].Value.Kind() == metrics.KindUint64 {
		snap.HeapAllocBytes = samples[0].Value.Uint64()
	}
	if samples[1].Value.Kind() == metrics.KindFloat64Histogram {
		snap.SchedLatencyP95MS = round2(histogramQuantile(samples[1].Value.Float64Histogram(), 0.95) * 1000)
	}
	if samples[2].Value.Kind() == metrics.KindFloat64 {
		snap.MutexWaitMS = round2(samples[2].Value.Float64() * 1000)
	}
	if lp := pprof.Lookup("goroutineleak"); lp != nil {
		snap.GoroutineLeaks = lp.Count()
	}
	return snap
}

func histogramQuantile(h *metrics.Float64Histogram, q float64) float64 {
	if h == nil || len(h.Counts) == 0 || len(h.Buckets) < len(h.Counts)+1 {
		return 0
	}
	var total uint64
	for _, c := range h.Counts {
		total += c
	}
	if total == 0 {
		return 0
	}
	target := uint64(float64(total) * q)
	var seen uint64
	for i, c := range h.Counts {
		seen += c
		if seen >= target {
			return h.Buckets[i+1]
		}
	}
	return h.Buckets[len(h.Counts)]
}

// FlightTailRecorder wraps Go 1.25+ runtime/trace.FlightRecorder to snapshot traces on tail-latency anomalies.
type FlightTailRecorder struct {
	rec *trace.FlightRecorder
}

// StartFlightTailRecorder starts a bounded in-memory rolling trace buffer; returns nil if tracing is busy.
func StartFlightTailRecorder(minAge time.Duration, maxBytes uint64) *FlightTailRecorder {
	if minAge <= 0 {
		minAge = 2 * time.Second
	}
	if maxBytes == 0 {
		maxBytes = 2 << 20
	}
	rec := trace.NewFlightRecorder(trace.FlightRecorderConfig{MinAge: minAge, MaxBytes: maxBytes})
	if err := rec.Start(); err != nil {
		return nil
	}
	return &FlightTailRecorder{rec: rec}
}

// SnapshotTo writes the rolling execution trace buffer to path when active.
func (f *FlightTailRecorder) SnapshotTo(path string) (string, error) {
	if f == nil || f.rec == nil || !f.rec.Enabled() || strings.TrimSpace(path) == "" {
		return "", nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if _, err := f.rec.WriteTo(&buf); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// Close stops the rolling trace recorder cleanly.
func (f *FlightTailRecorder) Close() {
	if f == nil || f.rec == nil {
		return
	}
	f.rec.Stop()
}
