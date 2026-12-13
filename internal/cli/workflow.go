package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/eval"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

// NewWorkflowVerb returns the top-level "workflow" verb for running typed skill workflows and listing builtins.
func NewWorkflowVerb(gb GraphBackend) verb.Verb {
	if gb == nil {
		gb = defaultGraphBackend()
	}
	return verb.FromSpec("run typed skill workflows, stream stages, and list registered builtins",
		func() verb.Spec { return workflowSpec(gb) })
}

var workflowValueFlags = []string{
	"format", "var", "workdir", "agents-dir", "agent-type", "pool-profile", "concurrency", "max-depth", "mode",
	"compare", "max-iter", "until", "timeout", "buffer-size", "flush-interval", "session", "parallel-policy",
	"lifecycle",
}

func workflowSpec(gb GraphBackend) verb.Spec {
	return verb.Spec{
		Name:       "workflow",
		ValueFlags: workflowValueFlags,
		Commands: []verb.Command{
			{Name: "builtins", Group: "CATALOG", Summary: "list registered typed workflow builtins", Run: func(ctx context.Context, a []string, s verb.IO) int { return runWorkflowBuiltins(gb, a, s) }},
			{Name: "inspect", Group: "CATALOG", Summary: "check a workflow skill's builtins, or skills/lifecycle.yaml", Run: func(ctx context.Context, a []string, s verb.IO) int { return runWorkflowInspect(gb, a, s) }},
			{Name: "eval", Group: "RUN", Summary: "run scenarios.yaml evals and compare metrics against the baseline", Run: func(ctx context.Context, a []string, s verb.IO) int { return runWorkflowEval(ctx, gb, a, s) }},
			{Name: "run", Group: "RUN", Summary: "execute a typed skill workflow; --max-iter and --until override its loop", Run: func(ctx context.Context, a []string, s verb.IO) int { return runWorkflowRun(ctx, gb, a, s) }},
		},
	}
}

func runWorkflowBuiltins(gb GraphBackend, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("workflow builtins", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "workflow builtins", pos, *format); code != -1 {
		return code
	}
	items := listAllWorkflowBuiltins(gb)
	if *format == "json" {
		return verb.WriteJSONExit(streams, items)
	}
	for _, it := range items {
		fmt.Fprintf(streams.Out, "%-20s %-18s %s\n", it.Name, it.Source, it.Summary)
	}
	return verb.ExitOK
}

func runWorkflowInspect(gb GraphBackend, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("workflow inspect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	lifecycle := fs.String("lifecycle", "", "lifecycle file to print and check (no <skill|path>: skills/lifecycle.yaml)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "[<skill|path>]"))
	if code != -1 {
		return code
	}
	if len(pos) > 1 || (len(pos) == 1 && *lifecycle != "") {
		verb.PaintUsage(streams.Err, verb.SubUsage(fs, "[<skill|path>]"))
		return verb.ExitUsage
	}
	if code := verb.CheckTextJSON(streams, "workflow inspect", nil, *format); code != -1 {
		return code
	}
	if len(pos) == 0 {
		return runLifecycleInspect(gb, *lifecycle, *format, streams)
	}
	doc, err := workflow.LoadDoc(pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "workflow inspect", err)
	}
	rep := inspectWorkflowDoc(doc, defaultWorkflowBuiltins(gb).Handlers())
	rep.Notes = deadLoginNotes(context.Background(), doc)
	for _, f := range doc.Validate() {
		rep.Notes = append(rep.Notes, fmt.Sprintf("%s:%d %s %s %s", f.Path, f.Line, f.Rule, f.Level, f.Msg))
	}
	rep.Notes = append(rep.Notes, readOnlyNotes(context.Background(), doc)...)
	if *format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	workflow.WriteInspect(streams.Out, rep)
	return verb.ExitOK
}

func inspectWorkflowDoc(doc *skilldoc.Doc, builtins map[string]workflow.Handler) workflow.InspectReport {
	tools := sharedToolRegistry()
	rep := workflow.InspectReport{
		Schema: 1, Name: doc.Name, Dir: doc.Dir, Stages: make([]workflow.StageInspect, 0, len(doc.Stages)),
	}
	if !doc.Front.Schedule.IsZero() {
		sc := doc.Front.Schedule
		rep.Schedule = &sc
	}
	for _, st := range doc.Stages {
		_, inTools := tools.Spec(st.Use)
		registered := st.Kind != skilldoc.StageBuiltin || builtins[st.Use] != nil || inTools
		if !registered {
			rep.Missing = append(rep.Missing, st.Use)
		}
		rep.Stages = append(rep.Stages, workflow.StageInspect{
			Key: st.Key, Kind: string(st.Kind), Use: st.Use, Needs: st.Needs, Registered: registered,
		})
	}
	return rep
}

func runWorkflowRun(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("workflow run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts workflow.RunOpts
	fs.StringVar(&opts.Format, "format", "text", "output format (text|tree|json|stream)")
	fs.StringVar(&opts.Workdir, "workdir", "", "working directory (default: repo root or cwd)")
	fs.StringVar(&opts.AgentsDir, "agents-dir", "", "roster directory of <agent>.md definitions (default: <config>/agents)")
	fs.StringVar(&opts.AgentType, "agent-type", "", "default roster agent type for agent stages")
	fs.StringVar(&opts.PoolProfile, "pool-profile", "", "agent pool profile name (default: active agent_pools default)")
	fs.IntVar(&opts.Concurrency, "concurrency", 5, "max concurrent stages")
	fs.IntVar(&opts.MaxDepth, "max-depth", 0, "max nested workflow include depth (0 = 10)")
	fs.IntVar(&opts.MaxIter, "max-iter", 0, "override doc loop.max_iter (0 = use doc; 1 = force single pass)")
	fs.StringVar(&opts.Until, "until", "", "append exit-loop When condition (e.g. 'review.open_count == 0')")
	fs.DurationVar(&opts.Timeout, "timeout", 0, "wall-clock timeout for workflow execution")
	fs.BoolVar(&opts.TextOnly, "text-only", false, "omit verbose payloads and tool events in --format stream")
	fs.BoolVar(&opts.AutoMemory, "auto-memory", false, "persist stage outputs to working memory automatically")
	fs.IntVar(&opts.BufferSize, "buffer-size", 64, "stream event channel buffer size")
	fs.DurationVar(&opts.FlushInterval, "flush-interval", 0, "coalesce text deltas within interval in --format stream")
	fs.StringVar(&opts.Session, "session", "", "optional persistent working-memory session ID")
	fs.StringVar(&opts.ParallelPolicy, "parallel-policy", "", "parallel failure policy (all|fail_fast|best_effort); empty uses the doc")
	var rawVars verb.MultiStringFlag
	fs.Var(&rawVars, "var", "input variable as key=value (repeatable; JSON literals parsed)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, "<skill|path>"))
	if code != -1 {
		return code
	}
	if code := validateWorkflowRunArgs(pos, &opts, streams); code != -1 {
		return code
	}
	doc, err := workflow.LoadDoc(pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "workflow run", err)
	}
	vars, err := workflow.ParseVars(rawVars)
	if err != nil {
		return verb.FailRuntime(streams, "workflow run", err)
	}
	return executeWorkflowDoc(ctx, gb, doc, vars, opts, streams)
}

func validateWorkflowRunArgs(pos []string, opts *workflow.RunOpts, streams verb.IO) int {
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "usage: claude-code workflow run <skill|path> [--var k=v]... [--max-iter N] [--until EXPR] [--format text|tree|json|stream]")
		return verb.ExitUsage
	}
	if opts.Format != "text" && opts.Format != "tree" && opts.Format != "json" && opts.Format != "stream" {
		fmt.Fprintf(streams.Err, "claude-code workflow run: unsupported --format %q (want text|tree|json|stream)\n", opts.Format)
		return verb.ExitUsage
	}
	if opts.MaxDepth < 0 {
		fmt.Fprintf(streams.Err, "claude-code workflow run: invalid --max-depth %d (must be >= 0)\n", opts.MaxDepth)
		return verb.ExitUsage
	}
	switch workflow.ParallelPolicy(opts.ParallelPolicy) {
	case "", workflow.ParallelAllMustPass, workflow.ParallelFailFast, workflow.ParallelBestEffort:
	default:
		fmt.Fprintf(streams.Err, "claude-code workflow run: unsupported --parallel-policy %q (want all|fail_fast|best_effort)\n", opts.ParallelPolicy)
		return verb.ExitUsage
	}
	return -1
}

func executeWorkflowDoc(
	ctx context.Context, gb GraphBackend, doc *skilldoc.Doc, vars workflow.Vars,
	opts workflow.RunOpts, streams verb.IO,
) int {
	doc = workflow.ApplyLoopOverrides(doc, opts)
	workdir := workflow.ResolveWorkdir(opts.Workdir)
	agentsDir := strings.TrimSpace(opts.AgentsDir)
	if agentsDir == "" {
		agentsDir = filepath.Join(paths.ConfigDir(), "agents")
	}
	roster := workflow.LoadRosterDir(agentsDir)
	sharedMem, closeMem := eval.OpenMemory(ctx, opts.Session)
	defer closeMem()
	tools, closeMCP := mountWorkflowMCPTools(ctx, doc, workdir, roster, opts.AgentType, sharedToolRegistry())
	defer closeMCP()
	stepExec := &cliStepExecutor{}
	defer stepExec.Close()
	if strings.TrimSpace(opts.Session) != "" {
		ctx = workflow.WithSession(ctx, opts.Session)
	}
	pool, err := gateway.PoolTopologyFor(ctx, "", opts.PoolProfile)
	if err != nil {
		return verb.FailRuntime(streams, "workflow run", err)
	}
	eng := &workflow.Engine{
		Base:           subagents.LaunchSpec{Workdir: workdir, Owner: agents.HostSession(), AgentType: strings.TrimSpace(opts.AgentType)},
		Roster:         roster,
		AgentsDir:      agentsDir,
		Concurrency:    opts.Concurrency,
		MaxDepth:       opts.MaxDepth,
		Pool:           pool,
		ParallelPolicy: workflow.ParallelPolicy(opts.ParallelPolicy),
		Timeout:        opts.Timeout,
		AutoMemory:     opts.AutoMemory,
		Memory:         sharedMem,
		Tools:          tools,
		Resolve:        cliRouteResolver,
		Builtins:       defaultWorkflowBuiltins(gb).Handlers(),
		Load:           func(_ context.Context, name string) (*skilldoc.Doc, error) { return workflow.LoadDoc(name) },
	}
	if opts.Format == "stream" {
		return streamWorkflowRun(ctx, eng, doc, vars, stepExec, opts, streams)
	}
	rep, err := eng.Run(ctx, doc, vars, stepExec)
	return renderSingleWorkflowExit(rep, err, opts.Format, streams)
}

// cliStepExecutor lazily creates a driver registry on first agent stage and bridges live driver events.
type cliStepExecutor struct {
	mu       sync.Mutex
	reg      *drivers.Registry
	closeReg func()
}

func (e *cliStepExecutor) drivers() (*drivers.Registry, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reg != nil {
		return e.reg, nil
	}
	reg, closeReg, err := agents.NewDriverRegistry()
	if err != nil {
		return nil, err
	}
	e.reg, e.closeReg = reg, closeReg
	return reg, nil
}

func (e *cliStepExecutor) Close() {
	e.mu.Lock()
	fn := e.closeReg
	e.reg, e.closeReg = nil, nil
	e.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (e *cliStepExecutor) RunStep(ctx context.Context, spec subagents.LaunchSpec) (subagents.Completion, error) {
	return e.RunStepStream(ctx, spec, nil)
}

func (e *cliStepExecutor) RunStepStream(
	ctx context.Context, spec subagents.LaunchSpec, onMsg func(subagents.StreamMsg),
) (subagents.Completion, error) {
	reg, err := e.drivers()
	if err != nil {
		return subagents.Completion{}, err
	}
	if spec.Trace.Dispatch == "" {
		spec.Trace.Dispatch = agents.NewDispatchID(spec.Route.Agent, time.Now())
	}
	if len(spec.Env) == 0 {
		spec.Env, spec.Trace.Depth = agents.ChildEnv(spec.Trace.Dispatch)
		spec.Abilities = agents.CapDepth(ctx, spec.Abilities, spec.Trace.Depth, os.Stderr)
	}
	var sink dispatchexec.Sink
	var finished atomic.Bool
	defer finished.Store(true)
	if onMsg != nil {
		sink = func(env event.StreamEnvelope) {
			if !finished.Load() {
				onMsg(env.StreamMsg)
			}
		}
	}
	res, err := dispatchexec.New(agents.DispatchDir(), reg, sink).WithPrepare(gateway.PrepareDispatchHop).Run(
		ctx, spec, []route.Resolved{spec.Route},
	)
	return res.Completion, err
}

func cliRouteResolver(ctx context.Context, overlay route.Overlay) (route.Resolved, error) {
	agent := string(overlay.Agent)
	if agent == "" {
		agent = string(route.AgentClaude)
	}
	rf := gateway.ResolveFlags{
		Provider: string(overlay.Provider),
		Profile:  string(overlay.Profile),
		Model:    string(overlay.Model),
		Runner:   string(overlay.Runner),
		Tier:     string(overlay.Tier),
		Effort:   string(overlay.Effort),
		Pool:     string(overlay.Pool),
		Fallback: string(overlay.Fallback),
		Direct:   overlay.Direct,
		Task:     "workflow stage",
	}
	in, err := gateway.LoadPickInput(ctx, agent, gateway.WithProfileProvider(ctx, rf))
	if err != nil {
		return route.Resolved{}, err
	}
	plan, err := pick.Plan(in)
	if err != nil || len(plan.Hops) == 0 {
		reason := plan.Reason
		if reason == "" {
			reason = "no hop"
		}
		return route.Resolved{}, fmt.Errorf("no route: %s", reason)
	}
	return plan.Hops[0].Route, nil
}

func renderSingleWorkflowExit(rep workflow.RunReport, err error, format string, streams verb.IO) int {
	switch format {
	case "json":
		if code := verb.WriteJSONExit(streams, rep); code != verb.ExitOK {
			return code
		}
	case "tree":
		workflow.RenderTree(streams.Out, rep)
		if rep.Loop != nil {
			fmt.Fprintf(streams.Out, "loop: %d iterations exit=%s\n", rep.Loop.Iterations, rep.Loop.Exit)
		}
	default:
		workflow.PrintReport(streams.Out, rep)
		if rep.Loop != nil {
			fmt.Fprintf(streams.Out, "loop: %d iterations exit=%s\n", rep.Loop.Iterations, rep.Loop.Exit)
		}
	}
	if err != nil {
		return verb.FailRuntime(streams, "workflow run", err)
	}
	if rep.Status != status.WorkPassed {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func streamWorkflowRun(
	ctx context.Context, eng *workflow.Engine, doc *skilldoc.Doc, vars workflow.Vars,
	exec workflow.Executor, opts workflow.RunOpts, streams verb.IO,
) int {
	stream := eng.RunStream(ctx, doc, vars, exec, workflow.BuildStreamOpts(opts)...)
	enc := json.NewEncoder(streams.Out)
	for ev := range stream.Chunks() {
		_ = enc.Encode(ev)
	}
	rep, err := stream.Wait()
	if err != nil {
		return verb.FailRuntime(streams, "workflow run", err)
	}
	if rep.Status != status.WorkPassed {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

type lifecycleReport struct {
	Schema   int                `json:"schema"`
	Path     string             `json:"path"`
	Phases   []skilldoc.Phase   `json:"phases"`
	Findings []skilldoc.Finding `json:"findings"` // informational; inspect still exits 0
}

// runLifecycleInspect prints a lifecycle file as a phase table with its findings; findings keep exit 0.
func runLifecycleInspect(gb GraphBackend, path, format string, streams verb.IO) int {
	root := paths.RepoRootOrDir("")
	if path == "" {
		path = filepath.Join(root, "skills", "lifecycle.yaml")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return verb.FailRuntime(streams, "workflow inspect", err)
	}
	l, err := skilldoc.ParseLifecycle(raw)
	if err != nil {
		return verb.FailRuntime(streams, "workflow inspect", err)
	}
	app := DefaultApp(gb)
	rep := lifecycleReport{
		Schema: 1, Path: path, Phases: l.Phases, Findings: l.Validate(path, skilldoc.KnownWorkflow(root, app.hasVerbPath)),
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "%s (%d phases)\n", l.Name, len(l.Phases))
	fmt.Fprintf(streams.Out, "  %-12s %-32s %-26s %s\n", "KEY", "WORKFLOW", "CONSUMES", "PRODUCES")
	for _, p := range l.Phases {
		key := p.Key
		if p.Optional {
			key += "?"
		}
		fmt.Fprintf(streams.Out, "  %-12s %-32s %-26s %s\n", key, p.Workflow, kindList(p.Consumes), kindList(p.Produces))
	}
	fmt.Fprintf(streams.Out, "%d findings\n", len(rep.Findings))
	for _, f := range rep.Findings {
		fmt.Fprintf(streams.Out, "%s %s: %s\n", f.Level, f.Rule, f.Msg)
	}
	return verb.ExitOK
}

func kindList(kinds []string) string {
	if len(kinds) == 0 {
		return "-"
	}
	return strings.Join(kinds, ",")
}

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
	if len(pos) != 1 || !eval.ValidEvalFormat(*format) || (*compare != "last" && *compare != "none") {
		fmt.Fprintln(streams.Err, "usage: claude-code workflow eval <skill|all> [--mode replay|live|all] [--compare last|none] [--format tree|text|json|md]")
		return verb.ExitUsage
	}
	docs, err := eval.ResolveEvalDocs(pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "workflow eval", err)
	}
	stepExec := &cliStepExecutor{}
	defer stepExec.Close()
	eng, closeMem := eval.NewEngine(
		ctx, subagents.LaunchSpec{Workdir: *workdir, Owner: agents.HostSession()},
		sharedToolRegistry(), cliRouteResolver, defaultWorkflowBuiltins(gb).Handlers(),
	)
	defer closeMem()
	outputs, allPassed, err := eval.ExecuteEvalDocs(ctx, eng, stepExec, docs, *mode, *compare, *save)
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

func writeEvalOutputs(streams verb.IO, format string, outputs []eval.EvalRunOutput, verbose bool) int {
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
			eval.FormatEvalMarkdown(streams.Out, o.Report, o.Diff)
		}
		return verb.ExitOK
	default:
		eval.RenderEvalTrees(streams.Out, outputs, verbose)
		return verb.ExitOK
	}
}
