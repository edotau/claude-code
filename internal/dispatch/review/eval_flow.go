package review

import (
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/workflow"
)

const fixBlockingProse = "Fix every open CRITICAL and concrete HIGH bug finding in scope.files, rerun cheap build " +
	"and vet checks, and report resolved, contested (with file:line proof), and unfixed finding IDs."

// EvaluateProgram returns the Go workflow program for static+LLM code review, blocking fixes, and receipt stamping.
func EvaluateProgram() *skilldoc.Doc {
	return workflow.MustCompileProgram(&skilldoc.Doc{
		Name: "evaluate-code",
		Front: skilldoc.Frontmatter{
			Name: "evaluate-code",
			Description: "Single-pass static+LLM code review, finding settlement, blocking fixes, and receipt stamping. " +
				"Use when reviewing a diff or PR, auditing code quality, or verifying before landing.",
			Schema: 1,
			Inputs: evaluateInputs(),
			Loop: skilldoc.Loop{
				MaxIter:   3,
				Until:     []string{"inputs.fix != true", "review.unblocked == true"},
				Unchanged: "review.patch_id",
			},
			Route:  route.Overlay{Pool: route.PoolAuto, Tier: route.TierStandard, Runner: route.RunnerCLI},
			Writes: []string{"**"},
			Uses:   []string{"cli:review", "cli:graph", "cli:memory", "cli:rg"},
			Metadata: skilldoc.Metadata{
				Scope: "global",
				Paths: skilldoc.StringList{
					"internal/dispatch/review/**", "internal/tools/gitx/**",
					"internal/dispatch/lane/**", "internal/tools/skilldoc/**",
				},
				Version: "4.0.0",
			},
		},
		Stages:    evaluateStages(),
		Scenarios: evaluateScenarios(),
	})
}

func evaluateInputs() map[string]skilldoc.InputSpec {
	return map[string]skilldoc.InputSpec{
		"base":             {Type: "string", Default: ""},
		"head":             {Type: "string", Default: "HEAD"},
		"bar":              {Type: "string", Default: "MEDIUM+", Enum: []string{"CRITICAL", "HIGH+", "MEDIUM+", "all"}},
		"max_findings":     {Type: "int", Default: 10},
		"reviewers":        {Type: "int", Default: 1},
		"focus":            {Type: "string", Default: ""},
		"families":         {Type: "string", Default: ""},
		"pool":             {Type: "string", Default: ""},
		"no_llm":           {Type: "bool", Default: false},
		"fix":              {Type: "bool", Default: false},
		"max_async_rounds": {Type: "int", Default: 3},
		"check_overlap":    {Type: "bool", Default: false},
		"next_files":       {Type: "string", Default: ""},
	}
}

func evaluateStages() []skilldoc.Stage {
	return []skilldoc.Stage{
		evalScopeStage(),
		evalReviewStage(),
		evalFixBlockingStage(),
		evalAsyncLoopStage(),
		evalStampStage(),
	}
}

func evalScopeStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "scope", Kind: skilldoc.StageBuiltin, Use: "review.scope",
		InputFrom: map[string]string{
			"base": "inputs.base", "head": "inputs.head", "reviewers": "inputs.reviewers", "families": "inputs.families",
		},
		Output: workflow.SchemaFields(map[string]string{
			"patch_id": "string", "base": "string", "head": "string", "files": "[]path", "reviewers": "[]string",
		}),
	}
}

func evalReviewStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "review", Kind: skilldoc.StageBuiltin, Use: "review.run", Needs: []string{"scope"},
		InputFrom: map[string]string{
			"base": "scope.base", "head": "scope.head", "bar": "inputs.bar",
			"max_findings": "inputs.max_findings", "reviewers": "inputs.reviewers", "focus": "inputs.focus",
			"families": "inputs.families", "pool": "inputs.pool",
			"no_llm": "inputs.no_llm", "check_overlap": "inputs.check_overlap", "next_files": "inputs.next_files",
		},
		Output: workflow.SchemaFields(map[string]string{
			"id": "string", "patch_id": "string", "verdict": "string", "open_count": "int", "fixed_count": "int",
			"blocking_count": "int", "async_count": "int", "unblocked": "bool",
			"converged": "bool", "loop_completed": "bool", "total_tokens": "int",
		}),
	}
}

func evalFixBlockingStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "fix-blocking", Kind: skilldoc.StageAgent, Performer: skilldoc.PerformerWorker,
		Needs: []string{"scope", "review"}, When: "inputs.fix == true && review.blocking_count > 0",
		InputFrom: map[string]string{"files": "scope.files"}, Owns: []string{"**"},
		Check: []string{"schema", "cites", "owns", "command"}, Prose: fixBlockingProse,
		Output: workflow.SchemaFields(map[string]string{
			"resolved": "[]string", "contested": "[]string", "unfixed": "[]string",
		}),
	}
}

func evalAsyncLoopStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "async-loop", Kind: skilldoc.StageBuiltin, Use: "review.async_loop",
		Needs: []string{"scope", "review"},
		When:  "inputs.fix == true && review.blocking_count == 0 && review.async_count > 0",
		InputFrom: map[string]string{
			"patch_id": "review.patch_id", "base": "scope.base", "head": "scope.head",
			"max_findings": "inputs.max_findings", "max_iterations": "inputs.max_async_rounds",
			"check_overlap": "inputs.check_overlap", "next_files": "inputs.next_files",
		},
		Output: workflow.SchemaFields(map[string]string{
			"started": "bool", "lane": "string", "worktree_dir": "string", "reused": "bool",
			"pid": "int", "state_file": "string", "async_count": "int", "loop_completed": "bool",
		}),
	}
}

func evalStampStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "stamp", Kind: skilldoc.StageBuiltin, Use: "review.stamp",
		Needs: []string{"scope", "review"}, When: `review.verdict == "SHIP" && review.fixed_count == 0`,
		InputFrom: map[string]string{"patch_id": "review.patch_id"},
		Output:    workflow.SchemaFields(map[string]string{"ref": "string", "patch_id": "string", "verdict": "string"}),
	}
}

func evaluateScenarios() *skilldoc.ScenarioFile {
	return &skilldoc.ScenarioFile{
		Schema:      1,
		Skill:       "evaluate-code",
		Description: "Replay evals for single-pass static review, scope assembly, and receipt stamping",
		Scenarios: []skilldoc.Scenario{
			{
				ID: "static-review-ship", EvalType: "replay",
				Description: "Single-pass static review on HEAD passes, skips fix stages, and stamps refs/lanes-review",
				Input:       map[string]any{"no_llm": true, "fix": false},
				Assertions: []skilldoc.Assertion{
					{Type: skilldoc.AssertField, Path: "review.verdict", Equals: "SHIP", Message: "static pre-pass should return SHIP on clean HEAD"},
					{Type: skilldoc.AssertField, Path: "review.open_count", Equals: 0},
					{Type: skilldoc.AssertField, Path: "stamp.verdict", Equals: "SHIP"},
					{Type: skilldoc.AssertField, Path: "stamp.ref", Matches: "^refs/lanes-review/[0-9a-f]{40}$"},
					{Type: skilldoc.AssertNotRun, Step: "fix-blocking", Message: "fix-blocking must not run when fix=false"},
					{Type: skilldoc.AssertNotRun, Step: "async-loop", Message: "async-loop must not run when fix=false"},
				},
			},
			{
				ID: "scope-collects-diff", EvalType: "replay", Step: "scope",
				Description: "review.scope returns valid patch_id, files, and at least one other-family reviewer",
				Input:       map[string]any{"head": "HEAD", "reviewers": 1},
				Assertions: []skilldoc.Assertion{
					{Type: skilldoc.AssertSchema},
					{Type: skilldoc.AssertField, Path: "patch_id", Matches: "^[0-9a-f]{40}$"},
					{Type: skilldoc.AssertField, Path: "reviewers", MinItems: workflow.IntPtr(1)},
				},
			},
		},
	}
}
