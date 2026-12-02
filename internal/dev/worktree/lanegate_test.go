package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const headTestGoMod = "module example.com/m\n\ngo 1.22\n"

// stubGoToolchain puts a go on PATH that runs list and env for real, skips build and vet, and reports tested packages ok.
func stubGoToolchain(t *testing.T, failTest bool) {
	t.Helper()
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	verdict, code := "ok  ", 0
	if failTest {
		verdict, code = "FAIL", 1
	}
	stub := "#!/bin/sh\ncase \"$1\" in\nlist|env) exec " + realGo + " \"$@\" ;;\n" +
		"test) shift; for a; do case \"$a\" in -*) ;; *) set -- \"$@\" \"$a\" ;; esac; shift; done\n" +
		"for p in $(" + realGo + " list -e -f '{{.ImportPath}}' \"$@\" 2>/dev/null); do printf '" + verdict + "\\t%s\\t0.00s\\n' \"$p\"; done; exit " +
		strconv.Itoa(code) + " ;;\n*) exit 0 ;;\nesac\n"
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "go"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// headTestLane puts a go.mod and an importing package on main, and gives lane a a changed package rebased on head.
func headTestLane(t *testing.T) (repo *Repo, main, wt string) {
	t.Helper()
	stubGoToolchain(t, false)
	repo, main, wt = laneLandFixture(t)
	landFixtureWrite(t, main, "go.mod", headTestGoMod, "mod")
	landFixtureWrite(t, main, "internal/foo/foo.go", "package foo\n\nconst V = 1\n", "feat: foo base")
	landFixtureWrite(t, main, "internal/bar/bar.go", "package bar\n\nimport \"example.com/m/internal/foo\"\n\nvar X = foo.V\n", "feat: bar imports foo")
	landFixtureRun(t, wt, "reset", "--hard", headOf(main))
	rewireWorktree(t, main, wt, "a", "session-a", headOf(main))
	landFixtureWrite(t, wt, "internal/foo/foo.go", "package foo\n\nconst V = 2\n", "feat: foo")
	return repo, main, wt
}

// A land stamps changed packages in the lane gate and queues one kind=test row over unstamped importers.
func TestLandHeadTest(t *testing.T) {
	repo, main, wt := headTestLane(t)
	queueFixture(t)
	laneHead := headOf(wt)
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	outcome, err := Land(t.Context(), repo, req)
	if err != nil {
		t.Fatalf("land: %v\n%s", err, out.String())
	}
	if got := headOf(main); got != laneHead {
		t.Fatalf("main HEAD %s, want the lane head %s", got, laneHead)
	}
	requireQueuedTest(t, outcome.HeadTest, out.String(), "./internal/bar", 1)
}

// With the audit command swapped off, nothing is queued and no result is reported.
func TestLandHeadTestQueuesNothingWhenAuditOff(t *testing.T) {
	repo, _, _ := headTestLane(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Cleanup(SwapAuditCommand(""))
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	outcome, err := Land(t.Context(), repo, req)
	if err != nil || outcome.HeadTest != nil {
		t.Fatalf("land = %+v, %v; want no head test\n%s", outcome, err, out.String())
	}
	if items, _ := ReadAuditSpool(AuditSpool()); len(items) != 0 {
		t.Fatalf("spool = %+v, want nothing queued", items)
	}
}

// The head test follows the landed commit's go.mod: deleting go.mod only in the live tree does not skip it.
func TestLandHeadTestIgnoresLiveGoModDeletion(t *testing.T) {
	repo, main, _ := headTestLane(t)
	queueFixture(t)
	if err := os.Remove(filepath.Join(main, "go.mod")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	outcome, err := Land(t.Context(), repo, req)
	if err != nil {
		t.Fatalf("land: %v\n%s", err, out.String())
	}
	requireQueuedTest(t, outcome.HeadTest, out.String(), "./internal/bar", 1)
}

// A head test that cannot find its scope says why and how to run it by hand.
func TestLandHeadTestScopeFailureIsPrinted(t *testing.T) {
	repo, _, _ := headTestLane(t)
	queueFixture(t)
	original, moved := runGit, false
	t.Cleanup(func() { runGit = original })
	runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		if slices.Contains(args, "update-ref") {
			moved = true
		}
		if moved && slices.Contains(args, "--name-only") && slices.ContainsFunc(args, func(a string) bool { return strings.HasSuffix(a, "...HEAD") }) {
			return nil, errors.New("scope probe broke")
		}
		return original(ctx, dir, env, args...)
	}
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	outcome, err := Land(t.Context(), repo, req)
	if err != nil || outcome == nil || outcome.HeadTest == nil || outcome.HeadTest.Err == nil {
		t.Fatalf("land = %+v, %v; want a landed outcome with a failed head test\n%s", outcome, err, out.String())
	}
	requireContains(t, "output", out.String(), "head test: not run", "scope probe broke", "go test ./...")
}

// A go.mod change cannot be scoped: the lane gate runs the full suite, and a failing package blocks the land.
func TestLandGoModChangeRunsFullGate(t *testing.T) {
	repo, main, wt := headTestLane(t)
	stubGoToolchain(t, true)
	landFixtureWrite(t, wt, "internal/foo/foo_test.go", "package foo\n", "test: red")
	landFixtureWrite(t, wt, "go.mod", headTestGoMod+"\n// bump\n", "mod: touch")
	before := headOf(main)
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	if _, err := Land(t.Context(), repo, req); err == nil || headOf(main) != before {
		t.Fatalf("land = %v, head %s want a refusal and %s\n%s", err, headOf(main), before, out.String())
	} else if errors.Is(err, ErrRebaseConflict) {
		t.Fatalf("unexpected conflict: %v", err)
	}
}

// queueFixture isolates the audit store and keeps the worker from starting, so a queued row stays in the spool.
func queueFixture(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Cleanup(SwapAuditCommand("echo ok"))
	t.Cleanup(SwapAuditSpawn(func() bool { return true }))
}

// requireQueuedTest wants n queued packages, the printed line and exactly one kind=test spool row over pkgs.
func requireQueuedTest(t *testing.T, ht *HeadTestResult, out, pkgs string, n int) {
	t.Helper()
	if ht == nil || ht.Err != nil || ht.Queued != n {
		t.Fatalf("head test = %+v, want %d queued packages\n%s", ht, n, out)
	}
	requireContains(t, "output", out, fmt.Sprintf("head test: queued (%d packages)", n))
	items, err := ReadAuditSpool(AuditSpool())
	if err != nil || len(items) != 1 || items[0].Kind != AuditKindTest || items[0].Pkgs != pkgs {
		t.Fatalf("spool = %+v, %v; want one test row over %q", items, err, pkgs)
	}
}

// A drain lands both lanes, skips already-stamped changed packages, and queues one test row over unstamped importers.
func TestDrainQueuesOneHeadTestOverBothLanes(t *testing.T) {
	stubGoToolchain(t, false)
	repo, _, req := drainFixture(t, "b.md") // a non-Go, non-doc file would force the full suite
	t.Cleanup(SwapAuditCommand("echo ok"))  // not queueFixture: it would move the config dir away from the queued lanes
	t.Cleanup(SwapAuditSpawn(func() bool { return true }))
	landFixtureWrite(t, repo.Main, "go.mod", headTestGoMod, "mod")
	landFixtureWrite(t, repo.Main, "internal/pa/pa_base.go", "package pa\n\nconst A = 1\n", "feat: pa base")
	landFixtureWrite(t, repo.Main, "internal/pb/pb_base.go", "package pb\n\nconst B = 1\n", "feat: pb base")
	landFixtureWrite(t, repo.Main, "internal/app/app.go",
		"package app\n\nimport (\n\t\"example.com/m/internal/pa\"\n\t\"example.com/m/internal/pb\"\n)\n\nvar S = pa.A + pb.B\n", "feat: app")
	landFixtureWrite(t, laneDir(t, repo, "a"), "internal/pa/pa_extra.go", "package pa\n\nconst A2 = 2\n", "feat: pa")
	landFixtureWrite(t, laneDir(t, repo, "b"), "internal/pb/pb_extra.go", "package pb\n\nconst B2 = 2\n", "feat: pb")
	var out bytes.Buffer
	req.Out = &out
	req.NoVerify, req.Verify = false, ""
	res, ht, err := DrainQueue(t.Context(), repo, req)
	if err != nil || len(res) != 2 || !res[0].Landed || !res[1].Landed {
		t.Fatalf("results %+v err %v", res, err)
	}
	requireQueuedTest(t, ht, out.String(), "./internal/app", 1)
	requireFileContent(t, filepath.Join(repo.Main, "b.md"), "B\n")
}

// A self round with open MEDIUM+ is held for main and starts no final round; with none open it starts one.
func TestReviewOfSelfRoundRouting(t *testing.T) {
	_, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	target := headOf(main)
	id, err := PatchID(t.Context(), wt, target)
	if err != nil || id == "" {
		t.Fatalf("patch id of the lane: %q %v", id, err)
	}
	var called []string
	runLaneRound = func(_ context.Context, _ string, args []string) { called = append(called, args...) }
	orig := LaneReviewReader
	t.Cleanup(func() { LaneReviewReader, runLaneRound = orig, func(context.Context, string, []string) {} })
	for _, tc := range []struct {
		name  string
		open  map[string]int
		why   string
		final bool
	}{
		{"self with an open MEDIUM", map[string]int{"MEDIUM": 1}, "resolve the self round's open findings first", false},
		{"self with only a LOW open", map[string]int{"LOW": 2}, "the final review round did not complete", true},
	} {
		called = nil
		v := ReviewVerdict{ID: "r", Stop: "clean", Found: true, Reviewed: id, Phase: "self", Open: tc.open}
		LaneReviewReader = func(string) (ReviewVerdict, error) { return v, nil }
		_, why, err := reviewOf(t.Context(), wt, target)
		got := strings.Join(called, " ")
		if err != nil || !strings.Contains(why, tc.why) || strings.Contains(got, "--phase final") != tc.final {
			t.Errorf("%s: reviewOf = %q, %v; final round args %q; want %q, final %v", tc.name, why, err, got, tc.why, tc.final)
		}
	}
}

// A final round already recorded on the lane's current change with no MEDIUM+ open is accepted, not rerun.
func TestReviewOfAcceptsRecordedFinalRound(t *testing.T) {
	_, main, wt := laneLandFixture(t)
	landFixtureWrite(t, wt, "f.txt", "lane\n", "lane change")
	target := headOf(main)
	id, err := PatchID(t.Context(), wt, target)
	if err != nil || id == "" {
		t.Fatalf("patch id of the lane: %q %v", id, err)
	}
	var called []string
	runLaneRound = func(_ context.Context, _ string, args []string) { called = append(called, args...) }
	orig := LaneReviewReader
	t.Cleanup(func() { LaneReviewReader, runLaneRound = orig, func(context.Context, string, []string) {} })
	for _, tc := range []struct {
		name     string
		reviewed string
		open     map[string]int
		why      string
		rerun    bool
	}{
		{"LOW only", id, map[string]int{"LOW": 1}, "", false},
		{"open MEDIUM", id, map[string]int{"MEDIUM": 1}, "open findings", false},
		{"another change", "other", nil, "did not review this lane's current change", true},
	} {
		called = nil
		v := ReviewVerdict{ID: "r", Stop: "final", Found: true, Reviewed: tc.reviewed, Phase: "final", Open: tc.open}
		LaneReviewReader = func(string) (ReviewVerdict, error) { return v, nil }
		_, why, err := reviewOf(t.Context(), wt, target)
		rerun := strings.Contains(strings.Join(called, " "), "--phase final")
		if err != nil || !strings.Contains(why, tc.why) || (tc.why == "") != (why == "") || rerun != tc.rerun {
			t.Errorf("%s: why %q rerun %v err %v; want %q rerun %v", tc.name, why, rerun, err, tc.why, tc.rerun)
		}
	}
}

// The head-test timing filter fails an added test over 5 s and passes one under it.
func TestHeadTimingFilterFiveSecondGate(t *testing.T) {
	filter := headTimingFilter(map[headTestName]string{{"m/p", "TestNew"}: "p/p_test.go"})
	for _, tc := range []struct {
		elapsed string
		fails   bool
	}{{"6", true}, {"1", false}} {
		stream := `{"Action":"pass","Package":"m/p","Test":"TestNew","Elapsed":` + tc.elapsed + `}` + "\n" +
			`{"Action":"pass","Package":"m/p","Elapsed":9}` + "\n"
		cmd := exec.CommandContext(t.Context(), "awk", filter)
		cmd.Stdin = strings.NewReader(stream)
		out, err := cmd.CombinedOutput()
		if (err != nil) != tc.fails || strings.Contains(string(out), "FAILED") != tc.fails {
			t.Errorf("elapsed %s s: err %v, output %q; want fails=%v", tc.elapsed, err, out, tc.fails)
		}
	}
}

// A standalone changed package with no importers is stamped by the lane gate and skips redundant head tests.
func TestLandHeadTestSkipsWhenAllPackagesStamped(t *testing.T) {
	stubGoToolchain(t, false)
	repo, main, wt := laneLandFixture(t)
	landFixtureWrite(t, main, "go.mod", headTestGoMod, "mod")
	landFixtureRun(t, wt, "reset", "--hard", headOf(main))
	rewireWorktree(t, main, wt, "a", "session-a", headOf(main))
	landFixtureWrite(t, wt, "internal/solo/solo.go", "package solo\n", "feat: solo")
	queueFixture(t)
	var out bytes.Buffer
	req := laneRequest("a", &out)
	req.NoVerify = false
	outcome, err := Land(t.Context(), repo, req)
	if err != nil {
		t.Fatalf("land: %v\n%s", err, out.String())
	}
	if outcome.HeadTest == nil || outcome.HeadTest.Queued != 0 || outcome.HeadTest.Err != nil {
		t.Fatalf("head test = %+v, want Queued=0\n%s", outcome.HeadTest, out.String())
	}
	requireContains(t, "output", out.String(), "head test: skipped (all packages stamped by lane gate)")
	if items, err := ReadAuditSpool(AuditSpool()); err != nil || len(items) != 0 {
		t.Fatalf("spool = %+v, %v; want nothing queued", items, err)
	}
}

// Rebase line-offset shifts keep the same verbatim PatchID when the lane's change is identical.
func TestPatchIDIgnoresRebaseLineShift(t *testing.T) {
	_, main, wt := laneLandFixture(t)
	landFixtureWrite(t, main, "doc.txt", "line1\nline2\nline3\nline4\nline5\nline6\n", "base")
	landFixtureRun(t, wt, "reset", "--hard", headOf(main))
	landFixtureWrite(t, wt, "doc.txt", "line1\nline2\nline3\nline4\nline5\nlane-edit\n", "lane")
	before, err := PatchID(t.Context(), wt, headOf(main))
	if err != nil || before == "" {
		t.Fatalf("before PatchID = %q, %v", before, err)
	}
	landFixtureWrite(t, main, "doc.txt", "header1\nheader2\nline1\nline2\nline3\nline4\nline5\nline6\n", "main shift")
	landFixtureRun(t, wt, "rebase", headOf(main))
	after, err := PatchID(t.Context(), wt, headOf(main))
	if err != nil || after != before {
		t.Fatalf("after PatchID = %q, want %q (err=%v)", after, before, err)
	}
}
