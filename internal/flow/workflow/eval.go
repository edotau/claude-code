package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/statefile"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

const (
	EvalLedgerPattern = "evals/*/*.json"
	EvalWriterPackage = "github.com/edotau/claude-code/internal/flow/workflow"
)

// EvalCaseReport records one scenario's verdict, duration, assertions, and stage spans.
type EvalCaseReport struct {
	ScenarioID  string                     `json:"scenario_id"`
	Description string                     `json:"description,omitempty"`
	EvalType    string                     `json:"eval_type"`
	Step        string                     `json:"step,omitempty"`
	Verdict     status.Verdict             `json:"verdict"`
	Passed      bool                       `json:"passed"`
	DurationMS  float64                    `json:"duration_ms"`
	Assertions  []skilldoc.AssertionResult `json:"assertions"`
	Stages      []StageReport              `json:"stages,omitempty"`
	Error       string                     `json:"error,omitempty"`
}

// EvalSuiteReport aggregates one skill's eval run with pass rate and total wall time.
type EvalSuiteReport struct {
	Schema     int              `json:"schema"`
	Skill      string           `json:"skill"`
	Mode       string           `json:"mode"`
	Timestamp  time.Time        `json:"timestamp"`
	Total      int              `json:"total"`
	Passed     int              `json:"passed"`
	Failed     int              `json:"failed"`
	NotRun     int              `json:"not_run"`
	PassRate   float64          `json:"pass_rate"`
	DurationMS float64          `json:"duration_ms"`
	Results    []EvalCaseReport `json:"results"`
}

// EvalDiff compares the current eval run against a prior saved baseline.
type EvalDiff struct {
	PrevTimestamp   time.Time `json:"prev_timestamp"`
	PrevPassRate    float64   `json:"prev_pass_rate"`
	PassRateDelta   float64   `json:"pass_rate_delta"`
	DurationDeltaMS float64   `json:"duration_delta_ms"`
	Regressions     []string  `json:"regressions,omitempty"`
	Improvements    []string  `json:"improvements,omitempty"`
}

// RegisterEval registers the eval ledger glob for R42 state writer tracking.
func RegisterEval(registry *statefile.Registry, writers *statefile.WriterManifest) error {
	if err := registry.Register(statefile.Format{
		Name: "workflow-eval", Owner: EvalWriterPackage, Kind: statefile.KindRecord,
		Glob: EvalLedgerPattern, Version: 1,
	}); err != nil {
		return err
	}
	writers.Register(EvalWriterPackage, EvalLedgerPattern)
	return nil
}

// RunEval executes a skill's scenarios.yaml cases matching mode ("replay", "live", or "all").
func (e *Engine) RunEval(ctx context.Context, doc *skilldoc.Doc, mode string, exec Executor) (EvalSuiteReport, error) {
	if doc == nil || doc.Scenarios == nil || len(doc.Scenarios.Scenarios) == 0 {
		return EvalSuiteReport{}, fmt.Errorf("eval: skill %q has no scenarios.yaml", docName(doc))
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "replay"
	}
	if mode != "replay" && mode != "live" && mode != "all" {
		return EvalSuiteReport{}, fmt.Errorf("eval: unsupported mode %q (want replay|live|all)", mode)
	}
	started := time.Now()
	rep := EvalSuiteReport{
		Schema: 1, Skill: doc.Name, Mode: mode, Timestamp: started.UTC(), Results: []EvalCaseReport{},
	}
	for _, sc := range doc.Scenarios.Scenarios {
		if mode != "all" && sc.EvalType != mode {
			continue
		}
		cr := e.runScenario(ctx, doc, sc, exec)
		rep.Results = append(rep.Results, cr)
		rep.Total++
		switch cr.Verdict {
		case status.VerdictPass:
			rep.Passed++
		case status.VerdictNotRun:
			rep.NotRun++
		default:
			rep.Failed++
		}
	}
	rep.DurationMS = float64(time.Since(started)) / float64(time.Millisecond)
	if rep.Total > 0 {
		rep.PassRate = float64(rep.Passed) / float64(rep.Total) * 100
	}
	return rep, nil
}

func docName(doc *skilldoc.Doc) string {
	if doc == nil {
		return ""
	}
	return doc.Name
}

func (e *Engine) runScenario(ctx context.Context, doc *skilldoc.Doc, sc skilldoc.Scenario, exec Executor) EvalCaseReport {
	started := time.Now()
	cr := EvalCaseReport{
		ScenarioID: sc.ID, Description: sc.Description, EvalType: sc.EvalType, Step: sc.Step,
		Verdict: status.VerdictFail, Assertions: []skilldoc.AssertionResult{},
	}
	stepRes, stages, err := e.executeScenarioTarget(ctx, doc, sc, exec)
	cr.Stages = stages
	cr.DurationMS = float64(time.Since(started)) / float64(time.Millisecond)
	if err != nil {
		cr.Error = err.Error()
		return cr
	}
	sr := sc.Run(stepRes)
	cr.Verdict, cr.Passed, cr.Assertions = sr.Verdict, sr.Verdict == status.VerdictPass, sr.Assertions
	return cr
}

func (e *Engine) executeScenarioTarget(
	ctx context.Context, doc *skilldoc.Doc, sc skilldoc.Scenario, exec Executor,
) (skilldoc.StepResult, []StageReport, error) {
	if sc.Fixture != "" {
		return loadScenarioFixture(doc, sc)
	}
	if sc.Step != "" {
		return e.runSingleStageScenario(ctx, doc, sc)
	}
	rep, err := e.Run(ctx, doc, Vars(sc.Input), exec)
	if err != nil {
		return skilldoc.StepResult{}, rep.Stages, err
	}
	if rep.Status != status.WorkPassed {
		return skilldoc.StepResult{}, rep.Stages, fmt.Errorf("workflow %s finished with status %s", rep.Name, rep.Status)
	}
	notRun := map[string]bool{}
	for _, st := range rep.Stages {
		if st.NotRun || st.Status == status.WorkSkipped || st.Status == status.WorkBlocked {
			notRun[st.Key] = true
		}
	}
	val, reply := toJSONValue(rep.Outputs)
	return skilldoc.StepResult{Reply: reply, Output: val, NotRun: notRun}, rep.Stages, nil
}

func loadScenarioFixture(doc *skilldoc.Doc, sc skilldoc.Scenario) (skilldoc.StepResult, []StageReport, error) {
	if !filepath.IsLocal(sc.Fixture) {
		return skilldoc.StepResult{}, nil, fmt.Errorf("eval: fixture %q escapes skill directory", sc.Fixture)
	}
	raw, err := os.ReadFile(filepath.Join(doc.Dir, sc.Fixture))
	if err != nil {
		return skilldoc.StepResult{}, nil, err
	}
	var decoded any
	_ = json.Unmarshal(raw, &decoded)
	res := skilldoc.StepResult{Reply: string(raw), Output: decoded}
	if sc.Step != "" {
		schema, err := doc.OutputSchema(sc.Step)
		if err != nil {
			return skilldoc.StepResult{}, nil, err
		}
		res.Schema = schema
	}
	return res, nil, nil
}

func (e *Engine) runSingleStageScenario(
	ctx context.Context, doc *skilldoc.Doc, sc skilldoc.Scenario,
) (skilldoc.StepResult, []StageReport, error) {
	st := doc.StageByRef(sc.Step)
	if st == nil {
		return skilldoc.StepResult{}, nil, fmt.Errorf("unknown step %q", sc.Step)
	}
	if st.Kind != skilldoc.StageBuiltin {
		return skilldoc.StepResult{}, nil, fmt.Errorf("step %q is %s; single-step replay requires builtin or fixture", sc.Step, st.Kind)
	}
	fn := e.Builtins[st.Use]
	if fn == nil && e.Tools == nil {
		return skilldoc.StepResult{}, nil, fmt.Errorf("builtin %q not registered", st.Use)
	}
	if e.Memory != nil {
		ctx = WithMemory(ctx, e.Memory)
	}
	started := time.Now()
	var (
		out any
		err error
	)
	if fn != nil {
		out, err = fn(ctx, *st, Vars(maps.Clone(sc.Input)))
	} else {
		out, err = e.Tools.CallTool(ctx, st.Use, maps.Clone(sc.Input))
	}
	elapsed := float64(time.Since(started)) / float64(time.Millisecond)
	if err != nil {
		return skilldoc.StepResult{}, []StageReport{{Key: st.Key, Status: status.WorkFailed, DurationMS: elapsed, Error: err.Error()}}, err
	}
	schema, err := doc.OutputSchema(sc.Step)
	if err != nil {
		return skilldoc.StepResult{}, nil, err
	}
	val, reply := toJSONValue(out)
	sr := StageReport{Key: st.Key, Status: status.WorkPassed, DurationMS: elapsed, Output: val}
	return skilldoc.StepResult{Reply: reply, Output: val, Schema: schema}, []StageReport{sr}, nil
}

func toJSONValue(v any) (any, string) {
	raw, err := json.Marshal(v)
	if err != nil {
		return v, fmt.Sprint(v)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return v, string(raw)
	}
	return out, string(raw)
}

// SaveEvalReport persists a timestamped eval run and refreshes latest.json atomically.
func SaveEvalReport(stateDir string, rep EvalSuiteReport) (string, error) {
	if !filepath.IsLocal(rep.Skill) || strings.ContainsAny(rep.Skill, `/\`) {
		return "", fmt.Errorf("eval: invalid skill name %q", rep.Skill)
	}
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	dir := filepath.Join(stateDir, "evals", rep.Skill)
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')
	stamp := rep.Timestamp.UTC().Format("20060102T150405.000") + ".json"
	archivePath := filepath.Join(dir, stamp)
	if err := fsx.WriteAtomic(archivePath, raw, 0o600); err != nil {
		return "", err
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, "latest.json"), raw, 0o600); err != nil {
		return "", err
	}
	return archivePath, nil
}

// LoadLatestEval reads the most recent saved baseline for a skill; missing returns exists=false.
func LoadLatestEval(stateDir, skill string) (EvalSuiteReport, bool, error) {
	if !filepath.IsLocal(skill) || strings.ContainsAny(skill, `/\`) {
		return EvalSuiteReport{}, false, fmt.Errorf("eval: invalid skill name %q", skill)
	}
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "evals", skill, "latest.json"))
	if errors.Is(err, os.ErrNotExist) {
		return EvalSuiteReport{}, false, nil
	}
	if err != nil {
		return EvalSuiteReport{}, false, err
	}
	var rep EvalSuiteReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		return EvalSuiteReport{}, true, err
	}
	return rep, true, nil
}

// CompareEval computes pass-rate, latency, regression, and improvement deltas against a baseline.
func CompareEval(prev, curr EvalSuiteReport) EvalDiff {
	diff := EvalDiff{
		PrevTimestamp:   prev.Timestamp,
		PrevPassRate:    prev.PassRate,
		PassRateDelta:   curr.PassRate - prev.PassRate,
		DurationDeltaMS: curr.DurationMS - prev.DurationMS,
	}
	old := make(map[string]bool, len(prev.Results))
	for _, r := range prev.Results {
		old[r.ScenarioID] = r.Passed
	}
	for _, r := range curr.Results {
		was, seen := old[r.ScenarioID]
		if !seen {
			continue
		}
		if was && !r.Passed {
			diff.Regressions = append(diff.Regressions, r.ScenarioID)
		} else if !was && r.Passed {
			diff.Improvements = append(diff.Improvements, r.ScenarioID)
		}
	}
	return diff
}

// FormatEvalMarkdown writes a shareable Markdown scorecard with progress bar and scenario table.
func FormatEvalMarkdown(w io.Writer, rep EvalSuiteReport, diff *EvalDiff) {
	fmt.Fprintf(w, "# Eval Report: %s (%s)\n\n", rep.Skill, rep.Mode)
	fmt.Fprintf(w, "`%s`  **%d/%d passed**  (%s)\n\n",
		ansi.ProgressBar(rep.PassRate, 20), rep.Passed, rep.Total, ansi.FormatDurationMS(rep.DurationMS))
	if diff != nil {
		fmt.Fprintf(w, "Baseline delta: pass `%+.1f%%`, latency `%+.0fms` (regressions: %d, improvements: %d)\n\n",
			diff.PassRateDelta, diff.DurationDeltaMS, len(diff.Regressions), len(diff.Improvements))
	}
	fmt.Fprintln(w, "| Scenario | Type | Verdict | Duration | Details |")
	fmt.Fprintln(w, "| --- | --- | --- | --- | --- |")
	for _, r := range rep.Results {
		detail := summarizeCaseDetail(r)
		fmt.Fprintf(w, "| `%s` | %s | `%s` | %s | %s |\n",
			r.ScenarioID, r.EvalType, r.Verdict, ansi.FormatDurationMS(r.DurationMS), detail)
	}
}

func summarizeCaseDetail(r EvalCaseReport) string {
	if r.Error != "" {
		return r.Error
	}
	for _, a := range r.Assertions {
		if a.Verdict != status.VerdictPass {
			return fmt.Sprintf("%s: %s", a.Type, a.Message)
		}
	}
	return fmt.Sprintf("%d assertions passed", len(r.Assertions))
}
