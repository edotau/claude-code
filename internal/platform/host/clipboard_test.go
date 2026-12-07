package host_test

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/edotau/claude-code/internal/platform/host"
)

func TestClipboardAndLaunchctlGuards(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := host.Copy(canceled, "hi"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Copy(canceled) = %v, want context.Canceled", err)
	}
	if _, err := host.Paste(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Paste(canceled) = %v, want context.Canceled", err)
	}
	// Empty PATH guarantees no clipboard command resolves or spawns.
	t.Setenv("PATH", t.TempDir())
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if err := host.Copy(context.Background(), "hi"); !errors.Is(err, host.ErrClipboardUnavailable) {
			t.Fatalf("Copy(empty PATH) = %v, want ErrClipboardUnavailable", err)
		}
		if _, err := host.Paste(context.Background()); !errors.Is(err, host.ErrClipboardUnavailable) {
			t.Fatalf("Paste(empty PATH) = %v, want ErrClipboardUnavailable", err)
		}
	}
	// Invalid flag-like arguments fail before launchctl is ever spawned.
	err := host.Bootstrap(context.Background(), "-bad", "/tmp/a.plist")
	if runtime.GOOS == "darwin" && err == nil {
		t.Fatal("Bootstrap(-bad) succeeded, want validation error")
	}
	if runtime.GOOS != "darwin" && !errors.Is(err, host.ErrUnsupported) {
		t.Fatalf("Bootstrap on %s = %v, want ErrUnsupported", runtime.GOOS, err)
	}
	if err := host.Bootout(canceled, "gui/501", "/tmp/a.plist"); err == nil {
		t.Fatal("Bootout(canceled) succeeded, want error")
	}
}
