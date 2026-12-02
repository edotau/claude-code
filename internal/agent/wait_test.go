package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
)

// waitRecord saves a dispatch record with the given id and status, owned by this live process.
func waitRecord(t *testing.T, id, status string) Record {
	t.Helper()
	rec := NewRecord("claude", RunOptions{Prompt: "p"}, time.Now())
	rec.ID, rec.Status, rec.PID, rec.DurationMs = id, status, os.Getpid(), 1500
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	return rec
}

// Wait returns rows in id order, blocks on a running dispatch until it settles, and reports an error as its own state.
func TestWaitSettlesEveryDispatchInOrder(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	waitRecord(t, "w-ok", "ok")
	waitRecord(t, "w-err", "error")
	late := waitRecord(t, "w-late", "running")
	go func() {
		time.Sleep(100 * time.Millisecond)
		late.Status = "ok"
		_ = late.Save()
	}()
	got, err := Wait(context.Background(), []string{"w-err", "w-late", "w-ok"}, 5*time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"w-err error 1.5s", "w-late done 1.5s", "w-ok done 1.5s"}
	for i, w := range want {
		if got[i].Line() != w {
			t.Errorf("row %d = %q, want %q", i, got[i].Line(), w)
		}
	}
}

// A dispatch still running at the deadline is marked timeout; an unknown id fails before any wait.
func TestWaitTimeoutAndUnknownID(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	waitRecord(t, "w-run", "running")
	got, err := Wait(context.Background(), []string{"w-run"}, 50*time.Millisecond, 10*time.Millisecond)
	if err != nil || got[0].State != WaitTimeout {
		t.Fatalf("Wait = %+v, %v; want state timeout", got, err)
	}
	if _, err := Wait(context.Background(), []string{"w-none"}, time.Second, time.Millisecond); err == nil {
		t.Error("unknown id: want an error")
	}
}

// A timeout exits 4, but an error or lost row wins with 1.
func TestWaitExitSeparatesTimeoutFromFailure(t *testing.T) {
	row := func(states ...string) []WaitResult {
		rows := make([]WaitResult, len(states))
		for i, s := range states {
			rows[i].State = s
		}
		return rows
	}
	for _, c := range []struct {
		rows []WaitResult
		want int
	}{
		{row(WaitDone, WaitDone), 0},
		{row(WaitDone, WaitTimeout), 4},
		{row(WaitTimeout, WaitError), 1},
		{row(WaitLost, WaitTimeout), 1},
	} {
		if got := WaitExit(c.rows); got != c.want {
			t.Errorf("WaitExit(%v) = %d, want %d", c.rows, got, c.want)
		}
	}
}

func TestWaitSurfacesCutoffLostAndTimeoutClassification(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	stalled := waitRecord(t, "w-stall", "stalled")
	stalled.BudgetKind = "idle"
	_ = stalled.Save()
	waitRecord(t, "w-lost", "lost")
	got, err := Wait(context.Background(), []string{"w-stall", "w-lost"}, time.Second, 10*time.Millisecond)
	if err != nil || got[0].Status != "stalled" || got[0].Cutoff != "idle" || !strings.Contains(got[0].Line(), "stalled/idle") || got[1].State != WaitLost {
		t.Fatalf("Wait = %+v err=%v", got, err)
	}
	if failKind(ErrStalled) != FailAvailability || failKind(ErrSilent) != FailAvailability {
		t.Fatalf("idle errors misclassified: stalled=%q silent=%q", failKind(ErrStalled), failKind(ErrSilent))
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	var tail retry.TailBuffer
	_, _ = tail.Write([]byte("429 rate limited"))
	if cerr := ChildErr(ctx, "gemini", context.DeadlineExceeded, &tail); !strings.Contains(cerr.Error(), "429 rate limited") {
		t.Fatalf("ChildErr dropped stderr on deadline: %v", cerr)
	}
}
