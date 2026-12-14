package cli

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

// benchProbeTimeout bounds one proxy health read; a slow or absent proxy reads as idle.
const benchProbeTimeout = 2 * time.Second

// benchDispatchReader is shared across probe calls so repeat reads reuse its parsed-record cache.
var benchDispatchReader = sync.OnceValue(func() *tree.Reader { return tree.NewReader(agents.DispatchDir()) })

// benchHostProbe reads proxy load and running dispatches outside this process's own lineage for analyze.bench.
func benchHostProbe(ctx context.Context) analyze.HostLoad {
	var load analyze.HostLoad
	pctx, cancel := context.WithTimeout(ctx, benchProbeTimeout)
	defer cancel()
	st, err := (&daemon.Lifecycle{StateDir: paths.StateDir()}).Status(pctx)
	switch {
	case err != nil:
		load.Err = err.Error()
	case st.Health != nil:
		load.Inflight, load.Leases, load.ProxyDispatches = st.Health.Inflight, st.Health.Leases, st.Health.Dispatches
	}
	self := ids.DispatchID(os.Getenv(subagents.DispatchIDEnv))
	load.RunningDispatches = runningForeignDispatches(benchDispatchReader().Read(), self)
	return load
}

// runningForeignDispatches counts live running dispatch records that are neither self nor one of its ancestors.
func runningForeignDispatches(read tree.ReadResult, self ids.DispatchID) int {
	byID := make(map[ids.DispatchID]*subagents.Dispatch, len(read.Records))
	for _, r := range read.Records {
		if r.Dispatch != nil {
			byID[r.Dispatch.ID] = r.Dispatch
		}
	}
	lineage := map[ids.DispatchID]bool{}
	for id := self; id != "" && !lineage[id]; {
		lineage[id] = true
		d, ok := byID[id]
		if !ok {
			break
		}
		id = d.Trace.Parent
	}
	var n int
	for id, d := range byID {
		if d.Status == status.DispatchRunning && d.PID > 0 && d.PIDStart != "" && !lineage[id] && proc.Alive(d.PID, d.PIDStart) {
			n++
		}
	}
	return n
}
