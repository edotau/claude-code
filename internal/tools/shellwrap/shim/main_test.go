package shim

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestResolveSkipsShimAndUpdatesPath verifies PATH resolution skips shim dirs and non-executable files.
func TestResolveSkipsShimAndUpdatesPath(t *testing.T) {
	shimDir := t.TempDir()
	nonExecDir := t.TempDir()
	realDir := t.TempDir()
	selfBin := filepath.Join(t.TempDir(), ".rtkwrap")
	if err := os.WriteFile(selfBin, []byte("self"), 0o755); err != nil {
		t.Fatalf("write self: %v", err)
	}
	selfInfo, err := os.Stat(selfBin)
	if err != nil {
		t.Fatalf("stat self: %v", err)
	}
	if err := os.Symlink(selfBin, filepath.Join(shimDir, "demo")); err != nil {
		t.Fatalf("symlink shim: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nonExecDir, "demo"), []byte("noexec"), 0o644); err != nil {
		t.Fatalf("write non-exec: %v", err)
	}
	realBin := filepath.Join(realDir, "demo")
	if err := os.WriteFile(realBin, []byte("real"), 0o755); err != nil {
		t.Fatalf("write real: %v", err)
	}

	got, kept := resolve([]string{shimDir, nonExecDir, realDir}, "demo", selfInfo)
	if got != realBin {
		t.Fatalf("resolve = %q, want %q", got, realBin)
	}
	if !slices.Equal(kept, []string{nonExecDir, realDir}) {
		t.Fatalf("kept = %v, want [%s %s]", kept, nonExecDir, realDir)
	}
	origEnv := []string{"FOO=bar", "PATH=/old"}
	updated := withPath(origEnv, kept)
	if origEnv[1] != "PATH=/old" {
		t.Fatalf("withPath mutated caller env: %v", origEnv)
	}
	wantPath := "PATH=" + nonExecDir + string(os.PathListSeparator) + realDir
	if !slices.Contains(updated, wantPath) || !slices.Contains(updated, "FOO=bar") {
		t.Fatalf("withPath = %v, want %q and FOO=bar", updated, wantPath)
	}
}
