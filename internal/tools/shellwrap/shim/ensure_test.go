package shim

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

// TestEnsureLinksAndReplacesStale verifies Ensure links rtk and every shimmed tool and fixes stale targets.
func TestEnsureLinksAndReplacesStale(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shims")
	bin := filepath.Join(t.TempDir(), ".rtkwrap")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write bin: %v", err)
	}
	if err := Ensure(dir, bin); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	wantNames := []string{rtkName}
	for _, tool := range shellwrap.ShimTools() {
		wantNames = append(wantNames, string(tool))
	}
	for _, name := range wantNames {
		got, err := os.Readlink(filepath.Join(dir, name))
		if err != nil || got != bin {
			t.Fatalf("link %s = (%q, %v), want %q", name, got, err, bin)
		}
	}
	rtkLink := filepath.Join(dir, rtkName)
	if err := os.Remove(rtkLink); err != nil {
		t.Fatalf("remove rtk link: %v", err)
	}
	if err := os.Symlink("/stale/target", rtkLink); err != nil {
		t.Fatalf("symlink stale: %v", err)
	}
	if err := Ensure(dir, bin); err != nil {
		t.Fatalf("Ensure refresh: %v", err)
	}
	if got, err := os.Readlink(rtkLink); err != nil || got != bin {
		t.Fatalf("refreshed rtk link = (%q, %v), want %q", got, err, bin)
	}
}
