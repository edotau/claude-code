package agents

import (
	"cmp"
	"context"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/workflow"
)

type dispatchStepExecutor struct {
	reg   *drivers.Registry
	hops  []route.Resolved
	retry bool
	res   dispatchexec.Result
}

func (e *dispatchStepExecutor) RunStep(ctx context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return e.RunStepStream(ctx, spec, nil)
}

func (e *dispatchStepExecutor) RunStepStream(
	ctx context.Context, spec subagents.LaunchSpec, onMsg func(subagents.StreamMsg),
) (subagents.Completion, error) {
	var sink dispatchexec.Sink
	if onMsg != nil {
		sink = func(env event.StreamEnvelope) { onMsg(env.StreamMsg) }
	}
	res, err := dispatchexec.New(DispatchDir(), e.reg, sink).
		WithPrepare(gateway.PrepareDispatchHop).WithRetry(e.retry).Run(ctx, spec, e.hops)
	e.res = res
	return res.Completion, err
}

// NewDispatchAgentFactory builds a constructor-wired AgentFactory for agents/*.md over the unified handler.
func NewDispatchAgentFactory(
	agentsDir string, base subagents.LaunchSpec, exec workflow.Executor,
) *workflow.AgentFactory {
	return workflow.NewAgentFactory(workflow.AgentFactoryOptions{
		AgentsDir: defaultAgentsDir(agentsDir),
		Exec:      exec,
		Base:      base,
	})
}

// runConfiguredDispatch executes one DispatchRun through AgentFactory -> ConfiguredAgent.Run across every runner.
func runConfiguredDispatch(
	ctx context.Context, reg *drivers.Registry, run DispatchRun, hops []route.Resolved, spec subagents.LaunchSpec,
) (dispatchexec.Result, error) {
	exec := &dispatchStepExecutor{reg: reg, hops: hops, retry: run.retry}
	factory := NewDispatchAgentFactory(run.agentsDir, spec, exec)
	target := cmp.Or(strings.TrimSpace(run.AgentType), string(hops[0].Agent))
	ag, err := factory.CreateAgent(target)
	if err != nil {
		return dispatchexec.New(DispatchDir(), reg, nil).
			WithPrepare(gateway.PrepareDispatchHop).WithRetry(run.retry).Run(ctx, spec, hops)
	}
	tools := run.tools
	_, runErr := ag.Run(ctx, subagents.AgentEvent{
		ID:           spec.Trace.Dispatch,
		Mode:         subagents.RunModeDispatch,
		Prompt:       run.Prompt,
		Workdir:      run.Workdir,
		SessionID:    run.sessionID,
		Resolved:     hops[0],
		Role:         run.Role,
		Tools:        &tools,
		OutputSchema: run.OutputSchema,
	}, subagents.AgentState{
		Trace: spec.Trace,
		Depth: spec.Trace.Depth,
	})
	return exec.res, runErr
}
