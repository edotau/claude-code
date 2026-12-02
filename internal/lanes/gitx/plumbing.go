package gitx

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// RevParse resolves rev to its verified object name via git rev-parse --verify.
func (r *Runner) RevParse(ctx context.Context, rev string) (string, error) {
	out, err := r.Read(ctx, "rev-parse", "--verify", "--quiet", rev)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// GitPath resolves rel inside the repository's git dir as an absolute path.
func (r *Runner) GitPath(ctx context.Context, rel string) (string, error) {
	out, err := r.Read(ctx, "rev-parse", "--path-format=absolute", "--git-path", rel)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// CommonDir resolves the repository's shared git-common-dir as an absolute path.
func (r *Runner) CommonDir(ctx context.Context) (string, error) {
	out, err := r.Read(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// IsAncestor reports whether anc is an ancestor of desc; exit code 1 returns (false, nil).
func (r *Runner) IsAncestor(ctx context.Context, anc, desc string) (bool, error) {
	_, err := r.Read(ctx, "merge-base", "--is-ancestor", anc, desc)
	if code, ok := exitCode(err); ok && code == 1 && ctx.Err() == nil {
		return false, nil
	}
	return err == nil, err
}

// MergeBase returns the best common ancestor of a and b.
func (r *Runner) MergeBase(ctx context.Context, a, b string) (string, error) {
	out, err := r.Read(ctx, "merge-base", a, b)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// DiffNames lists the NUL-separated file paths touched between from and to.
func (r *Runner) DiffNames(ctx context.Context, from, to string) ([]string, error) {
	out, err := r.Read(ctx, "--literal-pathspecs", "diff", "--name-only", "-z", "--no-renames",
		"--ignore-submodules=none", from, to, "--")
	if err != nil {
		return nil, err
	}
	return textutil.SplitNUL(string(out)), nil
}

// PatchID computes the stable patch-id of git diff base..tip; an empty diff returns ("", nil).
func (r *Runner) PatchID(ctx context.Context, base, tip string) (string, error) {
	diff, err := r.Read(ctx, "diff", "--no-ext-diff", "--no-textconv", "--full-index", "--binary", base+".."+tip)
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(diff)) == 0 {
		return "", nil
	}
	cmd := r.Command(ctx, true, "patch-id", "--stable")
	cmd.Stdin = bytes.NewReader(diff)
	out, err := proc.CombinedOutputCapped(cmd)
	if err != nil {
		return "", wrapGitErr([]string{"patch-id", "--stable"}, out, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return "", nil
	}
	return fields[0], nil
}

// Cherry returns the unmerged (+) commit OIDs in upstream..head via git cherry.
func (r *Runner) Cherry(ctx context.Context, upstream, head string) ([]string, error) {
	out, err := r.Read(ctx, "cherry", upstream, head)
	if err != nil {
		return nil, err
	}
	var oids []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if sha, ok := strings.CutPrefix(strings.TrimSpace(line), "+ "); ok && sha != "" {
			oids = append(oids, strings.TrimSpace(sha))
		}
	}
	return oids, nil
}

// WorktreeEntry is one record from git worktree list --porcelain -z.
type WorktreeEntry struct {
	Path, Head, Branch, LockReason   string
	Bare, Detached, Locked, Prunable bool
}

// WorktreeList parses git worktree list --porcelain -z.
func (r *Runner) WorktreeList(ctx context.Context) ([]WorktreeEntry, error) {
	out, err := r.Read(ctx, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	return parseWorktreeList(string(out)), nil
}

func parseWorktreeList(out string) []WorktreeEntry {
	var entries []WorktreeEntry
	for rec := range strings.SplitSeq(out, "\x00\x00") {
		if rec = strings.Trim(rec, "\x00"); rec != "" {
			if e := parseWorktreeRecord(rec); e.Path != "" {
				entries = append(entries, e)
			}
		}
	}
	return entries
}

func parseWorktreeRecord(rec string) WorktreeEntry {
	var e WorktreeEntry
	for line := range strings.SplitSeq(rec, "\x00") {
		key, val, hasVal := strings.Cut(line, " ")
		switch key {
		case "worktree":
			e.Path = val
		case "HEAD":
			e.Head = val
		case "branch":
			e.Branch = strings.TrimPrefix(val, "refs/heads/")
		case "bare":
			e.Bare = true
		case "detached":
			e.Detached = true
		case "locked":
			e.Locked = true
			if hasVal {
				e.LockReason = val
			}
		case "prunable":
			e.Prunable = true
		}
	}
	return e
}

// StatusEntry is one file record from git status --porcelain=v2 -z.
type StatusEntry struct {
	XY, Path string
}

// StatusV2 parses git status --porcelain=v2 -z --untracked-files=normal.
func (r *Runner) StatusV2(ctx context.Context) ([]StatusEntry, error) {
	out, err := r.Read(ctx, "status", "--porcelain=v2", "-z", "--untracked-files=normal")
	if err != nil {
		return nil, err
	}
	return parseStatusV2(string(out)), nil
}

func parseStatusV2(out string) []StatusEntry {
	var entries []StatusEntry
	for out != "" {
		var rec string
		rec, out, _ = strings.Cut(out, "\x00")
		if len(rec) < 2 {
			continue
		}
		switch rec[0] {
		case '1':
			if e, ok := parseStatusFields(rec, 8); ok {
				entries = append(entries, e)
			}
		case '2':
			if e, ok := parseStatusFields(rec, 9); ok {
				entries = append(entries, e)
			}
			_, out, _ = strings.Cut(out, "\x00") // consume rename/copy origPath
		case 'u':
			if e, ok := parseStatusFields(rec, 10); ok {
				entries = append(entries, e)
			}
		case '?', '!':
			entries = append(entries, StatusEntry{XY: string([]byte{rec[0], rec[0]}), Path: rec[2:]})
		}
	}
	return entries
}

func parseStatusFields(rec string, spacesBeforePath int) (StatusEntry, bool) {
	rest := rec
	var xy string
	for i := range spacesBeforePath {
		field, tail, ok := strings.Cut(rest, " ")
		if !ok {
			return StatusEntry{}, false
		}
		if i == 1 {
			xy = field
		}
		rest = tail
	}
	return StatusEntry{XY: xy, Path: rest}, rest != ""
}

// MergeTreeResult holds the outcome of a 3-way in-memory merge-tree operation.
type MergeTreeResult struct {
	Clean     bool
	TreeOID   string
	Conflicts []string
}

// MergeTree runs git merge-tree --write-tree --no-messages -z --name-only for ours and theirs.
func (r *Runner) MergeTree(ctx context.Context, base, ours, theirs string) (MergeTreeResult, error) {
	args := []string{"merge-tree", "--write-tree", "--no-messages", "-z", "--name-only"}
	if base != "" {
		args = append(args, "--merge-base="+base)
	}
	args = append(args, ours, theirs)
	out, err := r.Write(ctx, args...)
	if err == nil {
		return parseOneMergeTree(out, true), nil
	}
	if code, ok := exitCode(err); ok && code == 1 && ctx.Err() == nil {
		return parseOneMergeTree(out, false), nil
	}
	return MergeTreeResult{}, fmt.Errorf("git merge-tree: %w", err)
}

func parseOneMergeTree(out []byte, clean bool) MergeTreeResult {
	fields := textutil.SplitNUL(string(out))
	var res MergeTreeResult
	res.Clean = clean
	if len(fields) > 0 {
		res.TreeOID = fields[0]
		if !clean && len(fields) > 1 {
			res.Conflicts = fields[1:]
		}
	}
	return res
}
