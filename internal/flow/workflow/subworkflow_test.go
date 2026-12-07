package workflow_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/pattern"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

type subIn struct {
	Topic string `json:"topic"`
}

type subOut struct {
	Summary string `json:"summary"`
}

func TestAsStepComposesDeclarativeWorkflowIntoPatternChain(t *testing.T) {
	doc, handlers := workflow.Sequential("summarize",
		workflow.Step{
			Key:      "draft",
			ReadOnly: true,
			Handler: func(_ context.Context, _ skilldoc.Stage, vars workflow.Vars) (any, error) {
				return "summary:" + vars["topic"].(string), nil
			},
		},
	)
	eng := &workflow.Engine{Builtins: handlers}
	step, err := workflow.AsStep(eng, doc, nil, workflow.SubWorkflowOptions[subIn, subOut]{
		FromReport: func(rep workflow.RunReport) (subOut, error) {
			return subOut{Summary: rep.Outputs["draft"].(string)}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec, ok := step.(pattern.Specer).Spec()
	if !ok || !spec.ReadOnly {
		t.Fatalf("Spec = (%+v, %t), want ReadOnly=true", spec, ok)
	}
	res, err := step.Run(t.Context(), pattern.Brief[subIn]{Input: subIn{Topic: "codegraph"}})
	if err != nil || res.Status != status.ResultOK || res.Output.Summary != "summary:codegraph" {
		t.Fatalf("AsStep.Run = (%+v, %v), want summary:codegraph", res, err)
	}
}

func TestFanOutCallsEngineConsolidateOnWritableSlices(t *testing.T) {
	root := t.TempDir()
	for _, sub := range []string{"a", "b"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	doc := &skilldoc.Doc{
		Name:  "fan-consolidate",
		Front: skilldoc.Frontmatter{Writes: []string{"a/**", "b/**"}},
		Stages: []skilldoc.Stage{{
			Key:  "work",
			Kind: skilldoc.StageFanOut,
			Over: "inputs.slices",
			Steps: []skilldoc.Stage{{
				Key:      "edit",
				Kind:     skilldoc.StageBuiltin,
				Use:      "noop",
				ReadOnly: false,
			}},
		}},
	}
	var gotSlices int
	eng := &workflow.Engine{
		Base:     subagents.LaunchSpec{Workdir: root},
		Builtins: map[string]workflow.Handler{"noop": func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) { return "ok", nil }},
		Consolidate: func(_ context.Context, _ skilldoc.Stage, slices []workflow.Slice, _ []workflow.StageReport) (*subagents.Consolidation, error) {
			gotSlices = len(slices)
			return &subagents.Consolidation{Status: status.ResultOK}, nil
		},
	}
	rep, err := eng.Run(t.Context(), doc, workflow.Vars{
		"slices": []workflow.Slice{
			{Key: "sa", Dir: "a", Owns: []string{"a/**"}},
			{Key: "sb", Dir: "b", Owns: []string{"b/**"}},
		},
	}, nil)
	if err != nil || rep.Status != status.WorkPassed {
		t.Fatalf("Run = (%+v, %v), want passed", rep, err)
	}
	if gotSlices != 2 || rep.Stages[0].Consolidation == nil || rep.Stages[0].Consolidation.Status != status.ResultOK {
		t.Fatalf("Consolidation = (%d slices, %+v), want 2 slices and ResultOK", gotSlices, rep.Stages[0].Consolidation)
	}
}
