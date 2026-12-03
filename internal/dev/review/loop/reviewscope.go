package loop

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
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/dev/worktree"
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
		if _, err := gitReadRaw(ctx, root, "cat-file", "-e", base+":"+f); err == nil { // absent from base: new file
			if old, err = gitReadRaw(ctx, root, "show", base+":"+f); err != nil {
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

// gitReadRaw is read-only git via gitx (GIT_OPTIONAL_LOCKS=0, no auto-gc), uncapped; stdout is byte-for-byte.
func gitReadRaw(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := gitx.New(dir).Command(ctx, true, args...)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git -C %s %s: %w: %s", dir, strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// gitRead is gitReadRaw with trailing newlines trimmed, as proc.RunGit returned them.
func gitRead(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitReadRaw(ctx, dir, args...)
	return strings.TrimRight(out, "\n"), err
}

// headOf is root's HEAD commit.
func headOf(ctx context.Context, root string) (string, error) {
	return gitx.New(root).RevParse(ctx, "HEAD")
}

// linkedLane reports whether root is a linked worktree, not a primary checkout.
func linkedLane(root string) bool {
	top, main := paths.CheckoutOf(root)
	return top != "" && top != main
}

// cleanLane reports whether root is a linked worktree with no dirty or untracked file.
func cleanLane(ctx context.Context, root string) bool {
	if !linkedLane(root) {
		return false
	}
	out, err := gitReadRaw(ctx, root, "status", "--porcelain=v1", "--untracked-files=all")
	return err == nil && strings.TrimSpace(out) == ""
}

// laneScope starts a linked lane's review at refs/worktree/lane/base for --base main, or no scope flag on a clean lane.
func laneScope(ctx context.Context, root string, s diffScope, uncommitted bool) diffScope {
	out, _ := laneScopeUsed(ctx, root, s, uncommitted)
	return out
}

func laneScopeUsed(ctx context.Context, root string, s diffScope, uncommitted bool) (diffScope, bool) {
	if uncommitted || (s.Kind != "uncommitted" && (s.Kind != "base" || s.Ref != "main")) {
		return s, false
	}
	if !linkedLane(root) || (s.Kind == "uncommitted" && !cleanLane(ctx, root)) {
		return s, false
	}
	oid, err := gitx.New(root).RevParse(ctx, refs.WorktreeBaseRef)
	if err != nil || oid == "" {
		return s, false
	}
	return diffScope{Kind: "base", Ref: oid}, true
}

// pinnedDiff is the committed diff base..sha of a clean linked lane; ok false keeps the working-tree diff.
func pinnedDiff(ctx context.Context, root, base, sha string) (string, bool) {
	if base == "" || sha == "" || base == sha || !cleanLane(ctx, root) {
		return "", false
	}
	out, err := gitRead(ctx, root, "diff", "--end-of-options", base, sha)
	if err != nil || strings.TrimSpace(out) == "" {
		return "", false
	}
	return commitContext(ctx, root, base) + out, true
}

// reconcileLaneBase updates st.Base from WorktreeBaseRef when a LaneBase ledger's lane was rebased between rounds.
func reconcileLaneBase(ctx context.Context, root string, st reviewFile) (reviewFile, error) {
	if !st.LaneBase {
		return st, nil
	}
	oid, err := gitx.New(root).RevParse(ctx, refs.WorktreeBaseRef)
	if err != nil || oid == "" || oid == st.Base {
		return st, nil
	}
	tree := st.Tree
	updated, err := updateReview(st.ID, func(s *reviewFile) error { s.Base, s.ReviewedTree = oid, ""; return nil })
	if err != nil {
		return st, err
	}
	updated.Tree = cmp.Or(updated.Tree, tree)
	return updated, nil
}

// staleRound: a committed base-scope lane's patch changed since the newest round; a same-patch replay updates Base.
func (d *reviewLoop) staleRound(ctx context.Context) (bool, error) {
	if d.conceptDir != "" || d.o.Uncommitted || len(d.st.Rounds) == 0 || d.st.Base == d.st.Head {
		return false, nil
	}
	r, base := d.st.Rounds[len(d.st.Rounds)-1], cmp.Or(d.st.Base, d.st.Head)
	if r.ReviewedSHA == "" || r.ReviewedPatchID == "" || patchOf(d.root, base) == r.ReviewedPatchID {
		return false, nil
	}
	if d.st.LaneBase {
		if oid, err := gitx.New(d.root).RevParse(ctx, refs.WorktreeBaseRef); err == nil && oid != "" && oid != base {
			st, uerr := updateReview(d.st.ID, func(s *reviewFile) error { s.Base, s.ReviewedTree = oid, ""; return nil })
			if uerr != nil {
				return true, fmt.Errorf("persist replayed base: %w", uerr)
			}
			d.st, d.base = st, oid
			if patchOf(d.root, oid) == r.ReviewedPatchID {
				return false, nil
			}
		}
	}
	loopLogf("round %d findings are stale: the lane's patch changed since %.12s was reviewed; no fix pass, the next round "+
		"reviews the lane as it is", r.N, r.ReviewedSHA)
	return true, nil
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

// linksStayInside skips simplify when a symlink could carry a write out of the copy: only in-tree targets pass.
func linksStayInside(ctx context.Context, root, tree string) error {
	out, err := gitIn(ctx, root, "", "", "ls-tree", "-r", "-z", tree)
	if err != nil {
		return err
	}
	var paths []string
	links := map[string]bool{} // folded paths: macOS and Windows volumes match names case-insensitively
	for e := range strings.SplitSeq(strings.TrimRight(out, "\x00"), "\x00") {
		if meta, path, ok := strings.Cut(e, "\t"); ok && strings.HasPrefix(meta, "120000 ") {
			paths = append(paths, path)
			links[strings.ToLower(path)] = true
		}
	}
	for _, link := range paths {
		target, err := gitIn(ctx, root, "", "", "cat-file", "blob", tree+":"+link)
		if err != nil {
			return err
		}
		if !linkInside(link, target, links) {
			return errSymlink{link}
		}
	}
	return nil
}

// plainRelative is an ASCII, relative, slash-only target: a filesystem may fold Unicode (APFS NFD) past ToLower.
func plainRelative(link, target string) bool {
	if target == "" || path.IsAbs(target) || strings.ContainsAny(target, `\:`) { // no absolute, drive or backslash path
		return false
	}
	return !strings.ContainsFunc(link+target, func(r rune) bool { return r >= 0x80 })
}

// linkInside walks a link's target from the link's directory: relative, never above the root, through no other link.
func linkInside(link, target string, links map[string]bool) bool {
	if !plainRelative(link, target) {
		return false
	}
	var at []string // the link's directory, as path parts; a top-level link starts at the root
	if dir := path.Dir(link); dir != "." {
		at = strings.Split(dir, "/")
	}
	for part := range strings.SplitSeq(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if len(at) == 0 {
				return false
			}
			at = at[:len(at)-1]
		default:
			if at = append(at, part); links[strings.ToLower(strings.Join(at, "/"))] { // lexical ".." through a link is not its real parent
				return false
			}
		}
	}
	return true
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

// syncBaseIntoLane replays base..HEAD onto base in memory so the final round reviews what lands.
func syncBaseIntoLane(ctx context.Context, base string) error {
	cwd, _ := os.Getwd()
	root := paths.GitTop(ctx, cwd)
	if root == "" {
		loopLogf("sync of %s skipped: not a git work tree", base)
		return nil
	}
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
	msg := fmt.Sprintf("fix(review): round %d fixes (%s)", len(d.st.Rounds), d.st.ID)
	n, err := d.commitDirtied(ctx, before, beforeErr, "fixes", msg)
	if n > 0 {
		loopLogf("committed %d fixed file(s)", n)
	}
	return err
}

// commitDirtied commits the files newly dirty since before in a linked lane as msg and returns how many it committed.
func (d *reviewLoop) commitDirtied(ctx context.Context, before map[string]struct{}, beforeErr error, what, msg string) (int, error) {
	if d.conceptDir != "" || !linkedLane(d.root) { // a concept file or the primary checkout stays uncommitted
		return 0, nil
	}
	if beforeErr != nil {
		return 0, fmt.Errorf("%s left uncommitted, no baseline: %w", what, beforeErr)
	}
	after, err := dirtyPaths(ctx, d.root)
	if err != nil {
		return 0, fmt.Errorf("%s left uncommitted: %w", what, err)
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
		return 0, nil
	}
	slices.Sort(files)
	if err := worktree.Commit(ctx, worktree.CommitRequest{Dir: d.root, Message: msg, Paths: files, Out: io.Discard}); err != nil {
		return 0, fmt.Errorf("commit %s (%s): %w", what, strings.Join(files, ", "), err)
	}
	return len(files), nil
}
