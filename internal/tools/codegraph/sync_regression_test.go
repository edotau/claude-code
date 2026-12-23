//go:build regression

package codegraph

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

func TestConcurrentSyncRebuildsOnceRegression(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, state := filepath.Join(base, "repo"), filepath.Join(base, "state")
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.test/m\n\ngo 1.25\n")
	write("a/a.go", "package a\n\nfunc A() int { return 1 }\n")
	write("b/b.go", "package b\n\nimport \"example.test/m/a\"\n\nfunc B() int { return a.A() }\n")
	if out, err := exec.CommandContext(t.Context(), "git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	service := &Service{StateDir: state}
	if _, err := service.Sync(t.Context(), root, SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	write("a/a.go", "package a\n\nfunc A() int { return 2 }\n\nfunc C() {}\n")

	var group sync.WaitGroup
	reports, errs := make([]SyncReport, 6), make([]error, 6)
	for i := range reports {
		group.Go(func() { reports[i], errs[i] = service.Sync(t.Context(), root, SyncOptions{}) })
	}
	group.Wait()
	parsed, builders := 0, 0
	for i, rep := range reports {
		if errs[i] != nil {
			t.Errorf("sync %d: %v", i, errs[i])
		}
		parsed += rep.ParsedFiles
		if rep.RetypedPackages > 0 {
			builders++
		}
	}
	if parsed != 1 || builders != 1 {
		t.Errorf("one edited file was parsed %d times and typed by %d syncs, want 1 and 1", parsed, builders)
	}
}
