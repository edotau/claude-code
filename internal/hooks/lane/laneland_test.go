package lane

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/dev/worktree/worktreetest"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/lanes/train"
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
	main := hosttest.Repo(t)
	head := strings.TrimSpace(hosttest.In(t, main, "rev-parse", "HEAD"))
	ctx := context.Background()
	if _, err := train.Enqueue(ctx, nil, main, "main", "lane-a", head); err != nil {
		t.Fatal(err)
	}
	if _, err := train.Enqueue(ctx, nil, main, "main", "lane-b", head); err != nil {
		t.Fatal(err)
	}
	if got := laneQueueContext(main, "s1"); strings.Count(got, "land queue:") != 2 {
		t.Fatalf("first prompt = %q", got)
	}
	if got := laneQueueContext(main, "s1"); got != "" {
		t.Fatalf("unchanged queue printed again: %q", got)
	}
}

func TestJudgeCleanLaneIsQueuedNotLanded(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	main := hosttest.Repo(t)
	ctx := context.Background()
	out, err := adapter.HandleCreate(ctx, adapter.CreateInput{Name: "feat", CWD: main, SessionID: "t"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out.Path, "f.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hosttest.In(t, out.Path, "add", "f.txt")
	hosttest.In(t, out.Path, "commit", "-q", "-m", "feat")
	judgeLane(laneJob{lane: out.Path, verdict: "none"}, filepath.Join(t.TempDir(), "base"))
	got, err := train.ListQueue(ctx, main, "main")
	if err != nil || len(got) != 1 || got[0].Lane != "feat" {
		t.Fatalf("queue = %+v, err=%v; want feat queued on lanes", got, err)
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
	cleanup()
	os.Exit(code)
}

// BenchmarkLaneQueueContext times steady prompt-time queue polling over lane refs.
func BenchmarkLaneQueueContext(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	main := paths.Canon(b.TempDir())
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", main}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			b.Skipf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("commit", "--allow-empty", "-q", "-m", "init")
	head := git("rev-parse", "HEAD")
	ctx := context.Background()
	for i := range 6 {
		if _, err := train.Enqueue(ctx, nil, main, "main", fmt.Sprintf("lane%d", i), head); err != nil {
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

// BenchmarkLaneQueueEmpty times steady prompt-time queue polling when no lanes are queued (the 99% case).
func BenchmarkLaneQueueEmpty(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	main := paths.Canon(b.TempDir())
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", main}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Skipf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("commit", "--allow-empty", "-q", "-m", "init")
	b.ReportAllocs()
	for b.Loop() {
		if got := laneQueueContext(main, "s-empty"); got != "" {
			b.Fatalf("queue context = %q, want empty", got)
		}
	}
}
