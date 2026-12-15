package lane

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// CollectLeaf is one finished leaf of a fan-out: what it owned, the base it started from and the patch it produced.
type CollectLeaf struct {
	Index    int
	ID       ids.DispatchID
	Owns     []string // directory prefix, file or glob entries; the most specific match owns a path
	ReadOnly bool
	Base     string
	Patch    string // git diff --binary --full-index against Base
	Status   status.ResultStatus
	Route    route.Resolved
	Usage    meter.Usage
	Handback *subagents.Handback
	Err      *subagents.DispatchError
}

// Redispatch reruns the leaf at index once, from base, with the conflict that stopped its first patch.
type Redispatch func(ctx context.Context, index int, conflict subagents.MergeConflict, base string) (CollectLeaf, error)

// Polish runs one pass over the merged tree; touched lists every path the applied leaves and format changed.
type Polish func(ctx context.Context, base, tip string, touched []string) (CollectLeaf, error)

// CollectOptions configures one consolidation; empty Format, Lint or Test skips that check, a nil func skips its step.
type CollectOptions struct {
	Dir        string // the collector worktree; it must be clean
	Format     string
	Lint       string
	Test       string
	Redispatch Redispatch
	Polish     Polish
}

// collector carries the one mutable value, the tip, through a sequential consolidation.
type collector struct {
	opts CollectOptions
	tip  string
}

// Consolidate applies every leaf's patch in Index order, retries each conflict once, gates and polishes the result.
func Consolidate(ctx context.Context, opts CollectOptions, leaves []CollectLeaf) (subagents.Consolidation, error) {
	report := subagents.Consolidation{Schema: subagents.ConsolidationSchema}
	base, err := startCollector(ctx, opts.Dir)
	if err != nil {
		return report, err
	}
	report.Base, report.Tip = base, base
	ordered := byIndex(leaves)
	table, err := newOwners(ordered)
	if err != nil {
		return report, fmt.Errorf("consolidate owns: %w", err)
	}
	c := &collector{opts: opts, tip: base}
	for slot, leaf := range ordered {
		out, err := c.land(ctx, table, slot, leaf)
		report.Leaves, report.Tip = append(report.Leaves, out), c.tip
		if err != nil {
			return report, err
		}
	}
	err = c.retry(ctx, table, ordered, report.Leaves)
	if report.Tip = c.tip; err != nil {
		return report, err
	}
	report.Status = overall(report.Leaves)
	if report.Gate, report.Formatted, err = c.gate(ctx); err != nil {
		report.Tip = c.tip
		return report, err
	}
	report.Polish, err = c.polish(ctx, &report)
	report.Tip = c.tip
	return report, err
}

// startCollector refuses a dirty collector because restoring after a conflict resets the checkout to the tip.
func startCollector(ctx context.Context, dir string) (string, error) {
	if dir == "" {
		return "", errors.New("consolidate: collector worktree is required")
	}
	base, err := gitx.RevParse(ctx, dir, "HEAD^{commit}")
	if err != nil {
		return "", fmt.Errorf("consolidate: collector head: %w", err)
	}
	dirty, err := gitx.StatusPorcelain(ctx, dir)
	if err != nil {
		return "", fmt.Errorf("consolidate: collector status: %w", err)
	}
	if len(dirty) > 0 {
		return "", fmt.Errorf("consolidate: collector %q has %d uncommitted entries", dir, len(dirty))
	}
	return base, nil
}

// byIndex fixes plan order on a copy; ID breaks a duplicate Index so slice order never decides.
func byIndex(leaves []CollectLeaf) []CollectLeaf {
	ordered := slices.Clone(leaves)
	slices.SortStableFunc(ordered, func(a, b CollectLeaf) int {
		return cmp.Or(cmp.Compare(a.Index, b.Index), cmp.Compare(a.ID, b.ID))
	})
	return ordered
}

func (c *collector) retry(ctx context.Context, table owners, ordered []CollectLeaf, outs []subagents.LeafOutcome) error {
	if c.opts.Redispatch == nil {
		return nil
	}
	for slot := range outs {
		if outs[slot].Apply != status.ApplyConflict || outs[slot].Conflict == nil {
			continue
		}
		again, err := c.opts.Redispatch(ctx, ordered[slot].Index, *outs[slot].Conflict, c.tip)
		if ctx.Err() != nil {
			return fmt.Errorf("consolidate: redispatch leaf %d: %w", ordered[slot].Index, ctx.Err())
		}
		if err != nil {
			outs[slot].Err = withErr(outs[slot].Err, outs[slot].ID, status.ErrFatal, "redispatch: "+err.Error())
			continue
		}
		out, err := c.land(ctx, table, slot, again)
		out.Index, out.ID, out.Redispatch = outs[slot].Index, outs[slot].ID, again.ID
		outs[slot] = out
		if err != nil {
			return err
		}
	}
	return nil
}

// overall is ok only when every leaf is ok and landed or empty, failed when nothing applied.
func overall(outs []subagents.LeafOutcome) status.ResultStatus {
	ok, applied := true, 0
	for _, out := range outs {
		if out.Apply == status.ApplyApplied {
			applied++
		}
		if out.Status != status.ResultOK || (out.Apply != status.ApplyApplied && out.Apply != status.ApplyEmpty) {
			ok = false
		}
	}
	switch {
	case ok:
		return status.ResultOK
	case applied == 0:
		return status.ResultFailed
	}
	return status.ResultPartial
}

// withErr keeps a leaf's own error first and appends what the consolidator found.
func withErr(prev *subagents.DispatchError, id ids.DispatchID, kind status.ErrorKind, msg string) *subagents.DispatchError {
	if prev == nil {
		return &subagents.DispatchError{ID: id, Kind: kind, Message: msg}
	}
	next := *prev
	next.Message += "; " + msg
	return &next
}
