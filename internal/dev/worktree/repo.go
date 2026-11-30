// Package worktree is the lifecycle for ~/worktrees/<repo>/<name>: identity, list, create/clean, land, agent resolve.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// gitFatalExit is the exit status git uses for "fatal:" errors such as running outside a repository.
const gitFatalExit = 128

// Repo is a repository's canonical identity: the main checkout (never a linked worktree) and its worktree root.
type Repo struct {
	Main string
	// Root(Main): ~/worktrees/<basename(Main) without a leading dot>
	Root string
	// Legacy is the dotted root older versions used (~/worktrees/.claude); "" when Main's name has no leading dot.
	Legacy string
	// CommonDir is the absolute git common dir ResolveRepo saw; "" (a hand-built Repo) means look it up.
	CommonDir string
}

// worktreeRoot is ~/worktrees under the canonical home, so a symlinked $HOME still matches git's resolved paths.
func worktreeRoot() string {
	home, _ := os.UserHomeDir()
	home = paths.Canon(home)
	return filepath.Join(home, "worktrees")
}

// Root is repo main's own worktree root.
func Root(main string) string { return paths.LaneRoot(main) }

// legacyRoot is the pre-dot-strip root of main, "" when it equals Root.
func legacyRoot(main string) string {
	if legacy := filepath.Join(worktreeRoot(), filepath.Base(filepath.Clean(main))); legacy != Root(main) {
		return legacy
	}
	return ""
}

// holds reports whether dir is a worktree root of repo: Root, or the Legacy root where older lanes still live.
func (r *Repo) holds(dir string) bool {
	return paths.SamePath(dir, r.Root) || (r.Legacy != "" && paths.SamePath(dir, r.Legacy))
}

// gitCmd builds a git command with per-repo GIT_* environment variables scrubbed.
func gitCmd(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = gitEnv()
	// a cancelled call must not block on pipes a git child inherited
	cmd.WaitDelay = gitWaitDelay
	return cmd
}

// ResolveRepo resolves cwd (main, linked worktree or a subdirectory) to its identity via the absolute --git-common-dir.
func ResolveRepo(cwd string) (*Repo, error) {
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	out, err := gitCmd(ctx, "-C", cwd, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if code, isExit := asExitErr(err); isExit && code == gitFatalExit && ctx.Err() == nil && notARepo(err) {
		return nil, fmt.Errorf("%s is not inside a git repository", cwd)
	} else if err != nil {
		return nil, fmt.Errorf("git rev-parse in %s: %w", cwd, err)
	}
	return repoFromCommonDir(cwd, strings.TrimSpace(string(out)))
}

// notARepo reports whether a failed git call's stderr says the directory is not a repository.
func notARepo(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee) && strings.Contains(string(ee.Stderr), "not a git repository")
}

// repoFromCommonDir builds the Repo for an absolute git common dir, rejecting a bare or non-standard layout.
func repoFromCommonDir(cwd, commonDir string) (*Repo, error) {
	if filepath.Base(commonDir) != ".git" {
		return nil, fmt.Errorf("%s: bare or non-standard git layout is not supported", cwd)
	}
	if _, err := os.UserHomeDir(); err != nil {
		return nil, fmt.Errorf("%s: cannot place worktrees without a home directory (set HOME): %w", cwd, err)
	}
	main := paths.Canon(filepath.Dir(commonDir))
	if strings.Trim(filepath.Base(main), ".") == "" {
		return nil, fmt.Errorf("%s: a repository directory named only dots cannot hold worktrees; rename it", main)
	}
	return &Repo{Main: main, Root: Root(main), Legacy: legacyRoot(main), CommonDir: commonDir}, nil
}

// resolveWorktreeBounded returns where name lives under repo.Root, rejecting traversal, symlinks and collisions.
func resolveWorktreeBounded(repo *Repo, name string) (string, error) {
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	return resolveWorktree(ctx, repo, name)
}

func resolveWorktree(ctx context.Context, repo *Repo, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dest, err := checkWorktreeName(repo, name)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(dest)
	if err != nil {
		if os.IsNotExist(err) {
			// nothing there yet — the caller decides whether that's fine
			return dest, nil
		}
		return "", fmt.Errorf("inspect %s: %w", dest, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a symlink, refusing to treat it as a worktree", dest)
	}
	owns, err := ownsWorktree(ctx, repo, dest)
	if err != nil {
		return "", err
	}
	if !owns {
		return "", fmt.Errorf("%s exists but is not a worktree of %s (basename collision)", dest, repo.Main)
	}
	return dest, nil
}

// checkWorktreeName validates name and returns its destination under repo.Root, rejecting a live checkout root.
func checkWorktreeName(repo *Repo, name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return "", fmt.Errorf("worktree name %q is not usable: %s", name, nameRule(name))
	}
	dest := filepath.Join(repo.Root, name)
	if filepath.Dir(dest) != filepath.Clean(repo.Root) {
		return "", fmt.Errorf("worktree name %q escapes %s", name, repo.Root)
	}
	if err := rejectLiveCheckoutRoot(repo); err != nil {
		return "", err
	}
	if repo.Legacy != "" {
		old := filepath.Join(repo.Legacy, name)
		_, newErr := os.Lstat(dest)
		if _, oldErr := os.Lstat(old); oldErr == nil {
			if newErr == nil {
				return "", fmt.Errorf("worktree %q exists under both %s and %s; resolve the duplicate first", name, repo.Root, repo.Legacy)
			}
			return old, nil
		}
	}
	return dest, nil
}

// nameRule states the naming rule for a refused name and, when it has a usable form, suggests it.
func nameRule(name string) string {
	rule := `a name must be one path segment: no "/" or "\", and not empty, "." or ".."`
	fixed := strings.Trim(strings.NewReplacer("/", "-", `\`, "-").Replace(name), "-")
	if fixed == "" || fixed == "." || fixed == ".." {
		return rule
	}
	return fmt.Sprintf("%s; try %q", rule, fixed)
}

// rejectLiveCheckoutRoot refuses a repo.Root that is, or sits inside, repo.Main, resolving its longest EXISTING prefix.
func rejectLiveCheckoutRoot(repo *Repo) error {
	// Canon would skip every symlink while Root's basename does not exist yet
	rootCanon := paths.CanonDeep(repo.Root)
	mainCanon := paths.Canon(repo.Main)
	if paths.Within(rootCanon, mainCanon) {
		return fmt.Errorf("worktree root %s is the live main checkout %s (or inside it), refusing to use it", repo.Root, repo.Main)
	}
	return nil
}

// ownsWorktree reports whether dest is a worktree root sharing repo's common dir, never the live checkout or inside it.
func ownsWorktree(ctx context.Context, repo *Repo, dest string) (bool, error) {
	// a ~/worktrees/<repo> symlinked to main would let name "internal" resolve inside it
	destCanon := paths.Canon(dest)
	mainCanon := paths.Canon(repo.Main)
	if paths.Within(destCanon, mainCanon) {
		return false, fmt.Errorf("%s is the live main checkout %s (or inside it), not a worktree", dest, repo.Main)
	}
	wantCommon := paths.Canon(filepath.Join(repo.Main, ".git"))
	if ownsWorktreeFromFiles(ctx, dest, destCanon, wantCommon) {
		return true, nil
	}
	// Both identity paths belong to this ownership probe; failures retain the individual probe's diagnostics.
	out, probeErr := gitCmd(ctx, "-C", dest, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir").Output()
	if top, common, ok := strings.Cut(strings.TrimSpace(string(out)), "\n"); probeErr == nil && ok && !strings.Contains(common, "\n") {
		return paths.Canon(top) == destCanon && paths.Canon(common) == wantCommon, nil
	}
	return ownsWorktreeSplit(ctx, dest, destCanon, wantCommon)
}

func ownsWorktreeSplit(ctx context.Context, dest, destCanon, wantCommon string) (bool, error) {
	top, ok, err := revParseCanon(ctx, dest, "--show-toplevel")
	if err != nil || !ok || top != destCanon {
		// not a git repo is a collision, and a subdirectory of some checkout is not a worktree root
		return false, err
	}
	common, ok, err := revParseCanon(ctx, dest, "--git-common-dir")
	return ok && common == wantCommon, err
}

// ownsWorktreeFromFiles proves linked-worktree ownership from .git and admin files without spawning git.
func ownsWorktreeFromFiles(ctx context.Context, dest, destCanon, wantCommon string) bool {
	if ctx.Err() != nil || hasGitOverrideEnv() {
		return false
	}
	fi, err := os.Lstat(filepath.Join(dest, ".git"))
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	gd, err := gitDirFromPath(dest)
	if err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(gd, "HEAD")); err != nil {
		return false
	}
	if paths.Canon(commonDirOf(gd)) != wantCommon || !paths.Within(paths.Canon(gd), filepath.Join(wantCommon, "worktrees")) {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(gd, "gitdir"))
	return err == nil && paths.Canon(strings.TrimSpace(string(raw))) == filepath.Join(destCanon, ".git")
}

// revParseCanon runs `git rev-parse --path-format=absolute flag` in dir; ok is false when there is no repository.
func revParseCanon(ctx context.Context, dir, flag string) (path string, ok bool, err error) {
	out, err := gitCmd(ctx, "-C", dir, "rev-parse", "--path-format=absolute", flag).Output()
	if err != nil {
		if code, isExit := asExitErr(err); isExit && code == gitFatalExit && ctx.Err() == nil {
			return "", false, nil
		}
		return "", false, fmt.Errorf("git rev-parse %s in %s: %w", flag, dir, err)
	}
	return paths.Canon(strings.TrimSpace(string(out))), true, nil
}
