package hook

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// require fails the test with msg when ok is false.
func require(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func skipWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell hooks need unix")
	}
}

func writeHook(t *testing.T, dir string, ev Event, mode os.FileMode, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, string(ev))
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

type tiers struct{ repo, common, global string }

func setupTiers(t *testing.T) tiers {
	t.Helper()
	root := t.TempDir()
	xdg := filepath.Join(root, "xdg")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	return tiers{
		repo:   filepath.Join(root, "repo", ".lanes", "hooks"),
		common: filepath.Join(root, "git", "lanes", "hooks"),
		global: filepath.Join(xdg, "lanes", "hooks"),
	}
}

func TestFindPriorityAndNonExecutableWarn(t *testing.T) {
	skipWindows(t)
	d := setupTiers(t)
	repoRoot := filepath.Dir(filepath.Dir(d.repo))
	gitDir := filepath.Dir(filepath.Dir(d.common))
	order := []string{
		writeHook(t, d.repo, PreMerge, 0o755, "true"),
		writeHook(t, d.common, PreMerge, 0o755, "true"),
		writeHook(t, d.global, PreMerge, 0o755, "true"),
	}
	for _, want := range order {
		got, ok, warn := Find(repoRoot, gitDir, PreMerge)
		require(t, ok && got == want && warn == "", "Find = %q,%v,%q; want %q", got, ok, warn, want)
		require(t, os.Remove(want) == nil, "remove %s", want)
	}
	_, ok, _ := Find(repoRoot, gitDir, PreMerge)
	require(t, !ok, "expected no hook after removing all tiers")
	assertNonExecutableWarn(t, d, repoRoot, gitDir)
}

func assertNonExecutableWarn(t *testing.T, d tiers, repoRoot, gitDir string) {
	t.Helper()
	bad := writeHook(t, d.repo, PreMerge, 0o644, "true")
	good := writeHook(t, d.common, PreMerge, 0o755, "true")
	got, ok, warn := Find(repoRoot, gitDir, PreMerge)
	require(t, ok && got == good && strings.Contains(warn, bad), "Find = %q,%v,%q; want %q warning %q", got, ok, warn, good, bad)
	require(t, os.Remove(good) == nil, "remove %s", good)
	_, ok, warn = Find(repoRoot, gitDir, PreMerge)
	require(t, !ok && warn != "", "non-executable only: ok=%v warn=%q", ok, warn)
}

func TestRunSyncOutputCancelAndEnv(t *testing.T) {
	skipWindows(t)
	d := setupTiers(t)
	repoRoot := filepath.Dir(filepath.Dir(d.repo))
	work := t.TempDir()
	writeHook(t, d.repo, PreCreate, 0o755,
		`echo "n=$LANE_NAME b=$LANE_BRANCH p=$LANE_PORT t=$LANE_TARGET x=$XTRA"; echo err >&2; printf tail; exit 3`)
	env := Env{Name: "alpha", Branch: "lane/alpha", Port: 4242, Target: "main", Extra: map[string]string{"XTRA": "yes"}}
	var out bytes.Buffer
	res := Run(context.Background(), work, repoRoot, "", PreCreate, env, &out)
	if !res.Ran || res.ExitCode != 3 || res.Err == nil {
		t.Fatalf("result = %+v; want ran with exit 3", res)
	}
	if !strings.Contains(res.Output, "n=alpha b=lane/alpha p=4242 t=main x=yes") {
		t.Fatalf("env not passed: %q", res.Output)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		if !strings.HasPrefix(line, "[hook:pre-create] ") {
			t.Fatalf("unprefixed line %q in %q", line, out.String())
		}
	}
	if !strings.Contains(out.String(), "[hook:pre-create] tail\n") {
		t.Fatalf("partial last line not flushed: %q", out.String())
	}
	if res := Run(context.Background(), work, repoRoot, "", PostMerge, env, nil); res.Ran {
		t.Fatalf("missing hook should not run: %+v", res)
	}
	assertCancelKillsGroup(t, d, repoRoot, work)
}

// cancelWhenPidFile cancels ctx once pidFile holds a complete line.
func cancelWhenPidFile(ctx context.Context, cancel context.CancelFunc, pidFile string) {
	for ctx.Err() == nil {
		if b, err := os.ReadFile(pidFile); err == nil && strings.HasSuffix(string(b), "\n") {
			cancel()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func assertCancelKillsGroup(t *testing.T, d tiers, repoRoot, work string) {
	t.Helper()
	pidFile := filepath.Join(work, "child.pid")
	writeHook(t, d.repo, PreRemove, 0o755, `sleep 30 & echo $! > "`+pidFile+`"; wait`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go cancelWhenPidFile(ctx, cancel, pidFile)
	res := Run(ctx, work, repoRoot, "", PreRemove, Env{}, nil)
	require(t, res.Err != nil && res.Duration < 4*time.Second, "cancel result = %+v", res)
	b, err := os.ReadFile(pidFile)
	require(t, err == nil, "read pid: %v", err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	require(t, err == nil, "parse pid: %v", err)
	waitUntil(3*time.Second, func() bool { return !proc.Alive(pid) })
	require(t, !proc.Alive(pid), "child %d survived cancellation", pid)
}

// waitUntil polls cond every 10ms until it holds or d elapses.
func waitUntil(d time.Duration, cond func() bool) {
	for end := time.Now().Add(d); !cond() && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRunAsyncWritesLog(t *testing.T) {
	skipWindows(t)
	d := setupTiers(t)
	repoRoot := filepath.Dir(filepath.Dir(d.repo))
	work := t.TempDir()
	marker := filepath.Join(work, "marker")
	logPath := filepath.Join(work, "hook.log")
	writeHook(t, d.repo, PostCreate, 0o755, `sleep 0.2; echo "$LANE_NAME" > "`+marker+`"; echo logged`)
	started, err := RunAsync(work, repoRoot, "", PostCreate, Env{Name: "beta"}, logPath)
	require(t, err == nil && started, "RunAsync = %v,%v", started, err)
	_, statErr := os.Stat(marker)
	require(t, statErr != nil, "RunAsync waited for the hook")
	waitUntil(4*time.Second, func() bool {
		b, _ := os.ReadFile(logPath)
		return strings.Contains(string(b), "logged")
	})
	b, _ := os.ReadFile(marker)
	require(t, strings.TrimSpace(string(b)) == "beta", "marker = %q", b)
	lg, _ := os.ReadFile(logPath)
	require(t, strings.Contains(string(lg), "logged"), "log = %q", lg)
	started, err = RunAsync(work, repoRoot, "", PostMerge, Env{}, "")
	require(t, !started && err == nil, "missing hook: %v,%v", started, err)
}
