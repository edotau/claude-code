package lane_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/dispatch/gitx"
	"github.com/edotau/claude-code/internal/dispatch/lane"
)

func initPoolRepo(t *testing.T) (string, string) {
	t.Helper()
	for _, entry := range os.Environ() {
		if k, v, _ := strings.Cut(entry, "="); strings.HasPrefix(k, "GIT_") {
			t.Setenv(k, v)
			_ = os.Unsetenv(k)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("USERPROFILE", filepath.Join(root, "home"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_ATTR_NOSYSTEM", "1")
	repo := filepath.Join(root, "repo")
	run := func(dir string, args ...string) {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(root, "init", "--quiet", "--initial-branch=main", "--template=", repo)
	run(repo, "config", "user.name", "Tester")
	run(repo, "config", "user.email", "tester@example.invalid")
	run(repo, "commit", "--quiet", "--allow-empty", "-m", "init")
	return root, repo
}

func TestPoolAcquireBusyAndRelease(t *testing.T) {
	root, repo := initPoolRepo(t)
	poolRoot := filepath.Join(root, "slots")
	mgr, err := lane.NewPool(repo, lane.PoolOptions{Root: poolRoot, Slots: 1, CPUBudget: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if slots, err := mgr.List(ctx); err != nil || len(slots) != 0 {
		t.Fatalf("initial List = %+v, %v", slots, err)
	}
	lease, err := mgr.TryAcquire(ctx, "HEAD", 1)
	if err != nil || filepath.Dir(lease.Path) != poolRoot {
		t.Fatalf("TryAcquire = %+v, %v", lease, err)
	}
	if _, err := mgr.TryAcquire(ctx, "HEAD", 1); !errors.Is(err, lane.ErrPoolBusy) {
		t.Fatalf("second TryAcquire err = %v; want ErrPoolBusy", err)
	}
	if err := lease.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := lease.Release(ctx); !errors.Is(err, gitx.ErrConflict) {
		t.Fatalf("duplicate Release err = %v; want ErrConflict", err)
	}
	if err := (&lane.PoolLease{}).Release(ctx); err == nil {
		t.Fatal("nil-pool PoolLease.Release succeeded")
	}
	reused, err := mgr.TryAcquire(ctx, "HEAD", 1)
	if err != nil || reused.Path != lease.Path {
		t.Fatalf("re-acquire = %+v, %v; want reuse of %q", reused, err, lease.Path)
	}
	if err := reused.Release(ctx); err != nil {
		t.Fatal(err)
	}
}
