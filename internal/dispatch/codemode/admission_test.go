package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/workflow"
)

type admissionPrompt struct {
	active  atomic.Int32
	peak    atomic.Int32
	started chan struct{}
}

func (p *admissionPrompt) Prompt(ctx context.Context, _, _ string) (string, error) {
	n := p.active.Add(1)
	defer p.active.Add(-1)
	for old := p.peak.Load(); n > old && !p.peak.CompareAndSwap(old, n); old = p.peak.Load() {
	}
	if p.started != nil {
		select {
		case p.started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return "", ctx.Err()
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(5 * time.Millisecond):
		return "ok", nil
	}
}

func TestMappedLeavesRespectExplicitLimits(t *testing.T) {
	for _, tc := range []struct{ concurrency, upper, pool, want int }{{1, 0, 4, 1}, {4, 0, 2, 2}, {1, 3, 8, 3}} {
		t.Run(fmt.Sprintf("%d-%d-%d", tc.concurrency, tc.upper, tc.pool), func(t *testing.T) {
			prompt := new(admissionPrompt)
			h := &Hub{leases: newLeaseTable()}
			req := GoroutinesRequest{Concurrency: tc.concurrency, MaxConcurrency: tc.upper}
			limits := newGoroutineLimits(req, map[string]int{"llm": tc.pool}, tc.concurrency, tc.upper)
			bt := goroutineBoundTask{hub: h, limits: limits, spec: GoroutinesTaskSpec{Prompt: "item", Over: "items", ReadOnly: true}}
			in := workflow.ConcurrentTaskInput{Deps: map[string]any{"items": []any{1, 2, 3, 4, 5, 6}}, Caps: &workflow.HandlerCapabilities{LLM: prompt}}
			var group sync.WaitGroup
			for range 2 {
				group.Go(func() {
					if _, err := bt.exec(context.Background(), in, nil); err != nil {
						t.Error(err)
					}
				})
			}
			group.Wait()
			if peak := int(prompt.peak.Load()); peak != tc.want {
				t.Fatalf("peak=%d, want %d", peak, tc.want)
			}
			if len(limits.total) != 0 || len(limits.pools["llm"]) != 0 {
				t.Fatal("map leaked a permit")
			}
		})
	}
}

func TestMappedCancellationReturnsPermits(t *testing.T) {
	limits := newGoroutineLimits(GoroutinesRequest{Concurrency: 1}, map[string]int{"llm": 1}, 1, 0)
	bt := goroutineBoundTask{hub: &Hub{leases: newLeaseTable()}, limits: limits, spec: GoroutinesTaskSpec{Prompt: "item", Over: "items", ReadOnly: true}}
	prompt := &admissionPrompt{started: make(chan struct{}, 1)}
	in := workflow.ConcurrentTaskInput{Deps: map[string]any{"items": []any{1, 2, 3, 4}}, Caps: &workflow.HandlerCapabilities{LLM: prompt}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := bt.exec(ctx, in, nil); done <- err }()
	select {
	case <-prompt.started:
	case <-time.After(time.Second):
		t.Fatal("map did not start")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled map: %v", err)
	}
	in.Caps.LLM = new(admissionPrompt)
	if _, err := bt.exec(context.Background(), in, nil); err != nil {
		t.Fatal(err)
	}
	if len(limits.total) != 0 || len(limits.pools["llm"]) != 0 {
		t.Fatal("canceled map leaked a permit")
	}
}

func TestPathWaitersDoNotReserveWorkers(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cwd := t.TempDir()
	releasePath, err := acquireProcessLocks(context.Background(), cwd, []string{"held"})
	if err != nil {
		t.Fatal(err)
	}
	defer releasePath()
	h := &Hub{leases: newLeaseTable()}
	bt := goroutineBoundTask{hub: h, cwd: cwd, spec: GoroutinesTaskSpec{Owns: []string{"held"}, Select: &GoroutineSelectSpec{From: "up"}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := bt.exec(ctx, workflow.ConcurrentTaskInput{Deps: map[string]any{"up": []any{1}}}, nil)
		done <- err
	}()
	waitForActiveLease(t, h.leases)
	leaseCtx, leaseCancel := context.WithTimeout(context.Background(), time.Second)
	defer leaseCancel()
	for range proc.WorkerLimit() {
		release, err := proc.AcquireWorker(leaseCtx, paths.StateDir())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("path wait: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("path waiter did not cancel")
	}
	h.leases.mu.Lock()
	defer h.leases.mu.Unlock()
	if len(h.leases.active) != 0 || len(h.leases.queue) != 0 {
		t.Fatal("path wait leaked a hub lease")
	}
}

func waitForActiveLease(t *testing.T, table *leaseTable) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		table.mu.Lock()
		n := len(table.active)
		table.mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("task did not acquire its hub lease")
}

func TestProcessLockOrderAndPreCanceledAcquire(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cwd := t.TempDir()
	a := []string{"b", "a", workflow.ExclusiveLockPrefix + "z", workflow.ExclusiveLockPrefix + "a", "a"}
	b := []string{workflow.ExclusiveLockPrefix + "a", "a", "b", workflow.ExclusiveLockPrefix + "z"}
	if !reflect.DeepEqual(buildProcessLockSpecs(cwd, a), buildProcessLockSpecs(cwd, b)) {
		t.Fatal("lock order depends on input order")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if release, err := acquireProcessLocks(ctx, cwd, a); !errors.Is(err, context.Canceled) {
		if release != nil {
			release()
		}
		t.Fatalf("canceled lock acquisition: %v", err)
	}
}

func TestIdleSessionClaimsDoNotReduceBounds(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	req := GoroutinesRequest{Tasks: make([]GoroutinesTaskSpec, 24)}
	_, initial, upper, _ := resolveGoroutinesBounds(req)
	start, err := proc.StartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(paths.StateDir(), "coord")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var rows []byte
	for i := range 24 {
		row, _ := json.Marshal(map[string]any{"kind": "session", "subject": fmt.Sprint(i), "holder": fmt.Sprint(os.Getpid()), "holder_start": start})
		rows = append(rows, append(row, '\n')...)
	}
	if err := os.WriteFile(filepath.Join(dir, "claims.jsonl"), rows, 0o600); err != nil {
		t.Fatal(err)
	}
	_, gotInitial, gotUpper, _ := resolveGoroutinesBounds(req)
	if initial != gotInitial || upper != gotUpper {
		t.Fatalf("idle claims changed %d/%d to %d/%d", initial, upper, gotInitial, gotUpper)
	}
	req.Concurrency, req.MaxConcurrency = 3, 7
	_, initial, upper, _ = resolveGoroutinesBounds(req)
	if initial != 3 || upper != 7 {
		t.Fatalf("explicit bounds changed: %d/%d", initial, upper)
	}
}
