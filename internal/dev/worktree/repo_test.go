package worktree

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/dev/worktree/worktreetest"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// repoCopy builds the named template repo once (build fills it after hosttest.RepoAt) and returns a fresh copy of it.
func repoCopy(t *testing.T, name string, once *sync.Once, build func(tmpl string)) string {
	t.Helper()
	tmpl := filepath.Join(ensureFixtureRoot(t), name)
	once.Do(func() {
		hosttest.RepoAt(t, tmpl)
		if build != nil {
			build(tmpl)
		}
	})
	dir := filepath.Join(paths.Canon(t.TempDir()), fmt.Sprintf("repo%d", fixtureSeq.Add(1)))
	copyFixtureTree(t, tmpl, dir)
	return dir
}

var gitRepoOnce sync.Once

// gitRepo makes a fresh git repo with one commit, env wired so every git invocation has an identity.
func gitRepo(t *testing.T) string { return repoCopy(t, "gitrepo", &gitRepoOnce, nil) }

// gitRun runs git -C dir with a fixed identity, failing the test on error; the one runner for fixture history.
func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv(
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// failGit makes runGit return err for calls whose args match, and run the real git for every other call.
func failGit(t *testing.T, match func(args []string) bool, err error) {
	t.Helper()
	original := runGit
	t.Cleanup(func() { runGit = original })
	runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		if match(args) {
			return nil, err
		}
		return original(ctx, dir, env, args...)
	}
}

// scriptGit replaces runGit with a scripted answer, recording each call's args; no repo is touched.
func scriptGit(t *testing.T, out string, err error) *[][]string {
	t.Helper()
	original := runGit
	t.Cleanup(func() { runGit = original })
	var calls [][]string
	runGit = func(_ context.Context, _ string, _ []string, args ...string) ([]byte, error) {
		calls = append(calls, args)
		return []byte(out), err
	}
	return &calls
}

// testRepo builds an isolated Repo with its own worktree root without mutating HOME.
func testRepo(t *testing.T) *Repo {
	t.Helper()
	main := gitRepo(t)
	root := paths.Canon(t.TempDir())
	return &Repo{Main: main, Root: filepath.Join(root, "worktrees", filepath.Base(main))}
}

func TestResolveRepoFromMainSubdirAndLinkedWorktree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	main := gitRepo(t)

	repo, err := ResolveRepo(main)
	if err != nil {
		t.Fatalf("ResolveRepo(main): %v", err)
	}
	if repo.Main != main {
		t.Fatalf("Main = %q, want %q", repo.Main, main)
	}
	// worktreeRoot canonicalizes HOME
	canon, _ := filepath.EvalSymlinks(home)
	wantRoot := filepath.Join(canon, "worktrees", filepath.Base(main))
	if repo.Root != wantRoot {
		t.Fatalf("Root = %q, want %q", repo.Root, wantRoot)
	}

	// From a subdirectory of main, identity must still resolve to main.
	sub := filepath.Join(main, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if repo2, err := ResolveRepo(sub); err != nil || repo2.Main != main {
		t.Fatalf("ResolveRepo(sub) = %+v, %v", repo2, err)
	}

	// From inside a linked worktree, identity must also resolve to the same main.
	linked, err := Create(repo, "linked", CreateOptions{})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if repo3, err := ResolveRepo(linked); err != nil || repo3.Main != main {
		t.Fatalf("ResolveRepo(linked) = %+v, %v", repo3, err)
	}
}

func TestResolveRepoNonGitDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	notRepo := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(notRepo))
	if _, err := ResolveRepo(notRepo); err == nil {
		t.Fatal("want error for non-git directory")
	}
}

func TestResolveWorktreeRejectsTraversalAndBadNames(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	for _, name := range []string{"", ".", "..", "a/b", "a\\b", "../escape"} {
		if _, err := resolveWorktreeBounded(repo, name); err == nil {
			t.Errorf("name %q: want error, got nil", name)
		}
	}
}

func TestResolveWorktreeAcceptsUnusualButSafeNames(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	for _, name := range []string{"has space", "dots.and.more", "unicode-éé", "UPPER-case_123", "feat-x", "..-escape"} {
		dest, err := resolveWorktreeBounded(repo, name)
		if err != nil {
			t.Errorf("name %q: unexpected error %v", name, err)
			continue
		}
		if filepath.Dir(dest) != repo.Root {
			t.Errorf("name %q: dest %q not under root %q", name, dest, repo.Root)
		}
	}
}

func TestResolveWorktreeForeignRepoCollision(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	// A directory occupying the destination that IS a git repo, but not a worktree of repo.Main.
	other := gitRepo(t)
	dest := filepath.Join(repo.Root, "other")
	if err := os.MkdirAll(repo.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, dest); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveWorktreeBounded(repo, "other"); err == nil {
		t.Fatal("want collision error for a foreign repo occupying the name")
	}
}

func TestResolveWorktreeSymlinkAtDestination(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Parallel()
	repo := testRepo(t)
	if err := os.MkdirAll(repo.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	dest := filepath.Join(repo.Root, "link")
	if err := os.Symlink(target, dest); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveWorktreeBounded(repo, "link"); err == nil {
		t.Fatal("want error for a symlink at the destination")
	}
}

func TestCleanAtRefusesSymlinkedDest(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Parallel()
	repo := testRepo(t)
	if err := os.MkdirAll(repo.Root, 0o755); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(repo.Root, "swapped")
	if err := os.Symlink(target, dest); err != nil {
		t.Fatal(err)
	}
	if _, err := cleanAtWith(repo, "swapped", dest, false, nil, LedgerClose{Via: "clean"}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("cleanAt on a symlinked dest: err = %v, want a symlink refusal", err)
	}
	if _, err := os.Stat(filepath.Join(target, "keep")); err != nil {
		t.Fatalf("symlink target was touched: %v", err)
	}
}

func TestResolveWorktreeResumesExisting(t *testing.T) {
	t.Parallel()
	repo := testRepo(t)
	dest, err := Create(repo, "resume", CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	again, err := resolveWorktreeBounded(repo, "resume")
	if err != nil {
		t.Fatalf("ResolveWorktree on existing worktree: %v", err)
	}
	if again != dest {
		t.Fatalf("got %q, want %q", again, dest)
	}
}

func TestRootUsesMainBasename(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	got := Root("/some/path/myrepo")
	// worktreeRoot canonicalizes HOME
	home, _ = filepath.EvalSymlinks(home)
	want := filepath.Join(home, "worktrees", "myrepo")
	if got != want {
		t.Fatalf("Root = %q, want %q", got, want)
	}
}

func TestRootDropsLeadingDotAndKeepsLegacy(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root, legacy := Root("/some/path/.claude"), legacyRoot("/some/path/.claude")
	if filepath.Base(root) != "claude" || filepath.Base(legacy) != ".claude" || legacyRoot("/some/path/repo") != "" {
		t.Fatalf("Root = %q, legacy = %q", root, legacy)
	}
	repo := &Repo{Main: "/some/path/.claude", Root: root, Legacy: legacy}
	if !repo.holds(root) || !repo.holds(legacy) || repo.holds(filepath.Dir(root)) {
		t.Fatalf("holds must accept both roots only: %+v", repo)
	}
}

func TestLegacyLaneResolutionAndDuplicate(t *testing.T) {
	repo := testRepo(t)
	repo.Legacy = repo.Root
	repo.Root = filepath.Join(t.TempDir(), "new root")
	dest, err := Create(repo, "old lane", CreateOptions{Branch: "old-lane"})
	if err != nil {
		t.Fatal(err)
	}
	repo.Root, repo.Legacy = repo.Legacy, repo.Root
	got, err := resolveWorktreeBounded(repo, "old lane")
	if err != nil || got != dest {
		t.Fatalf("legacy resolution: %q, %v", got, err)
	}
	entries, err := List(repo)
	if err != nil || len(entries) != 1 || !paths.SamePath(entries[0].Path, dest) {
		t.Fatalf("legacy list: %v, %v", entries, err)
	}
	if err := os.MkdirAll(filepath.Join(repo.Root, "old lane"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveWorktreeBounded(repo, "old lane"); err == nil {
		t.Fatal("duplicate name accepted")
	}
}

func TestWorktreeRootUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// worktreeRoot canonicalizes HOME
	home, _ = filepath.EvalSymlinks(home)
	if got, want := worktreeRoot(), filepath.Join(home, "worktrees"); got != want {
		t.Fatalf("worktreeRoot = %q, want %q", got, want)
	}
}

// detachedHead is a minimal repo whose main checkout is in detached-HEAD state.
func detachedHead(t *testing.T) string {
	t.Helper()
	dir := gitRepo(t)
	// the template commit is empty, so detaching is just HEAD naming the sha: no rev-parse or checkout spawn
	hosttest.WriteRel(t, dir, ".git/HEAD", readRef(t, dir, "refs/heads/main")+"\n")
	return dir
}

// Regression: under a root symlinked onto the live checkout, an existing subdirectory is not a worktree.
func TestResolveWorktreeRejectsLiveCheckoutSubdirUnderSymlinkedRoot(t *testing.T) {
	t.Parallel()
	main := gitRepo(t)
	// repo.Root equal to main is what the symlinked-root scenario collapses to, so no real symlink is needed.
	repo := &Repo{Main: main, Root: main}

	internal := filepath.Join(main, "internal")
	if err := os.MkdirAll(internal, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(internal, "source.go"), []byte("package internal\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := resolveWorktreeBounded(repo, "internal"); err == nil {
		t.Fatal("ResolveWorktree: want an error — the live checkout's own subdirectory must never be treated as a worktree")
	}
}

// A new name under a root symlinked into the live checkout must be refused before Create makes a directory.
func TestResolveWorktreeRejectsLiveCheckoutRootForNewDestination(t *testing.T) {
	t.Parallel()
	main := gitRepo(t)
	repo := &Repo{Main: main, Root: main}

	dest, err := resolveWorktreeBounded(repo, "brand-new-name")
	if err == nil {
		t.Fatalf("ResolveWorktree: want an error for a nonexistent destination under the live checkout root, got dest=%q", dest)
	}
	if _, statErr := os.Stat(filepath.Join(main, "brand-new-name")); statErr == nil {
		t.Fatal("a directory was created inside the live checkout despite the refusal")
	}
}

func TestResolveRepoDetachedHEAD(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	main := detachedHead(t)
	repo, err := ResolveRepo(main)
	if err != nil {
		t.Fatalf("ResolveRepo on detached HEAD main: %v", err)
	}
	if repo.Main != main {
		t.Fatalf("Main = %q, want %q", repo.Main, main)
	}
}

// TestMain pins state and config paths to a temp dir so no test touches the real ~/.claude, and trims git startup.
func TestMain(m *testing.M) {
	cleanup := hosttest.Setup()
	platformScan.up, platformScan.procs = parentOf, scanProcs
	scan := ProcessScan
	worktreetest.StubProcessScanForTest(scan.In, scan.Up, scan.Procs, scan.Agents)
	auditCommand = ""
	runLaneRound = func(context.Context, string, []string) {} // a test never runs a real review
	// a detached drainer or audit worker would re-run this test binary in the background
	drainSpawn, auditSpawn = func(string) bool { return false }, func() bool { return false }
	code := m.Run()
	cleanup()
	if fixture.dir != "" {
		_ = os.RemoveAll(fixture.dir)
	}
	hosttest.Cleanup()
	os.Exit(code)
}

// A repository directory named only dots cannot name a lane root, so no lane could land in $HOME itself.
func TestRepoFromCommonDirRefusesDotOnlyName(t *testing.T) {
	parent := t.TempDir()
	for _, name := range []string{"...", "...."} {
		dir := filepath.Join(parent, name)
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Skip("directory name not creatable here")
		}
		if _, err := repoFromCommonDir(dir, filepath.Join(dir, ".git")); err == nil || !strings.Contains(err.Error(), "only dots") {
			t.Fatalf("%s: err = %v, want a refusal naming dots", name, err)
		}
	}
}

func TestResolveRepoBoundsDiscoverySubprocess(t *testing.T) {
	orig := probeTimeout
	probeTimeout = 30 * time.Millisecond
	t.Cleanup(func() { probeTimeout = orig })
	regressionFakeGit(t, fmt.Sprintf("exec /bin/sleep %d\n", int(time.Minute/time.Second)))
	_, err := ResolveRepo(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("hung discovery: err=%v, want git killed at its deadline", err)
	}
}
