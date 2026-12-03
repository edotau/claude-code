package lane

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLockReasonRoundTrip(t *testing.T) {
	reason := FormatLockReason(4242, 1700000000, "", "agent:alpha")
	if reason != "lanes:pid=4242:start=1700000000:agent=agent:alpha" {
		t.Fatalf("unexpected formatted reason: %q", reason)
	}
	info := ParseLockReason(reason)
	assertLockInfo(t, info, true, 4242, 1700000000, "agent:alpha")
	pst := "Wed Dec  2 17:56:21 2026"
	if got := ParseLockReason(FormatLockReason(4242, 1700000000, pst, "a")); got.PST != pst || got.PID != 4242 || got.Agent != "a" {
		t.Fatalf("pst round trip: %+v", got)
	}
	assertLockInfo(t, ParseLockReason("lanes:pid=x:start=1"), false, 0, 1, "")
	assertLockInfo(t, ParseLockReason("do not prune: manual work"), false, 0, 0, "")
	assertLockInfo(t, ParseLockReason("lanes:pool"), true, 0, 0, "")
}

func assertLockInfo(t *testing.T, info LockInfo, managed bool, pid int, start int64, agent string) {
	t.Helper()
	if info.Managed != managed || info.PID != pid {
		t.Fatalf("unexpected Managed/PID: %+v", info)
	}
	if info.StartUnix != start || info.Agent != agent {
		t.Fatalf("unexpected StartUnix/Agent: %+v", info)
	}
}

func TestStoreCreateIdempotentOpenListAndHooks(t *testing.T) {
	mainDir, headOID := initTestRepo(t)
	s, err := OpenStore(mainDir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	s.LanesRoot = filepath.Join(t.TempDir(), "lanes")

	setupFailingPreCreateHook(t, mainDir)
	var logBuf bytes.Buffer
	ctx := context.Background()

	meta, err := s.Create(ctx, CreateOptions{
		Name:      "alpha",
		Agent:     "worker-1",
		Session:   "sess-1",
		Target:    "main",
		SyncSeed:  true,
		ExtraSeed: []string{"local.cache"},
		Log:       &logBuf,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	verifyCreatedMeta(t, ctx, s, meta, headOID, logBuf.String())
	verifyZeroBranchConfig(t, mainDir, meta.Branch)
	verifyIdempotentResume(t, ctx, s, meta)
	verifyOpenAndList(t, ctx, s, meta)
}

func verifyCreatedMeta(t *testing.T, ctx context.Context, s *Store, meta Meta, headOID, logOut string) {
	t.Helper()
	if meta.Name != "alpha" || meta.Branch != "worktree-alpha" {
		t.Fatalf("unexpected name/branch: %+v", meta)
	}
	if meta.Base != headOID || meta.Port < 20000 || meta.Port >= 40000 {
		t.Fatalf("unexpected base/port: %+v (want base %s)", meta, headOID)
	}
	if !strings.Contains(logOut, "pre-create") {
		t.Fatalf("expected non-blocking pre-create hook output in log, got %q", logOut)
	}
	if _, err := os.Stat(filepath.Join(meta.Path, "local.cache")); err != nil {
		t.Fatalf("expected seeded file in lane: %v", err)
	}
	readyPath, err := s.ReadyPath(ctx, meta.Path)
	if err != nil {
		t.Fatalf("ReadyPath: %v", err)
	}
	if _, err := os.Stat(readyPath); err != nil {
		t.Fatalf("expected lane.ready at %s: %v", readyPath, err)
	}
}

func verifyZeroBranchConfig(t *testing.T, mainDir, branch string) {
	t.Helper()
	cfg, err := os.ReadFile(filepath.Join(mainDir, ".git", "config"))
	if err != nil {
		t.Fatalf("read .git/config: %v", err)
	}
	if strings.Contains(string(cfg), `[branch "`+branch+`"]`) {
		t.Fatalf("expected zero branch tracking config in .git/config, got:\n%s", string(cfg))
	}
}

func verifyIdempotentResume(t *testing.T, ctx context.Context, s *Store, first Meta) {
	t.Helper()
	seeded := filepath.Join(first.Path, "local.cache")
	if err := os.Remove(seeded); err != nil {
		t.Fatal(err)
	}
	resumed, err := s.Create(ctx, CreateOptions{
		Name:      "alpha",
		SyncSeed:  true,
		ExtraSeed: []string{"local.cache"},
	})
	if err != nil {
		t.Fatalf("idempotent Create failed: %v", err)
	}
	if resumed.Port != first.Port || !resumed.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("idempotent resume changed meta: first=%+v resumed=%+v", first, resumed)
	}
	if _, err := os.Stat(seeded); !os.IsNotExist(err) {
		t.Fatalf("expected idempotent resume not to reseed removed file, err=%v", err)
	}
}

func verifyOpenAndList(t *testing.T, ctx context.Context, s *Store, want Meta) {
	t.Helper()
	opened, err := s.loadMeta(ctx, "alpha", filepath.Join(s.LanesRoot, "alpha"), "", "")
	if err != nil {
		t.Fatalf("loadMeta: %v", err)
	}
	if opened.Name != want.Name || opened.Base != want.Base || opened.Port != want.Port {
		t.Fatalf("Open mismatch: got %+v want %+v", opened, want)
	}
	list, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].Name != "alpha" || list[0].Base != want.Base {
		t.Fatalf("List mismatch: %+v", list)
	}
}

func TestOpenFallbackWithoutBaseRef(t *testing.T) {
	mainDir, headOID := initTestRepo(t)
	s, err := OpenStore(mainDir)
	if err != nil {
		t.Fatal(err)
	}
	s.LanesRoot = filepath.Join(t.TempDir(), "lanes")
	ctx := context.Background()
	meta, err := s.Create(ctx, CreateOptions{Name: "beta", SyncSeed: true})
	if err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, meta.Path, "update-ref", "-d", "refs/worktree/lane/base")
	metaJSON, err := s.Git.GitPath(ctx, filepath.Join("worktrees", "beta", "lane.json"))
	if err == nil {
		_ = os.Remove(metaJSON)
	}
	opened, err := s.loadMeta(ctx, "beta", meta.Path, "", "")
	if err != nil {
		t.Fatalf("loadMeta after deleting base ref and lane.json: %v", err)
	}
	if opened.Base != headOID || opened.Branch != "worktree-beta" {
		t.Fatalf("expected fallback base %s and branch worktree-beta, got %+v", headOID, opened)
	}
}

func TestCreateExistingBranchUsesMergeBase(t *testing.T) {
	mainDir, forkOID := initTestRepo(t)
	runGitCmd(t, mainDir, "checkout", "-q", "-b", "feat")
	if err := os.WriteFile(filepath.Join(mainDir, "feat.txt"), []byte("f\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, mainDir, "add", "feat.txt")
	runGitCmd(t, mainDir, "commit", "-qm", "feat commit")
	runGitCmd(t, mainDir, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(mainDir, "main2.txt"), []byte("m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, mainDir, "add", "main2.txt")
	runGitCmd(t, mainDir, "commit", "-qm", "main advance")

	s, err := OpenStore(mainDir)
	if err != nil {
		t.Fatal(err)
	}
	s.LanesRoot = filepath.Join(t.TempDir(), "lanes")
	meta, err := s.Create(context.Background(), CreateOptions{Name: "feat", Branch: "feat", SyncSeed: true})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Base != forkOID {
		t.Fatalf("meta.Base = %s, want merge-base %s", meta.Base, forkOID)
	}
	gotRef := strings.TrimSpace(runGitCmd(t, meta.Path, "rev-parse", "refs/worktree/lane/base"))
	if gotRef != forkOID {
		t.Fatalf("refs/worktree/lane/base = %s, want %s", gotRef, forkOID)
	}
}

func TestCreateAsyncSeedNoLogRaceAndPartialCleanup(t *testing.T) {
	mainDir, _ := initTestRepo(t)
	s, err := OpenStore(mainDir)
	if err != nil {
		t.Fatal(err)
	}
	s.LanesRoot = filepath.Join(t.TempDir(), "lanes")
	var logBuf bytes.Buffer
	meta, err := s.Create(context.Background(), CreateOptions{
		Name: "async-lane", SyncSeed: false, ExtraSeed: []string{"local.cache"}, Log: &logBuf,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Mutating logBuf right after Create returns must not race with async seeding.
	logBuf.WriteString("caller-after-return\n")
	dest := filepath.Join(s.LanesRoot, "partial")
	if err := s.provisionWorktree(context.Background(), dest, "worktree-partial", meta.Base); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.finalizeMetaAndLock(cctx, dest, &Meta{Name: "partial", Path: dest}); err == nil {
		t.Fatal("expected finalizeMetaAndLock failure on canceled context")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("partial worktree was not cleaned up: %v", err)
	}
}

func setupFailingPreCreateHook(t *testing.T, mainDir string) {
	t.Helper()
	hookDir := filepath.Join(mainDir, ".lanes", "hooks")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho 'pre-create warning' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(hookDir, "pre-create"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func initTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGitCmd(t, dir, "init", "-q", "-b", "main")
	runGitCmd(t, dir, "config", "user.email", "test@example.com")
	runGitCmd(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.cache\n.lanes/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "local.cache"), []byte("cached\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, dir, "add", ".gitignore", "README.md")
	runGitCmd(t, dir, "commit", "-qm", "init")
	oid := strings.TrimSpace(runGitCmd(t, dir, "rev-parse", "HEAD"))
	return dir, oid
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, string(out))
	}
	return string(out)
}
