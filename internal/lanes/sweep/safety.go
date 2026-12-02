// Package sweep is the ledger-free async worktree cleanup worker and stale-lock sweeper.
package sweep

import (
	"context"
	"strings"

	"github.com/edotau/claude-code/internal/lanes/gitx"
)

// BranchSafety reports whether a branch's work is fully contained in a target ref.
type BranchSafety struct {
	Branch, OID string
	Safe        bool
	Method      string
	Unlanded    []string
}

// CheckBranchSafe reports ledger-free whether branch is landed (ancestry or no-op merge-tree).
func CheckBranchSafe(ctx context.Context, g *gitx.Runner, targetRef, branch string) (BranchSafety, error) {
	res := BranchSafety{Branch: branch}
	oid, err := g.RevParse(ctx, "refs/heads/"+branch)
	if err != nil || oid == "" {
		return res, nil // missing branch is never safe
	}
	res.OID = oid
	if ok, err := g.IsAncestor(ctx, oid, targetRef); err != nil {
		return res, err
	} else if ok {
		res.Safe, res.Method = true, "ancestor"
		return res, nil
	}
	same, err := treeUnchanged(ctx, g, targetRef, oid)
	if err != nil {
		return res, err
	}
	if same {
		res.Safe, res.Method = true, "merge-tree-noop"
		return res, nil
	}
	res.Unlanded, err = g.Cherry(ctx, targetRef, oid)
	return res, err
}

// treeUnchanged reports whether merging oid into targetRef leaves the target tree untouched.
func treeUnchanged(ctx context.Context, g *gitx.Runner, targetRef, oid string) (bool, error) {
	want, err := g.RevParse(ctx, targetRef+"^{tree}")
	if err != nil {
		return false, err
	}
	mt, err := g.MergeTree(ctx, "", targetRef, oid)
	if err != nil {
		return false, err
	}
	return mt.Clean && strings.TrimSpace(mt.TreeOID) == strings.TrimSpace(want), nil
}
