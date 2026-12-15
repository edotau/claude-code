package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// Sweep actions: the owner is alive, the ownerless process was stopped, or only a stale record was left.
const (
	sweepKept    = "kept"
	sweepStopped = "stopped"
	sweepCleared = "cleared"
)

// coworkerStopGrace is how long a stopped coworker group gets after SIGTERM before SIGKILL.
const coworkerStopGrace = 3 * time.Second

// CoworkerDir holds one record per pooled process the proxy's pools spawn.
func CoworkerDir() string { return filepath.Join(paths.StateDir(), "coworkers") }

// SweepResult is what the startup sweep did with one coworker record.
type SweepResult struct {
	Record servers.ServerRuntime
	Action string
	Err    error
}

// SweepCoworkers stops coworkers whose owning process is gone and drops their records; it reports, never blocks.
func SweepCoworkers(ctx context.Context, dir string) []SweepResult {
	recs, err := statefile.ReadCoworkers(dir)
	if err != nil {
		logx.Default().Component("coworkers").Warn("coworker records unreadable", "dir", dir, "error", err)
	}
	out := make([]SweepResult, 0, len(recs))
	for _, rt := range recs {
		out = append(out, sweepCoworker(ctx, dir, rt))
	}
	return out
}

// sweepCoworker keeps a record whose holder lives, else stops the process if it still runs and removes the record.
func sweepCoworker(ctx context.Context, dir string, rt servers.ServerRuntime) SweepResult {
	res := SweepResult{Record: rt, Action: sweepKept}
	if rt.Holder != nil && proc.AliveContext(ctx, rt.Holder.PID, rt.Holder.Start) {
		return res
	}
	res.Action = sweepCleared
	if rt.PID > 0 && proc.AliveContext(ctx, rt.PID, rt.Start) {
		res.Action, res.Err = sweepStopped, stopCoworkerGroup(ctx, rt.PID, rt.Start)
	}
	res.Err = errors.Join(res.Err, statefile.RemoveCoworker(dir, rt.ID))
	return res
}

// stopCoworkerGroup sends SIGTERM to the coworker's process group, then SIGKILL if it outlives the grace period.
func stopCoworkerGroup(ctx context.Context, pid int, start string) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	err = proc.SignalGroup(p, false)
	for deadline := time.Now().Add(coworkerStopGrace); time.Now().Before(deadline); {
		if !proc.AliveContext(ctx, pid, start) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.Join(err, proc.SignalGroup(p, true))
}

// sweepCoworkersAtStart runs the sweep once and logs every record it stopped or cleared with its trace.
func sweepCoworkersAtStart(ctx context.Context) {
	log := logx.Default().Component("coworkers")
	for _, res := range SweepCoworkers(ctx, CoworkerDir()) {
		if res.Action == sweepKept {
			continue
		}
		rt := res.Record
		args := []any{"id", rt.ID, "pid", rt.PID, "action", res.Action, "agent", rt.Agent, "runner", rt.Runner}
		if rt.Holder != nil {
			args = append(args, "holder", rt.Holder.PID)
		}
		if rt.Lease != nil {
			args = append(args, "dispatch", rt.Lease.Dispatch, "owner", rt.Lease.Owner)
		}
		if res.Err != nil {
			args = append(args, "error", res.Err)
		}
		log.Warn("ownerless coworker swept", args...)
	}
}
