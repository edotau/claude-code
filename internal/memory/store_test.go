package memory

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func TestMemoryRootHonorsHarnessWorktreePointer(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	worktree := t.TempDir()
	pointer := "gitdir: " + filepath.Join(cfg, ".git", "worktrees", "x") + "\n"
	write(t, filepath.Join(worktree, ".git"), pointer)
	other := initEmptyRepo(t, t.TempDir())
	t.Chdir(other)
	t.Setenv("CLAUDE_PROJECT_DIR", worktree)
	if got := root(""); got != worktree {
		t.Fatalf("root(\"\") = %q, want harness worktree %q (not cwd %q)", got, worktree, other)
	}
}

// A CLAUDE_PROJECT_DIR that is not a repo (a launcher stamping $HOME) must not win over the cwd's toplevel.
func TestMemoryRootIgnoresNonRepoProjectDir(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	initEmptyRepo(t, repo)
	t.Chdir(filepath.Join(repo, "sub"))
	want, _ := filepath.EvalSymlinks(repo)

	t.Setenv("CLAUDE_PROJECT_DIR", filepath.Dir(repo)) // the non-repo parent
	if got, _ := filepath.EvalSymlinks(root("")); got != want {
		t.Errorf("non-repo CLAUDE_PROJECT_DIR won: got %s want %s", got, want)
	}
	t.Setenv("CLAUDE_PROJECT_DIR", repo) // a real repo root is honored
	if got, _ := filepath.EvalSymlinks(root("")); got != want {
		t.Errorf("repo CLAUDE_PROJECT_DIR not honored: got %s want %s", got, want)
	}
	t.Setenv("CLAUDE_PROJECT_DIR", cfg) // the config dir itself is the global bank's root
	if got := root(""); got != cfg {
		t.Errorf("config dir not honored: got %s", got)
	}
}

// canonTemp resolves symlinks so fixture paths match what the package resolves at runtime.
func canonTemp(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// isolatedConfig isolates CLAUDE_CONFIG_DIR, HOME and XDG_CONFIG_HOME under fresh temp dirs.
func isolatedConfig(t *testing.T) (cfg, home string) {
	t.Helper()
	prevRtk := readDreamRtk
	readDreamRtk = func() ([]rtkMiss, error) { return nil, nil }
	t.Cleanup(func() { readDreamRtk = prevRtk })
	cfg = canonTemp(t, t.TempDir())
	home = canonTemp(t, t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	return cfg, home
}

// initStore creates the unified store's git repo; callers must already hold an isolated CLAUDE_CONFIG_DIR.
func initStore(t *testing.T) {
	t.Helper()
	repo := StoreRepo()
	if err := repo.plainDir(); err != nil {
		t.Fatal(err)
	}
	if !repo.exists() { // a copy of the template whose root check passed; Ensure below still refuses remotes
		gitDir := filepath.Join(repo.dir, ".git")
		if err := os.CopyFS(gitDir, os.DirFS(storeTemplate(t))); err != nil {
			t.Fatal(err)
		}
		markCopied(gitDir)
	}
	if err := repo.Ensure(); err != nil {
		t.Fatal(err)
	}
}

// storeTmpl is the dir whose .git one real Ensure built in TestMain; TestMain removes it.
var storeTmpl struct {
	dir string
	err error
}

// realInitDirs holds store dirs whose test needs the real `git init` path of Ensure.
var realInitDirs sync.Map

// copyInit is gitInit for tests: a copy of the template .git, marked root-verified like initStore does.
func copyInit(real func(storeRepo) error) func(storeRepo) error {
	return func(r storeRepo) error {
		if _, ok := realInitDirs.Load(r.dir); ok || r.dir == storeTmpl.dir {
			return real(r)
		}
		gitDir := filepath.Join(r.dir, ".git")
		if err := os.CopyFS(gitDir, os.DirFS(filepath.Join(storeTmpl.dir, ".git"))); err != nil {
			return err
		}
		markCopied(gitDir)
		return nil
	}
}

// markCopied records a template copy as root-verified and remote-free; a later config edit changes the stamp.
func markCopied(gitDir string) {
	key := paths.CanonDeep(gitDir)
	verifiedRoots.Store(key, struct{}{})
	remoteFree.Store(key, configStamp(gitDir))
}

func storeTemplate(t *testing.T) string {
	t.Helper()
	if storeTmpl.err != nil {
		t.Fatal(storeTmpl.err)
	}
	return filepath.Join(storeTmpl.dir, ".git")
}

// gitRepo makes a real disposable repository with one commit at <parent>/<name>.
func gitRepo(t *testing.T, parent, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return hosttest.RepoAt(t, filepath.Join(parent, name))
	}
	repoTmpl.once.Do(func() { buildRepoTmpl(t) })
	if repoTmpl.err != nil {
		t.Fatal(repoTmpl.err)
	}
	dir := filepath.Join(parent, name)
	if err := os.CopyFS(dir, os.DirFS(repoTmpl.dir)); err != nil {
		t.Fatal(err)
	}
	return dir
}

var repoTmpl, emptyTmpl struct {
	once sync.Once
	dir  string
	err  error
}

// initEmptyRepo is `git init -q dir` by copying one empty repository built once per package run.
func initEmptyRepo(t *testing.T, dir string) string {
	t.Helper()
	emptyTmpl.once.Do(func() {
		if emptyTmpl.dir, emptyTmpl.err = os.MkdirTemp("", "memempty-"); emptyTmpl.err == nil {
			emptyTmpl.err = exec.Command("git", "init", "-q", emptyTmpl.dir).Run()
		}
	})
	if emptyTmpl.err != nil {
		t.Fatal(emptyTmpl.err)
	}
	if err := os.CopyFS(dir, os.DirFS(emptyTmpl.dir)); err != nil {
		t.Fatal(err)
	}
	return dir
}

func buildRepoTmpl(t *testing.T) {
	t.Helper()
	repoTmpl.dir, repoTmpl.err = os.MkdirTemp("", "memrepo-")
	if repoTmpl.err != nil {
		return
	}
	hosttest.In(t, repoTmpl.dir, "init", "-q", "-b", "main")
	hosttest.In(t, repoTmpl.dir, "config", "user.name", "t")
	hosttest.In(t, repoTmpl.dir, "config", "user.email", "t@t.com")
	hosttest.In(t, repoTmpl.dir, "config", "core.fsync", "none")
	hosttest.In(t, repoTmpl.dir, "config", "gc.auto", "0")
	hosttest.In(t, repoTmpl.dir, "commit", "--allow-empty", "-q", "-m", "init")
	samples, _ := filepath.Glob(filepath.Join(repoTmpl.dir, ".git", "hooks", "*.sample"))
	for _, s := range samples {
		_ = os.Remove(s)
	}
	trimGitDir(filepath.Join(repoTmpl.dir, ".git"))
}

// trimGitDir drops the inert boilerplate git init writes, so every template copy writes and removes fewer entries.
func trimGitDir(gitDir string) {
	_ = os.Remove(filepath.Join(gitDir, "description"))
	_ = os.Remove(filepath.Join(gitDir, "branches"))
}

func TestMain(m *testing.M) {
	cleanup := hosttest.Setup()
	for k, v := range map[string]string{
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t.com",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t.com",
		"GIT_CONFIG_COUNT": "6",
		"GIT_CONFIG_KEY_2": "core.filesRefLockTimeout", "GIT_CONFIG_VALUE_2": "0",
		"GIT_CONFIG_KEY_3": "commit.gpgsign", "GIT_CONFIG_VALUE_3": "false",
		"GIT_CONFIG_KEY_4": "protocol.file.allow", "GIT_CONFIG_VALUE_4": "always",
		"GIT_CONFIG_KEY_5": "core.fsync", "GIT_CONFIG_VALUE_5": "none",
	} {
		_ = os.Setenv(k, v)
	}
	tb := &hosttest.MainTB{}
	stubSpawn(tb, true) // no memory test may launch a real detached worker
	if storeTmpl.dir, storeTmpl.err = os.MkdirTemp("", "memstore-"); storeTmpl.err == nil {
		storeTmpl.err = storeRepo{dir: storeTmpl.dir}.Ensure()
	}
	if storeTmpl.err == nil { // git's inert sample hooks: fewer files for every per-test copy to write and remove
		samples, _ := filepath.Glob(filepath.Join(storeTmpl.dir, ".git", "hooks", "*.sample"))
		for _, s := range samples {
			storeTmpl.err = errors.Join(storeTmpl.err, os.Remove(s))
		}
		trimGitDir(filepath.Join(storeTmpl.dir, ".git"))
		if f, err := os.OpenFile(filepath.Join(storeTmpl.dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.WriteString("[core]\n\tfsync = none\n[gc]\n\tauto = 0\n")
			_ = f.Close()
		}
	}
	gitInit = copyInit(gitInit)
	code := m.Run()
	for _, f := range tb.Cleanups {
		f()
	}
	cleanup()
	hosttest.Cleanup()
	for _, d := range []string{storeTmpl.dir, repoTmpl.dir, emptyTmpl.dir, decoyTmpl.dir} {
		if d != "" && d != "." {
			_ = os.RemoveAll(d)
		}
	}
	os.Exit(code)
}

// shortBankWait shrinks BankLockWait so a contended-lock test fails fast instead of waiting the 5s default.
func shortBankWait(t *testing.T) {
	t.Helper()
	old := BankLockWait
	BankLockWait = 100 * time.Millisecond
	t.Cleanup(func() { BankLockWait = old })
}

func tempConfig(t *testing.T) string {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	return cfg
}

func write(t testing.TB, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// repoRoot makes a git work-tree root (a .git dir is enough for the stat-first check).
func repoRoot(t *testing.T, name string) string {
	t.Helper()
	root := gitRepo(t, canonTemp(t, t.TempDir()), name)
	ensureBank(t)
	return root
}

// ensureBank scaffolds the unified store; the store is global, so tests that never use a project repo call this.
func ensureBank(t *testing.T) {
	t.Helper()
	if err := EnsureBank(""); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

// clearChildEnv unsets the child-env vars so a test sees the parent as a non-child process.
func clearChildEnv(t *testing.T) {
	t.Setenv(UpdateChildEnv, "")
	t.Setenv(dreamChildEnv, "")
}

// assertLinkedTo fails unless link is a symlink resolving to target.
func assertLinkedTo(t *testing.T, link, target string) {
	t.Helper()
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is not a symlink: %v", link, err)
	}
	cur, err := os.Readlink(link)
	if err != nil || !paths.SamePath(cur, target) {
		t.Fatalf("%s -> %q, want %s (readlink err %v)", link, cur, target, err)
	}
}

// mustMkdir creates dir or fails the test.
func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// mustRemove removes path or fails the test.
func mustRemove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// wantAction fails unless r.Action is want.
func wantAction(t *testing.T, label string, r linkResult, want string) {
	t.Helper()
	if r.action != want {
		t.Fatalf("%s: %+v", label, r)
	}
}

// TestEnsureLinkStates drives ensureLink over absent, correct, wrong, empty-dir and non-empty-dir states.
func TestEnsureLinkStates(t *testing.T) {
	t.Parallel()
	cfg := canonTemp(t, t.TempDir())
	target := filepath.Join(cfg, "memory", "target")
	mustMkdir(t, target)
	link := filepath.Join(cfg, "projects", "proj", "memory")

	// absent -> linked
	wantAction(t, "absent", ensureLink(link, target), "linked")
	assertLinkedTo(t, link, target)

	// correct link -> ok
	wantAction(t, "existing correct link", ensureLink(link, target), "ok")

	// wrong link -> relinked
	other := filepath.Join(cfg, "memory", "other")
	mustMkdir(t, other)
	r := ensureLink(link, other)
	wantAction(t, "wrong link", r, "relinked")
	if !strings.Contains(r.detail, target) {
		t.Fatalf("wrong link: %+v", r)
	}
	assertLinkedTo(t, link, other)

	// reset to a real, empty dir -> replaced by a link
	mustRemove(t, link)
	mustMkdir(t, link)
	wantAction(t, "empty real dir", ensureLink(link, target), "linked")
	assertLinkedTo(t, link, target)

	// reset to a real, non-empty dir -> blocked, content untouched
	mustRemove(t, link)
	content := filepath.Join(link, "note.md")
	write(t, content, "real content\n")
	wantAction(t, "non-empty dir", ensureLink(link, target), "blocked")
	if got := mustRead(t, content); got != "real content\n" {
		t.Errorf("content touched by a blocked link: %q", got)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Error("a blocked non-empty dir must stay a real directory")
	}
}

// BenchmarkBrokenNativeLinks scans 300 project dirs of 40 files each: 220 live links, one dangling, the rest bare.
func BenchmarkBrokenNativeLinks(b *testing.B) {
	cfg := b.TempDir()
	b.Setenv("CLAUDE_CONFIG_DIR", cfg)
	store := filepath.Join(cfg, "memory")
	for i := range 300 {
		dir := filepath.Join(cfg, "projects", fmt.Sprintf("-p%03d", i))
		for j := range 40 {
			write(b, filepath.Join(dir, fmt.Sprintf("s%02d.jsonl", j)), "{}\n")
		}
		target := store
		if i == 7 {
			target = filepath.Join(cfg, "gone")
		}
		if i < 220 && os.Symlink(target, filepath.Join(dir, "memory")) != nil {
			b.Fatal("symlink")
		}
	}
	if err := os.MkdirAll(store, 0o700); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if n := len(brokenNativeLinks(cfg)); n != 1 {
			b.Fatalf("broken links = %d, want 1", n)
		}
	}
}

// runRoot runs fn with a fresh git repo "proj" in an isolated flat config.
func runRoot(t *testing.T, fn func(t *testing.T, root string)) {
	t.Helper()
	isolatedConfig(t)
	fn(t, gitRepo(t, canonTemp(t, t.TempDir()), "proj"))
}

func TestInitSeedsTheBank(t *testing.T) {
	runRoot(t, func(t *testing.T, root string) {
		dir, err := Init()
		if err != nil {
			t.Fatal(err)
		}
		if dir != paths.MemorySubDir("") {
			t.Fatalf("Init = %s, want its MemorySubDir", dir)
		}
		for _, name := range bankFiles {
			if !statOK(Path(name)) {
				t.Errorf("Init left %s missing", Path(name))
			}
		}
		if dir != paths.MemoryStoreDir() || filepath.Base(Path("progress.md")) != "progress.md" {
			t.Errorf("dir %s and file %s disagree with the flat layout", dir, Path("progress.md"))
		}
	})
}

func idFatal(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func idMkdir(t *testing.T, dir string) {
	t.Helper()
	idFatal(t, os.MkdirAll(dir, 0o755))
}

func TestResolveSharesWorktreeAndSubdir(t *testing.T) {
	tempConfig(t)
	repo := gitRepo(t, t.TempDir(), "proj")
	sub := filepath.Join(repo, "a", "b")
	idMkdir(t, sub)
	wt := filepath.Join(t.TempDir(), "wt")
	hosttest.In(t, repo, "worktree", "add", "-q", wt)
	want := resolve(repo)
	if want != paths.CanonDeep(repo) {
		t.Fatalf("Resolve(repo) = %+v", want)
	}
	for _, root := range []string{sub, wt, filepath.Join(wt, "a")} {
		os.MkdirAll(root, 0o755)
		if got := resolve(root); got != want {
			t.Errorf("Resolve(%s) = %+v want %+v", root, got, want)
		}
	}
	if got := resolve(t.TempDir()); got != "" {
		t.Errorf("non-repo must be global, got %+v", got)
	}
}

func TestResolveHarness(t *testing.T) {
	cfg := gitRepo(t, t.TempDir(), ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	sub := filepath.Join(cfg, "internal", "memory")
	idMkdir(t, sub)
	for _, root := range []string{cfg, sub} {
		id := resolve(root)
		if id != paths.CanonDeep(cfg) {
			t.Errorf("Resolve(%s) = %+v", root, id)
		}

	}
}

// A held OS file lock yields ErrBankBusy without running fn; once released fn runs.
func TestWithBankLockContention(t *testing.T) {
	tempConfig(t)
	path := BankLockPath()
	idFatal(t, os.MkdirAll(filepath.Dir(path), 0o700))
	ran := false
	held, err := paths.TryFileLock(path, 0, func() error {
		return WithBankLock(10*time.Millisecond, func() error { ran = true; return nil })
	})
	if !held {
		t.Fatalf("could not take the bank lock for the holder: %v", err)
	}
	if err != ErrBankBusy {
		t.Fatalf("WithBankLock while held = %v, want ErrBankBusy", err)
	}
	if ran {
		t.Fatal("fn must not run while the bank lock is held elsewhere")
	}
	if err := WithBankLock(10*time.Millisecond, func() error { ran = true; return nil }); err != nil {
		t.Fatalf("WithBankLock after release: %v", err)
	}
	if !ran {
		t.Fatal("fn must run once the bank lock is released")
	}
}

// TestCommitCapturesDirtyNativeEditsBeforeOverwrite pins the native capture commit before a batch overwrites.
func TestCommitCapturesDirtyNativeEditsBeforeOverwrite(t *testing.T) {
	store, _ := storeFixture(t)
	commit := func(subject, data string) {
		t.Helper()
		err := WithBankLock(BankLockWait, func() error {
			_, err := commitChangesLocked(subject, []storeChange{{rel: "r/a.md", data: []byte(data)}})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	commit("seed", "v1\n")
	write(t, filepath.Join(store, "r", "a.md"), "native edit\n")
	commit("batch", "v2\n")
	log, err := StoreRepo().run("log", "--format=%s", "-n", "3")
	if err != nil || !strings.Contains(log, "native: before batch") {
		t.Fatalf("no native capture commit: %q, %v", log, err)
	}
	if out, err := StoreRepo().run("show", "HEAD~1:r/a.md"); err != nil || strings.TrimSpace(out) != "native edit" {
		t.Errorf("the native bytes were not kept in history: %q, %v", out, err)
	}
	if readStore(t, "r/a.md") != "v2\n" {
		t.Error("the batch did not land")
	}
}

func TestNativeLinksShareTheStoreRoot(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	runRoot(t, func(t *testing.T, root string) {
		if _, err := Init(); err != nil {
			t.Fatal(err)
		}
		res, ok := linkNativeFor(root, nil)
		wantTarget := paths.MemorySubDir("")
		if !ok || res.target != wantTarget {
			t.Fatalf("linkNativeFor = %+v, %v, want target %s", res, ok, wantTarget)
		}
		if got := nativeLinkTargets(root)[paths.ProjectSlug(paths.ConfigDir())]; got != paths.MemoryStoreDir() {
			t.Errorf("harness slug target = %q, want the store root", got)
		}
		link := projectsMemory("-stale-slug")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(paths.MemoryStoreDir(), link); err != nil {
			t.Fatal(err)
		}
		flagged := slices.ContainsFunc(brokenNativeLinks(root), func(r linkResult) bool { return r.link == link })
		if flagged {
			t.Error("a link to the store root was flagged broken")
		}
	})
}

// A hostile GIT_DIR/GIT_WORK_TREE pointing at a decoy cannot redirect resolution: runGit strips inherited GIT_*.
func TestResolveIgnoresInheritedGitEnv(t *testing.T) {
	tempConfig(t)
	a := gitRepo(t, t.TempDir(), "proj")
	decoy := gitRepo(t, t.TempDir(), "decoy")
	t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
	t.Setenv("GIT_WORK_TREE", decoy)
	if got := resolve(a); got != paths.CanonDeep(a) {
		t.Errorf("Resolve under hostile GIT_DIR/GIT_WORK_TREE = %+v, want proj", got)
	}
}
