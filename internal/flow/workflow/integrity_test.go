package workflow_test

import (
	"context"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

type stubExec func(context.Context, subagents.LaunchSpec) (subagents.Completion, error)

func (f stubExec) RunStep(ctx context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return f(ctx, spec)
}

func TestDecodeHandback(t *testing.T) {
	got, err := workflow.DecodeHandback("Summary.\n```json\n{\"status\":\"DONE\",\"meta\":{\"k\":\"a\\\"b\"}}\n```")
	if err != nil || got["status"] != "DONE" {
		t.Fatalf("DecodeHandback = %v, %v", got, err)
	}
	for _, bad := range []string{"plain text", `{"ok":true} trailing`, `{"unterminated":`} {
		if _, err := workflow.DecodeHandback(bad); err == nil {
			t.Fatalf("DecodeHandback accepted %q", bad)
		}
	}
}

func TestEngineBuiltinsGatesAndValidation(t *testing.T) {
	nop := stubExec(func(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
		return subagents.Completion{Trace: spec.Trace, Status: status.DispatchOK}, nil
	})
	doc := &skilldoc.Doc{
		Name: "demo",
		Front: skilldoc.Frontmatter{Inputs: map[string]skilldoc.InputSpec{
			"name": {Required: true, Default: "world"},
			"skip": {Default: false},
		}},
		Stages: []skilldoc.Stage{
			{Key: "prep", Kind: skilldoc.StageBuiltin, Use: "greet"},
			{Key: "optional", Kind: skilldoc.StageBuiltin, Use: "greet", When: "inputs.skip == true"},
			{Key: "approve", Kind: skilldoc.StageGate, Needs: []string{"prep"}},
		},
	}
	eng := &workflow.Engine{
		Builtins: map[string]workflow.Handler{
			"greet": func(_ context.Context, _ skilldoc.Stage, vars workflow.Vars) (any, error) {
				return map[string]any{"msg": "hi " + vars["name"].(string)}, nil
			},
		},
		Gate: func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
			return nil, workflow.ErrWaiting
		},
	}
	report, err := eng.Run(t.Context(), doc, workflow.Vars{}, nop)
	if err != nil || report.Status != status.WorkBlocked || report.Stages[0].Status != status.WorkPassed || report.Stages[1].Status != status.WorkSkipped {
		t.Fatalf("Engine.Run = %+v, %v", report, err)
	}
	cycle := &skilldoc.Doc{Name: "cyc", Stages: []skilldoc.Stage{
		{Key: "a", Kind: skilldoc.StageBuiltin, Use: "x", Needs: []string{"b"}},
		{Key: "b", Kind: skilldoc.StageBuiltin, Use: "x", Needs: []string{"a"}},
	}}
	if _, err := eng.Run(t.Context(), cycle, nil, nop); err == nil {
		t.Fatal("Engine.Run accepted stage cycle")
	}
}

func TestEngineAgentAndFanOut(t *testing.T) {
	base := subagents.LaunchSpec{
		Workdir: t.TempDir(),
		Route: route.Resolved{
			Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "test",
			Login: route.ProviderAnthropic.Login("test"), Model: "test-model",
			Wire: route.WireAnthropic, Runner: route.RunnerPi, Surface: route.SurfaceDirect, Direct: true,
		},
	}
	exec := stubExec(func(_ context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
		return subagents.Completion{
			Trace:  spec.Trace,
			Status: status.DispatchOK,
			Answer: `{"status":"DONE","summary":"ok","unfixed":[]}`,
		}, nil
	})
	doc := &skilldoc.Doc{
		Name: "fan",
		Stages: []skilldoc.Stage{
			{Key: "solo", Kind: skilldoc.StageAgent, ReadOnly: true, Prose: "check"},
			{Key: "many", Kind: skilldoc.StageFanOut, ReadOnly: true, Over: "inputs.items", Needs: []string{"solo"}, Prose: "check item"},
		},
	}
	eng := &workflow.Engine{Base: base, Concurrency: 2}
	items := []workflow.Slice{{Key: "first"}, {Key: "second"}}
	report, err := eng.Run(t.Context(), doc, workflow.Vars{"items": items}, exec)
	if err != nil || report.Status != status.WorkPassed || len(report.Stages[1].Workers) != 2 {
		t.Fatalf("Engine.Run fan-out = %+v, %v", report, err)
	}
}
