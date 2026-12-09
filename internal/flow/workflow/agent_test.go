package workflow_test

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/workflow"
)

func TestLoadRosterDirAllSevenAgentsAndRunners(t *testing.T) {
	agentsDir := filepath.Join("..", "..", "..", "agents")
	roster := workflow.LoadRosterDir(agentsDir)
	want := []string{
		workflow.AgentTypeClaude, workflow.AgentTypeCodex, workflow.AgentTypeCopilot,
		workflow.AgentTypeGemini, workflow.AgentTypeOpencode,
		workflow.AgentTypeExplore, workflow.AgentTypePlan,
	}
	for _, name := range want {
		entry, ok := roster.Lookup(name)
		if !ok {
			t.Fatalf("missing roster entry %q in %s", name, agentsDir)
		}
		cfg := workflow.AgentConfigFromRoster(entry)
		if cfg.AgentType != name || len(cfg.AvailableRunners) == 0 {
			t.Fatalf("AgentConfigFromRoster(%s) = %+v", name, cfg)
		}
	}
	explore := workflow.ResolveAgentConfig(roster, nil, workflow.AgentTypeExplore, "", route.Overlay{}, route.Overlay{})
	if !explore.ReadOnly || explore.Route.Agent != route.AgentClaude || explore.Route.Model != "haiku" {
		t.Fatalf("Explore config = %+v, want ReadOnly=true agent=claude model=haiku", explore)
	}
	planCfg := workflow.ResolveAgentConfig(roster, nil, workflow.AgentTypePlan, "", route.Overlay{}, route.Overlay{})
	if !planCfg.ReadOnly || planCfg.Route.Agent != route.AgentClaude || planCfg.Route.Model != "" {
		t.Fatalf("Plan config = %+v, want ReadOnly=true agent=claude inherit model", planCfg)
	}
	geminiCfg := workflow.ResolveAgentConfig(roster, nil, workflow.AgentTypeGemini, "", route.Overlay{}, route.Overlay{})
	if !geminiCfg.OmitClaudeMd || geminiCfg.Route.Agent != route.AgentGemini || geminiCfg.Route.Model != "" {
		t.Fatalf("gemini wrapper config = %+v, want OmitClaudeMd and empty wrapper model", geminiCfg)
	}
}

func TestAgentConfigRunnersPoolAndAgentWorkflow(t *testing.T) {
	if r := workflow.SupportedRunners(workflow.AgentTypeCopilot, ""); !slices.Contains(r, route.RunnerSDK) || !slices.Contains(r, route.RunnerPi) {
		t.Fatalf("copilot runners = %v, want sdk+cli+pi", r)
	}
	if r := workflow.SupportedRunners(workflow.AgentTypeOpencode, ""); !slices.Contains(r, route.RunnerServe) || !slices.Contains(r, route.RunnerPi) {
		t.Fatalf("opencode runners = %v, want serve+cli+pi", r)
	}
	base := workflow.ResolveAgentConfig(nil, nil, workflow.AgentTypeClaude, "", route.Overlay{}, route.Overlay{})
	if _, err := base.WithRunner(route.RunnerServe); err == nil {
		t.Fatal("claude WithRunner(serve) = nil, want unsupported runner error")
	}
	pinned, err := base.WithRunner(route.RunnerPi)
	if err != nil || pinned.Route.Runner != route.RunnerPi {
		t.Fatalf("claude WithRunner(pi) = (%+v, %v)", pinned, err)
	}
	topo := &route.PoolTopology{
		Middle: route.TierPoolSpec{AgentType: "opencode", Route: route.Overlay{Agent: route.AgentOpencode, Runner: route.RunnerServe}},
		Leaf:   route.TierPoolSpec{AgentType: "claude", Route: route.Overlay{Runner: route.RunnerPi, Pool: route.PoolDatabricks}},
	}
	mid := workflow.ResolveAgentConfig(nil, topo, "", route.PoolRoleMiddle, route.Overlay{}, route.Overlay{})
	if mid.AgentType != "opencode" || mid.Route.Runner != route.RunnerServe {
		t.Fatalf("middle pool config = %+v", mid)
	}
	verifyAgentWorkflowDispatch(t, topo)
}

func verifyAgentWorkflowDispatch(t *testing.T, topo *route.PoolTopology) {
	t.Helper()
	var gotSpec subagents.LaunchSpec
	rt := workflow.AgentRuntime{
		Base: subagents.LaunchSpec{Workdir: t.TempDir()},
		Pool: topo,
		Resolve: func(_ context.Context, ov route.Overlay) (route.Resolved, error) {
			ag := cmp.Or(ov.Agent, route.AgentClaude)
			return route.Resolved{
				Agent: ag, Provider: cmp.Or(ov.Provider, route.ProviderDatabricks), Profile: "dev",
				Login: cmp.Or(ov.Provider, route.ProviderDatabricks).Login("dev"),
				Model: cmp.Or(ov.Model, route.ModelID("claude-sonnet-5-5")), Wire: route.WireAnthropic,
				Runner: cmp.Or(ov.Runner, route.RunnerPi), Surface: route.SurfaceServing,
			}, nil
		},
		Exec: stubExec(func(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
			gotSpec = spec
			return subagents.Completion{Status: status.DispatchOK, Route: spec.Route, Answer: "scouted:" + spec.Prompt}, nil
		}),
	}
	cfg := rt.ResolveConfig(workflow.AgentTypeExplore, "", route.Overlay{Provider: route.ProviderDatabricks, Runner: route.RunnerPi})
	wf := workflow.NewAgentWorkflow("scout", rt, cfg,
		func(_ context.Context, s string) (workflow.AgentCall, error) {
			return workflow.AgentCall{Prompt: s, ReadOnly: true}, nil
		},
		func(_ context.Context, _ string, comp subagents.Completion) (string, error) { return comp.Answer, nil },
	)
	out, err := wf.Dispatch(t.Context(), "internal/flow")
	if err != nil || out != "scouted:internal/flow" || gotSpec.AgentType != workflow.AgentTypeExplore || gotSpec.Route.Runner != route.RunnerPi {
		t.Fatalf("NewAgentWorkflow = (%q, %v), spec=%+v", out, err, gotSpec)
	}
}
