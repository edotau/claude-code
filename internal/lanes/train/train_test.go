package train

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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

func TestShadowCompareMatchAndConflict(t *testing.T) {
	mainDir, baseOID := initTrainTestRepo(t)
	ctx := context.Background()

	targetAfter := createCommitOnBranch(t, mainDir, "target-adv", baseOID, "main_only.txt", "main\n")
	laneTip := createCommitOnBranch(t, mainDir, "feature", baseOID, "feat.txt", "feat\n")
	v1Landed, _, err := gitx.New(mainDir).Replay(ctx, targetAfter, baseOID, laneTip)
	if err != nil {
		t.Fatalf("Replay failed: %v", err)
	}

	res := ShadowCompare(ctx, mainDir, baseOID, targetAfter, laneTip, v1Landed)
	if res.Err != nil || res.Conflict || !res.Match || res.V1TreeOID == "" || res.V1TreeOID != res.V2TreeOID {
		t.Fatalf("expected ShadowCompare match, got %+v", res)
	}

	conflictTip := createCommitOnBranch(t, mainDir, "conflict-feat", baseOID, "main_only.txt", "clash\n")
	cRes := ShadowCompare(ctx, mainDir, baseOID, targetAfter, conflictTip, v1Landed)
	if !cRes.Conflict || cRes.Match {
		t.Fatalf("expected ShadowCompare conflict, got %+v", cRes)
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
