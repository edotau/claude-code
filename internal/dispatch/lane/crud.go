// Package lane manages worktree lanes, scratch pools, cache seeding, gates, consolidation, sweep, and the merge train.
package lane

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// CreateOpts describes one new lane. Empty Branch, Base, Target and Root take the documented defaults.
type CreateOpts struct {
	Repo    string             // any checkout of the target repository
	Slug    ids.LaneName       // lane name and worktree directory name
	Branch  string             // defaults to WorktreePrefix + Slug
	Base    string             // revision the branch starts at; defaults to Target
	Target  string             // branch the lane lands on; defaults to the repository's current branch
	Root    string             // defaults to ~/worktrees/<repo>
	Seed    bool               // copy-on-write untracked caches from Repo into the new worktree
	Reuse   bool               // reuse an existing matching worktree lane (auto-enabled for review-fix lanes)
	Session string             // owning session slug, recorded as metadata only
	Role    subagents.LaneRole // defaults to work
	Owns    []string           // declared ownership globs
	Parents []ids.LaneName     // lanes this lane is stacked on
	Trace   subagents.Trace
}

// MetaRef holds the lane's JSON subagents.Lane record; git refs replace any lane.json or Markdown ledger.
func MetaRef(lane ids.LaneName) string { return gitx.LanesPrefix + string(lane) + "/meta" }

// Create adds a linked worktree on a new branch, or reuses the single active review-fix lane when requested.
func Create(ctx context.Context, opts CreateOpts) (subagents.Lane, error) {
	if shouldReuse(opts) {
		lane, _, err := Ensure(ctx, opts)
		return lane, err
	}
	return createNew(ctx, opts)
}

func createNew(ctx context.Context, opts CreateOpts) (subagents.Lane, error) {
	lane, err := planCreate(ctx, opts)
	if err != nil {
		return lane, err
	}
	if _, err := os.Lstat(lane.Path); !errors.Is(err, os.ErrNotExist) {
		return lane, errors.Join(fmt.Errorf("lane path already exists: %s", lane.Path), err)
	}
	if err := os.MkdirAll(filepath.Dir(lane.Path), 0o755); err != nil {
		return lane, err
	}
	spec := gitx.AddSpec{Path: lane.Path, Branch: lane.Branch, Base: lane.Base, NewBranch: true}
	if err := gitx.WorktreeAdd(ctx, opts.Repo, spec); err != nil {
		return lane, err
	}
	if err := finishCreate(ctx, opts, lane); err != nil {
		undo := context.WithoutCancel(ctx)
		err = errors.Join(err, gitx.WorktreeRemove(undo, opts.Repo, lane.Path, true),
			gitx.BranchDelete(undo, opts.Repo, lane.Branch, true))
		return lane, err
	}
	return lane, nil
}

// planCreate validates opts and fills defaults without touching the repository's refs or worktrees.
func planCreate(ctx context.Context, opts CreateOpts) (subagents.Lane, error) {
	lane := subagents.Lane{Schema: 1, Name: opts.Slug, Trace: opts.Trace, Session: opts.Session,
		Owns: opts.Owns, Role: opts.Role, Parents: opts.Parents, Status: status.LaneOpen}
	if !opts.Slug.IsValid() {
		return lane, fmt.Errorf("create lane: invalid lane name %q", opts.Slug)
	}
	if lane.Role == "" {
		if IsReviewFixSlug(string(opts.Slug)) {
			lane.Role = subagents.LaneReview
		} else {
			lane.Role = subagents.LaneWork
		}
	}
	if !lane.Role.IsValid() {
		return lane, fmt.Errorf("create lane %s: invalid role %q", opts.Slug, opts.Role)
	}
	if lane.Trace.Lane == "" {
		lane.Trace.Lane = opts.Slug
	}
	root, err := laneRoot(opts.Repo, opts.Root)
	if err != nil {
		return lane, err
	}
	lane.Path = filepath.Join(root, string(opts.Slug))
	lane.Branch = strings.TrimPrefix(orDefault(opts.Branch, WorktreePrefix+string(opts.Slug)), "refs/heads/")
	lane.Target = strings.TrimPrefix(opts.Target, "refs/heads/")
	if lane.Target == "" {
		if lane.Target, err = currentBranch(ctx, opts.Repo); err != nil {
			return lane, err
		}
	}
	lane.Base, err = gitx.RevParse(ctx, opts.Repo, orDefault(opts.Base, "refs/heads/"+lane.Target)+"^{commit}")
	lane.CreatedAt = time.Now().UTC()
	return lane, err
}

// finishCreate seeds the worktree and writes the parent and metadata refs; Create rolls back on any error.
func finishCreate(ctx context.Context, opts CreateOpts, lane subagents.Lane) error {
	if opts.Seed {
		if err := Seed(ctx, opts.Repo, lane.Path); err != nil {
			return fmt.Errorf("seed lane %s: %w", lane.Name, err)
		}
	}
	var parentOID string
	if len(lane.Parents) > 0 {
		var err error
		parentOID, err = gitx.WriteParents(ctx, opts.Repo, lane.Name, lane.Parents, "")
		if err != nil {
			return err
		}
	}
	_, err := gitx.WriteJSON(ctx, opts.Repo, MetaRef(lane.Name), lane, "")
	if errors.Is(err, gitx.ErrConflict) {
		err = fmt.Errorf("lane %s already has metadata: %w", lane.Name, err)
	}
	if err != nil && parentOID != "" {
		err = errors.Join(err, gitx.CASDelete(context.WithoutCancel(ctx), opts.Repo, gitx.ParentRef(lane.Name), parentOID))
	}
	return err
}

// Load reads a lane's metadata record and the ref's object ID for a later CAS; ok is false when absent.
func Load(ctx context.Context, repo string, lane ids.LaneName) (subagents.Lane, string, bool, error) {
	var record subagents.Lane
	if !lane.IsValid() {
		return record, "", false, fmt.Errorf("invalid lane name %q", lane)
	}
	oid, ok, err := gitx.ReadJSON(ctx, repo, MetaRef(lane), &record)
	return record, oid, ok, err
}

// ByOwner returns the lane records whose trace names the plan task, sorted by lane name.
func ByOwner(ctx context.Context, repo string, ref ids.TaskRef) ([]subagents.Lane, error) {
	refs, err := gitx.ListRefs(ctx, repo, gitx.LanesPrefix)
	if err != nil {
		return nil, err
	}
	var lanes []subagents.Lane
	for name := range refs {
		if !strings.HasSuffix(name, "/meta") {
			continue
		}
		var record subagents.Lane
		if _, _, err := gitx.ReadJSON(ctx, repo, name, &record); err != nil {
			return nil, err
		}
		if record.Trace.Owner == ref {
			lanes = append(lanes, record)
		}
	}
	sort.Slice(lanes, func(i, j int) bool { return lanes[i].Name < lanes[j].Name })
	return lanes, nil
}

// Remove deletes the lane's worktree, branch and refs. Without force it keeps dirty trees and unmerged branches.
func Remove(ctx context.Context, repo, slug string, force bool) error {
	name := ids.LaneName(slug)
	lane, oid, ok, err := Load(ctx, repo, name)
	if err != nil {
		return err
	}
	if !ok {
		if lane, err = orphan(repo, name); err != nil {
			return err
		}
	}
	if err := mergedOrForced(ctx, repo, lane, force); err != nil {
		return err
	}
	if err := removeTree(ctx, repo, lane.Path, force); err != nil {
		return err
	}
	// git branch -d judges merged against HEAD; mergedOrForced already judged it against the lane's own target.
	if err := removeBranch(ctx, repo, lane.Branch, force || lane.Target != ""); err != nil {
		return err
	}
	if err := dropRef(ctx, repo, gitx.ParentRef(name), ""); err != nil {
		return err
	}
	return dropRef(ctx, repo, MetaRef(name), oid)
}

// orphan derives the default path and branch for a lane without a metadata ref; it never names the real branch.
func orphan(repo string, lane ids.LaneName) (subagents.Lane, error) {
	root, err := laneRoot(repo, "")
	return subagents.Lane{Name: lane, Path: filepath.Join(root, string(lane)), Branch: WorktreePrefix + string(lane)}, err
}

// mergedOrForced refuses before any deletion when an unforced removal would strand unmerged commits.
func mergedOrForced(ctx context.Context, repo string, lane subagents.Lane, force bool) error {
	if force || lane.Branch == "" || lane.Target == "" {
		return nil
	}
	tip, ok, err := gitx.ReadRef(ctx, repo, "refs/heads/"+lane.Branch)
	if err != nil || !ok {
		return err
	}
	merged, err := gitx.IsAncestor(ctx, repo, tip, "refs/heads/"+lane.Target)
	if err != nil || merged {
		return err
	}
	return fmt.Errorf("remove lane %s: branch %s is not merged into %s; pass force", lane.Name, lane.Branch, lane.Target)
}

func removeTree(ctx context.Context, repo, path string, force bool) error {
	trees, err := gitx.WorktreeList(ctx, repo)
	if err != nil {
		return err
	}
	for i, tree := range trees {
		if i > 0 && samePath(tree.Path, path) {
			return gitx.WorktreeRemove(ctx, repo, tree.Path, force)
		}
	}
	return gitx.WorktreePrune(ctx, repo)
}

func removeBranch(ctx context.Context, repo, branch string, force bool) error {
	if branch == "" {
		return nil
	}
	if _, ok, err := gitx.ReadRef(ctx, repo, "refs/heads/"+branch); err != nil || !ok {
		return err
	}
	return gitx.BranchDelete(ctx, repo, branch, force)
}

// dropRef deletes ref by CAS from oid, reading the current value when oid is empty; absence is success.
func dropRef(ctx context.Context, repo, ref, oid string) error {
	if oid == "" {
		current, ok, err := gitx.ReadRef(ctx, repo, ref)
		if err != nil || !ok {
			return err
		}
		oid = current
	}
	return gitx.CASDelete(ctx, repo, ref, oid)
}

func laneRoot(repo, root string) (string, error) {
	if root != "" {
		return root, nil
	}
	return DefaultRoot(repo)
}

func currentBranch(ctx context.Context, repo string) (string, error) {
	branch, err := proc.Git(ctx, repo, "--no-optional-locks", "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("lane target: repository HEAD is not on a branch; pass Target: %w", err)
	}
	return branch, nil
}

// samePath compares two paths after resolving symlinks, falling back to a lexical comparison.
func samePath(a, b string) bool {
	ca, errA := fsx.Canonical(a)
	cb, errB := fsx.Canonical(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ca == cb
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
