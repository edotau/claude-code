package worktree

import (
	"context"
	"fmt"
	"strings"
)

// commitLaneDirt commits the lane's edits and new unignored files in one commit so the land carries them.
func commitLaneDirt(ctx context.Context, repo *Repo, req LandRequest, dryRun bool) error {
	lane, err := resolveWorktree(ctx, repo, req.Name)
	if err != nil {
		return nil // Preflight reports an unknown lane
	}
	gitDir, _, err := gitDirsOf(ctx, lane)
	if err != nil {
		return nil
	}
	if issue, err := inProgressIssue(ctx, lane, gitDir); err != nil || issue != nil {
		return err // a lane mid-operation is left to the plan's in-progress issue
	}
	dirty, err := stageLaneDirt(ctx, lane, dryRun)
	if err != nil || len(dirty) == 0 {
		return err
	}
	if dryRun {
		fmt.Fprintf(req.Out, "would commit %d uncommitted lane files before landing\n", len(dirty))
		return nil
	}
	msg := "chore: uncommitted work in lane " + req.Name + " at land"
	if out, err := runGit(ctx, lane, nil, "commit", "-a", "-q", "--no-verify", "-m", msg); err != nil {
		return fmt.Errorf("commit the lane's uncommitted files: %w (%s)", err, firstNonEmpty(gitErrorDetail(err), string(out)))
	}
	fmt.Fprintf(req.Out, "committed:  %d uncommitted lane files in %s before landing\n", len(dirty), lane)
	return nil
}

// stageLaneDirt lists the lane's changed and new unignored files; it stages new ones (commit -a skips them).
func stageLaneDirt(ctx context.Context, lane string, dryRun bool) ([]string, error) {
	dirty, err := changedPaths(ctx, lane)
	if err != nil {
		return nil, err
	}
	added, err := untrackedPaths(ctx, lane)
	if err != nil || len(added) == 0 || dryRun {
		return append(dirty, added...), err
	}
	if out, err := runGit(ctx, lane, nil, append([]string{"--literal-pathspecs", "add", "--"}, added...)...); err != nil {
		return nil, fmt.Errorf("stage the lane's new files: %w (%s)", err, firstNonEmpty(gitErrorDetail(err), string(out)))
	}
	return append(dirty, added...), nil
}

// untrackedPaths lists the lane's new files that .gitignore does not exclude.
func untrackedPaths(ctx context.Context, lane string) ([]string, error) {
	out, err := runGit(ctx, lane, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fmt.Errorf("git ls-files in %s: %w", lane, err)
	}
	var paths []string
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}
