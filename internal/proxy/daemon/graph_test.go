package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestGraphSchedulerCoalescesAndNeverOverlaps(t *testing.T) {
	var runs, active, peak atomic.Int32
	done := make(chan struct{}, 4)
	sched := newGraphScheduler(func(_ context.Context, _ string) error {
		cur := active.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		active.Add(-1)
		runs.Add(1)
		done <- struct{}{}
		return nil
	}, 20*time.Millisecond, nil)
	defer sched.Stop()

	// Burst of 5 rapid enqueues for the same repo coalesces into 1 run.
	for range 5 {
		if !sched.Enqueue("/tmp/repo-a") {
			t.Fatal("Enqueue returned false")
		}
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for coalesced sync")
	}
	time.Sleep(40 * time.Millisecond)
	if got := runs.Load(); got != 1 {
		t.Fatalf("burst runs = %d, want 1", got)
	}
	if got := peak.Load(); got != 1 {
		t.Fatalf("peak overlap for one repo = %d, want 1", got)
	}
}
