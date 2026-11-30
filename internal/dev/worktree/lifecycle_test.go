package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

func TestCreateBranchNaming(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, branch, preexisting, want string }{
		{"default", "", "", "worktree-feature"},
		{"custom", "wt/custom-name", "", "wt/custom-name"},
		{"reuses existing", "wt/preexisting", "wt/preexisting", "wt/preexisting"},
		{"reuses default-named", "", "worktree-feature", "worktree-feature"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := testRepo(t)
			if tc.preexisting != "" {
				commitIn(t, repo.Main, "branch", tc.preexisting)
			}
			dest, err := Create(repo, "feature", CreateOptions{Branch: tc.branch})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("git", "-C", dest, "branch", "--show-current")
			cmd.Env = gitEnv()
			out, err := cmd.Output()
			if err != nil || strings.TrimSpace(string(out)) != tc.want {
				t.Fatalf("branch = %q, err %v, want %s", out, err, tc.want)
			}
		})
	}
}

// A post-checkout hook that deletes the new checkout makes git exit 0 with no directory; Create must fail.
func TestCreateFailsWhenAddLeavesNoDirectory(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	commitIn(t, repo.Main, "branch", "worktree-gone")
	hook := filepath.Join(repo.Main, ".git", "hooks", "post-checkout")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nrm -rf \"$PWD\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(repo, "gone", CreateOptions{}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("Create = %v, want an error naming the missing checkout", err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if dest, err := Create(repo, "gone", CreateOptions{}); err != nil || !paths.IsDir(dest) {
		t.Fatalf("retry after the failed add: %v, %s", err, dest)
	}
}

func TestCreateIdempotentResume(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	dest1, err := Create(repo, "dup", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dest2, err := Create(repo, "dup", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if dest1 != dest2 {
		t.Fatalf("paths differ: %q vs %q", dest1, dest2)
	}
}

func TestCreateRejectsTraversalName(t *testing.T) {
	t.Parallel()
	if _, err := Create(testRepo(t), "../escape", CreateOptions{}); err == nil {
		t.Fatal("want error for a traversal name")
	}
}

func TestCreateUnusualFilenames(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	for _, name := range []string{"dots.v2", "under_score-123", "unicode-éé"} {
		dest, err := Create(repo, name, CreateOptions{})
		if err != nil {
			t.Errorf("name %q: %v", name, err)
			continue
		}
		if _, err := os.Stat(dest); err != nil {
			t.Errorf("name %q: worktree missing at %s: %v", name, dest, err)
		}
	}
}

// TestCreateSpaceInNameRejectsInvalidBranch pins createBranchName's refusal of a name whose derived ref is invalid.
func TestCreateSpaceInNameRejectsInvalidBranch(t *testing.T) {
	t.Parallel()
	_, err := Create(testRepo(t), "has space", CreateOptions{})
	if err == nil || !strings.Contains(err.Error(), "not a valid branch name") {
		t.Fatalf("Create(has space) err = %v, want a 'not a valid branch name' refusal", err)
	}
}

func TestCleanRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, want string
		setup      func(t *testing.T, repo *Repo, dest string)
	}{
		{"dirty", "uncommitted", func(t *testing.T, _ *Repo, dest string) {
			if err := os.WriteFile(filepath.Join(dest, "scratch.txt"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"unmerged", "not merged", func(t *testing.T, _ *Repo, dest string) {
			commitIn(t, dest, "commit", "--allow-empty", "-q", "-m", "unmerged")
		}},
		{"locked", "locked", func(t *testing.T, repo *Repo, dest string) {
			if out, err := exec.Command("git", "-C", repo.Main, "worktree", "lock", dest).CombinedOutput(); err != nil {
				t.Fatalf("worktree lock: %v: %s", err, out)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := testRepo(t)
			dest, err := Create(repo, tc.name, CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			tc.setup(t, repo, dest)
			result, err := Clean(repo, tc.name, false)
			if err != nil {
				t.Fatal(err)
			}
			if result.Removed {
				t.Fatalf("want refusal for a %s worktree", tc.name)
			}
			if !strings.Contains(result.Reason, tc.want) {
				t.Errorf("Reason = %q, want mention of %q", result.Reason, tc.want)
			}
			if _, err := os.Stat(dest); err != nil {
				t.Fatal("worktree should still exist after a refused clean")
			}
		})
	}
}

func TestCleanRemovesMergedAndDeletesBranch(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	main := repo.Main
	if _, err := Create(repo, "clean", CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	result, err := Clean(repo, "clean", false)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Removed {
		t.Fatalf("want removal, got refusal: %s", result.Reason)
	}
	if !result.BranchDeleted {
		t.Error("want the fully-merged branch deleted")
	}
	out, err := exec.Command("git", "-C", main, "branch", "--list", "worktree-clean").Output()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("branch should be gone, branch --list = %q, err %v", out, err)
	}
}

// TestCleanRemovesLaneInbox: cleaning a lane deletes its own notice inbox.
func TestCleanRemovesLaneInbox(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := testRepo(t)
	dest, err := Create(repo, "inbox", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := Append(LaneInbox(dest), Notice{Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if res, err := Clean(repo, "inbox", false); err != nil || !res.Removed {
		t.Fatalf("clean = %+v, %v", res, err)
	}
	if _, err := os.Stat(inbox(LaneInbox(dest))); !os.IsNotExist(err) {
		t.Fatalf("lane inbox survived its clean: %v", err)
	}
}

func TestCleanDryRunThenRealRemovalRechecksAfterDirtyChange(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	dest, err := Create(repo, "drifts", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := Clean(repo, "drifts", true)
	if err != nil {
		t.Fatal(err)
	}
	if !preview.Removed {
		t.Fatalf("preview should report eligible, got refusal: %s", preview.Reason)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatal("dry run must never remove anything")
	}

	// The real call must recheck live after the tree drifts, not trust the preview.
	if err := os.WriteFile(filepath.Join(dest, "scratch.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	real, err := Clean(repo, "drifts", false)
	if err != nil {
		t.Fatal(err)
	}
	if real.Removed {
		t.Fatal("the real call must refuse now that the tree went dirty after the preview")
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatal("worktree should still be present after the refused real call")
	}
}

func TestCleanMissingWorktree(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	if _, err := Clean(repo, "never-existed", false); err == nil {
		t.Fatal("want error for a name with no worktree on disk")
	}
}

// requireOneRemovedOneRefused fails unless results holds exactly one removed and one refused entry.
func requireOneRemovedOneRefused(t *testing.T, results []CleanResult) {
	t.Helper()
	removed, refused := 0, 0
	for _, r := range results {
		if r.Removed {
			removed++
		} else {
			refused++
		}
	}
	if removed != 1 || refused != 1 {
		t.Fatalf("removed=%d refused=%d, want 1 and 1", removed, refused)
	}
}

func TestCleanAllPreviewThenApply(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	if _, err := Create(repo, "mergeable", CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dest2, err := Create(repo, "ahead", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	commitIn(t, dest2, "commit", "--allow-empty", "-q", "-m", "stays")

	preview, err := CleanAll(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview) != 2 {
		t.Fatalf("got %d preview results, want 2", len(preview))
	}
	for _, r := range preview {
		if _, err := os.Stat(r.Path); err != nil {
			t.Errorf("preview must not remove anything, %s missing: %v", r.Path, err)
		}
	}

	applied, err := CleanAll(repo, true)
	if err != nil {
		t.Fatal(err)
	}
	requireOneRemovedOneRefused(t, applied)
	if _, err := os.Stat(dest2); err != nil {
		t.Fatal("the unmerged worktree must survive clean-all --yes")
	}
}

// gitDirOfForTest resolves dest's private git-dir, for tests that drop an operation marker into it.
func gitDirOfForTest(t *testing.T, dest string) string {
	t.Helper()
	cmd := exec.Command("git", "-C", dest, "rev-parse", "--path-format=absolute", "--git-dir")
	cmd.Env = gitEnv()
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// TestCleanRefusesPendingAutostash: an autostash merge leaves a clean status, so Clean must check MERGE_HEAD itself.
func TestCleanRefusesPendingAutostash(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	dest, err := Create(repo, "autostashed", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	gitDir := gitDirOfForTest(t, dest)
	// Simulate an interrupted `git merge --autostash`: both markers present, tree clean.
	if err := os.WriteFile(filepath.Join(gitDir, "MERGE_HEAD"), []byte(headOf(dest)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "MERGE_AUTOSTASH"), []byte("deadbeef\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := Clean(repo, "autostashed", false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Removed {
		t.Fatal("Clean: want refusal while a merge with a pending autostash restore is in progress")
	}
	if !strings.Contains(result.Reason, "autostash") && !strings.Contains(result.Reason, "merge") {
		t.Errorf("Reason = %q, want it to mention the in-progress merge/autostash", result.Reason)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatal("worktree (and its only reference to the stashed edits) must survive a refused clean")
	}
}

// TestIsLockedPropagatesNonNotExistStatError: a permission-denied stat must propagate, never read as unlocked.
func TestIsLockedPropagatesNonNotExistStatError(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("permission checks don't apply when running as root")
	}
	repo := testRepo(t)
	dest, err := Create(repo, "permcheck", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	gitDir := gitDirOfForTest(t, dest)
	if err := os.Chmod(gitDir, 0o000); err != nil {
		t.Fatal(err)
	}
	// TempDir cleanup needs this back
	t.Cleanup(func() { _ = os.Chmod(gitDir, 0o755) })

	locked, lockErr := isLockedAt(gitDir)
	if lockErr == nil {
		t.Fatalf("isLockedAt: want a propagated error for a permission-denied stat, got locked=%v, nil error", locked)
	}
}

// TestCleanRefusesInUseAndDryRunReportsIt: Clean refuses an InUseBy-busy worktree in both real and dry-run calls.
func TestCleanRefusesInUseAndDryRunReportsIt(t *testing.T) {
	repo := testRepo(t)
	dest, err := Create(repo, "busy", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	stubProcesses(t, func(dir string) ([]Proc, error) {
		return []Proc{{PID: 999999, Comm: "fakeproc"}}, nil
	})

	dry, err := Clean(repo, "busy", true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.Removed {
		t.Fatal("dry-run must report refusal for a busy worktree, not eligibility")
	}
	if !strings.Contains(dry.Reason, "999999") {
		t.Errorf("dry-run Reason = %q, want the busy pid named", dry.Reason)
	}

	real, err := Clean(repo, "busy", false)
	if err != nil {
		t.Fatal(err)
	}
	if real.Removed {
		t.Fatal("want refusal for a busy worktree")
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatal("worktree should still exist after a refused clean")
	}
}

// TestCleanAllSkipsBusyEntryButRemovesOthers: a busy refusal must not abort the sweep.
func TestCleanAllSkipsBusyEntryButRemovesOthers(t *testing.T) {
	repo := testRepo(t)
	busyDest, err := Create(repo, "busyall", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Create(repo, "freeall", CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	stubProcesses(t, func(dir string) ([]Proc, error) {
		if paths.Within(busyDest, dir) {
			return []Proc{{PID: 999999, Comm: "fakeproc"}}, nil
		}
		return nil, nil
	})

	results, err := CleanAll(repo, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if !r.Removed && !strings.Contains(r.Reason, "999999") {
			t.Errorf("refused entry Reason = %q, want the busy pid named", r.Reason)
		}
	}
	requireOneRemovedOneRefused(t, results)
	if _, err := os.Stat(busyDest); err != nil {
		t.Fatal("the busy worktree must survive clean-all")
	}
}

func TestCleanAllSkipsOrphanedEntries(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	if err := os.MkdirAll(filepath.Join(repo.Root, "stray"), 0o755); err != nil {
		t.Fatal(err)
	}
	results, err := CleanAll(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if filepath.Base(r.Path) == "stray" {
			t.Fatal("CleanAll must never touch an orphaned, unregistered directory")
		}
	}
}

func forceFixture(t *testing.T) (repo *Repo, main, dest string) {
	t.Helper()
	repo = testRepo(t)
	main = repo.Main
	dest, err := Create(repo, "force", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	commitIn(t, dest, "commit", "--allow-empty", "-q", "-m", "unmerged")
	if err := os.WriteFile(filepath.Join(dest, "scratch.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo, main, dest
}

func TestForceCleanDiscardsDirtyUnmergedAndReports(t *testing.T) {
	t.Parallel()
	repo, main, dest := forceFixture(t)
	var got []DiscardSummary
	res, err := CleanForce(repo, "force", false, func(s DiscardSummary) { got = append(got, s) })
	if err != nil || !res.Removed || !res.BranchDeleted {
		t.Fatalf("want removed+branch deleted: %+v err=%v", res, err)
	}
	if len(got) != 1 || got[0].Dirty != 1 || got[0].Unmerged != 1 || got[0].Branch != "worktree-force" {
		t.Fatalf("summary = %+v", got)
	}
	if _, err := os.Stat(dest); err == nil {
		t.Fatal("dir still exists")
	}
	if branchExists(main, "worktree-force") {
		t.Fatal("branch still exists")
	}
}

func TestForceCleanDryRunReportsButKeeps(t *testing.T) {
	t.Parallel()
	repo, main, dest := forceFixture(t)
	called := 0
	res, err := CleanForce(repo, "force", true, func(DiscardSummary) { called++ })
	if err != nil || !res.Removed || called != 1 {
		t.Fatalf("dry-run: %+v err=%v called=%d", res, err, called)
	}
	if _, err := os.Stat(dest); err != nil || !branchExists(main, "worktree-force") {
		t.Fatal("dry-run must not remove anything")
	}
}

func TestForceCleanRefusesInUse(t *testing.T) {
	repo, main, dest := forceFixture(t)
	stubProcesses(t, func(string) ([]Proc, error) { return []Proc{{PID: 999999, Comm: "fakeproc"}}, nil })
	called := false
	res, err := CleanForce(repo, "force", false, func(DiscardSummary) { called = true })
	if err != nil {
		t.Fatal(err)
	}
	if res.Removed || !strings.Contains(res.Reason, "999999") {
		t.Fatalf("want in-use refusal naming pid, got %+v", res)
	}
	if called {
		t.Error("nothing should be reported as discarded when refused")
	}
	if _, err := os.Stat(dest); err != nil || !branchExists(main, "worktree-force") {
		t.Fatal("refused force must leave worktree and branch")
	}
}

func TestForceCleanNeverRemovesMainCheckout(t *testing.T) {
	t.Parallel()
	repo, main, _ := forceFixture(t)
	if !isMainCheckout(repo, main) {
		t.Fatal("isMainCheckout must recognise the main checkout")
	}
	for _, name := range []string{"..", ".", filepath.Base(main), "../" + filepath.Base(main)} {
		res, err := CleanForce(repo, name, false, nil)
		if err == nil && res.Removed {
			t.Errorf("name %q: main checkout removed", name)
		}
	}
	if _, err := os.Stat(filepath.Join(main, ".git")); err != nil {
		t.Fatalf("main damaged: %v", err)
	}
}

func TestContextAwareWorktreeLookupsReturnCancellation(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	wt, err := Create(repo, "feature", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := resolveWorktree(ctx, repo, filepath.Base(wt)); !errors.Is(err, context.Canceled) {
		t.Fatalf("resolveWorktree error = %v, want context.Canceled", err)
	}
	if _, err := ownsWorktree(ctx, repo, wt); !errors.Is(err, context.Canceled) {
		t.Fatalf("ownsWorktree error = %v, want context.Canceled", err)
	}
	if _, err := headOfContext(ctx, wt); !errors.Is(err, context.Canceled) {
		t.Fatalf("headOfContext error = %v, want context.Canceled", err)
	}
}

// promote entered with an already-cancelled context returns at once without taking the lock or touching repo.Main.
func TestPromoteCancelledContextNeverMovesMain(t *testing.T) {
	landFixtureLockEnv(t)
	repo, main, wt := preflightFixtureSetup(t)
	landFixtureWrite(t, wt, "g.txt", "feature only\n", "feature advances")
	mainBefore := headOf(main)

	plan, err := Preflight(context.Background(), repo, "feature", "")
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if _, err := integrateTarget(context.Background(), plan); err != nil {
		t.Fatalf("integrateTarget: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := promoteOnly(ctx, repo, plan); err == nil {
		t.Fatal("promote: want an error for an already-cancelled context")
	}
	if headOf(main) != mainBefore {
		t.Fatalf("main HEAD = %s, want unchanged %s — a cancelled ctx must never move it", headOf(main), mainBefore)
	}
}

// A cancellation after every recheck has passed must still stop promoteLocked before the apply.
func TestPromoteCancelledAfterChecksStillRefusesLand(t *testing.T) {
	landFixtureLockEnv(t)
	repo, main, wt := preflightFixtureSetup(t)
	landFixtureWrite(t, wt, "g.txt", "feature only\n", "feature advances")
	mainBefore := headOf(main)

	plan, err := Preflight(context.Background(), repo, "feature", "")
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if _, err := integrateTarget(context.Background(), plan); err != nil {
		t.Fatalf("integrateTarget: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	orig := runGit
	canceled, diffAfterCancel := false, false
	runGit = func(ctx2 context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
		diffAfterCancel = diffAfterCancel || canceled && slices.Contains(args, "diff")
		out, err := orig(ctx2, dir, extraEnv, args...)
		if slices.Contains(args, "--is-ancestor") {
			canceled = true
			cancel() // the last recheck before the apply
		}
		return out, err
	}
	defer func() { runGit = orig }()

	if _, err := promoteOnly(ctx, repo, plan); !errors.Is(err, context.Canceled) || diffAfterCancel {
		t.Fatalf("promote: err = %v, diff after cancel = %v; want context.Canceled and no apply attempt", err, diffAfterCancel)
	}
	if _, err := os.Stat(filepath.Join(main, "g.txt")); err == nil || headOf(main) != mainBefore {
		t.Fatalf("main HEAD = %s, want unchanged %s", headOf(main), mainBefore)
	}
}

// A mid-poll cancel returns promptly with the operation and worktree preserved, and a later --resume still succeeds.
func TestResolvePollingCancelledReturnsPromptlyPreservingStateThenResumeSucceeds(t *testing.T) {
	repo, main, wt, plan := resolveFixtureConflictSetup(t)
	mainBefore := headOf(main)
	// long enough that a real timeout would never fire first
	resolveFixtureFakeClock(t, time.Minute)

	materialized, err := materializeConflict(context.Background(), plan)
	if err != nil {
		t.Fatalf("materializeConflict: %v", err)
	}
	if materialized.Phase != "conflict" {
		t.Fatalf("materialized.Phase = %q, want %q", materialized.Phase, "conflict")
	}

	op := &Operation{
		ID:                "op-cancel-poll",
		Repo:              repo.Main,
		Worktree:          filepath.Base(wt),
		ConflictPaths:     []string{"f.txt"},
		TargetRef:         plan.TargetRef,
		TargetOID:         plan.TargetOID,
		OriginalSourceOID: plan.SourceOID,
		Phase:             "resolving",
		StartedAt:         nowFn(),
		Deadline:          nowFn().Add(time.Minute),
		Agent:             "claude",
		AgentExitOK:       true,
	}
	if err := SaveOperation(op); err != nil {
		t.Fatalf("SaveOperation: %v", err)
	}
	reloaded := resolveCancelledPoll(t, repo, plan, op, wt)
	landFixtureAssertMainUntouched(t, main, mainBefore)
	resolveResumeAfterCancel(t, repo, plan, reloaded, wt)
}

// resolveCancelledPoll resumes op with a cancelled context, asserts prompt return and preserved state, reloads op.
func resolveCancelledPoll(t *testing.T, repo *Repo, plan *LandPlan, op *Operation, wt string) *Operation {
	t.Helper()
	// The worktree is still mid-merge, so only the context cancellation can end this call.
	ctx, cancel := context.WithCancel(context.Background())
	// already cancelled: the very first loop iteration's ctx.Err() check must fire
	cancel()

	origSleep, sleeps := sleepFn, 0
	sleepFn = func(time.Duration) { sleeps++ }
	t.Cleanup(func() { sleepFn = origSleep })
	gotOp, result, err := resolveWithAgent(ctx, repo, plan, "claude", op)
	if err == nil {
		t.Fatal("ResolveWithAgent (resume, cancelled): want an error")
	}
	if result != nil {
		t.Fatalf("result = %+v, want nil on cancellation", result)
	}
	if sleeps != 0 {
		t.Fatalf("ResolveWithAgent polled %d times after cancellation, want it to stop before the first", sleeps)
	}
	if gotOp.Phase != "cancelled" {
		t.Fatalf("gotOp.Phase = %q, want %q", gotOp.Phase, "cancelled")
	}
	reloaded, loadErr := loadOperation(repo, "feature")
	if loadErr != nil || reloaded.Phase != "cancelled" {
		t.Fatalf("reloaded = %+v, err=%v, want the preserved cancelled record", reloaded, loadErr)
	}
	mh, mhErr := hasMergeHead(wt)
	if mhErr != nil {
		t.Fatal(mhErr)
	}
	if !mh {
		t.Fatal("MERGE_HEAD was cleaned up after cancellation — no automatic cleanup is permitted")
	}
	return reloaded
}

// resolveResumeAfterCancel resolves the conflict for real and asserts a live --resume finishes the job.
func resolveResumeAfterCancel(t *testing.T, repo *Repo, plan *LandPlan, reloaded *Operation, wt string) {
	t.Helper()
	// A later --resume with a live context finishes the job once the conflict is really resolved.
	if err := os.WriteFile(filepath.Join(wt, "f.txt"), []byte("resolved after cancel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	landFixtureRun(t, wt, "add", "f.txt")
	landFixtureRun(t, wt, "commit", "--no-edit")

	resumedOp, resumedResult, resumeErr := resolveWithAgent(context.Background(), repo, plan, "claude", reloaded)
	if resumeErr != nil {
		t.Fatalf("ResolveWithAgent (resume after cancel): %v", resumeErr)
	}
	if resumedResult == nil || resumedResult.Phase != "integrate" {
		t.Fatalf("resumedResult = %+v, want a completed integrate", resumedResult)
	}
	if resumedOp.Phase != "resolved" {
		t.Fatalf("resumedOp.Phase = %q, want %q", resumedOp.Phase, "resolved")
	}
}

// Clean must refuse outright, before rechecking state, while another operation holds the worktree's lease.
func TestCleanRefusesWhileWorktreeLeaseHeld(t *testing.T) {
	t.Parallel()
	repo, main, _ := preflightFixtureSetup(t)
	landFixtureWrite(t, main, "h.txt", "main advances past the merged worktree\n", "main advances")

	if err := os.MkdirAll(operationsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_, _ = paths.TryFileLock(operationLeasePath(repo.Main, "feature"), 2*time.Second, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	defer close(release)

	_, err := Clean(repo, "feature", false)
	if err == nil {
		t.Fatal("Clean: want an error while another operation holds the worktree lease")
	}
	if !strings.Contains(err.Error(), "already active") {
		t.Fatalf("err = %q, want it to report the lease conflict", err)
	}
}

func TestCleanAllDoesNotAliasNestedWorktree(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	sibling, err := Create(repo, "feature", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(repo.Root, "group", "feature")
	commitIn(t, repo.Main, "worktree", "add", "-b", "nested-feature", nested)
	results, err := CleanAll(repo, false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, result := range results {
		if result.Path == nested {
			found = true
			if result.Removed || !strings.Contains(result.Reason, "nested below") {
				t.Fatalf("nested worktree must be refused under its own path: %+v", result)
			}
		}
	}
	if !found {
		t.Fatalf("nested worktree was aliased to sibling %s: %+v", sibling, results)
	}
	if _, err := os.Stat(nested); err != nil {
		t.Fatal(err)
	}
}

func TestCherryPickedLaneIsMergedAndCleaned(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	pick, err := Create(repo, "pick", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	keep, err := Create(repo, "keep", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	laneCommit(t, pick)
	laneCommit(t, keep)
	commitIn(t, repo.Main, "cherry-pick", headOf(pick))
	entries, err := List(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if want := filepath.Base(e.Path) == "pick"; e.Merged != want {
			t.Fatalf("%s Merged = %v, want %v", e.Path, e.Merged, want)
		}
	}
	res, err := Clean(repo, "pick", false)
	if err != nil || !res.Removed || !res.BranchDeleted {
		t.Fatalf("Clean(pick) = %+v, %v; want removed with branch deleted", res, err)
	}
	if res, _ := Clean(repo, "keep", false); res.Removed {
		t.Fatal("an unpicked lane must stay")
	}
}

func laneCommit(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, filepath.Base(dir)+".txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	commitIn(t, dir, "add", ".")
	commitIn(t, dir, "commit", "-q", "-m", "lane")
}

func TestCleanContentAlreadyOnMain(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	for _, name := range []string{"collapsed", "differs", "dirty"} {
		dest, err := Create(repo, name, CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		writeCommit(t, dest, "a.txt", "a")
		writeCommit(t, dest, "b.txt", name)
		if name == "dirty" {
			if err := os.WriteFile(filepath.Join(dest, "scratch.txt"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// main gets the same net content in one commit (not patch-equivalent to the lane's)
	for name, body := range map[string]string{"a.txt": "a", "b.txt": "collapsed"} {
		if err := os.WriteFile(filepath.Join(repo.Main, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		commitIn(t, repo.Main, "add", name)
	}
	commitIn(t, repo.Main, "commit", "-q", "-m", "collapse")
	checkCleanVerdict(t, repo, "collapsed", "")
	checkCleanVerdict(t, repo, "differs", "differing: b.txt")
	checkCleanVerdict(t, repo, "dirty", "uncommitted")
}

// checkCleanVerdict previews Clean: sub "" wants eligible by content (2 files), else a refusal naming sub.
func checkCleanVerdict(t *testing.T, repo *Repo, name, sub string) {
	t.Helper()
	res, err := Clean(repo, name, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: removed=%v files=%d reason=%q", name, res.Removed, res.ContentFiles, res.Reason)
	if (sub == "") != res.Removed || !strings.Contains(res.Reason, sub) || (sub == "" && res.ContentFiles != 2) {
		t.Errorf("%s: want %q, got %+v", name, sub, res)
	}
}

func writeCommit(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	commitIn(t, dir, "add", name)
	commitIn(t, dir, "commit", "-q", "-m", "add "+name+body)
}

// laneWithCommit creates lane name and commits file in it, returning the lane directory.
func laneWithCommit(t *testing.T, repo *Repo, name, file string) string {
	t.Helper()
	dest, err := Create(repo, name, CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	writeLane(t, dest, file, name)
	commitIn(t, dest, "add", file)
	commitIn(t, dest, "commit", "-q", "-m", "feat: "+name)
	return dest
}

// TestCleanCollapsedLaneAfterLaterMainCommit: a collapsed lane stays cleanable after main moves unless it grew
func TestCleanCollapsedLaneAfterLaterMainCommit(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := testRepo(t)
	laneWithCommit(t, repo, "l1", "a.txt")
	l2 := laneWithCommit(t, repo, "l2", "b.txt")
	err := Collapse(context.Background(), repo, CollapseRequest{Collector: "col", Lanes: []string{"l1", "l2"}, Keep: true, Out: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	col, _ := resolveWorktreeBounded(repo, "col")
	commitIn(t, repo.Main, "cherry-pick", headOf(col)+"~1", headOf(col))
	for _, f := range []string{"a.txt", "b.txt"} {
		writeLane(t, repo.Main, f, "later")
		commitIn(t, repo.Main, "add", f)
	}
	commitIn(t, repo.Main, "commit", "-q", "-m", "fix: later")
	writeLane(t, l2, "c.txt", "after")
	commitIn(t, l2, "add", "c.txt")
	commitIn(t, l2, "commit", "-q", "-m", "feat: after collapse")
	if r, err := Clean(repo, "l1", false); err != nil || !r.Removed {
		t.Fatalf("collapsed lane refused: %+v %v", r, err)
	}
	if r, _ := Clean(repo, "l2", false); r.Removed || !strings.Contains(r.Reason, "not merged") {
		t.Fatalf("lane with a later commit removed or wrong reason: %+v", r)
	}
}

// TestCleanFinishedDeletesLandedBranchOnceInHead: a landed dirless branch goes once HEAD has its diff.
func TestCleanFinishedDeletesLandedBranchOnceInHead(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := testRepo(t)
	dest := laneWithCommit(t, repo, "ld", "a.txt")
	head := headOf(dest)
	if _, err := removeLanded(repo, "ld", dest, io.Discard, LedgerClose{Via: "land", LandSHA: head, Head: head}); err != nil {
		t.Fatal(err)
	}
	if _, err := CleanFinished(repo); err != nil || !branchExists(repo.Main, "worktree-ld") {
		t.Fatalf("branch must stay before its diff is in HEAD: %v", err)
	}
	commitIn(t, repo.Main, "cherry-pick", head)
	if _, err := CleanFinished(repo); err != nil || branchExists(repo.Main, "worktree-ld") {
		t.Fatalf("branch must go once its diff is in HEAD: %v", err)
	}
}

// benchMain is a repo with an origin/HEAD one commit behind, built by hand since the fixture helpers need a *testing.T.
func benchMain(b *testing.B) *Repo {
	b.Helper()
	main := paths.Canon(b.TempDir())
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", main}, args...)...)
		cmd.Env = gitEnv("GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
			"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull)
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("commit", "--allow-empty", "-q", "-m", "init")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	git("commit", "--allow-empty", "-q", "-m", "unpushed")
	return &Repo{Main: main, Root: filepath.Join(paths.Canon(b.TempDir()), "worktrees", filepath.Base(main))}
}

func BenchmarkCreate(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	repo := benchMain(b)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		i++
		if _, err := Create(repo, fmt.Sprintf("bench%d", i), CreateOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCleanFinished scans lanes that all have their own commits and stay, so each pass does the same work.
func BenchmarkCleanFinished(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	repo := benchMain(b)
	for i := range 6 {
		dest, err := Create(repo, fmt.Sprintf("lane%d", i), CreateOptions{})
		if err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dest, "work.txt"), []byte(dest), 0o600); err != nil {
			b.Fatal(err)
		}
		cmd := exec.Command("git", "-C", dest, "add", "work.txt")
		cmd.Env = gitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("add: %v: %s", err, out)
		}
		cmd = exec.Command("git", "-C", dest, "commit", "-q", "-m", "work")
		cmd.Env = gitEnv("GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("commit: %v: %s", err, out)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if res, err := CleanFinished(repo); err != nil || len(res) != 0 {
			b.Fatalf("CleanFinished = %v, %v; want nothing removed", res, err)
		}
	}
}

// benchLargeMain is benchMain plus a committed tree of files across nested dirs and a real untracked .venv.
func benchLargeMain(b *testing.B, files int) *Repo {
	b.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		b.Skip("python3 not found; the venv overlay cannot be built")
	}
	repo := benchMain(b)
	for i := range files {
		dir := filepath.Join(repo.Main, fmt.Sprintf("d%02d", i%30), fmt.Sprintf("s%02d", i/30%10), fmt.Sprintf("p%d", i/300))
		if err := os.MkdirAll(dir, 0o750); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.txt", i)), []byte(dir), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	benchGit(b, repo.Main, "add", "-A")
	benchGit(b, repo.Main, "commit", "-q", "-m", "tree")
	if out, err := exec.Command(python, "-S", "-m", "venv", "--without-pip", filepath.Join(repo.Main, ".venv")).CombinedOutput(); err != nil {
		b.Skipf("cannot build a primary .venv: %v: %s", err, out)
	}
	return repo
}

// BenchmarkCreateLarge creates lanes in a repo with thousands of files and a primary venv the lane overlays.
func BenchmarkCreateLarge(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	b.StopTimer()
	repo := benchLargeMain(b, 3000)
	b.ReportAllocs()
	b.StartTimer()
	i := 0
	for b.Loop() {
		i++
		if _, err := Create(repo, fmt.Sprintf("large%d", i), CreateOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCleanFinishedRemove removes n finished lanes per pass; the timer is stopped while they are recreated.
func BenchmarkCleanFinishedRemove(b *testing.B) {
	for _, n := range []int{1, 4} {
		b.Run(fmt.Sprintf("lanes=%d", n), func(b *testing.B) {
			b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
			repo := benchMain(b)
			b.ReportAllocs()
			round := 0
			for b.Loop() {
				b.StopTimer()
				round++
				for j := range n {
					name := fmt.Sprintf("r%dl%d", round, j)
					dest, err := Create(repo, name, CreateOptions{})
					if err != nil {
						b.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dest, name+".txt"), []byte(name), 0o600); err != nil {
						b.Fatal(err)
					}
					benchGit(b, dest, "add", name+".txt")
					benchGit(b, dest, "commit", "-q", "-m", "work")
					benchGit(b, repo.Main, "cherry-pick", headOf(dest))
				}
				b.StartTimer()
				res, err := CleanFinished(repo)
				if err != nil {
					b.Fatal(err)
				}
				if removed := countRemoved(res); removed != n {
					b.Fatalf("CleanFinished removed %d lanes, want %d: %+v", removed, n, res)
				}
			}
		})
	}
}

func countRemoved(res []CleanResult) int {
	n := 0
	for _, r := range res {
		if r.Removed {
			n++
		}
	}
	return n
}

// TestCleanIdleRemovesOnlyEligiblePrefixLanes: only an idle, clean, merged lane under the repo root named prefix* goes.
func TestCleanIdleRemovesOnlyEligiblePrefixLanes(t *testing.T) {
	repo := testRepo(t)
	mk := func(name string) string {
		t.Helper()
		dest, err := Create(repo, name, CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return dest
	}
	idle := mk("quick-idle")
	active := mk("quick-active")
	dirty := mk("quick-dirty")
	unmerged := mk("quick-unmerged")
	other := mk("other")
	if err := os.WriteFile(filepath.Join(dirty, "scratch.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	commitIn(t, unmerged, "commit", "--allow-empty", "-q", "-m", "unmerged")
	outside := filepath.Join(paths.Canon(t.TempDir()), "quick-outside")
	commitIn(t, repo.Main, "worktree", "add", "-q", "-b", "outside", outside)
	stubProcesses(t, func(dir string) ([]Proc, error) {
		if filepath.Base(dir) == "quick-active" {
			return []Proc{{PID: 999999, Comm: "fakeproc"}}, nil
		}
		return nil, nil
	})

	CleanIdle(repo, "quick-")

	if _, err := os.Stat(idle); !os.IsNotExist(err) {
		t.Errorf("idle merged quick lane should be removed, stat err %v", err)
	}
	for name, dir := range map[string]string{"active": active, "dirty": dirty, "unmerged": unmerged, "nonmatching": other, "outside": outside} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s lane must survive CleanIdle: %v", name, err)
		}
	}
}
