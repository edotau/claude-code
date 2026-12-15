package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/statefile"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/workflow"
)

const (
	EvalLedgerPattern = "evals/*/*.json"
	EvalWriterPackage = "github.com/edotau/claude-code/internal/dispatch/eval"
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
	Usage       meter.Usage                `json:"usage,omitzero"`
	TotalTokens int64                      `json:"total_tokens,omitempty"`
	Assertions  []skilldoc.AssertionResult `json:"assertions"`
	Stages      []workflow.StageReport     `json:"stages,omitempty"`
	Error       string                     `json:"error,omitempty"`
}

// EvalSuiteReport aggregates one skill's eval run with pass rate and total wall time.
type EvalSuiteReport struct {
	Schema      int              `json:"schema"`
	Skill       string           `json:"skill"`
	Mode        string           `json:"mode"`
	Timestamp   time.Time        `json:"timestamp"`
	Total       int              `json:"total"`
	Passed      int              `json:"passed"`
	Failed      int              `json:"failed"`
	NotRun      int              `json:"not_run"`
	PassRate    float64          `json:"pass_rate"`
	DurationMS  float64          `json:"duration_ms"`
	Usage       meter.Usage      `json:"usage,omitzero"`
	TotalTokens int64            `json:"total_tokens,omitempty"`
	Results     []EvalCaseReport `json:"results"`
}

// EvalDiff compares the current eval run against a prior saved baseline.
type EvalDiff struct {
	PrevTimestamp   time.Time `json:"prev_timestamp"`
	PrevPassRate    float64   `json:"prev_pass_rate"`
	PassRateDelta   float64   `json:"pass_rate_delta"`
	DurationDeltaMS float64   `json:"duration_delta_ms"`
	PrevTotalTokens int64     `json:"prev_total_tokens,omitempty"`
	TokensDelta     int64     `json:"tokens_delta,omitempty"`
	TokensDeltaBPS  int       `json:"tokens_delta_bps,omitempty"`
	Regressions     []string  `json:"regressions,omitempty"`
	Improvements    []string  `json:"improvements,omitempty"`
}

// EvalRunOutput bundles one skill's suite report, optional baseline diff, and saved path.
type EvalRunOutput struct {
	Report EvalSuiteReport `json:"report"`
	Diff   *EvalDiff       `json:"diff,omitempty"`
	Saved  string          `json:"saved,omitempty"`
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
func RunEval(
	ctx context.Context, eng *workflow.Engine, doc *skilldoc.Doc, mode string, exec workflow.Executor,
) (EvalSuiteReport, error) {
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
		cr := runScenario(ctx, eng, doc, sc, exec)
		rep.Results = append(rep.Results, cr)
		rep.Usage = rep.Usage.Add(cr.Usage)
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
	rep.TotalTokens = rep.Usage.TotalTokens()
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

func runScenario(
	ctx context.Context, eng *workflow.Engine, doc *skilldoc.Doc, sc skilldoc.Scenario, exec workflow.Executor,
) EvalCaseReport {
	started := time.Now()
	cr := EvalCaseReport{
		ScenarioID: sc.ID, Description: sc.Description, EvalType: sc.EvalType, Step: sc.Step,
		Verdict: status.VerdictFail, Assertions: []skilldoc.AssertionResult{},
	}
	stepRes, stages, usage, err := executeScenarioTarget(ctx, eng, doc, sc, exec)
	cr.Stages = stages
	cr.Usage = usage
	cr.TotalTokens = usage.TotalTokens()
	cr.DurationMS = float64(time.Since(started)) / float64(time.Millisecond)
	if err != nil {
		cr.Error = err.Error()
		return cr
	}
	sr := sc.Run(stepRes)
	cr.Verdict, cr.Passed, cr.Assertions = sr.Verdict, sr.Verdict == status.VerdictPass, sr.Assertions
	return cr
}

func executeScenarioTarget(
	ctx context.Context, eng *workflow.Engine, doc *skilldoc.Doc, sc skilldoc.Scenario, exec workflow.Executor,
) (skilldoc.StepResult, []workflow.StageReport, meter.Usage, error) {
	if sc.Fixture != "" {
		res, stages, err := loadScenarioFixture(doc, sc)
		return res, stages, meter.Usage{}, err
	}
	if sc.Step != "" {
		return runSingleStageScenario(ctx, eng, doc, sc)
	}
	rep, err := eng.Run(ctx, doc, workflow.Vars(sc.Input), exec)
	if err != nil {
		return skilldoc.StepResult{}, rep.Stages, rep.Usage, err
	}
	if rep.Status != status.WorkPassed {
		err = fmt.Errorf("workflow %s finished with status %s", rep.Name, rep.Status)
		for _, st := range rep.Stages {
			if st.Error != "" && st.Status != status.WorkSkipped {
				err = errors.Join(err, fmt.Errorf("stage %s: %s", st.Key, st.Error))
			}
		}
		return skilldoc.StepResult{}, rep.Stages, rep.Usage, err
	}
	notRun := map[string]bool{}
	for _, st := range rep.Stages {
		if st.NotRun || st.Status == status.WorkSkipped || st.Status == status.WorkBlocked {
			notRun[st.Key] = true
		}
	}
	val, reply := toJSONValue(rep.Outputs)
	return skilldoc.StepResult{Reply: reply, Output: val, NotRun: notRun}, rep.Stages, rep.Usage, nil
}

func loadScenarioFixture(doc *skilldoc.Doc, sc skilldoc.Scenario) (skilldoc.StepResult, []workflow.StageReport, error) {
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

func runSingleStageScenario(
	ctx context.Context, eng *workflow.Engine, doc *skilldoc.Doc, sc skilldoc.Scenario,
) (skilldoc.StepResult, []workflow.StageReport, meter.Usage, error) {
	st := doc.StageByRef(sc.Step)
	if st == nil {
		return skilldoc.StepResult{}, nil, meter.Usage{}, fmt.Errorf("unknown step %q", sc.Step)
	}
	if st.Kind != skilldoc.StageBuiltin {
		return skilldoc.StepResult{}, nil, meter.Usage{}, fmt.Errorf("step %q is %s; single-step replay requires builtin or fixture", sc.Step, st.Kind)
	}
	fn := eng.Builtins[st.Use]
	if fn == nil && eng.Tools == nil {
		return skilldoc.StepResult{}, nil, meter.Usage{}, fmt.Errorf("builtin %q not registered", st.Use)
	}
	if eng.Memory != nil {
		ctx = workflow.WithMemory(ctx, eng.Memory)
	}
	started := time.Now()
	var (
		out any
		err error
	)
	if fn != nil {
		out, err = fn(ctx, *st, workflow.Vars(maps.Clone(sc.Input)))
	} else {
		out, err = eng.Tools.CallTool(ctx, st.Use, maps.Clone(sc.Input))
	}
	elapsed := float64(time.Since(started)) / float64(time.Millisecond)
	if err != nil {
		return skilldoc.StepResult{}, []workflow.StageReport{{Key: st.Key, Status: status.WorkFailed, DurationMS: elapsed, Error: err.Error()}}, meter.Usage{}, err
	}
	schema, err := doc.OutputSchema(sc.Step)
	if err != nil {
		return skilldoc.StepResult{}, nil, meter.Usage{}, err
	}
	val, reply := toJSONValue(out)
	sr := workflow.StageReport{Key: st.Key, Status: status.WorkPassed, DurationMS: elapsed, Output: val}
	return skilldoc.StepResult{Reply: reply, Output: val, Schema: schema}, []workflow.StageReport{sr}, extractUsageFromJSON(reply), nil
}

func extractUsageFromJSON(raw string) meter.Usage {
	var env struct {
		Usage meter.Usage `json:"usage"`
	}
	if json.Unmarshal([]byte(raw), &env) == nil {
		return env.Usage
	}
	return meter.Usage{}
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
	return SaveEvalArchive(stateDir, rep, true)
}

// SaveEvalArchive persists a timestamped eval run and refreshes latest.json only when updateLatest is true.
func SaveEvalArchive(stateDir string, rep EvalSuiteReport, updateLatest bool) (string, error) {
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
	if updateLatest {
		if err := fsx.WriteAtomic(filepath.Join(dir, "latest.json"), raw, 0o600); err != nil {
			return "", err
		}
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
		PrevTotalTokens: prev.TotalTokens,
		TokensDelta:     curr.TotalTokens - prev.TotalTokens,
	}
	if prev.TotalTokens > 0 {
		diff.TokensDeltaBPS = int(math.Round(float64(diff.TokensDelta) / float64(prev.TotalTokens) * 10000))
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
	summary := fmt.Sprintf("`%s`  **%d/%d passed**  (%s)",
		ansi.ProgressBar(rep.PassRate, 20), rep.Passed, rep.Total, ansi.FormatDurationMS(rep.DurationMS))
	if rep.TotalTokens > 0 {
		summary += fmt.Sprintf("  tokens: `%d`", rep.TotalTokens)
	}
	fmt.Fprintf(w, "%s\n\n", summary)
	if diff != nil {
		tokNote := ""
		if diff.PrevTotalTokens > 0 || rep.TotalTokens > 0 {
			tokNote = fmt.Sprintf(", tokens `%+d`", diff.TokensDelta)
		}
		fmt.Fprintf(w, "Baseline delta: pass `%+.1f%%`, latency `%+.0fms`%s (regressions: %d, improvements: %d)\n\n",
			diff.PassRateDelta, diff.DurationDeltaMS, tokNote, len(diff.Regressions), len(diff.Improvements))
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

// ValidEvalFormat reports whether f is a supported eval output format.
func ValidEvalFormat(f string) bool {
	return f == "tree" || f == "text" || f == "json" || f == "md"
}

// ResolveEvalDocs loads one skill or Go workflow program, or discovers all scenario suites when target is "all".
func ResolveEvalDocs(target string, programs ...*skilldoc.Doc) ([]*skilldoc.Doc, error) {
	if strings.EqualFold(strings.TrimSpace(target), "all") {
		return discoverEvalDocs(programs)
	}
	doc, err := workflow.LoadDocWith(target, programs...)
	if err != nil {
		return nil, err
	}
	return []*skilldoc.Doc{doc}, nil
}

// ResolveTouchedEvalDocs keeps scenario docs whose metadata.paths match a changed file, minus exclude.
func ResolveTouchedEvalDocs(changed []string, exclude string, programs ...*skilldoc.Doc) ([]*skilldoc.Doc, error) {
	if len(changed) == 0 {
		return nil, nil
	}
	all, err := discoverEvalDocs(programs)
	if err != nil {
		return nil, err
	}
	var out []*skilldoc.Doc
	for _, d := range all {
		if d.Name != exclude && docTouched(d, changed) {
			out = append(out, d)
		}
	}
	return out, nil
}

func docTouched(d *skilldoc.Doc, changed []string) bool {
	for _, pattern := range d.Front.Metadata.Paths {
		for _, f := range changed {
			if layers.MatchGlob(pattern, f) {
				return true
			}
		}
	}
	return false
}

func discoverEvalDocs(programs []*skilldoc.Doc) ([]*skilldoc.Doc, error) {
	root := filepath.Join(paths.ConfigDir(), "skills")
	seen := map[string]bool{}
	var docs []*skilldoc.Doc
	if entries, err := os.ReadDir(root); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join(root, e.Name())
			if _, statErr := os.Stat(filepath.Join(dir, "scenarios.yaml")); statErr != nil {
				continue
			}
			doc, parseErr := skilldoc.ParseDir(dir)
			if parseErr != nil {
				return nil, parseErr
			}
			seen[doc.Name] = true
			docs = append(docs, doc)
		}
	}
	for _, doc := range append(append([]*skilldoc.Doc(nil), programs...), workflow.CorePrograms()...) {
		if doc == nil || doc.Scenarios == nil || seen[doc.Name] {
			continue
		}
		seen[doc.Name] = true
		docs = append(docs, doc)
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].Name < docs[j].Name })
	if len(docs) == 0 {
		return nil, fmt.Errorf("no skills or Go workflows with scenarios found under %s", root)
	}
	return docs, nil
}

// ExecuteEvalDocs runs eval suites across docs, optionally diffs against saved baselines, and persists results.
func ExecuteEvalDocs(
	ctx context.Context, eng *workflow.Engine, exec workflow.Executor,
	docs []*skilldoc.Doc, mode, compare string, save bool,
) ([]EvalRunOutput, bool, error) {
	stateDir := paths.StateDir()
	outputs := make([]EvalRunOutput, 0, len(docs))
	allPassed := true
	for _, doc := range docs {
		var prev EvalSuiteReport
		var hasPrev bool
		if compare == "last" {
			var err error
			prev, hasPrev, err = LoadLatestEval(stateDir, doc.Name)
			if err != nil {
				return nil, false, fmt.Errorf("load baseline for %q: %w", doc.Name, err)
			}
		}
		rep, err := RunEval(ctx, eng, doc, mode, exec)
		if err != nil {
			return nil, false, err
		}
		item := EvalRunOutput{Report: rep}
		if hasPrev {
			d := CompareEval(prev, rep)
			item.Diff = &d
		}
		if save && rep.Total > 0 {
			saved, err := SaveEvalArchive(stateDir, rep, rep.Failed == 0 && rep.NotRun == 0)
			if err != nil {
				return nil, false, fmt.Errorf("save eval baseline for %s: %w", doc.Name, err)
			}
			item.Saved = saved
		}
		if rep.Failed > 0 || rep.NotRun > 0 {
			allPassed = false
		}
		outputs = append(outputs, item)
	}
	return outputs, allPassed, nil
}

// RenderEvalTrees writes timed ANSI span trees and an overall pass bar for eval outputs.
func RenderEvalTrees(w io.Writer, outputs []EvalRunOutput, verbose bool) {
	theme := ansi.ThemeFor(w)
	totalCases, totalPassed := 0, 0
	var totalMS float64
	for i, o := range outputs {
		if i > 0 {
			fmt.Fprintln(w)
		}
		totalCases += o.Report.Total
		totalPassed += o.Report.Passed
		totalMS += o.Report.DurationMS
		root := evalSuiteSpan(theme, o.Report, o.Diff, verbose)
		ansi.RenderSpanTree(w, theme, []*ansi.SpanNode{root})
	}
	if len(outputs) > 1 && totalCases > 0 {
		pct := float64(totalPassed) / float64(totalCases) * 100
		fmt.Fprintf(w, "\n%s  %s  (%d/%d across %d skills, %s)\n",
			theme.Bold("OVERALL"), theme.OK(ansi.ProgressBar(pct, 20)),
			totalPassed, totalCases, len(outputs), ansi.FormatDurationMS(totalMS))
	}
}

func evalSuiteSpan(t ansi.Theme, rep EvalSuiteReport, diff *EvalDiff, verbose bool) *ansi.SpanNode {
	st := "ok"
	if rep.Failed > 0 {
		st = "fail"
	} else if rep.NotRun > 0 {
		st = "warn"
	}
	bar := ansi.ProgressBar(rep.PassRate, 16)
	detail := fmt.Sprintf("%s (%d/%d)", bar, rep.Passed, rep.Total)
	if rep.TotalTokens > 0 {
		detail += fmt.Sprintf("  %dtok", rep.TotalTokens)
	}
	if diff != nil {
		detail += fmt.Sprintf("  delta:%+.0f%% %+.0fms", diff.PassRateDelta, diff.DurationDeltaMS)
		if diff.TokensDelta != 0 {
			detail += fmt.Sprintf(" %+dtok", diff.TokensDelta)
		}
	}
	root := &ansi.SpanNode{
		Label: rep.Skill, Kind: "eval:" + rep.Mode, Status: st, DurationMS: rep.DurationMS, Detail: detail,
	}
	for _, c := range rep.Results {
		root.Children = append(root.Children, evalCaseSpan(t, c, verbose))
	}
	return root
}

func evalCaseSpan(t ansi.Theme, c EvalCaseReport, verbose bool) *ansi.SpanNode {
	detail := fmt.Sprintf("%d assertions%s", len(c.Assertions), compactStageCounts(c.Stages))
	if c.Error != "" {
		detail = t.Err(c.Error)
	} else {
		for _, a := range c.Assertions {
			if a.Verdict != status.VerdictPass {
				detail = t.Err(fmt.Sprintf("%s: %s", a.Type, a.Message))
				break
			}
		}
	}
	node := &ansi.SpanNode{
		Label: c.ScenarioID, Status: string(c.Verdict), DurationMS: c.DurationMS, Detail: detail,
	}
	if verbose || !c.Passed {
		for _, st := range c.Stages {
			node.Children = append(node.Children, workflow.StageReportSpan(st))
		}
	}
	return node
}

func compactStageCounts(stages []workflow.StageReport) string {
	if len(stages) <= 1 {
		return ""
	}
	ran, skipped := 0, 0
	for _, st := range stages {
		if st.Status == status.WorkSkipped {
			skipped++
		} else {
			ran++
		}
	}
	if skipped == 0 {
		return fmt.Sprintf(" (%d stages)", ran)
	}
	return fmt.Sprintf(" (%d ran, %d skipped)", ran, skipped)
}
