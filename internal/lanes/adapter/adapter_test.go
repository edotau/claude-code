package adapter

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, k := range []string{"GIT_AUTHOR", "GIT_COMMITTER"} {
		t.Setenv(k+"_NAME", "t")
		t.Setenv(k+"_EMAIL", "t@example.com")
	}
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmp)
	t.Setenv("WORKTREE_ROOT", filepath.Join(tmp, "worktrees"))
	dir := filepath.Join(tmp, "main")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "a.txt")
	git(t, dir, "commit", "-q", "-m", "init")
	return dir
}

func TestEngineToggles(t *testing.T) {
	cases := []struct {
		val        string
		v2, shadow bool
	}{{"", false, false}, {"v2", true, false}, {" V2 ", true, false}, {"shadow", false, true}, {"x", false, false}}
	for _, c := range cases {
		t.Setenv(EngineEnv, c.val)
		if EngineV2Enabled() != c.v2 || ShadowEnabled() != c.shadow {
			t.Errorf("%q: got v2=%v shadow=%v", c.val, EngineV2Enabled(), ShadowEnabled())
		}
	}
	vaulttest.Put(t, vault.Env, EngineEnv, "v2")
	_ = os.Unsetenv(EngineEnv)
	if !EngineV2Enabled() || ShadowEnabled() {
		t.Errorf("vault env v2: got v2=%v shadow=%v, want true/false", EngineV2Enabled(), ShadowEnabled())
	}
}

func TestWaitReady(t *testing.T) {
	ctx := context.Background()
	ready := filepath.Join(t.TempDir(), "lane.ready")
	start := time.Now()
	if err := WaitReady(ctx, ready, 80*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 70*time.Millisecond {
		t.Error("returned before timeout")
	}
	if err := os.WriteFile(ready, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if err := WaitReady(ctx, ready, 5*time.Second); err != nil || time.Since(start) > time.Second {
		t.Errorf("present file: err=%v took=%v", err, time.Since(start))
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := WaitReady(cctx, filepath.Join(t.TempDir(), "none"), 5*time.Second); err != nil {
		t.Error(err)
	}
}

func TestBuildLaunchCmd(t *testing.T) {
	m := lane.Meta{Name: "n", Path: t.TempDir(), Branch: "b", Base: "abc", Port: 4242}
	before := len(os.Environ())
	cmd, err := BuildLaunchCmd(context.Background(), HarnessSpec{
		Agent: "codex", Lane: m, Argv: []string{"codex", "--x"}, ExtraEnv: map[string]string{"K": "V"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Dir != m.Path {
		t.Errorf("dir = %q", cmd.Dir)
	}
	for _, want := range []string{"LANE_NAME=n", "LANE_PATH=" + m.Path, "LANE_BRANCH=b",
		"LANE_BASE=abc", "LANE_PORT=4242", "LANE_AGENT=codex", "K=V"} {
		if !slices.Contains(cmd.Env, want) {
			t.Errorf("env missing %s", want)
		}
	}
	if os.Getenv("LANE_NAME") != "" || len(os.Environ()) != before {
		t.Error("os environment mutated")
	}
	if _, err := BuildLaunchCmd(context.Background(), HarnessSpec{Lane: m}); err == nil {
		t.Error("empty argv accepted")
	}
	sub := filepath.Join(m.Path, "sub")
	cmd2, err := BuildLaunchCmd(context.Background(), HarnessSpec{Agent: "codex", Lane: m, WorkDir: sub, Argv: []string{"codex"}})
	if err != nil || cmd2.Dir != sub {
		t.Errorf("WorkDir override: err=%v dir=%q want %q", err, cmd2.Dir, sub)
	}
}

func TestCreateAndRemove(t *testing.T) {
	dir := newRepo(t)
	ctx := context.Background()
	out, err := HandleCreate(ctx, CreateInput{Name: "alpha", CWD: dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.Branch != "worktree-alpha" || filepath.Base(out.Path) != "alpha" {
		t.Fatalf("unexpected output %+v", out)
	}
	if _, err := os.Stat(out.Path); err != nil {
		t.Fatal(err)
	}
	// An unmerged-free lane at main's HEAD is landed, so a plain remove sweeps it.
	res, err := HandleRemove(ctx, RemoveInput{WorktreePath: out.Path, CWD: dir, DeleteBranch: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 1 || filepath.Base(res.Removed[0].Path) != "alpha" {
		t.Fatalf("result %+v", res)
	}
	if _, err := os.Stat(out.Path); !os.IsNotExist(err) {
		t.Errorf("lane dir still present: %v", err)
	}
}

func TestCreateCollisionTakesUniqueName(t *testing.T) {
	dir := newRepo(t)
	s, err := lane.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.LanesRoot, "beta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.LanesRoot, "beta", "occupy.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := HandleCreate(context.Background(), CreateInput{Name: "beta", CWD: dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(out.Path), "beta-") {
		t.Errorf("path = %s", out.Path)
	}
}

func TestHandleCreateDefaultNameAndDirtyLockPreserved(t *testing.T) {
	dir := newRepo(t)
	ctx := context.Background()
	out, err := HandleCreate(ctx, CreateInput{CWD: dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(out.Path), "lane-") {
		t.Fatalf("empty name/path produced %q, want lane-*", out.Path)
	}
	if err := os.WriteFile(filepath.Join(out.Path, "dirty.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := HandleRemove(ctx, RemoveInput{WorktreePath: out.Path, CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 || len(res.Kept) != 1 || res.Kept[0].Reason != "dirty" {
		t.Fatalf("dirty remove result = %+v", res)
	}
	if !strings.Contains(git(t, dir, "worktree", "list", "--porcelain"), "locked lanes:pid="+strconv.Itoa(os.Getpid())) {
		t.Fatal("dirty kept lane lost its self lock")
	}
}

func TestHandleRemoveRespectsOtherLivePIDLock(t *testing.T) {
	dir := newRepo(t)
	ctx := context.Background()
	other, err := HandleCreate(ctx, CreateInput{Name: "other", CWD: dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	git(t, dir, "worktree", "unlock", other.Path)
	otherReason := "lanes:pid=" + strconv.Itoa(os.Getppid()) + ":start=1"
	git(t, dir, "worktree", "lock", "--reason", otherReason, other.Path)
	res, err := HandleRemove(ctx, RemoveInput{WorktreePath: other.Path, CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 || len(res.Kept) != 1 || res.Kept[0].Reason != "active lock" {
		t.Fatalf("other-PID remove result = %+v", res)
	}
	if !strings.Contains(git(t, dir, "worktree", "list", "--porcelain"), "locked "+otherReason) {
		t.Fatal("other live PID lock was released")
	}
}
