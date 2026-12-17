package ctxstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

func TestContextExecutionSharesWorkerBudget(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	for range proc.WorkerLimit() {
		release, err := proc.AcquireWorker(context.Background(), paths.StateDir())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	s := &Store{}
	for _, lang := range []string{"sh", "python", "go"} {
		res, runErr, timedOut, err := s.runLanguage(context.Background(), lang, "unused", "", nil, t.TempDir(), 20*time.Millisecond)
		if err != nil || !timedOut || res.ExitCode != -1 || !errors.Is(runErr, context.DeadlineExceeded) {
			t.Fatalf("%s admission: %+v run=%v timeout=%v err=%v", lang, res, runErr, timedOut, err)
		}
	}
}

func TestBatchReportsCancellation(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	s, err := Open(context.Background(), Options{DBPath: ":memory:", StateDir: paths.StateDir(), Workdir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = s.Batch(ctx, memo.CtxBatchRequest{Commands: []string{"echo never", "echo started"}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled batch: %v", err)
	}
}
