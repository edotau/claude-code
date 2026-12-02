package train

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/lanes/gate"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/pool"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/review"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func TestEnqueueAndNonBlockingLeader(t *testing.T) {
	mainDir, baseOID := initTrainTestRepo(t)
	tipA := createCommitOnBranch(t, mainDir, "lane-a", baseOID, "a.txt", "alpha\n")

	ctx := context.Background()
	item, err := Enqueue(ctx, nil, mainDir, "main", "lane-a", tipA)
	if err != nil || item.Lane != "lane-a" || item.TipOID != tipA {
		t.Fatalf("Enqueue failed: item=%+v err=%v", item, err)
	}
	assertHeldLockEnqueuesOnly(t, ctx, mainDir, baseOID)
}

func assertHeldLockEnqueuesOnly(t *testing.T, ctx context.Context, mainDir, baseOID string) {
	t.Helper()
	commonDir, err := gitx.New(mainDir).CommonDir(ctx)
	if err != nil {
		t.Fatalf("CommonDir: %v", err)
	}
	lockPath := leaderLockPath(commonDir, "main")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = writeLeaderPID(lockPath, 4242)

	tipB := createCommitOnBranch(t, mainDir, "lane-b", baseOID, "b.txt", "beta\n")
	cfg := Config{MainDir: mainDir, CommonGitDir: commonDir, TargetBranch: "main", SkipReviewCheck: true, NoClean: true}
	_, lockErr := paths.TryFileLock(lockPath, 0, func() error {
		res, err := EnqueueAndRun(ctx, cfg, "lane-b", tipB)
		if err != nil || !res.Queued || res.BecameLeader || res.LeaderPID != 4242 {
			t.Fatalf("unexpected non-leader result: res=%+v err=%v", res, err)
		}
		return nil
	})
	if lockErr != nil {
		t.Fatalf("TryFileLock failed: %v", lockErr)
	}
}

func TestStageAConflictEjectionAndReviewBlock(t *testing.T) {
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()

	tipClean := createCommitOnBranch(t, mainDir, "lane-clean", baseOID, "shared.txt", "clean-line\n")
	tipConflict := createCommitOnBranch(t, mainDir, "lane-conflict", baseOID, "shared.txt", "conflict-line\n")
	tipUnreviewed := createCommitOnBranch(t, mainDir, "lane-unreviewed", baseOID, "other.txt", "unreviewed\n")

	rv := review.NewStore(mainDir)
	recordCleanReview(t, ctx, rv, baseOID, tipClean)
	recordCleanReview(t, ctx, rv, baseOID, tipConflict)

	_, _ = Enqueue(ctx, nil, mainDir, "main", "lane-clean", tipClean)
	_, _ = Enqueue(ctx, nil, mainDir, "main", "lane-conflict", tipConflict)
	_, _ = Enqueue(ctx, nil, mainDir, "main", "lane-unreviewed", tipUnreviewed)

	tr, err := New(Config{
		MainDir:      mainDir,
		LanesRoot:    filepath.Join(t.TempDir(), "lanes"),
		TargetBranch: "main",
		Slots:        2,
		NoClean:      true,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = tr.Close() }()
	tr.SetRunner(func(_ context.Context, _ *pool.Slot, _ Rung, _ bool) gate.Result {
		return gate.Result{Passed: true}
	})

	landed, ejected, err := tr.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}
	if len(landed) != 1 || landed[0].Lane != "lane-clean" {
		t.Fatalf("expected only lane-clean to land, got %+v", landed)
	}
	verifyConflictAndReviewEjections(t, ejected)
}

func verifyConflictAndReviewEjections(t *testing.T, ejected []Outcome) {
	t.Helper()
	var sawConflict, sawReview bool
	for _, e := range ejected {
		if e.Lane == "lane-conflict" && e.Conflict && e.ResolverDir != "" {
			sawConflict = true
		}
		if e.Lane == "lane-unreviewed" && e.ReviewBlocked {
			sawReview = true
		}
	}
	if !sawConflict || !sawReview {
		t.Fatalf("missing expected conflict/review ejections in %+v", ejected)
	}
}

func TestSpeculativeLadderCancellationAndBisect(t *testing.T) {
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()
	enqueueFourTestLanes(t, ctx, mainDir, baseOID)

	tr, err := New(Config{
		MainDir:         mainDir,
		TargetBranch:    "main",
		Slots:           2, // 4 lanes across 2 slots -> 2 lanes per rung -> exercises grouped bisection!
		SkipReviewCheck: true,
		NoClean:         true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()

	var canceledDescendant atomic.Bool
	tr.SetRunner(makeBisectFakeRunner(&canceledDescendant))

	landed, ejected, err := tr.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}
	if len(landed) != 1 || landed[0].Lane != "lane-1" {
		t.Fatalf("expected lane-1 to land after bisect, got %+v", landed)
	}
	if len(ejected) != 1 || ejected[0].Lane != "lane-2" || !ejected[0].GateFailed {
		t.Fatalf("expected lane-2 to be ejected for gate failure, got %+v", ejected)
	}
	if !canceledDescendant.Load() {
		t.Fatal("expected descendant rung context to be canceled with errAncestorFailed")
	}
}

func enqueueFourTestLanes(t *testing.T, ctx context.Context, mainDir, baseOID string) {
	t.Helper()
	for _, spec := range []struct{ name, file string }{
		{"lane-1", "f1.go"}, {"lane-2", "f2.go"}, {"lane-3", "f3.go"}, {"lane-4", "f4.go"},
	} {
		tip := createCommitOnBranch(t, mainDir, spec.name, baseOID, spec.file, "package p\n")
		if _, err := Enqueue(ctx, nil, mainDir, "main", spec.name, tip); err != nil {
			t.Fatal(err)
		}
	}
}

func makeBisectFakeRunner(canceled *atomic.Bool) RungRunner {
	rung1Ready := make(chan struct{})
	var readyOnce sync.Once
	return func(rCtx context.Context, _ *pool.Slot, r Rung, _ bool) gate.Result {
		for _, l := range r.Lanes {
			if l.Lane == "lane-2" {
				if len(r.Lanes) > 1 {
					select {
					case <-rung1Ready:
					case <-time.After(2 * time.Second):
					}
				}
				return gate.Result{Passed: false, Output: "FAIL lane-2", Err: errors.New("test failed")}
			}
			if l.Lane == "lane-4" {
				readyOnce.Do(func() { close(rung1Ready) })
				return waitForCancelInFakeRung(rCtx, canceled)
			}
		}
		return gate.Result{Passed: true}
	}
}

func waitForCancelInFakeRung(rCtx context.Context, canceled *atomic.Bool) gate.Result {
	select {
	case <-rCtx.Done():
		if errors.Is(context.Cause(rCtx), errAncestorFailed) {
			canceled.Store(true)
		}
		return gate.Result{Passed: false, Err: rCtx.Err()}
	case <-time.After(2 * time.Second):
		return gate.Result{Passed: true}
	}
}

func recordCleanReview(t *testing.T, ctx context.Context, rv *review.Store, baseOID, tipOID string) {
	t.Helper()
	pid, err := rv.PatchID(ctx, baseOID, tipOID)
	if err != nil || pid == "" {
		t.Fatalf("PatchID failed: %v", err)
	}
	if err := rv.Record(ctx, tipOID, review.Verdict{PatchID: pid, Clean: true, Round: 1}); err != nil {
		t.Fatalf("Record review failed: %v", err)
	}
}

func initTrainTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGitTest(t, dir, "init", "-q", "-b", "main")
	runGitTest(t, dir, "config", "user.email", "test@example.com")
	runGitTest(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/test\n\ngo 1.23\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", "go.mod", "p.go")
	runGitTest(t, dir, "commit", "-qm", "initial")
	head := strings.TrimSpace(runGitTest(t, dir, "rev-parse", "HEAD"))
	return dir, head
}

func createCommitOnBranch(t *testing.T, dir, branch, baseOID, relFile, content string) string {
	t.Helper()
	runGitTest(t, dir, "checkout", "-qb", branch, baseOID)
	fullPath := filepath.Join(dir, relFile)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", relFile)
	runGitTest(t, dir, "commit", "-qm", "commit "+relFile)
	tip := strings.TrimSpace(runGitTest(t, dir, "rev-parse", "HEAD"))
	runGitTest(t, dir, "checkout", "-q", "main")
	if _, err := refs.ListPrefix(context.Background(), dir, "refs/heads/"); err != nil {
		t.Fatal(err)
	}
	return tip
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, string(out))
	}
	return string(out)
}

func TestNonGoRepoAndCustomGateSkipGoScope(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runGitTest(t, dir, "init", "-q", "-b", "main")
	runGitTest(t, dir, "config", "user.email", "test@example.com")
	runGitTest(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", "README.md")
	runGitTest(t, dir, "commit", "-qm", "init")
	baseOID := strings.TrimSpace(runGitTest(t, dir, "rev-parse", "HEAD"))
	tip := createCommitOnBranch(t, dir, "lane-doc", baseOID, "notes.txt", "ok\n")

	ctx := context.Background()
	if _, err := Enqueue(ctx, nil, dir, "main", "lane-doc", tip); err != nil {
		t.Fatal(err)
	}
	tr, err := New(Config{
		MainDir: dir, TargetBranch: "main", Slots: 1, CustomGate: "true", SkipReviewCheck: true, NoClean: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	landed, ejected, err := tr.RunOnce(ctx)
	if err != nil || len(landed) != 1 || len(ejected) != 0 {
		t.Fatalf("expected non-Go CustomGate lane to land, got landed=%+v ejected=%+v err=%v", landed, ejected, err)
	}
}

func mustEnqueue(t *testing.T, ctx context.Context, mainDir, laneName, tipOID string) QueueItem {
	t.Helper()
	it, err := Enqueue(ctx, nil, mainDir, "main", laneName, tipOID)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func mustNewTrain(t *testing.T, cfg Config) *Train {
	t.Helper()
	tr, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func enqueueTwoTestLanes(t *testing.T, ctx context.Context, mainDir, baseOID string) {
	t.Helper()
	for _, spec := range []struct{ name, file string }{{"lane-1", "a.txt"}, {"lane-2", "b.txt"}} {
		tip := createCommitOnBranch(t, mainDir, spec.name, baseOID, spec.file, spec.name+"\n")
		mustEnqueue(t, ctx, mainDir, spec.name, tip)
	}
}

func TestDedupKeepsNewestQueueItem(t *testing.T) {
	t.Parallel()
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()
	oldTip := createCommitOnBranch(t, mainDir, "lane-old", baseOID, "val.txt", "v1\n")
	newTip := createCommitOnBranch(t, mainDir, "lane-new", baseOID, "val.txt", "v2\n")
	mustEnqueue(t, ctx, mainDir, "lane-dup", oldTip)
	mustEnqueue(t, ctx, mainDir, "lane-dup", newTip)
	tr := mustNewTrain(t, Config{
		MainDir: mainDir, TargetBranch: "main", Slots: 1, CustomGate: "true", SkipReviewCheck: true, NoClean: true,
	})
	landed, ejected, err := tr.RunOnce(ctx)
	if err != nil || len(landed) != 1 || len(ejected) != 0 {
		t.Fatalf("unexpected result: landed=%+v ejected=%+v err=%v", landed, ejected, err)
	}
	got, err := os.ReadFile(filepath.Join(mainDir, "val.txt"))
	if err != nil || string(got) != "v2\n" {
		t.Fatalf("expected newest tip content v2, got %q (err=%v)", string(got), err)
	}
	rem, err := refs.ListPrefix(ctx, mainDir, refs.QueuePrefixFor("main"))
	if err != nil || len(rem) != 0 {
		t.Fatalf("expected stale queue refs deleted, remaining=%+v err=%v", rem, err)
	}
}

func TestBisectSoloRightLaneAndCancelAndContendedSlow(t *testing.T) {
	t.Parallel()
	t.Run("right-lane-solo-pass-not-blamed", testBisectRightLaneSoloPass)
	t.Run("cancel-during-bisect-no-blame", testBisectCancelDoesNotBlame)
	t.Run("contended-r21-slow-solo-reverify", testContendedSlowReverifySolo)
}

func testBisectRightLaneSoloPass(t *testing.T) {
	t.Parallel()
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()
	enqueueTwoTestLanes(t, ctx, mainDir, baseOID)
	tr := mustNewTrain(t, Config{
		MainDir: mainDir, TargetBranch: "main", Slots: 1, CPUBudget: 4, CustomGate: "true", SkipReviewCheck: true, NoClean: true,
	})
	var sawSoloRight atomic.Bool
	tr.SetRunner(func(_ context.Context, slot *pool.Slot, r Rung, contended bool) gate.Result {
		if len(r.Lanes) == 2 {
			return gate.Result{Passed: false, Err: errors.New("transient combined failure")}
		}
		if isSoloLane(r, "lane-2") && !contended && slot.Budget == 4 {
			sawSoloRight.Store(true)
		}
		return gate.Result{Passed: true}
	})
	landed, ejected, err := tr.RunOnce(ctx)
	if err != nil || len(landed) != 2 || len(ejected) != 0 || !sawSoloRight.Load() {
		t.Fatalf("expected solo right-lane pass: landed=%+v ejected=%+v solo=%v err=%v", landed, ejected, sawSoloRight.Load(), err)
	}
}

func isSoloLane(r Rung, name string) bool {
	return len(r.Lanes) == 1 && r.Lanes[0].Lane == name
}

func testBisectCancelDoesNotBlame(t *testing.T) {
	t.Parallel()
	mainDir, baseOID := initTrainTestRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	enqueueTwoTestLanes(t, ctx, mainDir, baseOID)
	tr := mustNewTrain(t, Config{
		MainDir: mainDir, TargetBranch: "main", Slots: 1, CustomGate: "true", SkipReviewCheck: true, NoClean: true,
	})
	tr.SetRunner(func(_ context.Context, _ *pool.Slot, r Rung, _ bool) gate.Result {
		if len(r.Lanes) == 1 {
			cancel()
		}
		return gate.Result{Passed: false, Err: errors.New("fail")}
	})
	_, ejected, err := tr.RunOnce(ctx)
	if !errors.Is(err, context.Canceled) || len(ejected) != 0 {
		t.Fatalf("expected context.Canceled with no ejections, got ejected=%+v err=%v", ejected, err)
	}
}

func testContendedSlowReverifySolo(t *testing.T) {
	t.Parallel()
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()
	enqueueTwoTestLanes(t, ctx, mainDir, baseOID)
	tr := mustNewTrain(t, Config{
		MainDir: mainDir, TargetBranch: "main", Slots: 2, CPUBudget: 4, CustomGate: "true", SkipReviewCheck: true, NoClean: true,
	})
	var soloVerified atomic.Bool
	tr.SetRunner(makeContendedSlowRunner(&soloVerified))
	landed, ejected, err := tr.RunOnce(ctx)
	if err != nil || len(ejected) != 0 || !soloVerified.Load() {
		t.Fatalf("expected solo R21 reverify pass: landed=%+v ejected=%+v solo=%v err=%v", landed, ejected, soloVerified.Load(), err)
	}
	if len(landed) != 1 || landed[0].Lane != "lane-1" {
		t.Fatalf("expected lane-1 landed, got %+v", landed)
	}
}

func makeContendedSlowRunner(soloVerified *atomic.Bool) RungRunner {
	return func(_ context.Context, slot *pool.Slot, r Rung, contended bool) gate.Result {
		if !isSoloLane(r, "lane-1") {
			return gate.Result{Passed: true}
		}
		if contended {
			return gate.Result{
				Passed:       false,
				SlowPackages: []gate.PackageTiming{{Package: ".", Elapsed: 6 * time.Second}},
				Err:          errors.New("slow under contention"),
			}
		}
		if slot.Budget == 4 {
			soloVerified.Store(true)
		}
		return gate.Result{Passed: true}
	}
}

func TestSyncWriterAndAdvanceRefCleanupWarning(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	sw := &syncWriter{w: &buf}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _ = sw.Write([]byte("line\n"))
		})
	}
	wg.Wait()
	if strings.Count(buf.String(), "line\n") != 8 {
		t.Fatalf("expected 8 serialized writes, got %q", buf.String())
	}

	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()
	tip := createCommitOnBranch(t, mainDir, "lane-w", baseOID, "w.txt", "warn\n")
	item, err := Enqueue(ctx, nil, mainDir, "main", "lane-w", tip)
	if err != nil {
		t.Fatal(err)
	}
	var warnBuf bytes.Buffer
	tr, err := New(Config{
		MainDir: mainDir, TargetBranch: "main", Slots: 1, NoVerify: true, SkipReviewCheck: true, NoClean: true, Out: &warnBuf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	// Close rw before runStageC so live.Advance succeeds while follow-up queue-ref cleanup fails.
	_ = tr.rw.Close()
	green := []stackedLane{{item: item, beforeOID: baseOID, afterOID: tip}}
	landed, ejected, err := tr.runStageC(ctx, baseOID, green)
	if err != nil || len(landed) != 1 || len(ejected) != 0 {
		t.Fatalf("expected landed despite ref cleanup failure: landed=%+v ejected=%+v err=%v", landed, ejected, err)
	}
	if !strings.Contains(warnBuf.String(), "ref cleanup failed") {
		t.Fatalf("expected non-fatal warning in Out, got %q", warnBuf.String())
	}
}

func TestAdvanceTargetMovedRestackAndDeltaUnionScope(t *testing.T) {
	t.Parallel()
	t.Run("restack-skips-already-landed", testRestackSkipsAlreadyLanded)
	t.Run("reverify-multi-lane-no-blind-blame-and-union-scope", testReverifyDeltaUnionAndNoBlindBlame)
	t.Run("retry-after-target-moved-multiple-times", testRetryAfterTargetMovedMultiple)
}

func testRestackSkipsAlreadyLanded(t *testing.T) {
	t.Parallel()
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()
	tipA := createCommitOnBranch(t, mainDir, "lane-a", baseOID, "a.txt", "alpha\n")
	tipB := createCommitOnBranch(t, mainDir, "lane-b", baseOID, "b.txt", "beta\n")
	itemA, _ := Enqueue(ctx, nil, mainDir, "main", "lane-a", tipA)
	itemB, _ := Enqueue(ctx, nil, mainDir, "main", "lane-b", tipB)
	itemA.BaseOID, itemB.BaseOID = baseOID, baseOID

	// Fast-forward main to tipA concurrently so lane-a is already landed.
	runGitTest(t, mainDir, "merge", "--ff-only", tipA)
	tr, err := New(Config{
		MainDir: mainDir, TargetBranch: "main", Slots: 1, NoVerify: true, SkipReviewCheck: true, NoClean: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	green := []stackedLane{
		{item: itemA, beforeOID: baseOID, afterOID: tipA},
		{item: itemB, beforeOID: tipA, afterOID: tipB},
	}
	landed, ejected, err := tr.retryAfterTargetMoved(ctx, baseOID, green)
	if err != nil || len(ejected) != 0 || len(landed) != 2 {
		t.Fatalf("expected both lanes landed (1 already + 1 replayed), landed=%+v ejected=%+v err=%v", landed, ejected, err)
	}
}

func testReverifyDeltaUnionAndNoBlindBlame(t *testing.T) {
	t.Parallel()
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()
	tipMoved := createCommitOnBranch(t, mainDir, "moved", baseOID, "pkgm/m.go", "package pkgm\n")
	tip1 := createCommitOnBranch(t, mainDir, "lane-1", baseOID, "pkga/a.go", "package pkga\n")
	tip2 := createCommitOnBranch(t, mainDir, "lane-2", baseOID, "pkgb/b.go", "package pkgb\n")
	runGitTest(t, mainDir, "merge", "--ff-only", tipMoved)

	tr, err := New(Config{
		MainDir: mainDir, TargetBranch: "main", Slots: 1, SkipReviewCheck: true, NoClean: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	item1, _ := Enqueue(ctx, nil, mainDir, "main", "lane-1", tip1)
	item2, _ := Enqueue(ctx, nil, mainDir, "main", "lane-2", tip2)
	item1.BaseOID, item2.BaseOID = baseOID, baseOID
	replayed, _, _, err := tr.restackGreenPrefix(ctx, tipMoved, []stackedLane{
		{item: item1, beforeOID: baseOID, afterOID: tip1},
		{item: item2, beforeOID: tip1, afterOID: tip2},
	})
	if err != nil || len(replayed) != 2 {
		t.Fatalf("restack failed: len=%d err=%v", len(replayed), err)
	}
	var gotScope []string
	tr.SetRunner(func(_ context.Context, _ *pool.Slot, r Rung, _ bool) gate.Result {
		gotScope = r.Scope.Packages
		return gate.Result{Passed: false, Err: errors.New("interaction failure")}
	})
	ok, badOut, err := tr.reverifyDeltaScope(ctx, baseOID, tipMoved, replayed)
	if err != nil || ok || badOut != nil {
		t.Fatalf("expected clean multi-lane failure without blame, ok=%v badOut=%+v err=%v", ok, badOut, err)
	}
	for _, want := range []string{"./pkgm", "./pkga", "./pkgb"} {
		if !slices.Contains(gotScope, want) {
			t.Fatalf("expected union scope to contain %s, got %v", want, gotScope)
		}
	}
}

func testRetryAfterTargetMovedMultiple(t *testing.T) {
	t.Parallel()
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()
	tip1 := createCommitOnBranch(t, mainDir, "ext-1", baseOID, "e1.txt", "1\n")
	tip2 := createCommitOnBranch(t, mainDir, "ext-2", tip1, "e2.txt", "2\n")
	laneTip := createCommitOnBranch(t, mainDir, "lane-r", baseOID, "r.txt", "r\n")
	runGitTest(t, mainDir, "merge", "--ff-only", tip1)

	item, _ := Enqueue(ctx, nil, mainDir, "main", "lane-r", laneTip)
	item.BaseOID = baseOID
	tr, err := New(Config{
		MainDir: mainDir, TargetBranch: "main", Slots: 1, CustomGate: "true", SkipReviewCheck: true, NoClean: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	var attempts atomic.Int32
	tr.SetRunner(func(_ context.Context, _ *pool.Slot, _ Rung, _ bool) gate.Result {
		if attempts.Add(1) == 1 {
			runGitTest(t, mainDir, "merge", "--ff-only", tip2)
		}
		return gate.Result{Passed: true}
	})
	landed, ejected, err := tr.retryAfterTargetMoved(ctx, baseOID, []stackedLane{{item: item, beforeOID: baseOID, afterOID: laneTip}})
	if err != nil || len(landed) != 1 || len(ejected) != 0 || attempts.Load() != 2 {
		t.Fatalf("expected 2nd CAS retry to succeed: landed=%+v ejected=%+v attempts=%d err=%v", landed, ejected, attempts.Load(), err)
	}
}

func TestEnqueueAndRunConcurrentNoOrphans(t *testing.T) {
	t.Parallel()
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()
	tipA := createCommitOnBranch(t, mainDir, "lane-c1", baseOID, "c1.txt", "1\n")
	tipB := createCommitOnBranch(t, mainDir, "lane-c2", baseOID, "c2.txt", "2\n")
	cfg := Config{
		MainDir: mainDir, TargetBranch: "main", Slots: 1, CustomGate: "true", SkipReviewCheck: true, NoClean: true,
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, tc := range []struct{ name, tip string }{{"lane-c1", tipA}, {"lane-c2", tipB}} {
		wg.Go(func() {
			_, err := EnqueueAndRun(ctx, cfg, tc.name, tc.tip)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("EnqueueAndRun failed: %v", err)
		}
	}
	rem, err := refs.ListPrefix(ctx, mainDir, refs.QueuePrefixFor("main"))
	if err != nil || len(rem) != 0 {
		t.Fatalf("expected no orphaned queue refs after concurrent EnqueueAndRun, rem=%+v err=%v", rem, err)
	}
}

func TestReplayBaseSkipsStaleRecordedBase(t *testing.T) {
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()
	g := gitx.New(mainDir)
	head := createCommitOnBranch(t, mainDir, "newer-main", baseOID, "m.txt", "m\n")
	rebased := createCommitOnBranch(t, mainDir, "rebased", head, "r.txt", "r\n")
	if got := ReplayBase(ctx, g, baseOID, head, rebased); got != head {
		t.Fatalf("rebased lane base = %s, want merge-base %s", got, head)
	}
	parent := createCommitOnBranch(t, mainDir, "parent", baseOID, "p.txt", "p\n")
	child := createCommitOnBranch(t, mainDir, "child", parent, "c.txt", "c\n")
	if got := ReplayBase(ctx, g, parent, head, child); got != parent {
		t.Fatalf("stacked lane base = %s, want recorded parent tip %s", got, parent)
	}
}

func TestTipSatisfiedFollowsReplacedTip(t *testing.T) {
	mainDir, baseOID := initTrainTestRepo(t)
	orig := createCommitOnBranch(t, mainDir, "orig", baseOID, "o.txt", "o\n")
	resolved := createCommitOnBranch(t, mainDir, "resolved", baseOID, "o.txt", "resolved\n")
	st := parentState{landedTips: []string{resolved}, replaced: map[string]string{orig: resolved}}
	ok, err := (&Train{git: gitx.New(mainDir)}).tipSatisfied(context.Background(), "parent", "child", orig, st)
	if err != nil || !ok {
		t.Fatalf("child of a conflict-resolved parent stays queued: ok=%v err=%v", ok, err)
	}
}

func BenchmarkQueueWithParents50Historical(b *testing.B) {
	dir := b.TempDir()
	gitB := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			b.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitB("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("init\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	gitB("add", "a.txt")
	gitB("commit", "-q", "-m", "init")
	head := gitB("rev-parse", "HEAD")
	ctx := context.Background()
	var ups []refs.Update
	for i := range 50 {
		name := fmt.Sprintf("hist-%02d", i)
		ups = append(ups,
			refs.Update{Op: refs.OpUpdate, Ref: refs.LandedRef(name), NewOID: head},
			refs.Update{Op: refs.OpUpdate, Ref: refs.LandedTipRef(name, head), NewOID: head},
		)
	}
	if err := refs.UpdateDirect(ctx, dir, ups...); err != nil {
		b.Fatal(err)
	}
	tr := &Train{cfg: Config{MainDir: dir}, git: gitx.New(dir)}
	items := []QueueItem{{Lane: "active", TipOID: head, QueuedAt: 1}}
	for b.Loop() {
		if _, _, err := tr.queueWithParents(ctx, head, items); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReplacedTipUpdatesNoReceipt(b *testing.B) {
	dir := b.TempDir()
	cmd := exec.Command("git", "-C", dir, "init", "-q", "-b", "main")
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("git init: %v: %s", err, out)
	}
	ctx := context.Background()
	for b.Loop() {
		if _, _, err := replacedTipUpdates(ctx, dir, "lane-a", "0123456789abcdef0123456789abcdef01234567"); err != nil {
			b.Fatal(err)
		}
	}
}
