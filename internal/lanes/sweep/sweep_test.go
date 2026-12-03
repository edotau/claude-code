package sweep

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/platform/proc"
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
	commit(t, dir, "g.txt", "only-here\n")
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

func TestSweepDetachedHeadSafety(t *testing.T) {
	dir := newRepo(t)
	root := filepath.Join(filepath.Dir(dir), "lanes")
	landed := filepath.Join(root, "det-landed")
	unlanded := filepath.Join(root, "det-unlanded")
	git(t, dir, "worktree", "add", "-q", "--detach", landed, "main")
	git(t, dir, "worktree", "add", "-q", "--detach", unlanded, "main")
	commit(t, unlanded, "unlanded.txt", "wip\n")

	opt := SweepOptions{MainDir: dir, LanesRoot: root, CommonGitDir: filepath.Join(dir, ".git"), TargetRef: "main"}
	res, err := Sweep(context.Background(), nil, opt)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("sweep: %v %v", err, res.Errors)
	}
	if exists(landed) || !exists(unlanded) {
		t.Fatalf("landed=%v unlanded=%v", exists(landed), exists(unlanded))
	}
	if got := keptReason(res, unlanded); got != "detached unlanded commits" {
		t.Fatalf("keptReason = %q, want detached unlanded commits", got)
	}
	opt.Force = true
	res, err = Sweep(context.Background(), nil, opt)
	if err != nil || exists(unlanded) || len(res.Removed) != 1 {
		t.Fatalf("forced detached sweep: err=%v exists=%v res=%+v", err, exists(unlanded), res)
	}
}

func TestSweepSelfLockAndOtherLivePID(t *testing.T) {
	dir := newRepo(t)
	root := filepath.Join(filepath.Dir(dir), "lanes")
	cleanSelf := addLane(t, dir, root, "self-clean", "lane/self-clean")
	dirtySelf := addLane(t, dir, root, "self-dirty", "lane/self-dirty")
	otherLive := addLane(t, dir, root, "other-live", "lane/other-live")
	selfReason := "lanes:pid=" + strconv.Itoa(os.Getpid()) + ":start=1"
	otherReason := "lanes:pid=" + strconv.Itoa(os.Getppid()) + ":start=1"
	git(t, dir, "worktree", "lock", "--reason", selfReason, cleanSelf)
	git(t, dir, "worktree", "lock", "--reason", selfReason, dirtySelf)
	git(t, dir, "worktree", "lock", "--reason", otherReason, otherLive)
	if err := os.WriteFile(filepath.Join(dirtySelf, "d.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	opt := SweepOptions{MainDir: dir, LanesRoot: root, CommonGitDir: filepath.Join(dir, ".git"),
		TargetRef: "main", CallerPID: os.Getpid()}
	res, err := Sweep(context.Background(), nil, opt)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("sweep: %v %v", err, res.Errors)
	}
	assertSelfLockOutcome(t, dir, cleanSelf, dirtySelf, otherLive, selfReason, otherReason, res)
}

func assertSelfLockOutcome(t *testing.T, dir, cleanSelf, dirtySelf, otherLive, selfReason, otherReason string, res SweepResult) {
	t.Helper()
	if exists(cleanSelf) || !exists(dirtySelf) || !exists(otherLive) {
		t.Fatalf("unexpected survival: clean=%v dirty=%v other=%v", exists(cleanSelf), exists(dirtySelf), exists(otherLive))
	}
	if keptReason(res, dirtySelf) != "dirty" || keptReason(res, otherLive) != "active lock" {
		t.Fatalf("Kept = %+v", res.Kept)
	}
	porcelain := git(t, dir, "worktree", "list", "--porcelain")
	if !strings.Contains(porcelain, "locked "+selfReason) || !strings.Contains(porcelain, "locked "+otherReason) {
		t.Fatalf("kept worktrees were unexpectedly unlocked:\n%s", porcelain)
	}
}

func TestSweepPartialBranchDeleteAndTrashCleanup(t *testing.T) {
	dir := newRepo(t)
	head := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "branch", "b-ok", head)
	git(t, dir, "branch", "b-moved", head)
	trash := filepath.Join(t.TempDir(), "t1")
	if err := os.MkdirAll(trash, 0o755); err != nil {
		t.Fatal(err)
	}
	moved := []trashed{
		{V: verdict{Cand: Candidate{Path: "/p1", Branch: "b-ok", HeadOID: head}, Safe: BranchSafety{Branch: "b-ok", OID: head, Safe: true}}, Trash: trash},
		{V: verdict{Cand: Candidate{Path: "/p2", Branch: "b-moved", HeadOID: strings.Repeat("0", 40)}, Safe: BranchSafety{Branch: "b-moved", OID: strings.Repeat("0", 40), Safe: true}}, Trash: filepath.Join(t.TempDir(), "t2")},
	}
	res := SweepResult{Removed: []RemovedItem{{Path: "/p1", Branch: "b-ok"}, {Path: "/p2", Branch: "b-moved"}}}
	deleteBranches(context.Background(), nil, SweepOptions{MainDir: dir}, moved, &res)
	if !res.Removed[0].BranchDeleted || refExists(dir, "refs/heads/b-ok") {
		t.Fatalf("b-ok should have been deleted despite b-moved CAS miss: %+v", res)
	}
	if res.Removed[1].BranchDeleted || !refExists(dir, "refs/heads/b-moved") || len(res.Errors) != 1 {
		t.Fatalf("b-moved should fail CAS without aborting b-ok: %+v", res)
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	var finRes SweepResult
	finish(cctx, nil, SweepOptions{MainDir: dir, CommonGitDir: filepath.Join(dir, ".git")}, []trashed{{Trash: trash}}, &finRes)
	if exists(trash) {
		t.Fatal("finish leaked .trash directory on canceled context")
	}
}

func TestSweepExcludesResolveAndRechecksBeforeUnlock(t *testing.T) {
	dir := newRepo(t)
	root := filepath.Join(filepath.Dir(dir), "lanes")
	resolveWT := addLane(t, dir, root, ".resolve/lane-x", "lane/resolve-x")
	resumed := addLane(t, dir, root, "resumed", "lane/resumed")
	staleReason := "lanes:pid=999999:start=1"
	git(t, dir, "worktree", "lock", "--reason", staleReason, resumed)

	calls := 0
	opt := SweepOptions{
		MainDir: dir, LanesRoot: root, CommonGitDir: filepath.Join(dir, ".git"), TargetRef: "main",
		IsInUse: func(path string) (string, error) {
			if path != resumed {
				return "", nil
			}
			calls++
			if calls == 1 {
				return "", nil // clean during inspect; resumed before rename
			}
			return "session-1", nil
		},
	}
	res, err := Sweep(context.Background(), nil, opt)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("sweep: %v %v", err, res.Errors)
	}
	if !exists(resolveWT) {
		t.Fatal(".resolve worktree was swept")
	}
	if !exists(resumed) || keptReason(res, resumed) != "in use: session-1" {
		t.Fatalf("resumed lane not kept: exists=%v kept=%+v", exists(resumed), res.Kept)
	}
	if !strings.Contains(git(t, dir, "worktree", "list", "--porcelain"), "locked "+staleReason) {
		t.Fatal("re-check kept lane was unlocked prematurely")
	}
}

// KeepFresh keeps a lane with no commit of its own and still removes one whose own commit has landed.
func TestSweepKeepFreshKeepsOnlyLanesAtTheirBase(t *testing.T) {
	dir := newRepo(t)
	root := filepath.Join(filepath.Dir(dir), "lanes")
	fresh := addLane(t, dir, root, "fresh", "lane/fresh")
	done := addLane(t, dir, root, "done", "lane/done")
	base := strings.TrimSpace(git(t, dir, "rev-parse", "main"))
	for _, l := range []string{fresh, done} {
		git(t, l, "update-ref", "refs/worktree/lane/base", base)
	}
	if err := os.WriteFile(filepath.Join(done, "work.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, done, "add", "work.txt")
	git(t, done, "commit", "-m", "work")
	git(t, dir, "merge", "--ff-only", "lane/done")
	opt := SweepOptions{MainDir: dir, LanesRoot: root, CommonGitDir: filepath.Join(dir, ".git"),
		TargetRef: "main", DeleteBranches: true, KeepFresh: true}

	res, err := Sweep(context.Background(), nil, opt)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("keep-fresh sweep: %v %v", err, res.Errors)
	}
	if !exists(fresh) || exists(done) || len(res.Kept) != 1 || res.Kept[0].Reason != "fresh" {
		t.Fatalf("fresh kept %v, landed kept %v, Kept = %+v; want only the lane at its base kept as fresh", exists(fresh), exists(done), res.Kept)
	}
	opt.KeepFresh = false
	if _, err := Sweep(context.Background(), nil, opt); err != nil || exists(fresh) {
		t.Fatalf("plain sweep: err %v, fresh lane still there %v; want it removed", err, exists(fresh))
	}
}

func TestCheckLockReusedPID(t *testing.T) {
	pid := os.Getppid()
	live, err := proc.StartTime(pid)
	if err != nil {
		t.Skip("no process start time on this OS:", err)
	}
	for name, tc := range map[string]struct{ reason, keep string }{
		"same start":   {lane.FormatLockReason(pid, 1, live, ""), "active lock"},
		"other start":  {lane.FormatLockReason(pid, 1, live+"x", ""), ""},
		"no token":     {lane.FormatLockReason(pid, 1, "", ""), "active lock"},
		"broken token": {"lanes:pid=" + strconv.Itoa(pid) + ":start=1:pst=zz", "active lock"},
	} {
		if keep, _ := checkLock(SweepOptions{}, Candidate{Locked: true, LockReason: tc.reason}); keep != tc.keep {
			t.Errorf("%s: keep = %q, want %q", name, keep, tc.keep)
		}
	}
}
