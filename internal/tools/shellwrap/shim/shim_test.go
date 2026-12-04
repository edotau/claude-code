package shim

import (
	"os"
	"path/filepath"
	"slices"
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

// TestShellLine verifies extraction of the command argument following shell -c/-lc flags.
func TestShellLine(t *testing.T) {
	cases := []struct {
		argv []string
		want string
		ok   bool
	}{
		{[]string{"sh", "-c", "git status"}, "git status", true},
		{[]string{"zsh", "-lc", "go vet ./..."}, "go vet ./...", true},
		{[]string{"bash", "--login", "-c", "ls"}, "ls", true},
		{[]string{"sh", "-c"}, "", false},
		{[]string{"bash", "--rc", "echo hi"}, "", false},
		{[]string{"sh", "script.sh"}, "", false},
	}
	for _, tc := range cases {
		got, ok := shellLine(tc.argv)
		if got != tc.want || ok != tc.ok {
			t.Errorf("shellLine(%v) = (%q, %v), want (%q, %v)", tc.argv, got, ok, tc.want, tc.ok)
		}
	}
}
