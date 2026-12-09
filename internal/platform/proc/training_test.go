package proc_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

func TestTrainingHoldLifecycleAndOwnerGuard(t *testing.T) {
	stateDir := t.TempDir()
	path := proc.TrainingHoldPath(stateDir)
	if !strings.HasSuffix(path, filepath.Join("providers", "training.json")) {
		t.Fatalf("TrainingHoldPath = %q, want .../providers/training.json", path)
	}
	if _, ok := proc.ActiveTrainingHold(path); ok {
		t.Fatal("ActiveTrainingHold before acquire = true, want false")
	}

	pid := os.Getpid()
	hold, err := proc.AcquireTrainingHold(path, pid, "open-jev-v11")
	if err != nil {
		t.Fatalf("AcquireTrainingHold: %v", err)
	}
	if hold.Schema != 1 || hold.PID != pid || hold.StartTime == "" {
		t.Fatalf("unexpected hold: %+v", hold)
	}
	got, ok := proc.ActiveTrainingHold(path)
	if !ok || got.Summary() != hold.Summary() || !strings.Contains(got.Summary(), "open-jev-v11") {
		t.Fatalf("ActiveTrainingHold = (%+v, %v), want active %q", got, ok, hold.Summary())
	}

	// Mismatched PID must not clobber a different live owner.
	if released, err := proc.ReleaseTrainingHold(path, pid+1); err == nil || released {
		t.Fatalf("ReleaseTrainingHold(other pid) = (%v, %v), want (false, err)", released, err)
	}
	if released, err := proc.ReleaseTrainingHold(path, pid); err != nil || !released {
		t.Fatalf("ReleaseTrainingHold(owner) = (%v, %v), want (true, nil)", released, err)
	}
	if _, ok := proc.ActiveTrainingHold(path); ok {
		t.Fatal("ActiveTrainingHold after release = true, want false")
	}
	if released, err := proc.ReleaseTrainingHold(path, 0); err != nil || released {
		t.Fatalf("ReleaseTrainingHold(absent) = (%v, %v), want (false, nil)", released, err)
	}
}

func TestActiveTrainingHoldExpiresStaleTokenWithoutMutatingDisk(t *testing.T) {
	path := proc.TrainingHoldPath(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stale := proc.TrainingHold{
		Schema:     1,
		PID:        os.Getpid(),
		StartTime:  "stale-start-token",
		Label:      "recycled-pid",
		AcquiredAt: time.Now().UTC(),
	}
	raw, err := json.Marshal(stale)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, ok := proc.ActiveTrainingHold(path); ok {
		t.Fatal("ActiveTrainingHold(stale token) = true, want false")
	}
	// Read-only invariant: ActiveTrainingHold must not remove stale files from disk.
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stale hold file was removed on read: %v", err)
	}
}
