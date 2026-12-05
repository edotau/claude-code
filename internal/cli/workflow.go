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
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/bank/providers"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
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

var workflowValueFlags = []string{
	"format", "var", "workdir", "concurrency", "mode", "compare", "max-iter", "until",
	"timeout", "buffer-size", "flush-interval", "session", "parallel-policy",
}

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
	items := listAllWorkflowBuiltins(gb)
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
	tools := sharedToolRegistry()
	rep := workflowInspectReport{Name: doc.Name, Dir: doc.Dir, Stages: make([]workflowStageInspect, 0, len(doc.Stages))}
	for _, st := range doc.Stages {
		_, inTools := tools.Spec(st.Use)
		registered := st.Kind != skilldoc.StageBuiltin || builtins[st.Use] != nil || inTools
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
	workdir        string
	concurrency    int
	maxIter        int
	until          string
	format         string
	timeout        time.Duration
	textOnly       bool
	autoMemory     bool
	bufferSize     int
	flushInterval  time.Duration
	session        string
	parallelPolicy string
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
	fs.DurationVar(&opts.timeout, "timeout", 0, "wall-clock timeout for workflow execution")
	fs.BoolVar(&opts.textOnly, "text-only", false, "omit verbose payloads and tool events in --format stream")
	fs.BoolVar(&opts.autoMemory, "auto-memory", false, "persist stage outputs to working memory automatically")
	fs.IntVar(&opts.bufferSize, "buffer-size", 64, "stream event channel buffer size")
	fs.DurationVar(&opts.flushInterval, "flush-interval", 0, "coalesce text deltas within interval in --format stream")
	fs.StringVar(&opts.session, "session", "", "optional persistent working-memory session ID")
	fs.StringVar(&opts.parallelPolicy, "parallel-policy", "all", "parallel failure policy (all|fail_fast|best_effort)")
	var rawVars multiStringFlag
	fs.Var(&rawVars, "var", "input variable as key=value (repeatable; JSON literals parsed)")
	pos, code := parseFlags(fs, args, streams, printWorkflowUsage)
	if code != -1 {
		return code
	}
	if code := validateWorkflowRunArgs(pos, &opts, streams); code != -1 {
		return code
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

func validateWorkflowRunArgs(pos []string, opts *workflowRunOpts, streams IO) int {
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "Usage: claude-code workflow run <skill|path> [--var k=v]... [--max-iter N] [--until EXPR] [--format text|tree|json|stream]")
		return ExitUsage
	}
	if opts.format != "text" && opts.format != "tree" && opts.format != "json" && opts.format != "stream" {
		fmt.Fprintf(streams.Err, "claude-code workflow run: unsupported --format %q (want text|tree|json|stream)\n", opts.format)
		return ExitUsage
	}
	switch workflow.ParallelPolicy(opts.parallelPolicy) {
	case "", workflow.ParallelAllMustPass, workflow.ParallelFailFast, workflow.ParallelBestEffort:
	default:
		fmt.Fprintf(streams.Err, "claude-code workflow run: unsupported --parallel-policy %q (want all|fail_fast|best_effort)\n", opts.parallelPolicy)
		return ExitUsage
	}
	if strings.TrimSpace(opts.until) != "" && opts.maxIter <= 1 {
		opts.maxIter = 3
	}
	return -1
}

func executeWorkflowDoc(
	ctx context.Context, gb GraphBackend, doc *skilldoc.Doc, vars workflow.Vars,
	opts workflowRunOpts, streams IO,
) int {
	workdir := resolveWorkflowWorkdir(opts.workdir)
	sharedMem, closeMem := openWorkflowMemory(ctx, opts.session)
	defer closeMem()
	tools, closeMCP := mountWorkflowMCPTools(ctx, doc, workdir, sharedToolRegistry())
	defer closeMCP()
	stepExec := &cliStepExecutor{}
	defer stepExec.Close()
	if strings.TrimSpace(opts.session) != "" {
		ctx = workflow.WithSession(ctx, opts.session)
	}
	eng := &workflow.Engine{
		Base:           subagents.LaunchSpec{Workdir: workdir},
		Concurrency:    opts.concurrency,
		ParallelPolicy: workflow.ParallelPolicy(opts.parallelPolicy),
		Timeout:        opts.timeout,
		AutoMemory:     opts.autoMemory,
		Memory:         sharedMem,
		Tools:          tools,
		Resolve:        cliRouteResolver,
		Builtins:       defaultWorkflowBuiltins(gb).Handlers(),
		Load:           func(_ context.Context, name string) (*skilldoc.Doc, error) { return loadWorkflowDoc(name) },
	}
	if opts.maxIter > 1 {
		return executeWorkflowLoop(ctx, eng, doc, vars, stepExec, opts, streams)
	}
	if opts.format == "stream" {
		return streamWorkflowRun(ctx, eng, doc, vars, stepExec, opts, streams)
	}
	rep, err := eng.Run(ctx, doc, vars, stepExec)
	return renderSingleWorkflowExit(rep, err, opts.format, streams)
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
	reg, closeReg, err := newDriverRegistry()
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
		spec.Trace.Dispatch = newDispatchID(spec.Route.Agent, time.Now())
	}
	if len(spec.Env) == 0 {
		spec.Env = append(os.Environ(), dispatchIDEnv+"="+string(spec.Trace.Dispatch))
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
	res, err := dispatchexec.New(dispatchDir(), reg, sink).WithPrepare(prepareDispatchHop).Run(
		ctx, spec, []route.Resolved{spec.Route},
	)
	return res.Completion, err
}

func cliRouteResolver(ctx context.Context, overlay route.Overlay) (route.Resolved, error) {
	agent := string(overlay.Agent)
	if agent == "" {
		agent = string(route.AgentClaude)
	}
	rf := resolveFlags{
		provider: string(overlay.Provider),
		profile:  string(overlay.Profile),
		model:    string(overlay.Model),
		runner:   string(overlay.Runner),
		tier:     string(overlay.Tier),
		effort:   string(overlay.Effort),
		pool:     string(overlay.Pool),
		fallback: string(overlay.Fallback),
		direct:   overlay.Direct,
		task:     "workflow stage",
	}
	in, err := loadPickInput(ctx, agent, withProfileProvider(ctx, rf))
	if err != nil {
		return route.Resolved{}, err
	}
	plan, err := pick.Plan(in)
	if err != nil || len(plan.Hops) == 0 {
		return route.Resolved{}, fmt.Errorf("no route: %s", firstNonEmpty(plan.Reason, "no hop"))
	}
	return plan.Hops[0].Route, nil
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

func openWorkflowMemory(ctx context.Context, sessionID string) (memo.Store, func()) {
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
		if backend, err := providers.Open(ctx, cfg); err == nil {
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

func buildWorkflowStreamOpts(opts workflowRunOpts) []workflow.StreamOption {
	var out []workflow.StreamOption
	if opts.bufferSize > 0 {
		out = append(out, workflow.WithBufferSize(opts.bufferSize))
	}
	if opts.flushInterval > 0 {
		out = append(out, workflow.WithFlushInterval(opts.flushInterval))
	}
	if opts.textOnly {
		out = append(out, workflow.WithTextOnly())
	}
	if opts.timeout > 0 {
		out = append(out, workflow.WithStreamTimeout(opts.timeout))
	}
	return out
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
	exec workflow.Executor, opts workflowRunOpts, streams IO,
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
	combined := workflow.CombineConditions(conds...)
	if opts.format == "stream" {
		return streamWorkflowLoop(ctx, eng, doc, vars, exec, opts, combined, streams)
	}
	loopRep, err := eng.RunLoop(ctx, doc, vars, exec, opts.maxIter, combined)
	return renderLoopWorkflowExit(doc.Name, loopRep, err, opts, streams)
}

func streamWorkflowLoop(
	ctx context.Context, eng *workflow.Engine, doc *skilldoc.Doc, vars workflow.Vars,
	exec workflow.Executor, opts workflowRunOpts, cond workflow.LoopCondition, streams IO,
) int {
	stream := eng.RunLoopStream(ctx, doc, vars, exec, opts.maxIter, cond, buildWorkflowStreamOpts(opts)...)
	enc := json.NewEncoder(streams.Out)
	for ev := range stream.Chunks() {
		_ = enc.Encode(ev)
	}
	rep, err := stream.Wait()
	if err != nil {
		return failRuntime(streams, "workflow run", err)
	}
	if rep.Last.Status != status.WorkPassed {
		return ExitRuntime
	}
	return ExitOK
}

func renderLoopWorkflowExit(
	name string, loopRep workflow.LoopReport, err error, opts workflowRunOpts, streams IO,
) int {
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
			name, loopRep.Iterations, opts.maxIter, loopRep.Converged, loopRep.StopReason)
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

func streamWorkflowRun(
	ctx context.Context, eng *workflow.Engine, doc *skilldoc.Doc, vars workflow.Vars,
	exec workflow.Executor, opts workflowRunOpts, streams IO,
) int {
	stream := eng.RunStream(ctx, doc, vars, exec, buildWorkflowStreamOpts(opts)...)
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
