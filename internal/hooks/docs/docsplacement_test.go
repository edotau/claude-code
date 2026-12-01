package docs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/dev/worktree/worktreetest"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// placementRepo makes a temp git repo with one tracked root doc, so the gate has real git state.
func placementRepo(t *testing.T) string {
	t.Helper()
	dir, _ := filepath.EvalSymlinks(hosttest.Repo(t))
	if err := os.WriteFile(filepath.Join(dir, "ARCHITECTURE.md"), []byte("# arch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "ARCHITECTURE.md"}, {"commit", "-q", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	return dir
}

func placementPayload(t *testing.T, tool, path string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"tool_name": tool, "tool_input": map[string]string{"file_path": path}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDocsPlacementFirstDenial(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	plans := filepath.Join(cfg, "plans")
	if err := os.MkdirAll(plans, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", plans, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	for _, c := range []struct {
		name string
		hook func(*core.Input, io.Writer) int
		want string
		not  string
	}{
		{"placement", placeFiles, "docs-placement: BLOCKED", "plan-template: BLOCKED"},
		{"gate", Gate, "plan-template: BLOCKED", "docs-placement: BLOCKED"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stderr bytes.Buffer
			payload := writePayload(t, "Write", cfg, filepath.Join(plans, "draft.md"), "freeform")
			if code := c.hook(core.ParseInput(strings.NewReader(payload)), &stderr); code != core.ExitBlock {
				t.Fatalf("code = %d, want ExitBlock; stderr=%s", code, &stderr)
			}
			if !strings.HasPrefix(stderr.String(), c.want) || strings.Contains(stderr.String(), c.not) {
				t.Errorf("want only %s denial, got %s", c.want, &stderr)
			}
		})
	}
}

func TestDocsPlacementPatchArgumentKeys(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("docs/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"patchText", "patch", "input", "command"} {
		for _, directive := range []string{"*** Add File: ", "*** Update File: ", "*** Move to: "} {
			for _, path := range []string{"STRAY.md", "docs/STRAY.md"} {
				t.Run(key+"/"+directive+path, func(t *testing.T) {
					input := map[string]any{"patch": 42, "input": "not a patch", "command": "not a patch"}
					input[key] = "*** Begin Patch\n" + directive + path + "\n+hi\n*** End Patch"
					raw, err := json.Marshal(map[string]any{"tool_name": "apply_patch", "cwd": repo, "tool_input": input})
					if err != nil {
						t.Fatal(err)
					}
					var stderr bytes.Buffer
					if code := placeFiles(core.ParseInput(bytes.NewReader(raw)), &stderr); code != core.ExitBlock {
						t.Fatalf("code = %d, want block: %s", code, &stderr)
					}
					if !strings.Contains(stderr.String(), "docs-placement: BLOCKED") {
						t.Fatalf("missing block message: %s", &stderr)
					}
				})
			}
		}
	}
}

func TestDocsPlacementGate(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := placementRepo(t)
	notes := os.WriteFile(filepath.Join(repo, "NOTES.md"), []byte("owner notes\n"), 0o644) // an existing untracked root doc
	if err := errors.Join(os.MkdirAll(filepath.Join(repo, ".claude", "docs"), 0o755), notes); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		tool  string
		path  string
		block bool
	}{
		{"new plan at repo root", "Write", filepath.Join(repo, "IMPLEMENTATION_PLAN.md"), true},
		{"handoff at repo root", "Write", filepath.Join(repo, "HANDOFF.md"), true},
		{"markdown ext variant", "Write", filepath.Join(repo, "notes.markdown"), true},
		{"edit of untracked root doc", "Edit", filepath.Join(repo, "SCRATCH.md"), true},
		{"edit of existing untracked root doc", "Edit", filepath.Join(repo, "NOTES.md"), false},
		{"rewrite of existing untracked root doc", "Write", filepath.Join(repo, "NOTES.md"), false},
		{"claude local memory", "Write", filepath.Join(repo, "CLAUDE.local.md"), false},
		{"codex override", "Write", filepath.Join(repo, "AGENTS.override.md"), false},
		{"anchor .markdown ext", "Write", filepath.Join(repo, "README.markdown"), false},
		{"anchor-prefixed name", "Write", filepath.Join(repo, "README.old.md"), true},
		{"root anchor", "Write", filepath.Join(repo, "README.md"), false},
		{"cross-tool render", "Write", filepath.Join(repo, "AGENTS.md"), false},
		{"tracked repo doc", "Edit", filepath.Join(repo, "ARCHITECTURE.md"), false},
		{"repo subdir", "Write", filepath.Join(repo, "docs", "design.md"), false},
		{"inside .claude/docs", "Write", filepath.Join(repo, ".claude", "docs", "plans", "x.md"), false},
		{"non-markdown at root", "Write", filepath.Join(repo, "main.go"), false},
		{"other tool", "Bash", filepath.Join(repo, "X.md"), false},
		{"outside any repo", "Write", filepath.Join(t.TempDir(), "X.md"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := placeFiles(core.ParseInput(strings.NewReader(placementPayload(t, c.tool, c.path))), &stderr)
			want := core.ExitProceed
			if c.block {
				want = core.ExitBlock
			}
			if code != want {
				t.Fatalf("code = %d, want %d (stderr: %s)", code, want, stderr.String())
			}
			if c.block && !strings.Contains(stderr.String(), "docs-placement: BLOCKED") {
				t.Errorf("block message missing the gate name: %s", stderr.String())
			}
		})
	}
}

// TestDocsPlacementNamesCanonicalPaths: a block must tell the model exactly where to write instead.
func TestDocsPlacementNamesCanonicalPaths(t *testing.T) {
	global := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", global)
	repo := placementRepo(t)

	var stderr bytes.Buffer
	if code := placeFiles(core.ParseInput(strings.NewReader(placementPayload(t, "Write", filepath.Join(repo, "NOTES.md")))), &stderr); code != core.ExitBlock {
		t.Fatalf("code = %d, want block", code)
	}
	for _, want := range []string{
		filepath.Join(global, "plans"),
		"handoffs in ",
		"reports in ",
		"`touch <file> && git add -N <file>`",
		"rules/harness/documentation.md",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("block message missing %q:\n%s", want, stderr.String())
		}
	}
	if strings.Contains(stderr.String(), "HOOK_SKIP") {
		t.Errorf("block message names the removed hook skip:\n%s", stderr.String())
	}
}

// TestDocsPlacementThroughSymlink: a symlinked root doc blocks like the physical one; a subdir under that name passes.
func TestDocsPlacementThroughSymlink(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := placementRepo(t)
	link := filepath.Join(t.TempDir(), "linked-repo")
	if err := os.Symlink(repo, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name  string
		path  string
		block bool
	}{
		{"root doc through the link", filepath.Join(link, "HANDOFF.md"), true},
		{"root anchor through the link", filepath.Join(link, "README.md"), false},
		{"subdir through the link", filepath.Join(link, "docs", "design.md"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := placeFiles(core.ParseInput(strings.NewReader(placementPayload(t, "Write", c.path))), &stderr)
			want := core.ExitProceed
			if c.block {
				want = core.ExitBlock
			}
			if code != want {
				t.Fatalf("code = %d, want %d (stderr: %s)", code, want, stderr.String())
			}
		})
	}
}

// isTracked passes the basename as a PATHSPEC: a glob-shaped name would match another tracked file and pass the write.
func TestDocsPlacementGlobShapedNameStillBlocks(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := placementRepo(t)

	var stderr bytes.Buffer
	if code := placeFiles(core.ParseInput(strings.NewReader(placementPayload(t, "Write", filepath.Join(repo, "*.md")))), &stderr); code != core.ExitBlock {
		t.Fatalf("code = %d, want block for a glob-shaped root doc (stderr: %s)", code, stderr.String())
	}
}

// ignoredDocsRepo is placementRepo plus a gitignored docs/ — writes there land, then vanish on a fresh clone.
func ignoredDocsRepo(t *testing.T) string {
	t.Helper()
	dir := placementRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("docs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", ".gitignore"}, {"commit", "-q", "-m", "ignore docs"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	return dir
}

// TestDocsPlacementIgnoredDocsDir: <repo>/docs is gated only where git REFUSES to keep the page.
func TestDocsPlacementIgnoredDocsDir(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	ignored := ignoredDocsRepo(t)
	owned := placementRepo(t)
	if err := os.MkdirAll(filepath.Join(owned, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	// A force-added page inside the ignored dir IS the repo's own doc — tracked wins over ignored.
	if err := os.WriteFile(filepath.Join(ignored, "docs", "kept.md"), []byte("# kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "-f", "docs/kept.md"}, {"commit", "-q", "-m", "keep"}} {
		if out, err := exec.Command("git", append([]string{"-C", ignored}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}

	for _, c := range []struct {
		name  string
		path  string
		block bool
	}{
		{"handoff in an ignored docs dir", filepath.Join(ignored, "docs", "handoff-x.md"), true},
		{"report nested under it", filepath.Join(ignored, "docs", "reports", "y.md"), true},
		{"force-added page there", filepath.Join(ignored, "docs", "kept.md"), false},
		{"root anchor still exempt", filepath.Join(ignored, "README.md"), false},
		{"root anchor name inside it", filepath.Join(ignored, "docs", "README.md"), true},
		{"non-docs subdir", filepath.Join(ignored, "src", "notes.md"), false},
		{"docs dir the repo owns", filepath.Join(owned, "docs", "design.md"), false},
		{"nested page the repo owns", filepath.Join(owned, "docs", "adr", "0001.md"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := placeFiles(core.ParseInput(strings.NewReader(placementPayload(t, "Write", c.path))), &stderr)
			want := core.ExitProceed
			if c.block {
				want = core.ExitBlock
			}
			if code != want {
				t.Fatalf("code = %d, want %d (stderr: %s)", code, want, stderr.String())
			}
		})
	}
}

// TestDocsPlacementExcludedLocalDoc: an existing git-excluded file is editable; a new excluded name still blocks.
func TestDocsPlacementExcludedLocalDoc(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := ignoredDocsRepo(t)
	exclude := "DESIGN.md\nNOTES.md\n"
	if err := os.WriteFile(filepath.Join(repo, ".git", "info", "exclude"), []byte(exclude), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"DESIGN.md", "docs/local.md"} {
		if err := os.WriteFile(filepath.Join(repo, f), []byte("# local\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		path string
		want int
	}{
		{"DESIGN.md", core.ExitProceed}, {"docs/local.md", core.ExitProceed}, {"NOTES.md", core.ExitBlock}, {"docs/new.md", core.ExitBlock},
	} {
		var stderr bytes.Buffer
		code := placeFiles(core.ParseInput(strings.NewReader(placementPayload(t, "Edit", filepath.Join(repo, c.path)))), &stderr)
		if code != c.want {
			t.Errorf("%s: code = %d, want %d (stderr: %s)", c.path, code, c.want, stderr.String())
		}
	}
}

// TestDocsPlacementHarnessDocsTreeExempt: only docs/images, templates and reference pass; templates-evil still blocks.
func TestDocsPlacementHarnessDocsTreeExempt(t *testing.T) {
	harness := ignoredDocsRepo(t)
	t.Setenv("CLAUDE_CONFIG_DIR", harness)

	for name, want := range map[string]int{
		"knowledge/topic.md": core.ExitBlock, "knowledge/repo/x.md": core.ExitBlock, "images/n.md": core.ExitProceed,
		"templates/README.md": core.ExitProceed, "templates/examples/memory/index.md": core.ExitProceed,
		"reference/hook-details.md": core.ExitProceed, "reference-evil/x.md": core.ExitBlock,
		"handoffs/HANDOFF.md": core.ExitBlock, "reports/repo/y.md": core.ExitBlock, "plans/2026-09-09-x.md": core.ExitBlock,
		"other/x.md": core.ExitBlock, "templates-evil/x.md": core.ExitBlock,
	} {
		var stderr bytes.Buffer
		p := filepath.Join(harness, "docs", filepath.FromSlash(name))
		if code := placeFiles(core.ParseInput(strings.NewReader(placementPayload(t, "Write", p))), &stderr); code != want {
			t.Errorf("%s: code = %d, want %d (stderr: %s)", name, code, want, stderr.String())
		}
	}
}

// TestDocsPlacementGitFileRoot: a linked worktree's `.git` FILE must resolve its root; an unreadable repo fails open.
func TestDocsPlacementGitFileRoot(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := placementRepo(t)
	wt := filepath.Join(filepath.Dir(repo), "linked")
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-q", wt).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v (%s)", err, out)
	}
	bogus, _ := filepath.EvalSymlinks(t.TempDir())
	if err := os.WriteFile(filepath.Join(bogus, ".git"), []byte("gitdir: /nonexistent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		path string
		want int
	}{
		{"root doc in a linked worktree", filepath.Join(wt, "HANDOFF.md"), core.ExitBlock},
		{"tracked doc in a linked worktree", filepath.Join(wt, "ARCHITECTURE.md"), core.ExitProceed},
		{"root doc under an invalid .git file", filepath.Join(bogus, "HANDOFF.md"), core.ExitProceed},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stderr bytes.Buffer
			if code := placeFiles(core.ParseInput(strings.NewReader(placementPayload(t, "Write", c.path))), &stderr); code != c.want {
				t.Fatalf("code = %d, want %d (stderr: %s)", code, c.want, stderr.String())
			}
		})
	}
}

// TestDocsPlacementPlanHomeUnderMemoryRepo: a root .md in memory/<repo> names the harness plans dir.
func TestDocsPlacementPlanHomeUnderMemoryRepo(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	cfg, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	repo := filepath.Join(cfg, "memory", "claude-code")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}

	var stderr bytes.Buffer
	in := core.ParseInput(strings.NewReader(placementPayload(t, "Write", filepath.Join(repo, "NOTES.md"))))
	if code := placeFiles(in, &stderr); code != core.ExitBlock {
		t.Fatalf("code = %d, want block", code)
	}
	if want := "Plans belong in " + plans.Home(cfg) + ","; !strings.Contains(stderr.String(), want) {
		t.Errorf("plan line missing %q:\n%s", want, stderr.String())
	}
	if want := "handoffs in " + filepath.Join(cfg, "memory", "handoffs", "YYYY-MM-DD-<topic>.md") + ";"; !strings.Contains(stderr.String(), want) {
		t.Errorf("handoff line must name the store-level handoffs dir; missing %q:\n%s", want, stderr.String())
	}
	for _, sub := range []string{"handoffs", "reports"} {
		var e bytes.Buffer
		in := core.ParseInput(strings.NewReader(placementPayload(t, "Write", filepath.Join(repo, sub, "2026-11-07-x.md"))))
		if code := placeFiles(in, &e); code != core.ExitProceed {
			t.Errorf("%s inside the store = %d, want proceed (%s)", sub, code, e.String())
		}
	}
	store := filepath.Join(cfg, "memory")
	if out, err := exec.Command("git", "-C", store, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	link := filepath.Join(cfg, "projects", "-x", "memory")
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Symlink(store, link)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, dir := range []string{store, link} {
		var e bytes.Buffer
		in := core.ParseInput(strings.NewReader(placementPayload(t, "Write", filepath.Join(dir, "a-new-note.md"))))
		if code := placeFiles(in, &e); code != core.ExitProceed {
			t.Errorf("note at store root via %s = %d, want proceed (%s)", dir, code, e.String())
		}
	}
}

// TestMain stubs the live-process scan so no docs test reads the real machine.
func TestMain(m *testing.M) {
	cleanup := hosttest.Setup()
	scan := worktree.ProcessScan
	worktreetest.StubProcessScanForTest(scan.In, scan.Up, scan.Procs, scan.Agents)
	code := m.Run()
	if tickTmpl.dir != "" {
		_ = os.RemoveAll(tickTmpl.dir)
	}
	hosttest.Cleanup()
	cleanup()
	os.Exit(code)
}

func TestDocsPlacementBlocksShellWrites(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := placementRepo(t)
	for _, c := range []struct {
		cmd  string
		code int
	}{
		{"cat > NOTES.md <<'EOF'\nhi\nEOF", core.ExitBlock},
		{"echo hi > NOTES.md", core.ExitBlock},
		{"sed -i s/a/b/ TODO.md", core.ExitBlock},
		{"echo hi > README.md", core.ExitProceed},
		{"cat NOTES.md > /tmp/out.txt", core.ExitProceed},
	} {
		b, _ := json.Marshal(map[string]any{"tool_name": "Bash", "cwd": repo, "tool_input": map[string]string{"command": c.cmd}})
		var stderr bytes.Buffer
		if got := placeFiles(core.ParseInput(bytes.NewReader(b)), &stderr); got != c.code {
			t.Errorf("%q: code %d, want %d (%s)", c.cmd, got, c.code, &stderr)
		}
	}
}

// A first plan-named root write is rewritten to the plans home; a non-plan root markdown is redirected to reports.
func TestDocsPlacementYieldsToPlanRewrite(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := placementRepo(t)
	for name, rewrite := range map[string]bool{"my-plan.md": true, "notes.md": false} {
		b, _ := json.Marshal(map[string]any{"tool_name": "Write", "cwd": repo,
			"tool_input": map[string]string{"file_path": filepath.Join(repo, name), "content": "x"}})
		r := Placement(core.ParseInput(bytes.NewReader(b)))
		if got, _ := r.UpdatedInput["file_path"].(string); r.Decision == core.Block || strings.HasPrefix(got, plans.Home(planRepoRoot(repo))) != rewrite ||
			got == "" {
			t.Errorf("%s: result = %+v, want a redirect, into the plans home = %v", name, r, rewrite)
		}
	}
}

// A first plan-named Write at the harness root is rewritten to the harness plans home whatever repo cwd is in.
func TestDocsPlacementHarnessPlanFromOtherRepo(t *testing.T) {
	harness, other := placementRepo(t), placementRepo(t)
	t.Setenv("CLAUDE_CONFIG_DIR", harness)
	b, _ := json.Marshal(map[string]any{"tool_name": "Write", "cwd": other,
		"tool_input": map[string]string{"file_path": filepath.Join(harness, "my-plan.md"), "content": "x"}})
	r := Placement(core.ParseInput(bytes.NewReader(b)))
	want := filepath.Join(plans.Home(harness), time.Now().Format("2006-01-02")+"-my-plan.md")
	if r.Decision == core.Block || r.UpdatedInput == nil || r.UpdatedInput["file_path"] != want {
		t.Fatalf("result = %+v, want a rewrite to %s", r, want)
	}
}

// A block whose name picks a kind (plan, report, handoff) names the one free dated path instead of three templates.
func TestDocsPlacementNamesExactDest(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	repo := placementRepo(t)
	day := time.Now().Format("2006-01-02")
	planHome := plans.Home(planRepoRoot(repo))
	if err := errors.Join(os.MkdirAll(planHome, 0o700), os.WriteFile(filepath.Join(planHome, day+"-taken-plan.md"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	patch := func(key, path string) map[string]any {
		return map[string]any{key: "*** Begin Patch\n*** Add File: " + path + "\n+hi\n*** End Patch"}
	}
	for _, c := range []struct {
		name, tool string
		input      map[string]any
		want       string
	}{
		{"bash plan", "Bash", map[string]any{"command": "echo x > migration-plan.md"}, filepath.Join(planHome, day+"-migration-plan.md")},
		{"codex patch plan", "apply_patch", patch("command", "rollout-plan.md"), filepath.Join(planHome, day+"-rollout-plan.md")},
		{"taken plan name", "Bash", map[string]any{"command": "echo x > taken-plan.md"}, filepath.Join(planHome, day+"-taken-plan-2.md")},
		{"report", "Write", map[string]any{"file_path": filepath.Join(repo, "audit-report.md")}, paths.MemorySub("reports", day+"-audit-report.md")},
		{"findings", "Bash", map[string]any{"command": "echo x | tee review-findings.md"}, paths.MemorySub("reports", day+"-review-findings.md")},
		{"handoff", "apply_patch", patch("patchText", "session-handoff.md"), paths.MemorySub("handoffs", day+"-session-handoff.md")},
		{"no kind word", "Write", map[string]any{"file_path": filepath.Join(repo, "NOTES.md")}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel() // each case forks git three times, so the cases overlap
			b, _ := json.Marshal(map[string]any{"tool_name": c.tool, "cwd": repo, "tool_input": c.input})
			var stderr bytes.Buffer
			if code := placeFiles(core.ParseInput(bytes.NewReader(b)), &stderr); code != core.ExitBlock {
				t.Fatalf("code = %d, want block (%s)", code, &stderr)
			}
			exact, generic := strings.Contains(stderr.String(), "Re-issue the write to "+c.want+"."), strings.Contains(stderr.String(), "Plans belong in ")
			if c.want != "" && (!exact || generic) || c.want == "" && !generic {
				t.Errorf("want exact dest %q (generic homes only when empty), got:\n%s", c.want, &stderr)
			}
		})
	}
}

func TestDocsPlacementFeedbackRedirect(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	cfg, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	store := filepath.Join(cfg, "memory")
	link := filepath.Join(cfg, "projects", "-x", "memory")
	if err := errors.Join(os.MkdirAll(filepath.Join(store, "feedback"), 0o755), os.MkdirAll(filepath.Dir(link), 0o755), os.Symlink(store, link)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, c := range []struct{ tool, path, want string }{
		{"Write", filepath.Join(store, "feedback-x.md"), filepath.Join(store, "feedback", "feedback-x.md")},
		{"Write", filepath.Join(link, "feedback-y.md"), filepath.Join(store, "feedback", "feedback-y.md")},
		{"Read", filepath.Join(store, "feedback-r.md"), filepath.Join(store, "feedback", "feedback-r.md")},
		{"Edit", filepath.Join(store, "feedback", "feedback-z.md"), ""},
		{"Write", filepath.Join(store, "progress.md"), ""},
	} {
		r := Placement(core.ParseInput(strings.NewReader(placementPayload(t, c.tool, c.path))))
		got, _ := r.UpdatedInput["file_path"].(string)
		if got != c.want || r.Decision == core.Block {
			t.Errorf("%s %s: updated %q block=%v, want %q", c.tool, c.path, got, r.Decision == core.Block, c.want)
		}
	}
}

func TestStoreNameRedirect(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	store := paths.MemoryStoreDir()
	if err := os.MkdirAll(filepath.Join(store, "reports"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "reports", "old.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	day := time.Now().Format("2006-01-02")
	if err := os.WriteFile(filepath.Join(store, "reports", day+"-dup.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, path, want string }{
		{"dated destination exists", "reports/dup.md", "reports/" + day + "-dup-2.md"},
		{"undated new report", "reports/foo.md", "reports/" + day + "-foo.md"},
		{"key prefix stripped", "handoffs/claude-code--2026-11-16-x.md", "handoffs/2026-11-16-x.md"},
		{"compact date", "worktrees/20261116-x.md", "worktrees/2026-11-16-x.md"},
		{"already dated", "reports/2026-11-16-x.md", ""},
		{"existing undated file", "reports/old.md", ""},
		{"knowledge untouched", "knowledge/foo.md", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := Placement(core.ParseInput(strings.NewReader(placementPayload(t, "Write", filepath.Join(store, c.path)))))
			got := ""
			if r.UpdatedInput != nil {
				got, _ = r.UpdatedInput["file_path"].(string)
				got, _ = filepath.Rel(store, got)
			}
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func BenchmarkPlacementWrite(b *testing.B) {
	cfg := b.TempDir()
	b.Setenv("CLAUDE_CONFIG_DIR", cfg)
	repo := b.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		b.Fatalf("git init: %v (%s)", err, out)
	}
	for name, path := range map[string]string{
		"anchor":  filepath.Join(repo, "README.md"),
		"subdir":  filepath.Join(repo, "pkg", "a.md"),
		"blocked": filepath.Join(repo, "NOTES.md"),
		"report":  filepath.Join(repo, "REPORT-findings.md"),
	} {
		payload := fmt.Sprintf(`{"tool_name":"Write","cwd":%q,"tool_input":{"file_path":%q}}`, repo, path)
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				Placement(core.ParseInput(strings.NewReader(payload)))
				placeFiles(core.ParseInput(strings.NewReader(payload)), io.Discard)
			}
		})
	}
}

func planAgentTestHome(t *testing.T) (string, error) {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("HOME", cfg)
	t.Setenv("USERPROFILE", cfg)
	t.Chdir(cfg)
	home := filepath.Join(cfg, "plans")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	return cfg, os.Symlink(t.TempDir(), filepath.Join(home, "escape"))
}

func planAgentInput(tool, path string) map[string]string {
	switch tool {
	case "apply_patch":
		return map[string]string{"patchText": "*** Begin Patch\n" + path + "\n*** End Patch"}
	case "Bash":
		return map[string]string{"command": path}
	}
	return map[string]string{"file_path": path}
}

func TestPlacementPlanAgentWritesOnlyPlans(t *testing.T) {
	cfg, linkErr := planAgentTestHome(t)
	home := filepath.Join(cfg, "plans")
	cases := []struct {
		name, agent, tool, path, cwd, host string
		block                              bool
	}{
		{"plan to plans home", "Plan", "Write", home + "/x.txt", "", "", false},
		{"plan to repo subdir of plans", "Plan", "Write", home + "/repo/x.txt", "", "", false},
		{"plan to source file", "Plan", "Write", cfg + "/internal/foo.go", "", "", true},
		{"plan dotdot escape", "Plan", "Write", home + "/../internal/foo.go", "", "", true},
		{"plan to a sibling dir", "Plan", "Write", cfg + "/plans-x/a.txt", "", "", true},
		{"main session to source file", "", "Write", cfg + "/internal/foo.go", "", "", false},
		{"other agent to source file", "claude", "Write", cfg + "/internal/foo.go", "", "", false},
		{"edit plan", "Plan", "Edit", home + "/x.txt", "", "", false},
		{"edit source", "Plan", "Edit", cfg + "/x.go", "", "", true},
		{"multiedit source", "Plan", "MultiEdit", cfg + "/x.go", "", "", true},
		{"create source", "Plan", "create", cfg + "/x.go", "", "", true},
		{"tilde plan", "Plan", "Edit", "~/plans/x.txt", cfg, "", false},
		{"relative plan", "Plan", "Edit", "plans/x.txt", cfg, "", false},
		{"relative without cwd", "Plan", "Edit", "plans/x.txt", "", "", true},
		{"symlink escape", "Plan", "Edit", home + "/escape/x.txt", "", "", true},
		{"opencode patch plan", "Plan", "apply_patch", "*** Add File: plans/x.txt", cfg, "opencode", false},
		{"codex patch plan", "Plan", "apply_patch", "*** Update File: plans/x.txt", cfg, "codex", false},
		{"mixed patch", "Plan", "apply_patch", "*** Add File: plans/x.txt\n*** Add File: x.go", cfg, "opencode", true},
		{"patch delete", "Plan", "apply_patch", "*** Delete File: x.go", cfg, "codex", true},
		{"patch move", "Plan", "apply_patch", "*** Update File: plans/x.txt\n*** Move to: x.go", cfg, "opencode", true},
		{"bash write", "Plan", "Bash", "echo x > x.go", cfg, "", true},
		{"bash read", "Plan", "Bash", "git log -1", cfg, "", false},
		{"bash literal var plan", "Plan", "Bash", "P=" + home + "/x.md; sed -i s/a/b/ $P", cfg, "", false},
		{"bash literal var source", "Plan", "Bash", "P=" + cfg + "/x.go; sed -i s/a/b/ $P", cfg, "", true},
		{"bash dynamic var", "Plan", "Bash", "P=$(pwd)/x.go; sed -i s/a/b/ $P", cfg, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if linkErr != nil && c.name == "symlink escape" {
				t.Skipf("symlinks unavailable: %v", linkErr)
			}
			b, _ := json.Marshal(map[string]any{"tool_name": c.tool, "agent_type": c.agent, "cwd": c.cwd,
				"tool_input": planAgentInput(c.tool, c.path)})
			in := core.ParseInputFor(bytes.NewReader(b), c.host)
			if r := Placement(in); r.Decision == core.Block || planAgentNoted(r) != c.block {
				t.Fatalf("decision = %v msg = %q, note want %v", r.Decision, r.SystemMessage, c.block)
			}
		})
	}
}

// A patch key beside file_path cannot hide the file, and the block is a floor no agent allow lifts.
func TestPlacementPlanAgentToolPathAndFloor(t *testing.T) {
	cfg, _ := planAgentTestHome(t)
	for _, c := range []struct {
		input map[string]string
		block bool
	}{
		{map[string]string{"file_path": cfg + "/CLAUDE.md", "input": "*** Add File: plans/ok.md"}, true},
		{map[string]string{"filePath": cfg + "/x.go", "patch": "*** Add File: plans/ok.md"}, true},
		{map[string]string{"file_path": cfg + "/plans/x.txt", "input": "*** Add File: plans/ok.txt"}, false},
		{map[string]string{"file_path": cfg + "/x.go"}, true},
		{map[string]string{"file_path": cfg + "/notes.md"}, false}, // a lone new markdown is redirected into plans/
	} {
		b, _ := json.Marshal(map[string]any{"tool_name": "Write", "agent_type": "Plan", "agent_id": "sub-1", "cwd": cfg,
			"tool_input": c.input})
		r := Placement(core.ParseInput(bytes.NewReader(b)))
		if r.Decision == core.Block || planAgentNoted(r) != c.block {
			t.Errorf("%v: decision %v msg %q, want note %v", c.input, r.Decision, r.SystemMessage, c.block)
		}
		if got, _ := r.UpdatedInput["file_path"].(string); strings.HasSuffix(c.input["file_path"], "notes.md") &&
			!strings.Contains(got, string(filepath.Separator)+"plans"+string(filepath.Separator)) {
			t.Errorf("%v: redirected to %q, want a path under plans/", c.input, got)
		}
	}
}

// planAgentNoted reports the note a Plan-agent write outside the plans home carries.
func planAgentNoted(r core.Result) bool {
	return strings.Contains(r.SystemMessage, "this write proceeded outside it")
}

func TestPlacementPlanSymlinkParent(t *testing.T) {
	cfg, err := planAgentTestHome(t)
	if err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, c := range []struct {
		tool, path string
		block      bool
	}{
		{"Write", cfg + "/plans/escape/../x.txt", true},
		{"Write", "plans/escape/../x.txt", true},
		{"apply_patch", "plans/escape/../x.txt", true},
		{"Write", "plans/new/../x.txt", false},
	} {
		input := map[string]string{"file_path": c.path}
		if c.tool == "apply_patch" {
			input = map[string]string{"patchText": "*** Begin Patch\n*** Add File: " + c.path + "\n+x\n*** End Patch"}
		}
		b, _ := json.Marshal(map[string]any{"tool_name": c.tool, "agent_type": "Plan", "cwd": cfg, "tool_input": input})
		for _, host := range []string{"opencode", "codex"} {
			in := core.ParseInputFor(bytes.NewReader(b), host)
			if r := Placement(in); r.Decision == core.Block || planAgentNoted(r) != c.block {
				t.Errorf("%s %s %s: decision %v msg %q, want note %v", host, c.tool, c.path, r.Decision, r.SystemMessage, c.block)
			}
		}
	}
}

func TestPlanAgentBlockMemoryStore(t *testing.T) {
	cfg, linkErr := planAgentTestHome(t)
	mem := filepath.Join(cfg, "memory")
	outside := t.TempDir()
	for _, d := range []string{mem, mem + "-x"} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if linkErr == nil {
		if err := os.Symlink(outside, filepath.Join(mem, "escape")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(cfg, "plans", "escape2")); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, path string
		link, deny bool
	}{
		{"memory markdown", mem + "/feedback/a.md", false, false},
		{"memory non-markdown", mem + "/a.txt", false, true},
		{"sibling prefix", mem + "-x/a.md", false, true},
		{"symlink out of memory store", mem + "/escape/a.md", true, true},
		{"symlink out of plans home", cfg + "/plans/escape2/a.md", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.link && linkErr != nil {
				t.Skipf("symlinks unavailable: %v", linkErr)
			}
			b, _ := json.Marshal(map[string]any{"tool_name": "Edit", "agent_type": "Plan", "cwd": cfg,
				"tool_input": map[string]string{"file_path": c.path}})
			r := planAgentWrite(core.ParseInput(bytes.NewReader(b)))
			if r.Decision == core.Block || planAgentNoted(r) != c.deny {
				t.Fatalf("decision %v msg %q, want note %v", r.Decision, r.SystemMessage, c.deny)
			}
		})
	}
}
