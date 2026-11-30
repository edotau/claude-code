package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent/waves"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// planRepo is a repo (the cwd) whose plans home holds one plan per name=body pair.
func planRepo(t *testing.T, named map[string]string) string {
	t.Helper()
	cfgDir(t)
	repo := paths.Real(hosttest.Repo(t))
	t.Chdir(repo)
	for name, body := range named {
		hosttest.WriteRel(t, plans.Home(repo), name, body)
	}
	return repo
}

func readPlan(t *testing.T, repo, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(plans.Home(repo), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// plan status prints the dropped count only for a plan that has dropped tasks.
func TestPlanStatusRowsShowDroppedOnlyWhenPresent(t *testing.T) {
	planRepo(t, map[string]string{
		"2026-11-01-a.md": "- [x] 1.1 one\n- [ ] 1.2 two\n- [ ] ~~1.3 three~~ — superseded: x\n",
		"2026-11-02-b.md": "- [x] 2.1 one\n- [ ] 2.2 two\n",
	})
	code, out, _ := runCLI(t, "plan", "status")
	if code != 0 || !strings.Contains(out, "1/2 (1 dropped)  ") || !strings.Contains(out, "1/2  ") || strings.Count(out, "dropped") != 1 {
		t.Fatalf("exit %d, out:\n%s", code, out)
	}
}

// plan task: done, reopen and strike by hand, and a refusal naming every plan when the id is not unique.
func TestPlanTaskDoneReopenStrikeAndAmbiguousId(t *testing.T) {
	repo := planRepo(t, map[string]string{
		"2026-11-01-a.md": "- [ ] 1.1 Manual step\n- [ ] 1.2 Two lines first part\n  and the second part\n",
		"2026-11-02-b.md": "- [ ] 1.1 Same id elsewhere\n",
	})
	code, _, stderr := runCLI(t, "plan", "task", "1.1", "--done")
	if code == 0 || !strings.Contains(stderr, "2026-11-01-a.md") || !strings.Contains(stderr, "2026-11-02-b.md") {
		t.Fatalf("a non-unique id must be refused naming both plans: exit %d %q", code, stderr)
	}
	a := filepath.Join(plans.Home(repo), "2026-11-01-a.md")
	steps := []struct {
		args []string
		want string
	}{
		{[]string{"plan", "task", "1.1", "--done", "--sha", "abc1234", "--plan", a}, "- [x] 1.1 Manual step (abc1234)\n"},
		{[]string{"plan", "task", "1.1", "--reopen", "--plan", a}, "- [ ] 1.1 Manual step <!-- reopened "},
		{[]string{"plan", "task", "1.2", "--strike", "folded in", "--plan", a},
			"- [ ] ~~1.2 Two lines first part and the second part~~ — superseded: folded in\n"},
	}
	for _, s := range steps {
		if code, _, stderr := runCLI(t, s.args...); code != 0 || !strings.Contains(readPlan(t, repo, "2026-11-01-a.md"), s.want) {
			t.Fatalf("%v: exit %d %q\n%s", s.args, code, stderr, readPlan(t, repo, "2026-11-01-a.md"))
		}
	}
	if code, _, _ := runCLI(t, "plan", "task", "1.1"); code == 0 {
		t.Fatal("no mode must fail")
	}
}

// plan task marks a task in a lane and ticks one by its #index; plan status shows the mark; an index needs --plan.
func TestPlanTaskLaneMarkAndIndex(t *testing.T) {
	const name = "2026-11-01-a.md"
	repo := planRepo(t, map[string]string{name: "## Tasks\n\n- [ ] 1.1 First\n- [ ] 1.2 Second\n- [ ] Phase 7.2 x — owns: c.go\n"})
	file := filepath.Join(plans.Home(repo), name)
	for _, c := range []struct {
		args []string
		code int
		want string // in stdout or stderr
	}{
		{[]string{"plan", "task", "#1", "--lane", "lane-a", "--sha", "abc1234", "--plan", file}, 0, ""},
		{[]string{"plan", "task", "#2", "--done", "--sha", "def5678", "--plan", file}, 0, ""},
		{[]string{"plan", "status"}, 0, "1.1: in lane lane-a (abc1234)"},
		{[]string{"plan", "task", "#1", "--done"}, 1, "pass --plan"},
		{[]string{"plan", "task", "1.1", "--lane", "lane-a"}, 2, ""}, // --lane without --sha is a usage error
		{[]string{"plan", "task", "Phase 7.9", "--add", "--plan", file, "--title", "New", "--leaf", "claude", "--agent", "pi", "--owns", "d.go"}, 0,
			"Phase 7.2: missing leaf:"}, // an old malformed line is a note on --add
	} {
		code, out, stderr := runCLI(t, c.args...)
		if code != c.code || !strings.Contains(out+stderr, c.want) {
			t.Fatalf("%q: exit %d, want %d with %q:\n%s%s", c.args, code, c.code, c.want, out, stderr)
		}
	}
	got := readPlan(t, repo, name)
	for _, want := range []string{"- [ ] 1.1 First <!-- lane lane-a: abc1234 -->\n- [x] 1.2 Second (def5678)\n", "Phase 7.9 — New"} {
		if !strings.Contains(got, want) {
			t.Fatalf("plan lacks %q:\n%s", want, got)
		}
	}
}

func TestPlanMutationsRejectExtraArguments(t *testing.T) {
	const name, body = "2026-11-18-safe.md", "- [ ] 1.1 Safe\n"
	repo := planRepo(t, map[string]string{name: body})
	file := filepath.Join(plans.Home(repo), name)
	for _, args := range [][]string{
		{"plan", "task", "1.1", "--done", "extra", "--plan", file},
		{"plan", "task", "--done", "1.1", "extra", "--plan", file},
		{"plan", "task", "", "--done", "--plan", file},
		{"plan", "tick", "--audit", "extra"},
		{"plan", "tick", "--verify", "--dry-run"},
		{"plan", "tick", "--verify", "--range", "HEAD..HEAD"},
		{"plan", "tick"},
	} {
		code, out, stderr := runCLI(t, args...)
		if code != 2 || out != "" || readPlan(t, repo, name) != body {
			t.Fatalf("%q: exit %d, out %q, stderr %q; plan %q", args, code, out, stderr, readPlan(t, repo, name))
		}
	}
	code, _, stderr := runCLI(t, "plan", "task", "--done", "1.1", "--plan", file, "--sha", "abc1234")
	if code != 0 || !strings.Contains(readPlan(t, repo, name), "- [x] 1.1 Safe (abc1234)") {
		t.Fatalf("interspersed flags: exit %d, stderr %q", code, stderr)
	}
}

// plan task is offered by completion, so TestCompletionMatchesHelpFlags then holds its flags to -h.
func TestPlanSpecOffersTask(t *testing.T) {
	if planSpec().Sub["task"] == nil {
		t.Fatal("completion spec has no plan task")
	}
}

func TestPlanExplicitBoundary(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := planRepo(t, map[string]string{"2026-11-18-safe.md": "- [ ] 1.1 Safe\n", "draft.md": "- [ ] 1.1 Draft\n"})
	home := plans.Home(repo)
	outside := filepath.Join(t.TempDir(), "2026-11-18-outside.md")
	hosttest.WriteRel(t, filepath.Dir(outside), filepath.Base(outside), "- [ ] 1.1 Outside\n")
	link := filepath.Join(home, "2026-11-18-link.md")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	insideLink := filepath.Join(home, "2026-11-18-inside-link.md")
	if err := os.Symlink(filepath.Join(home, "2026-11-18-safe.md"), insideLink); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, link, insideLink, filepath.Join(home, "draft.md"), home, filepath.Join(home, "..", filepath.Base(outside))} {
		if _, _, err := plans.TaskTrailers(repo, path, []string{"1.1"}); err == nil {
			t.Errorf("commit accepted %s", path)
		}
		code, _, stderr := runCLI(t, "plan", "tick", "--range", "HEAD..HEAD", "--plan", path)
		if code != 2 || !strings.Contains(stderr, home) {
			t.Errorf("tick %s: exit=%d stderr=%q", path, code, stderr)
		}
		code, _, stderr = runCLI(t, "plan", "task", "1.1", "--done", "--plan", path)
		if code != 2 || !strings.Contains(stderr, home) || strings.Count(strings.TrimSpace(stderr), "\n") != 0 {
			t.Errorf("%s: exit=%d stderr=%q", path, code, stderr)
		}
	}
	for _, name := range []string{"2026-11-18-safe.md", "2026-11-18-safe"} {
		code, _, stderr := runCLI(t, "plan", "task", "1.1", "--done", "--plan", name)
		if code != 0 {
			t.Errorf("%s: exit=%d %s", name, code, stderr)
		}
	}
	if got, err := os.ReadFile(outside); err != nil || string(got) != "- [ ] 1.1 Outside\n" {
		t.Fatalf("outside changed: %s %v", got, err)
	}
}

// redGateOutput is empty for green or skipped checks and carries only a failed check's saved output.
func TestRedGateOutput(t *testing.T) {
	red := filepath.Join(t.TempDir(), "red.txt")
	if err := os.WriteFile(red, []byte("FAIL gofmt (0.0s)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	green := map[string][]waves.TaskCheck{"1.1": {{Exit: 0, Saved: red}, {Exit: 1, Skip: "skipped", Saved: red}}}
	if got := redGateOutput(green); got != "" {
		t.Fatalf("green checks = %q, want empty", got)
	}
	green["1.2"] = []waves.TaskCheck{{Exit: 1, Saved: red}}
	if got := redGateOutput(green); got != "FAIL gofmt (0.0s)\n" {
		t.Fatalf("red checks = %q", got)
	}
}

// a green tick still sweeps fix-leaf spend; autofix gets no gate output.
func TestTickFollowUpSweepsGreen(t *testing.T) {
	oldSweep, oldFix := tickSweep, tickAutofix
	t.Cleanup(func() { tickSweep, tickAutofix = oldSweep, oldFix })
	var swept int
	tickSweep = func(time.Time) []string { swept++; return nil }
	tickAutofix = func(_, _, out string, _ ...string) []string {
		if out != "" {
			t.Errorf("autofix gate output = %q, want empty", out)
		}
		return nil
	}
	tickFollowUp("", t.TempDir(), "abcdef0", map[string][]waves.TaskCheck{"1.1": {{Exit: 0}}}, nil)
	if swept != 1 {
		t.Fatalf("sweep calls = %d, want 1", swept)
	}
}

// plan tick --audit refuses --range and --plan with usage, and prints one JSON object on --dry-run.
func TestPlanTickAuditFlags(t *testing.T) {
	planRepo(t, map[string]string{"2026-11-18-a.md": "- [ ] 1.1 One\n"})
	for _, extra := range [][]string{{"--range", "a..b"}, {"--plan", "2026-11-18-a.md"}} {
		if code, _, stderr := runCLI(t, append([]string{"plan", "tick", "--audit"}, extra...)...); code != 2 {
			t.Errorf("%v: exit=%d %s", extra, code, stderr)
		}
	}
	code, stdout, stderr := runCLI(t, "plan", "tick", "--audit", "--dry-run", "--format", "json")
	if code != 0 || !strings.Contains(stdout, `"dry_run": true`) || !strings.Contains(stdout, `"changed": []`) {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
}

// a failing check is broadcast once per sha, and re-reporting after done reopens it.
func TestReportVerifyFailures(t *testing.T) {
	planRepo(t, nil)
	tasks := []plans.Task{{ID: "1.1"}, {ID: "1.2"}}
	checks := map[string][]waves.TaskCheck{"1.1": {{Exit: 1}}, "1.2": {{Exit: 1, Skip: "no verify"}}}
	ids := reportVerifyFailures("/p/2026-11-18-a.md", "/repo", "abcdef0123", tasks, checks)
	if len(ids) != 1 {
		t.Fatalf("ids = %q, want only the confirmed failure", ids)
	}
	reportVerifyFailures("/p/2026-11-18-a.md", "/repo", "abcdef0123", tasks, checks)
	if recs, _ := worktree.ListFailures(worktree.FailuresDir()); len(recs) != 1 {
		t.Fatalf("records = %d, want 1 (deduped)", len(recs))
	}
	_ = worktree.DoneFailure(worktree.FailuresDir(), ids[0])
	reportVerifyFailures("/p/2026-11-18-a.md", "/repo", "abcdef0123", tasks, checks)
	if _, done := worktree.FailureHolder(worktree.FailuresDir(), ids[0]); done {
		t.Fatal("a done failure stayed done after re-report")
	}
}

// a written verified tick appends the ready line to its notice; no tick, no line.
func TestTickGreenPostsReadyLine(t *testing.T) {
	name := time.Now().Format(time.DateOnly) + "-a"
	repo := planRepo(t, map[string]string{name + ".md": "- [ ] 1.1 One owns: a.go\n"})
	hosttest.WriteRel(t, repo, "a.go", "package a\n")
	hosttest.In(t, repo, "add", "a.go")
	hosttest.In(t, repo, "commit", "-q", "-m", "feat: a\n\nTask: "+name+" 1.1")
	sha := strings.TrimSpace(hosttest.In(t, repo, "rev-parse", "HEAD"))
	old := tickReady
	t.Cleanup(func() { tickReady = old })
	var calls int
	tickReady = func(string, string) []string { calls++; return []string{"plans: READYLINE"} }
	p, err := plans.Parse(filepath.Join(plans.Home(repo), name+".md"))
	if err != nil {
		t.Fatal(err)
	}
	if code := tickGreen("", repo, sha, p.Tasks, map[string]bool{"1.2": true}); code != 0 || calls != 0 {
		t.Fatalf("no green task: code %d, ready calls %d, want 0 and 0", code, calls)
	}
	_, out, _ := hosttest.CaptureOutput(t, func() int { return tickGreen("", repo, sha, p.Tasks, map[string]bool{"1.1": true}) })
	if calls != 1 || !strings.Contains(out, "READYLINE") {
		t.Fatalf("ready calls %d, output %q", calls, out)
	}
}

// --run dispatches only a swarm, one leaf per partition, from any directory; a leaf that is not ok exits 1.
func TestPlanPartitionRun(t *testing.T) {
	repo := paths.Real(hosttest.Repo(t))
	for _, f := range []string{"a/x.go", "a/y.go", "b/z.go", "c/w.go"} {
		p := filepath.Join(repo, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(filepath.Join(repo, "a")) // owns stay repo-relative from a subdirectory
	var got []waves.Spec
	var route []string
	status := "ok"
	old := partitionLaunch
	t.Cleanup(func() { partitionLaunch = old })
	partitionLaunch = func(_ context.Context, _ string, specs []waves.Spec, o waves.LaunchOptions) ([]waves.Envelope, error) {
		got, route = specs, o.Route
		out := make([]waves.Envelope, len(specs))
		for i, s := range specs {
			out[i] = waves.Envelope{TaskID: waves.LeafID(o.Slug, s.ID), Status: status, DispatchID: "d" + s.ID}
		}
		return out, nil
	}
	code, stdout, _ := hosttest.CaptureOutput(t, func() int { return cmdPlanPartition([]string{"a", "--run", "task"}) })
	if code != 0 || got != nil || !strings.Contains(stdout, "mode: direct") {
		t.Fatalf("direct: exit %d, dispatched %v, stdout %q; want no dispatch", code, got, stdout)
	}
	args := []string{"a", "b", "c", "--run", "task", "--overlay", `{"agent":"claude"}`, "--format", "json"}
	code, stdout, _ = hosttest.CaptureOutput(t, func() int { return cmdPlanPartition(args) })
	var leaves []partitionLeaf
	if err := json.Unmarshal([]byte(stdout), &leaves); err != nil || code != 0 || len(got) != 3 || len(leaves) != 3 {
		t.Fatalf("swarm: exit %d, %d specs, stdout %q, err %v; want 3 ok leaves", code, len(got), stdout, err)
	}
	if got[1].Workdir != repo || !slices.Equal(got[1].Owns, []string{"./b"}) || leaves[1].Dispatch != "d1.2" || !slices.Contains(route, "--overlay") {
		t.Errorf("leaf 2: spec %+v, leaf %+v, route %v", got[1], leaves[1], route)
	}
	status = "error"
	if code, _, _ := hosttest.CaptureOutput(t, func() int { return cmdPlanPartition(args) }); code != 1 {
		t.Errorf("a failed leaf: exit %d, want 1", code)
	}
}

// A spec whose envelope Launch dropped is reported as a failed leaf, not shifted onto its neighbour.
func TestCollectPartitionLeavesMissing(t *testing.T) {
	specs := []waves.Spec{{ID: "1.1"}, {ID: "1.2"}}
	res := plans.PartitionResult{Partitions: []plans.WorkPartition{{Root: "a"}, {Root: "b"}}}
	leaves, code := collectPartitionLeaves(res, specs, "s", []waves.Envelope{{TaskID: "s-1.2", Status: "ok"}}, false)
	if code != 1 || leaves[0].Status != "not run" || leaves[1].Status != "ok" || leaves[1].Root != "b" {
		t.Fatalf("code %d leaves %+v", code, leaves)
	}
}

// A failed leaf prints its reason; an empty dispatch id leaves no double space.
func TestPrintLeafLines(t *testing.T) {
	_, out, _ := hosttest.CaptureOutput(t, func() int {
		printLeafLines([]partitionLeaf{{ID: "1.1", Root: "a", Status: "ok", Report: "r"},
			{ID: "1.2", Root: "b", Status: "not run", Blocked: "no result returned"}})
		return 0
	})
	if strings.Contains(out, "  ") || !strings.Contains(out, "1.2 b: not run report blocked: no result returned") {
		t.Fatalf("output %q", out)
	}
}

func TestPlanPartitionContractAndReadOnly(t *testing.T) {
	repo := paths.Real(hosttest.Repo(t))
	for _, f := range []string{"a/x.go", "a/y.go", "b/z.go", "c/w.go"} {
		hosttest.WriteRel(t, repo, f, "package p\n")
	}
	t.Chdir(repo)
	resFile := filepath.Join(t.TempDir(), "res.json")
	hosttest.WriteRel(t, filepath.Dir(resFile), filepath.Base(resFile), `{"subtree_index":[{"path":"./a","summary":"pkg a","key_files":["a/x.go"]}]}`)
	var gotSpecs []waves.Spec
	var gotOpts waves.LaunchOptions
	old := partitionLaunch
	t.Cleanup(func() { partitionLaunch = old })
	partitionLaunch = func(_ context.Context, _ string, specs []waves.Spec, o waves.LaunchOptions) ([]waves.Envelope, error) {
		gotSpecs, gotOpts = specs, o
		return []waves.Envelope{{TaskID: o.Slug + "-1.1", Status: "ok", DispatchID: "d1.1", Result: resFile},
			{TaskID: o.Slug + "-1.2", Status: "ok", DispatchID: "d1.2"}, {TaskID: o.Slug + "-1.3", Status: "ok", DispatchID: "d1.3"}}, nil
	}
	code, stdout, _ := hosttest.CaptureOutput(t, func() int {
		return cmdPlanPartition([]string{"a", "b", "c", "--contract", "--target-filename", "CONTRACT.md", "--run", "doc"})
	})
	if code != 0 || !slices.Equal(gotSpecs[0].Owns, []string{"./a/CONTRACT.md"}) {
		t.Fatalf("contract run: code=%d specs=%+v out=%s", code, gotSpecs, stdout)
	}
	code, stdout, _ = hosttest.CaptureOutput(t, func() int {
		return cmdPlanPartition([]string{"a", "b", "c", "--read-only", "--run", "scan", "--format", "json"})
	})
	var leaves []partitionLeaf
	if err := json.Unmarshal([]byte(stdout), &leaves); err != nil || code != 0 {
		t.Fatalf("read-only decode: code=%d err=%v out=%s", code, err, stdout)
	}
	if gotSpecs[0].Mode != "read-only review" || gotOpts.OutputSchema == "" || len(leaves[0].Contracts) != 1 {
		t.Fatalf("read-only leaves: mode=%q schema=%q leaves=%+v", gotSpecs[0].Mode, gotOpts.OutputSchema, leaves)
	}
}

func TestPrintPartitionLargeLineBeforeTasks(t *testing.T) {
	res := plans.PartitionResult{Mode: "swarm", Large: true, Chunks: 2, Waves: 1, Counts: plans.PartitionCounts{Files: 2, Directories: 2, Packages: 16},
		Partitions: []plans.WorkPartition{{Root: "a", FileCount: 1, Owns: []string{"a/x.go"}}, {Root: "b", FileCount: 1, Owns: []string{"b/y.go"}}}}
	_, out, _ := hosttest.CaptureOutput(t, func() int { return printPartition(res) })
	large, task := strings.Index(out, "large: 16 packages"), strings.Index(out, "- [ ] Phase 1.1")
	if large < 0 || task < 0 || large > task || !strings.Contains(out, "queued as 2 chunks in 1 waves\n\n- [ ]") {
		t.Errorf("large line must precede the tasks, then a blank line:\n%s", out)
	}
}

func TestPartitionWavesBatchesContinuesAndAttributesByID(t *testing.T) {
	specs := make([]waves.Spec, 5)
	for i := range specs {
		specs[i] = waves.Spec{ID: fmt.Sprintf("1.%d", i+1)}
	}
	var sizes []int
	old := partitionLaunch
	t.Cleanup(func() { partitionLaunch = old })
	partitionLaunch = func(_ context.Context, _ string, batch []waves.Spec, o waves.LaunchOptions) ([]waves.Envelope, error) {
		sizes = append(sizes, len(batch))
		if len(o.Wave) != len(batch) {
			t.Errorf("wave option has %d specs for a batch of %d", len(o.Wave), len(batch))
		}
		if batch[0].ID == "1.3" { // the second wave fails whole
			return nil, errors.New("boom")
		}
		out := make([]waves.Envelope, 0, len(batch))
		for _, s := range slices.Backward(batch) { // reversed: results are matched by id, not position
			out = append(out, waves.Envelope{TaskID: waves.LeafID(o.Slug, s.ID), Status: "ok"})
		}
		return out, nil
	}
	envs, err := partitionWaves(context.Background(), specs, waves.LaunchOptions{Slug: "s"}, 2)
	if err == nil || !slices.Equal(sizes, []int{2, 2, 1}) {
		t.Fatalf("batches %v, err %v; want 2,2,1 and the failed wave's error", sizes, err)
	}
	res := plans.PartitionResult{Partitions: make([]plans.WorkPartition, 5)}
	leaves, code := collectPartitionLeaves(res, specs, "s", envs, false)
	var got []string
	for _, l := range leaves {
		got = append(got, l.ID+"="+l.Status)
	}
	want := []string{"1.1=ok", "1.2=ok", "1.3=not run", "1.4=not run", "1.5=ok"}
	if code != 1 || !slices.Equal(got, want) {
		t.Errorf("leaves %v exit %d, want %v exit 1", got, code, want)
	}
}

// An interrupt before a wave leaves it and the later ones unlaunched; paths keep their inner spaces.
func TestPartitionWavesStopsOnCancelAndKeepsPathSpaces(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	launches := 0
	old := partitionLaunch
	t.Cleanup(func() { partitionLaunch = old })
	partitionLaunch = func(context.Context, string, []waves.Spec, waves.LaunchOptions) ([]waves.Envelope, error) {
		launches++
		cancel()
		return nil, nil
	}
	specs := []waves.Spec{{ID: "1.1"}, {ID: "1.2"}, {ID: "1.3"}}
	if _, err := partitionWaves(ctx, specs, waves.LaunchOptions{}, 1); !errors.Is(err, context.Canceled) || launches != 1 {
		t.Fatalf("launches %d err %v; want 1 launch and context.Canceled", launches, err)
	}
	_, out, _ := hosttest.CaptureOutput(t, func() int {
		printLeafLines([]partitionLeaf{{ID: "1.1", Root: "a  b", Status: "ok", Report: "r  s"}})
		return 0
	})
	if !strings.Contains(out, "1.1 a  b: ok report r  s") {
		t.Fatalf("output %q", out)
	}
}
