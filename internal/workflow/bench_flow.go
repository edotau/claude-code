package workflow

import (
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

const benchOptimizeProse = "Inspect baseline.hotspots (multi-axis [ns,bytes,allocs,tokens]), baseline.profile_cards, " +
	"baseline.lang, and baseline.targets. Apply one atomic, isolatable optimization targeting the clearest win on any " +
	"axis (ns/op, B/op, allocs/op, or tokens/op) without regressing another axis; do not require all axes to improve " +
	"together, and never bundle unrelated tweaks whose individual impact cannot be cherry-picked cleanly. " +
	"When brief is not empty, make the edits it names and no others; an edit already in place needs no change."

// BenchmarkProgram returns the native Go workflow program for multi-round benchmark optimization and regression loops.
func BenchmarkProgram() *skilldoc.Doc {
	return MustCompileProgram(&skilldoc.Doc{
		Name: "benchmark",
		Front: skilldoc.Frontmatter{
			Name: "benchmark",
			Description: "Language-agnostic benchmark optimization and regression loop reusing typed scenario " +
				"evaluations. Use when measuring throughput, allocations, or token regressions.",
			Schema: 1,
			Inputs: benchmarkInputs(),
			Loop: skilldoc.Loop{
				MaxIter: 2,
				Until:   []string{"inputs.optimize != true", "gate.should_stop == true"},
			},
			Route:  route.Overlay{Pool: route.PoolAuto, Tier: route.TierStandard, Runner: route.RunnerCLI},
			Writes: []string{"**"},
			Uses:   []string{"cli:graph", "cli:workflow"},
			Metadata: skilldoc.Metadata{
				Scope:   "global",
				Paths:   skilldoc.StringList{"internal/tools/analyze/**", "internal/dispatch/eval/**", "internal/workflow/**"},
				Version: "2.0.0",
			},
		},
		Stages:    benchmarkStages(),
		Scenarios: benchmarkScenarios(),
	})
}

func benchmarkInputs() map[string]skilldoc.InputSpec {
	return map[string]skilldoc.InputSpec{
		"lang":                  {Type: "string", Default: "auto", Enum: []string{"auto", "go", "typescript", "python", "rust", "command", "cli"}},
		"targets":               {Type: "string", Default: ""},
		"filter":                {Type: "string", Default: ""},
		"brief":                 {Type: "string", Default: ""},
		"bench_cmd":             {Type: "string", Default: ""},
		"verify_cmd":            {Type: "string", Default: ""},
		"benchtime":             {Type: "string", Default: "200ms"},
		"count":                 {Type: "int", Default: 6},
		"short":                 {Type: "bool", Default: true},
		"mode":                  {Type: "string", Default: "default", Enum: []string{"default", "rounds", "converge"}},
		"rounds":                {Type: "int", Default: 2},
		"max_converge_rounds":   {Type: "int", Default: 8},
		"delta_bps":             {Type: "int", Default: 150},
		"max_regress_bps":       {Type: "int", Default: 300},
		"track_tokens":          {Type: "bool", Default: false},
		"max_token_regress_bps": {Type: "int", Default: 0},
		"profile":               {Type: "string", Default: "auto", Enum: []string{"off", "auto", "deep", "ai"}},
		"early_stop":            {Type: "bool", Default: true},
		"optimize":              {Type: "bool", Default: true},
		"eval_skills":           {Type: "string", Default: "touched"},
		"save_baseline":         {Type: "bool", Default: true},
		"timeout":               {Type: "string", Default: ""},
		"quiesce_wait":          {Type: "string", Default: "60s"},
		"build_base":            {Type: "bool", Default: true},
	}
}

func benchmarkStages() []skilldoc.Stage {
	return []skilldoc.Stage{
		benchBaselineStage(),
		benchSnapshotStage(),
		benchOptimizeStage(),
		benchCompareStage(),
		benchVerifyStage(),
		benchGateStage(),
		benchSettleStage(),
		benchPersistStage(),
	}
}

func benchBaselineStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "baseline", Kind: skilldoc.StageBuiltin, Use: "analyze.bench", Timeout: 10 * time.Minute,
		InputFrom: map[string]string{
			"lang": "inputs.lang", "targets": "inputs.targets", "filter": "inputs.filter",
			"bench_cmd": "inputs.bench_cmd", "benchtime": "inputs.benchtime", "count": "inputs.count",
			"short": "inputs.short", "build_base": "inputs.build_base", "timeout": "inputs.timeout",
			"delta_bps": "inputs.delta_bps", "max_regress_bps": "inputs.max_regress_bps",
			"track_tokens": "inputs.track_tokens", "max_token_regress_bps": "inputs.max_token_regress_bps",
			"profile": "inputs.profile",
		},
		Output: SchemaFields(map[string]string{
			"lang": "string", "suite": "string", "targets": "[]string", "bench_count": "int",
			"geomean_ns_op": "number", "total_bytes_op": "int", "total_allocs_op": "int",
			"total_tokens_op": "number", "hotspots": "[]string", "profile_cards": "[]string",
			"metrics": "[]BenchMetric",
		}),
	}
}

// benchSnapshotStage records the tree right before the worker edits it, earlier rounds' kept edits included.
func benchSnapshotStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "snapshot", Kind: skilldoc.StageBuiltin, Use: "analyze.snapshot",
		Needs: []string{"baseline"}, When: "inputs.optimize == true", Timeout: time.Minute,
		Output: SchemaFields(map[string]string{"tree": "string"}),
	}
}

func benchOptimizeStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "optimize", Kind: skilldoc.StageAgent, Performer: skilldoc.PerformerWorker,
		Needs: []string{"baseline", "snapshot"}, Holds: []string{"compare"}, When: "inputs.optimize == true",
		Owns: []string{"**"}, Check: []string{"schema", "owns"}, Prose: benchOptimizeProse,
		InputFrom: map[string]string{
			"lang": "baseline.lang", "targets": "baseline.targets", "hotspots": "baseline.hotspots",
			"profile_cards": "baseline.profile_cards", "geomean_ns_op": "baseline.geomean_ns_op",
			"total_bytes_op": "baseline.total_bytes_op", "total_allocs_op": "baseline.total_allocs_op",
			"total_tokens_op": "baseline.total_tokens_op", "brief": "inputs.brief",
		},
		Output: SchemaFields(map[string]string{
			"changed_files": "[]path", "hypothesis": "string", "summary": "string",
		}),
	}
}

func benchCompareStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "compare", Kind: skilldoc.StageBuiltin, Use: "analyze.bench",
		Needs: []string{"baseline"}, Timeout: 25 * time.Minute,
		InputFrom: map[string]string{
			"lang": "inputs.lang", "targets": "inputs.targets", "filter": "inputs.filter",
			"bench_cmd": "inputs.bench_cmd", "benchtime": "inputs.benchtime", "count": "inputs.count",
			"short": "inputs.short", "baseline_metrics": "baseline.metrics", "delta_bps": "inputs.delta_bps",
			"max_regress_bps": "inputs.max_regress_bps", "track_tokens": "inputs.track_tokens",
			"max_token_regress_bps": "inputs.max_token_regress_bps", "profile": "inputs.profile",
			"timeout": "inputs.timeout", "quiesce_wait": "inputs.quiesce_wait",
		},
		Output: SchemaFields(map[string]string{
			"lang": "string", "suite": "string", "targets": "[]string", "bench_count": "int",
			"compared": "bool", "ns_delta_bps": "int", "bytes_delta_bps": "int", "allocs_delta_bps": "int",
			"total_tokens_op": "number", "tokens_delta_bps": "int", "improved": "[]string",
			"regressed_benchmarks": "[]string", "improved_any": "bool", "converged": "bool",
			"regressed": "bool", "interleaved": "bool", "changed_files": "[]path",
			"comparisons": "[]BenchComparison", "untouched_noisy": "[]string", "inconclusive": "[]string",
			"confirmed": "bool", "contended": "bool", "contended_reason": "string",
			"profile_cards": "[]string", "metrics": "[]BenchMetric",
		}),
	}
}

func benchVerifyStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "verify", Kind: skilldoc.StageBuiltin, Use: "analyze.verify",
		Needs: []string{"compare"}, Timeout: 10 * time.Minute,
		InputFrom: map[string]string{
			"lang": "compare.lang", "targets": "compare.targets", "verify_cmd": "inputs.verify_cmd",
			"bench_regressed": "compare.regressed", "timeout": "inputs.timeout",
		},
		Output: SchemaFields(map[string]string{
			"lang": "string", "targets": "[]string", "passed": "bool", "build_ok": "bool",
			"vet_ok": "bool", "test_ok": "bool", "regressed": "bool", "summary": "string",
		}),
	}
}

func benchGateStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "gate", Kind: skilldoc.StageBuiltin, Use: "eval.run",
		Needs: []string{"compare", "verify"}, Timeout: 5 * time.Minute,
		InputFrom: map[string]string{
			"skill": "inputs.eval_skills", "loop_mode": "inputs.mode", "early_stop": "inputs.early_stop",
			"verify_passed": "verify.passed", "bench_converged": "compare.converged",
			"bench_regressed": "compare.regressed", "bench_contended": "compare.contended",
			"changed_files": "compare.changed_files",
		},
		Output: SchemaFields(map[string]string{
			"skills_run": "int", "total": "int", "passed": "int", "failed": "int",
			"regression_count": "int", "regressions": "[]string", "eval_ok": "bool", "verify_ok": "bool",
			"bench_regressed": "bool", "bench_converged": "bool", "bench_contended": "bool",
			"round_ok": "bool", "should_stop": "bool", "verdict": "string",
		}),
	}
}

// benchSettleStage needs no passed gate: a compare that failed to build leaves no verdict, and that edit is undone too.
func benchSettleStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "settle", Kind: skilldoc.StageBuiltin, Use: "analyze.settle",
		Needs: []string{"baseline"}, Timeout: time.Minute,
		InputFrom: map[string]string{
			"tree": "snapshot.tree?", "changed_files": "optimize.changed_files?", "suite": "baseline.suite",
			"verdict": "gate.verdict?", "optimize": "inputs.optimize",
		},
		Output: SchemaFields(map[string]string{
			"kept": "bool", "reverted": "[]path", "left": "[]path", "patch": "string", "summary": "string",
		}),
	}
}

func benchPersistStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "persist", Kind: skilldoc.StageBuiltin, Use: "analyze.bench",
		Needs: []string{"compare", "gate", "settle"}, Timeout: time.Minute,
		When: "inputs.save_baseline == true && gate.round_ok == true && settle.kept == true",
		InputFrom: map[string]string{
			"lang": "compare.lang", "suite": "compare.suite", "targets": "compare.targets",
			"persist_metrics": "compare.metrics", "save": "inputs.save_baseline",
		},
		Output: SchemaFields(map[string]string{"saved_path": "string"}),
	}
}

func benchmarkScenarios() *skilldoc.ScenarioFile {
	return &skilldoc.ScenarioFile{
		Schema:      1,
		Skill:       "benchmark",
		Description: "Replay evals for Go and universal command benchmark drivers, scenario-eval gating, and convergent loop exit",
		Scenarios: []skilldoc.Scenario{
			benchScenarioGoBaseline(),
			benchScenarioCommandDriver(),
			benchScenarioTokenUsage(),
			benchScenarioEvalGate(),
			benchScenarioReadOnlyRound(),
		},
	}
}

func benchScenarioGoBaseline() skilldoc.Scenario {
	return skilldoc.Scenario{
		ID: "go-baseline-driver", EvalType: "replay", Step: "baseline",
		Description: "Go benchmark driver measures BenchMetric rows and hotspot summary on a fast core package",
		Input: map[string]any{
			"lang": "go", "targets": "./internal/core/ids", "filter": "BenchmarkStepIDIsValid",
			"benchtime": "10ms", "count": 1, "short": true,
		},
		Assertions: []skilldoc.Assertion{
			{Type: skilldoc.AssertSchema},
			{Type: skilldoc.AssertField, Path: "lang", Equals: "go"},
			{Type: skilldoc.AssertField, Path: "targets", MinItems: new(1)},
			{Type: skilldoc.AssertField, Path: "hotspots", MinItems: new(1)},
		},
	}
}

func benchScenarioCommandDriver() skilldoc.Scenario {
	return skilldoc.Scenario{
		ID: "command-any-language-driver", EvalType: "replay", Step: "baseline",
		Description: "Universal command adapter parses benchmark metrics for any language via bench_cmd",
		Input: map[string]any{
			"lang": "command", "count": 1,
			"bench_cmd": "printf 'BenchmarkPolyglot-8\t1000\t42.5 ns/op\t16 B/op\t1 allocs/op\n'",
		},
		Assertions: []skilldoc.Assertion{
			{Type: skilldoc.AssertSchema},
			{Type: skilldoc.AssertField, Path: "lang", Equals: "command"},
			{Type: skilldoc.AssertField, Path: "bench_count", Equals: 1},
			{Type: skilldoc.AssertField, Path: "hotspots", MinItems: new(1)},
		},
	}
}

func benchScenarioTokenUsage() skilldoc.Scenario {
	return skilldoc.Scenario{
		ID: "token-usage-benchmark-option", EvalType: "replay", Step: "baseline",
		Description: "Command driver extracts token usage from JSON output when track_tokens is enabled",
		Input: map[string]any{
			"lang": "command", "count": 1, "track_tokens": true,
			"bench_cmd": `printf '{"name":"ReviewPass","ns_per_op":12000,"usage":{"input_tokens":800,"output_tokens":200,"cache_read_tokens":100}}\n'`,
		},
		Assertions: []skilldoc.Assertion{
			{Type: skilldoc.AssertSchema},
			{Type: skilldoc.AssertField, Path: "lang", Equals: "command"},
			{Type: skilldoc.AssertField, Path: "bench_count", Equals: 1},
			{Type: skilldoc.AssertField, Path: "total_tokens_op", Equals: 1100},
		},
	}
}

func benchScenarioEvalGate() skilldoc.Scenario {
	return skilldoc.Scenario{
		ID: "eval-gate-reuses-scenarios", EvalType: "replay", Step: "gate",
		Description: "eval.run builtin executes existing scenarios suites and computes CONVERGED loop exit",
		Input: map[string]any{
			"skill": "codegraph,problem-solving", "mode": "replay", "compare": "none",
			"save": false, "verify_passed": true, "bench_converged": true, "bench_regressed": false,
		},
		Assertions: []skilldoc.Assertion{
			{Type: skilldoc.AssertSchema},
			{Type: skilldoc.AssertField, Path: "eval_ok", Equals: true},
			{Type: skilldoc.AssertField, Path: "round_ok", Equals: true},
			{Type: skilldoc.AssertField, Path: "should_stop", Equals: true},
			{Type: skilldoc.AssertField, Path: "verdict", Equals: "CONVERGED"},
		},
	}
}

func benchScenarioReadOnlyRound() skilldoc.Scenario {
	return skilldoc.Scenario{
		ID: "readonly-round-early-stop", EvalType: "replay",
		Description: "Full 8-stage benchmark workflow skips optimize when optimize=false, compares, verifies, and stops on Round 1",
		Input: map[string]any{
			"lang": "go", "targets": "./internal/core/ids", "filter": "BenchmarkStepIDIsValid",
			"benchtime": "10ms", "count": 1, "short": true, "optimize": false, "save_baseline": false,
			"eval_skills": "codegraph", "delta_bps": 5000, "max_regress_bps": 5000,
		},
		Assertions: []skilldoc.Assertion{
			{Type: skilldoc.AssertField, Path: "compare.compared", Equals: true},
			{Type: skilldoc.AssertField, Path: "verify.passed", Equals: true},
			{Type: skilldoc.AssertField, Path: "gate.eval_ok", Equals: true},
			{Type: skilldoc.AssertField, Path: "gate.round_ok", Equals: true},
			{Type: skilldoc.AssertField, Path: "gate.should_stop", Equals: true},
			{Type: skilldoc.AssertNotRun, Step: "optimize", Message: "optimize must not run when optimize=false"},
		},
	}
}
