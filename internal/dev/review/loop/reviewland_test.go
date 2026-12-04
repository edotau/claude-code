package loop

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/review"
	"github.com/edotau/claude-code/internal/lanes/train"
	"github.com/edotau/claude-code/internal/platform/hosttest"
)

var (
	laneTplOnce sync.Once
	laneTplDir  string
	laneTplErr  error
)

func runLaneGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initLaneReviewRepo(t *testing.T) (mainDir string, store *lane.Store) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("WORKTREE_ROOT", filepath.Join(tmp, "wt"))
	laneTplOnce.Do(func() { laneTplDir, laneTplErr = buildLaneReviewTemplate() })
	if laneTplErr != nil {
		t.Fatal(laneTplErr)
	}
	mainDir = filepath.Join(tmp, "repo")
	if err := hosttest.CopyTree(laneTplDir, mainDir); err != nil {
		t.Fatal(err)
	}
	var err error
	if store, err = lane.OpenStore(mainDir); err != nil {
		t.Fatal(err)
	}
	return mainDir, store
}

func buildLaneReviewTemplate() (string, error) {
	dir, err := os.MkdirTemp("", "lanereview-tpl-*")
	if err != nil {
		return "", err
	}
	files := map[string]string{
		"go.mod": "module example.com/lanereview\n\ngo 1.24\n", "smoke/smoke.go": "package smoke\n",
		"smoke/smoke_test.go": "package smoke\n\nimport \"testing\"\n\nfunc TestSmoke(t *testing.T) {}\n", "shared.txt": "line1\n",
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			_ = os.RemoveAll(dir)
			return "", err
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			_ = os.RemoveAll(dir)
			return "", err
		}
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		// repo identity for the land's own cherry-pick, whose git env drops GIT_*; a container has no GECOS name
		{"config", "user.name", "test"},
		{"config", "user.email", "test@example.com"},
		{"add", "."},
		{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgSign=false", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "init"},
	} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir, nil
}

func makeReviewLane(t *testing.T, store *lane.Store, name, file, body string) string {
	t.Helper()
	ctx := context.Background()
	res, err := store.Create(ctx, lane.CreateOptions{Name: name, SyncSeed: true})
	if err != nil {
		t.Fatalf("create lane %s: %v", name, err)
	}
	if err := os.WriteFile(filepath.Join(res.Path, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	runLaneGit(t, res.Path, "add", file)
	runLaneGit(t, res.Path, "commit", "-q", "-m", "edit "+name)
	return res.Path
}

func TestSyncBaseIntoLaneLinear(t *testing.T) {
	mainDir, store := initLaneReviewRepo(t)
	lanePath := makeReviewLane(t, store, "feat-linear", "a.txt", "a\n")
	// Advance main on a disjoint file while the lane exists.
	if err := os.WriteFile(filepath.Join(mainDir, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runLaneGit(t, mainDir, "add", "b.txt")
	runLaneGit(t, mainDir, "commit", "-q", "-m", "advance main")

	orig, _ := os.Getwd()
	if err := os.Chdir(lanePath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })

	if err := syncBaseIntoLane(context.Background(), "main"); err != nil {
		t.Fatalf("syncBaseIntoLane: %v", err)
	}
	parents := strings.Fields(runLaneGit(t, lanePath, "rev-list", "--parents", "-n", "1", "HEAD"))
	if len(parents) != 2 {
		t.Fatalf("expected linear 1-parent commit after sync, got %v", parents)
	}
	mainHead := runLaneGit(t, mainDir, "rev-parse", "main")
	if parents[1] != mainHead {
		t.Fatalf("parent = %s, want main HEAD %s", parents[1], mainHead)
	}
	baseRef, err := gitx.New(lanePath).RevParse(context.Background(), refs.WorktreeBaseRef)
	if err != nil || baseRef != mainHead {
		t.Fatalf("worktree-base = %q (%v), want %s", baseRef, err, mainHead)
	}
}

func laneTestLoop(dir string) *reviewLoop {
	return &reviewLoop{
		o:     ReviewLoopOptions{Land: true, ResolveAgent: "gemini"},
		root:  dir,
		cwd:   dir,
		fixer: "gemini",
		st:    reviewFile{ID: "review-test", Rounds: []reviewRound{{N: 1, Reviewers: []reviewerRun{{Agent: "gemini"}}}}},
	}
}

func TestLandReviewLoopAndConflictRecovery(t *testing.T) {
	mainDir, store := initLaneReviewRepo(t)
	laneA := makeReviewLane(t, store, "lane-a", "shared.txt", "from-a\n")
	laneB := makeReviewLane(t, store, "lane-b", "disjoint.txt", "from-b\n")
	laneC := makeReviewLane(t, store, "lane-c", "shared.txt", "from-c\n")

	ctx := context.Background()
	for _, dir := range []string{laneA, laneB} {
		if err := landReviewLoop(ctx, laneTestLoop(dir)); err != nil {
			t.Fatalf("land %s: %v", filepath.Base(dir), err)
		}
	}
	if entries, err := refs.ListPrefix(ctx, mainDir, review.VerdictRefPrefix); err != nil || len(entries) == 0 {
		t.Fatalf("expected %s ref after review land, got %d (%v)", review.VerdictRefPrefix, len(entries), err)
	}

	var resolvedDir string
	origResolver := laneConflictResolver
	laneConflictResolver = func(_ context.Context, resDir, agentName string, files []string) error {
		resolvedDir = resDir
		if resDir == mainDir || resDir == laneC || agentName != "gemini" || len(files) != 1 || files[0] != "shared.txt" {
			t.Errorf("unexpected resolver call: dir=%s agent=%s files=%v", resDir, agentName, files)
		}
		return os.WriteFile(filepath.Join(resDir, "shared.txt"), []byte("from-a+c\n"), 0o644)
	}
	t.Cleanup(func() { laneConflictResolver = origResolver })

	if err := landReviewLoop(ctx, laneTestLoop(laneC)); err != nil {
		t.Fatalf("land conflicting lane-c: %v", err)
	}
	if resolvedDir == "" {
		t.Fatal("expected isolated conflict resolver to run for lane-c")
	}
	if _, err := os.Stat(resolvedDir); !os.IsNotExist(err) {
		t.Errorf("resolver worktree %s was not cleaned up", resolvedDir)
	}
	if got := runLaneGit(t, mainDir, "show", "main:shared.txt"); got != "from-a+c" {
		t.Fatalf("main:shared.txt = %q, want %q", got, "from-a+c")
	}
	if got := runLaneGit(t, mainDir, "show", "main:disjoint.txt"); got != "from-b" {
		t.Fatalf("main:disjoint.txt = %q, want %q", got, "from-b")
	}
}

func TestResolveLaneConflictDoesNotStampEditedDiff(t *testing.T) {
	mainDir, store := initLaneReviewRepo(t)
	ctx := context.Background()
	laneA := makeReviewLane(t, store, "lane-a", "shared.txt", "from-a\n")
	laneB := makeReviewLane(t, store, "lane-b", "shared.txt", "from-b\n")
	cfg := train.Config{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir,
		NoVerify: true, SkipReviewCheck: true,
	}
	mustEnqueueLane(t, ctx, cfg, "lane-a", runLaneGit(t, laneA, "rev-parse", "HEAD"))
	tipB := runLaneGit(t, laneB, "rev-parse", "HEAD")
	st := review.NewStore(mainDir)
	mustRecordLaneClean(t, ctx, st, laneBaseOID(ctx, laneB, mainDir, tipB), tipB)
	res := mustEnqueueLane(t, ctx, cfg, "lane-b", tipB)
	if len(res.Ejected) != 1 || !RecoverableEjection(res.Ejected[0], tipB) {
		t.Fatalf("expected recoverable conflict ejection, got %+v", res)
	}
	orig := laneConflictResolver
	laneConflictResolver = func(_ context.Context, resDir, _ string, _ []string) error {
		return os.WriteFile(filepath.Join(resDir, "shared.txt"), []byte("from-a+b\n"), 0o644)
	}
	t.Cleanup(func() { laneConflictResolver = orig })
	resolvedTip, err := ResolveLaneConflict(ctx, mainDir, laneB, tipB, "gemini", res.Ejected[0])
	if err != nil {
		t.Fatalf("ResolveLaneConflict: %v", err)
	}
	newPID := mustPatchID(t, ctx, st, runLaneGit(t, mainDir, "rev-parse", "main"), resolvedTip)
	if _, found, err := st.Recorded(ctx, newPID); err != nil || found {
		t.Fatalf("modified conflict resolution must not be stamped clean: found=%v err=%v", found, err)
	}
}

func mustEnqueueLane(t *testing.T, ctx context.Context, cfg train.Config, name, tip string) train.EnqueueResult {
	t.Helper()
	res, err := train.EnqueueAndRun(ctx, cfg, name, tip)
	if err != nil {
		t.Fatalf("enqueue %s: %v", name, err)
	}
	return res
}

func mustPatchID(t *testing.T, ctx context.Context, st *review.Store, base, tip string) string {
	t.Helper()
	pid, err := st.PatchID(ctx, base, tip)
	if err != nil || pid == "" {
		t.Fatalf("patch id %s..%s: %q %v", base, tip, pid, err)
	}
	return pid
}

func mustRecordLaneClean(t *testing.T, ctx context.Context, st *review.Store, base, tip string) {
	t.Helper()
	pid := mustPatchID(t, ctx, st, base, tip)
	if err := st.Record(ctx, tip, review.Verdict{PatchID: pid, Clean: true, Round: 1, CommitOID: tip}); err != nil {
		t.Fatalf("record verdict: %v", err)
	}
}
