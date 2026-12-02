package worktree

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// ErrCollapseStopped marks a collapse that refused up front or dropped a lane; the collector keeps its last good head.
var ErrCollapseStopped = errors.New("collapse stopped")

// CollapseRequest names the collector lane and the finished lanes to cherry-pick into it, in order.
type CollapseRequest struct {
	Collector string
	Lanes     []string
	DryRun    bool
	Keep      bool // leave picked lanes in place: the land drainer removes them itself once the batch has landed
	Review    bool // run one review loop on the collector after picking
	Land      bool // review and land the collector once (one land test)
	Out       io.Writer
}

// collapseLane's pin, when set, is the one commit to pick instead of the branch tip.
type collapseLane struct{ name, dir, branch, pin string }

// Collapse picks lanes into the collector and verifies once, bisecting failed batches; failed lanes drop.
func Collapse(ctx context.Context, repo *Repo, req CollapseRequest) error {
	_, err := CollapsePick(ctx, repo, req)
	return err
}

// CollapsePick is Collapse returning the picked, dropped and conflicted lane lists.
func CollapsePick(ctx context.Context, repo *Repo, req CollapseRequest) (PickOutcome, error) {
	lanes, err := collapseLanes(ctx, repo, req)
	if err != nil {
		return PickOutcome{}, err
	}
	dir, err := collapseCollector(repo, req)
	if err != nil {
		return PickOutcome{}, err
	}
	o, err := pickBatch(ctx, repo, dir, req, lanes)
	if err != nil {
		return o, err
	}
	return o, collapseReport(repo, dir, req, o, len(lanes))
}

func collapseReport(repo *Repo, dir string, req CollapseRequest, o PickOutcome, total int) error {
	fmt.Fprintf(req.Out, "collector %s: %d lanes picked (%s), %d dropped\n",
		req.Collector, len(o.Picked), strings.Join(o.Picked, " "), len(o.Dropped))
	if len(o.Picked) > 0 && !req.Review && !req.Land {
		base := ""
		if branch, branchErr := currentWorktreeBranch(repo.Main); branchErr == nil {
			base = " --base " + textutil.QuoteSH(branch)
		}
		fmt.Fprintf(req.Out, "next: cd %s && claude-code review loop%s, then claude-code worktree land %s\n",
			textutil.QuoteSH(dir), base, req.Collector)
	}
	if len(o.Dropped) > 0 {
		return fmt.Errorf("%w: dropped %d of %d lanes: %s", ErrCollapseStopped, len(o.Dropped), total, strings.Join(o.Dropped, "; "))
	}
	return nil
}

// pickedLane holds one cherry-picked lane awaiting batch verification and cleanup.
type pickedLane struct {
	lane     collapseLane
	before   pickPoint
	shas     []string
	files    []string
	drop     string
	conflict bool
}

// errPickConflict marks a lane whose cherry-pick conflicted with the collector; the drainer resolves it later.
var errPickConflict = errors.New("conflict")

// PickOutcome is one pick run: lanes picked, lanes dropped ("name (reason)") and, of those, the conflicted names.
type PickOutcome struct{ Picked, Dropped, Conflicted []string }

// collapsePicks picks lanes in order, verifying the batch once and bisecting on failure.
func collapsePicks(ctx context.Context, repo *Repo, dir string, lanes []collapseLane, req CollapseRequest) (PickOutcome, error) {
	start := headOf(dir)
	steps, files, err := collapseTryPicks(ctx, dir, lanes, req.DryRun, false)
	if err != nil {
		return PickOutcome{}, err
	}
	if !req.DryRun {
		if verr := collapseVerify(ctx, dir, files); verr != nil {
			if rerr := collapseRestore(dir, start, verr); errors.Is(rerr, errCollapseRestore) {
				return PickOutcome{}, fmt.Errorf("%w: %v", ErrCollapseStopped, rerr)
			}
			if steps, err = collapseBisect(ctx, dir, lanes); err != nil {
				return PickOutcome{}, err
			}
		}
	}
	return finishCollapsed(ctx, repo, dir, steps, req)
}

// collapseBisect retries a failed, restored batch in halves, keeping each verified half on the collector.
func collapseBisect(ctx context.Context, dir string, lanes []collapseLane) ([]pickedLane, error) {
	if len(lanes) < 3 {
		steps, _, err := collapseTryPicks(ctx, dir, lanes, false, true)
		return steps, err
	}
	var kept []pickedLane
	mid := len(lanes) / 2
	for _, half := range [][]collapseLane{lanes[:mid], lanes[mid:]} {
		start := headOf(dir)
		steps, files, err := collapseTryPicks(ctx, dir, half, false, false)
		if err != nil {
			return nil, err
		}
		if verr := collapseVerify(ctx, dir, files); verr != nil {
			if rerr := collapseRestore(dir, start, verr); errors.Is(rerr, errCollapseRestore) {
				return nil, fmt.Errorf("%w: %v", ErrCollapseStopped, rerr)
			}
			steps, err = collapseBisect(ctx, dir, half)
			if err != nil {
				return nil, err
			}
		}
		kept = append(kept, steps...)
	}
	return kept, nil
}

func collapseTryPicks(ctx context.Context, dir string, lanes []collapseLane, dry, verify bool) ([]pickedLane, []string, error) {
	var steps []pickedLane
	var allFiles []string
	for _, l := range lanes {
		ref := cmp.Or(l.pin, l.branch)
		before := pickPoint{head: cmp.Or(l.pin, headOf(l.dir))}
		base, _ := gitCmd(ctx, "-C", dir, "merge-base", "HEAD", ref).Output()
		before.base = strings.TrimSpace(string(base))
		shas, files, err := collapsePlan(ctx, dir, ref)
		if err == nil && !dry {
			err = collapsePick(ctx, dir, shas, files, verify)
		}
		if errors.Is(err, errCollapseRestore) {
			return nil, nil, fmt.Errorf("%w at lane %s: %v", ErrCollapseStopped, l.name, err)
		}
		if err != nil {
			steps = append(steps, pickedLane{lane: l, drop: err.Error(), conflict: errors.Is(err, errPickConflict)})
			continue
		}
		steps = append(steps, pickedLane{lane: l, before: before, shas: shas, files: files})
		allFiles = append(allFiles, files...)
	}
	return steps, allFiles, nil
}

func finishCollapsed(ctx context.Context, repo *Repo, dir string, steps []pickedLane, req CollapseRequest) (o PickOutcome, err error) {
	for _, s := range steps {
		if s.drop != "" {
			o.Dropped = append(o.Dropped, fmt.Sprintf("%s (%s)", s.lane.name, s.drop))
			if s.conflict {
				o.Conflicted = append(o.Conflicted, s.lane.name)
			}
			fmt.Fprintf(req.Out, "dropped %s: %s\n", s.lane.name, s.drop)
			continue
		}
		o.Picked = append(o.Picked, s.lane.name)
		if req.DryRun {
			fmt.Fprintf(req.Out, "would pick %s: %d commits, %d files\n  files: %s\nwould remove %s\n",
				s.lane.name, len(s.shas), len(s.files), strings.Join(s.files, " "), s.lane.name)
			continue
		}
		afterCollapsePick(s.lane)
		recordCollapsed(s.lane, req.Collector, s.before.head)
		s.before.n, s.before.m = len(s.shas), laneCommits(ctx, dir, s.before)
		count := fmt.Sprintf("%d commits", s.before.n)
		if s.before.m > s.before.n {
			count = fmt.Sprintf("%d of %d commits", s.before.n, s.before.m)
		}
		outcome := "kept: its batch has not landed yet"
		if !req.Keep {
			outcome = collapseRemove(ctx, repo, dir, s.lane, s.before)
		}
		fmt.Fprintf(req.Out, "collapsed %s (%s); %s\n", s.lane.name, count, outcome)
	}
	return o, nil
}

// recordCollapsed notes the picked lane head in its ledger so a later clean knows the collector holds the work.
func recordCollapsed(l collapseLane, collector, head string) {
	if _, err := AppendLedger(l.dir, "collapsed into "+collector+", head "+head, time.Time{}); err != nil {
		fmt.Fprintf(os.Stderr, "worktree collapse: warning: ledger: %v\n", err)
	}
}

// pickPoint: lane head as picked, collector merge-base before it, commits picked (n), all past the base (m).
type pickPoint struct {
	head, base string
	n, m       int
}

// notConverged is why the collector lacks the lane's commits or content; equal trees still keep skipped-patch lanes.
func notConverged(ctx context.Context, dir string, p pickPoint) string {
	path := "(no merge base)"
	if p.base != "" {
		path, _ = laneContentIn(ctx, dir, p.head, "HEAD", p.base)
	}
	if path != "" {
		return "content differs from the collector (" + path + ")"
	}
	if p.m < 0 {
		return "could not count the lane's commits"
	}
	if p.m > p.n {
		return fmt.Sprintf("%d commits were already in the collector or are merges", p.m-p.n)
	}
	return ""
}

// laneCommits counts the lane's commits past the base, merges included.
func laneCommits(ctx context.Context, dir string, p pickPoint) int {
	out, err := gitCmd(ctx, "-C", dir, "rev-list", "--count", p.base+".."+p.head).Output()
	m, convErr := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || convErr != nil {
		return -1
	}
	return m
}

// afterCollapsePick is a test seam between a lane's pick and its removal.
var afterCollapsePick = func(collapseLane) {}

// collapseRemove removes a converged lane and returns "removed", or "kept: <why>" for what it left in place.
func collapseRemove(ctx context.Context, repo *Repo, dir string, l collapseLane, p pickPoint) string {
	picked := p.head
	if headOf(l.dir) != picked {
		return "kept: head moved after the pick"
	}
	if why := notConverged(ctx, dir, p); why != "" {
		return "kept: " + why
	}
	return removeLane(ctx, repo, l, picked, "collapse")
}

// RemoveEmptyLane removes a commit-free lane under collapse's safety checks: "removed" or "kept: <why>".
func RemoveEmptyLane(repo *Repo, dir, branch, inspected string) string {
	if branch == "" || isMainCheckout(repo, dir) {
		return "kept: not a branch lane"
	}
	if inspected == "" || headOf(dir) != inspected {
		return "kept: head moved after the inspection"
	}
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	out, err := gitCmd(ctx, "-C", dir, "status", "--porcelain", "--ignored=matching", "--untracked-files=all").Output()
	if err != nil || len(strings.TrimSpace(string(out))) > 0 {
		return "kept: uncommitted, untracked or ignored files" + dirtyHolders(ctx, dir)
	}
	return removeLane(ctx, repo, collapseLane{name: filepath.Base(dir), dir: dir, branch: branch}, inspected, "empty lane")
}

// removeLane removes a clean, idle lane's worktree and its branch (deleted only at head) and closes its ledger.
func removeLane(ctx context.Context, repo *Repo, l collapseLane, picked, via string) string {
	out, err := gitCmd(ctx, "-C", l.dir, "status", "--porcelain", "--untracked-files=all").Output()
	if err != nil || len(strings.TrimSpace(string(out))) > 0 {
		return "kept: uncommitted or untracked files" + dirtyHolders(ctx, l.dir)
	}
	if _, reason := cleanBusyReason(l.dir, "", nil); reason != "" {
		return "kept: " + reason
	}
	if out, err := gitCmd(ctx, "-C", repo.Main, "worktree", "remove", l.dir).CombinedOutput(); err != nil {
		return "kept: git worktree remove: " + strings.TrimSpace(string(out))
	}
	if out, err := gitCmd(ctx, "-C", repo.Main, "update-ref", "-d", "refs/heads/"+l.branch, picked).CombinedOutput(); err != nil {
		return "worktree removed; kept: branch " + l.branch + ": " + strings.TrimSpace(string(out))
	}
	if err := CloseLedger(repo.Main, l.name, LedgerClose{Via: via, Head: picked, BranchDeleted: true}); err != nil {
		fmt.Fprintf(os.Stderr, "worktree %s: warning: ledger: %v\n", via, err)
	}
	return "removed"
}

// pickBatch cherry-picks lanes into the collector dir under a per-collector file lock.
func pickBatch(ctx context.Context, repo *Repo, dir string, creq CollapseRequest, lanes []collapseLane) (o PickOutcome, err error) {
	if creq.DryRun {
		return collapsePicks(ctx, repo, dir, lanes, creq)
	}
	lockPath := filepath.Join(paths.StateDir(), "worktree", "collapse-"+textutil.SHA256Hex([]byte(repo.Main + "\x00" + creq.Collector))[:12]+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return o, err
	}
	err = paths.WithFileLock(lockPath, func() error {
		if err := collapseReady(ctx, dir); err != nil {
			return fmt.Errorf("%w: collector %s: %v", ErrCollapseStopped, creq.Collector, err)
		}
		var perr error
		o, perr = collapsePicks(ctx, repo, dir, lanes, creq)
		return perr
	})
	return o, err
}

func targetDirtyPaths(ctx context.Context, path string) (map[string]bool, error) {
	out, err := runGit(ctx, path, nil, "status", "--porcelain=v1", "-z", "--ignore-submodules=none", "--untracked-files=all")
	if err != nil {
		return nil, fmt.Errorf("git status in %s: %w", path, err)
	}
	dirty := make(map[string]bool)
	for _, e := range proc.StatusEntries(string(out)) {
		dirty[e.Path] = true
		if e.From != "" {
			dirty[e.From] = true
		}
	}
	return dirty, nil
}

func withHolders(rels []string, holders map[string]Holder) string {
	parts := make([]string, len(rels))
	for i, r := range rels {
		parts[i] = r
		if h, ok := holders[r]; ok {
			parts[i] += " (" + h.Note() + ")"
		}
	}
	return strings.Join(parts, ", ")
}

// dirtyHolders is "; <path> (held by X | inherited from X), ..." for the lane's dirty files someone holds, else "".
func dirtyHolders(ctx context.Context, dir string) string {
	dirty, err := targetDirtyPaths(ctx, dir)
	if err != nil {
		return ""
	}
	rels := slices.Sorted(maps.Keys(dirty))
	held := PathHolders(dir, rels)
	var shown []string
	for _, r := range rels {
		if _, ok := held[r]; ok {
			shown = append(shown, r)
		}
	}
	if len(shown) == 0 {
		return ""
	}
	return "; " + withHolders(shown, held)
}

// collapseReady commits the collector's edits (finishing a pending merge or pick with them) so a rollback keeps them.
func collapseReady(ctx context.Context, dir string) error {
	return commitDirtIn(ctx, dir, filepath.Base(dir))
}

// collapseLanes resolves every lane; one that is missing or has no branch is reported on stderr and skipped.
func collapseLanes(ctx context.Context, repo *Repo, req CollapseRequest) ([]collapseLane, error) {
	var lanes []collapseLane
	for _, name := range req.Lanes {
		dest, err := resolveWorktree(ctx, repo, name)
		if err != nil || name == req.Collector {
			fmt.Fprintf(os.Stderr, "worktree collapse: skipping %s (not a usable source lane)\n", name)
			continue
		}
		branch, err := currentWorktreeBranch(dest)
		if err != nil || branch == "" {
			fmt.Fprintf(os.Stderr, "worktree collapse: skipping %s (no branch)\n", name)
			continue
		}
		lanes = append(lanes, collapseLane{name: name, dir: dest, branch: branch})
	}
	return lanes, nil
}

// collapseCollector returns the collector's directory, creating the lane from main unless this is a dry run.
func collapseCollector(repo *Repo, req CollapseRequest) (string, error) {
	dest, err := resolveWorktreeBounded(repo, req.Collector)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(dest); err == nil {
		return dest, nil
	}
	if req.DryRun {
		return repo.Main, nil
	}
	store, err := lane.OpenStore(repo.Main)
	if err != nil {
		return "", err
	}
	store.LanesRoot = repo.Root
	meta, err := store.Create(context.Background(), lane.CreateOptions{
		Name: req.Collector, Session: "cli", SyncSeed: true, Log: io.Discard,
	})
	if err != nil {
		return "", err
	}
	return meta.Path, nil
}

// collapsePlan lists the lane's commits not yet in the collector (oldest first) and the files they touch.
func collapsePlan(ctx context.Context, dir, branch string) (shas, files []string, err error) {
	out, err := gitCmd(ctx, "-C", dir, "cherry", "HEAD", branch).Output()
	if err != nil {
		return nil, nil, fmt.Errorf("git cherry %s: %w", branch, err)
	}
	for row := range strings.SplitSeq(string(out), "\n") {
		if sha, ok := strings.CutPrefix(row, "+ "); ok {
			shas = append(shas, sha)
		}
	}
	if len(shas) == 0 {
		return shas, nil, nil
	}
	cmd := gitCmd(ctx, "-C", dir, "diff-tree", "--stdin", "-z", "--name-only", "-r", "--root", "--no-commit-id")
	cmd.Stdin = strings.NewReader(strings.Join(shas, "\n") + "\n")
	out, err = cmd.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("git diff-tree: %w", err)
	}
	for f := range strings.SplitSeq(string(out), "\x00") {
		if f != "" && !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	return shas, files, nil
}

// collapsePick cherry-picks shas into dir, and when verify is true builds and vets; any failure restores before.
func collapsePick(ctx context.Context, dir string, shas, files []string, verify bool) error {
	if len(shas) == 0 {
		return nil
	}
	before := headOf(dir)
	if out, err := gitCmd(ctx, append([]string{"-C", dir, "cherry-pick"}, shas...)...).CombinedOutput(); err != nil {
		conflicts, _ := gitNames(ctx, dir, "diff", "-z", "--name-only", "--diff-filter=U")
		err = fmt.Errorf("cherry-pick: %s", strings.TrimSpace(string(out)))
		if len(conflicts) > 0 {
			err = fmt.Errorf("%w in %s", errPickConflict, strings.Join(conflicts, ", "))
		}
		return collapseRestore(dir, before, err)
	}
	if verify {
		if err := collapseVerify(ctx, dir, files); err != nil {
			return collapseRestore(dir, before, err)
		}
	}
	return nil
}

// errCollapseRestore marks a dropped pick whose rollback failed: the collector is not at its last good head.
var errCollapseRestore = errors.New("collector not restored")

// collapseRestore ends any pick in progress and resets dir to before (even on a canceled ctx), then returns cause.
func collapseRestore(dir, before string, cause error) error {
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	_ = gitCmd(ctx, "-C", dir, "cherry-pick", "--abort").Run() // fails when no pick is in progress
	out, err := gitCmd(ctx, "-C", dir, "reset", "-q", "--hard", before).CombinedOutput()
	if err == nil {
		out, err = gitCmd(ctx, "-C", dir, "status", "--porcelain", "--untracked-files=no").Output()
	}
	if err != nil || len(out) > 0 || headOf(dir) != before {
		return fmt.Errorf("%w to %s after %v: %v %s", errCollapseRestore, ShortOID(before), cause, err, strings.TrimSpace(string(out)))
	}
	return cause
}

// collapseVerify runs go build on the module and go vet on the packages files touch; skips when no Go inputs changed.
func collapseVerify(ctx context.Context, dir string, files []string) error {
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		return nil
	}
	var pkgs []string
	for _, f := range files {
		if p := goPkgOf(dir, filepath.Dir(f)); p != "" && !slices.Contains(pkgs, "./"+p) {
			pkgs = append(pkgs, "./"+p)
		}
	}
	if len(pkgs) == 0 && !slices.Contains(files, "go.mod") {
		return nil
	}
	for _, args := range [][]string{{"build", "./..."}, append([]string{"vet"}, pkgs...)} {
		if len(args) == 1 {
			continue
		}
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("go %s failed: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// CollectorForLane resolves a named lane to the collector it branched from, if one is still open.
func CollectorForLane(repo *Repo, name string) string {
	lane, err := resolveWorktreeBounded(repo, name)
	if err != nil {
		return ""
	}
	return CollectorOf(repo, lane)
}

// canonPath resolves symlinks and cleans p; an unresolvable path is only cleaned.
func canonPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return filepath.Clean(p)
}

// CollectorOf is the open worktree lane was created inside: lane's first commit is on it and not on main; "" if none.
func CollectorOf(repo *Repo, lane string) string {
	ctx, cancel := gitTimeoutCtx()
	defer cancel()
	log, err := gitCmd(ctx, "-C", lane, "reflog", "show", "--format=%H", "HEAD").Output()
	created := strings.Fields(string(log))
	if err != nil || len(created) == 0 {
		return ""
	}
	start := created[len(created)-1] // the oldest entry is the commit the lane was created at
	if gitCmd(ctx, "-C", repo.Main, "merge-base", "--is-ancestor", start, "HEAD").Run() == nil {
		return "" // created from the trunk: it is nobody's lane
	}
	out, _ := gitCmd(ctx, "-C", repo.Main, "worktree", "list", "--porcelain").Output()
	self, main := canonPath(lane), canonPath(repo.Main)
	for line := range strings.SplitSeq(string(out), "\n") {
		dir, ok := strings.CutPrefix(line, "worktree ")
		if c := canonPath(dir); !ok || c == self || c == main {
			continue
		}
		if gitCmd(ctx, "-C", dir, "merge-base", "--is-ancestor", start, "HEAD").Run() == nil {
			return filepath.Base(dir)
		}
	}
	return ""
}
