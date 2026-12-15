package lane

import (
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/workflow"
)

const laneExecuteProse = "Edit only the files in owns, verify downward layering with claude-code graph check, and " +
	"commit named files inside the lane without AI-attribution footers."

// CodegraphProgram returns the native Go workflow program for codegraph wave splitting and worktree lane landing.
func CodegraphProgram() *skilldoc.Doc {
	return workflow.MustCompileProgram(&skilldoc.Doc{
		Name: "codegraph",
		Front: skilldoc.Frontmatter{
			Name: "codegraph",
			Description: "Map blast radius, check downward layers, and split scope into wave-ordered worktree lanes. " +
				"Use when partitioning parallel lanes or running the speculative merge train.",
			Schema: 1,
			Inputs: map[string]skilldoc.InputSpec{
				"lane":   {Type: "string", Required: true},
				"target": {Type: "string", Default: "main"},
				"paths":  {Type: "list"},
				"clean":  {Type: "bool", Default: true},
			},
			Route:  route.Overlay{Pool: route.PoolAuto, Tier: route.TierStandard, Runner: route.RunnerCLI},
			Writes: []string{"**"},
			Uses:   []string{"cli:graph", "cli:rg"},
			Metadata: skilldoc.Metadata{
				Scope: "global",
				Paths: skilldoc.StringList{
					"internal/tools/codegraph/**", "internal/core/graph/**",
					"internal/tools/gitx/**", "internal/dispatch/lane/**", "internal/dispatch/coord/**",
				},
				Version: "2.0.0",
			},
		},
		Stages:    codegraphStages(),
		Scenarios: codegraphScenarios(),
	})
}

func codegraphStages() []skilldoc.Stage {
	return []skilldoc.Stage{
		{
			Key: "split", Kind: skilldoc.StageBuiltin, Use: "graph.split",
			Output: workflow.SchemaFields(map[string]string{
				"waves": "int", "intra_wave_edges": "int", "parts": "[]Part", "slices": "[]Slice",
			}),
		},
		{
			Key: "create", Kind: skilldoc.StageBuiltin, Use: "lane.create", Needs: []string{"split"},
			Output: workflow.SchemaFields(map[string]string{
				"worktree_dir": "path", "branch": "string", "target": "string", "parent_ref": "string",
			}),
		},
		{
			Key: "execute", Kind: skilldoc.StageAgent, Performer: skilldoc.PerformerWorker, Context: "fresh",
			Needs: []string{"create"}, InputFrom: map[string]string{"worktree_dir": "create.worktree_dir"},
			Owns: []string{"**"}, Check: []string{"schema", "cites", "owns", "command"}, Prose: laneExecuteProse,
			Output: workflow.SchemaFields(map[string]string{"commit_oid": "string", "files": "[]path"}),
		},
		{
			Key: "lane-gate", Kind: skilldoc.StageBuiltin, Use: "lane.gate", Needs: []string{"execute"},
			InputFrom: map[string]string{"worktree_dir": "create.worktree_dir"}, Check: []string{"command"},
			Output: workflow.SchemaFields(map[string]string{"passed": "bool", "exit_code": "int", "output": "string"}),
		},
		{
			Key: "enqueue", Kind: skilldoc.StageBuiltin, Use: "lane.train",
			Needs: []string{"lane-gate"}, When: "lane-gate.passed == true",
			Output: workflow.SchemaFields(map[string]string{
				"result": "landed | ejected", "receipt_ref": "string", "ledger_path": "path",
				"landed": "int", "ejected": "int",
			}),
		},
		{
			Key: "sweep", Kind: skilldoc.StageBuiltin, Use: "lane.sweep",
			Needs: []string{"enqueue"}, When: `inputs.clean == true && enqueue.result == "landed"`,
			Output: workflow.SchemaFields(map[string]string{
				"removed": "[]path", "branches": "[]string", "skipped": "int",
			}),
		},
	}
}

func codegraphScenarios() *skilldoc.ScenarioFile {
	return &skilldoc.ScenarioFile{
		Schema:      1,
		Skill:       "codegraph",
		Description: "Replay evals for wave-ordered graph partitioning with zero intra-wave edges",
		Scenarios: []skilldoc.Scenario{
			{
				ID: "split-zero-intra-wave-edges", EvalType: "replay", Step: "split",
				Description: "graph.split partitions disjoint packages with intra_wave_edges == 0",
				Input: map[string]any{
					"paths":     []any{"internal/dispatch/review", "internal/platform/ansi"},
					"max_parts": 2,
				},
				Assertions: []skilldoc.Assertion{
					{Type: skilldoc.AssertSchema},
					{Type: skilldoc.AssertField, Path: "intra_wave_edges", Equals: 0},
					{Type: skilldoc.AssertField, Path: "parts", MinItems: workflow.IntPtr(1)},
				},
			},
		},
	}
}
