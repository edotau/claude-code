package worktree

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// CreateOptions controls branch selection and diagnostics; nil Log discards them, zero Deadline leaves the add timeout.
type CreateOptions struct {
	Branch, Session string
	Base            string // start ref for a new branch, in place of the default base
	Log             io.Writer
	Deadline        time.Time
	Mark            func(leg string, start time.Time) // nil means no timing
}

func (o CreateOptions) mark(leg string, start time.Time) {
	if o.Mark != nil {
		o.Mark(leg, start)
	}
}

// Create makes or resumes name under repo.Root, reusing an existing branch when available.
func Create(repo *Repo, name string, opt CreateOptions) (string, error) {
	log := opt.Log
	if log == nil {
		log = io.Discard
	}
	type named struct {
		branch string
		err    error
	}
	checked := make(chan named, 1) // the ref-format fork overlaps the resolve below
	go func() {
		b, err := createBranchName(name, opt.Branch)
		checked <- named{b, err}
	}()
	dest, err := resolveWorktreeBounded(repo, name)
	if err != nil {
		return "", err
	}
	bn := <-checked
	if bn.err != nil {
		return "", bn.err
	}
	branch := bn.branch
	lockStart := time.Now()
	err = withCreateLock(repo, name, opt.Deadline, func() error {
		opt.mark("lock", lockStart)
		dest, err = createLocked(repo, name, dest, branch, opt, log)
		return err
	})
	if err != nil {
		return "", err
	}
	return dest, nil
}

// withCreateLock serializes creators of name; the kernel drops the lock when its holder dies, so a holder is live.
func withCreateLock(repo *Repo, name string, deadline time.Time, fn func() error) error {
	lockPath := operationPath(repo.Main, name) + ".create"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return err
	}
	wait := worktreeAddTimeout
	if !deadline.IsZero() {
		wait = max(0, min(wait, time.Until(deadline)-addRollbackReserve))
	}
	ran, err := paths.TryFileLock(lockPath, wait, fn)
	if err != nil {
		return err
	}
	if !ran {
		return fmt.Errorf("worktree %q: another create is still running", name)
	}
	return nil
}

// createLocked resumes or creates dest under the create lock, so an "initializing" marker here is from a dead creator.
func createLocked(repo *Repo, name, dest, branch string, opt CreateOptions, log io.Writer) (string, error) {
	if _, err := os.Stat(dest); err == nil {
		if !addInterrupted(dest) {
			if err := resumeLedger(repo, name, dest, opt.Session); err != nil {
				fmt.Fprintf(log, "worktree-create: warning: ledger: %v\n", err)
			}
			// `--worktree <name>` again resumes the checkout; resolveWorktreeBounded verified it's ours
			return dest, nil
		}
		fmt.Fprintf(log, "worktree-create: %s is a checkout that never finished; recreating\n", dest)
		// the branch may predate the add; the retry reuses it
		rollbackAdd(repo.Main, dest, branch, false)
	}
	if err := os.MkdirAll(repo.Root, 0o755); err != nil {
		return "", err
	}
	args, baseRef, baseSha, newBranch := worktreeAddArgs(repo.Main, dest, branch, opt.Base, log)
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	base, baseErr := baseSha, error(nil)
	var wg sync.WaitGroup
	if base == nil {
		wg.Go(func() {
			defer opt.mark("revparse", time.Now())
			base, baseErr = gitCmd(ctx, "-C", repo.Main, "rev-parse", "--verify", baseRef+"^{commit}").Output()
		})
	}
	addStart := time.Now()
	addErr := addWorktree(repo.Main, dest, branch, args, newBranch, opt.Deadline)
	opt.mark("add", addStart)
	wg.Wait()
	if addErr != nil {
		return "", addErr
	}
	if _, err := os.Stat(dest); err != nil {
		rollbackAdd(repo.Main, dest, branch, newBranch)
		return "", fmt.Errorf("git worktree add reported success but %s is missing: %w", dest, err)
	}
	defer opt.mark("finish", time.Now())
	finishCreate(createdLane{repo, name, dest, branch, baseRef, base, baseErr, newBranch}, opt.Session, log)
	return dest, nil
}

// createdLane is a worktree just added, with what its fork-point and ledger records come from.
type createdLane struct {
	repo               *Repo
	name, dest, branch string
	baseRef            string
	base               []byte
	baseErr            error
	newBranch          bool
}

// finishCreate overlaps seeding, the fork-point config and the ledger: they write different files.
func finishCreate(c createdLane, session string, log io.Writer) {
	var wg sync.WaitGroup
	var forkLog bytes.Buffer
	if c.newBranch {
		wg.Go(func() { recordForkPoint(c.repo.Main, c.branch, c.base, c.baseErr, &forkLog) })
	}
	var ledgerErr error
	if c.baseErr == nil {
		wg.Go(func() {
			ledgerErr = openLedger(c.repo.Main, c.name, ledgerInfo{
				Path: c.dest, Branch: c.branch, Base: strings.TrimSpace(string(c.base)), BaseRef: c.baseRef, Session: session,
			})
		})
	}
	seedWorktree(c.repo.Main, c.dest, log)
	wg.Wait()
	_, _ = log.Write(forkLog.Bytes())
	if c.baseErr != nil {
		fmt.Fprintf(log, "worktree-create: warning: ledger: resolve base: %v\n", c.baseErr)
	} else if ledgerErr != nil {
		fmt.Fprintf(log, "worktree-create: warning: ledger: %v\n", ledgerErr)
	}
}

// recordForkPoint stores a new branch's fork sha for the status line; a failure only warns.
func recordForkPoint(main, branch string, base []byte, baseErr error, log io.Writer) {
	if baseErr != nil {
		return
	}
	if err := setBranchConfig(main, branch, "claudeForkPoint", strings.TrimSpace(string(base))); err != nil {
		fmt.Fprintf(log, "worktree-create: warning: fork point: %v\n", err)
	}
}

// setBranchConfig sets branch.<branch>.<key> in the repo's git config; an empty value unsets it.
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

// worktreeAddTimeout bounds a checkout, which scales with repo size.
var worktreeAddTimeout = 45 * time.Second

// addRollbackReserve is the slice of the caller's deadline kept free so rollbackAdd runs before the caller is killed.
const addRollbackReserve = 10 * time.Second

// addWorktree runs `git worktree add`; a killed checkout is rolled back so a retry never resumes a partial tree.
func addWorktree(main, dest, branch string, args []string, newBranch bool, deadline time.Time) error {
	timeout := worktreeAddTimeout
	if !deadline.IsZero() {
		left := time.Until(deadline) - addRollbackReserve
		if left <= 0 {
			return errors.New("git worktree add: no time left before the hook deadline")
		}
		timeout = min(timeout, left)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := gitCmd(ctx, args...).CombinedOutput()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		rollbackAdd(main, dest, branch, newBranch)
	}
	return fmt.Errorf("git worktree add: %v: %s", err, strings.TrimSpace(string(out)))
}

// addInterrupted reports a checkout `git worktree add` never finished: git keeps it locked as "initializing".
func addInterrupted(dest string) bool {
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	gitDir, _, err := gitDirsOf(ctx, dest)
	if err != nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join(gitDir, "locked"))
	return err == nil && strings.TrimSpace(string(b)) == "initializing"
}

// rollbackAdd best-effort removes a worktree whose add was killed, plus the branch that add created.
func rollbackAdd(main, dest, branch string, newBranch bool) {
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	_ = gitCmd(ctx, "-C", main, "worktree", "remove", "--force", "--force", dest).Run()
	_ = os.RemoveAll(dest)
	_ = gitCmd(ctx, "-C", main, "worktree", "prune").Run()
	if newBranch {
		_ = gitCmd(ctx, "-C", main, "branch", "-D", branch).Run()
	}
}

// createBranchName is the branch a new worktree name gets: want, else worktree-<name>; it must be a valid ref name.
func createBranchName(name, want string) (string, error) {
	branch := want
	if branch == "" {
		branch = "worktree-" + name
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	if err := gitCmd(ctx, "check-ref-format", "--branch", branch).Run(); err != nil {
		// exit -1 is a signal kill, e.g. the timeout, not a bad name
		if code, isExit := asExitErr(err); !isExit || code < 1 {
			return "", fmt.Errorf("git check-ref-format %q: %w", branch, err)
		}
		return "", fmt.Errorf("%q is not a valid branch name; pass --branch <name>", branch)
	}
	return branch, nil
}

// worktreeAddArgs builds the `git worktree add` arguments, the start ref and whether it makes a branch.
func worktreeAddArgs(main, dest, branch, base string, log io.Writer) (args []string, baseRef string, baseSha []byte, newBranch bool) {
	args = []string{"-C", main, "worktree", "add", dest}
	if base != "" && !branchExists(main, branch) {
		return append(args, "--no-track", "-b", branch, base), base, nil, true
	}
	// the head probe only reads, so it overlaps the branch lookup; an existing branch drops it
	head := make(chan string, 1)
	go func() { head <- invokingHead(main) }()
	if branchExists(main, branch) {
		return append(args, branch), branch, nil, false
	}
	baseRef, baseSha = createBaseAt(main, log, <-head)
	// no upstream: branch -d checks merged into HEAD
	return append(args, "--no-track", "-b", branch, baseRef), baseRef, baseSha, true
}

func resumeLedger(repo *Repo, name, dest, session string) error {
	path := ledgerPath(repo.Main, name, time.Time{})
	if data, err := os.ReadFile(path); err == nil {
		if ledgerField(string(data), "Status") != "closed" {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	info, err := reopenInfo(repo, dest, session, ledgerGitTimeout)
	if err != nil {
		return err
	}
	return openLedger(repo.Main, name, info)
}

func createBase(main string, log io.Writer) string {
	ref, _ := createBaseAt(main, log, invokingHead(main))
	return ref
}

// createBaseAt is createBase given the head probe; a verified origin/HEAD also returns its sha.
func createBaseAt(main string, log io.Writer, head string) (string, []byte) {
	baseRef := "fresh"
	for _, path := range []string{
		filepath.Join(paths.ConfigDir(), "settings.json"),
		filepath.Join(main, ".claude", "settings.json"),
		filepath.Join(main, ".claude", "settings.local.json"),
	} {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		var settings struct {
			Worktree struct {
				BaseRef string `json:"baseRef"`
			} `json:"worktree"`
		}
		if err == nil {
			err = json.Unmarshal(data, &settings)
		}
		if err != nil {
			fmt.Fprintf(log, "worktree-create: warning: read %s: %v\n", path, err)
			continue
		}
		switch settings.Worktree.BaseRef {
		case "fresh", "head":
			baseRef = settings.Worktree.BaseRef
		}
	}
	if head != "HEAD" {
		return head, nil // run inside a collector: a lane starts at the collector's head, never at the default branch
	}
	if baseRef == "fresh" {
		return resolveOriginHead(main, head)
	}
	return head, nil
}

// resolveOriginHead resolves refs/remotes/origin/HEAD when main's ref files may hold it, else keeps head.
func resolveOriginHead(main, head string) (string, []byte) {
	if !mayHaveOriginHead(main) {
		return head, nil
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	out, err := gitCmd(ctx, "-C", main, "symbolic-ref", "refs/remotes/origin/HEAD").Output()
	if err != nil {
		return head, nil
	}
	ref := strings.TrimSpace(string(out))
	if sha, err := gitCmd(ctx, "-C", main, "rev-parse", "--verify", ref+"^{commit}").Output(); err == nil {
		return ref, sha // the query createLocked would repeat
	}
	return head, nil
}

// mayHaveOriginHead reports whether main's ref files might contain refs/remotes/origin/HEAD (true when unsure).
func mayHaveOriginHead(main string) bool {
	if hasGitOverrideEnv() {
		return true
	}
	gd, err := gitDirFromPath(main)
	if err != nil {
		return true
	}
	common := commonDirOf(gd)
	if _, err := os.Stat(filepath.Join(common, "reftable")); !os.IsNotExist(err) {
		return true
	}
	if _, err := os.Stat(filepath.Join(common, "refs", "remotes", "origin", "HEAD")); !os.IsNotExist(err) {
		return true
	}
	packed, err := os.ReadFile(filepath.Join(common, "packed-refs"))
	return (err != nil && !os.IsNotExist(err)) || strings.Contains(string(packed), "refs/remotes/origin/HEAD")
}

// invokingHead is the HEAD commit of the linked worktree the process runs in, else "HEAD" (the primary's).
func invokingHead(main string) string {
	cwd, err := os.Getwd()
	if err != nil {
		return "HEAD"
	}
	if head, ok := invokingHeadFromFiles(main, cwd); ok {
		return head
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	var mainDir, mainCommon string
	var mainErr error
	done := make(chan struct{})
	go func() { // both lookups only read
		defer close(done)
		mainDir, mainCommon, mainErr = gitDirsOf(ctx, main)
	}()
	dir, common, err := gitDirsOf(ctx, cwd)
	<-done
	if mainErr != nil || err != nil || common != mainCommon || dir == mainDir {
		return "HEAD"
	}
	out, err := gitCmd(ctx, "-C", cwd, "rev-parse", "--verify", "HEAD^{commit}").Output()
	if err != nil {
		return "HEAD"
	}
	return strings.TrimSpace(string(out))
}

// invokingHeadFromFiles is invokingHead from the .git entries when both are checkout roots; else ask git.
func invokingHeadFromFiles(main, cwd string) (string, bool) {
	mainDir, err := gitDirFromPath(main)
	if err != nil {
		return "", false
	}
	dir, err := gitDirFromPath(cwd)
	if err != nil {
		return "", false
	}
	if paths.Canon(dir) == paths.Canon(mainDir) || paths.Canon(commonDirOf(dir)) != paths.Canon(commonDirOf(mainDir)) {
		return "HEAD", true
	}
	if sha := headSHAFromFiles(cwd); sha != "" {
		return sha, true
	}
	return "", false
}

// branchExists reads the loose ref or packed-refs, asking git only when the files cannot answer (reftable, odd refs).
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

// CleanResult reports what Clean did, or would do under dryRun, to one worktree.
type CleanResult struct {
	Path          string
	Branch        string
	Removed       bool
	BranchDeleted bool
	// why cleanup was refused, or a forced clean's branch-delete failure when Removed is true
	Reason string
	// CleanAll only: the clean errored (Reason is the error) rather than being refused by policy
	Failed bool
	// files already identical on main when the lane was accepted by content, not ancestry or patches
	ContentFiles int
}

// Clean removes name's worktree only after a live recheck (unlocked, clean, merged, owned) under the lease; no force.
func Clean(repo *Repo, name string, dryRun bool) (CleanResult, error) {
	return cleanWithLog(repo, name, dryRun, os.Stderr)
}

// cleanWithLog is Clean with ledger warnings written to log (nil discards them).
func cleanWithLog(repo *Repo, name string, dryRun bool, log io.Writer) (CleanResult, error) {
	var result CleanResult
	err := withWorktreeLease(repo, name, func() error {
		dest, err := resolveWorktreeBounded(repo, name)
		if err != nil {
			return err
		}
		if _, statErr := os.Lstat(dest); os.IsNotExist(statErr) {
			result, err = cleanLandedBranch(repo, name, dryRun)
			return err
		}
		result, err = cleanAtWith(repo, name, dest, dryRun, log, LedgerClose{Via: "clean"})
		return err
	})
	return result, err
}

// cleanAtWith rechecks and removes a dest validated under the lease, closing its ledger (Head defaults to HEAD).
func cleanAtWith(repo *Repo, name, dest string, dryRun bool, log io.Writer, closing LedgerClose) (CleanResult, error) {
	if log == nil {
		log = io.Discard
	}
	result, err := beginClean(name, dest, log)
	if err != nil {
		return CleanResult{}, err
	}

	gitDir, reason := cleanBusyReason(dest, "", nil)
	if reason != "" {
		result.Reason = reason
		return result, nil
	}
	entry, reason := cleanInspectReason(repo, dest, gitDir)
	if reason != "" {
		result.Reason = reason
		return result, nil
	}

	if dryRun {
		// preview: every recheck above passed, so this one is eligible
		result.Removed, result.ContentFiles = true, entry.contentFiles
		return result, nil
	}
	result.ContentFiles = entry.contentFiles
	return removeMerged(repo, name, dest, entry, result, log, closing), nil
}

// beginClean checks dest exists and is no symlink, then seeds a CleanResult with its branch (log warns if unknown).
func beginClean(name, dest string, log io.Writer) (CleanResult, error) {
	if _, err := os.Stat(dest); err != nil {
		return CleanResult{}, fmt.Errorf("worktree %q not found at %s", name, dest)
	}
	if info, err := os.Lstat(dest); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return CleanResult{}, fmt.Errorf("%s is a symlink, refusing to treat it as a worktree", dest)
	}
	branch, branchErr := currentWorktreeBranch(dest)
	if branchErr != nil {
		fmt.Fprintf(log, "worktree-clean: warning: branch not detected, it will not be deleted: %v\n", branchErr)
	}
	return CleanResult{Path: dest, Branch: branch}, nil
}

// inUseReason is the refusal reason for a worktree some process is using ("" = free).
func inUseReason(dest string, in func(string) ([]Proc, error)) string {
	reason, err := inUseBy(dest, in)
	if err != nil {
		return "in-use check failed: " + err.Error()
	}
	return reason
}

// lockReason is the refusal reason for a failed or positive lock check ("" = unlocked).
func lockReason(locked bool, err error) string {
	if err != nil {
		return "lock check failed: " + err.Error()
	}
	if locked {
		return "worktree is locked"
	}
	return ""
}

// Checks run in-use (nil in = live lister), lock, operation; a non-empty knownGitDir skips the git-dir lookup.
func cleanBusyReason(dest, knownGitDir string, in func(string) ([]Proc, error)) (gitDir, reason string) {
	if reason := inUseReason(dest, in); reason != "" {
		return "", reason
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	gitDir = knownGitDir
	if gitDir == "" {
		var err error
		if gitDir, err = gitDirFromPath(dest); err != nil { // the .git entry answers, as in List; git answers the rest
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

// cleanInspectReason refuses a worktree whose inspection failed, is dirty, or is not merged into the target.
func cleanInspectReason(repo *Repo, dest, gitDir string) (entry Entry, reason string) {
	entry = Entry{Path: dest, Head: headOf(dest), gitDir: gitDir}
	target, targetErr := currentBranch(repo.Main)
	inspect(repo, &entry, target, targetErr, time.Now())
	switch {
	case len(entry.Problems) > 0:
		return entry, "inspection failed: " + strings.Join(entry.Problems, "; ")
	case entry.Dirty:
		return entry, "worktree has uncommitted changes"
	case !entry.Merged:
		return entry, notMergedReason(target, entry.contentDiff)
	}
	return entry, ""
}

// notMergedReason names the target and up to 5 files whose content still differs from it.
func notMergedReason(target string, diff []string) string {
	reason := "worktree HEAD is not merged into " + target
	if len(diff) == 0 {
		return reason
	}
	shown := diff[:min(len(diff), 5)]
	reason += "; differing: " + strings.Join(shown, ", ")
	if len(diff) > len(shown) {
		reason += fmt.Sprintf(" (+%d more)", len(diff)-len(shown))
	}
	return reason
}

// removeMu serializes the ref-mutating git calls of lanes CleanFinished cleans concurrently (packed-refs lock).
var removeMu sync.Mutex

// removeMerged removes a worktree that passed every recheck, deletes its merged branch and closes the ledger once.
func removeMerged(repo *Repo, name, dest string, entry Entry, result CleanResult, log io.Writer, closing LedgerClose) CleanResult {
	// keyed by the canonical path, so computed while dest still exists
	laneInbox := inbox(LaneInbox(dest))
	removeMu.Lock()
	ctx, cancel := gitTimeoutCtx() // after the lock, so queued removals keep their full budget
	defer cancel()
	out, err := gitCmd(ctx, "-C", repo.Main, "worktree", "remove", dest).CombinedOutput()
	if err != nil {
		removeMu.Unlock()
		result.Reason = fmt.Sprintf("git worktree remove: %v: %s", err, strings.TrimSpace(string(out)))
		return result
	}
	result.Removed = true
	if err := os.Remove(laneInbox); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(log, "worktree-clean: warning: notice inbox: %v\n", err)
	}
	del := "-d" // -d refuses an unmerged branch; -D only after the patch-equivalence check passed
	if entry.patchMerged {
		del = "-D"
	}
	if result.Branch != "" && !entry.keepBranch && gitCmd(ctx, "-C", repo.Main, "branch", del, result.Branch).Run() == nil {
		result.BranchDeleted = true
	}
	removeMu.Unlock()
	closing.BranchDeleted = result.BranchDeleted
	if closing.Head == "" {
		closing.Head = entry.Head
	}
	if err := CloseLedger(repo.Main, name, closing); err != nil {
		fmt.Fprintf(log, "worktree-clean: warning: ledger: %v\n", err)
	}
	return result
}

// CleanAll previews (or, with apply, runs) Clean for every existing, non-orphaned entry; orphans are only reported.
func CleanAll(repo *Repo, apply bool) ([]CleanResult, error) {
	if !apply {
		// a preview removes nothing, so one shared process scan is safe; apply keeps a fresh scan per lane
		defer beginScanMemo()()
	}
	registered, err := listPorcelain(repo)
	if err != nil {
		return nil, err
	}
	// Discovery lasts for this clean-all; Clean still rechecks each lane under its lease before removal.
	entries, err := unionFilesystem(repo, registered)
	if err != nil {
		return nil, err
	}
	var results []CleanResult
	for _, e := range entries {
		if !e.Exists || e.Registered != e.Exists {
			continue
		}
		if !repo.holds(filepath.Dir(e.Path)) {
			results = append(results, CleanResult{Path: e.Path, Reason: "nested below " + repo.Root + ", not a <root>/<name> worktree; not cleaned"})
			continue
		}
		r, err := Clean(repo, filepath.Base(e.Path), !apply)
		// one busy or vanished worktree must not skip the rest
		if err != nil {
			r = CleanResult{Path: e.Path, Reason: err.Error(), Failed: true}
		}
		results = append(results, r)
	}
	return results, nil
}

// gitTimeoutCtx bounds one lifecycle git call so a hung git cannot hold the worktree lease forever.
func gitTimeoutCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), probeTimeout)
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

func headOf(dest string) string {
	if sha := headSHAFromFiles(dest); sha != "" {
		return sha
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	// an error leaves head empty
	head, _ := headOfContext(ctx, dest)
	return head
}

// readHEAD reads dest's HEAD file: a symbolic ref, or a detached sha; ok is false when the files cannot answer.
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

// headSHAFromFiles resolves dest's HEAD from a loose or packed ref; "" means ask git (reftable, odd refs, unborn).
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

// commonDirOf is the dir holding the shared refs of the worktree whose git-dir is gitDir.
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

// refExists reports whether ref exists per the loose and packed files; known is false when they cannot answer.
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

// noLooseRef is a loose-ref read error meaning "look in packed-refs": missing, or a directory left at the path.
func noLooseRef(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, syscall.EISDIR)
}

// refSHA reads ref from a loose file, else packed-refs; "" when the files cannot answer.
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

// isLockedAt stats the "locked" marker directly; only a confirmed IsNotExist is unlocked, any other error propagates.
func isLockedAt(gitDir string) (bool, error) { return markerExists(gitDir, "locked") }

// DiscardSummary is what CleanForce is about to throw away, reported before anything is removed.
type DiscardSummary struct {
	Path, Branch, Target string
	Dirty, Unmerged      int
}

// CleanForce removes name even when dirty or unmerged and force-deletes its branch; still refuses in-use, locked, main.
func CleanForce(repo *Repo, name string, dryRun bool, report func(DiscardSummary)) (CleanResult, error) {
	var result CleanResult
	err := withWorktreeLease(repo, name, func() (err error) {
		result, err = cleanForceInLease(repo, name, dryRun, report, os.Stderr)
		return err
	})
	return result, err
}

func cleanForceInLease(repo *Repo, name string, dryRun bool, report func(DiscardSummary), log io.Writer) (CleanResult, error) {
	dest, err := resolveWorktreeBounded(repo, name)
	if err != nil {
		return CleanResult{}, err
	}
	result, err := beginClean(name, dest, log)
	if err != nil {
		return CleanResult{}, err
	}

	if reason := forceBusyReason(repo, dest); reason != "" {
		result.Reason = reason
		return result, nil
	}
	summary, reason := discardSummary(repo, dest, result.Branch)
	if reason != "" {
		result.Reason = reason
		return result, nil
	}
	if report != nil {
		report(summary)
	}

	if dryRun {
		// preview: the remaining refusals passed, so this one would be discarded
		result.Removed = true
		return result, nil
	}
	return removeForced(repo, name, dest, result, log), nil
}

// forceBusyReason refuses the main checkout, an in-use worktree and a locked one, in that order.
func forceBusyReason(repo *Repo, dest string) string {
	if isMainCheckout(repo, dest) {
		return "refusing to remove the main checkout"
	}
	if reason := inUseReason(dest, nil); reason != "" {
		return reason
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	gitDir, _, err := gitDirsOf(ctx, dest)
	if err != nil {
		return lockReason(false, err)
	}
	return lockReason(isLockedAt(gitDir))
}

// discardSummary counts what a forced clean would throw away; a non-empty reason refuses it.
func discardSummary(repo *Repo, dest, branch string) (DiscardSummary, string) {
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	target, err := requireBranch(ctx, repo.Main)
	if err != nil || target == "" {
		return DiscardSummary{}, "cannot determine target branch: main checkout is detached or unreadable"
	}
	status, err := gitCmd(ctx, "-C", dest, "status", "--porcelain").Output()
	if err != nil {
		return DiscardSummary{}, "status check failed: " + err.Error()
	}
	count, err := gitCmd(ctx, "-C", dest, "rev-list", "--count", target+"..HEAD").Output()
	if err != nil {
		return DiscardSummary{}, "unmerged count failed: " + err.Error()
	}
	unmerged, err := strconv.Atoi(strings.TrimSpace(string(count)))
	if err != nil {
		return DiscardSummary{}, "unmerged count unreadable: " + err.Error()
	}
	summary := DiscardSummary{Path: dest, Branch: branch, Target: target, Unmerged: unmerged}
	if s := strings.TrimRight(string(status), "\n"); s != "" {
		summary.Dirty = len(strings.Split(s, "\n"))
	}
	return summary, ""
}

// removeForced force-removes the worktree, force-deletes its branch and closes the ledger.
func removeForced(repo *Repo, name, dest string, result CleanResult, log io.Writer) CleanResult {
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	head := headOf(dest)
	if out, err := gitCmd(ctx, "-C", repo.Main, "worktree", "remove", "--force", dest).CombinedOutput(); err != nil {
		result.Reason = fmt.Sprintf("git worktree remove --force: %v: %s", err, strings.TrimSpace(string(out)))
		return result
	}
	result.Removed = true
	if branch := result.Branch; branch != "" {
		if out, err := gitCmd(ctx, "-C", repo.Main, "branch", "-D", branch).CombinedOutput(); err != nil {
			result.Reason = fmt.Sprintf("git branch -D %s: %v: %s", branch, err, strings.TrimSpace(string(out)))
		} else {
			result.BranchDeleted = true
		}
	}
	if err := CloseLedger(repo.Main, name, LedgerClose{Via: "clean --force", Head: head, BranchDeleted: result.BranchDeleted}); err != nil {
		fmt.Fprintf(log, "worktree-clean: warning: ledger: %v\n", err)
	}
	return result
}

// isMainCheckout reports whether dest canonically is repo.Main; an unresolvable path counts as main.
func isMainCheckout(repo *Repo, dest string) bool {
	d, err1 := filepath.EvalSymlinks(dest)
	m, err2 := filepath.EvalSymlinks(repo.Main)
	return err1 != nil || err2 != nil || d == m
}

// CleanFinished removes eligible lanes that did work: cherry-picked, or a branch with its own commits.
func CleanFinished(repo *Repo) ([]CleanResult, error) {
	entries, err := List(repo)
	if err != nil {
		return nil, err
	}
	var cands []Entry
	for _, e := range entries {
		if e.EligibleForClean() && repo.holds(filepath.Dir(e.Path)) {
			cands = append(cands, e)
		}
	}
	// reflog reads are per branch and read-only, so they overlap before the serial cleans
	worked := make([]bool, len(cands))
	var wg sync.WaitGroup
	for i, e := range cands {
		wg.Go(func() { worked[i] = e.patchMerged || committed(repo.Main, e.Branch) })
	}
	wg.Wait()
	return append(cleanWorked(repo, cands, worked), cleanKeptBranches(repo)...), nil
}

// cleanWorked cleans the worked candidates; each Clean rechecks under its own lease, so only removal is serialized.
func cleanWorked(repo *Repo, cands []Entry, worked []bool) []CleanResult {
	cleaned := make([]*CleanResult, len(cands))
	sem := make(chan struct{}, divergenceReads)
	var wg sync.WaitGroup
	for i, e := range cands {
		if !worked[i] {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			if r, err := Clean(repo, filepath.Base(e.Path), false); err == nil {
				cleaned[i] = &r
			}
		})
	}
	wg.Wait()
	var results []CleanResult
	for _, r := range cleaned {
		if r != nil {
			results = append(results, *r)
		}
	}
	return results
}

// CleanIdle removes the repo's eligible lanes named prefix*, best effort; Clean refuses any lane in use or unmerged.
func CleanIdle(repo *Repo, prefix string) {
	entries, err := List(repo)
	if err != nil {
		return
	}
	for _, e := range entries {
		if name := filepath.Base(e.Path); strings.HasPrefix(name, prefix) && e.EligibleForClean() && repo.holds(filepath.Dir(e.Path)) {
			_, _ = Clean(repo, name, false)
		}
	}
}

// cleanKeptBranches deletes dirless worktree-* branches the ledger closed at that head once their diff is in HEAD.
func cleanKeptBranches(repo *Repo) []CleanResult {
	if noLaneBranchRefs(repo.Main) {
		return nil
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	out, err := gitCmd(ctx, "-C", repo.Main, "for-each-ref", "--format=%(refname:short) %(objectname)", "refs/heads/worktree-*").Output()
	if err != nil {
		return nil
	}
	var results []CleanResult
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		branch, oid, ok := strings.Cut(line, " ")
		name := strings.TrimPrefix(branch, "worktree-")
		if !ok || !dirlessLane(repo, name) || !ledgerRecordsHead(repo.Main, name, oid) {
			continue
		}
		if r, err := Clean(repo, name, false); err == nil && r.BranchDeleted {
			results = append(results, r)
		}
	}
	return results
}

// dirlessLane is resolveWorktreeBounded passing on a dir-less name, skipping its git probe for a live one.
func dirlessLane(repo *Repo, name string) bool {
	dest, err := checkWorktreeName(repo, name)
	if err != nil {
		return false
	}
	_, statErr := os.Lstat(dest)
	return os.IsNotExist(statErr)
}

// noLaneBranchRefs proves a plain repo has no refs/heads/worktree-* ref, so for-each-ref would print nothing.
func noLaneBranchRefs(main string) bool {
	gitDir := filepath.Join(main, ".git")
	if fi, err := os.Stat(gitDir); err != nil || !fi.IsDir() {
		return false
	}
	if _, err := os.Stat(filepath.Join(gitDir, "reftable")); !os.IsNotExist(err) {
		return false
	}
	loose, err := os.ReadDir(filepath.Join(gitDir, "refs", "heads"))
	if err != nil || slices.ContainsFunc(loose, func(d os.DirEntry) bool { return strings.HasPrefix(d.Name(), "worktree-") }) {
		return false
	}
	packed, err := os.ReadFile(filepath.Join(gitDir, "packed-refs"))
	return os.IsNotExist(err) || err == nil && !bytes.Contains(packed, []byte("refs/heads/worktree-"))
}

// committed reports whether branch's reflog shows a commit after its creation entry.
func committed(main, branch string) bool {
	if branch == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	out, err := gitCmd(ctx, "-C", main, "reflog", "show", "--format=%H", "refs/heads/"+branch, "--").Output()
	return err == nil && strings.Count(strings.TrimSpace(string(out)), "\n") >= 1
}
