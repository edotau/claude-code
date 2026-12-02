// Package live advances checked-out worktrees across fast-forward commits without touching refs/stash.
package live

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// Sentinel errors returned by Advance when the target cannot fast-forward or moved concurrently.
var (
	ErrNotFastForward = errors.New("live: target cannot fast-forward")
	ErrTargetMoved    = errors.New("live: target head moved")
)

// Report summarizes the outcome of advancing a live worktree checkout.
type Report struct {
	WorktreePath      string
	BeforeOID         string
	AfterOID          string
	UsedStash         bool
	StashOID          string
	MergedDirty       []string
	ConflictPaths     []string
	BackedUpUntracked map[string]string
}

// FindCheckout returns the worktree path currently checked out on targetBranch, if any.
func FindCheckout(ctx context.Context, g *gitx.Runner, targetBranch string) (worktreePath string, found bool, err error) {
	if g == nil {
		return "", false, errors.New("live: nil git runner")
	}
	want := strings.TrimPrefix(strings.TrimSpace(targetBranch), "refs/heads/")
	if want == "" {
		return "", false, nil
	}
	entries, err := g.WorktreeList(ctx)
	if err != nil {
		return "", false, err
	}
	for _, e := range entries {
		if !e.Bare && !e.Detached && e.Branch == want {
			return e.Path, true, nil
		}
	}
	return "", false, nil
}

// Advance fast-forwards worktreePath from expectedHeadOID to newCommitOID, preserving dirty work.
func Advance(ctx context.Context, worktreePath, expectedHeadOID, newCommitOID string) (Report, error) {
	g := gitx.New(worktreePath)
	if err := verifyHead(ctx, g, expectedHeadOID); err != nil {
		return Report{}, err
	}
	rep := Report{WorktreePath: worktreePath, BeforeOID: expectedHeadOID, AfterOID: newCommitOID}
	if expectedHeadOID == newCommitOID {
		return rep, nil
	}
	err := mergeFFOnly(ctx, g, newCommitOID)
	if err == nil {
		return rep, nil
	}
	if ok, ancErr := g.IsAncestor(ctx, expectedHeadOID, newCommitOID); ancErr == nil && !ok {
		return Report{}, ErrNotFastForward
	}
	if isNotFastForwardErr(err) {
		return Report{}, ErrNotFastForward
	}
	if !isDirtyOverwriteErr(err) {
		return Report{}, err
	}
	return advanceWithStash(ctx, g, rep)
}

func verifyHead(ctx context.Context, g *gitx.Runner, expectedHeadOID string) error {
	head, err := g.RevParse(ctx, "HEAD")
	if err != nil {
		return err
	}
	if head != strings.TrimSpace(expectedHeadOID) {
		return ErrTargetMoved
	}
	return nil
}

func mergeFFOnly(ctx context.Context, g *gitx.Runner, newCommitOID string) error {
	_, err := g.Write(ctx, "merge", "--ff-only", "--no-edit", newCommitOID)
	return err
}

func isNotFastForwardErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not possible to fast-forward") ||
		strings.Contains(msg, "not something we can merge")
}

func isDirtyOverwriteErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "would be overwritten by merge") ||
		strings.Contains(msg, "not uptodate") ||
		strings.Contains(msg, "up to date") ||
		strings.Contains(msg, "unmerged") ||
		strings.Contains(msg, "local changes")
}

type overlapSet struct {
	tracked   []string
	untracked []string
}

func findOverlaps(ctx context.Context, g *gitx.Runner, fromOID, toOID string) (overlapSet, error) {
	landed, err := g.DiffNames(ctx, fromOID, toOID)
	if err != nil {
		return overlapSet{}, err
	}
	status, err := g.StatusV2(ctx)
	if err != nil {
		return overlapSet{}, err
	}
	return intersectDirty(landed, status), nil
}

func intersectDirty(landed []string, status []gitx.StatusEntry) overlapSet {
	var res overlapSet
	for _, st := range status {
		if !pathOverlaps(st.Path, landed) {
			continue
		}
		if st.XY == "??" || st.XY == "!!" {
			res.untracked = append(res.untracked, st.Path)
		} else {
			res.tracked = append(res.tracked, st.Path)
		}
	}
	res.tracked = dedupSorted(res.tracked)
	res.untracked = dedupSorted(res.untracked)
	return res
}

func dedupSorted(paths []string) []string {
	slices.Sort(paths)
	return slices.Compact(paths)
}

func pathOverlaps(dirtyPath string, landed []string) bool {
	rel := strings.TrimSuffix(dirtyPath, "/")
	for _, lp := range landed {
		if rel == lp ||
			strings.HasPrefix(rel, lp+"/") ||
			strings.HasPrefix(lp, rel+"/") {
			return true
		}
	}
	return false
}

func advanceWithStash(ctx context.Context, g *gitx.Runner, rep Report) (Report, error) {
	ov, err := findOverlaps(ctx, g, rep.BeforeOID, rep.AfterOID)
	if err != nil {
		return Report{}, err
	}
	stashOID, err := createUnreferencedStash(ctx, g)
	if err != nil {
		return Report{}, err
	}
	if stashOID != "" {
		rep.UsedStash = true
		rep.StashOID = stashOID
	}
	backups, backupDir, err := backupUntracked(ctx, g, ov.untracked)
	if err != nil {
		return Report{}, err
	}
	if len(backups) > 0 {
		rep.BackedUpUntracked = backups
	}
	if err := cleanAndMergeFF(ctx, g, stashOID != "", rep.AfterOID); err != nil {
		restoreErr := restoreOnMergeFailure(ctx, g, stashOID, backups, backupDir)
		if isNotFastForwardErr(err) {
			return Report{}, errors.Join(ErrNotFastForward, restoreErr)
		}
		return Report{}, errors.Join(err, restoreErr)
	}
	return finishStashApply(ctx, g, rep, ov.tracked)
}

func createUnreferencedStash(ctx context.Context, g *gitx.Runner) (string, error) {
	out, err := g.Write(ctx, "stash", "create")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func cleanAndMergeFF(ctx context.Context, g *gitx.Runner, hasStash bool, targetOID string) error {
	if hasStash {
		if _, err := g.Write(ctx, "reset", "--hard", "HEAD"); err != nil {
			return err
		}
	}
	return mergeFFOnly(ctx, g, targetOID)
}

func restoreOnMergeFailure(ctx context.Context, g *gitx.Runner, stashOID string, backups map[string]string, backupDir string) error {
	var errs []error
	if stashOID != "" {
		if _, err := g.Write(ctx, "stash", "apply", "--index", stashOID); err != nil {
			errs = append(errs, fmt.Errorf("live: restore stash %s: %w", stashOID, err))
		}
	}
	allRestored := true
	for rel, src := range backups {
		dst := filepath.Join(g.Dir, filepath.FromSlash(rel))
		if err := movePath(src, dst); err != nil {
			allRestored = false
			errs = append(errs, fmt.Errorf("live: restore untracked %s: %w", rel, err))
		}
	}
	if backupDir != "" && allRestored {
		if err := os.RemoveAll(backupDir); err != nil {
			errs = append(errs, fmt.Errorf("live: remove backup dir %s: %w", backupDir, err))
		}
	}
	return errors.Join(errs...)
}

func finishStashApply(ctx context.Context, g *gitx.Runner, rep Report, tracked []string) (Report, error) {
	if rep.StashOID == "" {
		return rep, nil
	}
	applyErr := applyStashOID(ctx, g, rep.StashOID)
	if applyErr == nil {
		rep.MergedDirty = slices.Clone(tracked)
		return rep, nil
	}
	conflicts, err := unmergedPaths(ctx, g)
	if err != nil {
		return Report{}, err
	}
	if len(conflicts) == 0 {
		return rep, applyErr
	}
	rep.ConflictPaths = conflicts
	rep.MergedDirty = excludePaths(tracked, conflicts)
	return rep, nil
}

func applyStashOID(ctx context.Context, g *gitx.Runner, stashOID string) error {
	_, err := g.Write(ctx, "stash", "apply", "--index", stashOID)
	if err == nil {
		return nil
	}
	if isIndexConflictErr(err) {
		_, err = g.Write(ctx, "stash", "apply", stashOID)
	}
	return err
}

func isIndexConflictErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "conflicts in index") || strings.Contains(msg, "try without --index")
}

func unmergedPaths(ctx context.Context, g *gitx.Runner) ([]string, error) {
	out, err := g.Read(ctx, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	return dedupSorted(textutil.SplitNUL(string(out))), nil
}

func excludePaths(paths, drop []string) []string {
	if len(paths) == 0 {
		return nil
	}
	var kept []string
	for _, p := range paths {
		if !slices.Contains(drop, p) {
			kept = append(kept, p)
		}
	}
	return kept
}

func backupUntracked(ctx context.Context, g *gitx.Runner, untracked []string) (map[string]string, string, error) {
	if len(untracked) == 0 {
		return nil, "", nil
	}
	baseDir, err := g.GitPath(ctx, "live-backups")
	if err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return nil, "", fmt.Errorf("live: create backup root: %w", err)
	}
	backupDir, err := os.MkdirTemp(baseDir, "untracked-*")
	if err != nil {
		return nil, "", fmt.Errorf("live: create backup dir: %w", err)
	}
	backups, err := moveUntrackedFiles(g.Dir, backupDir, untracked)
	if err != nil {
		restoreErr := restoreOnMergeFailure(ctx, g, "", backups, backupDir)
		return nil, "", errors.Join(err, restoreErr)
	}
	return backups, backupDir, nil
}

func moveUntrackedFiles(worktreeDir, backupDir string, untracked []string) (map[string]string, error) {
	backups := make(map[string]string, len(untracked))
	for _, rawRel := range untracked {
		rel := strings.TrimSuffix(rawRel, "/")
		src := filepath.Join(worktreeDir, filepath.FromSlash(rel))
		dst := filepath.Join(backupDir, filepath.FromSlash(rel))
		if err := movePath(src, dst); err != nil {
			return backups, fmt.Errorf("live: backup untracked %s: %w", rel, err)
		}
		backups[rel] = dst
	}
	return backups, nil
}

func movePath(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyFileToBackup(src, dst); err != nil {
		return err
	}
	return os.RemoveAll(src)
}

func copyFileToBackup(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("non-regular file %s", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	return errors.Join(copyErr, closeErr)
}
