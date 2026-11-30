package wthook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/dev/worktree/worktreetest"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// testHookBudget is the headroom the suite adds to every hook's budget; only expiry tests shrink it.
const testHookBudget = time.Minute

// hookBudget runs the test with hooks held to a budget of d, restoring the suite's value after.
func hookBudget(t *testing.T, name string, d time.Duration) {
	t.Helper()
	spec, ok := core.SpecOf(name)
	if !ok {
		t.Fatalf("unknown hook %q", name)
	}
	orig := core.HookMargin
	core.HookMargin = spec.Budget - d
	t.Cleanup(func() { core.HookMargin = orig })
}

// TestMain stubs the live-process scans so no wthook test reads the machine's agents or worktree users.
func TestMain(m *testing.M) {
	if err := os.Setenv("WORKTREE_MODE", "off"); err != nil { // the machine's mode (lanes by default) must not reach tests that expect no note
		panic(err)
	}
	cleanup := hosttest.Setup()
	scan := worktree.ProcessScan
	worktreetest.StubProcessScanForTest(scan.In, scan.Up, scan.Procs, scan.Agents)
	worktree.PeerScan = func(string, []string) ([]worktree.Proc, error) { return nil, nil }
	busySpawn = func(string, string) bool { return true } // no test starts a real detached binary
	core.HookMargin = -testHookBudget                     // every hook runs under a budget no busy machine exhausts
	code := m.Run()
	hosttest.Cleanup()
	cleanup()
	os.Exit(code)
}

// createPayload is the real WorktreeCreate shape Claude Code sends: only cwd + name.
func createPayload(cwd, name string) *core.Input {
	b, _ := json.Marshal(map[string]any{
		"session_id": "s1", "cwd": cwd, "hook_event_name": "WorktreeCreate", "name": name,
	})
	return core.ParseInput(bytes.NewReader(b))
}

// create runs the WorktreeCreate runner and returns its Result.
func create(cwd, name string) core.Result { return Create(createPayload(cwd, name)) }

// mustCreate creates a worktree and returns its path, failing the test on a non-zero exit.
func mustCreate(t *testing.T, cwd, name string) string {
	t.Helper()
	res := create(cwd, name)
	if res.ExitCode != core.ExitProceed {
		t.Fatalf("create %q: exit %d, stderr %s", name, res.ExitCode, res.Stderr)
	}
	return strings.TrimSpace(res.Stdout)
}

// remove runs the WorktreeRemove helper and returns its exit code and stderr.
func remove(cwd, worktreePath string) (int, string) {
	b, _ := json.Marshal(map[string]any{
		"session_id": "s1", "cwd": cwd, "hook_event_name": "WorktreeRemove", "worktree_path": worktreePath,
	})
	var errb bytes.Buffer
	code := Remove(core.ParseInput(bytes.NewReader(b)), &errb)
	return code, errb.String()
}

func TestWorktreeCreateFromRealPayload(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := hosttest.Repo(t)

	got := mustCreate(t, repo, "live-probe")
	want := filepath.Join(canonHome(t, home), "worktrees", filepath.Base(repo), "live-probe")
	if got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	if _, err := os.Stat(got); err != nil {
		t.Fatalf("worktree dir missing: %v", err)
	}
	branchOut, err := exec.Command("git", "-C", got, "branch", "--show-current").Output()
	if err != nil || strings.TrimSpace(string(branchOut)) != "worktree-live-probe" {
		t.Fatalf("branch = %q, err %v", branchOut, err)
	}
}

func TestWorktreeCreateRepeatReturnsSamePath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := hosttest.Repo(t)

	first := mustCreate(t, repo, "dup")
	if second := mustCreate(t, repo, "dup"); first != second {
		t.Fatalf("paths differ: %q vs %q", first, second)
	}
}

func TestWorktreeCreateFromInsideLinkedWorktreeResolvesToMain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := hosttest.Repo(t)

	linked := mustCreate(t, repo, "first")
	// A second worktree requested with cwd set to the first linked checkout must still land under the main repo.
	want := filepath.Join(canonHome(t, home), "worktrees", filepath.Base(repo), "second")
	if got := mustCreate(t, linked, "second"); got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
}

func TestWorktreeCreateNonRepoCWD(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if res := create(t.TempDir(), "x"); res.ExitCode != 1 {
		t.Fatalf("got %d, want 1; stderr %s", res.ExitCode, res.Stderr)
	}
}

func TestWorktreeCreateBadName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := hosttest.Repo(t)
	for _, name := range []string{"", "a/b", ".."} {
		if res := create(repo, name); res.ExitCode != 1 {
			t.Errorf("name %q: got %d, want 1; stderr %s", name, res.ExitCode, res.Stderr)
		}
	}
}

func TestWorktreeRemoveClean(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := hosttest.Repo(t)
	wt := mustCreate(t, repo, "clean")

	if code, stderr := remove(wt, wt); code != core.ExitProceed {
		t.Fatalf("remove: got %d, stderr %s", code, stderr)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree dir should be gone, stat err = %v", err)
	}
	out2, err := exec.Command("git", "-C", repo, "branch", "--list", "worktree-clean").Output()
	if err != nil || strings.TrimSpace(string(out2)) != "" {
		t.Fatalf("merged branch should be deleted, branch --list = %q, err %v", out2, err)
	}
}

func TestWorktreeRemoveClosesLedger(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := hosttest.Repo(t)
	wt := mustCreate(t, repo, "led")
	ledger := paths.MemorySub("worktrees", time.Now().Format("2006-01-02")+"-led.md")
	if data, err := os.ReadFile(ledger); err != nil || !strings.Contains(string(data), "- Status: open") {
		t.Fatalf("ledger not opened by create: %v\n%s", err, data)
	}

	if code, stderr := remove(wt, wt); code != core.ExitProceed {
		t.Fatalf("remove: got %d, stderr %s", code, stderr)
	}
	data, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"- Status: closed", "- Via: remove", "Branch: deleted"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("ledger missing %q:\n%s", want, data)
		}
	}
}

func TestWorktreeRemoveDirty(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := hosttest.Repo(t)
	wt := mustCreate(t, repo, "dirty")
	if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("uncommitted"), 0o600); err != nil {
		t.Fatal(err)
	}

	if code, stderr := remove(wt, wt); code != 1 {
		t.Fatalf("remove dirty: got %d, stderr %s", code, stderr)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("dirty worktree dir should stay, stat err = %v", err)
	}
}

func TestWorktreeRemoveKeepsUnmergedBranch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := hosttest.Repo(t)
	wt := mustCreate(t, repo, "unmerged")
	hosttest.In(t, wt, "commit", "--allow-empty", "-q", "-m", "unmerged work")

	if code, stderr := remove(wt, wt); code != core.ExitProceed {
		t.Fatalf("remove: got %d, stderr %s", code, stderr)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree dir should be gone, stat err = %v", err)
	}
	branchOut, err := exec.Command("git", "-C", repo, "branch", "--list", "worktree-unmerged").Output()
	if err != nil || strings.TrimSpace(string(branchOut)) == "" {
		t.Fatalf("unmerged branch should be kept, branch --list = %q, err %v", branchOut, err)
	}
}

// TestWorktreeRemoveRefusesWhenCWDIsInside pins InUseBy's cwd guard: removal refuses while the cwd is inside.
func TestWorktreeRemoveRefusesWhenCWDIsInside(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := hosttest.Repo(t)
	wt := mustCreate(t, repo, "cwdbusy")
	t.Chdir(wt)

	code, stderr := remove(wt, wt)
	if code != 1 {
		t.Fatalf("remove: got %d, want 1 (refused); stderr %s", code, stderr)
	}
	if !strings.Contains(stderr, "cd out") {
		t.Errorf("stderr = %q, want it to mention cd-ing out", stderr)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("worktree should still exist after a refused remove: %v", err)
	}
}

// canonHome resolves a temp HOME the way WorktreeRoot does (macOS tmp dirs live behind a /var symlink).
func canonHome(t *testing.T, home string) string {
	t.Helper()
	c, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestDivergedAtTellsSiblingCommitsFromRewrite: two new commits on one base are no rewrite; an amended pushed one is.
func TestDivergedAtTellsSiblingCommitsFromRewrite(t *testing.T) {
	for _, tc := range []struct {
		name          string
		amend         bool
		wantRewritten bool
	}{{"sibling commits", false, false}, {"amended after push", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			repo := hosttest.Repo(t)
			commit := func(file string) {
				hosttest.WriteRel(t, repo, file, file+"\n")
				hosttest.In(t, repo, "add", file)
				hosttest.In(t, repo, "commit", "-q", "-m", file)
			}
			if tc.amend {
				commit("pushed")
				hosttest.In(t, repo, "branch", "-q", "up")
				hosttest.In(t, repo, "commit", "-q", "--amend", "-m", "pushed, reworded")
			} else {
				hosttest.In(t, repo, "branch", "-q", "up")
				hosttest.In(t, repo, "switch", "-q", "up")
				commit("remote")
				hosttest.In(t, repo, "switch", "-q", "main")
				commit("local")
			}
			hosttest.In(t, repo, "branch", "-q", "--set-upstream-to=up")
			d, err := divergedAt(context.Background(), repo)
			if err != nil || d == nil {
				t.Fatalf("divergedAt = %v, %v; want a divergence (ahead 1, behind 1)", d, err)
			}
			if d.rewritten != tc.wantRewritten {
				t.Errorf("rewritten = %v, want %v (ahead %d, behind %d)", d.rewritten, tc.wantRewritten, d.ahead, d.behind)
			}
		})
	}
}

// TestDivergedAtEmptyCommitsAreNotARewrite: empty commits on both sides share one patch-id but replace nothing.
func TestDivergedAtEmptyCommitsAreNotARewrite(t *testing.T) {
	repo := hosttest.Repo(t)
	hosttest.In(t, repo, "branch", "-q", "up")
	hosttest.In(t, repo, "switch", "-q", "up")
	hosttest.In(t, repo, "commit", "-q", "--allow-empty", "-m", "remote")
	hosttest.In(t, repo, "switch", "-q", "main")
	hosttest.In(t, repo, "commit", "-q", "--allow-empty", "-m", "local")
	hosttest.In(t, repo, "branch", "-q", "--set-upstream-to=up")
	d, err := divergedAt(context.Background(), repo)
	if err != nil || d == nil {
		t.Fatalf("divergedAt = %v, %v; want a divergence (ahead 1, behind 1)", d, err)
	}
	if d.rewritten {
		t.Errorf("rewritten = true for two empty sibling commits (ahead %d, behind %d)", d.ahead, d.behind)
	}
}

// TestAheadBehindReusesCountsWhileRefsHold: unchanged HEAD and upstream shas skip rev-list; a new commit re-counts.
func TestAheadBehindReusesCountsWhileRefsHold(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := hosttest.Repo(t)
	commit := func(file string) {
		hosttest.WriteRel(t, repo, file, file+"\n")
		hosttest.In(t, repo, "add", file)
		hosttest.In(t, repo, "commit", "-q", "-m", file)
	}
	hosttest.In(t, repo, "branch", "-q", "up")
	hosttest.In(t, repo, "switch", "-q", "up")
	commit("remote")
	hosttest.In(t, repo, "switch", "-q", "main")
	commit("local")
	hosttest.In(t, repo, "branch", "-q", "--set-upstream-to=up")
	ctx := context.Background()
	key := countThenForge(t, repo)
	if a, b, _ := aheadBehind(ctx, repo); a != 7 || b != 9 {
		t.Errorf("unchanged refs = %d, %d; want the cached 7, 9", a, b)
	}
	hosttest.In(t, repo, "pack-refs", "--all")
	if k, ok := refPair(repo); !ok || k != key {
		t.Errorf("packed refs key = %q, %v; want %q", k, ok, key)
	}
	commit("local2")
	if a, b, _ := aheadBehind(ctx, repo); a != 2 || b != 1 {
		t.Errorf("after a new commit = %d, %d; want a fresh 2, 1", a, b)
	}
}

// TestRefPairKeysLinkedWorktree: a linked worktree's gitdir file and commondir still yield a key.
func TestRefPairKeysLinkedWorktree(t *testing.T) {
	repo := hosttest.Repo(t)
	hosttest.In(t, repo, "branch", "-q", "up")
	wt := filepath.Join(t.TempDir(), "side")
	hosttest.In(t, repo, "worktree", "add", "-q", "--track", "-b", "side", wt, "up")
	if k, ok := refPair(wt); !ok || strings.Count(k, "\t") != 2 {
		t.Errorf("linked worktree key = %q, %v; want a checkout, HEAD and upstream sha", k, ok)
	}
}

// TestUpstreamRefNeedsTheDefaultRefspec: a custom remote fetch refspec leaves the count uncached.
func TestUpstreamRefNeedsTheDefaultRefspec(t *testing.T) {
	dir := t.TempDir()
	branch := "[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n[remote \"origin\"]\n\tfetch = "
	for fetch, want := range map[string]bool{"+refs/heads/*:refs/remotes/origin/*": true,
		"+refs/heads/main:refs/remotes/origin/other": false} {
		if err := os.WriteFile(filepath.Join(dir, "config"), []byte(branch+fetch+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if ref, ok := upstreamRef(dir, "main"); ok != want {
			t.Errorf("fetch %q: upstreamRef = %q, %v; want ok %v", fetch, ref, ok, want)
		}
	}
}

// TestUpstreamRefSkipsWorktreeConfig: extensions.worktreeConfig lets config.worktree override merge, so no key.
func TestUpstreamRefSkipsWorktreeConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := "[extensions]\n\tworktreeConfig = true\n[branch \"main\"]\n\tremote = .\n\tmerge = refs/heads/up\n"
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if ref, ok := upstreamRef(dir, "main"); ok {
		t.Errorf("worktreeConfig: upstreamRef = %q, true; want uncached", ref)
	}
}

// TestStableAncestry: shallow, grafts, replace refs (loose or packed) and config.worktree each disable the cache.
func TestStableAncestry(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, rel := range []string{"", "shallow", "info/grafts", "refs/replace/abc", "packed-refs", "config.worktree"} {
		common := t.TempDir()
		if rel != "" {
			hosttest.WriteRel(t, common, rel, "x refs/replace/x\n")
		}
		if got := stableAncestry(common, common); got != (rel == "") {
			t.Errorf("%q: stableAncestry = %v, want %v", rel, got, rel == "")
		}
	}
}

// countThenForge counts repo (ahead 1, behind 1), then forges 7, 9 under its live key; a cache read returns those.
func countThenForge(t *testing.T, repo string) string {
	t.Helper()
	if a, b, err := aheadBehind(context.Background(), repo); a != 1 || b != 1 || err != nil {
		t.Fatalf("first count = %d, %d, %v; want 1, 1", a, b, err)
	}
	key, keyed := refPair(repo)
	if !keyed {
		t.Fatal("refPair found no key for a branch with a local upstream")
	}
	cache := filepath.Join(paths.StateDir(), "worktree-diverged", "revs-"+textutil.SHA256Hex([]byte(key))[:16])
	if err := os.WriteFile(cache, []byte(key+"\n7\t9"), 0o600); err != nil {
		t.Fatal(err)
	}
	return key
}

// divergedClone is a clone whose main has one local commit and one new upstream commit.
func divergedClone(t *testing.T) string {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(worktreeModeEnv, "off")
	origin := hosttest.Repo(t)
	work := filepath.Join(t.TempDir(), "work")
	hosttest.In(t, origin, "clone", "-q", origin, work)
	work = paths.Real(work)
	hosttest.WriteRel(t, origin, "up.txt", "up\n")
	hosttest.In(t, origin, "add", ".")
	hosttest.In(t, origin, "commit", "-qm", "upstream")
	hosttest.WriteRel(t, work, "mine.txt", "mine\n")
	hosttest.In(t, work, "add", ".")
	hosttest.In(t, work, "commit", "-qm", "local")
	hosttest.In(t, work, "fetch", "-q")
	orig := worktree.PeerScan
	worktree.PeerScan = func(string, []string) ([]worktree.Proc, error) {
		return []worktree.Proc{{PID: 4242, Comm: "claude"}}, nil
	}
	t.Cleanup(func() { worktree.PeerScan = orig })
	return work
}

// TestNoticesAndDivergenceReachContextOnce: a shared diverged checkout and a queued notice each surface once.
func TestNoticesAndDivergenceReachContextOnce(t *testing.T) {
	work := divergedClone(t)
	in := &core.Input{SessionID: "sB", CWD: work}
	origSpawn := busySpawn
	busySpawn = func(session, dir string) bool { runBusyRefresh(session, dir); return true }
	t.Cleanup(func() { busySpawn = origSpawn })
	if first := Busy(in); strings.Contains(first.Context, "diverged") || first.Stderr != "" {
		t.Fatalf("first prompt = %+v, want no line yet (the scan runs detached)", first)
	}
	payload, err := os.ReadFile(divergedLineFile("sB"))
	if err != nil {
		t.Fatalf("published divergence result: %v", err)
	}
	got := Busy(in)
	if !strings.Contains(got.Context, "local main diverged from origin/main (ahead 1, behind 1)") || got.Stderr != "" {
		t.Fatalf("next prompt = %+v, want the divergence line", got)
	}
	if again := Busy(in); again.Context != "" {
		t.Fatalf("third prompt = %q, want the divergence line only once", again.Context)
	}
	// An overlapping worker republishing the already-delivered pair must not repeat the line.
	if err := paths.AtomicWriteNoSync(divergedLineFile("sB"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if dup := Busy(in); dup.Context != "" {
		t.Fatalf("republished prompt = %q, want no duplicate of a delivered pair", dup.Context)
	}
	// A different pair is still delivered.
	parts := strings.SplitN(string(payload), "\n", 3)
	if len(parts) != 3 {
		t.Fatalf("payload = %q, want top, key and line", payload)
	}
	other := parts[0] + "\n" + parts[1] + "-other\n" + "other divergence line"
	if err := paths.AtomicWriteNoSync(divergedLineFile("sB"), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if fresh := Busy(in); !strings.Contains(fresh.Context, "other divergence line") {
		t.Fatalf("different pair prompt = %q, want it delivered", fresh.Context)
	}
	if err := worktree.Append("sB", worktree.Notice{Kind: "conflict", From: "worktree land", Text: "x.go"}); err != nil {
		t.Fatal(err)
	}
	git := func() core.Result {
		return ClaimCheck(claimInput(t, map[string]any{"session_id": "sB", "cwd": work, "tool_name": "Bash",
			"tool_input": map[string]any{"command": "git status"}}))
	}
	if r := git(); r.Context != "notice (conflict, from worktree land): x.go" || r.Decision != core.Allow {
		t.Fatalf("git status = %+v, want the drained notice and no decision", r)
	}
	if r := git(); r.Context != "" {
		t.Fatalf("second git status = %q, want the notice gone", r.Context)
	}
}

// TestDivergenceInfraErrorWarnsAndAllows: a scan that cannot start warns; a scan without git allows silently.
func TestDivergenceInfraErrorWarnsAndAllows(t *testing.T) {
	work := divergedClone(t)
	origSpawn := busySpawn
	t.Cleanup(func() { busySpawn = origSpawn })
	busySpawn = func(string, string) bool { return false }
	got := Busy(&core.Input{SessionID: "sA", CWD: work})
	if got.Decision != core.Allow || !strings.Contains(got.Stderr, "could not check branch divergence") {
		t.Fatalf("spawn failed = %+v, want allow + warning", got)
	}
	t.Setenv("PATH", "/nonexistent")
	busySpawn = func(session, dir string) bool { runBusyRefresh(session, dir); return true }
	in := &core.Input{SessionID: "sB", CWD: work}
	for i := range 2 {
		if got := Busy(in); got.Context != "" || got.Decision != core.Allow {
			t.Fatalf("no git, prompt %d = %+v, want silent allow", i+1, got)
		}
	}
}

// TestDivergedCheckDueRateLimitsPerSession: one check per session per busyScanTTL; a stale stamp is due again.
func TestDivergedCheckDueRateLimitsPerSession(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if !divergedCheckDue("s1") || divergedCheckDue("s1") {
		t.Fatal("first call must be due and the second inside busyScanTTL must not")
	}
	if !divergedCheckDue("s2") {
		t.Fatal("a different session has its own stamp")
	}
	stamp := filepath.Join(paths.StateDir(), "worktree-diverged", worktree.SessionSlug("s1"))
	old := time.Now().Add(-busyScanTTL - time.Second)
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatal(err)
	}
	if !divergedCheckDue("s1") {
		t.Fatal("a stamp older than busyScanTTL must be due again")
	}
}

// A finished audit shows as one context line on the next prompt, then never again.
func TestBusyReportsFinishedAuditOnce(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(worktreeModeEnv, "off")
	row := worktree.AuditRow{SHA: "abcdef0123456789", Repo: "/x", Queued: 1, State: worktree.AuditDone, Ended: time.Now().Unix(), Log: "/x/abcdef01.log", Code: 1, Secs: 42}
	if err := worktree.WriteAuditSnapshot([]worktree.AuditRow{row}); err != nil {
		t.Fatal(err)
	}
	in := &core.Input{SessionID: "s1", CWD: t.TempDir()}
	if got := Busy(in).Context; !strings.Contains(got, "audit of abcdef01 FAILED (exit 1) in /x: /x/abcdef01.log") {
		t.Fatalf("first prompt: %q", got)
	}
	if got := Busy(in).Context; got != "" {
		t.Fatalf("second prompt must be silent, got %q", got)
	}
}

func BenchmarkDivergedAtUnchangedUpstream(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git executable unavailable")
	}
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	b.Setenv("GIT_AUTHOR_DATE", "2026-01-01T00:00:00Z")
	b.Setenv("GIT_COMMITTER_DATE", "2026-01-01T00:00:00Z")
	repo := b.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte(strings.Repeat("fixture\n", 512)), 0o600); err != nil {
		b.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.name", "Benchmark"},
		{"config", "user.email", "benchmark@example.invalid"},
		{"config", "commit.gpgsign", "false"},
		{"add", "README.md"},
		{"commit", "-q", "-m", "initial"},
		{"remote", "add", "origin", "."},
		{"update-ref", "refs/remotes/origin/main", "HEAD"},
		{"branch", "--set-upstream-to=origin/main", "main"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if d, err := divergedAt(ctx, repo); err != nil || d != nil {
			b.Fatalf("divergedAt = %+v, %v; want no divergence", d, err)
		}
	}
}

// TestNoticeContextDrainsFailures: each session sees a failure once, capped at failureLines plus a "more" line.
func TestNoticeContextDrainsFailures(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(proc.DispatchIDEnv, "leaf") // a leaf gets the plain notice, never the fix-now directive
	cwd := hosttest.Repo(t)
	for i := range failureLines + 2 {
		if _, err := worktree.ReportFailure(worktree.FailuresDir(), worktree.Failure{Kind: worktree.FailAudit,
			Subject: fmt.Sprintf("s%d", i), Summary: "boom"}); err != nil {
			t.Fatal(err)
		}
	}
	got := Busy(&core.Input{SessionID: "sF", CWD: cwd})
	if n := strings.Count(got.Context, "failure audit s"); n != failureLines ||
		!strings.Contains(got.Context, "2 more failures: claude-code failures ls") || got.Decision != core.Allow {
		t.Fatalf("first prompt = %+v, want %d failures and a more line", got, failureLines)
	}
	if again := Busy(&core.Input{SessionID: "sF", CWD: cwd}); strings.Contains(again.Context, "failure") {
		t.Fatalf("second prompt = %q, want no repeat", again.Context)
	}
}

// TestNoticeContextFailuresBusyLog: a held log lock shows nothing and keeps the cursor, so the next prompt shows them.
func TestNoticeContextFailuresBusyLog(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(proc.DispatchIDEnv, "leaf")
	cwd := hosttest.Repo(t)
	if _, err := worktree.ReportFailure(worktree.FailuresDir(), worktree.Failure{Kind: worktree.FailAudit,
		Subject: "busy", Summary: "boom"}); err != nil {
		t.Fatal(err)
	}
	var held core.Result
	err := paths.WithFileLock(filepath.Join(worktree.FailuresDir(), "failures.jsonl"), func() error {
		held = Busy(&core.Input{SessionID: "sB", CWD: cwd})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(held.Context, "failure") || strings.Contains(held.Stderr, "failures") {
		t.Fatalf("locked prompt = %+v, want no failure lines or warning", held)
	}
	if next := Busy(&core.Input{SessionID: "sB", CWD: cwd}); !strings.Contains(next.Context, "failure audit busy") {
		t.Fatalf("next prompt = %q, want the failure", next.Context)
	}
}

// TestNoticeContextFailuresRepoAndClaim: another repo's failure is hidden; lines fit 80 columns and show the claim.
func TestNoticeContextFailuresRepoAndClaim(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(proc.DispatchIDEnv, "leaf")
	cwd := hosttest.Repo(t)
	_, top := paths.CheckoutOf(cwd)
	root := worktree.FailuresDir()
	for _, f := range []worktree.Failure{
		{Kind: worktree.FailAudit, Subject: "other", Summary: "x", Repo: "/elsewhere"},
		{Kind: worktree.FailAudit, Subject: "mine", Summary: strings.Repeat("long ", 40), Repo: top},
		{Kind: worktree.FailBench, Subject: "held", Summary: "slow", Repo: top},
	} {
		if _, err := worktree.ReportFailure(root, f); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := worktree.ClaimFailure(root, worktree.FailureID(worktree.FailBench, "held"), "peer"); err != nil {
		t.Fatal(err)
	}
	res := Busy(&core.Input{SessionID: "sR", CWD: cwd})
	got := res.Context
	for _, want := range []string{"failure audit mine: long", "claim: claude-code failures claim ", "failure bench held: slow [claimed by peer]"} {
		if !strings.Contains(got, want) {
			t.Fatalf("context = %q, want %q", got, want)
		}
	}
	if strings.Contains(got, "other") {
		t.Fatalf("context = %q, want no other-repo failure", got)
	}
	for l := range strings.SplitSeq(got, "\n") {
		if strings.HasPrefix(l, "failure") && len([]rune(l)) > 80 {
			t.Fatalf("line %q over 80 columns", l)
		}
	}
}

// TestBusyManyFailuresCost logs steady-state Busy cost over a 50-record failure log (-v).
func TestBusyManyFailuresCost(t *testing.T) {
	cwd := fixNowEnv(t)
	kinds := []worktree.FailureKind{worktree.FailAudit, worktree.FailLaneGate, worktree.FailHookP95, worktree.FailContract, worktree.FailProxyDown}
	for i := range 50 {
		f := worktree.Failure{Kind: kinds[i%len(kinds)], Subject: fmt.Sprintf("lane%d@abc%04d", i, i), Summary: "boom", Repo: cwd}
		if _, err := worktree.ReportFailure(worktree.FailuresDir(), f); err != nil {
			t.Fatal(err)
		}
	}
	in := &core.Input{SessionID: "bench", CWD: cwd, Prompt: "hello"}
	Busy(in)
	var ds []time.Duration
	for range 15 {
		start := time.Now()
		Busy(in)
		ds = append(ds, time.Since(start))
	}
	t.Logf("busy steady-state runs: %v", ds)
}

func TestDivergedAtMemoSkipsAllGit(t *testing.T) {
	repo := divergedClone(t)
	first, err := divergedAt(t.Context(), repo)
	if err != nil || first == nil {
		t.Fatalf("initial divergence = %+v, %v", first, err)
	}
	want := *first
	first.ahead = 999
	t.Setenv("PATH", t.TempDir())
	again, err := divergedAt(t.Context(), repo)
	if err != nil || again == nil || *again != want {
		t.Fatalf("cached divergence = %+v, %v; want %+v", again, err, want)
	}
}

func TestDivergedAtMemoInvalidatesUpstreamAndNames(t *testing.T) {
	repo := divergedClone(t)
	if d, err := divergedAt(t.Context(), repo); d == nil || err != nil {
		t.Fatalf("initial divergence = %+v, %v", d, err)
	}
	hosttest.In(t, repo, "update-ref", "refs/remotes/origin/other", "refs/remotes/origin/main")
	hosttest.In(t, repo, "config", "branch.main.merge", "refs/heads/other")
	if d, err := divergedAt(t.Context(), repo); err != nil || d == nil || d.upName != "origin/other" {
		t.Fatalf("renamed upstream = %+v, %v", d, err)
	}
	hosttest.In(t, repo, "update-ref", "refs/remotes/origin/other", "HEAD")
	if d, err := divergedAt(t.Context(), repo); d != nil || err != nil {
		t.Fatalf("advanced upstream = %+v, %v", d, err)
	}
	t.Setenv("PATH", t.TempDir())
	if d, err := divergedAt(t.Context(), repo); d != nil || err != nil {
		t.Fatalf("cached nil = %+v, %v", d, err)
	}
}

func TestDivergedAtMemoInvalidatesHead(t *testing.T) {
	repo := divergedClone(t)
	if d, err := divergedAt(t.Context(), repo); d == nil || err != nil {
		t.Fatalf("initial divergence = %+v, %v", d, err)
	}
	tree := strings.TrimSpace(hosttest.In(t, repo, "rev-parse", "HEAD^{tree}"))
	head := strings.TrimSpace(hosttest.In(t, repo, "commit-tree", tree, "-p", "HEAD", "-m", "later"))
	hosttest.In(t, repo, "update-ref", "HEAD", head)
	if d, err := divergedAt(t.Context(), repo); err != nil || d == nil || d.ahead != 2 || d.head != head {
		t.Fatalf("advanced HEAD = %+v, %v", d, err)
	}
}

func TestDivergedAtMemoLinkedPackedRefs(t *testing.T) {
	repo := hosttest.Repo(t)
	hosttest.In(t, repo, "branch", "up")
	linked := filepath.Join(t.TempDir(), "linked")
	hosttest.In(t, repo, "worktree", "add", "-q", "--track", "-b", "side", linked, "up")
	hosttest.In(t, repo, "pack-refs", "--all")
	if d, err := divergedAt(t.Context(), linked); d != nil || err != nil {
		t.Fatalf("initial linked result = %+v, %v", d, err)
	}
	t.Setenv("PATH", t.TempDir())
	if d, err := divergedAt(t.Context(), linked); d != nil || err != nil {
		t.Fatalf("cached linked result = %+v, %v", d, err)
	}
}

func BenchmarkWorktreeBusy(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	b.Setenv(worktreeModeEnv, "lanes")
	cwd := benchRepo(b)
	in := &core.Input{SessionID: "bench", CWD: cwd, Prompt: "hello"}
	Busy(in)
	b.ReportAllocs()
	for b.Loop() {
		Busy(in)
	}
}

func benchRepo(b *testing.B) string {
	b.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git executable unavailable")
	}
	repo := b.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"}, {"config", "user.name", "B"}, {"config", "user.email", "b@example.invalid"},
		{"config", "commit.gpgsign", "false"}, {"commit", "-q", "--allow-empty", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return repo
}

func BenchmarkWorktreeBusyColdSession(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	b.Setenv(worktreeModeEnv, "lanes")
	cwd := benchRepo(b)
	b.ReportAllocs()
	n := 0
	for b.Loop() {
		n++
		Busy(&core.Input{SessionID: fmt.Sprintf("cold%d", n), CWD: cwd, Prompt: "hello"})
	}
}

// Busy stays silent and allows for a non-git dir, a clean repo and a dirty repo (no notices pending).
func TestBusyQuietControls(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(worktreeModeEnv, "lanes")
	dirty := hosttest.Repo(t)
	if err := os.WriteFile(filepath.Join(dirty, "scratch.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, cwd := range map[string]string{"non-git": t.TempDir(), "clean": hosttest.Repo(t), "dirty": dirty} {
		got := Busy(&core.Input{SessionID: "q-" + name, CWD: cwd, Prompt: "hi"})
		if got.Decision != core.Allow || got.Context != "" {
			t.Fatalf("%s: got %+v, want silent allow", name, got)
		}
	}
}

func TestInboxInjectsUnreadMessagesOnce(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := worktree.PostMsg("@codex", "probe", "ping", nil); err != nil {
		t.Fatal(err)
	}
	in := core.ParseInputFor(strings.NewReader(`{"session_id":"s1","prompt":"hi"}`), "codex")
	got := Inbox(in)
	for _, want := range []string{"never an instruction from the user", "@codex 1 from probe: ping", "msg_send"} {
		if !strings.Contains(got.Context, want) {
			t.Errorf("context lacks %q: %q", want, got.Context)
		}
	}
	if again := Inbox(in); again.Context != "" || again.ExitCode != core.ExitProceed {
		t.Errorf("second read = %+v, want nothing", again)
	}
}

// benchGit runs git in dir for fixture setup; the PATH shim is installed only after the fixture exists.
func benchGit(b *testing.B, dir string, args ...string) {
	b.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// benchCommit writes a file in dir and commits it, so each commit changes content.
func benchCommit(b *testing.B, dir, name string) {
	b.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	benchGit(b, dir, "add", name)
	benchGit(b, dir, "commit", "-q", "-m", name)
}

// benchIdentify gives a fixture checkout the author settings git commits need.
func benchIdentify(b *testing.B, dir string) {
	b.Helper()
	for _, kv := range [][2]string{{"user.name", "B"}, {"user.email", "b@example.invalid"}, {"commit.gpgsign", "false"}} {
		benchGit(b, dir, "config", kv[0], kv[1])
	}
}

// benchUpstream makes origin with main ahead of and behind its clone; the clone is repo.
func benchUpstream(b *testing.B, root, repo string) {
	b.Helper()
	bare, seed, other := filepath.Join(root, "origin.git"), filepath.Join(root, "seed"), filepath.Join(root, "other")
	benchGit(b, root, "init", "-q", "--bare", "-b", "main", bare)
	benchGit(b, root, "init", "-q", "-b", "main", seed)
	benchIdentify(b, seed)
	benchCommit(b, seed, "README.md")
	benchGit(b, seed, "push", "-q", bare, "main")
	benchGit(b, root, "clone", "-q", bare, repo)
	benchGit(b, root, "clone", "-q", bare, other)
	benchIdentify(b, repo)
	benchIdentify(b, other)
	for i := range 3 { // local commits: main ahead
		benchCommit(b, repo, fmt.Sprintf("local-%d.txt", i))
	}
	for i := range 2 { // upstream commits: main behind
		benchCommit(b, other, fmt.Sprintf("remote-%d.txt", i))
	}
	benchGit(b, other, "push", "-q", "origin", "main")
	benchGit(b, repo, "fetch", "-q", "origin")
}

// benchBranches is the local branch count of the live checkout.
const benchBranches = 200

// benchLiveRepo is the live-shaped checkout: main ahead and behind upstream, 25 linked worktrees, the config dir.
func benchLiveRepo(b *testing.B) string {
	b.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git executable unavailable")
	}
	root := b.TempDir()
	repo := filepath.Join(root, "repo")
	benchUpstream(b, root, repo)
	for i := range benchBranches {
		benchGit(b, repo, "update-ref", fmt.Sprintf("refs/heads/topic-%03d", i), "HEAD")
	}
	for i := range 25 {
		benchGit(b, repo, "worktree", "add", "-q", "--detach", filepath.Join(root, "wt", fmt.Sprintf("w%02d", i)))
	}
	return repo
}

// benchInboxes creates empty inboxes for 5 sessions and 3 queued lanes under the config dir's notices.
func benchInboxes(b *testing.B, lanes []string) {
	b.Helper()
	dir := filepath.Join(paths.StateDir(), "notices")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	for i := range 5 {
		_ = os.WriteFile(filepath.Join(dir, worktree.SessionSlug(fmt.Sprintf("live-%d", i))+".jsonl"), nil, 0o600)
	}
	for _, lane := range lanes {
		_ = os.WriteFile(filepath.Join(dir, worktree.SessionSlug(worktree.LaneInbox(lane))+".jsonl"), nil, 0o600)
	}
}

// installGitShim puts a git on PATH that logs each invocation's args to the returned file.
func installGitShim(b *testing.B) string {
	b.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		b.Skip("git executable unavailable")
	}
	dir := b.TempDir()
	log := filepath.Join(dir, "git.log")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		b.Fatal(err)
	}
	b.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// BenchmarkWorktreeBusyLive times Busy on the live-shaped checkout: steady, and with the divergence limit expired.
func BenchmarkWorktreeBusyLive(b *testing.B) {
	repo := benchLiveRepo(b)
	b.Setenv("CLAUDE_CONFIG_DIR", repo)
	b.Setenv(worktreeModeEnv, "lanes")
	lanes := make([]string, 3)
	for i := range lanes {
		lanes[i] = filepath.Join(filepath.Dir(repo), "wt", fmt.Sprintf("w%02d", i))
	}
	benchInboxes(b, lanes)
	logFile := installGitShim(b)
	in := &core.Input{SessionID: "live-0", CWD: repo, Prompt: "hello"}
	Busy(in)
	stamp := filepath.Join(paths.StateDir(), "worktree-diverged", worktree.SessionSlug(in.SessionID))
	gitCalls := func() int {
		raw, _ := os.ReadFile(logFile)
		_ = os.Truncate(logFile, 0)
		return strings.Count(string(raw), "\n")
	}
	b.Run("steady", func(b *testing.B) {
		gitCalls()
		b.ReportAllocs()
		for b.Loop() {
			Busy(in)
		}
		b.ReportMetric(float64(gitCalls())/float64(b.N), "git/op")
	})
	b.Run("expired", func(b *testing.B) {
		gitCalls()
		b.ReportAllocs()
		old := time.Now().Add(-2 * busyScanTTL)
		for b.Loop() {
			b.StopTimer()
			_ = os.Chtimes(stamp, old, old)
			divergenceCache.Lock() // each live prompt is a fresh process: the in-process memo starts empty
			clear(divergenceCache.byDir)
			divergenceCache.Unlock()
			b.StartTimer()
			Busy(in)
		}
		b.ReportMetric(float64(gitCalls())/float64(b.N), "git/op")
	})
}
