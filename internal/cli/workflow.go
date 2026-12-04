package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// NewWorkflowVerb returns the top-level "workflow" verb for running typed skill workflows and listing builtins.
func NewWorkflowVerb(gb GraphBackend) Verb {
	if gb == nil {
		gb = defaultGraphBackend()
	}
	return Verb{
		Name:    "workflow",
		Summary: "run typed skill workflows, stream stages, and list registered builtins",
		Run: func(ctx context.Context, args []string, streams IO) int {
			return runWorkflow(ctx, gb, args, streams)
		},
	}
}

var workflowValueFlags = []string{"format", "var", "workdir", "concurrency", "mode", "compare", "max-iter", "until"}

func runWorkflow(ctx context.Context, gb GraphBackend, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "workflow",
		valueFlags: workflowValueFlags,
		subs: map[string]subVerbHandler{
			"builtins": func(ctx context.Context, a []string, s IO) int { return runWorkflowBuiltins(gb, a, s) },
			"inspect":  func(ctx context.Context, a []string, s IO) int { return runWorkflowInspect(gb, a, s) },
			"run":      func(ctx context.Context, a []string, s IO) int { return runWorkflowRun(ctx, gb, a, s) },
			"eval":     func(ctx context.Context, a []string, s IO) int { return runWorkflowEval(ctx, gb, a, s) },
		},
		usage: printWorkflowUsage,
	})
}

func printWorkflowUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code workflow <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  builtins [--format text|json]                 list registered typed workflow builtins")
	fmt.Fprintln(w, "  inspect <skill|path> [--format text|json]     parse a workflow skill and check builtin bindings")
	fmt.Fprintln(w, "  run <skill|path> [--var k=v]... [--max-iter N] [--until EXPR] [--format text|tree|json|stream]")
	fmt.Fprintln(w, "                                                execute a typed skill workflow (loop until converged when --max-iter > 1)")
	fmt.Fprintln(w, "  eval <skill|all> [--mode replay|live|all] [--compare last|none] [--format tree|text|json|md]")
	fmt.Fprintln(w, "                                                run scenarios.yaml evals and compare metrics against baseline")
}

func runWorkflowBuiltins(gb GraphBackend, args []string, streams IO) int {
	fs := flag.NewFlagSet("workflow builtins", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printWorkflowUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "workflow builtins", pos, *format); code != -1 {
		return code
	}
	items := defaultWorkflowBuiltins(gb).List()
	if *format == "json" {
		return writeJSONExit(streams, items)
	}
	for _, it := range items {
		fmt.Fprintf(streams.Out, "%-18s %s\n", it.Name, it.Summary)
	}
	return ExitOK
}

type workflowInspectReport struct {
	Name    string                 `json:"name"`
	Dir     string                 `json:"dir,omitempty"`
	Stages  []workflowStageInspect `json:"stages"`
	Missing []string               `json:"missing_builtins,omitempty"`
}

type workflowStageInspect struct {
	Key        string   `json:"key"`
	Kind       string   `json:"kind"`
	Use        string   `json:"use,omitempty"`
	Needs      []string `json:"needs,omitempty"`
	Registered bool     `json:"registered"`
}

func runWorkflowInspect(gb GraphBackend, args []string, streams IO) int {
	fs := flag.NewFlagSet("workflow inspect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printWorkflowUsage)
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "Usage: claude-code workflow inspect <skill|path> [--format text|json]")
		return ExitUsage
	}
	if code := checkTextJSON(streams, "workflow inspect", nil, *format); code != -1 {
		return code
	}
	doc, err := loadWorkflowDoc(pos[0])
	if err != nil {
		return failRuntime(streams, "workflow inspect", err)
	}
	rep := inspectWorkflowDoc(doc, defaultWorkflowBuiltins(gb).Handlers())
	if *format == "json" {
		return writeJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "%s (%d stages)\n", rep.Name, len(rep.Stages))
	for _, st := range rep.Stages {
		mark := ""
		if st.Kind == string(skilldoc.StageBuiltin) {
			if st.Registered {
				mark = " [ok]"
			} else {
				mark = " [missing]"
			}
		}
		fmt.Fprintf(streams.Out, "  %-16s %-8s %s%s\n", st.Key, st.Kind, st.Use, mark)
	}
	return ExitOK
}

func inspectWorkflowDoc(doc *skilldoc.Doc, builtins map[string]workflow.Handler) workflowInspectReport {
	rep := workflowInspectReport{Name: doc.Name, Dir: doc.Dir, Stages: make([]workflowStageInspect, 0, len(doc.Stages))}
	for _, st := range doc.Stages {
		registered := st.Kind != skilldoc.StageBuiltin || builtins[st.Use] != nil
		if !registered {
			rep.Missing = append(rep.Missing, st.Use)
		}
		rep.Stages = append(rep.Stages, workflowStageInspect{
			Key: st.Key, Kind: string(st.Kind), Use: st.Use, Needs: st.Needs, Registered: registered,
		})
	}
	return rep
}

type workflowRunOpts struct {
	workdir     string
	concurrency int
	maxIter     int
	until       string
	format      string
}

func runWorkflowRun(ctx context.Context, gb GraphBackend, args []string, streams IO) int {
	fs := flag.NewFlagSet("workflow run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts workflowRunOpts
	fs.StringVar(&opts.format, "format", "text", "output format (text|tree|json|stream)")
	fs.StringVar(&opts.workdir, "workdir", "", "working directory (default: repo root or cwd)")
	fs.IntVar(&opts.concurrency, "concurrency", 5, "max concurrent stages")
	fs.IntVar(&opts.maxIter, "max-iter", 1, "max loop iterations (>1 loops until converged, --until, or no progress)")
	fs.StringVar(&opts.until, "until", "", "exit-loop condition (e.g. 'review.verdict == \"SHIP\"')")
	var rawVars multiStringFlag
	fs.Var(&rawVars, "var", "input variable as key=value (repeatable; JSON literals parsed)")
	pos, code := parseFlags(fs, args, streams, printWorkflowUsage)
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "Usage: claude-code workflow run <skill|path> [--var k=v]... [--max-iter N] [--until EXPR] [--format text|tree|json|stream]")
		return ExitUsage
	}
	if opts.format != "text" && opts.format != "tree" && opts.format != "json" && opts.format != "stream" {
		fmt.Fprintf(streams.Err, "claude-code workflow run: unsupported --format %q (want text|tree|json|stream)\n", opts.format)
		return ExitUsage
	}
	if strings.TrimSpace(opts.until) != "" && opts.maxIter <= 1 {
		opts.maxIter = 3
	}
	doc, err := loadWorkflowDoc(pos[0])
	if err != nil {
		return failRuntime(streams, "workflow run", err)
	}
	vars, err := parseWorkflowVars(rawVars)
	if err != nil {
		return failRuntime(streams, "workflow run", err)
	}
	return executeWorkflowDoc(ctx, gb, doc, vars, opts, streams)
}

func executeWorkflowDoc(
	ctx context.Context, gb GraphBackend, doc *skilldoc.Doc, vars workflow.Vars,
	opts workflowRunOpts, streams IO,
) int {
	workdir := resolveWorkflowWorkdir(opts.workdir)
	sharedMem, closeMem := openWorkflowMemory()
	defer closeMem()
	eng := &workflow.Engine{
		Base:        subagents.LaunchSpec{Workdir: workdir},
		Concurrency: opts.concurrency,
		Memory:      sharedMem,
		Builtins:    defaultWorkflowBuiltins(gb).Handlers(),
		Load:        func(_ context.Context, name string) (*skilldoc.Doc, error) { return loadWorkflowDoc(name) },
	}
	if opts.maxIter > 1 {
		return executeWorkflowLoop(ctx, eng, doc, vars, opts, streams)
	}
	if opts.format == "stream" {
		return streamWorkflowRun(ctx, eng, doc, vars, streams)
	}
	rep, err := eng.Run(ctx, doc, vars, nil)
	return renderSingleWorkflowExit(rep, err, opts.format, streams)
}

func resolveWorkflowWorkdir(workdir string) string {
	if strings.TrimSpace(workdir) != "" {
		return workdir
	}
	if repo, err := paths.RepoRoot(""); err == nil {
		return repo
	}
	cwd, _ := os.Getwd()
	return cwd
}

func openWorkflowMemory() (memo.Store, func()) {
	if memDir, dbPath := bank.DefaultPaths(); dbPath != "" {
		if store, err := bank.OpenReadOnly(memDir, dbPath); err == nil {
			return store, func() { _ = store.Close() }
		}
	}
	return nil, func() {}
}

func renderSingleWorkflowExit(rep workflow.RunReport, err error, format string, streams IO) int {
	switch format {
	case "json":
		if code := writeJSONExit(streams, rep); code != ExitOK {
			return code
		}
	case "tree":
		renderWorkflowTree(streams.Out, rep)
	default:
		printWorkflowReport(streams.Out, rep)
	}
	if err != nil {
		return failRuntime(streams, "workflow run", err)
	}
	if rep.Status != status.WorkPassed {
		return ExitRuntime
	}
	return ExitOK
}

func executeWorkflowLoop(
	ctx context.Context, eng *workflow.Engine, doc *skilldoc.Doc, vars workflow.Vars,
	opts workflowRunOpts, streams IO,
) int {
	var conds []workflow.LoopCondition
	if strings.TrimSpace(opts.until) != "" {
		u, err := workflow.UntilWhen(opts.until)
		if err != nil {
			return failRuntime(streams, "workflow run", err)
		}
		conds = append(conds, u)
	}
	conds = append(conds, workflow.StopOnSamePatch())
	loopRep, err := eng.RunLoop(ctx, doc, vars, nil, opts.maxIter, workflow.CombineConditions(conds...))
	switch opts.format {
	case "json":
		if code := writeJSONExit(streams, loopRep); code != ExitOK {
			return code
		}
	case "tree":
		renderWorkflowTree(streams.Out, loopRep.Last)
		fmt.Fprintf(streams.Out, "loop: %d/%d iterations  converged=%t  reason=%s\n",
			loopRep.Iterations, opts.maxIter, loopRep.Converged, loopRep.StopReason)
	default:
		fmt.Fprintf(streams.Out, "workflow loop %s: %d/%d iterations (converged=%t, reason=%s)\n",
			doc.Name, loopRep.Iterations, opts.maxIter, loopRep.Converged, loopRep.StopReason)
		printWorkflowReport(streams.Out, loopRep.Last)
	}
	if err != nil {
		return failRuntime(streams, "workflow run", err)
	}
	if loopRep.Last.Status != status.WorkPassed {
		return ExitRuntime
	}
	return ExitOK
}

func streamWorkflowRun(ctx context.Context, eng *workflow.Engine, doc *skilldoc.Doc, vars workflow.Vars, streams IO) int {
	stream := eng.RunStream(ctx, doc, vars, nil)
	enc := json.NewEncoder(streams.Out)
	for ev := range stream.Chunks() {
		_ = enc.Encode(ev)
	}
	rep, err := stream.Wait()
	if err != nil {
		return failRuntime(streams, "workflow run", err)
	}
	if rep.Status != status.WorkPassed {
		return ExitRuntime
	}
	return ExitOK
}

func printWorkflowReport(w io.Writer, rep workflow.RunReport) {
	fmt.Fprintf(w, "workflow %s: %s (%d stages)\n", rep.Name, rep.Status, len(rep.Stages))
	for _, st := range rep.Stages {
		detail := ""
		if st.Error != "" {
			detail = " — " + st.Error
		}
		fmt.Fprintf(w, "  %-16s %s%s\n", st.Key, st.Status, detail)
	}
}

func loadWorkflowDoc(target string) (*skilldoc.Doc, error) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return nil, fmt.Errorf("workflow target is required")
	}
	if info, err := os.Stat(trimmed); err == nil {
		if info.IsDir() {
			return skilldoc.ParseDir(trimmed)
		}
		raw, readErr := os.ReadFile(trimmed)
		if readErr != nil {
			return nil, readErr
		}
		doc := skilldoc.Parse(strings.TrimSuffix(filepath.Base(trimmed), filepath.Ext(trimmed)), raw)
		doc.Dir = filepath.Dir(trimmed)
		return doc, nil
	}
	skillDir := filepath.Join(paths.ConfigDir(), "skills", trimmed)
	if info, err := os.Stat(skillDir); err == nil && info.IsDir() {
		return skilldoc.ParseDir(skillDir)
	}
	return nil, fmt.Errorf("workflow skill or path %q not found", target)
}

func parseWorkflowVars(items []string) (workflow.Vars, error) {
	vars := workflow.Vars{}
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --var %q (want key=value)", item)
		}
		vars[k] = decodeVarValue(v)
	}
	return vars, nil
}

func decodeVarValue(raw string) any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "true") {
		return true
	}
	if strings.EqualFold(trimmed, "false") {
		return false
	}
	if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return n
	}
	if strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{") {
		var parsed any
		if json.Unmarshal([]byte(trimmed), &parsed) == nil {
			return parsed
		}
	}
	return raw
}
