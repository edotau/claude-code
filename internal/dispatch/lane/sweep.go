package lane

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/workflow"
)

// SweepOwner must contain both PID and start token. Empty Host means local; foreign hosts are never reaped.
type SweepOwner struct {
	PID       int
	Start     string
	Host      string
	Abandoned bool
}

// SweepOptions supplies ownership from lane/session records; filesystem age never implies ownership.
type SweepOptions struct {
	Root         string
	Target       string
	Owners       map[string]SweepOwner // keys are absolute worktree paths
	DryRun       bool
	Force        bool // permits dirty removal, never overrides a live owner
	KeepBranches bool
}

// SweepSkipped explains why a worktree or branch was retained.
type SweepSkipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// SweepReport lists completed actions, or planned actions under DryRun; errors may accompany partial progress.
type SweepReport struct {
	Schema   int            `json:"schema"`
	DryRun   bool           `json:"dry_run"`
	Removed  []string       `json:"removed"`
	Branches []string       `json:"branches"`
	Skipped  []SweepSkipped `json:"skipped"`
	Pruned   string         `json:"pruned,omitempty"`
}

type cleaner struct {
	repo   string
	opts   SweepOptions
	target string
	host   string
	report SweepReport
}

// Sweep protects live owners and working directories, preserving unlanded pool edits before removal.
func Sweep(ctx context.Context, repo string, opts SweepOptions) (SweepReport, error) {
	c, err := newCleaner(ctx, repo, opts)
	if err != nil {
		return SweepReport{Schema: 1, DryRun: opts.DryRun}, err
	}
	c.report.Schema = 1
	trees, err := gitx.WorktreeList(ctx, repo)
	if err != nil {
		return c.report, err
	}
	failures := c.cleanPool(ctx)
	for i, tree := range trees {
		if err := ctx.Err(); err != nil {
			return c.report, errors.Join(failures, err)
		}
		if i == 0 || tree.Path == c.repo || tree.Bare || tree.Locked {
			c.skip(tree.Path, "primary, bare or locked worktree")
			continue
		}
		if strings.HasPrefix(filepath.Base(tree.Path), ".pool-") && filepath.Dir(tree.Path) == c.opts.Root {
			continue
		}
		failures = errors.Join(failures, c.clean(ctx, tree))
	}
	pruned, err := pruneWorktrees(ctx, repo, opts.DryRun)
	c.report.Pruned += pruned
	failures = errors.Join(failures, err, c.dropOrphanLaneRefs(ctx))
	return c.report, failures
}

func (c *cleaner) cleanPool(ctx context.Context) error {
	m, err := NewPool(c.repo, PoolOptions{Root: c.opts.Root})
	if err != nil {
		return err
	}
	report, err := m.Cleanup(ctx, workflow.DefaultSlots+1, c.opts.DryRun)
	c.report.Removed = append(c.report.Removed, report.Removed...)
	c.report.Skipped = append(c.report.Skipped, report.Skipped...)
	c.report.Pruned += report.Pruned
	return err
}

// dropOrphanLaneRefs deletes metadata and parent refs whose worktree and branch are both gone.
func (c *cleaner) dropOrphanLaneRefs(ctx context.Context) error {
	refs, err := gitx.ListRefs(ctx, c.repo, gitx.LanesPrefix)
	if err != nil {
		return err
	}
	heads, err := gitx.ListRefs(ctx, c.repo, "refs/heads/")
	if err != nil {
		return err
	}
	var failures error
	for ref := range refs {
		slug, ok := strings.CutSuffix(strings.TrimPrefix(ref, gitx.LanesPrefix), "/meta")
		name := ids.LaneName(slug)
		if !ok || !name.IsValid() {
			continue
		}
		record, oid, exists, err := Load(ctx, c.repo, name)
		if err != nil || !exists || record.Path == "" {
			failures = errors.Join(failures, err)
			continue
		}
		if _, statErr := os.Lstat(record.Path); !errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if record.Branch != "" && heads["refs/heads/"+record.Branch] != "" {
			continue
		}
		if !c.opts.DryRun {
			failures = errors.Join(failures, dropRef(ctx, c.repo, gitx.ParentRef(name), ""),
				dropRef(ctx, c.repo, MetaRef(name), oid))
		}
	}
	return failures
}

func newCleaner(ctx context.Context, repo string, opts SweepOptions) (*cleaner, error) {
	repo, err := fsx.Canonical(repo)
	if err != nil {
		return nil, err
	}
	if opts.Root == "" {
		opts.Root, err = DefaultRoot(repo)
		if err != nil {
			return nil, err
		}
	}
	opts.Root, err = fsx.Canonical(opts.Root)
	if err != nil {
		return nil, err
	}
	if opts.Target == "" {
		opts.Target = "HEAD"
	}
	target, err := gitx.RevParse(ctx, repo, opts.Target+"^{commit}")
	if err != nil {
		return nil, err
	}
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	return &cleaner{repo: repo, opts: opts, target: target, host: host,
		report: SweepReport{DryRun: opts.DryRun}}, nil
}

func (c *cleaner) clean(ctx context.Context, tree gitx.Worktree) error {
	owner, reason, err := c.candidate(tree)
	if err != nil {
		return err
	}
	if reason != "" {
		c.skip(tree.Path, reason)
		return nil
	}
	merged, err := c.contained(ctx, tree)
	if err != nil {
		return err
	}
	if !merged && (!owner.Abandoned || owner.PID <= 0 || owner.Start == "") {
		c.skip(tree.Path, "unmerged and not explicitly abandoned")
		return nil
	}
	removed, err := c.remove(ctx, tree.Path, owner)
	if err != nil || !removed {
		return err
	}
	if merged {
		return c.branch(ctx, tree)
	}
	return nil
}

func (c *cleaner) remove(ctx context.Context, path string, owner SweepOwner) (bool, error) {
	status, err := gitx.StatusPorcelain(ctx, path)
	if err != nil {
		return false, err
	}
	if len(status) != 0 && (!c.opts.Force || owner.PID <= 0 || owner.Start == "") {
		c.skip(path, "dirty worktree")
		return false, nil
	}
	if proc.Alive(owner.PID, owner.Start) {
		c.skip(path, "owner is alive")
		return false, nil
	}
	if err := checkWorkingDirectory(ctx, path); err != nil {
		c.skip(path, err.Error())
		return false, nil
	}
	if !c.opts.DryRun {
		if err := gitx.WorktreeRemove(ctx, c.repo, path, c.opts.Force); err != nil {
			return false, err
		}
	}
	c.report.Removed = append(c.report.Removed, path)
	return true, nil
}

func (c *cleaner) candidate(tree gitx.Worktree) (SweepOwner, string, error) {
	inside, err := fsx.Within(c.opts.Root, tree.Path)
	if err != nil {
		return SweepOwner{}, "", err
	}
	if !inside || filepath.Clean(tree.Path) == c.opts.Root {
		return SweepOwner{}, "outside the lane root", nil
	}
	owner := c.opts.Owners[tree.Path]
	if reason := ownerReason(owner, c.host); reason != "" {
		return owner, reason, nil
	}
	if _, err := os.Lstat(tree.Path); errors.Is(err, os.ErrNotExist) {
		return owner, "missing worktree; git metadata pruning applies", nil
	} else if err != nil {
		return owner, "", err
	}
	return owner, "", nil
}

func ownerReason(owner SweepOwner, host string) string {
	if owner.Host != "" && owner.Host != host {
		return "owner is on another host"
	}
	if owner.PID <= 0 && owner.Start == "" {
		return ""
	}
	if owner.PID <= 0 || owner.Start == "" {
		return "owner identity is incomplete"
	}
	if proc.Alive(owner.PID, owner.Start) {
		return "owner is alive"
	}
	return ""
}

func (c *cleaner) contained(ctx context.Context, tree gitx.Worktree) (bool, error) {
	targets := []string{c.target, "refs/heads/main"}
	name := ids.LaneName(filepath.Base(tree.Path))
	if name.IsValid() {
		record, _, exists, err := Load(ctx, c.repo, name)
		if err != nil {
			return false, err
		}
		if exists && record.Target != "" {
			targets = append(targets, record.Target)
		}
	}
	for _, target := range targets {
		if target == "" {
			continue
		}
		tip, err := gitx.RevParse(ctx, c.repo, target+"^{commit}")
		if err != nil {
			continue
		}
		merged, err := gitx.IsAncestor(ctx, c.repo, tree.Head, tip)
		if err != nil || merged {
			return merged, err
		}
	}
	return false, nil
}

func cwdInside(path string, cwds []string) bool {
	for _, cwd := range cwds {
		if inside, err := fsx.Within(path, cwd); err == nil && inside {
			return true
		}
	}
	return false
}

func checkWorkingDirectory(ctx context.Context, path string) error {
	dirs, err := workingDirectories(ctx)
	if err != nil {
		return err
	}
	if cwdInside(path, dirs) {
		return errors.New("live process has its working directory inside the worktree")
	}
	return nil
}

func workingDirectories(ctx context.Context) ([]string, error) {
	if runtime.GOOS == "linux" {
		return linuxWorkingDirectories()
	}
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("working directory inspection is unavailable on %s", runtime.GOOS)
	}
	out, err := proc.Run(ctx, proc.Spec{Name: "lsof", Args: []string{"-a", "-d", "cwd", "-Fn", "-nP"}})
	if err != nil {
		return nil, fmt.Errorf("inspect process working directories: %w", err)
	}
	var dirs []string
	for line := range strings.SplitSeq(string(out.Stdout), "\n") {
		if strings.HasPrefix(line, "n/") {
			dirs = append(dirs, strings.TrimPrefix(line, "n"))
		}
	}
	return dirs, nil
}

func linuxWorkingDirectories() ([]string, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		dir, err := os.Readlink(filepath.Join("/proc", entry.Name(), "cwd"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect process %s working directory: %w", entry.Name(), err)
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

func (c *cleaner) branch(ctx context.Context, tree gitx.Worktree) error {
	if tree.Branch == "" || c.opts.KeepBranches {
		return nil
	}
	tip, err := gitx.RevParse(ctx, c.repo, tree.Branch)
	if err != nil {
		return err
	}
	if tip != tree.Head {
		c.skip(tree.Branch, "branch moved since inspection")
		return nil
	}
	if !c.opts.DryRun {
		// Git rechecks checked-out and merged status under its own ref transaction; never force branch deletion.
		if err := gitx.BranchDelete(ctx, c.repo, tree.Branch, false); err != nil {
			c.skip(tree.Branch, "git retained branch: "+err.Error())
			return nil
		}
	}
	c.report.Branches = append(c.report.Branches, tree.Branch)
	return nil
}

func (c *cleaner) skip(path, reason string) {
	c.report.Skipped = append(c.report.Skipped, SweepSkipped{Path: path, Reason: reason})
}

func pruneWorktrees(ctx context.Context, repo string, dryRun bool) (string, error) {
	args := []string{"-C", repo}
	if dryRun {
		args = append(args, "--no-optional-locks")
	}
	args = append(args, "worktree", "prune", "--verbose")
	if dryRun {
		args = append(args, "--dry-run")
	}
	result, err := proc.Run(ctx, proc.Spec{Name: "git", Args: args})
	output := string(result.Stdout) + string(result.Stderr)
	if err != nil {
		return output, fmt.Errorf("prune worktrees: %w: %s", err, strings.TrimSpace(output))
	}
	return output, nil
}
