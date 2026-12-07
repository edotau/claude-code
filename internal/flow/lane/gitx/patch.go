package gitx

import (
	"context"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// DiffSince stages every change first so new, deleted, renamed and binary files reach the patch.
func DiffSince(ctx context.Context, worktree, base string) (string, error) {
	tip, err := RevParse(ctx, worktree, base+"^{commit}")
	if err != nil {
		return "", err
	}
	if _, err := run(ctx, worktree, false, "add", "-A"); err != nil {
		return "", err
	}
	// Fixed prefixes, rename detection and no drivers keep the bytes independent of the user's diff config.
	result, err := run(ctx, worktree, false, "diff", "--cached", "--binary", "--full-index", "-M", "--no-color",
		"--no-ext-diff", "--no-textconv", "--no-relative", "--src-prefix=a/", "--dst-prefix=b/", tip, "--")
	return string(result.Stdout), err
}

// ApplyResult keeps git's report; a patch that does not apply is data, not an execution error.
type ApplyResult struct {
	Applied bool   `json:"applied"`
	Output  string `json:"output,omitempty"`
}

// ApplyCheck reports whether patch applies cleanly to the index and checkout, changing neither.
func ApplyCheck(ctx context.Context, worktree, patch string) (ApplyResult, error) {
	return apply(ctx, worktree, patch, true, "--check", "--index")
}

// Apply3Way applies patch to the index and checkout; on conflict it leaves markers and unmerged entries behind.
func Apply3Way(ctx context.Context, worktree, patch string) (ApplyResult, error) {
	return apply(ctx, worktree, patch, false, "--3way", "--index")
}

func apply(ctx context.Context, worktree, patch string, readOnly bool, flags ...string) (ApplyResult, error) {
	args := append(append([]string{"apply"}, flags...), "-")
	result, err := runInput(ctx, worktree, readOnly, strings.NewReader(patch), args...)
	out := ApplyResult{Applied: err == nil, Output: string(result.Stdout) + string(result.Stderr)}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if err != nil && result.ExitCode > 0 {
		return out, nil
	}
	return out, err
}

// Commit records the staged index; hooks are skipped because the consolidator runs its own gate.
func Commit(ctx context.Context, worktree, message string) (string, error) {
	if _, err := run(ctx, worktree, false, "commit", "-q", "--no-verify", "-m", message); err != nil {
		return "", err
	}
	return RevParse(ctx, worktree, "HEAD^{commit}")
}

// Restore resets index and checkout to commit, which also drops files a failed apply added to the index.
func Restore(ctx context.Context, worktree, commit string) error {
	tip, err := RevParse(ctx, worktree, commit+"^{commit}")
	if err != nil {
		return err
	}
	_, err = run(ctx, worktree, false, "reset", "-q", "--hard", tip)
	return err
}

// Unmerged lists each path with unmerged index entries once, in git's path order.
func Unmerged(ctx context.Context, worktree string) ([]string, error) {
	records, err := proc.GitNUL(ctx, worktree, "--no-optional-locks", "ls-files", "-u", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, record := range records {
		_, name, ok := strings.Cut(record, "\t")
		if ok && (len(paths) == 0 || paths[len(paths)-1] != name) {
			paths = append(paths, name)
		}
	}
	return paths, nil
}
