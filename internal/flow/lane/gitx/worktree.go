package gitx

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// Worktree is one porcelain record. Branch is a full ref, or empty for a detached checkout.
type Worktree struct {
	Path        string `json:"path"`
	Head        string `json:"head"`
	Branch      string `json:"branch,omitempty"`
	Bare        bool   `json:"bare,omitempty"`
	Detached    bool   `json:"detached,omitempty"`
	Locked      bool   `json:"locked,omitempty"`
	LockReason  string `json:"lock_reason,omitempty"`
	Prunable    bool   `json:"prunable,omitempty"`
	PruneReason string `json:"prune_reason,omitempty"`
}

// AddSpec selects a detached checkout, a new branch at Base, or an existing Branch (the default).
type AddSpec struct {
	Path      string
	Branch    string
	Base      string
	NewBranch bool
	Detach    bool
}

// WorktreeAdd creates a worktree without resetting any existing branch or overriding git's protections.
func WorktreeAdd(ctx context.Context, repo string, spec AddSpec) error {
	if spec.Path == "" {
		return errors.New("worktree path is required")
	}
	absolute, err := filepath.Abs(spec.Path)
	if err != nil {
		return err
	}
	args, revision, err := addArguments(ctx, repo, spec)
	if err != nil {
		return err
	}
	_, err = run(ctx, repo, false, append(args, "--", absolute, revision)...)
	return err
}

func addArguments(ctx context.Context, repo string, spec AddSpec) ([]string, string, error) {
	args := []string{"worktree", "add"}
	if !spec.Detach {
		spec.Branch = strings.TrimPrefix(spec.Branch, "refs/heads/")
		if spec.Branch == "" || strings.HasPrefix(spec.Branch, "-") {
			return nil, "", fmt.Errorf("invalid branch %q", spec.Branch)
		}
		if _, err := run(ctx, repo, true, "check-ref-format", "refs/heads/"+spec.Branch); err != nil {
			return nil, "", err
		}
	}
	if !spec.Detach && !spec.NewBranch {
		return args, spec.Branch, nil
	}
	if spec.Base == "" {
		spec.Base = "HEAD"
	}
	tip, err := RevParse(ctx, repo, spec.Base+"^{commit}")
	if spec.Detach {
		args = append(args, "--detach")
	} else {
		args = append(args, "-b", spec.Branch)
	}
	return args, tip, err
}

// WorktreeRemove respects git's dirty and locked worktree protections unless force is explicitly requested.
func WorktreeRemove(ctx context.Context, repo, path string, force bool) error {
	if path == "" {
		return errors.New("worktree path is required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	_, err = run(ctx, repo, false, append(args, "--", absolute)...)
	return err
}

// WorktreeList uses -z so spaces, quotes and newlines in worktree paths round-trip unchanged.
func WorktreeList(ctx context.Context, repo string) ([]Worktree, error) {
	fields, err := proc.GitNUL(ctx, repo, "--no-optional-locks", "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var trees []Worktree
	for _, field := range fields {
		key, value, _ := strings.Cut(field, " ")
		if key == "worktree" {
			trees = append(trees, Worktree{Path: value})
			continue
		}
		if len(trees) == 0 {
			return nil, fmt.Errorf("worktree list: field before path: %q", field)
		}
		setField(&trees[len(trees)-1], key, value)
	}
	return trees, nil
}

func setField(tree *Worktree, key, value string) {
	switch key {
	case "HEAD":
		tree.Head = value
	case "branch":
		tree.Branch = value
	case "bare":
		tree.Bare = true
	case "detached":
		tree.Detached = true
	case "locked":
		tree.Locked, tree.LockReason = true, value
	case "prunable":
		tree.Prunable, tree.PruneReason = true, value
	}
}

// BranchDelete removes a local branch; git still protects branches checked out in another worktree.
func BranchDelete(ctx context.Context, repo, branch string, force bool) error {
	branch = strings.TrimPrefix(branch, "refs/heads/")
	flag := "-d"
	if force {
		flag = "-D"
	}
	_, err := run(ctx, repo, false, "branch", flag, "--", branch)
	return err
}

// WorktreePrune drops stale administrative records with git's default expiration, preserving locked worktrees.
func WorktreePrune(ctx context.Context, repo string) error {
	_, err := run(ctx, repo, false, "worktree", "prune")
	return err
}

// CheckoutDetached switches to a resolved commit without discarding changes or overwriting ignored files.
func CheckoutDetached(ctx context.Context, dir, revision string) error {
	tip, err := RevParse(ctx, dir, revision+"^{commit}")
	if err != nil {
		return err
	}
	_, err = run(ctx, dir, false, "checkout", "--detach", "--no-overwrite-ignore", tip, "--")
	return err
}
