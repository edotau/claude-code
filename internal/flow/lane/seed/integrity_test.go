package seed_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/flow/lane/seed"
)

func initSeedPair(t *testing.T) (string, string) {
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
	base, dst := filepath.Join(root, "base"), filepath.Join(root, "dst")
	run := func(dir string, args ...string) {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(root, "init", "--quiet", "--initial-branch=main", "--template=", base)
	run(base, "config", "user.name", "Tester")
	run(base, "config", "user.email", "tester@example.invalid")
	writeFile(t, filepath.Join(base, "dist", "tracked.txt"), "tracked")
	run(base, "add", "dist/tracked.txt")
	run(base, "commit", "--quiet", "-m", "initial")
	run(base, "worktree", "add", "--quiet", "--detach", dst, "HEAD")
	return base, dst
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSeedPathsCopiesUntrackedOnly(t *testing.T) {
	base, dst := initSeedPair(t)
	writeFile(t, filepath.Join(base, ".cache", "entry.txt"), "cached")
	writeFile(t, filepath.Join(base, "dist", "extra.txt"), "untracked-in-tracked")
	writeFile(t, filepath.Join(base, "build", "from-base.txt"), "base")
	writeFile(t, filepath.Join(dst, "build", "keep.txt"), "existing")

	if err := seed.SeedPaths(t.Context(), base, dst, []string{".cache", "dist", "build"}); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(dst, ".cache", "entry.txt")); err != nil || string(raw) != "cached" {
		t.Fatalf("copied cache = %q, %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "dist", "extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("tracked root dist was seeded: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "build", "from-base.txt")); !os.IsNotExist(err) {
		t.Fatalf("existing dst build was overwritten: err=%v", err)
	}
	if err := seed.SeedPaths(t.Context(), base, base, []string{".cache"}); err != nil {
		t.Fatalf("same-dir SeedPaths err = %v", err)
	}
}

func TestSeedPathsRejectsUnsafeNames(t *testing.T) {
	base, dst := initSeedPair(t)
	for _, bad := range []string{"", ".", "..", ".git", "a/b", ".lane-seed-tmp"} {
		if err := seed.SeedPaths(t.Context(), base, dst, []string{bad}); err == nil {
			t.Fatalf("SeedPaths accepted unsafe asset %q", bad)
		}
	}
}
