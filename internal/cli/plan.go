package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/flow/plan"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

// NewPlanVerb returns the top-level "plan" verb: ready tasks, plan lint and task ticks.
func NewPlanVerb() Verb {
	return Verb{
		Name:    "plan",
		Summary: "list ready plan tasks, lint plans/, tick a task",
		Run:     runPlan,
	}
}

var planValueFlags = []string{"format", "sha", "strike", "plans-dir", "root"}

func runPlan(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "plan",
		valueFlags: planValueFlags,
		subs: map[string]subVerbHandler{
			"ready":   runPlanReady,
			"lint":    runPlanLint,
			"tick":    runPlanTick,
			"archive": runPlanArchive,
			"paths":   runPlanPaths,
		},
		usage: printPlanUsage,
	})
}

func printPlanUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code plan <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  ready <file> [--format text|json]")
	fmt.Fprintln(w, "      list tasks whose dependencies are done, in declaration order")
	fmt.Fprintln(w, "  lint [--plans-dir D] [--root R] [--format text|json]")
	fmt.Fprintln(w, "      report plan naming and index findings (never fails on findings)")
	fmt.Fprintln(w, "  tick <file> <id> [--sha S | --strike WHY] [--no-archive]")
	fmt.Fprintln(w, "      mark a task in progress, done with a commit, or canceled; auto-archives when complete")
	fmt.Fprintln(w, "  archive [<file>] [--plans-dir D] [--root R] [--dry-run] [--format text|json]")
	fmt.Fprintln(w, "      move completely ticked-off plans into <plans-dir>/archive/")
	fmt.Fprintln(w, "  paths [--plans-dir D] [--root R] [--format text|json]")
	fmt.Fprintln(w, "      print the resolved plans and drafts directories and where each came from")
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

func runPlanReady(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("plan ready", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printPlanUsage)
	if code != -1 {
		return code
	}
	if len(pos) != 1 || (*format != "text" && *format != "json") {
		paintUsage(streams.Err, printPlanUsage)
		return ExitUsage
	}
	doc, err := plan.Read(pos[0])
	if err != nil {
		return failRuntime(streams, "plan ready", err)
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
		return writeJSONExit(streams, rows)
	}
	fmt.Fprintf(streams.Out, "%s: %d of %d tasks ready\n", doc.ID, len(rows), len(doc.Tasks))
	for _, r := range rows {
		fmt.Fprintln(streams.Out, truncate80(fmt.Sprintf("  %-12s %s", r.ID, r.Title), 80))
	}
	return ExitOK
}

func runPlanLint(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("plan lint", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	plansDir := fs.String("plans-dir", "", "plans directory override")
	root := fs.String("root", "", "checkout root (default: the current checkout)")
	verbose := fs.Bool("verbose", false, "list every finding instead of a compact status summary")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printPlanUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "plan lint", pos, *format); code != -1 {
		return code
	}
	repoRoot, err := planRepoRoot(*root)
	if err != nil {
		return failRuntime(streams, "plan lint", err)
	}
	resolved := resolvePlanPaths(ctx, repoRoot, *plansDir)
	findings, err := analyze.CheckPlans(repoRoot, resolved.Plans)
	if err != nil {
		return failRuntime(streams, "plan lint", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, nonNilSlice(findings))
	}
	printPlanLintText(streams.Out, resolved.Plans, findings, *verbose)
	return ExitOK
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
		fmt.Fprintln(w, truncate80(line, 80))
	}
	if !verbose && (med > 0 || low > 0) {
		fmt.Fprintln(w, "  (pass --verbose to list medium/low findings)")
	}
}

// resolvePlanPaths reads the vault env when a vault opens; a missing vault leaves flag, env and default sources.
func resolvePlanPaths(ctx context.Context, repoRoot, flagPlans string) paths.PlansPaths {
	var vaultEnv map[string]string
	if store, err := openVaultStore(ctx, ""); err == nil {
		vaultEnv, _ = store.AllEnv()
		_ = store.Close()
	}
	return paths.ResolvePlans(repoRoot, flagPlans, "", vaultEnv)
}

func runPlanPaths(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("plan paths", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	plansDir := fs.String("plans-dir", "", "plans directory override")
	root := fs.String("root", "", "checkout root (default: the current checkout)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printPlanUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "plan paths", pos, *format); code != -1 {
		return code
	}
	repoRoot, err := planRepoRoot(*root)
	if err != nil {
		return failRuntime(streams, "plan paths", err)
	}
	resolved := resolvePlanPaths(ctx, repoRoot, *plansDir)
	if *format == "json" {
		return writeJSONExit(streams, resolved)
	}
	fmt.Fprintf(streams.Out, "plans:  %s (%s)\n", resolved.Plans, resolved.PlansSource)
	fmt.Fprintf(streams.Out, "drafts: %s (%s)\n", resolved.Drafts, resolved.DraftsSource)
	return ExitOK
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

func runPlanTick(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("plan tick", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sha := fs.String("sha", "", "commit that completed the task (marks it done)")
	strike := fs.String("strike", "", "why the task is canceled")
	noArchive := fs.Bool("no-archive", false, "keep the plan in place even if all tasks are ticked")
	pos, code := parseFlags(fs, args, streams, printPlanUsage)
	if code != -1 {
		return code
	}
	if len(pos) != 2 || (*sha != "" && *strike != "") {
		paintUsage(streams.Err, printPlanUsage)
		return ExitUsage
	}
	if err := plan.Tick(pos[0], pos[1], *sha, *strike); err != nil {
		return failRuntime(streams, "plan tick", err)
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
			return failRuntime(streams, "plan tick", err)
		} else if archived {
			fmt.Fprintf(streams.Out, "archived -> %s\n", dest)
		}
	}
	return ExitOK
}

func runPlanArchive(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("plan archive", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	plansDir := fs.String("plans-dir", "", "plans directory override")
	root := fs.String("root", "", "checkout root (default: the current checkout)")
	dryRun := fs.Bool("dry-run", false, "report completed plans without moving them")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printPlanUsage)
	if code != -1 {
		return code
	}
	if len(pos) > 1 || (*format != "text" && *format != "json") {
		paintUsage(streams.Err, printPlanUsage)
		return ExitUsage
	}
	entries, err := archivePlanTargets(ctx, pos, *root, *plansDir, *dryRun)
	if err != nil {
		return failRuntime(streams, "plan archive", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, nonNilSlice(entries))
	}
	verb := "archived"
	if *dryRun {
		verb = "would archive"
	}
	fmt.Fprintf(streams.Out, "%s %d completed plan(s)\n", verb, len(entries))
	for _, e := range entries {
		fmt.Fprintf(streams.Out, "  %s -> %s (%d done)\n", e.From, e.To, e.Done)
	}
	return ExitOK
}

func archivePlanTargets(ctx context.Context, pos []string, root, plansDir string, dryRun bool) ([]plan.ArchiveEntry, error) {
	if len(pos) == 1 {
		raw, err := os.ReadFile(pos[0])
		if err != nil {
			return nil, err
		}
		done, complete := plan.IsCompletelyTicked(raw)
		if !complete {
			return nil, nil
		}
		dest := pos[0]
		if !dryRun {
			dest, err = plan.ArchiveFile(pos[0])
			if err != nil {
				return nil, err
			}
		}
		return []plan.ArchiveEntry{{From: pos[0], To: dest, Done: done, Archived: !dryRun}}, nil
	}
	repoRoot, err := planRepoRoot(root)
	if err != nil {
		return nil, err
	}
	resolved := resolvePlanPaths(ctx, repoRoot, plansDir)
	return plan.ArchiveCompleted(resolved.Plans, dryRun)
}
