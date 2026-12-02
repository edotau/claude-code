package wthook

import (
	"bytes"
	"fmt"
	"io"
	"strings"

	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/lanes/adapter"
)

// createV2 provisions the lane through the Lanes v2 adapter (LANES_ENGINE=v2) and prints its path.
func createV2(in *core.Input) (core.Result, bool) {
	if !adapter.EngineV2Enabled() {
		return core.Result{}, false
	}
	var stderr bytes.Buffer
	ctx, cancel := core.HookContext("worktree-create")
	defer cancel()
	out, err := adapter.HandleCreate(ctx, adapter.CreateInput{
		Name: in.Nested("name"), Branch: in.Nested("branch"), WorktreePath: in.Nested("worktree_path"),
		CWD: in.CWD, SessionID: in.SessionID,
	}, &stderr)
	if err != nil {
		fmt.Fprintf(&stderr, "worktree-create: %v\n", err)
		return core.ExitResult(1, stderr.String()), true
	}
	res := core.ExitResult(core.ExitProceed, stderr.String())
	res.Stdout = strings.TrimSpace(out.Path)
	return res, true
}

// removeV2 sweeps the named lane through the Lanes v2 adapter; kept or errored is exit 1.
func removeV2(in *core.Input, path string, stderr io.Writer) (int, bool) {
	if !adapter.EngineV2Enabled() {
		return 0, false
	}
	ctx, cancel := core.HookContext("worktree-remove")
	defer cancel()
	res, err := adapter.HandleRemove(ctx, adapter.RemoveInput{
		WorktreePath: path, CWD: in.CWD, DeleteBranch: true, IsInUse: worktree.InUseBy,
	})
	if err != nil {
		fmt.Fprintf(stderr, "worktree-remove: %v\n", err)
		return 1, true
	}
	for _, k := range res.Kept {
		fmt.Fprintf(stderr, "worktree-remove: kept %s: %s\n", k.Path, k.Reason)
	}
	for _, e := range res.Errors {
		fmt.Fprintf(stderr, "worktree-remove: %v\n", e)
	}
	if len(res.Kept) > 0 || len(res.Errors) > 0 {
		return 1, true
	}
	return core.ExitProceed, true
}
