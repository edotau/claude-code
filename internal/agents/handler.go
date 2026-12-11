package agents

import (
	"cmp"
	"context"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/workflow"
)

// runConfiguredDispatch applies the matched roster contract onto spec and supervises dispatch hops.
func runConfiguredDispatch(
	ctx context.Context, reg *drivers.Registry, run DispatchRun, hops []route.Resolved, spec subagents.LaunchSpec,
) (dispatchexec.Result, error) {
	roster := workflow.LoadRosterDir(defaultAgentsDir(run.agentsDir))
	target := cmp.Or(strings.TrimSpace(run.AgentType), string(hops[0].Agent))
	if entry, ok := roster.Lookup(target); ok {
		wantContract := run.Role != "" || len(run.OutputSchema) > 0
		entry.ApplyToSpec(&spec, roster, wantContract)
	}
	cStore, cid, err := openDispatchContract(run, spec.Trace.Dispatch, hops[0])
	if err != nil {
		return dispatchexec.Result{}, err
	}
	hold, err := liveHolderFor(run)
	if err != nil {
		_ = settleDispatchContract(cStore, cid, dispatchexec.Result{}, err)
		return dispatchexec.Result{}, err
	}
	sup := dispatchexec.New(DispatchDir(), reg, nil).
		WithPrepare(gateway.PrepareDispatchHop).WithRetry(run.retry)
	if hold != nil {
		sup = sup.WithHolder(hold.holder)
	}
	res, runErr := sup.Run(ctx, spec, hops)
	_ = settleDispatchContract(cStore, cid, res, runErr)
	if hold != nil {
		if runErr != nil || res.Completion.Status != status.DispatchOK {
			_ = hold.close()
		} else if run.HoldWait {
			hold.wait(ctx)
		}
	}
	return res, runErr
}
