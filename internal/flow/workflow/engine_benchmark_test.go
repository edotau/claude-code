package workflow_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

func BenchmarkFanOut(b *testing.B) {
	items := make([]workflow.Slice, 8)
	for i := range items {
		items[i] = workflow.Slice{Key: fmt.Sprintf("w%d", i)}
	}
	doc := &skilldoc.Doc{
		Name: "bench-fanout",
		Stages: []skilldoc.Stage{{
			Key: "fan", Kind: skilldoc.StageFanOut, ReadOnly: true, Over: "inputs.items",
			Steps: []skilldoc.Stage{{Key: "work", Kind: skilldoc.StageBuiltin, Use: "noop"}},
		}},
	}
	eng := &workflow.Engine{
		Base:        subagents.LaunchSpec{Workdir: b.TempDir()},
		Concurrency: 4,
		Builtins: map[string]workflow.Handler{
			"noop": func(_ context.Context, _ skilldoc.Stage, _ workflow.Vars) (any, error) {
				return map[string]any{"ok": true}, nil
			},
		},
	}
	ctx := b.Context()
	vars := workflow.Vars{"items": items}
	b.ReportAllocs()
	for b.Loop() {
		rep, err := eng.Run(ctx, doc, vars, nil)
		if err != nil || rep.Status != status.WorkPassed {
			b.Fatalf("FanOut: %+v, %v", rep, err)
		}
	}
}
