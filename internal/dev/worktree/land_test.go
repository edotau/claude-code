package worktree

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

func TestIntegrateTargetRebaseFailureStopsBeforePromote(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "g.txt", "feature file\n", "feature adds g")
	landFixtureWrite(t, main, "h.txt", "main file\n", "main adds h")
	mainBefore, wtBefore := headOf(main), headOf(wt)
	plan, err := Preflight(t.Context(), repo, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	original := runGit
	t.Cleanup(func() { runGit = original })
	runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		if slices.Contains(args, "rebase") {
			return nil, errors.New("pre-rebase rejected")
		}
		return original(ctx, dir, env, args...)
	}
	if _, err := integrateTarget(t.Context(), plan); err == nil {
		t.Fatal("want rejected rebase")
	}
	if headOf(wt) != wtBefore || headOf(main) != mainBefore {
		t.Fatal("refs moved after rejected rebase")
	}
}

func TestPromoteFastForwardsSkipsSimulation(t *testing.T) {
	landFixtureLockEnv(t)
	repo, main, wt := preflightFixtureSetup(t)
	landFixtureWrite(t, wt, "g.txt", "feature\n", "feature advances")
	ctx := context.Background()
	plan, err := Preflight(ctx, repo, "feature", "")
	if err != nil {
		t.Fatal(err)
	}
	integrated, err := integrateTarget(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(t.TempDir(), "git.trace")
	t.Setenv("GIT_TRACE", trace)
	result, err := promoteOnly(ctx, repo, plan)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if result.AfterOID != integrated.AfterOID || headOf(main) != result.AfterOID {
		t.Fatalf("promotion = %+v, HEAD = %s, want the lane head %s", result, headOf(main), result.AfterOID)
	}
	landFixtureAssertMainUntouched(t, main, result.AfterOID)
	requireFileContent(t, filepath.Join(main, "g.txt"), "feature\n")
	data, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	requireContains(t, "promotion trace", string(data), "merge-base --is-ancestor")
	if strings.Contains(string(data), "merge-tree") || strings.Contains(string(data), "--ff-only") {
		t.Fatalf("proven fast-forward unnecessarily simulated a merge:\n%s", data)
	}
}

// Main advancing between integrateTarget and promote must stop promote with a retry hint, never a real merge.
func TestPromoteTargetMovedBetweenIntegrateAndPromote(t *testing.T) {
	landFixtureLockEnv(t)
	repo, main, wt := preflightFixtureSetup(t)
	landFixtureWrite(t, wt, "g.txt", "feature file\n", "feature adds g")

	plan, err := Preflight(context.Background(), repo, "feature", "")
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if len(plan.Issues) != 0 {
		t.Fatalf("Issues = %v, want none", plan.Issues)
	}
	if _, err := integrateTarget(context.Background(), plan); err != nil {
		t.Fatalf("integrateTarget: %v", err)
	}

	// Another actor advances main directly, after the plan pinned its OID.
	landFixtureWrite(t, main, "h.txt", "moved on\n", "main moves on")
	movedTo := headOf(main)

	result, err := promoteOnly(context.Background(), repo, plan)
	if err == nil {
		t.Fatal("promote: want error when the target moved since integration")
	}
	if result == nil || result.ResumeHint == "" {
		t.Fatalf("result = %+v, want a populated ResumeHint", result)
	}
	if headOf(main) != movedTo {
		t.Fatalf("main HEAD = %s, want untouched at %s", headOf(main), movedTo)
	}
}

// A main commit that is not an ancestor of the re-pinned worktree HEAD must make promote refuse rather than merge.
func TestPromoteNotAncestorAfterTargetDiverges(t *testing.T) {
	landFixtureLockEnv(t)
	repo, main, wt := preflightFixtureSetup(t)
	landFixtureWrite(t, wt, "g.txt", "feature file\n", "feature adds g")

	plan, err := Preflight(context.Background(), repo, "feature", "")
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if _, err := integrateTarget(context.Background(), plan); err != nil {
		t.Fatalf("integrateTarget: %v", err)
	}

	// main advances past plan.TargetOID with a commit the integrated worktree HEAD never saw.
	landFixtureWrite(t, main, "f.txt", "main diverges\n", "main diverges")

	result, err := promoteOnly(context.Background(), repo, plan)
	if err == nil {
		t.Fatal("promote: want error — target moved, so promotion must stop regardless of ancestry")
	}
	if result == nil || result.ResumeHint == "" {
		t.Fatalf("result = %+v, want a populated ResumeHint", result)
	}
}

// Regression: a commit landing after integrateTarget must never be promoted; only the pinned OID lands.
func TestPromoteRefusesCommitLandedAfterIntegrate(t *testing.T) {
	landFixtureLockEnv(t)
	repo, main, wt := preflightFixtureSetup(t)
	landFixtureWrite(t, wt, "g.txt", "feature file\n", "feature adds g")

	plan, err := Preflight(context.Background(), repo, "feature", "")
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	integrated, err := integrateTarget(context.Background(), plan)
	if err != nil {
		t.Fatalf("integrateTarget: %v", err)
	}
	if plan.IntegratedOID != integrated.AfterOID {
		t.Fatalf("plan.IntegratedOID = %q, want it pinned to %q", plan.IntegratedOID, integrated.AfterOID)
	}

	// An unreviewed commit lands in the worktree after integration, before promote ever runs.
	landFixtureWrite(t, wt, "unreviewed.txt", "slipped in after review\n", "unreviewed commit after integrate")
	unreviewed := headOf(wt)

	result, promoteErr := promoteOnly(context.Background(), repo, plan)
	if promoteErr == nil {
		t.Fatal("promote: want an error — the worktree moved past the verified integration since integrateTarget ran")
	}
	if result == nil || result.ResumeHint == "" {
		t.Fatalf("result = %+v, want a populated ResumeHint", result)
	}
	if _, err := os.Stat(filepath.Join(main, "unreviewed.txt")); err == nil || headOf(main) == unreviewed {
		t.Fatal("main received a commit that was never part of the reviewed integration")
	}
}

func TestPromoteLockHeldRefusesConcurrentLand(t *testing.T) {
	landFixtureLockEnv(t)
	repo, _, wt := preflightFixtureSetup(t)
	landFixtureWrite(t, wt, "g.txt", "feature file\n", "feature adds g")

	plan, err := Preflight(context.Background(), repo, "feature", "")
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if _, err := integrateTarget(context.Background(), plan); err != nil {
		t.Fatalf("integrateTarget: %v", err)
	}

	origWait := landLockWait
	t.Cleanup(func() { landLockWait = origWait })
	landLockWait = 100 * time.Millisecond
	release := make(chan struct{})
	held := make(chan struct{})
	go func() {
		_ = acquire(2*time.Second, nil, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	defer close(release)

	_, err = promoteOnly(context.Background(), repo, plan)
	if err == nil {
		t.Fatal("promote: want error while another holder has the land lock")
	}
	if err != errLandBusy {
		t.Fatalf("err = %v, want errLandBusy", err)
	}
}

// A plan tolerates untracked tool residue, and integrate and promote carry on past it.
func TestIntegrateAndPromoteToleratePostResolutionResidue(t *testing.T) {
	landFixtureLockEnv(t)
	repo, main, wt := preflightFixtureSetup(t)
	landFixtureWrite(t, wt, "g.txt", "feature only\n", "feature advances")
	if err := os.MkdirAll(filepath.Join(wt, ".impeccable"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".impeccable", "hook.cache.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	plan, err := Preflight(ctx, repo, "feature", "")
	if err != nil || len(plan.Issues) != 0 {
		t.Fatalf("Preflight: issues=%v err=%v", plan.Issues, err)
	}
	if _, err := integrateTarget(ctx, plan); err != nil {
		t.Fatalf("integrateTarget refused residue: %v", err)
	}
	if _, err := promoteOnly(ctx, repo, plan); err != nil {
		t.Fatalf("promote refused residue: %v", err)
	}
	requireFileContent(t, filepath.Join(main, "g.txt"), "feature only\n")
}

// dirtyLandCases are a lane change landing on an uncommitted live edit: no overlap, a clean merge, a conflict.
var dirtyLandCases = []struct {
	name, laneFile, laneBody, liveBody string
	want                               []string
	conflict                           bool
}{
	{"other file", "b.txt", "feature\n", "mine\n", []string{"mine\n"}, false},
	{"disjoint hunks merge", "f.txt", "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nTEN\n",
		"ONE\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n", []string{"ONE\n", "TEN\n"}, false},
	{"same lines keep both with markers", "f.txt", "LANE\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n",
		"LIVE\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n", []string{"<<<<<<<", "LIVE\n", "LANE\n", ">>>>>>>"}, true},
}

func TestLandDirtyTargetMergesBothSides(t *testing.T) {
	const base = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n"
	for _, tc := range dirtyLandCases {
		t.Run(tc.name, func(t *testing.T) {
			landFixtureLockEnv(t)
			repo, main, wt := preflightFixtureSetup(t)
			landFixtureWrite(t, main, "f.txt", base, "main grows f")
			landFixtureRun(t, wt, "merge", "-q", "--ff-only", headOf(main))
			landFixtureWrite(t, wt, tc.laneFile, tc.laneBody, "feature edits")
			before := headOf(main)
			writeLiveFile(t, main, "f.txt", tc.liveBody)
			var out bytes.Buffer
			outcome, err := Land(context.Background(), repo, LandRequest{
				Name: "feature", Verify: "true", NoClean: true, Out: &out, Err: io.Discard, ShowPlan: func(*LandPlan) {},
			})
			if err != nil || outcome == nil || outcome.Blocked {
				t.Fatalf("Land = %+v, %v; want it landed", outcome, err)
			}
			if headOf(main) == before || headOf(main) != headOf(wt) {
				t.Fatalf("main HEAD = %s, want the lane head %s past %s", headOf(main), headOf(wt), before)
			}
			requireDirtyLandFiles(t, main, tc.laneFile, tc.laneBody, tc.want)
			if marked := strings.Contains(out.String(), "conflict markers left in"); marked != tc.conflict {
				t.Errorf("output %q: conflict note = %v, want %v", out.String(), marked, tc.conflict)
			}
		})
	}
}

func TestPromoteMergesIntoDirtyTargetAfterPlan(t *testing.T) {
	landFixtureLockEnv(t)
	repo, main, wt := preflightFixtureSetup(t)
	landFixtureWrite(t, wt, "a.txt", "feature\n", "feature adds a")
	ctx := context.Background()
	plan, err := Preflight(ctx, repo, "feature", "")
	if err != nil || len(plan.Issues) != 0 {
		t.Fatalf("Preflight = %+v, %v", plan, err)
	}
	if _, err := integrateTarget(ctx, plan); err != nil {
		t.Fatal(err)
	}
	writeLiveFile(t, main, "a.txt", "uncommitted\n")
	res, err := promoteOnly(ctx, repo, plan)
	if err != nil || len(res.Conflicted) != 1 || res.Conflicted[0] != "a.txt" {
		t.Fatalf("promote = %+v, %v; want a.txt left with conflict markers", res, err)
	}
	got, _ := os.ReadFile(filepath.Join(main, "a.txt"))
	if !strings.Contains(string(got), "uncommitted\n") || !strings.Contains(string(got), "feature\n") || headOf(main) != plan.IntegratedOID {
		t.Fatalf("a.txt = %q, head %s; want both sides kept at the lane head", got, headOf(main))
	}
}

func writeLiveFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// requireDirtyLandFiles checks f.txt holds every want and, for a lane file other than f.txt, that it landed whole.
func requireDirtyLandFiles(t *testing.T, main, laneFile, laneBody string, want []string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(main, "f.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if laneFile == "b.txt" {
		requireFileContent(t, filepath.Join(main, "b.txt"), laneBody)
	}
	for _, w := range want {
		if !strings.Contains(string(got), w) {
			t.Errorf("f.txt = %q, want it to hold %q", got, w)
		}
	}
}

// requireFileContent fails unless the live tree holds the lane's content uncommitted at path.
func requireFileContent(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v; want %q", path, got, err, want)
	}
}

func landFixtureLockEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
}

func TestAcquireRunsFnAndReleases(t *testing.T) {
	landFixtureLockEnv(t)
	ran := false
	if err := acquire(time.Second, nil, func() error { ran = true; return nil }); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if !ran {
		t.Fatal("fn did not run")
	}
	if err := acquire(time.Nanosecond, nil, func() error { return nil }); err != nil {
		t.Fatalf("second immediate acquire: %v; lock was not released", err)
	}
}

func TestAcquirePropagatesFnError(t *testing.T) {
	landFixtureLockEnv(t)
	sentinel := errFixtureSentinel{}
	err := acquire(time.Second, nil, func() error { return sentinel })
	if err != sentinel {
		t.Fatalf("err = %v, want the sentinel fn error", err)
	}
}

type errFixtureSentinel struct{}

func (errFixtureSentinel) Error() string { return "fixture sentinel error" }

func TestAcquireBusyReturnsErrLandBusyWithinWait(t *testing.T) {
	landFixtureLockEnv(t)
	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = acquire(2*time.Second, nil, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	defer close(release)

	start := time.Now()
	wait := 100 * time.Millisecond
	err := acquire(wait, nil, func() error {
		t.Fatal("fn must not run while another holder has the lock")
		return nil
	})
	elapsed := time.Since(start)
	if err != errLandBusy {
		t.Fatalf("err = %v, want errLandBusy", err)
	}
	if elapsed < wait {
		t.Fatalf("acquire returned after %v, want it to have waited at least %v", elapsed, wait)
	}
}

func TestAfterLandCleanClosesLedgerOnce(t *testing.T) {
	landFixtureLockEnv(t)
	repo, main, wt := preflightFixtureSetup(t)
	landFixtureWrite(t, wt, "g.txt", "feature\n", "feature advances")
	wantHead := headOf(wt)
	outcome, err := Land(context.Background(), repo, LandRequest{
		Name: "feature", NoVerify: true, Out: io.Discard, Err: io.Discard,
		ShowPlan: func(*LandPlan) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Clean == nil || !outcome.Clean.Removed || outcome.Clean.BranchDeleted {
		t.Fatalf("clean = %+v, want the worktree removed and its branch kept", outcome.Clean)
	}
	text := ledgerFile(t, main, "feature")
	requireContains(t, "closed ledger", text, "- Via: land\n", "- Land: "+wantHead+"\n", "- Branch: kept\n")
	if strings.Count(text, "closed via land") != 1 || strings.Contains(text, "removed via") {
		t.Fatalf("land and cleanup must close the ledger exactly once:\n%s", text)
	}
}

func TestAcquireZeroWaitDefaultsToLandLockWait(t *testing.T) {
	landFixtureLockEnv(t)
	const short = 100 * time.Millisecond
	origWait := landLockWait
	t.Cleanup(func() { landLockWait = origWait })
	landLockWait = short
	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = acquire(time.Second, nil, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	defer close(release)

	start := time.Now()
	err := acquire(0, nil, func() error { return nil })
	elapsed := time.Since(start)
	if err != errLandBusy {
		t.Fatalf("err = %v, want errLandBusy", err)
	}
	// wait<=0 must fall back to the default wait, not return immediately as a zero wait would imply.
	if elapsed < short-20*time.Millisecond {
		t.Fatalf("acquire(0, ...) returned after %v, want it to have used the default wait (%v)", elapsed, short)
	}
}

func laneLandFixture(t *testing.T) (*Repo, string, string) {
	t.Helper()
	repo, main, wt := copyLaneFixture(t, "a", "session-a")
	t.Chdir(main)
	return repo, main, wt
}

func laneRequest(name string, out io.Writer) LandRequest {
	return LandRequest{Name: name, NoVerify: true, Out: out, Err: out,
		ShowPlan: func(*LandPlan) {}, ShowResolved: func(*LandResult) {}}
}

// The gate sees trunk's file only on the rebased tree; main fast-forwards to the lane's commits and stays clean.
func TestLaneLandRebasesGatesAndFastForwardsMain(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "A\n", "feat: a")
	landFixtureWrite(t, main, "trunk.txt", "trunk\n", "trunk moves")
	trunk := headOf(main)
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify, req.Verify = false, "test -f trunk.txt"
	outcome, err := Land(t.Context(), repo, req)
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	requireContains(t, "output", out.String(), "rebased:", "verify: passed (flag)", "landed a:")
	if headOf(main) == trunk || outcome.Clean == nil || !outcome.Clean.Removed {
		t.Fatalf("want main past %s and the lane removed: head %s %+v", trunk, headOf(main), outcome.Clean)
	}
	landFixtureAssertMainUntouched(t, main, headOf(main))
	requireFileContent(t, filepath.Join(main, "f.txt"), "A\n")
}

// A real conflict aborts the rebase: the lane keeps its HEAD and a clean tree, trunk stays, the session hears.
func TestLaneLandConflictAbortsRebase(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	landFixtureWrite(t, main, "f.txt", "trunk\n", "trunk change")
	mainBefore, laneBefore := headOf(main), headOf(wt)
	_, err := Land(t.Context(), repo, laneRequest("a", io.Discard))
	if !errors.Is(err, ErrRebaseConflict) {
		t.Fatalf("want rebase conflict, got %v", err)
	}
	requireContains(t, "conflict", err.Error(), "f.txt", "rebase aborted")
	if op, found, probeErr := inProgressOp(t.Context(), wt, ""); probeErr != nil || found {
		t.Fatalf("lane operation left: %s %v", op, probeErr)
	}
	if dirty, derr := isDirty(t.Context(), wt); derr != nil || dirty || headOf(wt) != laneBefore {
		t.Fatalf("lane changed: dirty=%v head %s want %s (%v)", dirty, headOf(wt), laneBefore, derr)
	}
	landFixtureAssertMainUntouched(t, main, mainBefore)
	notices, err := DrainErr("session-a")
	if err != nil || len(notices) != 1 || notices[0].Kind != "conflict" || !strings.Contains(notices[0].Text, "f.txt") {
		t.Fatalf("lane session notices = %+v %v, want one conflict notice naming f.txt", notices, err)
	}
}

func TestLaneLandDryRunPreservesEveryRef(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	landFixtureWrite(t, main, "trunk.txt", "trunk\n", "trunk change")
	before, err := runGit(t.Context(), main, nil, "show-ref")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := PlanOrResolve(t.Context(), repo, laneRequest("a", &out), true); err != nil {
		t.Fatal(err)
	}
	after, err := runGit(t.Context(), main, nil, "show-ref")
	if err != nil || !bytes.Equal(before, after) || headOf(wt) == headOf(main) {
		t.Fatalf("refs changed: %s -> %s (%v)", before, after, err)
	}
	requireContains(t, "preview", out.String(), "would: rebase", "fast-forward", "remove the lane", "changed files: f.txt")
}

func TestLaneLandDirtyOverlapKeepsBothSides(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	if err := os.WriteFile(filepath.Join(main, "f.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outcome, err := Land(t.Context(), repo, laneRequest("a", io.Discard))
	if err != nil || outcome == nil || outcome.Blocked {
		t.Fatalf("want a land past the dirty path: %+v %v", outcome, err)
	}
	data, err := os.ReadFile(filepath.Join(main, "f.txt"))
	if err != nil || !strings.Contains(string(data), "dirty\n") || !strings.Contains(string(data), "lane\n") {
		t.Fatalf("f.txt = %q %v; want the edit and the lane's line both kept", data, err)
	}
}

// A lane's uncommitted edits and new files are committed before the land and land with it; a dry run only counts them.
func TestLaneLandCommitsLaneDirt(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	if err := os.WriteFile(filepath.Join(wt, "f.txt"), []byte("lane, then more\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "new.txt"), []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := headOf(wt)
	var out bytes.Buffer
	if _, err := PlanOrResolve(t.Context(), repo, laneRequest("a", &out), true); err != nil {
		t.Fatal(err)
	}
	requireContains(t, "dry run", out.String(), "would commit 2 uncommitted lane files")
	if headOf(wt) != before {
		t.Fatal("dry run committed in the lane")
	}
	outcome, err := Land(t.Context(), repo, laneRequest("a", io.Discard))
	if err != nil || outcome == nil || outcome.Blocked {
		t.Fatalf("Land = %+v, %v; want it landed past the lane's dirt", outcome, err)
	}
	requireFileContent(t, filepath.Join(main, "f.txt"), "lane, then more\n")
	requireFileContent(t, filepath.Join(main, "new.txt"), "new\n")
}

// Trunk moving while the gate runs refuses the fast-forward and says re-run; the lane stays.
func TestLaneLandTrunkMovedDuringGateRefuses(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "lane.txt", "lane\n", "lane change")
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify, req.Verify = false, "git -C "+textutil.ShellQuote(main)+" commit -q --allow-empty -m moved"
	_, err := Land(t.Context(), repo, req)
	if err == nil || !strings.Contains(err.Error(), "target moved") || !strings.Contains(out.String(), "re-run worktree land") {
		t.Fatalf("want a target-moved refusal naming re-run: %v\n%s", err, out.String())
	}
	if headOf(main) == headOf(wt) {
		t.Fatal("main received the lane after it moved")
	}
	if _, statErr := os.Stat(wt); statErr != nil {
		t.Fatalf("lane removed after a refused promote: %v", statErr)
	}
}

// --resolve-agent resolves an aborted rebase's conflict in the lane, then the merge lands.
func TestLaneLandResolveAgentResolvesInLane(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	landFixtureWrite(t, main, "f.txt", "trunk\n", "trunk change")
	original := runResolveAgent
	t.Cleanup(func() { runResolveAgent = original })
	calls := 0
	runResolveAgent = func(ctx context.Context, name, prompt, dir string, timeout time.Duration) (askEnvelope, error) {
		calls++
		if name != "codex" || dir != wt || !strings.Contains(prompt, "f.txt") {
			t.Fatalf("dispatch: %s %s %s", name, dir, prompt)
		}
		return askEnvelope{}, os.WriteFile(filepath.Join(wt, "f.txt"), []byte("resolved\n"), 0o600)
	}
	req := laneRequest("a", io.Discard)
	req.ResolveAgent = "codex"
	if _, err := Land(t.Context(), repo, req); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(main, "f.txt"))
	if calls != 1 || err != nil || string(data) != "resolved\n" {
		t.Fatalf("calls %d; main f.txt = %q %v", calls, data, err)
	}
}

func TestLaneLiveCheckNotesLiveProcess(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	old := processesIn
	t.Cleanup(func() { processesIn = old })
	processesIn = func(string) ([]Proc, error) { return []Proc{{PID: 1 << 30, Comm: "sleep"}}, nil }
	var note bytes.Buffer
	if err := laneLiveCheck(t.TempDir(), &note); err != nil || !strings.Contains(note.String(), "landing anyway") {
		t.Fatalf("want a note and no error, got %v %q", err, note.String())
	}
	processesIn = func(string) ([]Proc, error) { return nil, nil }
	if err := laneLiveCheck(t.TempDir(), io.Discard); err != nil {
		t.Fatalf("want nil, got %v", err)
	}
}

func promoteOnly(ctx context.Context, repo *Repo, plan *LandPlan) (*LandResult, error) {
	res, _, err := promoteOrRebase(ctx, repo, plan, nil, false)
	return res, err
}

func TestTestTallySplitWrites(t *testing.T) {
	c := &testTally{w: io.Discard}
	for _, chunk := range []string{"ok  \tex/a\t0.1s\nFA", "IL\tex/b [build failed]\n--- FAIL: TestX\nFAIL\nok  \tex/c\t1s\n", "FAIL\tex/d\t1s"} {
		_, _ = c.Write([]byte(chunk))
	}
	c.flush()
	if want := []string{"ex/b", "ex/d"}; c.passed != 2 || !slices.Equal(c.failed, want) {
		t.Fatalf("passed %d failed %v, want 2 and %v", c.passed, c.failed, want)
	}
}

func TestAcquireNamesHolderWhileWaiting(t *testing.T) {
	landFixtureLockEnv(t)
	t.Setenv(LandWaitEnv, "holder-x")
	orig := landLockSlice
	t.Cleanup(func() { landLockSlice = orig })
	landLockSlice = 30 * time.Millisecond
	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = acquire(2*time.Second, nil, func() error { close(held); <-release; return nil })
	}()
	<-held
	var by string
	err := acquire(150*time.Millisecond, func(_ time.Duration, _, who string) { by = who }, func() error { return nil })
	close(release)
	if err != errLandBusy || by != "holder-x" {
		t.Fatalf("err %v, holder %q, want errLandBusy and holder-x", err, by)
	}
}

// A second land waits in line with a named holder and gives up with the "another land is running" line.
func TestWithLandRunWaitsInLine(t *testing.T) {
	repo, _, _ := laneLandFixture(t)
	oldWait, oldPoll := maxLandWait, pollInterval
	t.Cleanup(func() { maxLandWait, pollInterval = oldWait, oldPoll })
	maxLandWait, pollInterval = 30*time.Millisecond, 5*time.Millisecond

	var out bytes.Buffer
	var waitErr error
	ran, err := paths.TryFileLock(operationLeasePath(repo.Main, landRunName), 0, func() error {
		waitErr = withLandRun(t.Context(), repo, "b", &out, nil, func(time.Duration) error { return nil })
		return nil
	})
	if err != nil || !ran {
		t.Fatalf("hold the lease: ran=%v err=%v", ran, err)
	}
	if waitErr == nil || !strings.Contains(waitErr.Error(), "another land is running") {
		t.Fatalf("want an another-land-is-running error, got %v", waitErr)
	}
	if !strings.Contains(out.String(), "waiting in line") {
		t.Fatalf("want the waiting line, got %q", out.String())
	}
	got := false
	if err := withLandRun(t.Context(), repo, "b", &out, nil, func(time.Duration) error { got = true; return nil }); err != nil || !got {
		t.Fatalf("free lease: ran=%v err=%v", got, err)
	}
}

// A land that meets a held land lock is staged and returns; the drainer starts once the lock is free.
func TestLandStagesWhenLandLockHeld(t *testing.T) {
	repo, _, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "A\n", "feat: a")
	oldWait, oldPoll, oldSpawn := maxLandWait, pollInterval, drainSpawn
	t.Cleanup(func() { maxLandWait, pollInterval, drainSpawn = oldWait, oldPoll, oldSpawn })
	maxLandWait, pollInterval = 30*time.Millisecond, 5*time.Millisecond
	spawns := 0
	drainSpawn = func(string) bool { spawns++; return true }

	var out bytes.Buffer
	req := laneRequest("a", &out)
	var staged *landOutcome
	var stageErr, busyErr error
	ran, err := paths.TryFileLock(operationLeasePath(repo.Main, landRunName), 0, func() error {
		req.Stage = true
		staged, stageErr = Land(t.Context(), repo, req)
		req.Stage = false
		_, busyErr = Land(t.Context(), repo, req)
		return nil
	})
	if err != nil || !ran {
		t.Fatalf("hold the lease: ran=%v err=%v", ran, err)
	}
	if stageErr != nil {
		t.Fatalf("Stage land: %v", stageErr)
	}
	requireContains(t, "staged line", staged.Staged, "staged")
	if _, ok := StagedFor(t.Context(), repo, "a"); !ok {
		t.Fatal("StagedFor: lane not queued as staged")
	}
	if busyErr == nil {
		t.Fatal("no-stage land returned nil, want the another-land-is-running error")
	}
	requireContains(t, "no-stage error", busyErr.Error(), "another land is running")
	if !EnsureDrainer(repo) || spawns != 1 {
		t.Fatalf("EnsureDrainer spawned %d drainers, want 1", spawns)
	}
}

// A commit on main during the gate re-checks instead of failing, and both attempts are recorded.
func TestPromoteRevalidates(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "lane.txt", "lane\n", "lane change")
	flag := filepath.Join(t.TempDir(), "moved")
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	req.Verify = "[ -e " + textutil.ShellQuote(flag) + " ] || { : > " + textutil.ShellQuote(flag) +
		"; git -C " + textutil.ShellQuote(main) + " commit -q --allow-empty -m moved; }"
	if _, err := Land(t.Context(), repo, req); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	requireContains(t, "output", out.String(), "rebase:     skipped", "rebased:", "re-check:", "landed a:")
	var outcomes []Outcome
	for _, a := range readAttempts(t) {
		outcomes = append(outcomes, a.Outcome)
	}
	if len(outcomes) != 2 || outcomes[0] != OutcomeTargetMoved || outcomes[1] != OutcomeLanded {
		t.Fatalf("attempt outcomes = %v, want [target_moved landed]", outcomes)
	}
}

// A re-check that fails after the target moved stops the land: nothing reaches main.
func TestPromoteFailedRecheckNeverLands(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "lane.txt", "lane\n", "lane change")
	flag := filepath.Join(t.TempDir(), "moved")
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	req.Verify = "if [ -e " + textutil.ShellQuote(flag) + " ]; then printf 'FAIL\\tex/z\\t0.1s\\n'; exit 1; fi; : > " + textutil.ShellQuote(flag) +
		"; git -C " + textutil.ShellQuote(main) + " commit -q --allow-empty -m moved"
	if _, err := Land(t.Context(), repo, req); err == nil || !strings.Contains(err.Error(), "verify failed") {
		t.Fatalf("Land = %v, want verify failed\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(main, "lane.txt")); err == nil {
		t.Fatalf("a failed re-check still landed the lane\n%s", out.String())
	}
	if got := readAttempts(t); len(got) == 0 || strings.Join(got[len(got)-1].FailedPkgs, ",") != "ex/z" {
		t.Fatalf("last attempt must name the failed package ex/z: %+v", got)
	}
	if got, _ := ListFailures(FailuresDir()); len(got) != 1 || got[0].Kind != FailLaneGate {
		t.Fatalf("failed gate must broadcast one lane_gate failure: %+v", got)
	}
}

func readAttempts(t *testing.T) []LandAttempt {
	t.Helper()
	raw, err := os.ReadFile(LandAttemptsFile())
	if err != nil {
		t.Fatal(err)
	}
	return parseAttempts(raw)
}

// A gate that is not a Go package gate names its command and exit code in the broadcast summary.
func TestGateFailTextNamesCommandAndExit(t *testing.T) {
	err := exec.Command("sh", "-c", "exit 3").Run()
	if got := gateFailText("false", err); got != "verify `false` exited 3" {
		t.Fatalf("gateFailText = %q", got)
	}
}

// A held gate gets a warm slot; with every slot busy it gives up after the wait and gates in the lane.
func TestHoldGate(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	top, sha := auditFixtureRepo(t)
	ctx := context.Background()
	oldWait, oldPoll := gateSlotWait, gateSlotPoll
	t.Cleanup(func() { gateSlotWait, gateSlotPoll = oldWait, oldPoll })
	gateSlotWait, gateSlotPoll = 0, time.Millisecond
	var held []*HeldGate
	for range slotCount {
		h := HoldGate(ctx, top, sha, "lane", &bytes.Buffer{}, nil)
		if h == nil || h.Where("lane-dir") == "lane-dir" {
			t.Fatalf("slot %d not held: %v", len(held), h)
		}
		held = append(held, h)
	}
	if h := HoldGate(ctx, top, sha, "lane", &bytes.Buffer{}, nil); h != nil || h.Where("lane-dir") != "lane-dir" {
		t.Fatalf("all slots busy: got %v, want nil (lane)", h)
	}
	if err := held[0].Reset(ctx, sha); err != nil {
		t.Fatal(err)
	}
	for _, h := range held {
		h.Release()
	}
	if !usesGateSlot(fullGoGate, "go.mod") || usesGateSlot("make test", "Makefile") {
		t.Error("usesGateSlot picks the wrong gates")
	}
}

// With every slot busy the review callback runs once; a review error stops acquisition; a free slot never calls it.
func TestHoldGateRunsWhileBusyOnce(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	top, sha := auditFixtureRepo(t)
	ctx := context.Background()
	oldWait, oldPoll := gateSlotWait, gateSlotPoll
	t.Cleanup(func() { gateSlotWait, gateSlotPoll = oldWait, oldPoll })
	calls := 0
	review := func() error { calls++; return nil }
	gateSlotWait, gateSlotPoll = time.Second, time.Millisecond
	free := HoldGate(ctx, top, sha, "lane", io.Discard, review)
	if free == nil || calls != 0 {
		t.Fatalf("free slot: held=%v calls=%d, want held and 0 calls", free, calls)
	}
	held := []*HeldGate{free}
	t.Cleanup(func() {
		for _, h := range held {
			h.Release()
		}
	})
	for len(held) < slotCount {
		held = append(held, HoldGate(ctx, top, sha, "lane", io.Discard, nil))
	}
	gateSlotWait = 30 * time.Millisecond
	if h := HoldGate(ctx, top, sha, "lane", io.Discard, review); h != nil || calls != 1 {
		t.Fatalf("busy: held=%v calls=%d, want nil and 1 call", h, calls)
	}
	fail := func() error { calls++; return errors.New("review failed") }
	gateSlotWait = time.Second
	if h := HoldGate(ctx, top, sha, "lane", io.Discard, fail); h != nil || calls != 2 {
		t.Fatalf("review error: held=%v calls=%d, want nil after 1 more call", h, calls)
	}
}

// A land is a fast-forward: HEAD is the lane head and the live checkout is clean, with no diff applied.
func TestLaneLandFastForwardsToLaneHead(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	laneHead := headOf(wt)
	req := laneRequest("a", io.Discard)
	req.NoClean = true
	if _, err := Land(t.Context(), repo, req); err != nil {
		t.Fatal(err)
	}
	landFixtureAssertMainUntouched(t, main, laneHead)
	requireFileContent(t, filepath.Join(main, "f.txt"), "lane\n")
}

// A lane whose ledger has an open MEDIUM is not promoted and the error prints the review command; a clean ledger lands.
func TestLaneLandRefusesUnreviewedLane(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	before := headOf(main)
	orig := LaneReviewReader
	t.Cleanup(func() { LaneReviewReader = orig })
	id, err := PatchID(t.Context(), wt, headOf(main))
	if err != nil || id == "" {
		t.Fatalf("patch id of the lane: %q %v", id, err)
	}
	v := ReviewVerdict{ID: "review-x", Stop: "clean", Found: true, Reviewed: id, Open: map[string]int{"MEDIUM": 1}}
	LaneReviewReader = func(string) (ReviewVerdict, error) { return v, nil }
	req := laneRequest("a", io.Discard)
	req.NoVerify, req.Verify = false, "true"
	_, err = Land(t.Context(), repo, req)
	if !errors.Is(err, ErrLandRefused) || !strings.Contains(err.Error(), "claude-code review loop --base") || headOf(main) != before {
		t.Fatalf("Land = %v, head %s want refused with the review command and %s", err, headOf(main), before)
	}
	v.Open = nil
	if _, err := Land(t.Context(), repo, req); err != nil || headOf(main) == before {
		t.Fatalf("clean ledger: Land = %v, head %s", err, headOf(main))
	}
}

// reviewOf refuses a missing ledger, one from another repo and one the lane changed after.
func TestReviewOfRefusesMissingForeignAndStaleLedgers(t *testing.T) {
	_, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	target := headOf(main)
	id, err := PatchID(t.Context(), wt, target)
	if err != nil || id == "" {
		t.Fatalf("patch id of the lane: %q %v", id, err)
	}
	orig := LaneReviewReader
	t.Cleanup(func() { LaneReviewReader = orig })
	for _, tc := range []struct {
		name string
		v    ReviewVerdict
		want string // "" = clear
	}{
		{"clean and bound", ReviewVerdict{ID: "r", Stop: "clean", Found: true, Reviewed: id}, ""},
		{"missing", ReviewVerdict{}, "not reviewed"},
		{"another repo", ReviewVerdict{ID: "r", Stop: "clean", Found: true, Reviewed: id, Repo: "/elsewhere/.git"}, "did not review this lane"},
		{"changed after review", ReviewVerdict{ID: "r", Stop: "clean", Found: true, Reviewed: "deadbeef"}, "did not review this lane"},
		{"no patch id recorded", ReviewVerdict{ID: "r", Stop: "clean", Found: true}, "did not review this lane"},
	} {
		LaneReviewReader = func(string) (ReviewVerdict, error) { return tc.v, nil }
		if _, why, err := reviewOf(t.Context(), wt, target); err != nil || (tc.want == "") != (why == "") || !strings.Contains(why, tc.want) {
			t.Errorf("%s: reviewOf = %q, %v; want %q", tc.name, why, err, tc.want)
		}
	}
	ran := 0 // a missing ledger runs the lander's own review, and its clean ledger clears the lane
	runLaneRound = func(context.Context, string, []string) { ran++ }
	t.Cleanup(func() { runLaneRound = func(context.Context, string, []string) {} })
	reviewed := ReviewVerdict{}
	LaneReviewReader = func(string) (ReviewVerdict, error) {
		if ran > 0 {
			reviewed = ReviewVerdict{ID: "r", Stop: "clean", Found: true, Reviewed: id}
		}
		return reviewed, nil
	}
	if _, why, err := reviewOf(t.Context(), wt, target); err != nil || why != "" || ran != 1 {
		t.Errorf("missing ledger: reviewOf = %q, %v, rounds run %d; want clear after one round", why, err, ran)
	}
}

// restore puts the index, a rewritten file, a created file and a file-turned-directory back to their pre-land state.
func TestLandUndoRestoresTouchedPaths(t *testing.T) {
	dir := t.TempDir()
	idx := filepath.Join(dir, "index")
	for name, body := range map[string]string{"index": "idx", "a": "old a\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	u := &landUndo{private: idx, paths: []savedPath{
		{rel: "a", kind: "file", data: []byte("old a\n"), mode: 0o644}, {rel: "new/b", kind: "absent"}}}
	for name, body := range map[string]string{"index": "changed", "a": "lane a\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new", "b"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if msg := u.restore(dir); !strings.Contains(msg, "back as before") {
		t.Fatalf("restore: %s", msg)
	}
	requireFileContent(t, filepath.Join(dir, "a"), "old a\n")
	if _, err := os.Stat(idx); err == nil {
		t.Error("the private index should be dropped")
	}
	if _, err := os.Stat(filepath.Join(dir, "new")); err == nil {
		t.Error("the created file and its directory should be gone")
	}
}

// The lane gate tests the changed packages only; their importers wait for the head test.
func TestLaneGateTestsChangedPackagesOnly(t *testing.T) {
	sc := gateScope{Scoped: true, Changed: map[string]bool{"a": true, "gone": true}, Tested: map[string]bool{"a": true, "importer": true}}
	gate, source := laneGate("base", sc)
	if !strings.HasSuffix(gate, " && go test -count=1 ./a") || strings.Contains(gate, "importer") || strings.Contains(gate, "gone") {
		t.Errorf("gate = %q, want it to end with go test ./a and name no importer or removed package", gate)
	}
	requireContains(t, "source", source, "test on 2 changed packages")
	if strings.Contains(gate, "gone") {
		t.Errorf("gate = %q, want no lint target for a removed package", gate)
	}
	if g, _ := laneGate("base", gateScope{Scoped: true, Changed: map[string]bool{"gone": true}}); strings.Contains(g, "go test") {
		t.Errorf("gate = %q, want no test step without a changed package", g)
	}
}

// A failed branch CAS leaves the shared index as it was, staged outside paths included.
func TestLandCASFailureNeverRewritesSharedIndex(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	if err := os.WriteFile(filepath.Join(main, "outside.txt"), []byte("staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	landFixtureRun(t, main, "add", "outside.txt")
	idx := filepath.Join(main, ".git", "index")
	var before []byte // the shared index when the land reaches its CAS
	original := runGit
	t.Cleanup(func() { runGit = original })
	runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		if slices.Contains(args, "update-ref") && slices.Contains(args, "HEAD") {
			before, _ = os.ReadFile(idx)
			if _, err := os.Lstat(idx + ".lock"); err != nil {
				t.Errorf("index.lock not held during the land: %v", err)
			}
			if err := exec.Command("git", "-C", main, "add", "-N", "outside.txt").Run(); err == nil {
				t.Error("a concurrent git index write succeeded during the land")
			}
			return nil, errors.New("forced CAS failure")
		}
		return original(ctx, dir, env, args...)
	}
	if _, err := Land(t.Context(), repo, laneRequest("a", io.Discard)); err == nil {
		t.Fatal("want the forced CAS failure")
	}
	runGit = original
	requireIndexIntact(t, main, idx, before)
}

// requireIndexIntact wants the shared index byte-identical, no lock or private file left, and only outside.txt staged.
func requireIndexIntact(t *testing.T, main, idx string, before []byte) {
	t.Helper()
	after, err := os.ReadFile(idx)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the shared index changed after a failed land (%v)", err)
	}
	for _, f := range []string{idx + ".lock", idx + ".land"} {
		if _, err := os.Lstat(f); err == nil {
			t.Errorf("%s left behind", f)
		}
	}
	if out, _ := runGit(t.Context(), main, nil, "diff", "--cached", "--name-only"); strings.TrimSpace(string(out)) != "outside.txt" {
		t.Errorf("staged = %q, want outside.txt only", out)
	}
	requireFileContent(t, filepath.Join(main, "f.txt"), "base\n") // the fixture's tracked file is back as it was
}

// A lane file replacing a directory never deletes untracked files the directory still holds.
func TestCheckoutChangedKeepsUntrackedFilesUnderReplacedDirectory(t *testing.T) {
	_, main, wt := laneLandFixture(t)
	landFixtureWrite(t, main, "d/tracked", "t\n", "tracked")
	landFixtureRun(t, wt, "reset", "--hard", headOf(main))
	landFixtureRun(t, wt, "rm", "-q", "d/tracked")
	landFixtureWrite(t, wt, "d", "now a file\n", "dir becomes file")
	mine := filepath.Join(main, "d", "mine")
	if err := os.WriteFile(mine, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	idx := filepath.Join(t.TempDir(), "index")
	if out, err := runGit(t.Context(), main, []string{"GIT_INDEX_FILE=" + idx}, "read-tree", headOf(wt)); err != nil {
		t.Fatalf("read-tree: %v: %s", err, out)
	}
	undo := &landUndo{}
	if err := checkoutChanged(t.Context(), main, headOf(main), headOf(wt), []string{"d", "d/tracked"}, nil, idx, undo); err != nil {
		t.Fatalf("checkoutChanged = %v, want the obstructing directory moved aside", err)
	}
	if len(undo.kept) != 1 {
		t.Fatalf("kept = %+v, want the directory moved aside", undo.kept)
	}
	requireFileContent(t, filepath.Join(undo.kept[0].kept, "mine"), "keep\n")
}

// A lane file replacing a directory whose tracked files it deletes lands cleanly.
func TestCheckoutChangedReplacesCleanDirectory(t *testing.T) {
	_, main, wt := laneLandFixture(t)
	landFixtureWrite(t, main, "d/tracked", "t\n", "tracked")
	landFixtureRun(t, wt, "reset", "--hard", headOf(main))
	landFixtureRun(t, wt, "rm", "-q", "d/tracked")
	landFixtureWrite(t, wt, "d", "now a file\n", "dir becomes file")
	to := headOf(wt)
	landFixtureRun(t, main, "read-tree", to)
	if err := checkoutChanged(t.Context(), main, headOf(main), to, []string{"d", "d/tracked"}, nil, filepath.Join(main, ".git", "index"), &landUndo{}); err != nil {
		t.Fatal(err)
	}
	requireFileContent(t, filepath.Join(main, "d"), "now a file\n")
}

// An ignored untracked file at a path the lane force-adds is kept, not overwritten by checkout-index -f.
func TestLandKeepsIgnoredFileAtLaneAddedPath(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, main, ".gitignore", "secret.txt\n", "ignore")
	landFixtureRun(t, wt, "reset", "--hard", headOf(main))
	if err := os.WriteFile(filepath.Join(wt, "secret.txt"), []byte("lane\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	landFixtureRun(t, wt, "add", "-f", "secret.txt")
	landFixtureRun(t, wt, "commit", "-q", "-m", "add secret")
	if err := os.WriteFile(filepath.Join(main, "secret.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := Land(t.Context(), repo, laneRequest("a", &out)); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	kept := filepath.Join(main, ".git", "land-kept", ShortOID(headOf(main)), "secret.txt")
	requireFileContent(t, kept, "mine\n")
	requireFileContent(t, filepath.Join(main, "secret.txt"), "lane\n")
}

// A lock released during the retry window lets the land proceed.
func TestLandWaitsForIndexLockReleasedDuringRetry(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	before := headOf(main)
	lock := filepath.Join(main, ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(200 * time.Millisecond); _ = os.Remove(lock) }()
	if _, err := Land(t.Context(), repo, laneRequest("a", io.Discard)); err != nil || headOf(main) == before {
		t.Fatalf("land after the lock was released = %v, head %s want it moved from %s", err, headOf(main), before)
	}
}

// A lock held throughout leaves the land undone and queued: a busy error that is no refusal and names the retry.
func TestLandIndexLockHeldThroughoutLeavesLaneQueued(t *testing.T) {
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	before := headOf(main)
	orig := indexLockWait
	indexLockWait = 120 * time.Millisecond
	t.Cleanup(func() { indexLockWait = orig })
	if err := os.WriteFile(filepath.Join(main, ".git", "index.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Land(t.Context(), repo, laneRequest("a", io.Discard))
	if err == nil || errors.Is(err, ErrLandRefused) || !errors.Is(err, errLandBusy) || !strings.Contains(err.Error(), "next `worktree land` or drain retries") || headOf(main) != before {
		t.Fatalf("land under a held index.lock = %v, want a busy error (not a refusal) with HEAD at %s", err, before)
	}
}

// An untracked file or symlink where the lane needs a directory is kept in the git dir and reported; the land succeeds.
func TestLandKeepsUntrackedNonDirectoryAncestor(t *testing.T) {
	for _, kind := range []string{"file", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			repo, main, wt := laneLandFixture(t)
			landFixtureWrite(t, wt, "d/f", "lane\n", "add d/f")
			obstruct := filepath.Join(main, "d")
			if kind == "file" {
				if err := os.WriteFile(obstruct, []byte("mine\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Symlink("f.txt", obstruct); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if _, err := Land(t.Context(), repo, laneRequest("a", &out)); err != nil {
				t.Fatalf("%v\n%s", err, out.String())
			}
			requireFileContent(t, filepath.Join(main, "d", "f"), "lane\n")
			kept := filepath.Join(main, ".git", "land-kept", ShortOID(headOf(main)), "d")
			if _, err := os.Lstat(kept); err != nil {
				t.Fatalf("kept copy missing: %v", err)
			}
			requireContains(t, "output", out.String(), "kept untracked", kept)
		})
	}
}

// A directory the land turned into a file is rebuilt, with its saved file, when the land is undone.
func TestLandUndoRebuildsDirectoryReplacedByFile(t *testing.T) {
	dir := t.TempDir()
	idx := filepath.Join(dir, "index")
	if err := os.WriteFile(idx, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "d"), []byte("lane file"), 0o644); err != nil {
		t.Fatal(err)
	}
	u := &landUndo{private: idx, paths: []savedPath{
		{rel: "d/f", kind: "file", data: []byte("old\n"), mode: 0o644}, {rel: "d", kind: "absent"}}}
	if msg := u.restore(dir); !strings.Contains(msg, "back as before") {
		t.Fatalf("restore: %s", msg)
	}
	requireFileContent(t, filepath.Join(dir, "d", "f"), "old\n")
}
