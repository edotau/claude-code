package cli

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/review/diff"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/verb"
)

func runWorkflowEval(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("workflow eval", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	mode := fs.String("mode", "replay", "scenario mode (replay|live|all)")
	compare := fs.String("compare", "last", "compare against baseline (last|none)")
	save := fs.Bool("save", true, "persist eval metrics under <StateDir>/evals/<skill>/")
	verbose := fs.Bool("verbose", false, "expand passing scenario stage trees")
	workdir := fs.String("workdir", "", "working directory (default: repo root)")
	format := fs.String("format", "tree", "output format (tree|text|json|md)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<skill|all>"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || !diff.ValidEvalFormat(*format) || (*compare != "last" && *compare != "none") {
		fmt.Fprintln(streams.Err, "usage: claude-code workflow eval <skill|all> [--mode replay|live|all] [--compare last|none] [--format tree|text|json|md]")
		return verb.ExitUsage
	}
	docs, err := diff.ResolveEvalDocs(pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "workflow eval", err)
	}
	eng, stepExec, closeEval := newWorkflowEvalEngine(ctx, gb, *workdir)
	defer closeEval()
	outputs, allPassed, err := diff.ExecuteEvalDocs(ctx, eng, stepExec, docs, *mode, *compare, *save)
	if err != nil {
		return verb.FailRuntime(streams, "workflow eval", err)
	}
	if code := writeEvalOutputs(streams, *format, outputs, *verbose); code != verb.ExitOK {
		return code
	}
	if !allPassed {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func newWorkflowEvalEngine(ctx context.Context, gb GraphBackend, workdir string) (*workflow.Engine, workflow.Executor, func()) {
	workdir = workflow.ResolveWorkdir(workdir)
	sharedMem, closeMem := workflow.OpenMemory(ctx, "")
	stepExec := &cliStepExecutor{}
	eng := &workflow.Engine{
		Base:        subagents.LaunchSpec{Workdir: workdir, Owner: agents.HostSession()},
		Concurrency: 5,
		Memory:      sharedMem,
		Tools:       sharedToolRegistry(),
		Resolve:     cliRouteResolver,
		Builtins:    defaultWorkflowBuiltins(gb).Handlers(),
		Load:        func(_ context.Context, name string) (*skilldoc.Doc, error) { return workflow.LoadDoc(name) },
	}
	return eng, stepExec, func() { stepExec.Close(); closeMem() }
}

func writeEvalOutputs(streams verb.IO, format string, outputs []diff.EvalRunOutput, verbose bool) int {
	switch format {
	case "json":
		if len(outputs) == 1 {
			return verb.WriteJSONExit(streams, outputs[0])
		}
		return verb.WriteJSONExit(streams, outputs)
	case "md":
		for i, o := range outputs {
			if i > 0 {
				fmt.Fprintln(streams.Out)
			}
			diff.FormatEvalMarkdown(streams.Out, o.Report, o.Diff)
		}
		return verb.ExitOK
	default:
		diff.RenderEvalTrees(streams.Out, outputs, verbose)
		return verb.ExitOK
	}
}
