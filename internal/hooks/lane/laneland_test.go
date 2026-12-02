package lane

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/dev/worktree/worktreetest"
	"github.com/edotau/claude-code/internal/memory/memtest"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

func TestLaneLandVerdict(t *testing.T) {
	for report, want := range map[string]string{
		"done\nUNFIXED: none":         "none",
		"done\n**UNFIXED: none.**":    "none",
		"done":                        "missing",
		"UNFIXED:":                    "missing",
		"UNFIXED: a flaky test; lint": "a flaky test; lint",
		"UNFIXED: tests not run (hook blocks leaf go test)": "none",
		"UNFIXED: tests not run; lint":                      "lint",
	} {
		if got := laneVerdict(report); got != want {
			t.Errorf("laneVerdict(%q) = %q, want %q", report, got, want)
		}
	}
}

func TestLaneLandLeafReportReadsHandback(t *testing.T) {
	tr := filepath.Join(t.TempDir(), "agent-a.jsonl")
	line := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t","name":"SubagentHandback",` +
		`"input":{"message":"ok\nUNFIXED: none"}}]}}` + "\n"
	if err := os.WriteFile(tr, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := laneVerdict(leafReport(tr)); got != "none" {
		t.Fatalf("verdict from the hand-back = %q, want none", got)
	}
}

// A hand-back the hook denied (is_error result) is not the lane's report.
func TestLaneLandLeafReportSkipsDeniedHandback(t *testing.T) {
	tr := filepath.Join(t.TempDir(), "agent-a.jsonl")
	lines := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t","name":"SubagentHandback",` +
		`"input":{"message":"claimed\nUNFIXED: none"}}]}}` + "\n" +
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t","is_error":true,"content":"denied"}]}}` + "\n" +
		`{"type":"assistant","message":{"content":[{"type":"text","text":"still working\nUNFIXED: left"}]}}` + "\n"
	if err := os.WriteFile(tr, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := leafReport(tr); strings.Contains(got, "claimed") {
		t.Fatalf("leafReport = %q, read a denied hand-back", got)
	}
}

func TestLaneLandTranscriptStampMovesWhenLeafRunsAgain(t *testing.T) {
	tr := filepath.Join(t.TempDir(), "agent-a.jsonl")
	if err := os.WriteFile(tr, []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seen := transcriptStamp(tr)
	f, err := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("b\n")
	f.Close()
	if transcriptStamp(tr) == seen {
		t.Fatal("stamp unchanged after the leaf wrote again")
	}
}

func TestLaneLandRestrictionFiles(t *testing.T) {
	got := restrictionFiles([]string{"internal/hooks/safety/safety.go", "internal/platform/settings/hookspec.go",
		"settings.json", "README.md", "internal/hooks/laneland.go", "(diff unreadable)"})
	want := []string{"internal/hooks/safety/safety.go", "internal/platform/settings/hookspec.go", "settings.json", "(diff unreadable)"}
	if !slices.Equal(got, want) {
		t.Fatalf("restrictionFiles = %v, want %v", got, want)
	}
}

func TestLaneLandSameGoTokens(t *testing.T) {
	base := "package a\n\n// one\n// two\nvar X = deny(\"a\")\n"
	cases := []struct {
		name, b string
		want    bool
	}{
		{"comment lines folded", "package a\n\n// one two\nvar X = deny(\"a\")\n", true},
		{"matcher added", "package a\n\n// one\nvar X = deny(\"a\", \"b\")\n", false},
		{"directive added", "//go:build linux\n" + base, false},
		{"unscannable", "package a\nvar X = \"unterminated\n", false},
	}
	for _, c := range cases {
		if got := sameGoTokens(base, c.b); got != c.want {
			t.Errorf("%s: sameGoTokens = %v, want %v", c.name, got, c.want)
		}
	}
}

const firstQueued, laterQueued = 100, 200

func mustQueue(t *testing.T, q worktree.QueuedLane) {
	t.Helper()
	if err := worktree.EnqueueWithin(10*time.Second, q); err != nil {
		t.Fatal(err)
	}
}

// EnqueueWithin twice keeps one entry and its first time; Dequeue twice leaves no file.
func TestLaneLandQueueIdempotent(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	main, lane := t.TempDir(), t.TempDir()
	mustQueue(t, worktree.QueuedLane{Lane: lane, Repo: main, Reason: "uncommitted work", QueuedAt: firstQueued})
	mustQueue(t, worktree.QueuedLane{Lane: lane, Repo: main, Reason: "unfixed items", QueuedAt: laterQueued})
	got := worktree.Queued(main)
	if len(got) != 1 || got[0].QueuedAt != laterQueued || got[0].Reason != "unfixed items" {
		t.Fatalf("queue after two enqueues = %+v", got)
	}
	for range 2 {
		if err := worktree.Dequeue(lane); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(worktree.LandQueueFile()); !os.IsNotExist(err) {
		t.Fatalf("queue file after dequeue: %v", err)
	}
}

func TestLaneLandQueueDropsRemovedLane(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	main, lane := t.TempDir(), t.TempDir()
	mustQueue(t, worktree.QueuedLane{Lane: lane, Repo: main, Reason: "uncommitted work"})
	if err := os.Remove(lane); err != nil {
		t.Fatal(err)
	}
	if got := worktree.Queued(main); len(got) != 0 {
		t.Fatalf("a removed lane stays queued: %+v", got)
	}
}

func TestJobDoneReloadsRecord(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rec := agent.NewRecord("claude", agent.RunOptions{Prompt: "p"}, time.Now())
	rec.ID, rec.PID = "job-reload", os.Getpid()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	if jobFinished(rec) {
		t.Fatal("live PID reported finished")
	}
	stale := rec
	rec.PID = 0
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	if !jobFinished(stale) {
		t.Fatal("PID 0 reported unfinished")
	}
}

func TestHandbackVerdictReadsTypedStatus(t *testing.T) {
	for h, want := range map[string]wire.Handback{
		"none":          {Status: "DONE", Summary: "s"},
		"BLOCKED":       {Status: "BLOCKED", Summary: "s"},
		"x; y":          {Status: "DONE", Unfixed: []string{"x", "y"}},
		"NEEDS_CONTEXT": {Status: "NEEDS_CONTEXT", Unfixed: []string{"none."}},
	} {
		if got := HandbackVerdict(&want); got != h {
			t.Errorf("HandbackVerdict(%+v) = %q, want %q", want, got, h)
		}
	}
	if got := HandbackVerdict(&wire.Handback{Status: "DONE_WITH_CONCERNS", Summary: "s"}); got != "none" {
		t.Errorf("DONE_WITH_CONCERNS with no unfixed items = %q, want none", got)
	}
}

func TestLaneQueueOncePerSession(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	main, a, b := t.TempDir(), t.TempDir(), t.TempDir()
	initEmptyRepo(t, main)
	main = paths.Canon(main)
	tip := int64(0)
	laneTipTime = func(string) int64 { return tip }
	t.Cleanup(func() { laneTipTime = func(string) int64 { return 0 } })
	mustQueue(t, worktree.QueuedLane{Lane: a, Repo: main, Reason: "uncommitted work", QueuedAt: firstQueued})
	mustQueue(t, worktree.QueuedLane{Lane: b, Repo: main, Reason: "unfixed items", QueuedAt: firstQueued})
	if got := laneQueueContext(main, "s1"); strings.Count(got, "land queue:") != 2 {
		t.Fatalf("first prompt = %q", got)
	}
	if got := laneQueueContext(main, "s1"); got != "" {
		t.Fatalf("unchanged queue printed again: %q", got)
	}
	mustQueue(t, worktree.QueuedLane{Lane: a, Repo: main, Reason: "changed reason", QueuedAt: firstQueued})
	if got := laneQueueContext(main, "s1"); !strings.Contains(got, "changed reason") || strings.Contains(got, "unfixed items") {
		t.Fatalf("changed entry = %q", got)
	}
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	if got := laneQueueContext(main, "s1"); !strings.Contains(got, "1 lanes queued") || strings.Contains(got, filepath.Base(b)) {
		t.Fatalf("missing lane = %q", got)
	}
	tip = firstQueued + 1
	if got := laneQueueContext(main, "s1"); got != "" {
		t.Fatalf("moved tip kept its entry: %q", got)
	}
}

func TestJudgeCleanLaneIsQueuedNotLanded(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	lane := paths.Canon(t.TempDir())
	initEmptyRepo(t, lane)
	inspect := inspectLane
	t.Cleanup(func() { inspectLane = inspect })
	inspectLane = func(j laneJob, repo *worktree.Repo, _ string) (worktree.QueuedLane, bool, bool) {
		return worktree.QueuedLane{Lane: j.lane, Repo: repo.Main}, false, false
	}
	judgeLane(laneJob{lane: lane, verdict: "none"}, filepath.Join(t.TempDir(), "base"))
	got := worktree.Queued("")
	if len(got) != 1 || got[0].Lane != lane || !strings.Contains(got[0].Next, "worktree land") {
		t.Fatalf("queue = %+v, want the clean lane queued with its land command", got)
	}
}

func TestQueueLaneBusyLockIsReported(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	lane := paths.Canon(t.TempDir())
	budget, attempt, pause := laneQueueBudget, laneQueueAttempt, laneQueuePause
	t.Cleanup(func() { laneQueueBudget, laneQueueAttempt, laneQueuePause = budget, attempt, pause })
	laneQueueBudget, laneQueueAttempt, laneQueuePause = 300*time.Millisecond, 20*time.Millisecond, 20*time.Millisecond
	file := worktree.LandQueueFile()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if ran, err := paths.TryFileLock(file+".lock", time.Second, func() error {
		queueLane(laneJob{lane: lane}, worktree.QueuedLane{Reason: "x"})
		return nil
	}); !ran || err != nil {
		t.Fatalf("hold lock: ran=%v err=%v", ran, err)
	}
	fails, err := worktree.ListFailures(worktree.FailuresDir())
	if err != nil || len(fails) != 1 || fails[0].Subject != filepath.Base(lane) || fails[0].Kind != worktree.FailLaneGate {
		t.Fatalf("failures = %+v, err %v", fails, err)
	}
}

var (
	emptyOnce sync.Once
	emptyTmpl string
	emptyErr  error
)

// initEmptyRepo makes dir a `git init -q` repo by copying a template built once per package run.
func initEmptyRepo(t *testing.T, dir string) {
	t.Helper()
	emptyOnce.Do(func() {
		if emptyTmpl, emptyErr = os.MkdirTemp("", "hook-git-tmpl-*"); emptyErr != nil {
			return
		}
		if out, err := exec.Command("git", "-C", emptyTmpl, "init", "-q").CombinedOutput(); err != nil {
			emptyErr = fmt.Errorf("%v %s", err, out)
		}
	})
	if emptyErr != nil {
		t.Skipf("git init: %v", emptyErr)
	}
	if err := hosttest.CopyTree(emptyTmpl, dir); err != nil {
		t.Fatalf("copy template repo: %v", err)
	}
}

func TestMain(m *testing.M) {
	cleanup := hosttest.Setup()
	scan := worktree.ProcessScan
	worktreetest.StubProcessScanForTest(scan.In, scan.Up, scan.Procs, scan.Agents)
	tb := &hosttest.MainTB{}
	memtest.StubSpawn(tb, true)
	worktree.PeerScan = func(string, []string) ([]worktree.Proc, error) { return nil, nil }
	code := m.Run()
	for _, f := range tb.Cleanups {
		f()
	}
	hosttest.Cleanup()
	if emptyTmpl != "" {
		_ = os.RemoveAll(emptyTmpl)
	}
	cleanup()
	os.Exit(code)
}

// BenchmarkLaneQueueContext runs the real hook over queued lanes that are real checkouts, so each lane costs a git log.
func BenchmarkLaneQueueContext(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	main := paths.Canon(b.TempDir())
	git := func(dir string, args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Skipf("git %v: %v %s", args, err, out)
		}
	}
	git(main, "init", "-q")
	git(main, "commit", "--allow-empty", "-q", "-m", "init")
	for i := range 6 {
		lane := filepath.Join(paths.Canon(b.TempDir()), fmt.Sprintf("lane%d", i))
		git(main, "worktree", "add", "-q", "-b", fmt.Sprintf("wt%d", i), lane)
		q := worktree.QueuedLane{Lane: paths.Canon(lane), Repo: main, Reason: "uncommitted work", QueuedAt: time.Now().Unix() + 3600}
		if err := worktree.EnqueueWithin(10*time.Second, q); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		i++
		if got := laneQueueContext(main, fmt.Sprintf("s%d", i)); strings.Count(got, "land queue:") != 6 {
			b.Fatalf("queue context = %q", got)
		}
	}
}

// BenchmarkLaneQueueContextGit times the steady queue check with the real git tip-time seam over real lanes.
func BenchmarkLaneQueueContextGit(b *testing.B) {
	previous := laneTipTime
	laneTipTime = worktree.HeadCommitTime
	b.Cleanup(func() { laneTipTime = previous })
	for _, count := range []int{1, 8} {
		b.Run(fmt.Sprintf("lanes=%d", count), func(b *testing.B) {
			hosttest.HermeticEnv(b)
			main := paths.Canon(b.TempDir())
			git := func(args ...string) {
				b.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = main
				if out, err := cmd.CombinedOutput(); err != nil {
					b.Fatalf("git %v: %v: %s", args, err, out)
				}
			}
			git("init", "-q")
			git("-c", "user.name=bench", "-c", "user.email=bench@example.org", "commit", "--allow-empty", "-qm", "init")
			git("repack", "-ad")
			root := paths.Canon(b.TempDir())
			for index := range count {
				branch := fmt.Sprintf("lane%d", index)
				lane := filepath.Join(root, branch)
				git("worktree", "add", "-q", "-b", branch, lane)
				tip := laneTipTime(lane)
				if tip <= 0 {
					b.Fatalf("no commit time for %s", lane)
				}
				queued := worktree.QueuedLane{Lane: lane, Repo: main, Branch: branch, Reason: "uncommitted work", QueuedAt: tip}
				if err := worktree.EnqueueWithin(10*time.Second, queued); err != nil {
					b.Fatal(err)
				}
			}
			if got := laneQueueContext(main, "bench"); got == "" {
				b.Fatal("missing initial queue context")
			}
			b.ReportAllocs()
			for b.Loop() {
				if got := laneQueueContext(main, "bench"); got != "" {
					b.Fatalf("unchanged queue printed again: %q", got)
				}
			}
		})
	}
}
