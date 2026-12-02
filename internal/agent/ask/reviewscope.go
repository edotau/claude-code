package ask

import (
	"bytes"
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
	"strings"

	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// laneHunks maps each file of the diff since base to the line ranges (current numbering) the lane added or rewrote.
func laneHunks(ctx context.Context, root, cwd, base string) (map[string][]hunk, error) {
	files, err := diffFiles(ctx, cwd, base)
	if err != nil {
		return nil, err
	}
	out := map[string][]hunk{}
	for _, f := range files {
		if !filepath.IsLocal(f) {
			continue
		}
		cur, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			continue // deleted by the lane: no line to clean up
		}
		old := ""
		if _, err := proc.RunGitRaw(ctx, root, "cat-file", "-e", base+":"+f); err == nil { // absent from base: new file
			if old, err = proc.RunGitRaw(ctx, root, "show", base+":"+f); err != nil {
				return nil, err
			}
		}
		out[f] = slices.DeleteFunc(diffHunks(ctx, old, string(cur)), func(h hunk) bool { return h.added == 0 })
	}
	return out, nil
}

// inRanges reports whether lines lo..hi all sit inside one of the added ranges.
func inRanges(ranges []hunk, lo, hi int) bool {
	return slices.ContainsFunc(ranges, func(r hunk) bool { return lo >= r.start && hi <= r.start+r.added-1 })
}

// scopeLines is the brief's "file: lines a-b, c-d" lines for scope, sorted by file.
func scopeLines(scope map[string][]hunk) []string {
	var out []string
	for _, f := range slices.Sorted(maps.Keys(scope)) {
		var rs []string
		for _, h := range scope[f] {
			rs = append(rs, fmt.Sprintf("%d-%d", h.start, h.start+h.added-1))
		}
		out = append(out, f+": lines "+strings.Join(rs, ", "))
	}
	return out
}

// gitIn runs git in dir with a private index (when idx is set) and stdin, returning stdout; git does every restore.
func gitIn(ctx context.Context, dir, idx, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewDiffTimeout) // a cancelled stage still rolls back
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "--literal-pathspecs"}, args...)...)
	cmd.Env = proc.GitEnv()
	if idx != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+idx)
	}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// treeOf stages everything in dir into a temp index off from (else HEAD), then runs args on it or writes its tree.
func treeOf(ctx context.Context, dir, from string, args ...string) (string, error) {
	f, err := os.CreateTemp("", "scope-index-")
	if err != nil {
		return "", err
	}
	idx := f.Name()
	_ = f.Close()
	_ = os.Remove(idx) // git writes a fresh index there
	defer func() { _ = os.Remove(idx) }()
	for _, a := range [][]string{{"read-tree", cmp.Or(from, "HEAD")}, {"add", "-A"}} {
		if _, err := gitIn(ctx, dir, idx, "", a...); err != nil {
			return "", err
		}
	}
	if len(args) > 0 {
		return gitIn(ctx, dir, idx, "", args...)
	}
	out, err := gitIn(ctx, dir, idx, "", "write-tree")
	return strings.TrimSpace(out), err
}

// errSymlink is the tree's first symlink; isolated treats it as "simplify not run", not a failure.
type errSymlink struct{ path string }

func (e errSymlink) Error() string { return "the tree has a symlink (" + e.path + ")" }

// linksStayInside skips simplify on a tree with any symlink: a link (chained or not) could carry a write to the lane.
func linksStayInside(ctx context.Context, root, tree string) error {
	out, err := gitIn(ctx, root, "", "", "ls-tree", "-r", "-z", tree)
	if err != nil {
		return err
	}
	for e := range strings.SplitSeq(strings.TrimRight(out, "\x00"), "\x00") {
		if meta, path, ok := strings.Cut(e, "\t"); ok && strings.HasPrefix(meta, "120000 ") {
			return errSymlink{path}
		}
	}
	return nil
}

// isolated runs leaf in a throwaway copy of the lane and applies only its in-scope hunks; dropped names files left out.
func (s simplifyStage) isolated(ctx context.Context, scope map[string][]hunk, leaf func(dir string) error) (dropped []string, err error) {
	tree, err := treeOf(ctx, s.root, "")
	if err == nil {
		err = linksStayInside(ctx, s.root, tree)
	}
	if link, ok := err.(errSymlink); ok {
		loopLogf("simplify skipped: %v", link)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "simplify-")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(dir) // git worktree add creates it
	if _, err := gitIn(ctx, s.root, "", "", "worktree", "add", "--detach", "-q", dir, "HEAD"); err != nil {
		return nil, err
	}
	defer func() { _, _ = gitIn(ctx, s.root, "", "", "worktree", "remove", "--force", dir) }()
	if _, err := gitIn(ctx, dir, "", "", "read-tree", "-u", "--reset", tree); err != nil {
		return nil, err
	}
	leafErr := leaf(dir) // a write the leaf makes to the lane anyway changes its patch id, so the next review sees it
	keep, dropped, err := scopedPatch(ctx, dir, tree, scope)
	if err == nil && keep != "" {
		_, err = gitIn(ctx, s.root, "", keep, "apply", "--unidiff-zero")
	}
	return dropped, errors.Join(leafErr, err)
}

// scopedPatch is the copy's changes against tree cut to scope, one file at a time, and the files left out.
func scopedPatch(ctx context.Context, dir, tree string, scope map[string][]hunk) (string, []string, error) {
	names, err := treeOf(ctx, dir, tree, "diff", "--cached", "--no-renames", "--name-only", "-z", tree)
	if err != nil {
		return "", nil, err
	}
	var keep strings.Builder
	var dropped []string
	for name := range strings.SplitSeq(strings.TrimRight(names, "\x00"), "\x00") {
		if name == "" {
			continue
		}
		patch, err := treeOf(ctx, dir, tree, "diff", "--cached", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", "--binary",
			"--unified=0", tree, "--", name)
		if err != nil {
			return "", dropped, err
		}
		kept, whole := fileInScope(patch, scope[name])
		if !whole {
			dropped = append(dropped, name)
		}
		keep.WriteString(kept)
	}
	return keep.String(), dropped, nil
}

// fileInScope is one file's patch cut to its in-range hunks, renumbered as if only they apply; whole: nothing left out.
func fileInScope(patch string, ranges []hunk) (kept string, whole bool) {
	parts := strings.Split(patch, "\n@@ ")
	if len(ranges) == 0 || len(parts) < 2 || hasMeta(parts[0]) {
		return "", false
	}
	var b strings.Builder
	shift, n := 0, 0 // shift: the new-side offset the kept hunks before this one add
	for _, blk := range parts[1:] {
		first, body, _ := strings.Cut(blk, "\n")
		var h hunk
		h.old, h.removed = hunkSide("@@ "+first, "-")
		_, added := hunkSide("@@ "+first, "+")
		if !editInRanges(h, ranges) {
			continue
		}
		start := h.old + shift
		switch {
		case h.removed == 0:
			start++ // a pure insertion's old side names the line before it
		case added == 0:
			start-- // a pure deletion's new side names the line before it
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n%s", h.old, h.removed, start, added, strings.TrimSuffix(body, "\n")+"\n")
		shift += added - h.removed
		n++
	}
	if n == 0 { // a deletion is one hunk, so it is kept whole or not at all
		return "", false
	}
	return parts[0] + "\n" + b.String(), n == len(parts)-1
}

// hasMeta: a file header that changes more than lines (mode, type, binary content, creation).
func hasMeta(header string) bool {
	for _, k := range []string{"\nold mode ", "\nnew file mode ", "\nGIT binary patch", "\nBinary files "} {
		if strings.Contains("\n"+header, k) {
			return true
		}
	}
	return false
}

// editInRanges: does the leaf hunk h (old side, pre-stage numbering) lie inside one added range?
func editInRanges(h hunk, ranges []hunk) bool {
	if h.removed > 0 {
		return inRanges(ranges, h.old, h.old+h.removed-1)
	}
	return slices.ContainsFunc(ranges, func(r hunk) bool { return r.start <= h.old+1 && h.old <= r.start+r.added-1 })
}

// syncBaseIntoLane syncs base into the lane so the final round reviews what lands; v2 replays linearly in memory.
func syncBaseIntoLane(ctx context.Context, base string) error {
	cwd, _ := os.Getwd()
	root := paths.GitTop(ctx, cwd)
	if root == "" {
		loopLogf("sync of %s skipped: not a git work tree", base)
		return nil
	}
	if adapter.EngineV2Enabled() {
		return syncBaseIntoLaneV2(ctx, root, base)
	}
	return syncBaseIntoLaneV1(ctx, root, base)
}

func syncBaseIntoLaneV2(ctx context.Context, root, base string) error {
	g := gitx.New(root)
	baseOID, err := g.RevParse(ctx, base)
	if err != nil {
		return fmt.Errorf("syncing %s into the lane: %w", base, err)
	}
	headOID, err := g.RevParse(ctx, "HEAD")
	if err != nil {
		return fmt.Errorf("syncing %s into the lane: %w", base, err)
	}
	mbOID, err := g.MergeBase(ctx, baseOID, headOID)
	if err != nil {
		return fmt.Errorf("syncing %s into the lane: %w", base, err)
	}
	if mbOID == baseOID {
		return nil
	}
	replayed, conflict, err := replayInMemoryAsk(ctx, g, baseOID, mbOID, headOID)
	if err != nil {
		return fmt.Errorf("syncing %s into the lane: %w", base, err)
	}
	if conflict {
		return fmt.Errorf("syncing %s into the lane conflicted (in-memory replay); lane unchanged, resolve it in the lane (worktree land --resolve-agent <agent>) and re-run", base)
	}
	dirty, err := g.Read(ctx, "status", "--porcelain", "--untracked-files=no")
	if err != nil || len(bytes.TrimSpace(dirty)) > 0 {
		loopLogf("sync of %s skipped worktree reset (uncommitted tracked edits); train will replay at land", base)
		return nil
	}
	if _, err := g.Write(ctx, "reset", "--hard", replayed); err != nil {
		return fmt.Errorf("syncing %s into the lane: reset to %s: %w", base, replayed, err)
	}
	_, _ = g.Write(ctx, "update-ref", refs.WorktreeBaseRef, baseOID)
	return nil
}

func replayInMemoryAsk(ctx context.Context, g *gitx.Runner, onto, base, tip string) (string, bool, error) {
	if newTip, conflict, err := g.Replay(ctx, onto, base, tip); err == nil {
		return newTip, conflict, nil
	}
	return g.ReplayFallback(ctx, onto, base, tip)
}

func syncBaseIntoLaneV1(ctx context.Context, root, base string) error {
	git := func(args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
	}
	out, err := git("merge", "--no-edit", base).CombinedOutput()
	if err == nil {
		return nil
	}
	files, _ := git("diff", "--name-only", "--diff-filter=U").Output()
	if abort, aerr := git("merge", "--abort").CombinedOutput(); aerr != nil && len(files) > 0 {
		return fmt.Errorf("merge of %s conflicted and git merge --abort failed, abort by hand: %v (%s)", base, aerr, bytes.TrimSpace(abort))
	}
	if len(files) > 0 {
		return fmt.Errorf("syncing %s into the lane conflicted in %s; lane unchanged, resolve it in the lane "+
			"(worktree land --resolve-agent <agent>) and re-run", base, strings.Join(strings.Fields(string(files)), ", "))
	}
	return fmt.Errorf("syncing %s into the lane: %v (%s)", base, err, bytes.TrimSpace(out))
}

// dirtyPaths is the set of dirty files (deleted ones included) of root's checkout, so a fix pass's edits stand apart.
func dirtyPaths(ctx context.Context, root string) (map[string]struct{}, error) {
	lines, err := worktree.Candidates(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("snapshot dirty files: %w", err)
	}
	set := make(map[string]struct{}, len(lines))
	for _, l := range lines {
		if _, p, _ := strings.Cut(l, " "); filepath.IsLocal(p) {
			set[p] = struct{}{}
		}
	}
	return set, nil
}

// commitFixes commits files a fix pass newly dirtied in a linked lane; earlier dirt stays, no baseline commits nothing.
func (d *reviewLoop) commitFixes(ctx context.Context, before map[string]struct{}, beforeErr error) error {
	top, main := paths.CheckoutOf(d.root)
	if d.conceptDir != "" || top == "" || top == main { // a concept file or the primary checkout stays uncommitted
		return nil
	}
	if beforeErr != nil {
		return fmt.Errorf("fixes left uncommitted, no baseline: %w", beforeErr)
	}
	after, err := dirtyPaths(ctx, d.root)
	if err != nil {
		return fmt.Errorf("fixes left uncommitted: %w", err)
	}
	var files, kept []string
	for f := range after {
		if _, was := before[f]; was {
			kept = append(kept, f)
		} else {
			files = append(files, f)
		}
	}
	if len(kept) > 0 {
		slices.Sort(kept)
		loopLogf("left uncommitted, dirty before the pass: %s", strings.Join(kept, ", "))
	}
	if len(files) == 0 {
		return nil
	}
	slices.Sort(files)
	msg := fmt.Sprintf("fix(review): round %d fixes (%s)", len(d.st.Rounds), d.st.ID)
	if err := worktree.Commit(ctx, worktree.CommitRequest{Dir: d.root, Message: msg, Paths: files, Out: io.Discard}); err != nil {
		return fmt.Errorf("commit fixes (%s): %w", strings.Join(files, ", "), err)
	}
	loopLogf("committed %d fixed file(s)", len(files))
	return nil
}
