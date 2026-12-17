package cli

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/ops/docsweep"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

type docSweepFlags struct {
	dryRun     bool
	subtree    string
	diffRef    string
	depth      int
	maxLanes   int
	tag        string
	slug       string
	target     string
	land       bool
	evalSkills string
	opts       workflow.RunOpts
	pos        []string
}

func defaultDocSweepFlags() docSweepFlags {
	return docSweepFlags{
		depth: 1, maxLanes: 4, tag: "DOC_SWEEP", evalSkills: "codegraph,problem-solving",
	}
}

func bindDocSweepFlags(fs *flag.FlagSet, f *docSweepFlags) {
	fs.StringVar(&f.subtree, "subtree", f.subtree, "comma-separated subtree targets for --doc-sweep")
	fs.StringVar(&f.diffRef, "diff", f.diffRef, "git diff range for --doc-sweep (e.g. main..HEAD)")
	fs.IntVar(&f.depth, "depth", f.depth, "codegraph impact depth for --doc-sweep")
	fs.IntVar(&f.maxLanes, "max-lanes", f.maxLanes, "max graph-split parts per wave for --doc-sweep; each runs as a worker in the one lane")
	fs.StringVar(&f.tag, "tag", f.tag, "custom [TAG] label for --doc-sweep memory reports")
	fs.StringVar(&f.slug, "slug", f.slug, "optional collector slug for --doc-sweep")
	fs.StringVar(&f.target, "target", f.target, "target branch for --doc-sweep")
	fs.BoolVar(&f.land, "land", f.land, "fast-forward verified --doc-sweep collector onto target")
	fs.StringVar(&f.evalSkills, "eval-skills", f.evalSkills, "scenario eval suites for --doc-sweep")
	fs.StringVar(&f.opts.Workdir, "workdir", f.opts.Workdir, "working directory for --doc-sweep")
	fs.StringVar(&f.opts.PoolProfile, "pool-profile", f.opts.PoolProfile, "agent pool profile for --doc-sweep")
	fs.StringVar(&f.opts.AgentType, "agent-type", f.opts.AgentType, "default worker agent type for --doc-sweep")
}

func runDocSweep(ctx context.Context, gb GraphBackend, f docSweepFlags, streams verb.IO) int {
	if f.dryRun {
		return runDocSweepScan(ctx, gb, f, streams)
	}
	return runDocSweepWorkflow(ctx, gb, f, streams)
}

func runDocSweepScan(ctx context.Context, gb GraphBackend, f docSweepFlags, streams verb.IO) int {
	if code := verb.CheckTextJSON(streams, "clean --doc-sweep --dry-run", nil, f.opts.Format); code != -1 {
		return code
	}
	subtrees := mergeSubtreeArgs(f.subtree, f.pos)
	depth := f.depth
	scope, err := docsweep.BuildScope(ctx, gb, docsweep.ScopeIn{
		Root: f.opts.Workdir, Subtree: subtrees, Diff: f.diffRef, Depth: &depth, DryRun: true,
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
	return writeDocSweepScan(streams, f.opts.Format, scope, checkRep)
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

func runDocSweepWorkflow(ctx context.Context, gb GraphBackend, f docSweepFlags, streams verb.IO) int {
	if f.opts.Format != "text" && f.opts.Format != "tree" && f.opts.Format != "json" && f.opts.Format != "stream" {
		fmt.Fprintf(streams.Err, "claude-code clean --doc-sweep: unsupported --format %q\n", f.opts.Format)
		return verb.ExitUsage
	}
	doc, err := loadWorkflowProgram("doc-sweep")
	if err != nil {
		return verb.FailRuntime(streams, "clean --doc-sweep", err)
	}
	subtrees := mergeSubtreeArgs(f.subtree, f.pos)
	vars := workflow.Vars{
		"subtree": strings.Join(subtrees, ","), "diff": f.diffRef, "depth": f.depth,
		"max_lanes": f.maxLanes, "tag": f.tag, "slug": f.slug, "target_branch": f.target,
		"dry_run": false, "land": f.land, "eval_skills": f.evalSkills,
	}
	return executeWorkflowDoc(ctx, gb, doc, vars, f.opts, streams)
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
