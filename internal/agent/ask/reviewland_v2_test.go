package ask

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/review"
)

func runGitV2(t *testing.T, dir string, args ...string) string {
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

func initV2ReviewRepo(t *testing.T) (mainDir string, store *lane.Store) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("WORKTREE_ROOT", filepath.Join(tmp, "wt"))
	t.Setenv(adapter.EngineEnv, "v2")
	mainDir = filepath.Join(tmp, "repo")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitV2(t, mainDir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainDir, "go.mod"), []byte("module example.com/v2review\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, "smoke.go"), []byte("package v2review\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, "smoke_test.go"), []byte("package v2review\n\nimport \"testing\"\n\nfunc TestSmoke(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainDir, "shared.txt"), []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitV2(t, mainDir, "add", ".")
	runGitV2(t, mainDir, "commit", "-q", "-m", "init")
	var err error
	if store, err = lane.OpenStore(mainDir); err != nil {
		t.Fatal(err)
	}
	return mainDir, store
}

func makeV2Lane(t *testing.T, store *lane.Store, name, file, body string) string {
	t.Helper()
	ctx := context.Background()
	res, err := store.Create(ctx, lane.CreateOptions{Name: name, SyncSeed: true})
	if err != nil {
		t.Fatalf("create lane %s: %v", name, err)
	}
	if err := os.WriteFile(filepath.Join(res.Path, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitV2(t, res.Path, "add", file)
	runGitV2(t, res.Path, "commit", "-q", "-m", "edit "+name)
	return res.Path
}

func TestSyncBaseIntoLaneV2Linear(t *testing.T) {
	mainDir, store := initV2ReviewRepo(t)
	lanePath := makeV2Lane(t, store, "feat-linear", "a.txt", "a\n")
	// Advance main on a disjoint file while the lane exists.
	if err := os.WriteFile(filepath.Join(mainDir, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitV2(t, mainDir, "add", "b.txt")
	runGitV2(t, mainDir, "commit", "-q", "-m", "advance main")

	orig, _ := os.Getwd()
	if err := os.Chdir(lanePath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })

	if err := syncBaseIntoLane(context.Background(), "main"); err != nil {
		t.Fatalf("syncBaseIntoLane v2: %v", err)
	}
	parents := strings.Fields(runGitV2(t, lanePath, "rev-list", "--parents", "-n", "1", "HEAD"))
	if len(parents) != 2 {
		t.Fatalf("expected linear 1-parent commit after v2 sync, got %v", parents)
	}
	mainHead := runGitV2(t, mainDir, "rev-parse", "main")
	if parents[1] != mainHead {
		t.Fatalf("parent = %s, want main HEAD %s", parents[1], mainHead)
	}
	baseRef, err := gitx.New(lanePath).RevParse(context.Background(), refs.WorktreeBaseRef)
	if err != nil || baseRef != mainHead {
		t.Fatalf("worktree-base = %q (%v), want %s", baseRef, err, mainHead)
	}
}

func TestLandReviewLoopV2AndConflictRecovery(t *testing.T) {
	mainDir, store := initV2ReviewRepo(t)
	laneA := makeV2Lane(t, store, "lane-a", "shared.txt", "from-a\n")
	laneB := makeV2Lane(t, store, "lane-b", "disjoint.txt", "from-b\n")
	laneC := makeV2Lane(t, store, "lane-c", "shared.txt", "from-c\n")

	ctx := context.Background()
	loopFor := func(dir string) *reviewLoop {
		return &reviewLoop{
			o:     ReviewLoopOptions{Land: true, ResolveAgent: "gemini"},
			root:  dir,
			cwd:   dir,
			fixer: "gemini",
			st:    reviewFile{ID: "review-test", Rounds: []reviewRound{{N: 1, Reviewers: []reviewerRun{{Agent: "gemini"}}}}},
		}
	}

	// Land A and B cleanly onto main through Lanes v2 train without index races.
	for _, dir := range []string{laneA, laneB} {
		if err := landReviewLoop(ctx, loopFor(dir)); err != nil {
			t.Fatalf("land %s: %v", filepath.Base(dir), err)
		}
	}
	// Verify patch-id verdict was recorded in refs/notes/lanes-review.
	if oid, err := gitx.New(mainDir).RevParse(ctx, review.NotesRef); err != nil || oid == "" {
		t.Fatalf("expected %s ref after v2 review land, got %q (%v)", review.NotesRef, oid, err)
	}

	// Lane C conflicts with Lane A on shared.txt: resolver runs strictly in ResolverDir and lands cleanly.
	var resolvedDir string
	origResolver := v2ConflictResolver
	v2ConflictResolver = func(_ context.Context, resDir, agentName string, files []string) error {
		resolvedDir = resDir
		if resDir == mainDir || resDir == laneC {
			t.Errorf("resolver must run in isolated ResolverDir, got %s", resDir)
		}
		if agentName != "gemini" || len(files) != 1 || files[0] != "shared.txt" {
			t.Errorf("unexpected resolver inputs: agent=%s files=%v", agentName, files)
		}
		return os.WriteFile(filepath.Join(resDir, "shared.txt"), []byte("from-a+c\n"), 0o644)
	}
	t.Cleanup(func() { v2ConflictResolver = origResolver })

	if err := landReviewLoop(ctx, loopFor(laneC)); err != nil {
		t.Fatalf("land conflicting lane-c: %v", err)
	}
	if resolvedDir == "" {
		t.Fatal("expected isolated conflict resolver to run for lane-c")
	}
	if _, err := os.Stat(resolvedDir); !os.IsNotExist(err) {
		t.Errorf("resolver worktree %s was not cleaned up", resolvedDir)
	}
	gotShared := runGitV2(t, mainDir, "show", "main:shared.txt")
	if gotShared != "from-a+c" {
		t.Fatalf("main:shared.txt = %q, want %q", gotShared, "from-a+c")
	}
	gotDisjoint := runGitV2(t, mainDir, "show", "main:disjoint.txt")
	if gotDisjoint != "from-b" {
		t.Fatalf("main:disjoint.txt = %q, want %q", gotDisjoint, "from-b")
	}
}
