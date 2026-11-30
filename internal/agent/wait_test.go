package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/platform/textutil"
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

// A nested row ends with its parent and stays within 80 columns; a top-level row is unchanged.
func TestWaitLineShowsParent(t *testing.T) {
	id := "20261116T110000.000-opencode"
	nested := WaitResult{ID: id, State: WaitError, Elapsed: "1h2m3.456s", Parent: "20261116T105900.000-claude-extra"}
	if got := nested.Line(); textutil.DisplayWidth(got) > 80 || !strings.HasPrefix(got, id+" error 1h2m3.456s <- 2026") {
		t.Errorf("nested row = %q (%d cols)", got, textutil.DisplayWidth(got))
	}
	if got := (WaitResult{ID: "a", State: WaitDone, Elapsed: "1s"}).Line(); got != "a done 1s" {
		t.Errorf("top-level row = %q", got)
	}
}

func TestWaitLineClipsLiveToRowWidth(t *testing.T) {
	w := WaitResult{ID: "20261120T010203.000-codex", State: WaitTimeout, Elapsed: "5m0s", Live: strings.Repeat("l", 80)}
	if got := textutil.DisplayWidth(w.Line()); got > waitRowWidth {
		t.Fatalf("row is %d columns, want <= %d", got, waitRowWidth)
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
