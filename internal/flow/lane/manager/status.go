package manager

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
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/platform/proc"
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
	all, err := refs.ListRefs(ctx, repo, refs.LanesPrefix)
	if err != nil {
		return nil, err
	}
	queues := make(map[string]map[ids.LaneName]bool)
	var states []State
	for name := range all {
		lane, ok := strings.CutSuffix(strings.TrimPrefix(name, refs.LanesPrefix), "/meta")
		if !ok || !ids.LaneName(lane).IsValid() {
			continue
		}
		state, err := inspect(ctx, repo, ids.LaneName(lane), all, queues)
		if err != nil {
			return states, err
		}
		states = append(states, state)
	}
	slices.SortFunc(states, func(a, b State) int { return strings.Compare(string(a.Name), string(b.Name)) })
	return states, nil
}

func inspect(ctx context.Context, repo string, name ids.LaneName, all map[string]string,
	queues map[string]map[ids.LaneName]bool) (State, error) {
	lane, _, _, err := Load(ctx, repo, name)
	if err != nil {
		return State{}, err
	}
	state := State{Lane: lane}
	_, state.Landed = all[refs.LandedRef(name)]
	_, state.Ejected = all[refs.EjectedRef(name)]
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
	if state.Ahead, state.Behind, err = divergence(ctx, repo, lane.Target, lane.Branch); err != nil {
		problems = append(problems, err.Error())
	}
	state.Problem = strings.Join(problems, "; ")
	return state, nil
}

// queuedLanes caches the set of lanes with a queue ref on target, so each target is listed once.
func queuedLanes(ctx context.Context, repo, target string,
	cache map[string]map[ids.LaneName]bool) (map[ids.LaneName]bool, error) {
	if set, ok := cache[target]; ok || target == "" {
		return set, nil
	}
	entries, err := refs.ListQueue(ctx, repo, target)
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
