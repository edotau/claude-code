package proc_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/platform/proc"
)

func TestRunAndLivenessGuards(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	res, err := proc.Run(canceled, proc.Spec{Name: "nonexistent"})
	if !errors.Is(err, context.Canceled) || res.ExitCode != -1 {
		t.Fatalf("Run(canceled) = (%+v, %v), want ExitCode -1 and context.Canceled", res, err)
	}
	res, err = proc.Run(context.Background(), proc.Spec{Name: filepath.Join(t.TempDir(), "missing-bin")})
	if err == nil || res.ExitCode != -1 {
		t.Fatalf("Run(missing) = (%+v, %v), want ExitCode -1 and error", res, err)
	}
	// Self-exec with -test.run=^$ exercises Run stdout and exit handling without external CLI tools.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	res, err = proc.Run(context.Background(), proc.Spec{
		Name: exe,
		Args: []string{"-test.run=^$"},
		Dir:  t.TempDir(),
	})
	if err != nil || res.ExitCode != 0 || !bytes.Contains(res.Stdout, []byte("PASS")) {
		t.Fatalf("Run(self) = (exit=%d, out=%q, err=%v)", res.ExitCode, res.Stdout, err)
	}
	if _, err := proc.Git(canceled, t.TempDir(), "status"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Git(canceled) = %v, want context.Canceled", err)
	}
	if _, err := proc.GitNUL(canceled, t.TempDir(), "status", "-z"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GitNUL(canceled) = %v, want context.Canceled", err)
	}
	if _, err := proc.StartTimeContext(context.Background(), 0); err == nil {
		t.Fatal("StartTimeContext(0) succeeded, want error")
	}
	if _, err := proc.StartTimeContext(canceled, os.Getpid()); err == nil {
		t.Fatal("StartTimeContext(canceled) succeeded, want error")
	}
	if proc.AliveContext(context.Background(), 0, "tok") || proc.AliveContext(context.Background(), os.Getpid(), "") ||
		proc.AliveContext(canceled, os.Getpid(), "tok") {
		t.Fatal("AliveContext reported alive on invalid or canceled inputs")
	}
}
