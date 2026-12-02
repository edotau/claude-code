package wthook

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/sweep"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// Create provisions a lane through Lanes v2 and prints its path; it fails CLOSED.
func Create(in *core.Input) core.Result {
	var stderr bytes.Buffer
	name := strings.TrimSpace(in.Nested("name"))
	wtPath := strings.TrimSpace(in.Nested("worktree_path"))
	if name == "" && wtPath == "" {
		fmt.Fprintln(&stderr, "worktree-create: payload has no name or worktree_path")
		return core.ExitResult(1, stderr.String())
	}
	ctx, cancel := core.HookContext("worktree-create")
	defer cancel()
	out, err := adapter.HandleCreate(ctx, adapter.CreateInput{
		Name: name, Branch: in.Nested("branch"), WorktreePath: wtPath,
		CWD: in.CWD, SessionID: in.SessionID,
	}, &stderr)
	if err != nil {
		fmt.Fprintf(&stderr, "worktree-create: %v\n", err)
		return core.ExitResult(1, stderr.String())
	}
	main := paths.MainCheckout(out.Path)
	if main != "" {
		_ = worktree.OpenLedger(main, filepath.Base(out.Path), out.Path, out.Branch, out.Meta.Base, "HEAD", in.SessionID)
	}
	res := core.ExitResult(core.ExitProceed, stderr.String())
	res.Stdout = strings.TrimSpace(out.Path)
	return res
}

// Remove sweeps a hook-created lane through Lanes v2; kept or errored is exit 1.
func Remove(in *core.Input, stderr io.Writer) int {
	path := in.Nested("worktree_path")
	if path == "" {
		fmt.Fprintln(stderr, "worktree-remove: payload has no worktree_path")
		return 1
	}
	ctx, cancel := core.HookContext("worktree-remove")
	defer cancel()
	main := paths.MainCheckout(path)
	head, _ := gitx.New(path).RevParse(ctx, "HEAD")
	res, err := adapter.HandleRemove(ctx, adapter.RemoveInput{
		WorktreePath: path, CWD: in.CWD, DeleteBranch: true, IsInUse: worktree.InUseBy,
	})
	if err != nil {
		fmt.Fprintf(stderr, "worktree-remove: %v\n", err)
		return 1
	}
	for _, k := range res.Kept {
		fmt.Fprintf(stderr, "worktree-remove: kept %s: %s\n", k.Path, k.Reason)
	}
	for _, e := range res.Errors {
		fmt.Fprintf(stderr, "worktree-remove: %v\n", e)
	}
	if len(res.Kept) > 0 || len(res.Errors) > 0 {
		return 1
	}
	if main != "" {
		branchDeleted := len(res.Removed) > 0 && res.Removed[0].BranchDeleted
		_ = worktree.CloseLedger(main, filepath.Base(filepath.Clean(path)), worktree.LedgerClose{
			Via: "remove", Head: head, BranchDeleted: branchDeleted,
		})
	}
	return core.ExitProceed
}

// runCleanEnd sweeps the repo's merged/idle lanes via Lanes v2, one stdout (log) line each.
func runCleanEnd(cwd string) {
	ctx := context.Background()
	store, err := lane.OpenStore(cwd)
	if err != nil {
		return
	}
	rw := refs.NewWriter(store.MainDir)
	defer func() { _ = rw.Close() }()
	res, err := sweep.Sweep(ctx, rw, sweep.SweepOptions{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir,
		TargetRef: "HEAD", DeleteBranches: true, KeepFresh: true, IsInUse: worktree.InUseBy,
	})
	if err != nil {
		fmt.Println("worktree-clean-end: " + err.Error())
		return
	}
	for _, r := range res.Removed {
		fmt.Println("worktree-clean-end: removed " + r.Path)
	}
}
