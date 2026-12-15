package lane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// patchFailed is git apply's per-file failure line; the trailing number is the first old line of the hunk.
var patchFailed = regexp.MustCompile(`(?m)^error: patch failed: (.+):\d+$`)

// land validates one leaf against its slot in table and applies its patch as one commit on the tip.
func (c *collector) land(ctx context.Context, table owners, slot int, leaf CollectLeaf) (subagents.LeafOutcome, error) {
	out := subagents.LeafOutcome{Index: leaf.Index, ID: leaf.ID, Status: leaf.Status, Route: leaf.Route,
		Usage: leaf.Usage, Handback: leaf.Handback, Err: leaf.Err, Apply: status.ApplyEmpty}
	if leaf.Status == status.ResultFailed || strings.TrimSpace(leaf.Patch) == "" {
		return out, nil
	}
	files, err := gitx.ParsePatch(leaf.Patch)
	if err != nil {
		out.Apply, out.Err = status.ApplyRejected, withErr(out.Err, leaf.ID, status.ErrSchema, "parse patch: "+err.Error())
		return out, nil
	}
	files, dropped := ownedAdds(table, slot, files)
	if len(dropped) > 0 {
		leaf.Patch = joinRaw(files)
	}
	out.Touched = touchedPaths(files)
	if out.Outside = table.outside(slot, out.Touched); len(out.Outside) > 0 {
		out.Apply = status.ApplyRejected
		return out, nil
	}
	if out.Outside = dropped; len(files) == 0 {
		return out, nil
	}
	if msg, err := c.based(ctx, leaf.Base); err != nil || msg != "" {
		out.Apply, out.Err = status.ApplyRejected, withErr(out.Err, leaf.ID, status.ErrUsage, msg)
		return out, err
	}
	conflict, err := c.apply(ctx, leaf, files)
	switch {
	case err != nil:
		return out, err
	case conflict != nil:
		out.Apply, out.Conflict = status.ApplyConflict, conflict
	default:
		out.Apply = status.ApplyApplied
	}
	return out, nil
}

// based returns a reason when the tip does not descend from base, and an error only when git itself failed.
func (c *collector) based(ctx context.Context, base string) (string, error) {
	if base == "" {
		return "patch names no base revision", nil
	}
	ok, err := gitx.IsAncestor(ctx, c.opts.Dir, base, c.tip)
	if ctx.Err() != nil {
		return "base check canceled", fmt.Errorf("consolidate: base %s: %w", base, ctx.Err())
	}
	if err != nil {
		return fmt.Sprintf("base %s does not resolve: %v", base, err), nil
	}
	if !ok {
		return fmt.Sprintf("base %s is not an ancestor of collector tip %s", base, c.tip), nil
	}
	return "", nil
}

// ownedAdds drops files the leaf created outside its owns, such as a built binary, and names them; the rest stay.
func ownedAdds(table owners, slot int, files []gitx.FileDiff) ([]gitx.FileDiff, []string) {
	kept := files[:0:0]
	var dropped []string
	for _, f := range files {
		if f.Status == "A" && !table.owns(slot, f.NewPath) {
			dropped = append(dropped, f.NewPath)
			continue
		}
		kept = append(kept, f)
	}
	return kept, dropped
}

// joinRaw rebuilds a patch from its file sections.
func joinRaw(files []gitx.FileDiff) string {
	var b strings.Builder
	for _, f := range files {
		b.WriteString(f.Raw)
	}
	return b.String()
}

// touchedPaths lists both sides of every file section, so a rename needs both paths owned.
func touchedPaths(files []gitx.FileDiff) []string {
	var paths []string
	for _, f := range files {
		for _, p := range []string{f.OldPath, f.NewPath} {
			if p != "" {
				paths = append(paths, p)
			}
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// apply commits the patch on success; on conflict the checkout returns to the previous tip before reporting.
func (c *collector) apply(ctx context.Context, leaf CollectLeaf, files []gitx.FileDiff) (*subagents.MergeConflict, error) {
	dir := c.opts.Dir
	check, err := gitx.ApplyCheck(ctx, dir, leaf.Patch)
	if err != nil {
		return nil, fmt.Errorf("consolidate: check leaf %d: %w", leaf.Index, err)
	}
	merged, err := gitx.Apply3Way(ctx, dir, leaf.Patch)
	if err != nil || merged.Applied {
		return nil, c.commit(ctx, leaf, err)
	}
	unmerged, err := gitx.Unmerged(ctx, dir)
	if rerr := gitx.Restore(ctx, dir, c.tip); rerr != nil || err != nil {
		return nil, fmt.Errorf("consolidate: restore after leaf %d: %w", leaf.Index, errors.Join(err, rerr))
	}
	conflict := subagents.MergeConflict{ID: leaf.ID, Base: leaf.Base,
		Files: conflictFiles(unmerged, check.Output+merged.Output, files)}
	conflict.Hunks, err = c.hunks(ctx, conflict.Files, files)
	return &conflict, err
}

// commit records an applied patch, or restores the tip when the apply or the commit failed.
func (c *collector) commit(ctx context.Context, leaf CollectLeaf, applyErr error) error {
	err := applyErr
	if err == nil {
		var tip string
		tip, err = gitx.Commit(ctx, c.opts.Dir, fmt.Sprintf("collect: leaf %d dispatch %s", leaf.Index, leaf.ID))
		if err == nil {
			c.tip = tip
			return nil
		}
	}
	if rerr := gitx.Restore(ctx, c.opts.Dir, c.tip); rerr != nil {
		err = errors.Join(err, rerr)
	}
	return fmt.Errorf("consolidate: apply leaf %d: %w", leaf.Index, err)
}

// conflictFiles prefers git's unmerged paths, then its failure lines, then every patched path.
func conflictFiles(unmerged []string, output string, files []gitx.FileDiff) []string {
	found := slices.Clone(unmerged)
	for _, match := range patchFailed.FindAllStringSubmatch(output, -1) {
		found = append(found, match[1])
	}
	if len(found) == 0 {
		found = touchedPaths(files)
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// hunks checks each hunk of a conflicting file alone against the restored tip; those that fail are the conflict.
func (c *collector) hunks(ctx context.Context, conflicted []string, files []gitx.FileDiff) ([]subagents.ConflictHunk, error) {
	var out []subagents.ConflictHunk
	for _, f := range files {
		name := cmp.Or(f.NewPath, f.OldPath)
		if !slices.Contains(conflicted, name) {
			continue
		}
		head := fileHeader(f.Raw)
		for _, h := range f.Hunks {
			one := head + strings.Join(append([]string{h.Header}, h.Lines...), "\n") + "\n"
			res, err := gitx.ApplyCheck(ctx, c.opts.Dir, one)
			if err != nil {
				return out, fmt.Errorf("consolidate: check hunk %q of %s: %w", h.Header, name, err)
			}
			if !res.Applied {
				out = append(out, subagents.ConflictHunk{File: name, Header: h.Header})
			}
		}
	}
	return out, nil
}

// fileHeader is the section text before its first hunk: the diff, index and ---/+++ lines.
func fileHeader(raw string) string {
	if i := strings.Index(raw, "\n@@ "); i >= 0 {
		return raw[:i+1]
	}
	return raw
}
