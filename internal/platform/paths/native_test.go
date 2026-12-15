package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNativeBinaryDoesNotReturnSkippedSymlinkTarget(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "cfg"))
	excludedDir := filepath.Join(root, "excluded")
	pathDir := filepath.Join(root, "bin")
	for _, d := range []string{excludedDir, pathDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(excludedDir, "demo-tool")
	if err := os.WriteFile(target, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(pathDir, "demo-tool")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", pathDir)
	if got := NativeBinary("demo-tool", excludedDir); got != "" {
		t.Fatalf("NativeBinary returned excluded symlink target %q, want empty", got)
	}
}
