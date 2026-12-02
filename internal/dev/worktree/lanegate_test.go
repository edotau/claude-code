package worktree

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/textutil"
)

const headTestGoMod = "module example.com/m\n\ngo 1.22\n"

// stubGoToolchain puts a stub go on PATH (list/env real, build/vet skipped); returns a log of `go test` args.
func stubGoToolchain(t *testing.T, failTest bool) (testLog string) {
	t.Helper()
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	verdict, code := "ok  ", 0
	if failTest {
		verdict, code = "FAIL", 1
	}
	binDir := t.TempDir()
	testLog = filepath.Join(binDir, "test.log")
	stub := "#!/bin/sh\ncase \"$1\" in\nlist|env) exec " + textutil.QuoteSH(realGo) + " \"$@\" ;;\n" +
		"test) shift; printf '%s\\n' \"$*\" >> " + textutil.QuoteSH(testLog) + "; for a; do case \"$a\" in -*) ;; *) set -- \"$@\" \"$a\" ;; esac; shift; done\n" +
		"for p in $(" + textutil.QuoteSH(realGo) + " list -e -f '{{.ImportPath}}' \"$@\" 2>/dev/null); do printf '" + verdict + "\\t%s\\t0.00s\\n' \"$p\"; done; exit " +
		strconv.Itoa(code) + " ;;\n*) exit 0 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(binDir, "go"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return testLog
}

// headTestLane puts a go.mod and an importing package on main, and gives lane a a changed package rebased on head.
func headTestLane(t *testing.T) (repo *Repo, main, wt string) {
	t.Helper()
	stubGoToolchain(t, false)
	repo, main, wt = laneLandFixture(t)
	landFixtureWrite(t, main, "go.mod", headTestGoMod, "mod")
	landFixtureWrite(t, main, "internal/foo/foo.go", "package foo\n\nconst V = 1\n", "feat: foo base")
	landFixtureWrite(t, main, "internal/bar/bar.go", "package bar\n\nimport \"example.com/m/internal/foo\"\n\nvar X = foo.V\n", "feat: bar imports foo")
	gitRun(t, wt, "reset", "--hard", headOf(main))
	rewireWorktree(t, main, wt, "a", "session-a", headOf(main))
	landFixtureWrite(t, wt, "internal/foo/foo.go", "package foo\n\nconst V = 2\n", "feat: foo")
	return repo, main, wt
}

// A go.mod change cannot be scoped: the lane gate runs the full suite, and a failing package blocks the land.
func TestLandGoModChangeRunsFullGate(t *testing.T) {
	repo, main, wt := headTestLane(t)
	testLog := stubGoToolchain(t, true)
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
	if got, _ := os.ReadFile(testLog); !strings.Contains(string(got), "./...") {
		t.Fatalf("go test calls = %q, want the full-suite ./...", got)
	}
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

// Rebase line-offset shifts keep the same verbatim PatchID when the lane's change is identical.
func TestPatchIDIgnoresRebaseLineShift(t *testing.T) {
	_, main, wt := laneLandFixture(t)
	landFixtureWrite(t, main, "doc.txt", "line1\nline2\nline3\nline4\nline5\nline6\n", "base")
	gitRun(t, wt, "reset", "--hard", headOf(main))
	landFixtureWrite(t, wt, "doc.txt", "line1\nline2\nline3\nline4\nline5\nlane-edit\n", "lane")
	before, err := PatchID(t.Context(), wt, headOf(main))
	if err != nil || before == "" {
		t.Fatalf("before PatchID = %q, %v", before, err)
	}
	landFixtureWrite(t, main, "doc.txt", "header1\nheader2\nline1\nline2\nline3\nline4\nline5\nline6\n", "main shift")
	gitRun(t, wt, "rebase", headOf(main))
	after, err := PatchID(t.Context(), wt, headOf(main))
	if err != nil || after != before {
		t.Fatalf("after PatchID = %q, want %q (err=%v)", after, before, err)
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
