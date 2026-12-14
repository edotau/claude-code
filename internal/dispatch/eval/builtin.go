package eval

import (
	"cmp"
	"context"
	"strings"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/workflow"
)

// ToolNameEvalRun is the registered workflow builtin name for typed scenario evaluation gating.
const ToolNameEvalRun = "eval.run"

// BuiltinDeps supplies runtime dependencies for the eval.run workflow builtin without import cycles.
type BuiltinDeps struct {
	Tools    capability.ToolInvoker
	Resolve  func(context.Context, route.Overlay) (route.Resolved, error)
	Builtins func() map[string]workflow.Handler
	NewExec  func() (workflow.Executor, func())
}

// EvalBuiltinIn configures scenario evaluation and optional benchmark round convergence gating.
type EvalBuiltinIn struct {
	Skill          string   `json:"skill"`
	EvalMode       string   `json:"eval_mode"`
	Mode           string   `json:"mode"`
	Compare        string   `json:"compare"`
	Save           bool     `json:"save"`
	Workdir        string   `json:"workdir"`
	ExcludeSkill   string   `json:"exclude_skill"`
	LoopMode       string   `json:"loop_mode"`
	EarlyStop      *bool    `json:"early_stop"`
	VerifyPassed   *bool    `json:"verify_passed"`
	BenchConverged bool     `json:"bench_converged"`
	BenchRegressed bool     `json:"bench_regressed"`
	BenchContended bool     `json:"bench_contended"`
	ChangedFiles   []string `json:"changed_files"`
}

// EvalBuiltinOut summarizes scenario eval pass/regression metrics and loop stop verdict.
type EvalBuiltinOut struct {
	SkillsRun       int      `json:"skills_run"`
	Total           int      `json:"total"`
	Passed          int      `json:"passed"`
	Failed          int      `json:"failed"`
	PassRate        float64  `json:"pass_rate"`
	RegressionCount int      `json:"regression_count"`
	Regressions     []string `json:"regressions"`
	EvalOK          bool     `json:"eval_ok"`
	VerifyOK        bool     `json:"verify_ok"`
	BenchRegressed  bool     `json:"bench_regressed"`
	BenchConverged  bool     `json:"bench_converged"`
	BenchContended  bool     `json:"bench_contended"`
	RoundOK         bool     `json:"round_ok"`
	ShouldStop      bool     `json:"should_stop"`
	Verdict         string   `json:"verdict"`
}

// RegisterBuiltins binds eval.run onto reg so workflows can run scenarios.yaml regression gates.
func RegisterBuiltins(reg *workflow.Registry, deps BuiltinDeps) {
	workflow.RegisterTyped(reg, ToolNameEvalRun,
		"run scenarios.yaml evaluations, check baseline regressions, and compute loop convergence",
		func(ctx context.Context, in EvalBuiltinIn) (EvalBuiltinOut, error) {
			return runEvalBuiltin(ctx, deps, in)
		})
}

func runEvalBuiltin(ctx context.Context, deps BuiltinDeps, in EvalBuiltinIn) (EvalBuiltinOut, error) {
	out := EvalBuiltinOut{
		Regressions:    []string{},
		VerifyOK:       in.VerifyPassed == nil || *in.VerifyPassed,
		BenchRegressed: in.BenchRegressed,
		BenchConverged: in.BenchConverged,
		BenchContended: in.BenchContended,
	}
	skillArg := strings.TrimSpace(in.Skill)
	if skillArg == "" {
		skillArg = "all"
	}
	if strings.EqualFold(skillArg, "none") {
		out.EvalOK = true
		out.PassRate = 100
		return finalizeEvalDecision(out, in), nil
	}
	docs, err := resolveTargetEvalDocs(skillArg, cmp.Or(strings.TrimSpace(in.ExcludeSkill), "benchmark"), in.ChangedFiles)
	if err != nil {
		return out, err
	}
	if len(docs) == 0 {
		out.EvalOK = true
		out.PassRate = 100
		return finalizeEvalDecision(out, in), nil
	}
	var stepExec workflow.Executor
	if deps.NewExec != nil {
		var closeExec func()
		stepExec, closeExec = deps.NewExec()
		defer closeExec()
	}
	var builtins map[string]workflow.Handler
	if deps.Builtins != nil {
		builtins = deps.Builtins()
	}
	eng, closeMem := NewEngine(ctx, subagents.LaunchSpec{Workdir: in.Workdir}, deps.Tools, deps.Resolve, builtins)
	defer closeMem()
	outputs, allPassed, err := ExecuteEvalDocs(
		ctx, eng, stepExec, docs, resolveEvalMode(in.EvalMode, in.Mode), cmp.Or(strings.TrimSpace(in.Compare), "last"), in.Save,
	)
	if err != nil {
		return out, err
	}
	aggregateEvalOutputs(&out, outputs, allPassed)
	return finalizeEvalDecision(out, in), nil
}

func resolveEvalMode(evalMode, mode string) string {
	if em := strings.TrimSpace(evalMode); em != "" {
		return em
	}
	// Ignore parent workflow loop modes (default|rounds|converge) inherited via stageInput.
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "replay", "live", "all":
		return strings.ToLower(strings.TrimSpace(mode))
	default:
		return "replay"
	}
}

func resolveTargetEvalDocs(raw, exclude string, changed []string) ([]*skilldoc.Doc, error) {
	var docs []*skilldoc.Doc
	seen := map[string]bool{}
	for item := range strings.SplitSeq(raw, ",") {
		name := strings.TrimSpace(item)
		if name == "" {
			continue
		}
		var found []*skilldoc.Doc
		var err error
		if strings.EqualFold(name, "touched") {
			found, err = ResolveTouchedEvalDocs(changed, exclude)
		} else {
			found, err = ResolveEvalDocs(name)
		}
		if err != nil {
			return nil, err
		}
		filterSelf := strings.EqualFold(name, "all") && exclude != ""
		for _, d := range found {
			if seen[d.Name] || (filterSelf && d.Name == exclude) {
				continue
			}
			seen[d.Name] = true
			docs = append(docs, d)
		}
	}
	return docs, nil
}

func aggregateEvalOutputs(out *EvalBuiltinOut, outputs []EvalRunOutput, allPassed bool) {
	out.SkillsRun = len(outputs)
	for _, o := range outputs {
		out.Total += o.Report.Total
		out.Passed += o.Report.Passed
		out.Failed += o.Report.Failed + o.Report.NotRun
		if o.Diff != nil {
			for _, id := range o.Diff.Regressions {
				out.Regressions = append(out.Regressions, o.Report.Skill+":"+id)
			}
		}
	}
	if out.Total > 0 {
		out.PassRate = float64(out.Passed) / float64(out.Total) * 100
	} else {
		out.PassRate = 100
	}
	out.RegressionCount = len(out.Regressions)
	out.EvalOK = allPassed && out.RegressionCount == 0
}

func finalizeEvalDecision(out EvalBuiltinOut, in EvalBuiltinIn) EvalBuiltinOut {
	earlyStop := in.EarlyStop == nil || *in.EarlyStop
	out.RoundOK = out.EvalOK && out.VerifyOK && !out.BenchRegressed && !out.BenchContended
	switch {
	case !out.VerifyOK:
		out.Verdict = "VERIFY_FAILED"
		out.ShouldStop = true
	case !out.EvalOK:
		out.Verdict = "REGRESSED"
		out.ShouldStop = true
	case out.BenchContended:
		out.Verdict = "CONTENDED"
		out.ShouldStop = true
	case out.BenchRegressed:
		out.Verdict = "REGRESSED"
		out.ShouldStop = true
	case out.BenchConverged:
		out.Verdict = "CONVERGED"
		out.ShouldStop = !strings.EqualFold(strings.TrimSpace(in.LoopMode), "rounds") || earlyStop
	default:
		out.Verdict = "IMPROVED"
		out.ShouldStop = false
	}
	return out
}
