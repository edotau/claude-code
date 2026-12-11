package lane_test

import (
	"context"
	"errors"
	"testing"

	"github.com/edotau/claude-code/internal/workflow/lane"
)

func TestRunShellSuccessAndFailure(t *testing.T) {
	dir := t.TempDir()
	res, err := lane.RunGate(t.Context(), dir, "true", "false")
	if err == nil || res.ExitCode != -1 {
		t.Fatalf("multi-command Run = %+v, %v; want error and exit -1", res, err)
	}
	res, err = lane.RunGate(t.Context(), dir, "printf ok")
	if err != nil || !res.Passed || res.ExitCode != 0 || res.Output != "ok" {
		t.Fatalf("passing Run = %+v, %v", res, err)
	}
	res, err = lane.RunGate(t.Context(), dir, "printf fail >&2; exit 7")
	if err != nil || res.Passed || res.ExitCode != 7 || res.Output != "fail" {
		t.Fatalf("failing Run = %+v, %v", res, err)
	}
}

func TestRunCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := lane.RunGate(ctx, t.TempDir(), "printf never")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Run err = %v; want context.Canceled", err)
	}
}
