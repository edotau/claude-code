package memory

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// sessionStartContext runs StartSession and returns the context it renders ("" when silent).
func sessionStartContext(t *testing.T, session, cwd string) string {
	t.Helper()
	return StartSession(session, cwd, time.Now(), nil)
}

// memoryGitRepo git-inits a fresh repo under a temp dir, skipping the test when git is missing.
func memoryGitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := filepath.Join(t.TempDir(), "repo")
	initEmptyRepo(t, repo)
	return repo
}

func TestSessionStartAutoInitAndNotice(t *testing.T) {
	repo := memoryGitRepo(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	cutoverStore(t)
	sub := filepath.Join(repo, "sub")
	_ = os.MkdirAll(sub, 0o755)
	// Only UUID-shaped ids advance the chain and resetSeen; probe ids like "probe-x" never clobber it.
	const (
		s0 = "00000000-0000-4000-8000-000000000000"
		s1 = "11111111-1111-4111-8111-111111111111"
		s2 = "22222222-2222-4222-8222-222222222222"
	)
	if got := sessionStartContext(t, s0, sub); got != "" || bankExists() {
		t.Errorf("a repo subdir must not be scaffolded: %q", got)
	}
	// the unified surface is catalog + focus only; seed a catalog so the scaffold notice has a surface to ride on
	write(t, filepath.Join(paths.MemoryStoreDir(), catalogFile), "# Memory catalog\n")
	got := sessionStartContext(t, s1, repo)
	if !strings.Contains(got, "Memory bank scaffolded at") {
		t.Fatalf("auto-init surface: %q", got)
	}
	_ = writeUpdateResult(s1, updateResult{status: updateFailed, time: time.Now(), log: "/x.log"})
	got = sessionStartContext(t, s2, repo)
	if strings.Contains(got, "scaffolded") {
		t.Errorf("notice must not re-announce the scaffold: %q", got[:min(len(got), 500)])
	}
	for _, want := range []string{"Previous session: " + s1, "did not complete (failed) (log: /x.log)"} {
		if !strings.Contains(got, want) {
			t.Errorf("notice lacks %q: %q", want, got[:min(len(got), 500)])
		}
	}
	t.Setenv(UpdateChildEnv, "1")
	sessionStartContext(t, "child", repo) // a non-UUID update-child id: excluded by IsUpdateChild regardless of shape
	if e, ok := readChain(filepath.Join(paths.MemoryStateDir(), "last-session")); !ok || e != s2 {
		t.Errorf("an update child advanced the session chain: %+v ok=%v", e, ok)
	}
}

// A non-UUID (probe) id never overwrites last-session or seeds a seen-set; a real UUID still does.
func TestSessionStartProbeIDDoesNotClobberLastSession(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	repo := filepath.Join(t.TempDir(), "repo")
	initEmptyRepo(t, repo)
	const real = "33333333-3333-4333-8333-333333333333"
	StartSession(real, repo, time.Now(), nil)
	chain := filepath.Join(paths.MemoryStateDir(), "last-session")
	if e, ok := readChain(chain); !ok || e != real {
		t.Fatalf("a UUID session id must advance last-session: %+v ok=%v", e, ok)
	}
	StartSession("probe-x", repo, time.Now(), nil)
	if e, ok := readChain(chain); !ok || e != real {
		t.Errorf("a probe id must not clobber last-session: got %+v, want %s", e, real)
	}
}

// cutoverStore creates the flat store's git repo, the state memoryContext needs before repairing a native link.
func cutoverStore(t *testing.T) {
	t.Helper()
	if err := StoreRepo().Ensure(); err != nil {
		t.Fatal(err)
	}
}

// After the cutover StartSession repairs the cwd's native memory link to its repo store dir.
func TestSessionStartLinksNativeMemoryAfterCutover(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	cutoverStore(t)

	repo := filepath.Join(t.TempDir(), "repo")
	initEmptyRepo(t, repo)
	// Pre-scaffold the store (steady state: the bank exists) so this test isolates the link-repair contract.
	ensureBank(t)

	StartSession("s1", repo, time.Now(), nil)

	res, ok := linkNativeFor(repo, nil)
	if !ok {
		t.Fatal("linkNativeFor ok=false after cutover")
	}
	if res.action != "ok" {
		t.Errorf("link action after SessionStart = %s, want ok (already linked)", res.action)
	}
	fi, err := os.Lstat(res.link)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("SessionStart did not create a native-memory symlink at %s: %v", res.link, err)
	}
	target, err := os.Readlink(res.link)
	if err != nil || target != res.target {
		t.Errorf("link -> %q, want %s (%v)", target, res.target, err)
	}
}

// A repo's first start after the cutover links native memory to Init's scaffolded store, never a <slug>--<hash> dir.
func TestSessionStartFirstSessionLinksScaffoldedStore(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	cutoverStore(t)
	repo := filepath.Join(t.TempDir(), "proj")
	initEmptyRepo(t, repo)

	StartSession("first", repo, time.Now(), nil)

	res, ok := linkNativeFor(repo, nil)
	if !ok || res.action != "ok" || res.target != paths.MemoryStoreDir() {
		t.Errorf("native link after first SessionStart = %+v ok=%v, want ok -> %s", res, ok, paths.MemoryStoreDir())
	}
}

// idle backdates tr's mtime so the transcript reads as quiet.
func idle(t *testing.T, path string, d time.Duration) {
	t.Helper()
	at := time.Now().Add(-d)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// An update worker's own SessionStart never dispatches the catch-up sweep.
func TestSessionStartCatchUpUpdateChildNeverSpawns(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	repo := filepath.Join(t.TempDir(), "repo")
	initEmptyRepo(t, repo)
	if _, err := Init(); err != nil {
		t.Fatal(err)
	}
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	hosttest.WriteEdits(t, tr, 5)
	idle(t, tr, 20*time.Minute)
	chain := filepath.Join(paths.MemoryStateDir(), "last-session")
	writeChain(chain, "prev3")
	var sweeps int
	orig := spawn.catchup
	spawn.catchup = func(string, string) bool { sweeps++; return true }
	t.Cleanup(func() { spawn.catchup = orig })

	t.Setenv(UpdateChildEnv, "1")
	got := StartSession("44444444-4444-4444-8444-444444444445", repo, time.Now(), nil)
	if sweeps != 0 {
		t.Errorf("an update child must never spawn the catch-up sweep, calls=%d", sweeps)
	}
	if strings.Contains(got, "Catching up") {
		t.Errorf("an update child's SessionStart must not surface the catch-up note: %q", got)
	}
}

func TestStartWorkersRetriesFailedWakeForPendingJob(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := enqueue(job{Kind: "dream", Key: "today"}); err != nil {
		t.Fatal(err)
	}
	orig := spawn.catchup
	calls := 0
	spawn.catchup = func(string, string) bool { calls++; return calls > 1 }
	t.Cleanup(func() { spawn.catchup = orig })
	now := time.Now()
	startWorkers("/tmp", "probe", now, false)
	startWorkers("/tmp", "probe", now, false)
	if calls != 2 {
		t.Fatalf("coalesced pending job wake attempts = %d, want 2", calls)
	}
}

// A corrupt or relative root-<id> file is replaced by the first valid root instead of lingering all session.
func TestRecordSessionRootRepairsCorruptFile(t *testing.T) {
	isolatedConfig(t)
	const id = "11111111-2222-3333-4444-555555555555"
	cwd := canonTemp(t, t.TempDir())
	for _, bad := range []string{"relative/path\n", "\n"} {
		path := sessionRootPath(id)
		write(t, path, bad)
		recordSessionRoot(id, cwd, nil)
		got, err := os.ReadFile(path)
		if err != nil || !strings.HasPrefix(string(got), "/") {
			t.Fatalf("bad %q not repaired: %q, %v", bad, got, err)
		}
		if SessionRoot(id, "fallback") == "fallback" {
			t.Errorf("SessionRoot still falls back after repairing %q", bad)
		}
	}
}

func TestRecordSessionRootReportsLockTimeout(t *testing.T) {
	isolatedConfig(t)
	orig := sessionRootLockWait
	sessionRootLockWait = 50 * time.Millisecond
	t.Cleanup(func() { sessionRootLockWait = orig })
	const id = "11111111-2222-3333-4444-555555555555"
	cwd := canonTemp(t, t.TempDir())
	path := sessionRootPath(id)
	write(t, path+".lock", "")
	stderr, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = stderr
	t.Cleanup(func() {
		os.Stderr = original
		if err := stderr.Close(); err != nil {
			t.Error(err)
		}
	})
	ran, err := paths.TryFileLock(path+".lock", 0, func() error {
		recordSessionRoot(id, cwd, nil)
		return nil
	})
	if err != nil || !ran {
		t.Fatalf("hold session-root lock: ran=%v, err=%v", ran, err)
	}
	output, err := os.ReadFile(stderr.Name())
	if err != nil {
		t.Fatal(err)
	}
	want := "memory-start: record session root: " + paths.ErrLockTimeout.Error() + ": " + path + ".lock\n"
	if string(output) != want {
		t.Errorf("lock timeout diagnostic: got %q, want %q", output, want)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("session root must remain unwritten while locked: %v", err)
	}
}

// The catalog and Parked section leave the injected surface (a pointer and a count stay); recall still finds them.
func TestUnifiedSurfaceFocusOnly(t *testing.T) {
	isolatedConfig(t)
	initStore(t)
	repo := gitRepo(t, t.TempDir(), "proj")
	err := EnsureBank("")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(paths.MemoryStoreDir(), catalogFile), "# Memory catalog\n\n- proj — hook · last never -> proj/MEMORY.md\n")
	write(t, Path("activeContext.md"), "# Active Context\n\n"+
		"## Current Focus\n\n- shipping the router\n\n"+
		"## Open Questions\n\n- should not appear\n\n"+
		"## Blockers\n\n- none\n\n"+
		"## Next Steps\n\n- ship it\n\n"+
		"## Parked\n\n- should not appear either\n")
	write(t, Path("progress.md"), "# Progress\n\n"+
		"## What Works\n\n- should not appear\n\n"+
		"## In Progress\n\n- the router\n\n"+
		"## What's Next\n\n- should not appear\n")

	s := sessionSurface(repo)
	for _, want := range []string{"## Current Focus", "shipping the router",
		"## Blockers", "## Next Steps", "ship it", "## In Progress", "the router"} {
		if !strings.Contains(s, want) {
			t.Errorf("surface missing %q:\n%s", want, s)
		}
	}
	for _, absent := range []string{"Open Questions", "should not appear", "What Works", "What's Next"} {
		if strings.Contains(s, absent) {
			t.Errorf("surface carried an out-of-scope section (%q):\n%s", absent, s)
		}
	}
	if n := len([]rune(s)); n > totalCapChars {
		t.Errorf("unified surface %d chars > cap %d", n, totalCapChars)
	}
}

// TestKnowledgeIsSearchedAndCataloged: memory/<bank>/knowledge notes (not its README) are search hits and catalog rows.
func TestKnowledgeIsSearchedAndCataloged(t *testing.T) {
	isolatedConfig(t)
	write(t, paths.MemorySub("knowledge", "README.md"), "# Knowledge\nzebracorn readme\n")
	write(t, paths.MemorySub("knowledge", "zebra.md"), "# Zebra\nZebracorn invariant: probes never ship.\n")
	hits := searchBanks("zebracorn invariant probes", 5)
	if len(hits) == 0 || hits[0].Bank != "knowledge" || hits[0].File != "zebra.md" {
		t.Fatalf("knowledge not ranked first: %+v", hits)
	}
	for _, h := range hits {
		if h.File == "README.md" {
			t.Errorf("the tier README was indexed as knowledge")
		}
	}
	c, err := BuildCatalog(time.Now())
	if err != nil || !strings.Contains(c, "## Knowledge") || !strings.Contains(c, "zebra.md — Zebracorn invariant") || strings.Contains(c, "README.md —") {
		t.Errorf("catalog knowledge section wrong (err=%v):\n%s", err, c)
	}
}

// TestUnifiedSurfaceFallsBackWhenNativeUnlinked: only a missing/blocked native link adds the store's MEMORY.md.
func TestUnifiedSurfaceFallsBackWhenNativeUnlinked(t *testing.T) {
	isolatedConfig(t)
	initStore(t)
	repo := canonTemp(t, t.TempDir())
	initEmptyRepo(t, repo)
	ensureBank(t)
	write(t, filepath.Join(paths.MemoryStoreDir(), nativeIndexFile), "- [Topic](topic.md) — fallback marker\n")
	if s := sessionSurface(repo); !strings.Contains(s, "native link missing") || !strings.Contains(s, "fallback marker") {
		t.Fatalf("unlinked surface lacks the MEMORY.md fallback:\n%s", s)
	}
	if _, ok := linkNativeFor(repo, nil); !ok {
		t.Fatal("linkNativeFor failed")
	}
	if s := sessionSurface(repo); strings.Contains(s, "native link missing") {
		t.Errorf("linked surface still carries the fallback:\n%s", s)
	}
}

// BenchmarkResetSeen200Files times SessionStart resetSeen over a realistic 200-file memory bank.
func BenchmarkResetSeen200Files(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	for _, sub := range []string{"archive", "notes", "feedback", "techdebt", "knowledge"} {
		if err := os.MkdirAll(paths.MemorySubDir(sub), 0o700); err != nil {
			b.Fatal(err)
		}
	}
	active := "# Active Context\n\n## Current Focus\n- optimize session start latency\n\n## Next Steps\n- land prompt hooks\n"
	if err := os.WriteFile(Path("activeContext.md"), []byte(active), 0o600); err != nil {
		b.Fatal(err)
	}
	for i := range 70 {
		body := fmt.Sprintf("# Archive %d\n- entry %d with details about old work\n", i, i)
		_ = os.WriteFile(paths.MemorySub("archive", fmt.Sprintf("a%03d.md", i)), []byte(body), 0o600)
	}
	for i := range 70 {
		body := fmt.Sprintf("---\nname: note-%d\ndescription: note %d\n---\n\nbody line %d\n", i, i, i)
		_ = os.WriteFile(paths.MemorySub("notes", fmt.Sprintf("n%03d.md", i)), []byte(body), 0o600)
	}
	for i := range 60 {
		body := fmt.Sprintf("---\nname: fb-%d\ndescription: feedback %d\n---\n\nrule line %d\n", i, i, i)
		_ = os.WriteFile(paths.MemorySub("feedback", fmt.Sprintf("f%03d.md", i)), []byte(body), 0o600)
	}
	surface := "<!-- surface -->\n## Current Focus\n- optimize session start latency\n"
	const sid = "11111111-1111-4111-8111-111111111111"
	b.ReportAllocs()
	for b.Loop() {
		resetSeen(sid, surface)
	}
}
