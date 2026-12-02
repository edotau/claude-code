package claude

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/lanes/sweep"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// quickLanePrefix starts the name of a launcher-made lane.
const quickLanePrefix = "quick-"

// enterLane creates the quick lane (after sweeping idle ones) and chdirs into it; on failure it starts in place.
func enterLane(name string) {
	if err := intoLane(name); err != nil {
		fmt.Fprintf(os.Stderr, "claude-code: quick lane %s not started (%v); starting in place\n", name, err)
	}
}

// sweepQuickLanes removes merged/idle quick-* lanes without touching busy or unmerged ones.
func sweepQuickLanes(ctx context.Context, cwd string) {
	store, err := lane.OpenStore(cwd)
	if err != nil {
		return
	}
	metas, err := store.List(ctx)
	if err != nil {
		return
	}
	var names []string
	for _, m := range metas {
		if strings.HasPrefix(m.Name, quickLanePrefix) {
			names = append(names, m.Name)
		}
	}
	if len(names) == 0 {
		return
	}
	rw := refs.NewWriter(store.MainDir)
	defer func() { _ = rw.Close() }()
	_, _ = sweep.Sweep(ctx, rw, sweep.SweepOptions{
		MainDir: store.MainDir, LanesRoot: store.LanesRoot, CommonGitDir: store.CommonGitDir,
		TargetRef: "HEAD", OnlyNames: names, DeleteBranches: true, KeepFresh: true, IsInUse: worktree.InUseBy,
	})
}

// intoLane does enterLane's work and returns the first step's failure.
func intoLane(name string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ctx := context.Background()
	sweepQuickLanes(ctx, cwd)
	out, err := adapter.HandleCreate(ctx, adapter.CreateInput{
		Name: name, CWD: cwd, SessionID: "launch",
	}, os.Stderr)
	if err != nil {
		return err
	}
	dest := out.Path
	if err := proc.Chdir(dest); err != nil {
		return err
	}
	if envErr := proc.Setenv("PWD", dest); envErr != nil {
		fmt.Fprintf(os.Stderr, "claude-code: entered quick lane %s but PWD not updated (%v)\n", name, envErr)
	}
	return nil
}

// setLane makes plan start in the quick lane name; an empty name leaves it in place.
func setLane(plan *agent.Plan, name string) {
	if name == "" {
		return
	}
	plan.Lane = name
	plan.Before = func() {
		absolutizePaths(plan)
		enterLane(name)
	}
}

// pathFlags take a path (or inline JSON, which is left alone) as their value.
var pathFlags = map[string]bool{
	"--add-dir": true, "--settings": true, "--mcp-config": true, "--plugin-dir": true,
	"--system-prompt-file": true, "--append-system-prompt-file": true,
}

// absolutizePaths resolves relative path-flag values in plan.Argv so they survive the lane chdir.
func absolutizePaths(plan *agent.Plan) {
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	abs := func(v string) string {
		if v == "" || filepath.IsAbs(v) || strings.HasPrefix(strings.TrimSpace(v), "{") { // inline JSON as readSettings tells it
			return v
		}
		return filepath.Join(cwd, v)
	}
	for i := 0; i < len(plan.Argv); i++ {
		a := plan.Argv[i]
		if k, v, ok := strings.Cut(a, "="); ok && pathFlags[k] {
			plan.Argv[i] = k + "=" + abs(v)
		} else if pathFlags[a] && i+1 < len(plan.Argv) {
			plan.Argv[i+1] = abs(plan.Argv[i+1])
			i++
		}
	}
}
