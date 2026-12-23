//go:build regression

package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

func TestTaskPanicBecomesErrorRegression(t *testing.T) {
	boom := func(context.Context, ConcurrentTaskInput) (any, error) { panic("boom") }
	stall := func(ctx context.Context, _ ConcurrentTaskInput) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ok := func(context.Context, ConcurrentTaskInput) (any, error) { return "ok", nil }
	check := func(t *testing.T, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "panic: boom") {
			t.Fatalf("err = %v, want panic: boom", err)
		}
	}

	t.Run("task", func(t *testing.T) {
		_, _, err := runHedgedFunc(t.Context(), 0, boom, nil, ConcurrentTaskInput{})
		check(t, err)
	})
	t.Run("hedged primary", func(t *testing.T) {
		_, _, err := runHedgedFunc(t.Context(), time.Minute, boom, ok, ConcurrentTaskInput{})
		check(t, err)
	})
	t.Run("hedged backup", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, _, err := runHedgedFunc(ctx, time.Millisecond, stall, boom, ConcurrentTaskInput{})
		check(t, err)
	})
	t.Run("typed step keeps its input state", func(t *testing.T) {
		step := FuncWorkflow("w", func(context.Context, int) (int, error) { panic("boom") })
		out, err := step.Dispatch(t.Context(), 7)
		check(t, err)
		if out != 7 {
			t.Fatalf("state = %d, want 7", out)
		}
	})
	t.Run("engine stage", func(t *testing.T) {
		r := &execution{engine: &Engine{}, doc: &skilldoc.Doc{Name: "d"}}
		rep := r.handler(t.Context(), skilldoc.Stage{Key: "s"}, func(context.Context, skilldoc.Stage, Vars) (any, error) {
			panic("boom")
		})
		if rep.Status == status.WorkPassed || !strings.Contains(rep.Error, "panic: boom") {
			t.Fatalf("report = %+v, want a failed stage naming the panic", rep)
		}
	})
}
