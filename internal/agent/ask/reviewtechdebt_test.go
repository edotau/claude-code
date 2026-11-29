package ask

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const hunkDiff = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -10,0 +11,3 @@\n+x\n+y\n+z\n" +
	"@@ -20,2 +24,0 @@\n-gone\n-gone\n" +
	"diff --git a/old.go b/new.go\nsimilarity index 90%\nrename from old.go\nrename to new.go\n@@ -5 +5 @@\n-a\n+b\n" +
	"diff --git a/ctx.go b/ctx.go\n--- a/ctx.go\n+++ b/ctx.go\n@@ -8,6 +8,7 @@\n c8\n c9\n c10\n+added11\n c12\n c13\n c14\n" +
	"diff --git a/dead.go b/dead.go\ndeleted file mode 100644\n--- a/dead.go\n+++ /dev/null\n@@ -1,3 +0,0 @@\n-x\n-y\n-z\n" +
	"new file: fresh.go\nline1\n@@ -1 +1 @@\nline3\n"

func TestChangedSetHas(t *testing.T) {
	set := parseChangedLines(hunkDiff)
	for _, c := range []struct {
		file string
		line int
		want bool
	}{
		{"a.go", 10, false}, {"a.go", 11, true}, {"a.go", 13, true}, {"a.go", 14, false}, // added 11-13
		{"a.go", 23, false}, {"a.go", 24, true}, {"a.go", 25, true}, {"a.go", 26, false}, // deletion marks 24 and 25
		{"new.go", 5, true}, {"new.go", 6, false}, {"old.go", 5, false}, // rename: the new path
		{"dead.go", 99, true},                                                                                           // deleted file: touched
		{"ctx.go", 8, false}, {"ctx.go", 10, false}, {"ctx.go", 11, true}, {"ctx.go", 12, false}, {"ctx.go", 14, false}, // -U3 context
		{"fresh.go", 500, true}, {"fresh.go", 0, true}, // untracked: whole file, its content never parsed as hunks
		{"other.go", 1, false}, {"a.go", 0, true},
	} {
		if got := set.has(c.file, c.line); got != c.want {
			t.Errorf("has(%s:%d) = %v, want %v", c.file, c.line, got, c.want)
		}
	}
}

func TestTechdebtArea(t *testing.T) {
	for in, want := range map[string]string{"internal/agent/ask/x.go": "agents", "internal/cli/x.go": "cli",
		"cmd/claude-code/m.go": "claude-code", "rules/a.md": "rules", "README.md": "misc", "internal/Bad Dir/x.go": "misc"} {
		if got := techdebtArea(in); got != want {
			t.Errorf("techdebtArea(%s) = %q, want %q", in, got, want)
		}
	}
}

// loopWithFindings is a loop whose round 1 holds an in-diff finding and two outside the changed lines.
func loopWithFindings(t *testing.T) *reviewLoop {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	base := gitBase(t, root)
	st := newReviewFile(base, base, nil)
	st.Rounds = []reviewRound{{N: 1, Findings: []roundFinding{
		{ID: "r-1-1", Severity: "HIGH", File: "a.go", Line: 12, Claim: "in diff"},
		{ID: "r-1-2", Severity: "MEDIUM", File: "internal/cli/old.go", Line: 40, Claim: "pre existing"},
		{ID: "r-1-3", Severity: "HIGH", File: "internal/cli/caller.go", Line: 7, Claim: "unchanged caller broken by the change"},
	}}}
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	d := &reviewLoop{root: root, fixer: "claude", st: st}
	d.noteChanged([]byte(hunkDiff))
	return d
}

// gitBase commits root's files in a new repository and returns the commit, the review base.
func gitBase(t *testing.T, root string) string {
	t.Helper()
	for _, a := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "base"}} {
		if _, err := proc.RunGit(context.Background(), root, a...); err != nil {
			t.Fatal(err)
		}
	}
	head, err := proc.RunGit(context.Background(), root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(head)
}

// Being outside the changed lines settles nothing: every finding stays open for triage.
func TestNoFindingSettlesByLocation(t *testing.T) {
	d := loopWithFindings(t)
	for _, id := range []string{"r-1-1", "r-1-2", "r-1-3"} {
		if got := d.st.find(id).Resolution; got != "" {
			t.Errorf("%s resolution = %q, want open", id, got)
		}
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "memory", "techdebt")); !os.IsNotExist(err) {
		t.Fatalf("techdebt filed without triage: %v", err)
	}
}

func TestInDiffFindingGoesToFixerOnce(t *testing.T) {
	d := loopWithFindings(t)
	var prompts []string
	stubFixer(t, &prompts, d.root)
	if stop, done := d.fix(context.Background(), &loopRoundStat{}); done {
		t.Fatalf("fix stopped: %s", stop)
	}
	if len(prompts) != 2 {
		t.Fatalf("fixer asks = %d, want triage + one edit", len(prompts))
	}
	for _, id := range []string{"r-1-1", "r-1-2", "r-1-3"} { // triage sees every open finding
		if !strings.Contains(prompts[0], id) {
			t.Errorf("triage prompt lacks %s:\n%s", id, prompts[0])
		}
	}
	if !strings.Contains(prompts[1], "r-1-1") { // the edit ask holds only what triage planned
		t.Errorf("edit prompt lacks the planned r-1-1:\n%s", prompts[1])
	}
	if got := d.st.find("r-1-1").Resolution; got != "fix" {
		t.Errorf("in-diff resolution = %q, want fix", got)
	}
}

// stubFixer answers triage "fix" for r-1-1 and the edit ask by changing a.go; prompts collects both.
func stubFixer(t *testing.T, prompts *[]string, root string) {
	t.Helper()
	orig := reviewAskCmd
	t.Cleanup(func() { reviewAskCmd = orig })
	reviewAskCmd = func(args []string, out io.Writer) int {
		*prompts = append(*prompts, args[len(args)-1])
		ans := "r-1-1 fix change it"
		if len(*prompts) == 2 {
			ans = "done"
			_ = os.WriteFile(filepath.Join(root, "a.go"), []byte("two\n"), 0o644)
		}
		_ = json.NewEncoder(out).Encode(wire.NewEnvelope(wire.Result{Answer: ans}, nil, "fixer"))
		return 0
	}
}

func TestTriagedTechdebtNeedsOutOfDiffAndReadableCite(t *testing.T) {
	d := loopWithFindings(t)
	open := d.openFindings()
	if err := os.WriteFile(filepath.Join(d.root, "added.go"), []byte("x\ny\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, o := range []fixOutcome{
		{ID: "r-1-3", Action: resTechdebt, Cite: "added.go:1"}, // exists only in the working tree, not on the base
		{ID: "r-1-3", Action: resTechdebt}, {ID: "r-1-3", Action: resTechdebt, Cite: "nope.go:1"},
		{ID: "r-1-3", Action: resTechdebt, Cite: "a.go:9"}, {ID: "r-1-3", Action: resTechdebt, Cite: "fails on the base"},
		{ID: "r-1-1", Action: resTechdebt, Cite: "a.go:1"}, // in the diff: never techdebt
	} {
		if err := d.apply([]fixOutcome{o}, open, nil); err != nil {
			t.Fatal(err)
		}
		if got := d.st.find(o.ID).Resolution; got != "" {
			t.Fatalf("%s cite %q settled as %q, want open", o.ID, o.Cite, got)
		}
	}
	if err := d.apply([]fixOutcome{{ID: "r-1-3", Action: resTechdebt, Cite: "a.go:1"}}, open, nil); err != nil {
		t.Fatal(err)
	}
	if got := d.st.find("r-1-3").Resolution; got != resTechdebt {
		t.Errorf("out-of-diff HIGH with a readable cite settled as %q, want techdebt", got)
	}
}

func TestRoundsCap(t *testing.T) {
	o := ReviewLoopOptions{Mode: loopModeReview, Rounds: 3}
	if err := o.check(); err == nil {
		t.Error("--rounds 3 in review mode must be refused")
	}
	if o.Rounds = DefaultReviewLoopRounds; o.check() != nil {
		t.Error("the default rounds must pass")
	}
}
