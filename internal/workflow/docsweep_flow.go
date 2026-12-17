package workflow

import (
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

const docSweepWorkerProse = "Inspect the slice's subtree, violations, and owns files inside worktree_dir. Rewrite " +
	"declaration docs to fit the 1-line <= 120-char rule (or Python 1-line summary + Args/Returns <= 120 chars/line), " +
	"delete intermediate, trailing, and unstructured multi-line comments. A comment on a struct field or on a member of " +
	"a grouped const, var or type block is inside a block too: delete it, folding what it says into the one-line doc " +
	"above the block where it fits. Hand back each removed comment that explains why as a candidate: claim is what it " +
	"said, disposition retain when it still holds in live code, drop_stale when the code no longer does that, " +
	"drop_trivial when it only restated the code. Add one subtree_index entry per package touched: path, a one-line " +
	"summary, and its invariants and side_effects as [file:symbol] claims. Other workers edit other files in the same " +
	"worktree_dir at the same time: touch only your owns files, run build/vet scoped to your packages, and do not " +
	"commit, stash, reset or check out anything; the sweep commits every worker's edits once."

// DocSweepRounds is how many rounds a sweep gets: a later round sends workers after what the last one left.
const DocSweepRounds = 2

// subtreeEntryType is the shape of one subtree_index entry a doc-sweep worker hands back (subagents.SubtreeEntry).
const subtreeEntryType = "{path:string,summary:string,invariants:[]string,side_effects:[]string}"

// docCandidateType is the shape of one candidate a doc-sweep worker hands back (docsweep.DocCandidate).
const docCandidateType = "{symbol:string,file:path,line:int,tag:string,claim:string," +
	"disposition:retain|drop_stale|drop_trivial,evidence:string}"

// DocSweepProgram returns the native Go workflow program for graph-scoped docstring and comment cleanup.
func DocSweepProgram() *skilldoc.Doc {
	return MustCompileProgram(&skilldoc.Doc{
		Name: "doc-sweep",
		Front: skilldoc.Frontmatter{
			Name: "doc-sweep",
			Description: "Graph-scoped docstring and comment cleanup workflow: concurrent workers in one lane with " +
				"stale filtering and [TAG] memory reports. Use when sweeping comments across codegraph-connected files.",
			Schema: 1,
			Inputs: docSweepInputs(),
			Loop: skilldoc.Loop{
				MaxIter: DocSweepRounds,
				Until:   []string{"scope.early_done == true", "validate.passed == true"},
			},
			Route:  route.Overlay{Pool: route.PoolAuto, Tier: route.TierStandard, Runner: route.RunnerCLI},
			Writes: []string{"**"},
			Uses:   []string{"cli:graph", "cli:workflow", "cli:memory"},
			Metadata: skilldoc.Metadata{
				Scope:   "global",
				Paths:   skilldoc.StringList{"internal/tools/analyze/comments*.go", "internal/ops/docsweep/**", "internal/cli/docsweep.go"},
				Version: "2.0.0",
			},
		},
		Stages:    docSweepStages(),
		Scenarios: docSweepScenarios(),
	})
}

func docSweepInputs() map[string]skilldoc.InputSpec {
	return map[string]skilldoc.InputSpec{
		"subtree":       {Type: "string", Default: ""},
		"diff":          {Type: "string", Default: ""},
		"depth":         {Type: "int", Default: 1},
		"max_lanes":     {Type: "int", Default: 4},
		"tag":           {Type: "string", Default: "DOC_SWEEP"},
		"slug":          {Type: "string", Default: ""},
		"target_branch": {Type: "string", Default: ""},
		"dry_run":       {Type: "bool", Default: false},
		"land":          {Type: "bool", Default: false},
		"eval_skills":   {Type: "string", Default: "codegraph,problem-solving"},
	}
}

func docSweepStages() []skilldoc.Stage {
	return []skilldoc.Stage{
		docSweepScopeStage(),
		docSweepFanOutStage(),
		docSweepCommitStage(),
		docSweepReportStage(),
		docSweepValidateStage(),
		docSweepGateStage(),
	}
}

func docSweepScopeStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "scope", Kind: skilldoc.StageBuiltin, Use: "docsweep.scope", Timeout: 3 * time.Minute,
		InputFrom: map[string]string{
			"subtree": "inputs.subtree", "diff": "inputs.diff", "depth": "inputs.depth",
			"max_lanes": "inputs.max_lanes", "slug": "inputs.slug",
			"target_branch": "inputs.target_branch", "dry_run": "inputs.dry_run",
		},
		Output: SchemaFields(map[string]string{
			"root": "string", "slug": "string", "target_branch": "string", "collector_lane": "string",
			"collector_dir": "string", "collector_branch": "string",
			"subtree_roots": "[]string", "touched_files": "[]string", "dirty_files": "[]string",
			"clean_skipped": "int", "violation_count": "int", "lane_count": "int",
			"early_done": "bool", "slices": "[]Slice",
		}),
	}
}

func docSweepFanOutStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "sweep", Kind: skilldoc.StageFanOut, Performer: skilldoc.PerformerWorker, Context: "fresh",
		Needs: []string{"scope"}, When: "scope.early_done != true", Over: "scope.slices",
		Owns: []string{"**"}, Shared: true, Check: []string{"schema", "owns"}, Prose: docSweepWorkerProse,
		Output: SchemaFields(map[string]string{
			"edited_files":  "[]path",
			"candidates":    "[]" + docCandidateType,
			"subtree_index": "[]" + subtreeEntryType,
		}),
	}
}

func docSweepCommitStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "commit", Kind: skilldoc.StageBuiltin, Use: "docsweep.commit",
		Needs: []string{"scope", "sweep"}, When: "scope.early_done != true", Timeout: 2 * time.Minute,
		InputFrom: map[string]string{
			"collector_dir": "scope.collector_dir", "slug": "scope.slug", "dirty_files": "scope.dirty_files",
			"worker_items": "sweep.items", "iteration": "inputs.iteration", "early_done": "scope.early_done",
		},
		Output: SchemaFields(map[string]string{
			"files": "int", "commit_oid": "string", "passed": "bool", "summary": "string",
		}),
	}
}

func docSweepReportStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "report", Kind: skilldoc.StageBuiltin, Use: "docsweep.report",
		Needs: []string{"scope", "sweep", "commit"}, When: "scope.early_done != true", Timeout: 3 * time.Minute,
		InputFrom: map[string]string{
			"root": "scope.root", "worktree_dir": "scope.collector_dir", "slug": "scope.slug",
			"tag": "inputs.tag", "dry_run": "inputs.dry_run", "early_done": "scope.early_done",
			"worker_items": "sweep.items",
		},
		Output: SchemaFields(map[string]string{
			"report_path": "string", "subtree_entries": "int", "total_candidates": "int",
			"retained_count": "int", "dropped_stale": "int", "dropped_trivial": "int",
			"deduplicated": "int", "tags_used": "[]string", "indexed": "bool",
		}),
	}
}

func docSweepValidateStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "validate", Kind: skilldoc.StageBuiltin, Use: "docsweep.finish",
		Needs: []string{"scope", "commit", "report"}, Holds: []string{"gate"},
		When: "scope.early_done != true", Timeout: 5 * time.Minute,
		InputFrom: map[string]string{
			"root": "scope.root", "collector_lane": "scope.collector_lane",
			"collector_dir": "scope.collector_dir", "target_branch": "scope.target_branch",
			"dirty_files": "scope.dirty_files", "early_done": "scope.early_done", "land": "inputs.land",
			"iteration": "inputs.iteration",
		},
		Output: SchemaFields(map[string]string{
			"passed": "bool", "remaining_violations": "int", "verify_ok": "bool",
			"landed": "bool", "receipt_ref": "string", "summary": "string",
		}),
	}
}

func docSweepGateStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "gate", Kind: skilldoc.StageBuiltin, Use: "eval.run",
		Needs: []string{"scope"}, Timeout: 3 * time.Minute,
		InputFrom: map[string]string{"skill": "inputs.eval_skills"},
		Output: SchemaFields(map[string]string{
			"skills_run": "int", "total": "int", "passed": "int", "failed": "int",
			"regression_count": "int", "regressions": "[]string", "eval_ok": "bool", "verify_ok": "bool",
			"bench_regressed": "bool", "bench_converged": "bool", "round_ok": "bool",
			"should_stop": "bool", "verdict": "string",
		}),
	}
}

func docSweepScenarios() *skilldoc.ScenarioFile {
	return &skilldoc.ScenarioFile{
		Schema:      1,
		Skill:       "doc-sweep",
		Description: "Replay evals for codegraph comment scope expansion, stale-symbol filtering, and dry-run pipeline execution",
		Scenarios: []skilldoc.Scenario{
			docSweepScenarioClean(),
			docSweepScenarioDepth(),
			docSweepScenarioReportFilter(),
			docSweepScenarioSubtreeIndex(),
			docSweepScenarioDryRun(),
		},
	}
}

func docSweepScenarioClean() skilldoc.Scenario {
	return skilldoc.Scenario{
		ID: "scan-clean-docsweep-package", EvalType: "replay", Step: "scope",
		Description: "Scope dry-run on internal/ops/docsweep reports zero comment violations on our own compliant files",
		Input:       map[string]any{"subtree": "internal/ops/docsweep", "depth": 0, "dry_run": true},
		Assertions: []skilldoc.Assertion{
			{Type: skilldoc.AssertSchema},
			{Type: skilldoc.AssertField, Path: "violation_count", Equals: 0},
			{Type: skilldoc.AssertField, Path: "early_done", Equals: true},
		},
	}
}

func docSweepScenarioDepth() skilldoc.Scenario {
	return skilldoc.Scenario{
		ID: "graph-depth-expansion-discovers-neighbors", EvalType: "replay", Step: "scope",
		Description: "Depth-1 codegraph expansion from internal/platform/host/pkgmgr.go includes connected importer files",
		Input:       map[string]any{"subtree": "internal/platform/host/pkgmgr.go", "depth": 1, "dry_run": true},
		Assertions: []skilldoc.Assertion{
			{Type: skilldoc.AssertSchema},
			{Type: skilldoc.AssertField, Path: "early_done", Equals: true},
			{Type: skilldoc.AssertField, Path: "touched_files", MinItems: new(2)},
		},
	}
}

func docSweepScenarioReportFilter() skilldoc.Scenario {
	return skilldoc.Scenario{
		ID: "report-filters-stale-and-trivial", EvalType: "replay", Step: "report",
		Description: "docsweep.report drops nonexistent symbols and trivial claims while retaining verified [TAG] entries",
		Input: map[string]any{
			"dry_run": true, "tag": "SWEEP_TEST", "slug": "replay-check",
			"candidates": []any{
				map[string]any{
					"symbol": "sym:internal/ops/docsweep.BuildScope", "file": "internal/ops/docsweep/scope.go",
					"line": 25, "tag": "[INVARIANT]", "disposition": "retain",
					"claim": "Puts every part on the collector checkout with disjoint owns so workers share one lane", "evidence": "Verified in scope.go provisionSweepLanes",
				},
				map[string]any{
					"symbol": "sym:internal/ops/docsweep.DeletedGhostFunc", "file": "internal/ops/docsweep/scope.go",
					"line": 999, "tag": "[GOTCHA]", "disposition": "retain",
					"claim": "Ghost helper that no longer exists", "evidence": "Old comment",
				},
				map[string]any{
					"symbol": "sym:internal/ops/docsweep.BuildScope", "file": "internal/ops/docsweep/scope.go",
					"line": 30, "tag": "[NOTE]", "disposition": "drop_trivial",
					"claim": "Increment counter by one", "evidence": "Narrates code",
				},
			},
		},
		Assertions: []skilldoc.Assertion{
			{Type: skilldoc.AssertSchema},
			{Type: skilldoc.AssertField, Path: "total_candidates", Equals: 3},
			{Type: skilldoc.AssertField, Path: "retained_count", Equals: 1},
			{Type: skilldoc.AssertField, Path: "dropped_stale", Equals: 1},
			{Type: skilldoc.AssertField, Path: "dropped_trivial", Equals: 1},
			{Type: skilldoc.AssertField, Path: "tags_used", MinItems: new(1)},
		},
	}
}

func docSweepScenarioSubtreeIndex() skilldoc.Scenario {
	return skilldoc.Scenario{
		ID: "report-folds-subtree-index", EvalType: "replay", Step: "report",
		Description: "docsweep.report folds worker subtree_index invariants and side_effects through live-symbol stale filtering",
		Input: map[string]any{
			"dry_run": true, "tag": "SWEEP_SUBTREE", "slug": "subtree-check",
			"subtree_index": []any{
				map[string]any{
					"path": "internal/ops/docsweep", "summary": "Graph-scoped doc-sweep workflow ops",
					"invariants": []any{
						"[scope.go:BuildScope] Puts every part on the collector checkout with disjoint owns",
						"[scope.go:DeletedGhostSymbol] Stale invariant referencing removed symbol",
					},
					"side_effects": []any{
						"[report.go:FilterAndWriteReport] Writes tagged report under memory/reports",
					},
				},
			},
		},
		Assertions: []skilldoc.Assertion{
			{Type: skilldoc.AssertSchema},
			{Type: skilldoc.AssertField, Path: "subtree_entries", Equals: 1},
			{Type: skilldoc.AssertField, Path: "total_candidates", Equals: 3},
			{Type: skilldoc.AssertField, Path: "retained_count", Equals: 2},
			{Type: skilldoc.AssertField, Path: "dropped_stale", Equals: 1},
		},
	}
}

func docSweepScenarioDryRun() skilldoc.Scenario {
	return skilldoc.Scenario{
		ID: "full-dry-run-pipeline", EvalType: "replay",
		Description: "Dry-run workflow skips sweep/merge/report/validate and runs scenario regression gate cleanly",
		Input:       map[string]any{"subtree": "internal/ops/docsweep", "depth": 0, "dry_run": true, "eval_skills": "codegraph"},
		Assertions: []skilldoc.Assertion{
			{Type: skilldoc.AssertField, Path: "scope.early_done", Equals: true},
			{Type: skilldoc.AssertField, Path: "scope.violation_count", Equals: 0},
			{Type: skilldoc.AssertField, Path: "gate.eval_ok", Equals: true},
			{Type: skilldoc.AssertField, Path: "gate.round_ok", Equals: true},
			{Type: skilldoc.AssertNotRun, Step: "sweep", Message: "sweep must not run during dry_run"},
		},
	}
}
