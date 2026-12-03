package claude

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// setLaneOrResume enters a quick lane when interactive lane mode is on, else resolves a cross-worktree --resume.
func setLaneOrResume(ctx context.Context, plan *agent.Plan, o agent.LaunchOptions, args []string) {
	if name := laneName(ctx, o, args); name != "" {
		setLane(plan, name)
		return
	}
	setResumeTarget(ctx, plan, args)
}

// setResumeTarget locates a --resume session stored under a sibling or cleaned worktree and prepares cwd or re-home.
func setResumeTarget(ctx context.Context, plan *agent.Plan, args []string) {
	rid := flagArg(args, "-r", "--resume")
	if rid == "" {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	cfg := paths.ConfigDir()
	if paths.IsFile(filepath.Join(cfg, "projects", paths.ProjectSlug(cwd), rid+".jsonl")) {
		return
	}
	store, err := lane.OpenStore(cwd)
	if err != nil {
		return
	}
	metas, _ := store.List(ctx)
	wtPath, orphanDir := lane.FindSession(cfg, store.LanesRoot, store.MainDir, rid, metas)
	if wtPath != "" {
		attachWorktreeResume(plan, wtPath, rid)
		return
	}
	if orphanDir != "" {
		attachOrphanResume(plan, cfg, orphanDir, store.MainDir, cwd, rid)
	}
}

func attachWorktreeResume(plan *agent.Plan, wtPath, rid string) {
	name := filepath.Base(wtPath)
	plan.Lane = name
	plan.Before = func() {
		absolutizePaths(plan)
		fmt.Fprintf(os.Stderr, "claude-code: resuming %s in worktree %s (%s)\n", rid, name, wtPath)
		if err := chdirLane(wtPath, "resumed in worktree "+name); err != nil {
			fmt.Fprintf(os.Stderr, "claude-code: could not enter worktree %s (%v); starting in place\n", wtPath, err)
		}
	}
}

func attachOrphanResume(plan *agent.Plan, cfg, orphanDir, mainDir, cwd, rid string) {
	plan.Before = func() {
		moved, err := lane.RehomeSession(cfg, orphanDir, mainDir, rid)
		if err != nil {
			fmt.Fprintf(os.Stderr, "claude-code: could not re-home session %s (%v)\n", rid, err)
			return
		}
		if moved {
			fmt.Fprintf(os.Stderr, "claude-code: re-homed session %s into %s\n", rid, mainDir)
		}
		if !paths.SamePath(cwd, mainDir) {
			absolutizePaths(plan)
			_ = chdirLane(mainDir, "resumed in main checkout")
		}
	}
}
