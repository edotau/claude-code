package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dbsqlx"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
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

type EvalRunOutput struct {
	Report EvalSuiteReport `json:"report"`
	Diff   *EvalDiff       `json:"diff,omitempty"`
	Saved  string          `json:"saved,omitempty"`
}

func ValidEvalFormat(f string) bool {
	return f == "tree" || f == "text" || f == "json" || f == "md"
}

func ResolveEvalDocs(target string) ([]*skilldoc.Doc, error) {
	if strings.EqualFold(strings.TrimSpace(target), "all") {
		return discoverEvalDocs()
	}
	doc, err := LoadDoc(target)
	if err != nil {
		return nil, err
	}
	return []*skilldoc.Doc{doc}, nil
}

func discoverEvalDocs() ([]*skilldoc.Doc, error) {
	root := filepath.Join(paths.ConfigDir(), "skills")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var docs []*skilldoc.Doc
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "scenarios.yaml")); err != nil {
			continue
		}
		doc, err := skilldoc.ParseDir(dir)
		if err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].Name < docs[j].Name })
	if len(docs) == 0 {
		return nil, fmt.Errorf("no skills with scenarios.yaml found under %s", root)
	}
	return docs, nil
}

func ExecuteEvalDocs(
	ctx context.Context, eng *Engine, exec Executor,
	docs []*skilldoc.Doc, mode, compare string, save bool,
) ([]EvalRunOutput, bool, error) {
	stateDir := paths.StateDir()
	outputs := make([]EvalRunOutput, 0, len(docs))
	allPassed := true
	for _, doc := range docs {
		var prev EvalSuiteReport
		var hasPrev bool
		if compare == "last" {
			prev, hasPrev, _ = LoadLatestEval(stateDir, doc.Name)
		}
		rep, err := eng.RunEval(ctx, doc, mode, exec)
		if err != nil {
			return nil, false, err
		}
		item := EvalRunOutput{Report: rep}
		if hasPrev {
			d := CompareEval(prev, rep)
			item.Diff = &d
		}
		if save && rep.Total > 0 {
			saved, err := SaveEvalReport(stateDir, rep)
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
	if diff != nil {
		detail += fmt.Sprintf("  delta:%+.0f%% %+.0fms", diff.PassRateDelta, diff.DurationDeltaMS)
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
			node.Children = append(node.Children, stageReportSpan(st))
		}
	}
	return node
}

func compactStageCounts(stages []StageReport) string {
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

// RenderTree displays a RunReport as a timed visual span tree.
func RenderTree(w io.Writer, rep RunReport) {
	theme := ansi.ThemeFor(w)
	root := &ansi.SpanNode{
		Label: rep.Name, Kind: "workflow", Status: string(rep.Status), DurationMS: rep.DurationMS,
		Detail: fmt.Sprintf("%d stages", len(rep.Stages)),
	}
	for _, st := range rep.Stages {
		root.Children = append(root.Children, stageReportSpan(st))
	}
	ansi.RenderSpanTree(w, theme, []*ansi.SpanNode{root})
}

func stageReportSpan(st StageReport) *ansi.SpanNode {
	detail := string(st.Status)
	if st.Error != "" {
		detail = st.Error
	} else if st.Placeholder != "" {
		detail = st.Placeholder
	}
	if st.Model != "" {
		detail = st.Model + "  " + detail
	}
	node := &ansi.SpanNode{
		Label: st.Key, Kind: "stage", Status: string(st.Status), DurationMS: st.DurationMS, Detail: detail,
	}
	for _, w := range st.Workers {
		node.Children = append(node.Children, stageReportSpan(w))
	}
	if st.Included != nil {
		for _, sub := range st.Included.Stages {
			node.Children = append(node.Children, stageReportSpan(sub))
		}
	}
	return node
}

// RenderReviewTree displays the latest review round as a timed visual span tree.
func RenderReviewTree(w io.Writer, review subagents.Review) {
	theme := ansi.ThemeFor(w)
	if len(review.Rounds) == 0 {
		ansi.RenderSpanTree(w, theme, []*ansi.SpanNode{{Label: string(review.ID), Kind: "review", Status: "warn", Detail: "no rounds"}})
		return
	}
	rd := review.Rounds[len(review.Rounds)-1]
	var maxMS float64
	for _, rr := range rd.Reviewers {
		if rr.DurationMS > maxMS {
			maxMS = rr.DurationMS
		}
	}
	root := &ansi.SpanNode{
		Label: string(review.ID), Kind: fmt.Sprintf("round-%d/%s", rd.N, rd.Phase), Status: string(rd.Verdict),
		DurationMS: maxMS, Detail: fmt.Sprintf("bar:%s  verdict:%s  findings:%d", review.Bar, rd.Verdict, len(rd.Findings)),
	}
	for _, rr := range rd.Reviewers {
		root.Children = append(root.Children, &ansi.SpanNode{
			Label: string(rr.Step), Kind: rr.Shard, Status: reviewerSpanStatus(rr.Status),
			DurationMS: rr.DurationMS, Detail: cmp.Or(rr.Route.DisplayModel(), "static"),
		})
	}
	for _, f := range rd.Findings {
		root.Children = append(root.Children, &ansi.SpanNode{
			Label: fmt.Sprintf("%s:%d", f.File, f.Line), Kind: string(f.Severity),
			Status: findingSpanStatus(f.Severity, review.Bar), Detail: textx.Truncate(f.Claim, 64),
		})
	}
	ansi.RenderSpanTree(w, theme, []*ansi.SpanNode{root})
}

func findingSpanStatus(sev, bar status.Severity) string {
	if !sev.AtLeast(bar) {
		return "skip"
	}
	if sev == status.SeverityCritical {
		return "fail"
	}
	return "warn"
}

func reviewerSpanStatus(s status.ReviewerStatus) string {
	if s == status.ReviewerJudged {
		return "ok"
	}
	return "warn"
}

func OpenMemory(ctx context.Context, sessionID string) (memo.Store, func()) {
	if provider := strings.TrimSpace(os.Getenv("CLAUDE_MEMORY_PROVIDER")); provider != "" && provider != string(memo.ProviderSQLite) {
		cfg := memo.BackendConfig{
			Provider:   memo.ProviderKind(provider),
			Connection: strings.TrimSpace(os.Getenv("CLAUDE_MEMORY_CONNECTION")),
			ReadOnly:   true,
			Embedding: memo.EmbeddingConfig{
				Provider: strings.TrimSpace(os.Getenv("CLAUDE_EMBED_PROVIDER")),
				Model:    strings.TrimSpace(os.Getenv("CLAUDE_EMBED_MODEL")),
				BaseURL:  strings.TrimSpace(os.Getenv("CLAUDE_EMBED_BASE_URL")),
			},
		}
		if backend, err := dbsqlx.Open(ctx, cfg); err == nil {
			return backend, func() { _ = backend.Close() }
		}
	}
	var base memo.Store
	closeBase := func() {}
	if memDir, dbPath := bank.DefaultPaths(); dbPath != "" {
		if store, err := bank.OpenReadOnlyContext(ctx, memDir, dbPath); err == nil {
			base = store
			closeBase = func() { _ = store.Close() }
		}
	}
	sessionDir := ""
	if strings.TrimSpace(sessionID) != "" {
		sessionDir = filepath.Join(paths.StateDir(), "memory", "sessions")
	}
	return bank.NewWorkingMemory(base, sessionDir), closeBase
}
