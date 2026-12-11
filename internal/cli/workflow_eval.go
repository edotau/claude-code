package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dbsqlx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
	"github.com/edotau/claude-code/internal/workflow/review"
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
	if len(pos) != 1 || !review.ValidEvalFormat(*format) || (*compare != "last" && *compare != "none") {
		fmt.Fprintln(streams.Err, "usage: claude-code workflow eval <skill|all> [--mode replay|live|all] [--compare last|none] [--format tree|text|json|md]")
		return verb.ExitUsage
	}
	docs, err := review.ResolveEvalDocs(pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "workflow eval", err)
	}
	eng, stepExec, closeEval := newWorkflowEvalEngine(ctx, gb, *workdir)
	defer closeEval()
	outputs, allPassed, err := review.ExecuteEvalDocs(ctx, eng, stepExec, docs, *mode, *compare, *save)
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
	sharedMem, closeMem := openWorkflowMemory(ctx, "")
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

func writeEvalOutputs(streams verb.IO, format string, outputs []review.EvalRunOutput, verbose bool) int {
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
			review.FormatEvalMarkdown(streams.Out, o.Report, o.Diff)
		}
		return verb.ExitOK
	default:
		review.RenderEvalTrees(streams.Out, outputs, verbose)
		return verb.ExitOK
	}
}

// openWorkflowMemory opens the read-only memory bank or dbsqlx backend with session working memory.
func openWorkflowMemory(ctx context.Context, sessionID string) (memo.Store, func()) {
	if provider := strings.TrimSpace(os.Getenv("CLAUDE_MEMORY_PROVIDER")); provider != "" && provider != string(dbsqlx.ProviderSQLite) {
		cfg := dbsqlx.BackendConfig{
			Provider:   dbsqlx.ProviderKind(provider),
			Connection: strings.TrimSpace(os.Getenv("CLAUDE_MEMORY_CONNECTION")),
			ReadOnly:   true,
			Embedding: dbsqlx.EmbeddingConfig{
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
