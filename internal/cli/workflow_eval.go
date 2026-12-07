package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

type evalRunOutput struct {
	Report workflow.EvalSuiteReport `json:"report"`
	Diff   *workflow.EvalDiff       `json:"diff,omitempty"`
	Saved  string                   `json:"saved,omitempty"`
}

func runWorkflowEval(ctx context.Context, gb GraphBackend, args []string, streams IO) int {
	fs := flag.NewFlagSet("workflow eval", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	mode := fs.String("mode", "replay", "scenario mode (replay|live|all)")
	compare := fs.String("compare", "last", "compare against baseline (last|none)")
	save := fs.Bool("save", true, "persist eval metrics under <StateDir>/evals/<skill>/")
	verbose := fs.Bool("verbose", false, "expand passing scenario stage trees")
	workdir := fs.String("workdir", "", "working directory (default: repo root)")
	format := fs.String("format", "tree", "output format (tree|text|json|md)")
	pos, code := parseFlags(fs, args, streams, subUsage(fs, "<skill|all>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || !validEvalFormat(*format) || (*compare != "last" && *compare != "none") {
		fmt.Fprintln(streams.Err, "usage: claude-code workflow eval <skill|all> [--mode replay|live|all] [--compare last|none] [--format tree|text|json|md]")
		return ExitUsage
	}
	docs, err := resolveEvalDocs(pos[0])
	if err != nil {
		return failRuntime(streams, "workflow eval", err)
	}
	eng, stepExec, closeEval := newWorkflowEvalEngine(ctx, gb, *workdir)
	defer closeEval()
	outputs, allPassed, err := executeEvalDocs(ctx, eng, stepExec, docs, *mode, *compare, *save)
	if err != nil {
		return failRuntime(streams, "workflow eval", err)
	}
	if code := writeEvalOutputs(streams, *format, outputs, *verbose); code != ExitOK {
		return code
	}
	if !allPassed {
		return ExitRuntime
	}
	return ExitOK
}

func validEvalFormat(f string) bool {
	return f == "tree" || f == "text" || f == "json" || f == "md"
}

func resolveEvalDocs(target string) ([]*skilldoc.Doc, error) {
	if strings.EqualFold(strings.TrimSpace(target), "all") {
		return discoverEvalDocs()
	}
	doc, err := loadWorkflowDoc(target)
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

func newWorkflowEvalEngine(ctx context.Context, gb GraphBackend, workdir string) (*workflow.Engine, workflow.Executor, func()) {
	workdir = resolveWorkflowWorkdir(workdir)
	sharedMem, closeMem := openWorkflowMemory(ctx, "")
	stepExec := &cliStepExecutor{}
	eng := &workflow.Engine{
		Base:        subagents.LaunchSpec{Workdir: workdir, Owner: hostSession()},
		Concurrency: 5,
		Memory:      sharedMem,
		Tools:       sharedToolRegistry(),
		Resolve:     cliRouteResolver,
		Builtins:    defaultWorkflowBuiltins(gb).Handlers(),
		Load:        func(_ context.Context, name string) (*skilldoc.Doc, error) { return loadWorkflowDoc(name) },
	}
	return eng, stepExec, func() { stepExec.Close(); closeMem() }
}

func executeEvalDocs(
	ctx context.Context, eng *workflow.Engine, exec workflow.Executor,
	docs []*skilldoc.Doc, mode, compare string, save bool,
) ([]evalRunOutput, bool, error) {
	stateDir := paths.StateDir()
	outputs := make([]evalRunOutput, 0, len(docs))
	allPassed := true
	for _, doc := range docs {
		var prev workflow.EvalSuiteReport
		var hasPrev bool
		if compare == "last" {
			prev, hasPrev, _ = workflow.LoadLatestEval(stateDir, doc.Name)
		}
		rep, err := eng.RunEval(ctx, doc, mode, exec)
		if err != nil {
			return nil, false, err
		}
		item := evalRunOutput{Report: rep}
		if hasPrev {
			d := workflow.CompareEval(prev, rep)
			item.Diff = &d
		}
		if save && rep.Total > 0 {
			saved, err := workflow.SaveEvalReport(stateDir, rep)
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

func writeEvalOutputs(streams IO, format string, outputs []evalRunOutput, verbose bool) int {
	switch format {
	case "json":
		if len(outputs) == 1 {
			return writeJSONExit(streams, outputs[0])
		}
		return writeJSONExit(streams, outputs)
	case "md":
		for i, o := range outputs {
			if i > 0 {
				fmt.Fprintln(streams.Out)
			}
			workflow.FormatEvalMarkdown(streams.Out, o.Report, o.Diff)
		}
		return ExitOK
	default:
		renderEvalTrees(streams.Out, outputs, verbose)
		return ExitOK
	}
}

func renderEvalTrees(w io.Writer, outputs []evalRunOutput, verbose bool) {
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

func evalSuiteSpan(t ansi.Theme, rep workflow.EvalSuiteReport, diff *workflow.EvalDiff, verbose bool) *ansi.SpanNode {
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

func evalCaseSpan(t ansi.Theme, c workflow.EvalCaseReport, verbose bool) *ansi.SpanNode {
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

// renderWorkflowTree displays a workflow.RunReport as a timed visual span tree.
func renderWorkflowTree(w io.Writer, rep workflow.RunReport) {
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

func stageReportSpan(st workflow.StageReport) *ansi.SpanNode {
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

// renderReviewTree displays the latest review round as a timed visual span tree.
func renderReviewTree(w io.Writer, review subagents.Review) {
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
			DurationMS: rr.DurationMS, Detail: firstNonEmpty(rr.Route.DisplayModel(), "static"),
		})
	}
	for _, f := range rd.Findings {
		root.Children = append(root.Children, &ansi.SpanNode{
			Label: fmt.Sprintf("%s:%d", f.File, f.Line), Kind: string(f.Severity),
			Status: findingSpanStatus(f.Severity, review.Bar), Detail: truncate80(f.Claim, 64),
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
