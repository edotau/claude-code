package lane

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// State is one lane's metadata plus its live position against Target; it is computed and never stored.
type State struct {
	subagents.Lane
	Ahead   int    `json:"ahead"`             // commits on the lane branch not on Target
	Behind  int    `json:"behind"`            // commits on Target not on the lane branch
	Dirty   bool   `json:"dirty"`             // uncommitted or untracked changes in the worktree
	Queued  bool   `json:"queued"`            // a land-queue ref for the lane exists on Target
	Landed  bool   `json:"landed"`            // refs/lanes/<lane>/landed exists
	Ejected bool   `json:"ejected"`           // refs/lanes/<lane>/ejected exists
	Problem string `json:"problem,omitempty"` // why a live field could not be measured
}

// Status lists every recorded lane; a lane whose worktree is gone reports status removed.
func Status(ctx context.Context, repo string) ([]subagents.Lane, error) {
	states, err := Inspect(ctx, repo)
	lanes := make([]subagents.Lane, 0, len(states))
	for _, state := range states {
		lanes = append(lanes, state.Lane)
	}
	return lanes, err
}

// Inspect lists every recorded lane with ahead, behind, dirty, queued and receipt state, sorted by name.
func Inspect(ctx context.Context, repo string) ([]State, error) {
	all, err := gitx.ListRefs(ctx, repo, gitx.LanesPrefix)
	if err != nil {
		return nil, err
	}
	heads, err := gitx.ListRefs(ctx, repo, "refs/heads/")
	if err != nil {
		return nil, err
	}
	queues := make(map[string]map[ids.LaneName]bool)
	var states []State
	for name := range all {
		lane, ok := strings.CutSuffix(strings.TrimPrefix(name, gitx.LanesPrefix), "/meta")
		if !ok || !ids.LaneName(lane).IsValid() {
			continue
		}
		state, err := inspectLane(ctx, repo, ids.LaneName(lane), all, heads, queues)
		if err != nil {
			return states, err
		}
		states = append(states, state)
	}
	slices.SortFunc(states, func(a, b State) int { return strings.Compare(string(a.Name), string(b.Name)) })
	return states, nil
}

func inspectLane(ctx context.Context, repo string, name ids.LaneName, all, heads map[string]string,
	queues map[string]map[ids.LaneName]bool) (State, error) {
	lane, _, _, err := Load(ctx, repo, name)
	if err != nil {
		return State{}, err
	}
	state := State{Lane: lane}
	_, state.Landed = all[gitx.LandedRef(name)]
	_, state.Ejected = all[gitx.EjectedRef(name)]
	queued, err := queuedLanes(ctx, repo, lane.Target, queues)
	if err != nil {
		return state, err
	}
	state.Queued = queued[name]
	var problems []string
	if _, err := os.Lstat(lane.Path); errors.Is(err, os.ErrNotExist) {
		state.Status = status.LaneRemoved
	} else if err != nil {
		problems = append(problems, err.Error())
	} else if entries, err := gitx.StatusPorcelain(ctx, lane.Path); err != nil {
		problems = append(problems, err.Error())
	} else {
		state.Dirty = len(entries) > 0
	}
	if ahead, behind, msg := laneDivergence(ctx, repo, state.Status, lane.Target, lane.Branch, heads); msg != "" {
		problems = append(problems, msg)
	} else {
		state.Ahead, state.Behind = ahead, behind
	}
	state.Problem = strings.Join(problems, "; ")
	return state, nil
}

// laneDivergence skips deleted branches on removed lanes and avoids shelling out when a ref is missing.
func laneDivergence(
	ctx context.Context, repo string, st status.LaneStatus, target, branch string, heads map[string]string,
) (int, int, string) {
	if target == "" || branch == "" {
		return 0, 0, "lane has no target or branch"
	}
	if _, ok := heads["refs/heads/"+branch]; !ok {
		if st == status.LaneRemoved {
			return 0, 0, ""
		}
		return 0, 0, "branch " + branch + " not found"
	}
	if _, ok := heads["refs/heads/"+target]; !ok {
		return 0, 0, "target " + target + " not found"
	}
	ahead, behind, err := divergence(ctx, repo, target, branch)
	if err != nil {
		return 0, 0, err.Error()
	}
	return ahead, behind, ""
}

// queuedLanes caches the set of lanes with a queue ref on target, so each target is listed once.
func queuedLanes(ctx context.Context, repo, target string,
	cache map[string]map[ids.LaneName]bool) (map[ids.LaneName]bool, error) {
	if set, ok := cache[target]; ok || target == "" {
		return set, nil
	}
	entries, err := gitx.ListQueue(ctx, repo, target)
	if err != nil {
		return nil, err
	}
	set := make(map[ids.LaneName]bool, len(entries))
	for _, entry := range entries {
		set[entry.Ref.Lane()] = true
	}
	cache[target] = set
	return set, nil
}

// divergence counts commits only on branch (ahead) and only on target (behind).
func divergence(ctx context.Context, repo, target, branch string) (int, int, error) {
	if target == "" || branch == "" {
		return 0, 0, errors.New("lane has no target or branch")
	}
	out, err := proc.Git(ctx, repo, "--no-optional-locks", "rev-list", "--left-right", "--count",
		"--end-of-options", "refs/heads/"+target+"...refs/heads/"+branch)
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("unexpected rev-list count output %q", out)
	}
	behind, errBehind := strconv.Atoi(fields[0])
	ahead, errAhead := strconv.Atoi(fields[1])
	return ahead, behind, errors.Join(errBehind, errAhead)
}
