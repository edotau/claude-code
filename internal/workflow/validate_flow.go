package workflow

import (
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// ValidateProgram returns the native Go workflow program replacing ad-hoc Python validation scripts.
func ValidateProgram() *skilldoc.Doc {
	return MustCompileProgram(&skilldoc.Doc{
		Name: "validate",
		Front: skilldoc.Frontmatter{
			Name: "validate",
			Description: "Use for deterministic multi-phase harness validation (preflight, patterns, windows, verbs, " +
				"workflows, models, pairs, and home-config invariance gate).",
			Schema: 1,
			Inputs: validateInputs(),
			Route:  route.Overlay{Pool: route.PoolAuto, Tier: route.TierStandard, Runner: route.RunnerCLI},
			Uses:   []string{"cli:graph", "cli:workflow"},
			Metadata: skilldoc.Metadata{
				Scope:   "global",
				Paths:   skilldoc.StringList{"internal/ops/doctor/validate_*.go", "internal/workflow/validate_flow.go"},
				Version: "1.0.0",
			},
		},
		Stages: validateStages(),
	})
}

func validateInputs() map[string]skilldoc.InputSpec {
	return map[string]skilldoc.InputSpec{
		"phases": {Type: "string", Default: "preflight,patterns,workflows"},
		"pilot":  {Type: "string", Default: ""},
		"root":   {Type: "string", Default: ""},
	}
}

func validateStages() []skilldoc.Stage {
	return []skilldoc.Stage{
		validatePreflightStage(),
		validatePhaseStage("patterns", "validate.patterns", 5*time.Minute),
		validatePhaseStage("windows", "validate.windows", 30*time.Minute),
		validatePhaseStage("verbs", "validate.verbs", 45*time.Minute),
		validatePhaseStage("workflows", "validate.workflows", 20*time.Minute, "windows", "verbs", "models", "pairs"),
		validatePhaseStage("models", "validate.models", 3*time.Hour),
		validatePhaseStage("pairs", "validate.pairs", 3*time.Hour),
		validateGateStage(),
	}
}

func validatePreflightStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "preflight", Kind: skilldoc.StageBuiltin, Use: "validate.preflight", Timeout: 10 * time.Minute,
		InputFrom: map[string]string{
			"phases": "inputs.phases", "pilot": "inputs.pilot", "root": "inputs.root",
		},
		Output: SchemaFields(map[string]string{
			"root": "string", "head": "string", "run_dir": "string", "model_count": "int",
			"models": "[]any", "homes": "map", "error_count": "int", "errors": "[]string",
			"run_patterns": "bool", "run_windows": "bool", "run_verbs": "bool",
			"run_workflows": "bool", "run_models": "bool", "run_pairs": "bool",
		}),
	}
}

// validatePhaseStage runs after preflight and before gate and holds; workflows holds the phases that dispatch leaves.
func validatePhaseStage(key, use string, timeout time.Duration, holds ...string) skilldoc.Stage {
	return skilldoc.Stage{
		Key: key, Kind: skilldoc.StageBuiltin, Use: use,
		Needs: []string{"preflight"}, Holds: append([]string{"gate"}, holds...),
		When:    "preflight.run_" + key + " == true && preflight.error_count == 0",
		Timeout: timeout,
		InputFrom: map[string]string{
			"root": "preflight.root", "run_dir": "preflight.run_dir",
			"models": "preflight.models", "pilot": "inputs.pilot",
		},
		Output: SchemaFields(map[string]string{
			"phase": "string", "passed": "bool", "error_count": "int", "errors": "[]string", "summary": "string",
		}),
	}
}

func validateGateStage() skilldoc.Stage {
	return skilldoc.Stage{
		Key: "gate", Kind: skilldoc.StageBuiltin, Use: "validate.gate",
		Needs: []string{"preflight"}, Timeout: time.Minute,
		InputFrom: map[string]string{
			"root": "preflight.root", "head": "preflight.head",
			"run_dir": "preflight.run_dir", "homes": "preflight.homes",
		},
		Output: SchemaFields(map[string]string{
			"passed": "bool", "error_count": "int", "head": "string",
			"errors": "[]string", "summary": "string",
		}),
	}
}
