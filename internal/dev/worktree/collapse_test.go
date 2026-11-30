package worktree

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var collapseOneTmpl struct {
	once     sync.Once
	main, wt string
	base     string
}

// collapseLaneFixture creates lane name and commits each file, body pair as its own commit.
func collapseLaneFixture(t *testing.T, repo *Repo, name string, pairs ...string) string {
	t.Helper()
	wt := filepath.Join(repo.Root, name)
	if name == "one" && len(pairs) == 2 && pairs[0] == "a.txt" && pairs[1] == "a" {
		root := ensureFixtureRoot(t)
		collapseOneTmpl.once.Do(func() {
			collapseOneTmpl.main = filepath.Join(root, "collapse-repo")
			gitRepoOnce.Do(func() { copyFixtureTree(t, gitRepo(t), filepath.Join(root, "gitrepo")) })
			copyFixtureTree(t, filepath.Join(root, "gitrepo"), collapseOneTmpl.main)
			collapseOneTmpl.base = headOf(collapseOneTmpl.main)
			collapseOneTmpl.wt = filepath.Join(root, "collapse-wt", "one")
			commitIn(t, collapseOneTmpl.main, "worktree", "add", "-q", "-b", "worktree-one", collapseOneTmpl.wt, "HEAD")
			writeLane(t, collapseOneTmpl.wt, "a.txt", "a")
			commitIn(t, collapseOneTmpl.wt, "add", "a.txt")
			commitIn(t, collapseOneTmpl.wt, "commit", "-q", "-m", "feat: one a.txt")
		})
		_ = os.RemoveAll(repo.Main)
		copyWorktreeAs(t, collapseOneTmpl.main, collapseOneTmpl.wt, repo.Main, wt, "one", "one", "", collapseOneTmpl.base)
		return wt
	}
	base := headOf(repo.Main)
	commitIn(t, repo.Main, "worktree", "add", "-q", "-b", "worktree-"+name, wt, "HEAD")
	rewireWorktree(t, repo.Main, wt, name, "", base)
	for i := 0; i < len(pairs); i += 2 {
		writeLane(t, wt, pairs[i], pairs[i+1])
		commitIn(t, wt, "add", pairs[i])
		commitIn(t, wt, "commit", "-q", "-m", "feat: "+name+" "+pairs[i])
	}
	return wt
}

func TestCollapseLanes(t *testing.T) {
	repo := testRepo(t)
	lane := func(name string, pairs ...string) string { return collapseLaneFixture(t, repo, name, pairs...) }
	lane("one", "a.txt", "a")
	lane("two", "b.txt", "b")
	// three's first commit picks clean and its second conflicts: the drop must undo both
	lane("three", "e.txt", "e", "a.txt", "conflict")
	run := func(lanes ...string) (string, error) {
		var out bytes.Buffer
		err := Collapse(context.Background(), repo, CollapseRequest{Collector: "col", Lanes: lanes, Out: &out})
		return out.String(), err
	}
	out, err := run("one", "two")
	if err != nil || !strings.Contains(out, "collapsed two (1 commits); removed") || !strings.Contains(out, "collector col: 2 lanes") {
		t.Fatalf("collapse: %v\n%s", err, out)
	}
	col, _ := resolveWorktreeBounded(repo, "col")
	good := headOf(col)
	for _, f := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(col, f)); err != nil {
			t.Fatalf("collector lacks %s", f)
		}
	}
	lane("four", "c.txt", "c")
	out, err = run("three", "four")
	if !errors.Is(err, ErrCollapseStopped) || !strings.Contains(err.Error(), "three") || !strings.Contains(err.Error(), "a.txt") ||
		!strings.Contains(out, "dropped three") || !strings.Contains(out, "collapsed four (1 commits); removed") || headOf(col) == good {
		t.Fatalf("a conflict must drop its lane and still pick the next: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(col, "e.txt")); err == nil {
		t.Fatal("the dropped lane's first commit stayed in the collector")
	}
	dirty := lane("dirty", "d.txt", "d")
	if err := os.WriteFile(filepath.Join(dirty, "d.txt"), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err = run("dirty"); err != nil {
		t.Fatalf("a lane with uncommitted edits still collapses its commits: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dirty, "d.txt")); string(got) != "edited" {
		t.Fatalf("the lane's uncommitted edit = %q; want it kept on disk", got)
	}
}

func collapseOne(t *testing.T, repo *Repo, dry bool, lanes ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := Collapse(t.Context(), repo, CollapseRequest{Collector: "col", Lanes: lanes, DryRun: dry, Out: &out}); err != nil {
		t.Fatalf("collapse: %v\n%s", err, out.String())
	}
	return out.String()
}

func TestCollapseRemovesTheConvergedLane(t *testing.T) {
	repo := testRepo(t)
	lane := collapseLaneFixture(t, repo, "one", "a.txt", "a")
	out := collapseOne(t, repo, false, "one")
	col, _ := resolveWorktreeBounded(repo, "col")
	if !strings.Contains(out, "collapsed one (1 commits); removed\n") {
		t.Fatalf("output: %s", out)
	}
	if _, err := os.Stat(filepath.Join(col, "a.txt")); err != nil {
		t.Fatal("the lane's commit must be in the collector")
	}
	if _, err := os.Stat(lane); err == nil || branchExists(repo.Main, "worktree-one") {
		t.Fatal("the lane's directory and branch must be gone")
	}
}

func TestCollapseKeepsALaneWithAnUntrackedFile(t *testing.T) {
	repo := testRepo(t)
	lane := collapseLaneFixture(t, repo, "one", "a.txt", "a")
	if err := os.WriteFile(filepath.Join(lane, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := collapseOne(t, repo, false, "one")
	if !strings.Contains(out, "collapsed one (1 commits); kept: uncommitted or untracked files\n") {
		t.Fatalf("output: %s", out)
	}
	if _, err := os.Stat(filepath.Join(lane, "notes.txt")); err != nil || !branchExists(repo.Main, "worktree-one") {
		t.Fatal("the lane and its file must stay")
	}
}

func TestCollapseKeepsALaneWhoseHeadMovedAfterThePick(t *testing.T) {
	repo := testRepo(t)
	lane := collapseLaneFixture(t, repo, "one", "a.txt", "a")
	afterCollapsePick = func(collapseLane) { commitIn(t, lane, "commit", "--allow-empty", "-m", "chore: late") }
	t.Cleanup(func() { afterCollapsePick = func(collapseLane) {} })
	out := collapseOne(t, repo, false, "one")
	if !strings.Contains(out, "collapsed one (1 commits); kept: head moved after the pick\n") || !branchExists(repo.Main, "worktree-one") {
		t.Fatalf("output: %s", out)
	}
}

func TestCollapseNeverRemovesAConflictingLane(t *testing.T) {
	repo := testRepo(t)
	collapseLaneFixture(t, repo, "one", "a.txt", "a")
	collapseLaneFixture(t, repo, "two", "a.txt", "conflict")
	collapseOne(t, repo, false, "one")
	var out bytes.Buffer
	err := Collapse(t.Context(), repo, CollapseRequest{Collector: "col", Lanes: []string{"two"}, Out: &out})
	if !errors.Is(err, ErrCollapseStopped) || !strings.Contains(out.String(), "dropped two: conflict in a.txt") || !branchExists(repo.Main, "worktree-two") {
		t.Fatalf("a conflicting lane must be dropped and kept: %v\n%s", err, out.String())
	}
}

func TestCollapseKeepsALaneWhoseEquivalentPatchWasRevertedInTheCollector(t *testing.T) {
	repo := testRepo(t)
	collapseLaneFixture(t, repo, "one", "a.txt", "a")
	collapseLaneFixture(t, repo, "dup", "a.txt", "a") // the same patch as one's
	collapseOne(t, repo, false, "one")
	col, _ := resolveWorktreeBounded(repo, "col")
	commitIn(t, col, "revert", "--no-edit", "HEAD")
	out := collapseOne(t, repo, false, "dup")
	if !strings.Contains(out, "collapsed dup (0 of 1 commits); kept: content differs from the collector (a.txt)\n") || !branchExists(repo.Main, "worktree-dup") {
		t.Fatalf("output: %s", out)
	}
}

func TestCollapseKeepsALaneWithACommitAlreadyInTheCollectorByPatch(t *testing.T) {
	repo := testRepo(t)
	collapseLaneFixture(t, repo, "one", "a.txt", "a")
	collapseLaneFixture(t, repo, "two", "a.txt", "a", "b.txt", "b") // its first commit repeats one's patch
	collapseOne(t, repo, false, "one")
	out := collapseOne(t, repo, false, "two")
	want := "collapsed two (1 of 2 commits); kept: 1 commits were already in the collector or are merges\n"
	if !strings.Contains(out, want) || !branchExists(repo.Main, "worktree-two") {
		t.Fatalf("output: %s", out)
	}
}

func TestCollapseKeepsALaneWhoseMergeResolutionIsNotInTheCollector(t *testing.T) {
	repo := testRepo(t)
	lane := collapseLaneFixture(t, repo, "m")
	commitIn(t, lane, "checkout", "-q", "-b", "side")
	writeLane(t, lane, "s.txt", "s")
	commitIn(t, lane, "add", "s.txt")
	commitIn(t, lane, "commit", "-m", "feat: side")
	commitIn(t, lane, "checkout", "-q", "worktree-m")
	writeLane(t, lane, "m.txt", "m")
	commitIn(t, lane, "add", "m.txt")
	commitIn(t, lane, "commit", "-m", "feat: m")
	commitIn(t, lane, "merge", "--no-ff", "--no-commit", "side")
	writeLane(t, lane, "evil.txt", "only in the merge")
	commitIn(t, lane, "add", "evil.txt")
	commitIn(t, lane, "commit", "-m", "merge side")
	out := collapseOne(t, repo, false, "m")
	if !strings.Contains(out, "kept: content differs from the collector (evil.txt)\n") || !branchExists(repo.Main, "worktree-m") {
		t.Fatalf("output: %s", out)
	}
}

func writeLane(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCollapseDryRunRemovesNothing(t *testing.T) {
	repo := testRepo(t)
	lane := collapseLaneFixture(t, repo, "one", "a.txt", "a")
	out := collapseOne(t, repo, true, "one")
	if !strings.Contains(out, "would remove one\n") {
		t.Fatalf("output: %s", out)
	}
	if _, err := os.Stat(lane); err != nil || !branchExists(repo.Main, "worktree-one") {
		t.Fatal("a dry run must remove nothing")
	}
}

func TestCollapseLandDryRunAndNamedGuard(t *testing.T) {
	repo := testRepo(t)
	collapseLaneFixture(t, repo, "one", "a.txt", "a")
	var out bytes.Buffer
	_, err := CollapseLand(t.Context(), repo, CollapseRequest{Collector: "col", Lanes: []string{"one"}, DryRun: true, Review: true, Land: true, Out: &out}, LandRequest{Out: &out})
	if err != nil || !strings.Contains(out.String(), "would review collector col") || !strings.Contains(out.String(), "would land collector col") {
		t.Fatalf("dry run err=%v out=%s", err, out.String())
	}
}

func TestCollapsePickKeptLaneRecordsCollector(t *testing.T) {
	repo, _, req := drainFixture(t, "b.txt")
	lane := laneDir(t, repo, "a")
	o, err := CollapsePick(t.Context(), repo, CollapseRequest{
		Collector: "col", Lanes: []string{"a"}, Keep: true, Out: req.Out,
	})
	if err != nil || len(o.Picked) != 1 {
		t.Fatalf("pick = %+v, %v", o, err)
	}
	if !ledgerRecordsHead(repo.Main, "a", headOf(lane)) {
		t.Fatal("kept lane's ledger must record the collapsed head for clean")
	}
}

func TestCollapseContentUsesPrePickBase(t *testing.T) {
	repo := testRepo(t)
	base := headOf(repo.Main)
	lane := collapseLaneFixture(t, repo, "one", "a.txt", "a")
	head := headOf(lane)
	commitIn(t, repo.Main, "merge", "--ff-only", "worktree-one")
	commitIn(t, repo.Main, "revert", "--no-edit", "HEAD")
	p := pickPoint{head: head, base: base, n: 1, m: 1}
	if why := notConverged(t.Context(), repo.Main, p); why != "content differs from the collector (a.txt)" {
		t.Fatalf("convergence = %q, want reverted path even when lane is an ancestor", why)
	}
}
