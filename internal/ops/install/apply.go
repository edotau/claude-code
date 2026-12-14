package install

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Apply runs Plan and returns one result per step; a failed step does not stop later ones.
func Apply(ctx context.Context, o Options) []Step {
	steps := execute(ctx, o, Plan(o))
	if s := settlePlans(ctx, o.ConfigDir); s != nil {
		steps = append(steps, *s)
	}
	return steps
}

// KindSettle is the step that gives an existing <config>/plans directory its local git history.
const KindSettle Kind = "settle"

// settlePlans runs git init, writes .gitignore and makes one commit in <config>/plans when it has no .git.
func settlePlans(ctx context.Context, configDir string) *Step {
	dir := filepath.Join(configDir, "plans")
	if configDir == "" {
		return nil
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil
	}
	s := &Step{Kind: KindSettle, Name: "plans", Path: dir, Status: Unchanged}
	start := time.Now()
	defer func() { s.Duration = time.Since(start) }()
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
		return s
	}
	if err := initPlansRepo(ctx, dir); err != nil {
		s.Status, s.Reason = Failed, err.Error()
		return s
	}
	s.Status, s.Reason = Installed, "git init, first commit"
	return s
}

func initPlansRepo(ctx context.Context, dir string) error {
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".DS_Store\n"), 0o644); err != nil {
		return err
	}
	identity := []string{"-c", "commit.gpgsign=false"}
	if exec.CommandContext(ctx, "git", "config", "user.email").Run() != nil {
		identity = append(identity, "-c", "user.name=claude-code", "-c", "user.email=claude-code@localhost")
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "-A"},
		append(identity, "commit", "-q", "-m", "settle: "+host),
	} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w: %s", args[len(args)-1], err, tail(out))
		}
	}
	return nil
}

// ApplyLinks plans and applies only the given links.
func ApplyLinks(ctx context.Context, root string, links []Link, replace bool) []Step {
	return execute(ctx, Options{Root: root}, PlanLinks(root, links, replace))
}

func execute(ctx context.Context, o Options, steps []Step) []Step {
	o.tree = &headTree{}
	defer o.tree.remove()
	for i := range steps {
		start := time.Now()
		run(ctx, o, &steps[i], steps[:i])
		steps[i].Duration = time.Since(start)
	}
	return steps
}

func run(ctx context.Context, o Options, s *Step, prior []Step) {
	switch s.Status {
	case Absent, Skipped, Unchanged:
		return
	case Keep:
		s.Status = Kept
		if s.Kind == KindSettings {
			reconcileHooks(ctx, o, s, true)
			reconcileLayers(ctx, o, s, true)
		}
		return
	}
	if s.Kind == KindCodesign {
		// planBuild always puts a codesign step directly after its build step; SkipBuild still signs prebuilt binaries.
		if bin := prior[len(prior)-1].Status; bin != Installed && bin != Replaced && (!o.SkipBuild || bin != Unchanged) {
			s.Status, s.Reason = Skipped, "binary "+string(bin)
			return
		}
	}
	var err error
	switch s.Kind {
	case KindBuild:
		err = build(ctx, o, s)
	case KindCodesign:
		err = codesign(ctx, o.CodesignID, s)
	case KindSettings:
		err = seedSettings(ctx, o, s)
	case KindIndex:
		err = buildIndex(ctx, o, s)
	case KindHooks:
		err = syncAgentHooks(ctx, o, s)
	case KindLink:
		err = link(s)
	case KindPlugin:
		err = installPlugin(ctx, o, s)
	}
	finish(s, err)
}

func finish(s *Step, err error) {
	switch {
	case err != nil:
		s.Status, s.Reason = Failed, err.Error()
	case s.Status == Keep:
		s.Status = Kept
	case s.Status == Unchanged, s.Status == Skipped:
	case s.Status == Replace:
		s.Status = Replaced
	default:
		s.Status = Installed
	}
}

// build compiles cmd/<name> into a staging file beside the target and renames it into place.
func build(ctx context.Context, o Options, s *Step) error {
	if err := os.MkdirAll(o.BinDir, 0o755); err != nil {
		return err
	}
	if o.SkipBuild {
		return installPrebuilt(o, s)
	}
	goCmd := o.GoCommand
	if goCmd == "" {
		goCmd = "go"
	}
	staging := filepath.Join(o.BinDir, "."+s.Name+".staging")
	defer func() { _ = os.Remove(staging) }()
	// Seeded with the installed binary, go finds the output up to date and skips the link, most of the build time.
	reuse := s.Status == Replace && !o.Force
	if reuse {
		if err := copyFile(s.Path, staging); err != nil {
			return err
		}
	}
	src, err := o.tree.at(ctx, o.Root)
	if err != nil {
		return err
	}
	// The same flags and tree as the Makefile, so make install and this install produce identical files.
	cmd := exec.CommandContext(ctx, goCmd, "build", "-trimpath", "-ldflags=-s -w", "-o", staging, "./cmd/"+s.Name)
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build: %w: %s", err, tail(out))
	}
	info, err := os.Stat(staging)
	if err != nil {
		return err
	}
	s.Bytes = info.Size()
	if reuse {
		same, err := sameContent(staging, s.Path)
		if err != nil {
			return err
		}
		if same {
			// Leaving the file in place keeps its inode and signature, so macOS does not re-notify.
			s.Status = Unchanged
			return nil
		}
	}
	return os.Rename(staging, s.Path)
}

// headTree is the one tree an install run builds every binary from, resolved on the first build step: HEAD is
// read once, so a commit landing mid-install cannot give the three binaries different revisions.
type headTree struct {
	once    sync.Once
	dir     string
	cleanup func()
	err     error
}

func (t *headTree) at(ctx context.Context, root string) (string, error) {
	if t == nil {
		return root, nil
	}
	t.once.Do(func() { t.dir, t.cleanup, t.err = committedTree(ctx, root) })
	return t.dir, t.err
}

func (t *headTree) remove() {
	if t.cleanup != nil {
		t.cleanup()
	}
}

// committedTree returns the tree to build and its cleanup: a private clone checked out at the root's HEAD.
// Install ships committed code only (owner, 2026-12-13), so an uncommitted edit of this or another session in a
// shared checkout neither reaches the binaries nor fails the build. A clone per run means two installs never
// swap files under each other; it shares the root's objects, keeps go's VCS stamp and adds no worktree. A root
// that is not a git checkout (an unpacked release) is built as it is.
func committedTree(ctx context.Context, root string) (string, func(), error) {
	head, err := exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--verify", "-q", "HEAD").Output()
	if err != nil {
		return root, func() {}, nil
	}
	tmp, err := os.MkdirTemp("", "claude-code-install-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	dir := filepath.Join(tmp, "src")
	for _, args := range [][]string{
		{"clone", "-q", "--shared", "--no-checkout", root, dir},
		{"-C", dir, "checkout", "-q", "--detach", strings.TrimSpace(string(head))},
	} {
		if out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput(); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, tail(out))
		}
	}
	return dir, cleanup, nil
}

func installPrebuilt(o Options, s *Step) error {
	src := filepath.Join(o.Root, "bin", filepath.Base(s.Path))
	if filepath.Clean(src) == filepath.Clean(s.Path) {
		info, err := os.Stat(s.Path)
		if err != nil {
			return err
		}
		s.Bytes, s.Status = info.Size(), Unchanged
		return nil
	}
	staging := filepath.Join(o.BinDir, "."+s.Name+".staging")
	defer func() { _ = os.Remove(staging) }()
	if err := copyFile(src, staging); err != nil {
		return fmt.Errorf("prebuilt %s: %w", src, err)
	}
	info, err := os.Stat(staging)
	if err != nil {
		return err
	}
	s.Bytes = info.Size()
	if s.Status == Replace && !o.Force {
		if same, err := sameContent(staging, s.Path); err == nil && same {
			s.Status = Unchanged
			return nil
		}
	}
	return os.Rename(staging, s.Path)
}

func codesign(ctx context.Context, identity string, s *Step) error {
	out, err := exec.CommandContext(ctx, "codesign", "--force", "--sign", identity, s.Path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("codesign: %w: %s", err, tail(out))
	}
	if info, err := os.Stat(s.Path); err == nil {
		s.Bytes = info.Size()
	}
	return nil
}

func tail(out []byte) string {
	text := strings.TrimSpace(string(out))
	if len(text) > 400 {
		text = text[len(text)-400:]
	}
	return text
}
