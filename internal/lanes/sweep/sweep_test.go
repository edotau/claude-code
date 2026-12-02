package sweep

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/lanes/gitx"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func commit(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "add "+name)
	return git(t, dir, "rev-parse", "HEAD")
}

func newRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		t.Setenv(k+"_NAME", "t")
		t.Setenv(k+"_EMAIL", "t@example.com")
	}
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "main")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	commit(t, dir, "base.txt", "base\n")
	return dir
}

func TestCheckBranchSafeAncestorSquashAndUnmerged(t *testing.T) {
	dir := newRepo(t)
	g := gitx.New(dir)
	ctx := context.Background()
	git(t, dir, "branch", "anc")
	git(t, dir, "checkout", "-q", "-b", "squash")
	commit(t, dir, "f.txt", "wip\n")
	commit(t, dir, "f.txt", "same\n")
	git(t, dir, "checkout", "-q", "-b", "unmerged", "main")
	un := commit(t, dir, "g.txt", "only-here\n")
	git(t, dir, "checkout", "-q", "main")
	commit(t, dir, "f.txt", "same\n")

	cases := []struct {
		branch, method string
		safe           bool
	}{{"anc", "ancestor", true}, {"squash", "merge-tree-noop", true}, {"unmerged", "", false}}
	for _, c := range cases {
		got, err := CheckBranchSafe(ctx, g, "main", c.branch)
		if err != nil {
			t.Fatalf("%s: %v", c.branch, err)
		}
		if got.Safe != c.safe || got.Method != c.method {
			t.Fatalf("%s: got %+v, want safe=%v method=%q", c.branch, got, c.safe, c.method)
		}
	}
	got, _ := CheckBranchSafe(ctx, g, "main", "unmerged")
	if !slices.Equal(got.Unlanded, []string{un}) {
		t.Fatalf("Unlanded = %v, want [%s]", got.Unlanded, un)
	}
	if got, err := CheckBranchSafe(ctx, g, "main", "missing"); err != nil || got.Safe {
		t.Fatalf("missing branch: %+v, %v", got, err)
	}
}

func addLane(t *testing.T, dir, root, rel, branch string) string {
	t.Helper()
	p := filepath.Join(root, rel)
	git(t, dir, "worktree", "add", "-q", "-b", branch, p, "main")
	return p
}

func keptReason(res SweepResult, path string) string {
	for _, k := range res.Kept {
		if k.Path == path {
			return k.Reason
		}
	}
	return ""
}

func refExists(dir, ref string) bool {
	return exec.Command("git", "-C", dir, "rev-parse", "--verify", "-q", ref).Run() == nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

type lanes struct{ deep, stale, user, pool, dirty string }

func setupLanes(t *testing.T, dir, root string) lanes {
	t.Helper()
	l := lanes{
		deep:  addLane(t, dir, root, "grp/deep", "lane/deep"),
		stale: addLane(t, dir, root, "stale", "lane/stale"),
		user:  addLane(t, dir, root, "user", "lane/user"),
		pool:  addLane(t, dir, root, "pool", "lane/pool"),
		dirty: addLane(t, dir, root, "dirty", "lane/dirty"),
	}
	git(t, dir, "worktree", "lock", "--reason", "lanes:pid=999999:start=1", l.stale)
	git(t, dir, "worktree", "lock", "--reason", "mine", l.user)
	git(t, dir, "worktree", "lock", "--reason", "lanes:pool", l.pool)
	if err := os.WriteFile(filepath.Join(l.dirty, "wip.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestSweepDeepestFirstStaleLockAndDryRun(t *testing.T) {
	dir := newRepo(t)
	root := filepath.Join(filepath.Dir(dir), "lanes")
	l := setupLanes(t, dir, root)
	opt := SweepOptions{MainDir: dir, LanesRoot: root, CommonGitDir: filepath.Join(dir, ".git"),
		TargetRef: "main", DeleteBranches: true, DryRun: true}

	res, err := Sweep(context.Background(), nil, opt)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("dry run: %v %v", err, res.Errors)
	}
	if len(res.Removed) != 2 || res.Removed[0].Path != l.deep || !exists(l.deep) {
		t.Fatalf("dry-run Removed = %+v; want deep first and nothing deleted", res.Removed)
	}
	if !strings.Contains(git(t, dir, "worktree", "list", "--porcelain"), "locked lanes:pid=999999") {
		t.Fatal("dry run released the stale lock")
	}
	opt.DryRun = false
	res, err = Sweep(context.Background(), nil, opt)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("sweep: %v %v", err, res.Errors)
	}
	assertSwept(t, dir, l, res)
}

func assertSwept(t *testing.T, dir string, l lanes, res SweepResult) {
	t.Helper()
	if !slices.Equal(res.Unlocked, []string{l.stale}) {
		t.Fatalf("Unlocked = %v", res.Unlocked)
	}
	if len(res.Removed) != 2 || res.Removed[0].Path != l.deep || res.Removed[1].Path != l.stale {
		t.Fatalf("Removed = %+v", res.Removed)
	}
	for _, r := range res.Removed {
		if !r.BranchDeleted || refExists(dir, "refs/heads/"+r.Branch) {
			t.Fatalf("branch not CAS-deleted: %+v", r)
		}
	}
	assertKept(t, l, res)
}

func assertKept(t *testing.T, l lanes, res SweepResult) {
	t.Helper()
	if keptReason(res, l.dirty) != "dirty" || keptReason(res, l.user) != "locked" || keptReason(res, l.pool) != "" {
		t.Fatalf("Kept = %+v", res.Kept)
	}
	for _, p := range []string{l.dirty, l.user, l.pool} {
		if !exists(p) {
			t.Fatalf("%s should remain", p)
		}
	}
	if exists(l.deep) || exists(l.stale) {
		t.Fatal("swept worktrees should be gone")
	}
}
