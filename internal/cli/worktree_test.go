package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/contract"
	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// TestCmdWorktreeGateOutsideRepo runs the gate verb outside git: a go.mod prints the full gate, a bare dir exits 1.
func TestCmdWorktreeGateOutsideRepo(t *testing.T) {
	scrubGitEnv(t)
	t.Setenv("HOME", t.TempDir())
	goDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(goDir, "go.mod"), []byte("module m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())

	code, out, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"gate", "--dir", goDir}) })
	if code != 0 || strings.TrimSpace(out) != "go build ./... && go vet ./... && go test -count=1 ./..." {
		t.Fatalf("gate on go.mod: code=%d out=%q stderr=%q", code, out, errb)
	}
	code, _, errb = hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"gate", "--dir", t.TempDir()}) })
	if code != 1 || !strings.Contains(errb, "no verification gate found") {
		t.Fatalf("gate with no toolchain: code=%d stderr=%q, want 1 and the no-gate message", code, errb)
	}
	code, _, _ = hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"gate", "-h"}) })
	if code != 0 {
		t.Fatalf("gate -h: code=%d, want 0", code)
	}
}

// create prints each new worktree's path and branch; one list then shows exactly the created worktrees.
func TestCmdWorktreeCreateThenListShowsIt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repo := gitRepoCLI(t)
	t.Chdir(repo)
	var names []string
	for _, tc := range []struct {
		args   []string
		branch string
	}{
		{[]string{"create", "feature"}, "worktree-feature"},
		{[]string{"create", "--branch", "wt/custom", "custom"}, "wt/custom"},
		{[]string{"create", "dots.and-dashes_123"}, "worktree-dots.and-dashes_123"},
	} {
		code, out, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree(tc.args) })
		if code != 0 {
			t.Fatalf("%v: code=%d stderr=%q", tc.args, code, errb)
		}
		dest := strings.TrimSpace(out)
		branch, err := exec.Command("git", "-C", dest, "branch", "--show-current").Output()
		if err != nil || strings.TrimSpace(string(branch)) != tc.branch {
			t.Fatalf("%v: branch = %q, err %v, want %s", tc.args, branch, err, tc.branch)
		}
		names = append(names, filepath.Base(dest))
	}
	_, out, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"list", "--format", "json"}) })
	var entries []struct{ Path string }
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		t.Fatalf("list = %q: %v", out, err)
	}
	var listed []string
	for _, e := range entries {
		listed = append(listed, filepath.Base(e.Path))
	}
	slices.Sort(names)
	slices.Sort(listed)
	if !slices.Equal(listed, names) {
		t.Fatalf("list names %v, want the created %v", listed, names)
	}
}

// Only a plain clean of an eligible worktree removes it; --dry-run and clean-all without --yes only preview.
func TestCmdWorktreeCleanEligible(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(gitRepoCLI(t))
	_, created, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"create", "mergeable"}) })
	dest := strings.TrimSpace(created) // previews never remove it, so the removing case runs last on the same fixture
	for _, tc := range []struct {
		args    []string
		want    string
		removed bool
	}{
		{[]string{"clean", "--dry-run", "mergeable"}, "eligible:", false},
		{[]string{"clean-all"}, "preview only", false},
		{[]string{"clean-all", "--dry-run", "--yes"}, "preview only", false}, // the safer flag wins
		{[]string{"clean", "mergeable"}, "removed:", true},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			code, out, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree(tc.args) })
			if code != 0 || !strings.Contains(out, tc.want) {
				t.Fatalf("code=%d out=%q, want 0 and %q", code, out, tc.want)
			}
			if _, err := os.Stat(dest); os.IsNotExist(err) != tc.removed {
				t.Fatalf("worktree removed = %v, want %v", os.IsNotExist(err), tc.removed)
			}
		})
	}
}

// clean-all --yes --quick touches only quick-* lanes and keeps fresh quick-* lanes at their create-time base.
func TestCmdWorktreeCleanAllQuickKeepsNamedAndFresh(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(gitRepoCLI(t))
	_, namedOut, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"create", "named-lane"}) })
	_, quickOut, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"create", "quick-fresh"}) })
	named, quick := strings.TrimSpace(namedOut), strings.TrimSpace(quickOut)
	code, _, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"clean-all", "--yes", "--quick"}) })
	if code != 0 {
		t.Fatalf("clean-all --yes --quick: code=%d stderr=%q", code, errb)
	}
	for _, p := range []string{named, quick} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s should be kept by --quick: %v", p, err)
		}
	}
}

// Regression (codex-review #7): a worktree named with $(...) must never execute from the printed reopen command.
func TestCmdWorktreeListReopenCommandIsShellSafe(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh")
	t.Setenv("HOME", t.TempDir())
	repo := gitRepoCLI(t)
	t.Chdir(repo)

	marker := "pwned-marker"
	name := "x$(touch${IFS}" + marker + ")y"
	code, out, errb := hosttest.CaptureOutput(t, func() int {
		return cmdWorktree([]string{"create", "--branch", "wt/safe-branch", name})
	})
	if code != 0 {
		t.Fatalf("create: code=%d stderr=%q", code, errb)
	}
	dest := strings.TrimSpace(out)
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("worktree missing at %s: %v", dest, err)
	}

	code, listOut, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"list"}) })
	if code != 0 {
		t.Fatalf("list: code=%d stderr=%q", code, errb)
	}
	var reopenLine string
	for line := range strings.SplitSeq(listOut, "\n") {
		if strings.Contains(line, "reopen:") {
			reopenLine = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "reopen:"))
		}
	}
	if reopenLine == "" {
		t.Fatalf("no reopen line found in list output: %q", listOut)
	}

	run := exec.Command("sh", "-c", reopenLine)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("running the printed reopen command failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("the printed reopen command executed the embedded command substitution: marker created at %s\nprinted command: %s", marker, reopenLine)
	}
}

// forceFixtureDirty makes the "feature" worktree dirty (untracked file) and one commit ahead of main.
func forceFixtureDirty(t *testing.T) (repo, wt string) {
	t.Helper()
	repo = landFixtureCLISetup(t)
	wt = landFixtureCLIWorktreePath(t, repo)
	landFixtureCLIWrite(t, wt, "g.txt", "feature only\n", "feature advances")
	if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo, wt
}

func forceBranchList(t *testing.T, repo, branch string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "branch", "--list", branch).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// Refusal and main-checkout cases keep worktree and branch, so they run first; the discard case removes both.
func TestCmdWorktreeCleanForce(t *testing.T) {
	repo, wt := forceFixtureDirty(t)
	t.Run("RefusedWithoutFlag", func(t *testing.T) { forceRefusedWithoutFlag(t, repo, wt) })
	t.Run("NeverTouchesMainCheckout", func(t *testing.T) { forceNeverTouchesMain(t, repo) })
	t.Run("DiscardsDirtyUnmerged", func(t *testing.T) { forceDiscardsDirtyUnmerged(t, repo, wt) })
}

// A plain clean refuses a dirty (even merged) worktree and keeps it and its branch.
func forceRefusedWithoutFlag(t *testing.T, repo, wt string) {
	mainBefore := cliHeadOf(t, repo)
	landFixtureCLIRun(t, repo, "merge", "-q", "--ff-only", "worktree-feature")
	t.Cleanup(func() { landFixtureCLIRun(t, repo, "reset", "-q", "--hard", mainBefore) }) // unmerge for the discard case
	code, out, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"clean", "feature"}) })
	if code == 0 || !strings.Contains(out, "refused:") {
		t.Fatalf("plain clean of a dirty worktree: code=%d out=%q, want a refused: line", code, out)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("worktree must survive a refused clean: %v", err)
	}
	if forceBranchList(t, repo, "worktree-feature") == "" {
		t.Fatal("branch must survive a refused clean")
	}
}

func forceNeverTouchesMain(t *testing.T, repo string) {
	for _, name := range []string{"..", "../" + filepath.Base(repo), repo, "."} {
		code, _, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"clean", "--force", name}) })
		if code == 0 {
			t.Errorf("clean --force %q must fail", name)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		t.Fatalf("main checkout damaged: %v", err)
	}
	if forceBranchList(t, repo, "worktree-feature") == "" {
		t.Fatal("unrelated branch lost")
	}
}

func forceDiscardsDirtyUnmerged(t *testing.T, repo, wt string) {
	code, out, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"clean", "--force", "feature"}) })
	if code != 0 {
		t.Fatalf("clean --force: code=%d stdout=%q stderr=%q", code, out, errb)
	}
	if _, err := os.Stat(wt); err == nil {
		t.Fatal("worktree dir still exists after clean --force")
	}
	if got := forceBranchList(t, repo, "worktree-feature"); got != "" {
		t.Fatalf("branch should be deleted, branch --list = %q", got)
	}
	if !strings.Contains(out, "removed:") {
		t.Errorf("stdout %q lacks removed:", out)
	}
}

// landFixtureCLIWrite writes and commits a file, with the test identity set in local repo config.
func landFixtureCLIWrite(t *testing.T, dir, file, content, msg string) {
	t.Helper()
	path := filepath.Join(dir, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	landFixtureCLIRun(t, dir, "add", file)
	landFixtureCLIRun(t, dir, "commit", "-q", "-m", msg)
}

func landFixtureCLIRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// landFixtureCLISetup makes a repo plus a "feature" worktree via the CLI create path, with a local git identity.
func landFixtureCLISetup(t *testing.T) (repo string) {
	t.Helper()
	t.Cleanup(worktree.SwapAuditCommand(""))
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo = gitRepoCLI(t)
	t.Chdir(repo)
	code, out, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"create", "feature"}) })
	if code != 0 {
		t.Fatalf("create feature: code=%d stderr=%q", code, errb)
	}
	wt := strings.TrimSpace(out)
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("worktree missing at %s: %v", wt, err)
	}
	return repo
}

// landFixtureCLIWorktreePath resolves the feature worktree via worktree.Root, not a hand-built path.
func landFixtureCLIWorktreePath(t *testing.T, repo string) string {
	t.Helper()
	return filepath.Join(worktree.Root(repo), "feature")
}

func cliHeadOf(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// TestCmdWorktreeLand checks validation, failing gate ejection, and successful lane landing.
func TestCmdWorktreeLand(t *testing.T) {
	repo := landFixtureCLISetup(t)
	wt := landFixtureCLIWorktreePath(t, repo)
	landFixtureCLIWrite(t, wt, "g.txt", "feature only\n", "feature advances")
	for _, args := range [][]string{
		{"land"}, {"land", "does-not-exist"}, {"land", "--no-verify", "--merge", "feature"}, {"land", "--resolve-agent", "gpt5", "feature"},
	} {
		if code, _, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree(args) }); code == 0 {
			t.Errorf("worktree %q: exit 0, want a failure", args)
		}
	}
	t.Run("failing gate ejects without moving main", func(t *testing.T) {
		mainBefore := cliHeadOf(t, repo)
		code, out, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"land", "--verify", "false | cat", "feature"}) })
		if code != exitLaneConflict || !strings.Contains(out, "gate failed:") {
			t.Fatalf("code=%d out=%q, want %d with gate failed", code, out, exitLaneConflict)
		}
		if cliHeadOf(t, repo) != mainBefore {
			t.Fatal("main HEAD moved on failed gate")
		}
	})
	t.Run("passing custom gate lands feature onto main", func(t *testing.T) {
		mainBefore := cliHeadOf(t, repo)
		code, out, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"land", "--verify", "test -f g.txt", "feature"}) })
		if code != 0 || !strings.Contains(out, "landed:  feature") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errb)
		}
		if got, _ := os.ReadFile(filepath.Join(repo, "g.txt")); cliHeadOf(t, repo) == mainBefore || string(got) != "feature only\n" {
			t.Errorf("main HEAD %s (was %s), g.txt %q", cliHeadOf(t, repo), mainBefore, got)
		}
	})
}

func scrubGitEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE",
		"GIT_OBJECT_DIRECTORY", "GIT_PREFIX", "GIT_CEILING_DIRECTORIES",
	} {
		value, ok := os.LookupEnv(key)
		if !ok {
			continue
		}
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
		t.Cleanup(func() {
			if err := os.Setenv(key, value); err != nil {
				t.Errorf("restore %s: %v", key, err)
			}
		})
	}
}

// gitRepoCLI makes a fresh git repo with one commit, env wired so every git invocation has an identity.
func gitRepoCLI(t *testing.T) string {
	t.Helper()
	scrubGitEnv(t)
	return hosttest.Repo(t)
}

// One repo serves the commit verb in order: --list clean then dirty, --dry-run, no message (2), foreign --plan (2).
func TestCmdWorktreeCommitVerb(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := gitRepoCLI(t)
	t.Chdir(repo)
	t.Run("list", func(t *testing.T) { commitVerbList(t, repo) })
	hosttest.WriteRel(t, repo, "a.txt", "one\ntwo\n")
	hosttest.In(t, repo, "add", "a.txt")
	hosttest.In(t, repo, "commit", "-qm", "chore: base")
	hosttest.WriteRel(t, repo, "a.txt", "one\ntwo\nthree\n")
	head := hosttest.In(t, repo, "rev-parse", "HEAD")
	hosttest.WriteRel(t, repo, "2026-11-18-outside.md", "# x\n")
	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		stdout string
		stderr string
	}{
		{"dry run", []string{"commit", "-m", "fix: a", "a.txt", "--dry-run"}, 0, "a.txt  +1 −0", ""},
		{"no message", []string{"commit", "a.txt"}, 2, "", "-m"},
		{"plan outside the plans home", []string{"commit", "-m", "fix: a", "--task", "x", "--plan", "2026-11-18-outside.md", "a.txt"},
			2, "", "not a dated plan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree(tc.args) })
			if code != tc.code || !strings.Contains(out, tc.stdout) || !strings.Contains(errb, tc.stderr) ||
				hosttest.In(t, repo, "rev-parse", "HEAD") != head {
				t.Fatalf("%v: exit %d, out %q, stderr %q; want %d, %q, %q and no commit", tc.args, code, out, errb, tc.code, tc.stdout, tc.stderr)
			}
		})
	}
}

// commitVerbList: a clean repo prints nothing; a dirty file prints one @id<TAB>path row; it leaves a.txt written.
func commitVerbList(t *testing.T, repo string) {
	run := func() (int, string) {
		code, out, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"commit", "--list"}) })
		return code, out
	}
	if code, out := run(); code != 0 || out != "" {
		t.Fatalf("clean: exit %d, out %q", code, out)
	}
	hosttest.WriteRel(t, repo, "a.txt", "one\ntwo\n")
	code, out := run()
	if f := strings.Split(strings.TrimSpace(out), "\t"); code != 0 || len(f) != 2 || f[1] != "a.txt" || !strings.HasPrefix(f[0], "@") {
		t.Fatalf("list: exit %d, out %q", code, out)
	}
}

func TestCmdWorktreeGateRunPrintsObservedJSON(t *testing.T) {
	scrubGitEnv(t)
	goDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(goDir, "go.mod"), []byte("module m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goDir, "a.go"), []byte("package m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"gate", "--run", "--dir", goDir}) })
	if code != 0 || !strings.Contains(out, `"exit": 0`) || !strings.Contains(out, `"failures": []`) {
		t.Fatalf("gate --run: code=%d out=%q stderr=%q", code, out, errb)
	}
}

// A verified lane contract with its plan task ticked records tick and landed, then closes with its hand-back.
func TestRecordCloseTerms(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := gitRepoCLI(t)
	hosttest.WriteRel(t, repo, "a.txt", "one\n")
	hosttest.In(t, repo, "add", "a.txt")
	hosttest.In(t, repo, "commit", "-qm", "chore: base")
	head := hosttest.In(t, repo, "rev-parse", "HEAD")
	hosttest.WriteRel(t, plans.Home(repo), "2026-01-01-x.md", "## Tasks\n- [x] Phase 1.1 — do it (verify: true) ("+head[:7]+")\n")
	saveVerifiedLaneContract(t, plans.Home(repo)+"/2026-01-01-x.md")

	var warn strings.Builder
	recordCloseTerms(onLane("other", plans.Home(repo)), head, &warn)
	recordCloseTerms(forTasks("", plans.Home(repo), plans.Home(repo)+"/2026-01-02-y.md", []string{"Phase 1.1"}), "", &warn)
	if got, _ := contract.Load("d1"); got.State() != contract.StateVerified {
		t.Fatalf("another lane or plan changed the contract: %s", got.State())
	}
	recordCloseTerms(onLane("l1", plans.Home(repo)), head, &warn)
	got, err := contract.Load("d1")
	if err != nil || warn.Len() > 0 || got.State() != contract.StateClosed || len(got.Unmet()) != 0 {
		t.Fatalf("err %v, warn %q, state %s, unmet %v", err, warn.String(), got.State(), got.Unmet())
	}
	for _, r := range got.Records[len(got.Records)-2:] {
		if r.By != contract.ByGo || !strings.HasPrefix(head, r.Evidence) {
			t.Errorf("record %+v, want evidence from %s", r, head)
		}
	}
}

// saveVerifiedLaneContract stores contract d1 on lane l1 for plan's Phase 1.1, verified and holding its hand-back.
func saveVerifiedLaneContract(t *testing.T, plan string) {
	t.Helper()
	c, ps := contract.Open(contract.Scope{Unit: "func x", Kind: contract.KindFunction, Own: []string{"a.txt"},
		PlanTask: "Phase 1.1", Plan: plan, Lane: "l1"},
		contract.Party{Role: contract.RoleOwner, Agent: "pi"}, contract.Limits{Depth: 1, Tokens: 1000, Leaves: 1},
		contract.Facts{Lane: true, PlanTask: true})
	if len(ps) > 0 {
		t.Fatal(ps)
	}
	pass := func(terms ...contract.Term) {
		for _, term := range terms {
			c, _ = c.WithRecord(contract.TermRecord{Term: term, Verdict: contract.VerdictPass, By: contract.ByGo})
		}
	}
	pass(contract.TermLane)
	c, _ = c.Start("d1")
	pass(contract.TermGate, contract.TermTests, contract.TermHandback, contract.TermReport)
	c, err := c.Verify(nil)
	c.Handback = &contract.Result{Status: contract.StatusDone, Tests: contract.TestsExecuted, Method: contract.MethodSolo}
	if err != nil || contract.Save(c) != nil {
		t.Fatal(err)
	}
}
