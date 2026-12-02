package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

var (
	// gitWaitDelay bounds how long a cancelled git call may hold its output pipes open before being abandoned.
	gitWaitDelay = 5 * time.Second
	// probeTimeout bounds read-only git and OS process probes.
	probeTimeout = 30 * time.Second
)

// ShortOID is the 8-char form of an object id used in progress lines.
func ShortOID(oid string) string {
	if len(oid) > 8 {
		return oid[:8]
	}
	return oid
}

// PinBase sets (or with clear, removes) the current branch's status-line diff base; ref must name a commit.
func PinBase(cwd, ref string, clear bool) (branch string, err error) {
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	out, err := gitCmd(ctx, "-C", cwd, "symbolic-ref", "--quiet", "--short", "HEAD").Output()
	if err != nil {
		return "", errors.New("not on a branch")
	}
	branch = strings.TrimSpace(string(out))
	if clear {
		return branch, setBranchConfig(cwd, branch, "claudeBase", "")
	}
	if strings.HasPrefix(ref, "-") {
		return branch, fmt.Errorf("invalid ref %q", ref)
	}
	if err := gitCmd(ctx, "-C", cwd, "rev-parse", "--verify", "--quiet", ref+"^{commit}").Run(); err != nil {
		return branch, fmt.Errorf("%q is not a commit", ref)
	}
	return branch, setBranchConfig(cwd, branch, "claudeBase", ref)
}

func setBranchConfig(dir, branch, key, value string) error {
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	name := "branch." + branch + "." + key
	args := []string{"-C", dir, "config", name, value}
	if value == "" {
		args = []string{"-C", dir, "config", "--unset", name}
	}
	out, err := gitCmd(ctx, args...).CombinedOutput()
	var exit *exec.ExitError
	unsetMissing := value == "" && errors.As(err, &exit) && exit.ExitCode() == 5 // 5: key was not set
	if err != nil && !unsetMissing {
		return fmt.Errorf("git config %s: %v: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// gitEnv returns os.Environ() with per-repo GIT_* overrides stripped, plus extra.
func gitEnv(extra ...string) []string {
	env := proc.ValuesFromEnv(os.Environ())
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_PREFIX"} {
		delete(env, k)
	}
	return env.Merge(proc.ValuesFromEnv(extra)).Env()
}

var runGit = func(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	cmd := gitCmd(ctx, append([]string{"-C", dir}, args...)...)
	cmd.Env = proc.ValuesFromEnv(cmd.Env).Merge(proc.ValuesFromEnv(extraEnv)).Env()
	return cmd.Output()
}

func gitTimeoutCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), probeTimeout)
}

func gitErrorDetail(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return strings.TrimSpace(string(ee.Stderr))
	}
	return err.Error()
}

func asExitErr(err error) (int, bool) {
	type exitCoder interface{ ExitCode() int }
	if ee, ok := err.(exitCoder); ok {
		return ee.ExitCode(), true
	}
	return 0, false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func nameSet(names []string) map[string]bool {
	set := map[string]bool{}
	for _, n := range names {
		if n != "" {
			set[n] = true
		}
	}
	return set
}

func gitNames(ctx context.Context, main string, args ...string) ([]string, error) {
	out, err := gitCmd(ctx, append([]string{"-C", main}, args...)...).Output()
	if err != nil {
		return nil, err
	}
	var names []string
	for f := range strings.SplitSeq(string(out), "\x00") {
		if f != "" {
			names = append(names, f)
		}
	}
	return names, nil
}

func gitDirFromPath(path string) (string, error) {
	dotGit := filepath.Join(path, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return dotGit, nil
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return "", err
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return "", fmt.Errorf("%s: no gitdir: line", dotGit)
	}
	dir := strings.TrimSpace(rest)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(path, dir)
	}
	return filepath.Clean(dir), nil
}

func commonDirOf(gitDir string) string {
	data, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return gitDir
	}
	common := strings.TrimSpace(string(data))
	if !filepath.IsAbs(common) {
		common = filepath.Join(gitDir, common)
	}
	return common
}

func gitDirsFromFiles(path string) (string, string, bool) {
	gd, err := gitDirFromPath(path)
	if err != nil {
		return "", "", false
	}
	return gd, commonDirOf(gd), true
}

func gitDirsOf(ctx context.Context, path string) (gitDir, commonDir string, err error) {
	if ctx.Err() == nil && !hasGitOverrideEnv() {
		if gd, common, ok := gitDirsFromFiles(path); ok {
			return gd, common, nil
		}
	}
	out, err := runGit(ctx, path, nil, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		return "", "", fmt.Errorf("git dirs in %s: %w", path, err)
	}
	gitDir, commonDir, ok := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if !ok {
		return "", "", fmt.Errorf("git dirs in %s: unexpected rev-parse output %q", path, out)
	}
	return gitDir, commonDir, nil
}

func readHEAD(dest string) (ref, sha string, ok bool) {
	gitDir, err := gitDirFromPath(dest)
	if err != nil {
		return "", "", false
	}
	data, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return "", "", false
	}
	text := strings.TrimSpace(string(data))
	if r, isRef := strings.CutPrefix(text, "ref: "); isRef {
		return r, "", true
	}
	return "", text, isHexSHA(text)
}

func isHexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

func noLooseRef(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, syscall.EISDIR)
}

func refExists(common, ref string) (exists, known bool) {
	if _, err := os.Stat(filepath.Join(common, "reftable")); !os.IsNotExist(err) {
		return false, false
	}
	data, err := os.ReadFile(filepath.Join(common, filepath.FromSlash(ref)))
	if err == nil {
		return true, isHexSHA(strings.TrimSpace(string(data)))
	}
	if !noLooseRef(err) {
		return false, false
	}
	packed, err := os.ReadFile(filepath.Join(common, "packed-refs"))
	if os.IsNotExist(err) {
		return false, true
	}
	if err != nil {
		return false, false
	}
	return slices.ContainsFunc(strings.Split(string(packed), "\n"), func(l string) bool {
		_, name, found := strings.Cut(l, " ")
		return found && name == ref
	}), true
}

func refSHA(common, ref string) string {
	if _, err := os.Stat(filepath.Join(common, "reftable")); !os.IsNotExist(err) {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(common, filepath.FromSlash(ref)))
	if err == nil {
		if loose := strings.TrimSpace(string(data)); isHexSHA(loose) {
			return loose
		}
		return ""
	}
	if !noLooseRef(err) {
		return ""
	}
	packed, err := os.ReadFile(filepath.Join(common, "packed-refs"))
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(packed)) {
		if sha, name, found := strings.Cut(strings.TrimSpace(line), " "); found && name == ref && isHexSHA(sha) {
			return sha
		}
	}
	return ""
}

func headSHAFromFiles(dest string) string {
	ref, sha, ok := readHEAD(dest)
	if !ok || ref == "" {
		return sha
	}
	gitDir, err := gitDirFromPath(dest)
	if err != nil {
		return ""
	}
	return refSHA(commonDirOf(gitDir), ref)
}

func headOfContext(ctx context.Context, dest string) (string, error) {
	if ctx.Err() == nil && !hasGitOverrideEnv() {
		if sha := headSHAFromFiles(dest); sha != "" {
			return sha, nil
		}
	}
	out, err := gitCmd(ctx, "-C", dest, "rev-parse", "HEAD").Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("resolve HEAD in %s: %w", dest, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func headOf(dest string) string {
	if sha := headSHAFromFiles(dest); sha != "" {
		return sha
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	head, _ := headOfContext(ctx, dest)
	return head
}

func currentWorktreeBranch(dest string) (string, error) {
	if ref, sha, ok := readHEAD(dest); ok {
		if branch, isBranch := strings.CutPrefix(ref, "refs/heads/"); isBranch || sha != "" {
			return branch, nil
		}
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	out, err := gitCmd(ctx, "-C", dest, "branch", "--show-current").Output()
	return strings.TrimSpace(string(out)), err
}

func branchExists(main, branch string) bool {
	if gitDir, err := gitDirFromPath(main); err == nil {
		if exists, known := refExists(commonDirOf(gitDir), "refs/heads/"+branch); known {
			return exists
		}
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	return gitCmd(ctx, "-C", main, "show-ref", "--verify", "--quiet", "refs/heads/"+branch).Run() == nil
}

func isMainCheckout(repo *Repo, dest string) bool {
	d, err1 := filepath.EvalSymlinks(dest)
	m, err2 := filepath.EvalSymlinks(repo.Main)
	return err1 != nil || err2 != nil || d == m
}

func markerExists(gitDir, name string) (bool, error) {
	_, err := os.Stat(filepath.Join(gitDir, name))
	switch {
	case err == nil:
		return true, nil
	case os.IsNotExist(err):
		return false, nil
	default:
		return false, err
	}
}

var opMarkers = []struct{ marker, op string }{
	{"rebase-merge", "rebase"}, {"rebase-apply", "rebase"},
	{"MERGE_HEAD", "merge"}, {"CHERRY_PICK_HEAD", "cherry-pick"},
	{"REVERT_HEAD", "revert"}, {"BISECT_LOG", "bisect"},
}

func inProgressOp(ctx context.Context, path, gitDir string) (op string, found bool, err error) {
	if gitDir == "" {
		if gitDir, _, err = gitDirsOf(ctx, path); err != nil {
			return "", false, err
		}
	}
	for _, m := range opMarkers {
		exists, statErr := markerExists(gitDir, m.marker)
		if statErr != nil {
			return "", false, fmt.Errorf("check %s in %s: %w", m.marker, gitDir, statErr)
		}
		if exists {
			return m.op, true, nil
		}
	}
	return "", false, nil
}

func isLockedAt(gitDir string) (bool, error) { return markerExists(gitDir, "locked") }

func inUseReason(dest string, in func(string) ([]Proc, error)) string {
	reason, err := inUseBy(dest, in)
	if err != nil {
		return "in-use check failed: " + err.Error()
	}
	return reason
}

func lockReason(locked bool, err error) string {
	if err != nil {
		return "lock check failed: " + err.Error()
	}
	if locked {
		return "worktree is locked"
	}
	return ""
}

func cleanBusyReason(dest, knownGitDir string, in func(string) ([]Proc, error)) (gitDir, reason string) {
	if reason := inUseReason(dest, in); reason != "" {
		return "", reason
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	gitDir = knownGitDir
	if gitDir == "" {
		var err error
		if gitDir, err = gitDirFromPath(dest); err != nil {
			if gitDir, _, err = gitDirsOf(ctx, dest); err != nil {
				return "", "lock check failed: " + err.Error()
			}
		}
	}
	if reason := lockReason(isLockedAt(gitDir)); reason != "" {
		return "", reason
	}
	if op, found, err := inProgressOp(ctx, dest, gitDir); err != nil {
		return "", "operation check failed: " + err.Error()
	} else if found {
		return "", op + " in progress"
	}
	return gitDir, ""
}

func laneFiles(ctx context.Context, dir, a, b string) ([]string, error) {
	out, err := runGit(ctx, dir, nil, "--literal-pathspecs", "diff", "--name-only", "-z", "--no-renames",
		"--ignore-submodules=none", a, b, "--")
	if err != nil {
		return nil, fmt.Errorf("git diff --name-only %s..%s: %w", ShortOID(a), ShortOID(b), err)
	}
	return textutil.SplitNUL(string(out)), nil
}

func laneContentIn(ctx context.Context, main, laneHead, collectorHead, base string) (string, error) {
	if laneHead == "" || collectorHead == "" {
		return "(no head)", errors.New("lane or batch head unknown")
	}
	if base == "" {
		mb, err := runGit(ctx, main, nil, "merge-base", "HEAD", laneHead)
		if err != nil {
			return "(merge-base)", err
		}
		base = strings.TrimSpace(string(mb))
	}
	files, err := laneFiles(ctx, main, base, laneHead)
	if err != nil {
		return "(diff)", err
	}
	if len(files) == 0 {
		return "", nil
	}
	differ, err := gitNames(ctx, main, "diff", "--no-renames", "--ignore-submodules=none", "--name-only", "-z", laneHead, collectorHead)
	if err != nil {
		return "(diff)", err
	}
	set := nameSet(differ)
	for _, f := range files {
		if set[f] {
			return f, nil
		}
	}
	return "", nil
}

func commitDirtIn(ctx context.Context, dir, name string) error {
	dirty, err := changedPaths(ctx, dir)
	if err != nil {
		return err
	}
	added, err := untrackedPaths(ctx, dir)
	if err != nil {
		return err
	}
	if len(added) > 0 {
		if out, err := runGit(ctx, dir, nil, append([]string{"--literal-pathspecs", "add", "--"}, added...)...); err != nil {
			return fmt.Errorf("stage the lane's new files: %w (%s)", err, firstNonEmpty(gitErrorDetail(err), string(out)))
		}
	}
	if len(dirty) == 0 && len(added) == 0 {
		return nil
	}
	msg := "chore: uncommitted work in lane " + name + " at land"
	if out, err := runGit(ctx, dir, nil, "commit", "-a", "-q", "--no-verify", "-m", msg); err != nil {
		return fmt.Errorf("commit the lane's uncommitted files: %w (%s)", err, firstNonEmpty(gitErrorDetail(err), string(out)))
	}
	return nil
}

func changedPaths(ctx context.Context, worktreePath string) ([]string, error) {
	out, err := runGit(ctx, worktreePath, nil, "status", "--porcelain", "--ignore-submodules=none", "--untracked-files=no")
	if err != nil {
		return nil, fmt.Errorf("git status in %s: %w", worktreePath, err)
	}
	var result []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if len(line) < 4 {
			continue
		}
		result = append(result, strings.TrimSpace(line[3:]))
	}
	return result, nil
}

func untrackedPaths(ctx context.Context, lane string) ([]string, error) {
	out, err := runGit(ctx, lane, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fmt.Errorf("git ls-files in %s: %w", lane, err)
	}
	var res []string
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" {
			res = append(res, p)
		}
	}
	return res, nil
}
