package agents

import (
	"cmp"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

func waitViaDaemon(ctx context.Context, want []string, timeout time.Duration) ([]dispatchRow, bool) {
	client := gateway.DaemonDispatchClient(ctx)
	if client == nil {
		return nil, false
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	rows := make([]dispatchRow, len(want))
	var wg sync.WaitGroup
	fallback := false
	var mu sync.Mutex
	for i, raw := range want {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			snap, err := client.Wait(ctx, ids.DispatchID(id))
			if err != nil {
				if errors.Is(err, daemon.ErrDispatchNotFound) {
					rows[idx] = dispatchRow{ID: id, Status: dispatchNotFound}
					return
				}
				if ctx.Err() != nil {
					rows[idx] = dispatchRow{ID: id, Status: string(status.DispatchRunning), Note: "still running when the wait ended"}
					return
				}
				mu.Lock()
				fallback = true
				mu.Unlock()
				return
			}
			rows[idx] = rowFromSnapshot(id, snap)
		}(i, raw)
	}
	wg.Wait()
	return rows, !fallback
}

func rowFromSnapshot(id string, snap daemon.DetachedSnapshot) dispatchRow {
	st := string(snap.Info.Status)
	if st == "" {
		st = dispatchNotFound
	}
	return dispatchRow{ID: id, Status: st, Note: snap.Info.Error, Dispatch: snap.Dispatch}
}

func cancelViaDaemon(ctx context.Context, timeout time.Duration, row *dispatchRow) bool {
	client := gateway.DaemonDispatchClient(ctx)
	if client == nil {
		return false
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	snap, err := client.Cancel(ctx, ids.DispatchID(row.ID))
	if err != nil {
		return false
	}
	*row = rowFromSnapshot(row.ID, snap)
	row.Note = strings.Trim("canceled via daemon; "+row.Note, "; ")
	return true
}

func launchViaDaemon(
	id ids.DispatchID, primary route.Hop, workdir string, df dispatchFlags, childArgs []string,
) (bgDispatchReport, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := gateway.DaemonDispatchClient(ctx)
	if client == nil {
		return bgDispatchReport{}, false
	}
	info, err := client.Start(ctx, daemon.DetachedStart{
		ID: id, Agent: primary.Route.Agent, Model: primary.Route.Model,
		Workdir: workdir, Task: df.rf.Task, Args: childArgs,
		Owner: HostSession(), Parent: ids.DispatchID(cmp.Or(df.parent, os.Getenv(DispatchIDEnv))),
		Depth: DispatchDepth(),
	})
	if err != nil {
		return bgDispatchReport{}, false
	}
	return bgDispatchReport{
		ID: info.ID, Agent: primary.Route.Agent, AgentType: cmp.Or(strings.TrimSpace(df.agentType), string(primary.Route.Agent)),
		Model: route.ModelID(primary.Route.DisplayModel()), Status: cmp.Or(string(info.Status), "running"),
		PID: info.PID, LogPath: info.LogPath, Detached: true,
	}, true
}
