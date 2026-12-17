package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/store/statefile"
)

func routingEvidence(ctx context.Context, agent string, rf ResolveFlags, now time.Time) *pick.Evidence {
	if agent == "" || rf.Model != "" && route.Runner(rf.Runner).Valid() ||
		rf.Pool == "" && rf.Tier == "" && rf.Runner != string(route.RunnerAuto) {
		return nil
	}
	e := &pick.Evidence{}
	if !route.Runner(rf.Runner).Valid() {
		e.Warm = warmRunners(ctx, agent, rf)
	}
	dir := filepath.Join(paths.StateDir(), "dispatch")
	index := fsx.Tail(filepath.Join(dir, dispatchexec.SessionIndexName), 32<<10)
	seen := make(map[ids.DispatchID]bool)
	for _, line := range slices.Backward(strings.Split(index, "\n")) {
		var link dispatchexec.SessionLink
		if json.Unmarshal([]byte(line), &link) != nil || link.Dispatch.Agent() != agent || seen[link.Dispatch] {
			continue
		}
		seen[link.Dispatch] = true
		d, err := readObservation(dir, link.Dispatch)
		if err != nil {
			slog.Debug("routing: unavailable dispatch observation", "dispatch", link.Dispatch)
		} else if d.Schema == dispatchexec.RecordSchema && d.ID == link.Dispatch && string(d.Route.Agent) == agent {
			e.Observe(d, now)
		}
		if len(seen) >= 24 {
			break
		}
	}
	return e
}

func readObservation(dir string, id ids.DispatchID) (subagents.Dispatch, error) {
	var d subagents.Dispatch
	f, err := os.Open(filepath.Join(dir, string(id)+".json"))
	if err != nil {
		return d, err
	}
	defer func() { _ = f.Close() }()
	err = json.NewDecoder(io.LimitReader(f, 128<<10)).Decode(&d)
	return d, err
}

// RunnerAffinity carries the actual launch scope; absent scope never earns a warm preference.
type RunnerAffinity struct {
	Workdir     string
	Tools       bool
	OpenCodeBin string
	OpenCodeEnv []string
}

func warmRunners(ctx context.Context, agent string, rf ResolveFlags) map[route.Runner]bool {
	if rf.Affinity == nil || rf.Session != "" {
		return nil
	}
	rows, err := statefile.ReadCoworkers(CoworkerDir())
	if err != nil {
		slog.Debug("routing: unavailable coworker records", "error", err)
	}
	return compatibleRunners(agent, rf.Affinity, rows, func(pid int, start string) bool {
		return start != "" && proc.AliveContext(ctx, pid, start)
	})
}

func compatibleRunners(agent string, scope *RunnerAffinity, rows []servers.ServerRuntime, alive func(int, string) bool) map[route.Runner]bool {
	warm := make(map[route.Runner]bool)
	for _, r := range rows {
		key := ""
		switch route.Runner(r.Runner) {
		case route.RunnerPi:
			key = pi.AffinityKey(scope.Workdir, scope.Tools)
		case route.RunnerServe:
			if r.Agent == agent && scope.OpenCodeBin != "" && scope.OpenCodeEnv != nil {
				key = opencode.AffinityKey(scope.OpenCodeBin, scope.OpenCodeEnv)
			}
		}
		if key == "" || r.SpecKey != key || r.Schema != 1 || r.Status != servers.ServerUp ||
			r.Lease != nil || r.Seats != 0 || r.Holder == nil {
			continue
		}
		if alive(r.Holder.PID, r.Holder.Start) && alive(r.PID, r.Start) {
			warm[route.Runner(r.Runner)] = true
		}
	}
	return warm
}
