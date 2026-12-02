package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
		t.Fatalf("branch should be deleted with -D, branch --list = %q", got)
	}
	// summary names the discarded work: branch, uncommitted file, and unmerged commit
	for _, want := range []string{"discarding:", "uncommitted files: 1", "unmerged commits: 1 on worktree-feature"} {
		if !strings.Contains(out+errb, want) {
			t.Errorf("summary %q lacks %q", out+errb, want)
		}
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

// landFlags is the part of the LandRequest that cmdWorktreeLand builds from its flags.
type landFlags struct {
	Name, Target, ResolveAgent, Verify                           string
	Resume, Stage, NoClean, FullVerify, NoVerify, AllowSlowTests bool
}

var errStubLand = errors.New("stub land")

// stubWorktreeLand swaps the land seam for one that records each request and fails; T is Land's unexported outcome.
func stubWorktreeLand[T any](t *testing.T, seam *func(context.Context, *worktree.Repo, worktree.LandRequest) (T, error)) *[]landFlags {
	t.Helper()
	orig := *seam
	t.Cleanup(func() { *seam = orig })
	got := &[]landFlags{}
	*seam = func(_ context.Context, _ *worktree.Repo, r worktree.LandRequest) (T, error) {
		*got = append(*got, landFlags{r.Name, r.Target, r.ResolveAgent, r.Verify,
			r.Resume, r.Stage, r.NoClean, r.FullVerify, r.NoVerify, r.AllowSlowTests})
		var zero T
		return zero, errStubLand
	}
	return got
}

// worktreeLandCase is one `worktree land <args> feature` on the shared fixture; none moves main or the worktree.
type worktreeLandCase struct {
	name   string
	args   []string
	ok     bool
	exit   int      // exact exit code wanted when set; otherwise any nonzero for !ok
	out    []string // stdout must contain each
	notOut []string // stdout must contain none
	stderr string
	stub   bool       // Land is the recording stub
	land   *landFlags // with stub: the one request Land must get (nil: Land must not run)
}

var stubLandFailed = "worktree land: " + errStubLand.Error()

var worktreeLandCases = []worktreeLandCase{
	{name: "the retired --merge flag is an unknown flag", args: []string{"--no-verify", "--merge"}, exit: 2, stderr: "merge", stub: true},
	{name: "unknown resolve-agent value", args: []string{"--resolve-agent", "gpt5"}, stderr: "unknown", stub: true},
	{name: "dry-run resume needs an operation", args: []string{"--dry-run", "--resume"}, exit: 1,
		notOut: []string{"clean"}, stderr: "no in-progress --resolve-agent operation", stub: true},
	{name: "no-verify stages a plain land", args: []string{"--no-verify"}, exit: 1, stderr: stubLandFailed, stub: true,
		land: &landFlags{Name: "feature", Stage: true, NoVerify: true}},
	{name: "no-clean and resolve-agent reach the land", args: []string{"--no-verify", "--no-clean", "--resolve-agent", "claude"},
		exit: 1, stderr: stubLandFailed, stub: true,
		land: &landFlags{Name: "feature", ResolveAgent: "claude", Stage: true, NoClean: true, NoVerify: true}},
	{name: "gate and target flags reach the land", stub: true, exit: 1, stderr: stubLandFailed,
		args: []string{"--verify", "true", "--full-verify", "--allow-slow-tests", "--target", "main"},
		land: &landFlags{Name: "feature", Target: "main", Verify: "true", Stage: true, FullVerify: true, AllowSlowTests: true}},
	{name: "resume reattaches instead of staging", args: []string{"--resume"}, exit: 1, stderr: stubLandFailed, stub: true,
		land: &landFlags{Name: "feature", Resume: true}},
	{name: "dry-run shows the clean plan", args: []string{"--dry-run"}, ok: true, out: []string{"clean"}},
	{name: "pipefail fails a failing first stage", args: []string{"--verify", "false | cat"},
		notOut: []string{"landed"}, stderr: "verify failed"},
	{name: "no detectable gate refuses", notOut: []string{"integrated", "landed"}, stderr: "no verification gate found"},
	{name: "target mismatch plans against the checked-out branch", args: []string{"--dry-run", "--target", "some-other-branch"},
		ok: true, out: []string{"target: main", "clean"}, notOut: []string{"target-mismatch"},
		stderr: `requested target was "some-other-branch"; using "main"`},
}

// Flag cases hit a stubbed Land and the read-only real cases share one fixture; one real land runs last as the smoke.
func TestCmdWorktreeLand(t *testing.T) {
	repo := landFixtureCLISetup(t)
	wt := landFixtureCLIWorktreePath(t, repo)
	landFixtureCLIWrite(t, wt, "g.txt", "feature only\n", "feature advances")
	for _, args := range [][]string{{"land"}, {"land", "does-not-exist"}} { // neither names an existing worktree
		if code, _, _ := hosttest.CaptureOutput(t, func() int { return cmdWorktree(args) }); code == 0 {
			t.Errorf("worktree %q: exit 0, want a failure", args)
		}
	}
	for _, tc := range worktreeLandCases {
		t.Run(tc.name, func(t *testing.T) { runWorktreeLandCase(t, tc, repo, wt) })
	}
	t.Run("an explicit gate runs inside the worktree, then main lands it and the branch stays", func(t *testing.T) {
		mainBefore := cliHeadOf(t, repo)
		args := []string{"land", "--verify", `test -f g.txt && [ "$(pwd -P)" = "` + wt + `" ]`, "feature"}
		code, out, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree(args) })
		if code != 0 {
			t.Fatalf("worktree %q: code=%d stdout=%q stderr=%q", args, code, out, errb)
		}
		requireStdout(t, out, []string{"verify: passed (flag)", "landed feature: 1 files committed", "branch worktree-feature kept"}, nil)
		if got, _ := os.ReadFile(filepath.Join(repo, "g.txt")); cliHeadOf(t, repo) == mainBefore || string(got) != "feature only\n" {
			t.Errorf("main HEAD %s (was %s), g.txt %q: want main moved to the lane's g.txt", cliHeadOf(t, repo), mainBefore, got)
		}
		if _, err := os.Stat(wt); err == nil {
			t.Error("worktree still on disk after the land")
		}
	})
}

func runWorktreeLandCase(t *testing.T, tc worktreeLandCase, repo, wt string) {
	var got *[]landFlags
	if tc.stub {
		got = stubWorktreeLand(t, &worktreeLand)
	}
	mainBefore := cliHeadOf(t, repo)
	args := append(append([]string{"land"}, tc.args...), "feature")
	code, out, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree(args) })
	if (code == 0) != tc.ok || (tc.exit != 0 && code != tc.exit) || !strings.Contains(errb, tc.stderr) {
		t.Fatalf("worktree %q: code=%d stdout=%q stderr=%q, want ok=%v naming %q", args, code, out, errb, tc.ok, tc.stderr)
	}
	requireStdout(t, out, tc.out, tc.notOut)
	if got != nil {
		requireLandRequests(t, *got, tc.land)
	}
	if head := cliHeadOf(t, repo); head != mainBefore {
		t.Errorf("main HEAD = %s, want unchanged %s", head, mainBefore)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Errorf("worktree must stay on disk: %v", err)
	}
}

// requireLandRequests wants exactly one stubbed Land call carrying want, or none when want is nil.
func requireLandRequests(t *testing.T, got []landFlags, want *landFlags) {
	t.Helper()
	var wants []landFlags
	if want != nil {
		wants = []landFlags{*want}
	}
	if !slices.Equal(got, wants) {
		t.Errorf("Land requests = %+v, want %+v", got, wants)
	}
}

func requireStdout(t *testing.T, out string, wants, unwanteds []string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("stdout = %q, want %q", out, want)
		}
	}
	for _, unwanted := range unwanteds {
		if strings.Contains(out, unwanted) {
			t.Errorf("stdout = %q, must not contain %q", out, unwanted)
		}
	}
}

// Both resume refusals leave main untouched and use distinct worktree names, so they share one fixture.
func TestCmdWorktreeLandResumeRefusals(t *testing.T) {
	repo := landFixtureCLISetup(t)
	mainBefore := cliHeadOf(t, repo)
	r, err := worktree.ResolveRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	// operationPath hashes the full path, so the same basename under another parent cannot match.
	otherRepoWithSameBasename := filepath.Join(r.Main, "..", "other-"+filepath.Base(r.Main), filepath.Base(r.Main))
	for _, tc := range []struct{ name, opRepo, wt, want string }{
		{"WrongRepoOperationFails", otherRepoWithSameBasename, "feature", "no in-progress"}, // saved for another repo
		{"MissingWorktreeFails", r.Main, "ghost", "not found"},                              // fails before polling or changing main
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := &worktree.Operation{Repo: tc.opRepo, Worktree: tc.wt, Phase: "resolving", Agent: "claude",
				StartedAt: time.Now(), Deadline: time.Now().Add(10 * time.Minute)}
			if err := worktree.SaveOperation(op); err != nil {
				t.Fatal(err)
			}
			code, _, errb := hosttest.CaptureOutput(t, func() int {
				return cmdWorktree([]string{"land", "--resume", tc.wt})
			})
			if code == 0 || !strings.Contains(errb, tc.want) {
				t.Fatalf("resume %s: code=%d stderr=%q, want non-zero naming %q", tc.wt, code, errb, tc.want)
			}
			if cliHeadOf(t, repo) != mainBefore {
				t.Fatal("main HEAD changed despite the refusal")
			}
		})
	}
}

// A target moved, or renamed at the same OID, during resolution no longer stops resume: it replans to the verify gate.
func TestCmdWorktreeLandResumePastChangedTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		moves  bool // the change moves the target's OID
		change func(t *testing.T, repo string)
	}{
		{"TargetMovedSinceResolutionStarted", true, func(t *testing.T, repo string) {
			landFixtureCLIWrite(t, repo, "unrelated.txt", "main moved on\n", "main advances during resolution")
		}},
		{"TargetBranchChangedAtSameOID", false, func(t *testing.T, repo string) {
			landFixtureCLIRun(t, repo, "checkout", "-b", "renamed-main")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := landFixtureCLISetup(t)
			plan := resolvedLandOperationFixture(t, repo, "op-"+tc.name)
			tc.change(t, repo)
			head := cliHeadOf(t, repo)
			if (head != plan.TargetOID) != tc.moves {
				t.Fatalf("fixture invariant broken: target OID moved = %v, want %v", head != plan.TargetOID, tc.moves)
			}
			code, _, errb := hosttest.CaptureOutput(t, func() int { return cmdWorktree([]string{"land", "--resume", "feature"}) })
			if code == 0 {
				t.Fatalf("want non-zero exit at the verify gate (no --verify given), stderr=%q", errb)
			}
			if strings.Contains(errb, "moved") || !strings.Contains(errb, "no verification gate") {
				t.Fatalf("stderr = %q, want resume past the changed target, stopped at the verify gate", errb)
			}
			if cliHeadOf(t, repo) != head {
				t.Fatal("main HEAD changed before the verify gate passed")
			}
		})
	}
}

func resolvedLandOperationFixture(t *testing.T, repo, id string) *worktree.LandPlan {
	t.Helper()
	wt := landFixtureCLIWorktreePath(t, repo)
	// Divergent edits predict exactly the conflict the simulated agent resolves below.
	landFixtureCLIWrite(t, wt, "f.txt", "feature line\n", "feature edits f")
	landFixtureCLIWrite(t, repo, "f.txt", "main line\n", "main edits f")
	r, err := worktree.ResolveRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := worktree.Preflight(context.Background(), r, "feature", "")
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if len(plan.Issues) != 1 || plan.Issues[0].Code != worktree.IssueConflict {
		t.Fatalf("Issues = %v, want exactly one conflict", plan.Issues)
	}
	// Record both pinned OIDs as ancestors, satisfying CheckResolution's contract.
	landFixtureCLIWrite(t, wt, "f.txt", "resolved\n", "agent resolves f")
	landFixtureCLIRun(t, wt, "merge", "--no-edit", "-s", "ours", plan.TargetOID)
	op := &worktree.Operation{
		ID:                id,
		Repo:              r.Main,
		Worktree:          "feature",
		TargetRef:         plan.TargetRef,
		TargetOID:         plan.TargetOID,
		OriginalSourceOID: plan.SourceOID,
		ConflictPaths:     []string{"f.txt"},
		Phase:             "resolving",
		StartedAt:         time.Now(),
		Deadline:          time.Now().Add(10 * time.Minute),
		Agent:             "claude",
		AgentExitOK:       true,
	}
	if err := worktree.SaveOperation(op); err != nil {
		t.Fatal(err)
	}
	return plan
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
