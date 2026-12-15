package lane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// WorktreePrefix marks a worktree's own branch; the unprefixed name is the real branch it lands on.
const WorktreePrefix = "worktree/"

// StartChoice is the question to put to the user before new work gets a branch.
type StartChoice struct {
	Schema        int          `json:"schema"`
	Lane          ids.LaneName `json:"lane"`
	Main          string       `json:"main"`
	MainCommit    string       `json:"main_commit"`
	MainBehind    int          `json:"main_behind,omitempty"` // commits on origin's copy that the local branch lacks
	Current       string       `json:"current"`
	CurrentCommit string       `json:"current_commit"`
	Dirty         bool         `json:"dirty,omitempty"` // the checkout has edits that neither start includes
}

// NeedStartError means the user has not said where the new branch starts; nothing was created.
type NeedStartError struct{ Choice StartChoice }

func (e *NeedStartError) Error() string { return e.Choice.Question() }

// Question is the prompt text with both starting points and how to answer it.
func (c StartChoice) Question() string {
	var b strings.Builder
	fmt.Fprintf(&b, "where should the new branch %s start?\n  main     fresh from %s (%.9s)", c.Lane, c.Main, c.MainCommit)
	if c.MainBehind > 0 {
		fmt.Fprintf(&b, ", %d commit(s) behind origin", c.MainBehind)
	}
	fmt.Fprintf(&b, "\n  current  from the head of %s (%.9s)", c.Current, c.CurrentCommit)
	if c.Dirty {
		b.WriteString("\n  uncommitted edits in this checkout are not included either way")
	}
	return b.String()
}

// Start makes the real branch at the user's chosen start and its worktree; a run naming its own branch is not asked.
func Start(ctx context.Context, opts CreateOpts, from subagents.LaneStart) (subagents.Lane, bool, error) {
	if from != "" && !from.IsValid() {
		return subagents.Lane{}, false, fmt.Errorf("create lane %s: start %q: want main or current", opts.Slug, from)
	}
	if opts.Base != "" || opts.Target != "" || len(opts.Parents) > 0 {
		if from != "" {
			return subagents.Lane{}, false, fmt.Errorf("create lane %s: give a start or a base, not both", opts.Slug)
		}
		return startUnder(ctx, opts)
	}
	if record, _, ok, err := Load(ctx, opts.Repo, opts.Slug); err != nil {
		return subagents.Lane{}, false, err
	} else if ok && opts.Reuse && dirExists(record.Path) {
		opts.Target = record.Target
		return Ensure(ctx, opts)
	}
	if shouldReuse(opts) && !opts.Reuse {
		return Ensure(ctx, opts)
	}
	choice, err := startChoice(ctx, opts.Repo, opts.Slug)
	if err != nil {
		return subagents.Lane{}, false, err
	}
	if from == "" {
		return subagents.Lane{}, false, &NeedStartError{Choice: choice}
	}
	opts.Base = choice.MainCommit
	if from == subagents.LaneStartCurrent {
		opts.Base = choice.CurrentCommit
	}
	ln, err := startReal(ctx, opts)
	return ln, false, err
}

// startUnder creates a run's worktree; one based on a branch lands on that branch, not on whatever is checked out.
func startUnder(ctx context.Context, opts CreateOpts) (subagents.Lane, bool, error) {
	base := strings.TrimPrefix(opts.Base, "refs/heads/")
	if opts.Target == "" && base != "" {
		if _, ok, err := gitx.ReadRef(ctx, opts.Repo, "refs/heads/"+base); err != nil {
			return subagents.Lane{}, false, err
		} else if ok {
			opts.Target = base
		}
	}
	if shouldReuse(opts) {
		return Ensure(ctx, opts)
	}
	ln, err := createNew(ctx, opts)
	return ln, false, err
}

// startReal creates the real branch in the repository, then its worktree; a failure removes the branch it made.
func startReal(ctx context.Context, opts CreateOpts) (subagents.Lane, error) {
	if !opts.Slug.IsValid() || string(opts.Slug)+"/" == WorktreePrefix {
		return subagents.Lane{}, fmt.Errorf("create lane: invalid lane name %q", opts.Slug)
	}
	ref := "refs/heads/" + string(opts.Slug)
	if err := gitx.CASUpdate(ctx, opts.Repo, ref, opts.Base, ""); errors.Is(err, gitx.ErrStale) {
		return subagents.Lane{}, fmt.Errorf("branch %s already exists: pick another name, or continue it with base %s: %w",
			opts.Slug, opts.Slug, err)
	} else if err != nil {
		return subagents.Lane{}, err
	}
	opts.Target = string(opts.Slug)
	ln, err := createNew(ctx, opts)
	if err != nil {
		err = errors.Join(err, gitx.CASDelete(context.WithoutCancel(ctx), opts.Repo, ref, opts.Base))
	}
	return ln, err
}

func startChoice(ctx context.Context, repo string, slug ids.LaneName) (StartChoice, error) {
	c := StartChoice{Schema: 1, Lane: slug}
	if !slug.IsValid() {
		return c, fmt.Errorf("create lane: invalid lane name %q", slug)
	}
	var err error
	if c.Main, err = mainBranch(ctx, repo); err != nil {
		return c, err
	}
	if c.MainCommit, err = gitx.RevParse(ctx, repo, "refs/heads/"+c.Main+"^{commit}"); err != nil {
		return c, err
	}
	if c.CurrentCommit, err = gitx.RevParse(ctx, repo, "HEAD^{commit}"); err != nil {
		return c, err
	}
	branch, _ := currentBranch(ctx, repo)
	c.Current = cmp.Or(branch, "a detached HEAD")
	if n, err := proc.Git(ctx, repo, "rev-list", "--count", "refs/heads/"+c.Main+"..refs/remotes/origin/"+c.Main); err == nil {
		c.MainBehind, _ = strconv.Atoi(strings.TrimSpace(n))
	}
	entries, err := gitx.StatusPorcelain(ctx, repo)
	c.Dirty = len(entries) > 0
	return c, err
}

// mainBranch is the local copy of origin's default branch, else main, else master.
func mainBranch(ctx context.Context, repo string) (string, error) {
	names := []string{"main", "master"}
	if head, err := proc.Git(ctx, repo, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil {
		names = append([]string{strings.TrimPrefix(strings.TrimSpace(head), "origin/")}, names...)
	}
	for _, name := range names {
		if _, ok, err := gitx.ReadRef(ctx, repo, "refs/heads/"+name); err != nil {
			return "", err
		} else if ok {
			return name, nil
		}
	}
	return "", fmt.Errorf("no branch to start from: tried %s", strings.Join(names, ", "))
}
