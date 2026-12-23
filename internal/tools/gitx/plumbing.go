// Package gitx provides argv-safe git plumbing, worktree operations, unified diff parsing, and atomic ref CAS.
package gitx

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// run keeps stdout available on nonzero exits, notably merge-tree conflicts.
func run(ctx context.Context, repo string, readOnly bool, args ...string) (proc.Result, error) {
	return runInput(ctx, repo, readOnly, nil, args...)
}

func runInput(ctx context.Context, repo string, readOnly bool, stdin io.Reader, args ...string) (proc.Result, error) {
	argv := []string{"-C", repo}
	if readOnly {
		argv = append(argv, "--no-optional-locks")
	}
	result, err := proc.Run(ctx, proc.Spec{Name: "git", Args: append(argv, args...), Stdin: stdin})
	if err != nil {
		return result, fmt.Errorf("git %s in %q: %w: %s", args[0], repo, err, strings.TrimSpace(string(result.Stderr)))
	}
	return result, nil
}

// RevParse resolves exactly one object, without accepting command-line options as revisions.
func RevParse(ctx context.Context, repo, revision string) (string, error) {
	result, err := run(ctx, repo, true, "rev-parse", "--verify", "--end-of-options", revision)
	return strings.TrimSpace(string(result.Stdout)), err
}

// commits resolves both revisions at once; the left one's error wins, as if they ran in order.
func commits(ctx context.Context, repo, left, right string) (string, string, error) {
	var group sync.WaitGroup
	var b string
	var rightErr error
	group.Go(func() { b, rightErr = commit(ctx, repo, right) })
	a, err := commit(ctx, repo, left)
	group.Wait()
	if err != nil {
		return "", "", err
	}
	return a, b, rightErr
}

// commit passes a full object ID through unresolved: it cannot be an option, and git peels and checks it itself.
func commit(ctx context.Context, repo, revision string) (string, error) {
	if validOID(revision) {
		return revision, nil
	}
	return RevParse(ctx, repo, revision+"^{commit}")
}

// MergeBase returns a best common ancestor, or an error when the histories are unrelated.
func MergeBase(ctx context.Context, repo, left, right string) (string, error) {
	a, b, err := commits(ctx, repo, left, right)
	if err != nil {
		return "", err
	}
	if a == b && !validOID(right) {
		return a, nil
	}
	result, err := run(ctx, repo, true, "merge-base", a, b)
	return strings.TrimSpace(string(result.Stdout)), err
}

// IsAncestor distinguishes a negative ancestry answer from a failed git invocation.
func IsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	a, b, err := commits(ctx, repo, ancestor, descendant)
	if err != nil {
		return false, err
	}
	result, err := run(ctx, repo, true, "merge-base", "--is-ancestor", a, b)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if result.ExitCode == 1 {
		return false, nil
	}
	return err == nil, err
}

// StatusPorcelain returns NUL-delimited v1 records, including untracked files and rename source records.
func StatusPorcelain(ctx context.Context, repo string) ([]string, error) {
	return proc.GitNUL(ctx, repo, "--no-optional-locks", "status", "--porcelain=v1", "-z",
		"--untracked-files=all", "--ignore-submodules=none")
}

// DiffNames preserves unusual filenames and never runs external diff or text conversion programs.
func DiffNames(ctx context.Context, repo, from, to string) ([]string, error) {
	a, err := RevParse(ctx, repo, from)
	if err != nil {
		return nil, err
	}
	b, err := RevParse(ctx, repo, to)
	if err != nil {
		return nil, err
	}
	return proc.GitNUL(ctx, repo, "--no-optional-locks", "diff", "--name-only", "-z",
		"--no-ext-diff", "--no-textconv", a, b, "--")
}

// FastForward advances the checked-out branch without creating a merge commit.
func FastForward(ctx context.Context, worktree, target string) error {
	tip, err := RevParse(ctx, worktree, target+"^{commit}")
	if err != nil {
		return err
	}
	_, err = run(ctx, worktree, false, "merge", "--ff-only", "--no-edit", "--", tip)
	return err
}

// RebaseOnto rebases the current lane and leaves any conflict state available for repair.
func RebaseOnto(ctx context.Context, worktree, onto, upstream string) error {
	a, b, err := commits(ctx, worktree, onto, upstream)
	if err != nil {
		return err
	}
	_, err = run(ctx, worktree, false, "rebase", "--onto", a, b)
	return err
}

// MergeResult describes a zero-checkout probe; even a conflicted merge can produce a tree object.
type MergeResult struct {
	Tree       string `json:"tree"`
	Conflicted bool   `json:"conflicted"`
	Output     string `json:"output,omitempty"`
}

// MergeTree writes objects, not a checkout or index; ordinary conflicts are data, not execution errors.
func MergeTree(ctx context.Context, repo, left, right string) (MergeResult, error) {
	a, b, err := commits(ctx, repo, left, right)
	if err != nil {
		return MergeResult{}, err
	}
	result, err := run(ctx, repo, true, "merge-tree", "--write-tree", a, b)
	out := string(result.Stdout)
	tree, _, _ := strings.Cut(out, "\n")
	merged := MergeResult{Tree: tree, Conflicted: result.ExitCode == 1, Output: out + string(result.Stderr)}
	if ctx.Err() != nil {
		return merged, ctx.Err()
	}
	if merged.Conflicted && tree != "" {
		return merged, nil
	}
	return merged, err
}
