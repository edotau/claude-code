package ask

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
)

func TestTechdebtArea(t *testing.T) {
	for in, want := range map[string]string{"internal/agent/ask/x.go": "agents", "internal/cli/x.go": "cli",
		"cmd/claude-code/m.go": "claude-code", "rules/a.md": "rules", "README.md": "misc", "internal/Bad Dir/x.go": "misc"} {
		if got := techdebtArea(in); got != want {
			t.Errorf("techdebtArea(%s) = %q, want %q", in, got, want)
		}
	}
}

// loopWithFindings is a loop whose round 1 holds three open findings.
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
	return &reviewLoop{root: root, fixer: "claude", st: st}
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

// The fixer cannot settle a finding as techdebt: the action is not in its answer lines, so the finding stays open.
func TestFixerCannotFileTechdebt(t *testing.T) {
	if got := parseFixLines("r-1-3 techdebt a.go:1\nr-1-1 fix change it"); len(got) != 1 || got[0].ID != "r-1-1" {
		t.Fatalf("parsed %+v, want only the fix line", got)
	}
}

// `review resolve <ledger> <id> techdebt` files the finding to memory and settles it like a contest.
func TestResolveTechdebtFilesAndSettles(t *testing.T) {
	d := loopWithFindings(t)
	t.Chdir(d.root)
	if err := ResolveFinding(d.st.ID, "r-1-2", resTechdebt, "", ""); err != nil {
		t.Fatal(err)
	}
	st, err := loadReview(d.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.find("r-1-2"); got.Resolution != resTechdebt || !settledRes(*got) {
		t.Errorf("r-1-2 = %+v, want settled techdebt", got)
	}
	b, err := os.ReadFile(paths.MemorySub("techdebt", "cli.md"))
	if err != nil || !strings.Contains(string(b), "internal/cli/old.go:40") || !strings.Contains(string(b), d.st.ID) {
		t.Errorf("techdebt note = %q, err %v", b, err)
	}
	if err := ResolveFinding(d.st.ID, "r-1-3", resTechdebt, "a.go:1", ""); err == nil {
		t.Error("--cite with techdebt must be refused")
	}
}

// One review, one fix pass, one final review: no second fix pass, and an open finding is no clean stop.
func TestLoopOneFixPassThenFinalReview(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	vaulttest.Use(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitBase(t, root)
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("one\nextra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	orig := reviewAskCmd
	t.Cleanup(func() { reviewAskCmd = orig })
	fixerAsks, reviews := 0, 0
	reviewAskCmd = func(args []string, out io.Writer) int {
		if slices.Contains(args, "--tools") { // the fixer: triage plans the fix, then the edit ask changes a.go
			fixerAsks++
			ans := "codex-1-1 fix change it"
			if fixerAsks == 2 {
				ans = "done"
				_ = os.WriteFile(filepath.Join(root, "a.go"), []byte("one\ntwo\n"), 0o644)
			}
			_ = json.NewEncoder(out).Encode(wire.NewEnvelope(wire.Result{Answer: ans}, nil, "fixer"))
			return 0
		}
		reviews++
		env := wire.NewEnvelope(wire.Result{Answer: "FIX REQUIRED"}, nil, "codex")
		env.Structured = json.RawMessage(`{"findings":[{"file":"a.go","line":1,"severity":"HIGH","claim":"still wrong"}]}`)
		_ = json.NewEncoder(out).Encode(env)
		return 0
	}
	d := &reviewLoop{o: ReviewLoopOptions{Mode: loopModeReview, Rounds: 2, Uncommitted: true, Format: helptext.JSON},
		root: root, cwd: root, fixer: "claude", reviewer: Reviewer{Agent: "codex"}}
	stop, err := d.run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if reviews != 2 || fixerAsks != 2 {
		t.Errorf("reviews = %d, fixer asks = %d, want 2 reviews and one fix pass (triage + edit)", reviews, fixerAsks)
	}
	if stop == "clean" || len(d.lastOpen()) == 0 {
		t.Errorf("stop = %q with %d open; an open finding after the final review is not clean", stop, len(d.lastOpen()))
	}
}

// A reserved sha reaches review bench in bench mode and is refused in review mode.
func TestReservedForwardsOnlyInBenchMode(t *testing.T) {
	o := ReviewLoopOptions{Mode: loopModeBench, Rounds: 1, Reserved: "abc123"}
	if args := benchArgs(o); !slices.Contains(args, "--reserved") || args[len(args)-1] != "abc123" {
		t.Errorf("bench args = %q, want --reserved abc123", args)
	}
	if o.Mode = loopModeReview; o.check() == nil {
		t.Error("--reserved in review mode must be refused")
	}
}

func TestRoundsCap(t *testing.T) {
	o := ReviewLoopOptions{Mode: loopModeReview, Rounds: DefaultReviewLoopRounds + 1}
	if err := o.check(); err == nil {
		t.Error("--rounds above the cap in review mode must be refused")
	}
	if o.Rounds = DefaultReviewLoopRounds; o.check() != nil {
		t.Error("the default rounds must pass")
	}
}

// Concurrent first writes to one area note leave one header and every entry.
func TestFileTechdebtConcurrentFirstWrite(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			f := roundFinding{ID: fmt.Sprintf("r-1-%d", i), Severity: "LOW", File: "internal/cli/x.go", Line: i + 1, Claim: "c"}
			if _, err := fileTechdebt(t.TempDir(), f, "L", time.Now()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	b, err := os.ReadFile(paths.MemorySub("techdebt", "cli.md"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "# Techdebt: cli"); n != 1 || strings.Count(string(b), "\n- **") != 8 {
		t.Errorf("headers = %d, note:\n%s", n, b)
	}
}
