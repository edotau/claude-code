// Package seed provides Copy-on-Write worktree seeding, .worktreeinclude resolution, venv fixup, and port allocation.
package seed

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// defaultFallbackNames lists paths checked when .worktreeinclude is absent.
var defaultFallbackNames = []string{".env", ".venv", "venv"}

// IncludePaths resolves gitignored paths to seed from .worktreeinclude or the default .env/.venv/venv fallback.
func IncludePaths(ctx context.Context, mainDir string) ([]string, error) {
	absMain, err := filepath.Abs(mainDir)
	if err != nil {
		return nil, err
	}
	incFile := filepath.Join(absMain, ".worktreeinclude")
	if info, err := os.Lstat(incFile); err == nil && !info.IsDir() {
		if info.Mode()&fs.ModeSymlink != 0 && !safeSymlink(absMain, incFile) {
			return nil, errors.New("worktreeinclude escapes mainDir")
		}
		return includeFromSpec(ctx, absMain)
	}
	return defaultIncludes(ctx, absMain)
}

// includeFromSpec intersects all gitignored untracked paths with .worktreeinclude matches and collapses directories.
func includeFromSpec(ctx context.Context, absMain string) ([]string, error) {
	allIgnored, err := gitLsIgnored(ctx, absMain, "--exclude-standard")
	if err != nil {
		return nil, err
	}
	matched, err := gitLsIgnored(ctx, absMain, "--exclude-from=.worktreeinclude")
	if err != nil {
		return nil, err
	}
	ignoredSet := make(map[string]struct{}, len(allIgnored))
	for _, p := range allIgnored {
		ignoredSet[p] = struct{}{}
	}
	var raw []string
	for _, p := range matched {
		if _, ok := ignoredSet[p]; ok && validRelPath(absMain, p) {
			raw = append(raw, p)
		}
	}
	return collapseDirs(raw), nil
}

// defaultIncludes returns present and gitignored entries from defaultFallbackNames.
func defaultIncludes(ctx context.Context, absMain string) ([]string, error) {
	var out []string
	for _, name := range defaultFallbackNames {
		full := filepath.Join(absMain, name)
		if _, err := os.Lstat(full); err != nil {
			continue
		}
		if !validRelPath(absMain, name) {
			continue
		}
		ignored, err := isGitIgnored(ctx, absMain, name)
		if err != nil {
			return nil, err
		}
		if ignored {
			out = append(out, name)
		}
	}
	return out, nil
}

// gitLsIgnored runs git ls-files -z -o -i with the given exclude flag and GIT_OPTIONAL_LOCKS=0.
func gitLsIgnored(ctx context.Context, dir, excludeFlag string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "ls-files", "-z", "-o", "-i", excludeFlag)
	cmd.Env = gitNoLockEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files %s: %w", excludeFlag, err)
	}
	var paths []string
	for entry := range strings.SplitSeq(string(out), "\x00") {
		entry = strings.TrimSuffix(entry, "/")
		if entry != "" {
			paths = append(paths, filepath.FromSlash(entry))
		}
	}
	return paths, nil
}

// isGitIgnored reports whether relPath is ignored by git in dir.
func isGitIgnored(ctx context.Context, dir, relPath string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "check-ignore", "-q", relPath)
	cmd.Env = gitNoLockEnv()
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git check-ignore %s: %w", relPath, err)
}

// gitNoLockEnv returns the environment with GIT_* overrides scrubbed and GIT_OPTIONAL_LOCKS=0 set.
func gitNoLockEnv() []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "GIT_")
	})
	return append(env, "GIT_OPTIONAL_LOCKS=0")
}

// validRelPath checks that rel does not traverse upward or escape absMain via symlinks.
func validRelPath(absMain, rel string) bool {
	if !isSafeRel(rel) {
		return false
	}
	return safeTreeSymlinks(absMain, filepath.Join(absMain, rel))
}

// isSafeRel rejects empty paths, absolute paths, and any ".." path traversal segments.
func isSafeRel(rel string) bool {
	if rel == "" || filepath.IsAbs(rel) {
		return false
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return false
	}
	return !slices.Contains(strings.Split(filepath.ToSlash(rel), "/"), "..")
}

// safeTreeSymlinks verifies that path and any symlinks inside it stay within absMain.
func safeTreeSymlinks(absMain, target string) bool {
	if !withinDir(absMain, target) {
		return false
	}
	info, err := os.Lstat(target)
	if err != nil {
		return false
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return safeSymlink(absMain, target)
	}
	if !info.IsDir() {
		return true
	}
	ok := true
	_ = filepath.WalkDir(target, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&fs.ModeSymlink != 0 && !safeSymlink(absMain, p) {
			ok = false
			return filepath.SkipAll
		}
		return nil
	})
	return ok
}

// safeSymlink checks that a symlink's target resolves within absMain.
func safeSymlink(absMain, linkPath string) bool {
	dest, err := os.Readlink(linkPath)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(filepath.Dir(linkPath), dest)
	}
	realMain, err := filepath.EvalSymlinks(absMain)
	if err != nil {
		realMain = absMain
	}
	if !withinDir(absMain, dest) && !withinDir(realMain, dest) {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(linkPath); err == nil {
		return withinDir(realMain, resolved) || withinDir(absMain, resolved)
	}
	return true
}

// withinDir reports whether target is equal to or nested inside base.
func withinDir(base, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// collapseDirs sorts paths and removes entries already covered by an ancestor path.
func collapseDirs(paths []string) []string {
	slices.Sort(paths)
	paths = slices.Compact(paths)
	var out []string
	sep := string(filepath.Separator)
	for _, p := range paths {
		if len(out) > 0 && strings.HasPrefix(p, out[len(out)-1]+sep) {
			continue
		}
		out = append(out, p)
	}
	return out
}
