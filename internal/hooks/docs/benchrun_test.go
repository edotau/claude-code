package docs

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/dev/review/bench"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

const cannedBench = `{"commit":"abc1234","cpus":8,"noisy_load":false,"packages":[{
"pkg":"internal/memory","compared":true,
"hook_baseline":{"commit":"def5678","flags":{"PromptRecall/bank-8":"","Noisy-8":"","Still-8":""}},
"benchmarks":[
{"name":"PromptRecall/bank-8","deltas":{"allocs/op":{"change":"-12.00%","p":"p=0.000 n=5","significant":true},
"sec/op":{"change":"-13.00%","p":"p=0.010 n=5","significant":true}}},
{"name":"Noisy-8","flags":["noisy"],"deltas":{"sec/op":{"change":"+19.00%","p":"p=0.020","significant":true}}},
{"name":"Still-8","deltas":{"sec/op":{"change":"~","p":"p=1.000","significant":false}}}]}]}`

func TestBenchNoticeLines(t *testing.T) {
	got, _ := benchComparisons([]byte(cannedBench))
	want := []string{
		"bench abc1234 vs def5678 internal/memory: Noisy inconclusive (noisy); rerun wanted",
		"bench abc1234 vs def5678 internal/memory: PromptRecall/bank allocs -12.00% (p=0.000); ns -13.00% (p=0.010)",
		"bench abc1234 vs def5678 internal/memory: Still not judged (no significant change)",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines = %q, want %q", got, want)
	}
	for _, change := range []struct{ old, new, reason string }{
		{`"noisy_load":false`, `"noisy_load":true`, "load"},
		{`"pkg":"internal/memory"`, `"pkg":"internal/memory","stats":{"load_after":9}`, "load"},
		{`"PromptRecall/bank-8":""`, `"PromptRecall/bank-8":"baseline noisy"`, "baseline noisy"},
		{`"PromptRecall/bank-8":""`, `"PromptRecall/bank-8":"baseline load"`, "baseline load"},
		{`"compared":true`, `"compared":false`, "no comparable baseline"},
		{`"name":"PromptRecall/bank-8"`, `"name":"PromptRecall/bank-8","flags":["load"]`, "load"},
	} {
		raw := strings.Replace(cannedBench, change.old, change.new, 1)
		for _, direction := range []string{"-3.00%", "+3.00%"} {
			raw = strings.ReplaceAll(raw, "-3.00%", direction)
			line := noticeFor(t, raw, "PromptRecall/bank")
			if !strings.Contains(line, "inconclusive ("+change.reason+")") || strings.Contains(line, "%") {
				t.Errorf("untrusted %s comparison judged: %s", direction, line)
			}
		}
	}
}

func noticeFor(t *testing.T, raw, name string) string {
	t.Helper()
	lines, _ := benchComparisons([]byte(raw))
	for _, line := range lines {
		if strings.Contains(line, name) {
			return line
		}
	}
	t.Fatalf("no notice for %s", name)
	return ""
}

func benchRepo(t *testing.T) (dir, sha string) {
	t.Helper()
	benchTmpl.once.Do(func() {
		tmpl, err := os.MkdirTemp("", "bench-tmpl-")
		if err != nil {
			t.Fatal(err)
		}
		benchTmpl.dir = tmpl
		hosttest.In(t, tmpl, "init", "-q", "-b", "main") // one root commit, so the landing tests count the same history as before
		hosttest.In(t, tmpl, "config", "user.name", "t")
		hosttest.In(t, tmpl, "config", "user.email", "t@t")
		hosttest.WriteRel(t, tmpl, "pkg/x.go", "package pkg\n")
		hosttest.WriteRel(t, tmpl, "pkg/x_test.go", "package pkg\nimport \"testing\"\nfunc BenchmarkX(b *testing.B) {}\n")
		hosttest.In(t, tmpl, "add", "pkg")
		hosttest.In(t, tmpl, "commit", "-qm", "x")
		benchTmpl.sha = strings.TrimSpace(hosttest.In(t, tmpl, "rev-parse", "HEAD"))
	})
	if benchTmpl.dir == "" || benchTmpl.sha == "" {
		t.Fatal("benchRepo template init failed")
	}
	dir = t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(benchTmpl.dir)); err != nil {
		t.Fatal(err)
	}
	return dir, benchTmpl.sha
}

// benchTmpl is the one repo benchRepo copies, so no test forks git init/add/commit; TestMain removes it.
var benchTmpl struct {
	once sync.Once
	dir  string
	sha  string
}

func TestBenchOnCommitQueuesBusyAndDeduplicates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bench post-commit runs are unix only")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir, sha := benchRepo(t)
	state := filepath.Join(paths.StateDir(), "bench", "post-commit")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	writeBenchFixture(t, filepath.Join(state, sha+".job.json"), "")
	spawn := benchSpawn
	t.Cleanup(func() { benchSpawn = spawn })
	var spawned int
	benchSpawn = func(args []string, _ string) int {
		spawned++
		if args[len(args)-1] != filepath.Join(paths.StateDir(), "bench", "post-commit", sha) {
			t.Errorf("spawn lost commit identity: %v", args)
		}
		return 1
	}
	in := core.ParseInput(strings.NewReader(`{"session_id":"s1","tool_name":"Bash"}`))
	leaf := core.ParseInput(strings.NewReader(`{"agent_id":"a1","tool_name":"Bash"}`))
	benchOnCommit(context.Background(), leaf, dir, sha)
	benchOnCommit(context.Background(), in, dir, sha[:7])
	benchOnCommit(context.Background(), in, dir, sha[:7])
	if spawned != 3 {
		t.Fatalf("spawned %d, want recovery checked on every submission, a leaf's included", spawned)
	}
	jobs, err := filepath.Glob(filepath.Join(paths.StateDir(), "bench", "post-commit", "*.job.json"))
	if err != nil || len(jobs) != 1 {
		t.Fatalf("busy commit was not queued once: %v (%v)", jobs, err)
	}
	raw, err := os.ReadFile(jobs[0])
	var job benchJob
	if err != nil || json.Unmarshal(raw, &job) != nil || job.SHA != sha {
		t.Fatalf("incomplete publication was not repaired: %s (%v)", raw, err)
	}
}

func readBenchMarker(t *testing.T, base string) benchMarker {
	t.Helper()
	raw, err := os.ReadFile(base + ".marker")
	var m benchMarker
	if err != nil || json.Unmarshal(raw, &m) != nil {
		t.Fatalf("marker: %s %v", raw, err)
	}
	return m
}

func TestBenchWorkerSerializesAndFinishesBeforeNotice(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix locks")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	entered, release, admitted := stubBenchWorkers(t)
	in := core.ParseInput(strings.NewReader(`{"session_id":"bench-serial-test"}`))
	var bases []string
	for _, sha := range []string{strings.Repeat("a", 40), strings.Repeat("b", 40)} {
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
		top := t.TempDir()
		benchEnqueue(top, []benchJob{{top, sha, in.SessionID, nil}})
		bases = append(bases, filepath.Join(paths.StateDir(), "bench", "post-commit", sha))
	}
	done := make(chan struct{}, 2)
	for _, base := range bases {
		go func() { benchWorker(base, false); done <- struct{}{} }()
	}
	assertBenchWaiting(t, entered, "ran while busy")
	admitted.Store(true)
	first := waitBench(t, entered)
	assertBenchWaiting(t, entered, "two measurements overlapped")
	release <- struct{}{}
	second := waitBench(t, entered)
	if first == second {
		t.Fatal("lost queued commit")
	}
	release <- struct{}{}
	for range bases {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("worker did not finish")
		}
	}
	for _, base := range bases {
		assertBenchComplete(t, base)
	}
}

func TestBenchLockSharedAcrossConfigs(t *testing.T) {
	var name string
	for range 2 {
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
		lock, err := benchLock()
		if err != nil {
			t.Fatal(err)
		}
		if name != "" && name != lock.Name() {
			t.Fatal("configuration roots use different measurement locks")
		}
		name = lock.Name()
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBenchRunDeadlineReleasesInheritedLock(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("/usr/bin/true", filepath.Join(dir, "benchstat")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	timeout := benchRunTimeout
	t.Cleanup(func() { benchRunTimeout = timeout })
	benchRunTimeout = 10 * time.Millisecond
	lockPath := filepath.Join(dir, "lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if !paths.TryLock(lock) {
		t.Fatal("could not lock fixture")
	}
	start := time.Now()
	code := benchRun([]string{"-c", "sleep 30 & wait", "sh", "unused", filepath.Join(dir, "run.json")}, dir, lock)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if code == 0 || time.Since(start) > time.Second {
		t.Fatalf("deadline exit=%d elapsed=%s", code, time.Since(start))
	}
	assertBenchErr(t, filepath.Join(dir, "run.json.err"), "deadline")
	next, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if !paths.TryLock(next) {
		t.Fatal("timed-out process group retained the measurement lock")
	}
}

func TestBenchMeasureCleansWorktreeALeftByAKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bench post-commit runs are unix only")
	}
	top, sha := benchRepo(t)
	base := filepath.Join(t.TempDir(), "job")
	tree := base + ".json.wt.abc123"
	run := benchRun
	t.Cleanup(func() { benchRun = run })
	benchRun = func([]string, string, *os.File) int { // the watchdog's SIGKILL skips the script's EXIT trap
		if out, err := exec.CommandContext(context.Background(), "git", "-C", top, "worktree", "add", "-q", "--detach", tree, sha).CombinedOutput(); err != nil {
			t.Errorf("git worktree add: %v %s", err, out)
		}
		return -1
	}
	if code := benchMeasure(base, benchJob{Top: top, SHA: sha}, nil, false); code != -1 {
		t.Fatalf("exit = %d, want the kill's -1", code)
	}
	if _, err := os.Stat(tree); !os.IsNotExist(err) {
		t.Errorf("detached worktree survived the kill: %v", err)
	}
	list, err := exec.CommandContext(context.Background(), "git", "-C", top, "worktree", "list", "--porcelain").Output()
	if err != nil || strings.Contains(string(list), ".wt.") {
		t.Errorf("worktree registration survived: %v %s", err, list)
	}
}

func TestBenchLockIsTheLoopDriversLock(t *testing.T) {
	want, err := bench.MeasurementLockPath()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := benchLock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if lock.Name() != want {
		t.Errorf("worker lock %s, driver lock %s", lock.Name(), want)
	}
}

func TestBenchSnapshotUsesComparedBaseline(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "benchstat")
	writeBenchFixture(t, real, "#!/bin/sh\nprintf '# commit: later456\\n' >\"$HARNESS_BENCH_TEST_ROLLING\"\ncat \"$3\"\n")
	if err := os.Chmod(real, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	base := filepath.Join(dir, "run")
	shim, err := benchSnapshot(base)
	if err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(dir, "memory")
	if err := os.MkdirAll(pkg, 0o700); err != nil {
		t.Fatal(err)
	}
	rolling := filepath.Join(pkg, "rolling.txt")
	t.Setenv("HARNESS_BENCH_TEST_ROLLING", rolling)
	writeBenchFixture(t, rolling, "# commit: quiet123\n")
	got, err := exec.Command(filepath.Join(shim, "benchstat"), "-format", "csv", rolling, "unused").Output()
	if err != nil || string(got) != "# commit: quiet123\n" {
		t.Fatalf("compared baseline = %s (%v)", got, err)
	}
	writeBenchFixture(t, rolling, "# commit: later456\n")
	before := benchBaselines(benchJob{Top: "/repo", Files: []string{"/repo/internal/memory/a.go"}}, shim)
	if before["internal/memory"].Commit != "quiet123" {
		t.Fatalf("annotation followed rolling baseline: %+v", before)
	}
}

func TestBenchPrunesOnlyExpiredCompletedBundles(t *testing.T) {
	dir := t.TempDir()
	old, now, code := time.Now().Add(-2*benchRetention), time.Now(), 0
	for _, tc := range []struct {
		name, status string
		end          time.Time
		exit         *int
		removed      bool
	}{
		{"done", "done", old, &code, true}, {"failed", "failed", old, &code, true},
		{"queued", "queued", time.Time{}, nil, false}, {"running", "running", time.Time{}, nil, false},
		{"recent", "done", now, &code, false},
	} {
		base := filepath.Join(dir, tc.name)
		m := benchMarker{Status: tc.status, PID: os.Getpid(), Start: old, End: tc.end, Exit: tc.exit}
		if err := paths.WriteJSON(base+".marker", m); err != nil {
			t.Fatal(err)
		}
		for _, suffix := range []string{".job.json", ".json", ".json.err"} {
			writeBenchFixture(t, base+suffix, "fixture")
		}
		if err := os.MkdirAll(base+".baseline", 0o700); err != nil {
			t.Fatal(err)
		}
		benchReconcile(dir)
		for _, suffix := range []string{".marker", ".job.json", ".json", ".json.err", ".baseline"} {
			_, err := os.Stat(base + suffix)
			if tc.removed != os.IsNotExist(err) {
				t.Fatalf("%s%s: stat=%v removed=%v", tc.name, suffix, err, tc.removed)
			}
		}
	}
}

func TestBenchPruneRemovesInputsAndOrphanTrees(t *testing.T) {
	base := filepath.Join(t.TempDir(), "abc")
	for _, suffix := range []string{".marker", ".in.json", ".json"} {
		writeBenchFixture(t, base+suffix, "fixture")
	}
	if err := os.MkdirAll(base+".json.wt.x1", 0o700); err != nil {
		t.Fatal(err)
	}
	writeBenchFixture(t, filepath.Join(base+".json.wt.x1", "f"), "fixture")
	benchPrune(base)
	if left, _ := filepath.Glob(base + "*"); len(left) != 0 {
		t.Fatalf("pruned base left %v", left)
	}
}

func TestBenchWorkerMeasuresAfterBusyBound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix locks")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	entered, release, _ := stubBenchWorkers(t)
	limit := benchMaxBusyPolls
	t.Cleanup(func() { benchMaxBusyPolls = limit })
	benchMaxBusyPolls = 2
	checks := 0
	benchBusy = func() bool { checks++; return true }
	sha := strings.Repeat("c", 40)
	base := filepath.Join(paths.StateDir(), "bench", "post-commit", sha)
	in := core.ParseInput(strings.NewReader(`{"session_id":"bench-busy-bound"}`))
	top := t.TempDir()
	benchEnqueue(top, []benchJob{{top, sha, in.SessionID, nil}})
	done := make(chan struct{})
	go func() { benchWorker(base, false); close(done) }()
	if got := waitBench(t, entered); got != base+".json" {
		t.Errorf("run result = %q", got)
	}
	release <- struct{}{}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("busy worker did not finish")
	}
	assertBusyBenchRun(t, base, checks)
	assertQuietRetry(t, base, entered, release)
}

// assertQuietRetry runs the one retry a load-inconclusive run earns and checks it is quiet, final and clean.
func assertQuietRetry(t *testing.T, base string, entered chan string, release chan struct{}) {
	t.Helper()
	if !benchRetryDue(base) {
		t.Fatalf("load-inconclusive run not marked for retry: %+v", readBenchMarker(t, base))
	}
	benchBusy = func() bool { return false }
	done := make(chan struct{})
	go func() { benchWorker(base, true); close(done) }()
	waitBench(t, entered)
	release <- struct{}{}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("retry did not finish")
	}
	if m := readBenchMarker(t, base); m.Retry != "done" || m.UnderLoad || m.Status != "done" || benchRetryDue(base) {
		t.Fatalf("quiet retry still loaded or due again: %+v", m)
	}
	if _, err := os.Stat(base + ".json.err"); !os.IsNotExist(err) {
		t.Fatalf("successful run kept its progress-only .err: %v", err)
	}
}

func assertBusyBenchRun(t *testing.T, base string, checks int) {
	t.Helper()
	if checks != 3 {
		t.Fatalf("busy checks = %d, want initial plus two retries", checks)
	}
	m := readBenchMarker(t, base)
	if m.Status != "done" || !m.UnderLoad {
		t.Fatalf("busy run marker = %+v", m)
	}
	raw, err := os.ReadFile(base + ".json")
	var rep benchReport
	if err != nil || json.Unmarshal(raw, &rep) != nil || !rep.NoisyRun {
		t.Fatalf("busy run lacks noisy_load: %s (%v)", raw, err)
	}
	if line := noticeFor(t, string(raw), "PromptRecall/bank"); !strings.Contains(line, "inconclusive (load)") {
		t.Fatalf("loaded run was judged: %s", line)
	}
}

func assertBenchWaiting(t *testing.T, ch <-chan string, message string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatal(message)
	case <-time.After(5 * time.Millisecond):
	}
}

func stubBenchWorkers(t *testing.T) (chan string, chan struct{}, *atomic.Bool) {
	t.Helper()
	spawn, run, busy, poll, open, confirm := benchSpawn, benchRun, benchBusy, benchPollWait, benchMeasurementLock, benchConfirmer
	t.Cleanup(func() {
		benchSpawn, benchRun, benchBusy, benchPollWait, benchMeasurementLock, benchConfirmer = spawn, run, busy, poll, open, confirm
	})
	benchConfirmer = func(string, string, map[string][]string, time.Duration) error { return nil }
	lockFile := filepath.Join(t.TempDir(), "measurement.lock")
	benchMeasurementLock = func() (*os.File, error) { return os.OpenFile(lockFile, os.O_CREATE|os.O_RDWR, 0o600) }
	benchSpawn = func([]string, string) int { return 1 }
	admitted := new(atomic.Bool)
	benchBusy = func() bool { return !admitted.Load() }
	benchPollWait = time.Millisecond
	entered, release := make(chan string, 2), make(chan struct{})
	var active atomic.Int32
	benchRun = func(args []string, _ string, _ *os.File) int {
		if active.Add(1) != 1 {
			t.Error("overlapping benchmark measurements")
		}
		defer active.Add(-1)
		if i := slices.Index(args, "--repo"); i < 8 || i+1 >= len(args) || args[i+1] != args[5] {
			t.Errorf("measurement argv lacks --repo <top>: %q", args)
		}
		entered <- args[4]
		<-release
		if err := os.WriteFile(args[4], []byte(cannedBench), 0o600); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(args[4]+".err", []byte("review bench: internal/memory\n"), 0o600); err != nil {
			t.Error(err)
		}
		return 0
	}
	return entered, release, admitted
}

func assertBenchComplete(t *testing.T, base string) {
	t.Helper()
	m := readBenchMarker(t, base)
	if m.Status != "done" || m.PID != os.Getpid() || m.Start.IsZero() || m.End.Before(m.Start) {
		t.Errorf("incomplete lifecycle: %+v", m)
	}
	if m.Exit == nil || *m.Exit != 0 || m.Notice != "delivered" || m.Loop != "not primary trunk" {
		t.Errorf("incomplete outcome: %+v", m)
	}
}

func waitBench(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(time.Second):
		t.Fatal("queued benchmark never entered runner")
		return ""
	}
}

func TestBenchReconcile(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir := t.TempDir()
	for _, status := range []string{"queued", "running"} {
		base := filepath.Join(dir, status)
		m := benchMarker{Status: status, PID: 1 << 30, Start: time.Now().Add(-time.Minute)}
		if err := paths.WriteJSON(base+".marker", m); err != nil {
			t.Fatal(err)
		}
		benchReconcile(dir)
		m = readBenchMarker(t, base)
		if m.Status != "queued" || m.PID != 0 || m.Exit != nil {
			t.Fatalf("dead process left active: %+v", m)
		}
	}
	if (benchMarker{Status: "running", PID: os.Getpid()}).abandoned() {
		t.Fatal("live worker treated as abandoned")
	}
}

func TestBenchFinishRequiresCompletedMarker(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	base := filepath.Join(t.TempDir(), "failure")
	in := core.ParseInput(strings.NewReader(`{"session_id":"failed-bench","harness_bench":{"result":"` + base + `.json","sha":"abc"}}`))
	if err := paths.WriteJSON(base+".marker", benchMarker{Status: "running", PID: os.Getpid(), Start: time.Now()}); err != nil {
		t.Fatal(err)
	}
	benchFinish(in)
	if notices := worktree.PeekNotices("failed-bench", "bench"); len(notices) != 0 {
		t.Fatalf("notice before final marker: %+v", notices)
	}
	if err := benchComplete(base, benchMarker{PID: os.Getpid(), Start: time.Now()}, 3); err != nil {
		t.Fatal(err)
	}
	benchFinish(in)
	m := readBenchMarker(t, base)
	if m.Status != "failed" || *m.Exit != 3 || m.Notice != "delivered" {
		t.Fatalf("notification changed run outcome: %+v", m)
	}
	notices := worktree.PeekNotices("failed-bench", "bench")
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "bench abc vs unknown: inconclusive (run failed, exit 3)") || !strings.Contains(notices[0].Text, "rerun: claude-code "+benchWorkerArg) {
		t.Fatalf("failure notice lacks evidence/rerun: %+v", notices)
	}
}

func TestBenchBaselineEvidence(t *testing.T) {
	const quiet = "# commit: old1234\n# cpus: 8\n# load-before: 1\n# load-after: 2\nBenchmarkX-8 1 10 ns/op\nBenchmarkX-8 1 10.1 ns/op\n"
	for _, tc := range []struct{ name, text, reason string }{
		{"quiet", quiet, ""},
		{"noisy", strings.Replace(quiet, "10.1 ns/op", "15 ns/op", 1), "baseline noisy"},
		{"loaded", strings.Replace(quiet, "load-after: 2", "load-after: 9", 1), "baseline load"},
		{"missing load", strings.Replace(quiet, "# load-after: 2\n", "", 1), "baseline metadata unavailable"},
		{"unknown", "BenchmarkX-8 1 10 ns/op\n", "baseline metadata unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := benchBaselineText(tc.text)
			reason := b.Reason
			if reason == "" {
				reason = b.Flags["BenchmarkX-8"]
			}
			if reason != tc.reason {
				t.Fatalf("baseline = %+v, want %q", b, tc.reason)
			}
		})
	}
}

func TestBenchNoticeFailurePreservesExit(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if err := os.MkdirAll(paths.StateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.StateDir(), "notices"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(t.TempDir(), "run")
	if err := benchComplete(base, benchMarker{Start: time.Now()}, 3); err != nil {
		t.Fatal(err)
	}
	in := core.ParseInput(strings.NewReader(`{"session_id":"undeliverable","harness_bench":{"result":"` + base + `.json","sha":"abc"}}`))
	benchFinish(in)
	m := readBenchMarker(t, base)
	if *m.Exit != 3 || m.Status != "failed" || !strings.HasPrefix(m.Notice, "failed: ") {
		t.Fatalf("delivery failure obscured measurement exit: %+v", m)
	}
}

func TestBenchAnnotatePreservesRunnerEvidence(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	root := filepath.Join(paths.StateDir(), "bench", "memory")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	baseline := "# commit: old1234\n# cpus: 8\n# load-before: 1\n# load-after: 2\nBenchmarkX-8 1 10 ns/op\nBenchmarkX-8 1 10.1 ns/op\n"
	writeBenchFixture(t, filepath.Join(root, "memory.txt"), baseline)
	before := benchBaselines(benchJob{Top: "/repo", Files: []string{"/repo/internal/memory/a.go"}}, root)
	if before["internal/memory"].Commit != "old1234" {
		t.Fatalf("wrong baseline location: %+v", before)
	}
	base := filepath.Join(t.TempDir(), "run")
	raw := strings.Replace(cannedBench, `"pkg":"internal/memory"`, `"pkg":"internal/memory","future_evidence":{"epoch":"keep"}`, 1)
	writeBenchFixture(t, base+".json", raw)
	if code := benchAnnotate(base, before, false); code != 0 {
		t.Fatalf("annotate exit %d", code)
	}
	got, err := os.ReadFile(base + ".json")
	var document struct {
		Packages []struct {
			Before benchBaseline          `json:"hook_baseline"`
			Future struct{ Epoch string } `json:"future_evidence"`
		} `json:"packages"`
	}
	if err != nil || json.Unmarshal(got, &document) != nil || len(document.Packages) != 1 {
		t.Fatalf("invalid annotated document: %s %v", got, err)
	}
	if document.Packages[0].Before.Commit != "old1234" || document.Packages[0].Future.Epoch != "keep" {
		t.Fatalf("lost provenance or runner evidence: %s %v", got, err)
	}
}

func assertBenchErr(t *testing.T, path, want string) {
	t.Helper()
	if raw, err := os.ReadFile(path); err != nil || !strings.Contains(string(raw), want) {
		t.Fatalf(".err lacks the failure %q: %q (%v)", want, raw, err)
	}
}

func writeBenchFixture(t *testing.T, path, raw string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBenchCommitFormsAndLaggingHead(t *testing.T) {
	for _, cmd := range []string{"rtk git add a && rtk git commit -m x", "git -C /r commit -qm x", "claude-code worktree commit --task p 1 -m x f.go"} {
		if !tickMatch.MatchString(cmd) {
			t.Errorf("tickMatch missed %q", cmd)
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("bench post-commit runs are unix only")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir, sha := benchRepo(t)
	if out, err := exec.CommandContext(context.Background(), "git", "-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "y").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var spawned int
	origSpawn := benchSpawn
	t.Cleanup(func() { benchSpawn = origSpawn })
	benchSpawn = func([]string, string) int { spawned++; return 1 }
	in := core.ParseInput(strings.NewReader(`{"session_id":"s1","tool_name":"Bash"}`))
	benchOnCommit(context.Background(), in, dir, sha[:7])
	if spawned != 1 {
		t.Errorf("spawned %d runs for a commit HEAD has moved past, want 1", spawned)
	}
}

func TestBenchLoopDecision(t *testing.T) {
	for _, scenario := range []string{"not primary trunk", "candidate lookup failed", "no candidate", "no candidate for this repo",
		"machine busy", "budget refused", "loop already locked", "budget record failed", "loop launch failed", "loop launched"} {
		t.Run(scenario, func(t *testing.T) { checkBenchLoopDecision(t, scenario) })
	}
}

// The candidate fixture names internal/p; the decision needs that package in the committing repo.
func benchPkgDir(t *testing.T, top string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(top, "internal", "p"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeBenchFixture(t, filepath.Join(top, "internal", "p", "p_test.go"), "package p\n\nfunc BenchmarkA() {}\n")
}

func checkBenchLoopDecision(t *testing.T, want string) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	top, sha := benchRepo(t)
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.Local)
	busy, spawn, clock, clean := benchBusy, benchLoopSpawn, benchLoopNow, benchLaneClean
	t.Cleanup(func() { benchBusy, benchLoopSpawn, benchLoopNow, benchLaneClean = busy, spawn, clock, clean })
	benchLoopNow = func() time.Time { return now }
	benchLaneClean = func(context.Context, string, io.Writer) error { return nil }
	benchBusy = func() bool { return want == "machine busy" }
	calls := 0
	benchLoopSpawn = func(bin string, args []string, dir string, out *os.File, env ...string) bool {
		calls++
		if out != nil || len(env) != 0 {
			t.Errorf("spawn output=%v extra env=%v", out, env)
		}
		assertBenchLoopSpawn(t, bin, args, dir, top)
		return want != "loop launch failed"
	}
	benchPkgDir(t, top)
	if want == "not primary trunk" {
		top = t.TempDir()
	}
	prepareBenchLoopDecision(t, want, now, top)
	if got := benchLoopDecision(context.Background(), benchJob{Top: top, SHA: sha}); !strings.Contains(got, want) {
		t.Fatalf("decision = %q, want %q", got, want)
	}
	expected := 0
	if want == "loop launched" || want == "loop launch failed" {
		expected = 1
		raw, err := os.ReadFile(filepath.Join(paths.StateDir(), "bench", "budget.jsonl"))
		if err != nil || !strings.Contains(string(raw), `"id":"`+sha+`"`) {
			t.Fatalf("launch was not counted: %s, %v", raw, err)
		}
	}
	if calls != expected {
		t.Fatalf("spawn called %d times, want %d", calls, expected)
	}
}

func prepareBenchLoopDecision(t *testing.T, scenario string, now time.Time, top string) {
	t.Helper()
	repo, err := filepath.EvalSymlinks(top)
	if err != nil {
		t.Fatal(err)
	}
	if scenario == "no candidate for this repo" {
		repo = filepath.Join(repo, "other")
	}
	quoted, err := json.Marshal(repo)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(paths.StateDir(), "bench")
	if err := os.MkdirAll(filepath.Join(root, "p"), 0o700); err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(root, "p", "history.jsonl")
	if scenario != "no candidate" {
		writeBenchFixture(t, history, `{"schema":1,"at":"2026-11-23T12:00:00Z","repo":`+string(quoted)+`,"pkg":"internal/p","benchmark":"BenchmarkA-8","epoch":"`+strings.Repeat("a", 64)+`","score":{"samples":5,"cost_sec":1,"metrics":{"ns/op":{"median":1000000,"cv":1}},"deltas":{"sec/op":{"old":"100","new":"110","change":"+10%","significant":true}}}}`+"\n")
	}
	if scenario != "candidate lookup failed" { // 0.1 ms x 20000 calls/day clears the 1 s/day floor
		writeBenchFixture(t, filepath.Join(root, "candidates.jsonl"), `{"pkg":"internal/p","calls_per_day":20000}`+"\n")
	}
	prepareBenchLoopRefusal(t, root, scenario, now)
}

func assertBenchLoopSpawn(t *testing.T, bin string, args []string, dir, top string) {
	t.Helper()
	want := "review loop --mode bench --rounds 1 --reserved " // the worker names the commit whose slot it reserved
	got := strings.Join(args, " ")
	if bin == "" || !strings.HasPrefix(got, want) || len(got) != len(want)+40 || dir != top {
		t.Errorf("unexpected detached spawn: %q %v %q", bin, args, dir)
	}
}

func prepareBenchLoopRefusal(t *testing.T, root, scenario string, now time.Time) {
	t.Helper()
	switch scenario {
	case "candidate lookup failed":
		if err := os.MkdirAll(filepath.Join(root, "candidates.jsonl"), 0o700); err != nil {
			t.Fatal(err)
		}
	case "budget refused":
		writeBenchFixture(t, filepath.Join(root, "budget.jsonl"),
			`{"at":"`+now.Format(time.RFC3339Nano)+`","kind":"`+bench.KindGateFix+`","id":"","tokens":15000000}`+"\n")
	case "loop already locked":
		f, err := os.OpenFile(filepath.Join(root, "loop.lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if !paths.TryLock(f) {
			t.Fatal("could not hold loop lock")
		}
	case "budget record failed":
		if err := os.Mkdir(filepath.Join(root, "budget.jsonl.lock"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func benchGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)
	out, err := exec.CommandContext(context.Background(), "git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// benchBody is the content every bench fixture commit writes for file.
func benchBody(file string) string {
	return "package " + filepath.Base(filepath.Dir(file)) + "\n// " + file + "\n"
}

// benchCommit writes file in dir's repo and commits it, returning the new sha.
func benchCommit(t *testing.T, dir, file string) string {
	t.Helper()
	writeBenchFixture(t, filepath.Join(dir, file), benchBody(file))
	benchGit(t, dir, "add", file)
	benchGit(t, dir, "commit", "-qm", file)
	return benchGit(t, dir, "rev-parse", "HEAD")
}

// benchLanding is a repo whose trunk moved across a plain, a benched and a merge commit after base.
func benchLanding(t *testing.T) (dir, base, plain, benched, merge string) {
	t.Helper()
	dir, base = benchRepo(t)
	if err := os.MkdirAll(filepath.Join(dir, "doc"), 0o755); err != nil {
		t.Fatal(err)
	}
	plain = benchCommit(t, dir, "doc/d.go")
	benched = benchCommit(t, dir, "pkg/y.go")
	benchGit(t, dir, "checkout", "-qb", "side")
	benchCommit(t, dir, "pkg/z.go")
	benchGit(t, dir, "checkout", "-q", "main")
	benchGit(t, dir, "merge", "-q", "--no-ff", "-m", "merge side", "side")
	return dir, base, plain, benched, benchGit(t, dir, "rev-parse", "HEAD")
}

func TestBenchLandedQueuesEveryBenchedCommit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bench post-commit runs are unix only")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir, base, plain, benched, merge := benchLanding(t)
	spawn := benchSpawn
	t.Cleanup(func() { benchSpawn = spawn })
	spawned := 0
	benchSpawn = func([]string, string) int { spawned++; return 1 }
	BenchLanded(context.Background(), dir, base, merge, "s1")
	state := filepath.Join(paths.StateDir(), "bench", "post-commit")
	var got []string
	for _, b := range benchQueued(state) {
		got = append(got, filepath.Base(b))
	}
	slices.Sort(got)
	// one waiting job per repo: the landing's newest benched commit replaces the older one (owner, 2026-11-26)
	if spawned != 1 || len(got) != 1 || got[0] != benched && got[0] != merge {
		t.Fatalf("spawned %d, queued %v; want one consumer and one of %s, %s (plain %s skipped)", spawned, got, benched, merge, plain)
	}
	BenchLanded(context.Background(), dir, base, merge, "s1") // a repeated landing queues nothing new
	if n := len(benchQueued(state)); n != 1 {
		t.Fatalf("repeat landing queued %d jobs, want 1", n)
	}
	benchGit(t, dir, "checkout", "-qb", "lane")
	BenchLanded(context.Background(), dir, "", benchCommit(t, dir, "pkg/w.go"), "s1")
	if n := len(benchQueued(state)); n != 1 {
		t.Fatalf("a commit off the trunk was queued: %d jobs", n)
	}
	benchGit(t, dir, "checkout", "-q", "main")
	assertLongLandingQueued(t, dir, merge, state)
}

// assertLongLandingQueued lands 21 benched commits (past a 20-commit window) then a benchmark deletion: only the
// newest stays queued. One git fast-import writes the history instead of 21 add/commit forks.
func assertLongLandingQueued(t *testing.T, dir, from, state string) {
	t.Helper()
	ref := benchGit(t, dir, "symbolic-ref", "HEAD")
	importStream := func(stream string) {
		cmd := exec.CommandContext(context.Background(), "git", "-C", dir, "fast-import", "--quiet")
		cmd.Stdin = strings.NewReader(stream)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git fast-import: %v %s", err, out)
		}
		benchGit(t, dir, "reset", "-q", "--hard", ref)
	}
	start := benchGit(t, dir, "rev-parse", "HEAD")
	var stream strings.Builder
	for i := range 21 {
		name := "pkg/v" + strconv.Itoa(i) + ".go"
		body := benchBody(name)
		stream.WriteString("commit " + ref + "\ncommitter t <t@t> " + strconv.Itoa(1700000000+i) + " +0000\n")
		stream.WriteString("data 1\nv\n")
		if i == 0 {
			stream.WriteString("from " + start + "\n")
		}
		stream.WriteString("M 100644 inline " + name + "\ndata " + strconv.Itoa(len(body)) + "\n" + body + "\n")
	}
	importStream(stream.String())
	newest := benchGit(t, dir, "rev-parse", "HEAD")
	BenchLanded(context.Background(), dir, from, newest, "s1")
	got := benchQueued(state)
	if len(got) != 1 || filepath.Base(got[0]) != newest {
		t.Fatalf("long landing queued %v, want only the newest %s", got, newest)
	}
	importStream("commit " + ref + "\ncommitter t <t@t> 1700000100 +0000\ndata 1\nd\nfrom " + newest + "\nD pkg/x_test.go\n\n")
	BenchLanded(context.Background(), dir, newest, benchGit(t, dir, "rev-parse", "HEAD"), "s1")
	got = benchQueued(state)
	if len(got) != 1 || filepath.Base(got[0]) != newest {
		t.Fatalf("after the deletion queued %v, want only %s", got, newest)
	}
}

func TestBenchRetryDueWithoutSession(t *testing.T) {
	base := filepath.Join(t.TempDir(), strings.Repeat("d", 40))
	code := 0
	if err := paths.WriteJSON(base+".marker", benchMarker{Status: "done", Exit: &code, Retry: "wanted"}); err != nil {
		t.Fatal(err)
	}
	if !benchRetryDue(base) {
		t.Fatal("a run with no session to notify never retries")
	}
}

func TestBenchQueuedOldestFirst(t *testing.T) {
	state := t.TempDir()
	now := time.Now()
	for i, sha := range []string{strings.Repeat("b", 40), strings.Repeat("a", 40)} {
		file := filepath.Join(state, sha+".job.json")
		writeBenchFixture(t, file, "{}")
		at := now.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if got := benchQueued(state); len(got) != 2 || filepath.Base(got[0]) != strings.Repeat("b", 40) {
		t.Fatalf("queue order = %v, want publication order", got)
	}
}

func TestBenchCoverageCounts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bench post-commit runs are unix only")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir, base, _, benched, merge := benchLanding(t)
	state := filepath.Join(paths.StateDir(), "bench", "post-commit")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	code := 0
	if err := paths.WriteJSON(filepath.Join(state, merge+".marker"), benchMarker{Status: "done", Exit: &code}); err != nil {
		t.Fatal(err)
	}
	writeBenchFixture(t, filepath.Join(state, merge+".json"), strings.ReplaceAll(cannedBench, "-13.00%", "+13.00%"))
	writeBenchFixture(t, filepath.Join(state, benched+".job.json"), "{}")
	failed := 1
	if err := paths.WriteJSON(filepath.Join(state, base+".marker"), benchMarker{Status: "failed", Exit: &failed}); err != nil {
		t.Fatal(err)
	}
	got, ok := BenchCoverage(context.Background(), dir, 10)
	want := "last 4 commits: 1 benched, 1 failed, 1 queued, 0 skipped (unbuildable), 0 never queued, 1 without benchmarks; latest regression: " +
		"bench abc1234 vs def5678 internal/memory: PromptRecall/bank allocs -12.00% (p=0.000); ns +13.00% (p=0.010)"
	if got != want || ok {
		t.Fatalf("coverage = %q ok=%v\nwant %q, not ok", got, ok, want)
	}
}

func TestBenchFailureReported(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	raw := strings.Replace(cannedBench, `"flags":["noisy"],`, "", 1)
	benchReportRegressions([]byte(raw), "/r.json")
	got, _, err := worktree.FailuresSinceWithin(worktree.FailuresDir(), "s", 5, time.Minute)
	if err != nil || len(got) != 1 || got[0].Kind != worktree.FailBench || got[0].Subject != "internal/memory Noisy" {
		t.Fatalf("regression report = %+v, %v", got, err)
	}
	benchReportRegressions([]byte(cannedBench), "/r.json") // the noisy comparison is inconclusive
	if got, _, _ := worktree.FailuresSinceWithin(worktree.FailuresDir(), "t", 5, time.Minute); len(got) != 1 {
		t.Fatalf("inconclusive run reported: %+v", got)
	}
}

func TestBenchCoalesceKeepsNewestPerRepo(t *testing.T) {
	state := t.TempDir()
	var bases []string
	for _, c := range []struct{ sha, top string }{{"a", "/r1"}, {"b", "/r2"}, {"c", "/r1"}, {"d", "/r1"}} {
		base := filepath.Join(state, strings.Repeat(c.sha, 40))
		raw, _ := json.Marshal(benchJob{Top: c.top, SHA: strings.Repeat(c.sha, 40)})
		writeBenchFixture(t, base+".job.json", string(raw))
		writeBenchFixture(t, base+".marker", "running")
		bases = append(bases, base)
	}
	got := benchCoalesce(bases)
	if len(got) != 2 || got[0] != bases[1] || got[1] != bases[3] {
		t.Fatalf("kept %v, want newest of each repo", got)
	}
	for _, i := range []int{0, 2} {
		if _, err := os.Stat(bases[i] + ".job.json"); !os.IsNotExist(err) {
			t.Errorf("superseded job %d still queued: %v", i, err)
		}
	}
}

// enqueueing a commit replaces the job its repo already has waiting, so the queue holds one per repo.
func TestBenchEnqueueReplacesWaitingJob(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	spawn := benchSpawn
	t.Cleanup(func() { benchSpawn = spawn })
	benchSpawn = func([]string, string) int { return 1 }
	state := filepath.Join(paths.StateDir(), "bench", "post-commit")
	for _, sha := range []string{"a", "b"} {
		benchEnqueue("/r1", []benchJob{{Top: "/r1", SHA: strings.Repeat(sha, 40)}})
	}
	got, _ := filepath.Glob(filepath.Join(state, "*.job.json"))
	if len(got) != 1 || !strings.Contains(got[0], strings.Repeat("b", 40)) {
		t.Fatalf("queued %v, want only the newest commit", got)
	}
}

func TestBenchWorkerSkipsCommitThatDoesNotBuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix locks")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	stubBenchWorkers(t)
	benchBusy = func() bool { return false }
	benchRun = func([]string, string, *os.File) int { return benchSkipExit }
	sha := strings.Repeat("e", 40)
	base := filepath.Join(paths.StateDir(), "bench", "post-commit", sha)
	top := t.TempDir()
	benchEnqueue(top, []benchJob{{top, sha, "s", nil}})
	_ = os.MkdirAll(filepath.Dir(base), 0o700)
	raw, _ := json.Marshal(benchJob{Top: t.TempDir(), SHA: sha, SessionID: "s"})
	writeBenchFixture(t, base+".job.json", string(raw))
	benchWorker(base, false)
	m := readBenchMarker(t, base)
	if m.Status != "skipped" || m.Notice != "skipped" || benchPending(base) {
		t.Fatalf("marker = %+v, want skipped and settled", m)
	}
	var tally benchTally
	tally.add(base)
	if tally.skipped != 1 || tally.failed != 0 {
		t.Fatalf("tally = %+v", tally)
	}
}

func TestBenchAuditModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bench post-commit runs are unix only")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	dir, sha := benchRepo(t)
	spawn := benchSpawn
	t.Cleanup(func() { benchSpawn = spawn })
	spawned := 0
	benchSpawn = func([]string, string) int { spawned++; return 1 }
	if err := bench.SetAuditMode(bench.AuditOff); err != nil {
		t.Fatal(err)
	}
	in := core.ParseInput(strings.NewReader(`{"session_id":"s1","tool_name":"Bash"}`))
	benchOnCommit(context.Background(), in, dir, sha)
	if spawned != 0 {
		t.Fatalf("AuditOff spawned %d workers, want 0", spawned)
	}
	if err := bench.SetAuditMode(bench.AuditOn); err != nil {
		t.Fatal(err)
	}
	if got := benchLoopDecision(context.Background(), benchJob{Top: dir, SHA: sha}); got != "audit mode on (passive)" {
		t.Fatalf("AuditOn loop decision = %q, want passive", got)
	}
	raw := strings.Replace(cannedBench, `"flags":["noisy"],`, "", 1)
	benchReportRegressions([]byte(raw), "/r.json")
	cands, err := bench.PendingCandidates()
	if err != nil || len(cands) != 1 || cands[0].Area != "internal/memory" || cands[0].Kind != "bench-regression" {
		t.Fatalf("AuditOn candidates = %+v, %v", cands, err)
	}
}
