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
)

const hunkDiff = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -10,0 +11,3 @@\n+x\n+y\n+z\n" +
	"@@ -20,2 +24,0 @@\n-gone\n-gone\n" +
	"diff --git a/old.go b/new.go\nsimilarity index 90%\nrename from old.go\nrename to new.go\n@@ -5 +5 @@\n-a\n+b\n" +
	"diff --git a/dead.go b/dead.go\ndeleted file mode 100644\n" +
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
		{"dead.go", 99, true},                          // deleted file: touched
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

// loopWithFindings is a loop whose round 1 holds an in-diff and a pre-existing finding, already settled.
func loopWithFindings(t *testing.T) *reviewLoop {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := newReviewFile("h", "b", nil)
	st.Rounds = []reviewRound{{N: 1, Findings: []roundFinding{
		{ID: "r-1-1", Severity: "HIGH", File: "a.go", Line: 12, Claim: "in diff"},
		{ID: "r-1-2", Severity: "CRITICAL", File: "internal/cli/old.go", Line: 40, Claim: "pre existing"},
	}}}
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	d := &reviewLoop{root: root, fixer: "claude", st: st}
	if err := d.settleTechdebt([]byte(hunkDiff)); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestPreExistingFindingFiledAsTechdebt(t *testing.T) {
	d := loopWithFindings(t)
	if got := d.st.find("r-1-2").Resolution; got != resTechdebt {
		t.Fatalf("pre-existing resolution = %q, want techdebt", got)
	}
	if got := d.st.find("r-1-1").Resolution; got != "" {
		t.Errorf("in-diff resolution = %q, want open", got)
	}
	b, err := os.ReadFile(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "memory", "techdebt", "cli.md"))
	if err != nil || !strings.Contains(string(b), "internal/cli/old.go:40") || !strings.Contains(string(b), d.st.ID) {
		t.Fatalf("techdebt note = %q, %v", b, err)
	}
	if _, done := d.st.stop(); done {
		t.Fatal("the in-diff HIGH is still open; the loop must not stop clean")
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
	for _, p := range prompts {
		if strings.Contains(p, "r-1-2") || !strings.Contains(p, "r-1-1") {
			t.Errorf("fixer prompt must hold only the in-diff finding:\n%s", p)
		}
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

func TestRoundsCap(t *testing.T) {
	o := ReviewLoopOptions{Mode: loopModeReview, Rounds: 3}
	if err := o.check(); err == nil {
		t.Error("--rounds 3 in review mode must be refused")
	}
	if o.Rounds = DefaultReviewLoopRounds; o.check() != nil {
		t.Error("the default rounds must pass")
	}
}
