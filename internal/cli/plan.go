package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/dispatch/plan"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/verb"
)

// NewPlanVerb returns the top-level "plan" verb: new drafts, the stage check, ready tasks, lint and task ticks.
func NewPlanVerb() verb.Verb {
	return verb.FromSpec("draft a plan from the template, check its stage, list ready tasks, tick a task", planSpec)
}

var planValueFlags = []string{"format", "sha", "strike", "plans-dir", "drafts-dir", "root", "title", "concurrency", "workdir", "state-dir"}

func planSpec() verb.Spec {
	return verb.Spec{
		Name:       "plan",
		ValueFlags: planValueFlags,
		Commands: []verb.Command{
			{Name: "archive", Group: "PLANS", Summary: "move completely ticked-off plans into <plans-dir>/archive/", Run: runPlanArchive},
			{Name: "check", Group: "PLANS", Summary: "report a draft's workflow stage and findings against the template (never fails on findings)", Run: runPlanCheck},
			{Name: "lint", Group: "PLANS", Summary: "report plan naming and index findings (never fails on findings)", Run: runPlanLint},
			{Name: "new", Group: "PLANS", Summary: "create a dated draft from docs/templates/plan.md in the drafts directory", Run: runPlanNew},
			{Name: "paths", Group: "PLANS", Summary: "print the resolved plans and drafts directories and their sources", Run: runPlanPaths},
			{Name: "ready", Group: "TASKS", Summary: "list tasks whose dependencies are done, in declaration order", Run: runPlanReady},
			{Name: "run", Group: "TASKS", Summary: "execute ready plan orders through OrderDAG, Scheduler, and RunStore", Run: runPlanRun},
			{Name: "tick", Group: "TASKS", Summary: "mark a task in progress, done with a commit, or canceled", Run: runPlanTick},
		},
	}
}

// planTaskRow is the JSON projection of a ready task; plan.Task itself carries only YAML tags.
type planTaskRow struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Agent  string `json:"agent,omitempty"`
	Tier   string `json:"tier,omitempty"`
	Line   int    `json:"line"`
}

func runPlanReady(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("plan ready", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<file>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || (*format != "text" && *format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "<file>"))
		return verb.ExitUsage
	}
	doc, err := plan.Read(pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "plan ready", err)
	}
	ready := plan.Ready(doc)
	rows := make([]planTaskRow, 0, len(ready))
	for _, t := range ready {
		rows = append(rows, planTaskRow{
			ID: string(t.ID), Title: t.Title, Status: string(t.Status),
			Agent: string(t.Agent), Tier: string(t.Tier), Line: t.Line,
		})
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, rows)
	}
	fmt.Fprintf(streams.Out, "%s: %d of %d tasks ready\n", doc.ID, len(rows), len(doc.Tasks))
	for _, r := range rows {
		fmt.Fprintln(streams.Out, textx.Truncate(fmt.Sprintf("  %-12s %s", r.ID, r.Title), 80))
	}
	return verb.ExitOK
}

func runPlanLint(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("plan lint", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	plansDir := fs.String("plans-dir", "", "plans directory override")
	root := fs.String("root", "", "checkout root (default: the current checkout)")
	verbose := fs.Bool("verbose", false, "list every finding instead of a compact status summary")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "plan lint", pos, *format); code != -1 {
		return code
	}
	repoRoot, err := planRepoRoot(*root)
	if err != nil {
		return verb.FailRuntime(streams, "plan lint", err)
	}
	resolved := resolvePlanPaths(ctx, repoRoot, *plansDir, "")
	findings, err := plan.CheckPlans(repoRoot, resolved.Plans)
	if err != nil {
		return verb.FailRuntime(streams, "plan lint", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, verb.NonNilSlice(findings))
	}
	printPlanLintText(streams.Out, resolved.Plans, findings, *verbose)
	return verb.ExitOK
}

func printPlanLintText(w io.Writer, plansPath string, findings []analyze.Finding, verbose bool) {
	if len(findings) == 0 {
		fmt.Fprintf(w, "plans: ok (0 findings)  %s\n", plansPath)
		return
	}
	var crit, high, med, low int
	for _, f := range findings {
		switch f.Severity {
		case status.SeverityCritical:
			crit++
		case status.SeverityHigh:
			high++
		case status.SeverityMedium:
			med++
		default:
			low++
		}
	}
	fmt.Fprintf(w, "plans: %d findings (critical=%d high=%d medium=%d low=%d)\n", len(findings), crit, high, med, low)
	for _, f := range findings {
		if !verbose && f.Severity != status.SeverityCritical && f.Severity != status.SeverityHigh {
			continue
		}
		line := fmt.Sprintf("  %s:%d  %s [%s] %s", f.File, f.Line, f.Rule, f.Severity, f.Message)
		fmt.Fprintln(w, textx.Truncate(line, 80))
	}
	if !verbose && (med > 0 || low > 0) {
		fmt.Fprintln(w, "  (pass --verbose to list medium/low findings)")
	}
}

// resolvePlanPaths reads the vault env when a vault opens; a missing vault leaves flag, env and default sources.
func resolvePlanPaths(ctx context.Context, repoRoot, flagPlans, flagDrafts string) paths.PlansPaths {
	var vaultEnv map[string]string
	if store, err := gateway.OpenVaultStore(ctx, ""); err == nil {
		vaultEnv, _ = store.AllEnv()
		_ = store.Close()
	}
	return paths.ResolvePlans(repoRoot, flagPlans, flagDrafts, vaultEnv)
}

func runPlanPaths(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("plan paths", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	plansDir := fs.String("plans-dir", "", "plans directory override")
	root := fs.String("root", "", "checkout root (default: the current checkout)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "plan paths", pos, *format); code != -1 {
		return code
	}
	repoRoot, err := planRepoRoot(*root)
	if err != nil {
		return verb.FailRuntime(streams, "plan paths", err)
	}
	resolved := resolvePlanPaths(ctx, repoRoot, *plansDir, "")
	if *format == "json" {
		return verb.WriteJSONExit(streams, resolved)
	}
	fmt.Fprintf(streams.Out, "plans:  %s (%s)\n", resolved.Plans, resolved.PlansSource)
	fmt.Fprintf(streams.Out, "drafts: %s (%s)\n", resolved.Drafts, resolved.DraftsSource)
	return verb.ExitOK
}

func planRepoRoot(flagRoot string) (string, error) {
	if flagRoot != "" {
		return flagRoot, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if root, err := paths.RepoRoot(cwd); err == nil {
		return root, nil
	}
	return cwd, nil
}

func runPlanTick(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("plan tick", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sha := fs.String("sha", "", "commit that completed the task (marks it done)")
	strike := fs.String("strike", "", "why the task is canceled")
	noArchive := fs.Bool("no-archive", false, "keep the plan in place even if all tasks are ticked")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<file> <id>"))
	if code != -1 {
		return code
	}
	if len(pos) != 2 || (*sha != "" && *strike != "") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "<file> <id>"))
		return verb.ExitUsage
	}
	if err := plan.Tick(pos[0], pos[1], *sha, *strike); err != nil {
		return verb.FailRuntime(streams, "plan tick", err)
	}
	state := "in progress"
	switch {
	case *strike != "":
		state = "canceled"
	case *sha != "":
		state = "done (" + *sha + ")"
	}
	fmt.Fprintf(streams.Out, "%s: task %s marked %s\n", pos[0], pos[1], state)
	if !*noArchive && (*sha != "" || *strike != "") {
		if dest, archived, err := plan.ArchiveIfComplete(pos[0]); err != nil {
			return verb.FailRuntime(streams, "plan tick", err)
		} else if archived {
			fmt.Fprintf(streams.Out, "archived -> %s\n", dest)
		}
	}
	return verb.ExitOK
}

func runPlanArchive(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("plan archive", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	plansDir := fs.String("plans-dir", "", "plans directory override")
	root := fs.String("root", "", "checkout root (default: the current checkout)")
	dryRun := fs.Bool("dry-run", false, "report completed plans without moving them")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "[<file>]"))
	if code != -1 {
		return code
	}
	if len(pos) > 1 || (*format != "text" && *format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "[<file>]"))
		return verb.ExitUsage
	}
	entries, err := archivePlanTargets(ctx, pos, *root, *plansDir, *dryRun)
	if err != nil {
		return verb.FailRuntime(streams, "plan archive", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, verb.NonNilSlice(entries))
	}
	did := "archived"
	if *dryRun {
		did = "would archive"
	}
	fmt.Fprintf(streams.Out, "%s %d completed plan(s)\n", did, len(entries))
	for _, e := range entries {
		fmt.Fprintf(streams.Out, "  %s -> %s (%d done)\n", e.From, e.To, e.Done)
	}
	return verb.ExitOK
}

func archivePlanTargets(ctx context.Context, pos []string, root, plansDir string, dryRun bool) ([]plan.ArchiveEntry, error) {
	if len(pos) == 1 {
		entry, ok, err := plan.ArchiveSingle(pos[0], dryRun)
		if err != nil || !ok {
			return nil, err
		}
		return []plan.ArchiveEntry{entry}, nil
	}
	repoRoot, err := planRepoRoot(root)
	if err != nil {
		return nil, err
	}
	resolved := resolvePlanPaths(ctx, repoRoot, plansDir, "")
	return plan.ArchiveCompleted(resolved.Plans, dryRun)
}

// planScaffoldIn is the input of `plan new` and the plan.scaffold builtin.
type planScaffoldIn struct {
	Slug      string `json:"slug"`
	Title     string `json:"title"`
	Root      string `json:"root"`
	DraftsDir string `json:"drafts_dir"`
}

// planScaffoldOut names the draft; Created is false when the file was already there and left as it was.
type planScaffoldOut struct {
	Path     string     `json:"path"`
	ID       ids.PlanID `json:"id"`
	Created  bool       `json:"created"`
	Snapshot string     `json:"snapshot,omitempty"`
}

// scaffoldPlan fills the template in Go, so the id, date, snapshot and repository are never typed by a model.
func scaffoldPlan(ctx context.Context, in planScaffoldIn) (planScaffoldOut, error) {
	repoRoot, err := planRepoRoot(in.Root)
	if err != nil {
		return planScaffoldOut{}, err
	}
	template, err := plan.ReadTemplate(paths.ConfigDir())
	if err != nil {
		return planScaffoldOut{}, err
	}
	// Outside a repository there is no commit; the snapshot slot stays and `plan check` reports it.
	sha, _ := proc.Git(ctx, repoRoot, "rev-parse", "--short", "HEAD")
	meta := plan.Meta{Slug: strings.TrimSpace(in.Slug), Title: in.Title, Repo: paths.RepoName(repoRoot),
		Snapshot: strings.TrimSpace(sha), Created: time.Now()}
	text, err := plan.Scaffold(template, meta)
	if err != nil {
		return planScaffoldOut{}, err
	}
	drafts := resolvePlanPaths(ctx, repoRoot, "", in.DraftsDir).Drafts
	out := planScaffoldOut{Path: filepath.Join(drafts, string(meta.ID())+".md"), ID: meta.ID(), Snapshot: meta.Snapshot}
	out.Created, err = plan.Create(out.Path, text)
	return out, err
}

func runPlanNew(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("plan new", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var in planScaffoldIn
	fs.StringVar(&in.Title, "title", "", "plan title (one line)")
	fs.StringVar(&in.DraftsDir, "drafts-dir", "", "drafts directory override")
	fs.StringVar(&in.Root, "root", "", "checkout root (default: the current checkout)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<slug>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || in.Title == "" || (*format != "text" && *format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "<slug>"))
		return verb.ExitUsage
	}
	in.Slug = pos[0]
	out, err := scaffoldPlan(ctx, in)
	if err != nil {
		return verb.FailRuntime(streams, "plan new", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, out)
	}
	did := "created"
	if !out.Created {
		did = "kept (already there)"
	}
	fmt.Fprintf(streams.Out, "%s %s\nnext: claude-code plan check %s\n", did, out.Path, out.Path)
	return verb.ExitOK
}

// planCheckIn is the input of the plan.check builtin.
type planCheckIn struct {
	Path string `json:"path"`
}

// checkPlan reports one plan against the template: its stage, what is open and each finding with its line.
func checkPlan(ctx context.Context, in planCheckIn) (plan.Report, error) {
	shape, err := planShape()
	if err != nil {
		return plan.Report{}, err
	}
	src, err := os.ReadFile(in.Path)
	if err != nil {
		return plan.Report{}, fmt.Errorf("read plan: %w", err)
	}
	rep := plan.Check(shape, in.Path, src)
	if rep.Stage == plan.StageTasks || rep.Stage == plan.StageReady {
		rep = withPreflight(ctx, rep)
	}
	return rep, nil
}

// withPreflight resolves every open task's route while planning (owner, 2026-12-13): a task with no route is a
// finding that holds the draft below stage ready, so a plan is not filed until its routes resolve.
func withPreflight(ctx context.Context, rep plan.Report) plan.Report {
	doc, err := plan.Read(rep.Path)
	if err != nil {
		return rep // the template check already reports why the plan does not parse
	}
	orders, states, err := planOrders(doc)
	if err != nil {
		return rep
	}
	lines := make(map[ids.OrderKey]int, len(doc.Tasks))
	for _, t := range doc.Tasks {
		lines[t.ID] = t.Line
	}
	for _, r := range preflightOrders(ctx, orders, states) {
		if r.Reason == "" {
			continue
		}
		rep.Findings = append(rep.Findings, analyze.Finding{File: rep.Path, Line: lines[r.Order], Rule: "plan-preflight",
			Severity: status.SeverityHigh, Message: fmt.Sprintf("task %s (%s) has no route: %s", r.Order, r.Agent,
				strings.Join(strings.Fields(r.Reason), " "))})
	}
	if len(rep.Findings) > 0 && rep.Stage == plan.StageReady {
		rep.Stage, rep.Ready = plan.StageTasks, false
		rep.Next = "fix each plan-preflight route or login, then check again; plan run checks once more before it starts"
	}
	return rep
}

// planShape reads what docs/templates/plan.md fixes for every plan; a template edit changes the check with no build.
func planShape() (plan.Shape, error) {
	template, err := plan.ReadTemplate(paths.ConfigDir())
	if err != nil {
		return plan.Shape{}, err
	}
	return plan.ShapeOf(template)
}

func runPlanCheck(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("plan check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<file>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || (*format != "text" && *format != "json") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "<file>"))
		return verb.ExitUsage
	}
	rep, err := checkPlan(ctx, planCheckIn{Path: pos[0]})
	if err != nil {
		return verb.FailRuntime(streams, "plan check", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	printPlanReport(streams.Out, rep)
	return verb.ExitOK
}

func printPlanReport(w io.Writer, rep plan.Report) {
	fmt.Fprintf(w, "%s: stage %s (%d findings, %d tasks, %d open decisions)\n",
		rep.ID, rep.Stage, len(rep.Findings), rep.Tasks, len(rep.Open))
	for _, f := range rep.Findings {
		fmt.Fprintf(w, "  %d  %s  %s\n", f.Line, f.Rule, f.Message)
	}
	fmt.Fprintf(w, "next: %s\n", rep.Next)
}
