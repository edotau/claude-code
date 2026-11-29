package worktree

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

const headTestGoMod = "module example.com/m\n\ngo 1.22\n"

// headTestLane puts a go.mod on main and gives lane a one package of its own, rebased on that head.
func headTestLane(t *testing.T) (repo *Repo, main, wt string) {
	t.Helper()
	repo, main, wt = laneLandFixture(t)
	landFixtureWrite(t, main, "go.mod", headTestGoMod, "mod")
	landFixtureRun(t, wt, "reset", "--hard", headOf(main))
	rewireWorktree(t, main, wt, "a", "session-a", headOf(main))
	landFixtureWrite(t, wt, "internal/foo/foo.go", "package foo\n", "feat: foo")
	return repo, main, wt
}

// A land runs one go test in a detached checkout of the landed head; a failure keeps the land and names the repairs.
func TestLandHeadTest(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{{"passes", false}, {"fails", true}} {
		t.Run(tc.name, func(t *testing.T) {
			repo, main, wt := headTestLane(t)
			fake := hosttest.NewFakeGo(t, main, headOf(main), tc.fail)
			laneHead := headOf(wt)
			var out bytes.Buffer
			req := laneRequest("a", &out)
			req.NoVerify = false
			outcome, err := Land(t.Context(), repo, req)
			if err != nil {
				t.Fatalf("land: %v\n%s", err, out.String())
			}
			if got := headOf(main); got != laneHead {
				t.Fatalf("main HEAD %s, want the lane head %s (a head test never rolls back)", got, laneHead)
			}
			requireOneHeadCall(t, fake, "test ./internal/foo", main, laneHead)
			requireHeadOutcome(t, outcome.HeadTest, out.String(), tc.fail)
		})
	}
}

// The head test follows the landed commit's go.mod: deleting go.mod only in the live tree does not skip it.
func TestLandHeadTestIgnoresLiveGoModDeletion(t *testing.T) {
	repo, main, _ := headTestLane(t)
	fake := hosttest.NewFakeGo(t, main, headOf(main), false)
	if err := os.Remove(filepath.Join(main, "go.mod")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	if _, err := Land(t.Context(), repo, req); err != nil {
		t.Fatalf("land: %v\n%s", err, out.String())
	}
	requireOneHeadCall(t, fake, "test ./internal/foo", main, headOf(main))
}

// A head test that cannot find its scope says why and how to run it by hand.
func TestLandHeadTestScopeFailureIsPrinted(t *testing.T) {
	repo, main, _ := headTestLane(t)
	hosttest.NewFakeGo(t, main, headOf(main), false)
	original, moved := runGit, false
	t.Cleanup(func() { runGit = original })
	runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		if slices.Contains(args, "update-ref") {
			moved = true
		}
		if moved && slices.Contains(args, "--name-only") && slices.ContainsFunc(args, func(a string) bool { return strings.HasSuffix(a, "...HEAD") }) {
			return nil, errors.New("scope probe broke")
		}
		return original(ctx, dir, env, args...)
	}
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	outcome, err := Land(t.Context(), repo, req)
	if err != nil || outcome == nil || outcome.HeadTest == nil || outcome.HeadTest.Err == nil {
		t.Fatalf("land = %+v, %v; want a landed outcome with a failed head test\n%s", outcome, err, out.String())
	}
	requireContains(t, "output", out.String(), "head test: not run", "scope probe broke", "go test ./...")
}

// A go.mod change cannot be scoped: the lane gate runs the full suite, and a failing package blocks the land.
func TestLandGoModChangeRunsFullGate(t *testing.T) {
	repo, main, wt := headTestLane(t)
	landFixtureWrite(t, wt, "internal/foo/foo_test.go",
		"package foo\n\nimport \"testing\"\n\nfunc TestFails(t *testing.T) { t.Fatal(\"red\") }\n", "test: red")
	landFixtureWrite(t, wt, "go.mod", headTestGoMod+"\n// bump\n", "mod: touch")
	before := headOf(main)
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	if _, err := Land(t.Context(), repo, req); err == nil || headOf(main) != before {
		t.Fatalf("land = %v, head %s want a refusal and %s\n%s", err, headOf(main), before, out.String())
	} else if errors.Is(err, ErrRebaseConflict) {
		t.Fatalf("unexpected conflict: %v", err)
	}
}

// requireOneHeadCall wants a single head test with args, run in a detached checkout of head that is not the live tree.
func requireOneHeadCall(t *testing.T, fake *hosttest.FakeGo, args, main, head string) {
	t.Helper()
	calls := fake.HeadCalls()
	if len(calls) != 1 || calls[0].Args != args {
		t.Fatalf("head test calls %+v, want one `go %s`", calls, args)
	}
	cwd := canonDir(t, calls[0].Cwd)
	if cwd == canonDir(t, main) || exec.Command("git", "-C", cwd, "symbolic-ref", "-q", "HEAD").Run() == nil || headOf(cwd) != head {
		t.Fatalf("head test ran in %s, want a detached checkout of %s, not the live tree %s", cwd, head, main)
	}
}

// requireHeadOutcome checks the head test result and the lines a pass or a failure prints.
func requireHeadOutcome(t *testing.T, ht *HeadTestResult, out string, fail bool) {
	t.Helper()
	if ht == nil {
		t.Fatalf("no head test result\n%s", out)
	}
	if !fail {
		requireContains(t, "output", out, "head test: go test ./internal/foo", "head test: passed")
		if ht.Err != nil || len(ht.Failed) != 0 {
			t.Fatalf("head test = %+v, want a pass", ht)
		}
		return
	}
	if ht.Err == nil || strings.Join(ht.Failed, " ") != "example.com/m/internal/foo" {
		t.Fatalf("head test = %+v, want a failure naming example.com/m/internal/foo", ht)
	}
	requireContains(t, "output", out, "head test: FAILED example.com/m/internal/foo", "the land stays",
		"edit and commit at the head", "claude-code worktree create fix-a", "claude-code worktree land fix-a")
}

func canonDir(t *testing.T, dir string) string {
	t.Helper()
	abs, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// A drain lands both lanes, then runs exactly one go test over the union of their packages.
func TestDrainRunsOneHeadTestOverBothLanes(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{{"passes", false}, {"fails", true}} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, req := drainFixture(t, "b.md") // a non-Go, non-doc file would force the full suite
			landFixtureWrite(t, repo.Main, "go.mod", headTestGoMod, "mod")
			landFixtureWrite(t, laneDir(t, repo, "a"), "internal/pa/pa.go", "package pa\n", "feat: pa")
			landFixtureWrite(t, laneDir(t, repo, "b"), "internal/pb/pb.go", "package pb\n", "feat: pb")
			fake := hosttest.NewFakeGo(t, repo.Main, headOf(repo.Main), tc.fail)
			req.NoVerify, req.Verify = false, ""
			res, ht, err := DrainQueue(t.Context(), repo, req)
			if err != nil || len(res) != 2 || !res[0].Landed || !res[1].Landed {
				t.Fatalf("results %+v err %v", res, err)
			}
			requireOneHeadCall(t, fake, "test ./internal/pa ./internal/pb", repo.Main, headOf(repo.Main))
			if ht == nil || ht.Cmd != "go test ./internal/pa ./internal/pb" || (ht.Err != nil) != tc.fail {
				t.Fatalf("head test = %+v, want that command and failure=%v", ht, tc.fail)
			}
			requireFileContent(t, filepath.Join(repo.Main, "b.md"), "B\n") // a failed head test leaves both lanes landed
		})
	}
}
