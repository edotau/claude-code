package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/edotau/claude-code/internal/ops/docsweep"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

func runDocSweepScan(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("clean --doc-sweep --dry-run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	subtreeFlag := fs.String("subtree", "", "comma-separated subtree directories, files, or packages")
	diffRef := fs.String("diff", "", "git diff range to seed subtree targets (e.g. main..HEAD)")
	depth := fs.Int("depth", 1, "codegraph impact traversal depth (0 = seed subtree only)")
	workdir := fs.String("workdir", "", "repository root directory")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "[subtree...]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "clean --doc-sweep --dry-run", nil, *format); code != -1 {
		return code
	}
	subtrees := mergeSubtreeArgs(*subtreeFlag, pos)
	scope, err := docsweep.BuildScope(ctx, gb, docsweep.ScopeIn{
		Root: *workdir, Subtree: subtrees, Diff: *diffRef, Depth: depth, DryRun: true,
	})
	if err != nil {
		return verb.FailRuntime(streams, "clean --doc-sweep --dry-run", err)
	}
	checkRep := analyze.CommentScanReport{
		Passed: true, DirtyFiles: []string{}, Violations: []analyze.CommentSpan{}, Spans: []analyze.CommentSpan{},
	}
	if len(scope.DirtyFiles) > 0 {
		checkRep, err = analyze.CheckComments(ctx, analyze.CommentScanOptions{Root: scope.Root, Paths: scope.DirtyFiles})
		if err != nil {
			return verb.FailRuntime(streams, "clean --doc-sweep --dry-run", err)
		}
	}
	return writeDocSweepScan(streams, *format, scope, checkRep)
}

func writeDocSweepScan(streams verb.IO, format string, scope docsweep.ScopeOut, rep analyze.CommentScanReport) int {
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"scope": scope, "check": rep})
	}
	fmt.Fprintf(streams.Out, "doc-sweep scan: %d touched, %d dirty, %d clean, %d violations\n",
		len(scope.TouchedFiles), len(scope.DirtyFiles), scope.CleanSkipped, scope.ViolationCount)
	limit := min(len(rep.Violations), 40)
	for _, v := range rep.Violations[:limit] {
		fmt.Fprintf(streams.Out, "  %s:%d  %-20s %-36s %s\n", v.File, v.StartLine, v.Violation, v.Symbol, v.Text)
	}
	if len(rep.Violations) > limit {
		fmt.Fprintf(streams.Out, "  ... (%d more violations)\n", len(rep.Violations)-limit)
	}
	return verb.ExitOK
}

func runDocSweepWorkflow(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("clean --doc-sweep", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts workflow.RunOpts
	subtreeFlag := fs.String("subtree", "", "comma-separated subtree directories, files, or packages")
	diffRef := fs.String("diff", "", "git diff range to seed subtree targets (e.g. main..HEAD)")
	depth := fs.Int("depth", 1, "codegraph impact traversal depth (0 = seed subtree only)")
	maxLanes := fs.Int("max-lanes", 4, "maximum concurrent subagent lanes")
	tag := fs.String("tag", "DOC_SWEEP", "custom [TAG] added to retained memory report entries")
	slug := fs.String("slug", "", "optional slug for collector lane and report filename")
	target := fs.String("target", "", "target branch for collector lane and optional landing")
	dryRun := fs.Bool("dry-run", false, "scan and expand graph without creating lanes or editing files")
	land := fs.Bool("land", false, "fast-forward verified collector lane onto target branch")
	evalSkills := fs.String("eval-skills", "codegraph,problem-solving", "scenario eval suite(s) for regression validation")
	fs.StringVar(&opts.Format, "format", "tree", "output format (text|tree|json|stream)")
	fs.StringVar(&opts.Workdir, "workdir", "", "working directory (default: repo root)")
	fs.StringVar(&opts.PoolProfile, "pool-profile", "", "agent pool profile name")
	fs.StringVar(&opts.AgentType, "agent-type", "", "default roster agent type for worker stages")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "[subtree...]"))
	if code != -1 {
		return code
	}
	if opts.Format != "text" && opts.Format != "tree" && opts.Format != "json" && opts.Format != "stream" {
		fmt.Fprintf(streams.Err, "claude-code clean --doc-sweep: unsupported --format %q\n", opts.Format)
		return verb.ExitUsage
	}
	doc, err := loadWorkflowProgram("doc-sweep")
	if err != nil {
		return verb.FailRuntime(streams, "doc-sweep", err)
	}
	subtrees := mergeSubtreeArgs(*subtreeFlag, pos)
	vars := workflow.Vars{
		"subtree": strings.Join(subtrees, ","), "diff": *diffRef, "depth": *depth,
		"max_lanes": *maxLanes, "tag": *tag, "slug": *slug, "target_branch": *target,
		"dry_run": *dryRun, "land": *land, "eval_skills": *evalSkills,
	}
	return executeWorkflowDoc(ctx, gb, doc, vars, opts, streams)
}

func mergeSubtreeArgs(flagVal string, pos []string) []string {
	var out []string
	for part := range strings.SplitSeq(flagVal, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	for _, p := range pos {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
