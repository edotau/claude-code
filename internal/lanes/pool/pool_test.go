package pool

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/edotau/claude-code/internal/platform/nonet" // this test binary must refuse real DNS
)

func TestWeightedLimits(t *testing.T) {
	w := NewWeighted(4)
	if err := w.Acquire(context.Background(), -1); err == nil {
		t.Fatal("expected error for negative acquire")
	}
	if err := w.Acquire(context.Background(), 5); err == nil {
		t.Fatal("expected error for acquire > limit")
	}
	if err := w.Acquire(context.Background(), 3); err != nil {
		t.Fatalf("Acquire(3) failed: %v", err)
	}
	w.Release(3)
}

func TestWeightedFIFO(t *testing.T) {
	w := NewWeighted(4)
	if err := w.Acquire(context.Background(), 3); err != nil {
		t.Fatalf("Acquire(3) failed: %v", err)
	}
	// Queue a waiter for 2 units; a later 1-unit request must wait behind it to preserve FIFO fairness.
	acquired2 := make(chan struct{})
	go func() {
		if err := w.Acquire(context.Background(), 2); err != nil {
			t.Errorf("Acquire(2) failed: %v", err)
		}
		close(acquired2)
	}()
	time.Sleep(20 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := w.Acquire(ctx, 1); err == nil {
		t.Fatal("expected Acquire(1) to wait while a waiter is queued")
	}
	w.Release(3)
	<-acquired2
	if err := w.Acquire(context.Background(), 2); err != nil {
		t.Fatalf("expected the remaining 2 units to be free: %v", err)
	}
	w.Release(4)
}

func TestWeightedCancelWaiter(t *testing.T) {
	w := NewWeighted(2)
	if err := w.Acquire(context.Background(), 2); err != nil {
		t.Fatalf("initial acquire failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := w.Acquire(ctx, 2); err == nil {
		t.Fatal("expected context deadline error")
	}
	w.Release(2)
	if err := w.Acquire(context.Background(), 2); err != nil {
		t.Fatalf("acquire after canceled waiter failed: %v", err)
	}
	w.Release(2)
}

func TestPoolLifecycleAndCheckout(t *testing.T) {
	mainDir, headOID := initTestRepo(t)
	p, err := New(Config{
		MainDir:   mainDir,
		PoolDir:   filepath.Join(t.TempDir(), "pool"),
		Slots:     2,
		CPUBudget: 4,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	if p.Size() != 2 || p.CPUBudget() != 4 {
		t.Fatalf("unexpected Size/CPUBudget: %d / %d", p.Size(), p.CPUBudget())
	}

	ctx := context.Background()
	s1 := acquireAndVerifyCancel(t, ctx, p)
	verifyCheckoutPreservesIgnored(t, ctx, p, s1, headOID)
	p.Release(s1)

	verifyBothSlotsAvailable(t, ctx, p)
	verifyCloseKeepsWarmDir(t, ctx, p, s1.Dir)
}

func acquireAndVerifyCancel(t *testing.T, ctx context.Context, p *Pool) *Slot {
	t.Helper()
	s1, err := p.Acquire(ctx, 10) // clamped to 4
	if err != nil || s1.Budget != 4 {
		t.Fatalf("Acquire failed or wrong budget: err=%v budget=%d", err, s1.Budget)
	}
	cancelCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := p.Acquire(cancelCtx, 1); err == nil {
		t.Fatal("expected second acquire to fail due to exhausted CPU budget")
	}
	return s1
}

func verifyBothSlotsAvailable(t *testing.T, ctx context.Context, p *Pool) {
	t.Helper()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			s, err := p.Acquire(ctx, 2)
			if err != nil {
				t.Errorf("Acquire failed: %v", err)
				return
			}
			p.Release(s)
		})
	}
	wg.Wait()
}

func verifyCloseKeepsWarmDir(t *testing.T, ctx context.Context, p *Pool, slotDir string) {
	t.Helper()
	if err := p.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if _, err := p.Acquire(ctx, 1); err == nil {
		t.Fatal("expected Acquire on closed pool to fail")
	}
	if _, err := os.Stat(slotDir); err != nil {
		t.Fatalf("expected warm slot dir to survive Close: %v", err)
	}
}

func verifyCheckoutPreservesIgnored(t *testing.T, ctx context.Context, p *Pool, s *Slot, oid string) {
	t.Helper()
	if err := p.Checkout(ctx, s, oid); err != nil {
		t.Fatalf("Checkout failed: %v", err)
	}
	untracked := filepath.Join(s.Dir, "untracked.txt")
	ignored := filepath.Join(s.Dir, "ignored.cache")
	if err := os.WriteFile(untracked, []byte("drop"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ignored, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.Checkout(ctx, s, oid); err != nil {
		t.Fatalf("second Checkout failed: %v", err)
	}
	if _, err := os.Stat(untracked); !os.IsNotExist(err) {
		t.Fatalf("expected untracked file to be removed, err=%v", err)
	}
	if _, err := os.Stat(ignored); err != nil {
		t.Fatalf("expected ignored file to survive checkout clean, err=%v", err)
	}
}

func initTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runCmd(t, dir, "git", "init", "-q")
	runCmd(t, dir, "git", "config", "user.email", "test@example.com")
	runCmd(t, dir, "git", "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.cache\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd(t, dir, "git", "add", ".gitignore", "README.md")
	runCmd(t, dir, "git", "commit", "-qm", "init")
	oid := runCmd(t, dir, "git", "rev-parse", "HEAD")
	return dir, strings.TrimSpace(oid)
}

func runCmd(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v: %s", name, args, err, string(out))
	}
	return string(out)
}
