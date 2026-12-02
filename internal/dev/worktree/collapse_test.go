package worktree

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// collapseLaneFixture creates lane name and commits each file, body pair as its own commit.
func collapseLaneFixture(t *testing.T, repo *Repo, name string, pairs ...string) string {
	t.Helper()
	wt := testCreateWorktree(t, repo, name, "")
	for i := 0; i < len(pairs); i += 2 {
		hosttest.WriteRel(t, wt, pairs[i], pairs[i+1])
		gitRun(t, wt, "add", pairs[i])
		gitRun(t, wt, "commit", "-q", "-m", "feat: "+name+" "+pairs[i])
	}
	return wt
}

// branchExists reports whether main's repository has a loose or packed refs/heads/<branch>.
func branchExists(main, branch string) bool {
	gitDir, err := gitDirFromPath(main)
	return err == nil && refSHA(commonDirOf(gitDir), "refs/heads/"+branch) != ""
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
	afterCollapsePick = func(collapseLane) { gitRun(t, lane, "commit", "--allow-empty", "-m", "chore: late") }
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
	gitRun(t, col, "revert", "--no-edit", "HEAD")
	out := collapseOne(t, repo, false, "dup")
	if !strings.Contains(out, "collapsed dup (0 of 1 commits); kept: content differs from the collector (a.txt)\n") || !branchExists(repo.Main, "worktree-dup") {
		t.Fatalf("output: %s", out)
	}
}

func TestCollapseKeepsALaneWhoseMergeResolutionIsNotInTheCollector(t *testing.T) {
	repo := testRepo(t)
	lane := collapseLaneFixture(t, repo, "m")
	gitRun(t, lane, "checkout", "-q", "-b", "side")
	hosttest.WriteRel(t, lane, "s.txt", "s")
	gitRun(t, lane, "add", "s.txt")
	gitRun(t, lane, "commit", "-m", "feat: side")
	gitRun(t, lane, "checkout", "-q", "worktree-m")
	hosttest.WriteRel(t, lane, "m.txt", "m")
	gitRun(t, lane, "add", "m.txt")
	gitRun(t, lane, "commit", "-m", "feat: m")
	gitRun(t, lane, "merge", "--no-ff", "--no-commit", "side")
	hosttest.WriteRel(t, lane, "evil.txt", "only in the merge")
	gitRun(t, lane, "add", "evil.txt")
	gitRun(t, lane, "commit", "-m", "merge side")
	out := collapseOne(t, repo, false, "m")
	if !strings.Contains(out, "kept: content differs from the collector (evil.txt)\n") || !branchExists(repo.Main, "worktree-m") {
		t.Fatalf("output: %s", out)
	}
}
