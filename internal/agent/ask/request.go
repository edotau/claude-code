package ask

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/pipeline"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
)

// Brief is a decoded task brief: its inline prompt and execution contract.
type Brief struct {
	Prompt string
	Task   Task
}

// Request is one typed dispatch input: a pipeline, a brief, a direct task, or raw argv.
type Request struct {
	Verb     string
	Args     []string
	Brief    *Brief
	Pipeline *pipeline.Pipeline
	Overlay  agentconfig.Overlay
	Prompt   string
	Workdir  string
	Format   string
	DryRun   bool
}

// DispatchCmd is `agents dispatch [flags] <file.json | - | -- task>`.
func DispatchCmd(args []string) int {
	fs, f := verbFlagSet("dispatch")
	pos, code, done := parseAskArgs(fs, args)
	if done {
		return code
	}
	if _, term := walkArgs(args, nil); term >= 0 && term+1 < len(args) {
		if len(pos) != len(args)-term-1 {
			return verbFail("dispatch", helptext.ExitUsage, "cannot combine a positional file or stdin with a task after --")
		}
		return Dispatch(context.Background(), Request{Verb: "dispatch", Args: args}, os.Stdout)
	}
	if len(pos) > 1 {
		return verbFail("dispatch", helptext.ExitUsage, "takes one typed JSON file or \"-\" for stdin; put a plain task after --")
	}
	if len(pos) == 0 || pos[0] == "-" {
		return Dispatch(context.Background(), Request{Verb: "dispatch", Args: args}, os.Stdout)
	}
	req, err := DecodeFile(pos[0])
	if err != nil {
		if _, ok := errors.AsType[*agent.UsageError](err); ok || errors.Is(err, os.ErrNotExist) {
			return verbFail("dispatch", helptext.ExitUsage, "%v", err)
		}
		return verbFail("dispatch", helptext.ExitRuntime, "%v", err)
	}
	req.Verb = "dispatch"
	if req.Pipeline != nil {
		if bad := nonPipelineFlag(fs); bad != "" {
			return verbFail("dispatch", helptext.ExitUsage, "pipeline files only accept --dry-run, not --%s", bad)
		}
		req.DryRun = f.dryRun
		return Dispatch(context.Background(), req, os.Stdout)
	}
	req.Args = flagOnlyArgs(fs, args)
	return Dispatch(context.Background(), req, os.Stdout)
}

// nonPipelineFlag returns the first explicit flag name on fs other than dry-run, or "".
func nonPipelineFlag(fs *flag.FlagSet) string {
	bad := ""
	fs.Visit(func(fl *flag.Flag) {
		if bad == "" && fl.Name != "dry-run" {
			bad = fl.Name
		}
	})
	return bad
}

// flagOnlyArgs returns args with positional words and any trailing "--" section removed.
func flagOnlyArgs(fs *flag.FlagSet, args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return out
		}
		if len(a) < 2 || a[0] != '-' {
			continue
		}
		name, _, hasVal := splitFlagToken(a)
		out = append(out, a)
		if takesValue(fs.Lookup(name)) && !hasVal && i+1 < len(args) {
			i++
			out = append(out, args[i])
		}
	}
	return out
}

func splitFlagToken(a string) (name, val string, hasVal bool) {
	return strings.Cut(strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-"), "=")
}

// Dispatch runs one typed request (pipeline, brief, direct task, or raw argv) and returns its exit code.
func Dispatch(ctx context.Context, req Request, out io.Writer) int {
	if out == nil {
		out = os.Stdout
	}
	ctx, carried := takeCarryVerify(ctx) // before anything snapshots the env or spawns, so no descendant inherits it
	if req.Pipeline != nil {
		return runPipeline(ctx, *req.Pipeline, req.DryRun, out)
	}
	return runAsk(ctx, req, carried, out)
}

// runPipeline validates and runs a typed pipeline request, or prints its route plan under dry.
func runPipeline(ctx context.Context, p pipeline.Pipeline, dry bool, out io.Writer) int {
	if err := p.Validate(); err != nil {
		return verbFail("dispatch", helptext.ExitUsage, "%v", err)
	}
	in, err := pipelineScope(ctx, p)
	if err != nil { // a pipeline naming a lane or base must never run in another checkout or on a floating range
		return verbFail("dispatch", helptext.ExitUsage, "%v", err)
	}
	if dry {
		return pipelinePlan(p, out)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, runErr := pipeline.Runner{Skill: in.skillAsk}.Run(ctx, p)
	if err := helptext.WriteJSON(out, res); err != nil {
		return verbFail("dispatch", helptext.ExitRuntime, "%v", err)
	}
	if runErr != nil {
		return verbFail("dispatch", helptext.ExitRuntime, "%v", runErr)
	}
	if res.Status != pipeline.StatusPassed {
		return 1
	}
	return 0
}

// hasOverlay reports whether req carries a non-zero typed overlay.
func (req Request) hasOverlay() bool {
	return !req.Overlay.Empty() || req.Overlay.Routed()
}

// hasTypedOverlay reports an overlay typed via --overlay or Request.Overlay.
func (r *askRun) hasTypedOverlay() bool {
	return r.f.overlay != "" || r.hasReqOv
}

// reqParser holds transient flag-parse state for parseRequest.
type reqParser struct {
	req  Request
	verb string
	out  io.Writer
	fs   *flag.FlagSet
	f    *askFlags
	args []string
	pos  []string
}

// parseRequest resolves req into parsed flags, argv and positional prompt words; raw argv takes the same path.
func parseRequest(req Request, out io.Writer) (*flag.FlagSet, *askFlags, []string, []string, int, bool) {
	verb := cmp.Or(req.Verb, "ask")
	fs, f := verbFlagSet(verb)
	pos, code, done := parseAskArgs(fs, req.Args)
	f.cli = typedFlags(fs)
	p := reqParser{req: req, verb: verb, out: out, fs: fs, f: f, args: req.Args, pos: pos}
	if !done && req.Format != "" && p.f.waves == "" { // runWaves refuses a typed format under the argv format
		p.f.format = req.Format
		p.f.cli = appendTyped(p.f.cli, "format")
	}
	if !done {
		code, done = p.applyBrief()
	}
	if !done && p.f.waves != "" && p.f.action == "" { // an action's own refusal names --waves
		return p.fs, p.f, req.Args, p.pos, p.runWaves(), true
	}
	if done {
		return p.fs, p.f, p.args, p.pos, code, true
	}
	if code, done = p.applyPrompt(); done {
		return p.fs, p.f, p.args, p.pos, code, true
	}
	p.applyOverrides()
	return p.fs, p.f, p.args, p.pos, 0, false
}

// fail prints err under the request's verb and returns code.
func (p *reqParser) fail(err error, code int) int {
	return failVerbTo(p.verb, p.out, p.f.format, p.f.conf.name, err, code)
}

// applyBrief expands either a typed Brief or --brief onto a fresh FlagSet.
func (p *reqParser) applyBrief() (int, bool) {
	if p.req.Brief == nil && p.f.brief == "" {
		return 0, false
	}
	if p.req.Brief != nil && p.f.brief != "" {
		return p.fail(errors.New("--brief cannot be combined with a brief file"), 2), true
	}
	var merged []string
	var err error
	if p.req.Brief != nil {
		b := *p.req.Brief
		if b.Task.Action != "" {
			merged, err = p.args, takeAction(p.f, b.Task, b.Prompt, p.pos)
		} else {
			merged, err = withPrompt(p.f, p.args, p.args, p.pos, b.Prompt, b.Task)
		}
	} else {
		merged, err = withBrief(p.f, p.args, p.pos)
	}
	if err != nil {
		p.fs, p.pos = nil, nil
		return p.fail(err, 2), true
	}
	return p.reparseBrief(merged)
}

// reparseBrief re-parses merged argv on a fresh FlagSet, preserving brief metadata and typed CLI flags.
func (p *reqParser) reparseBrief(merged []string) (int, bool) {
	fs, nf := verbFlagSet(p.verb)
	pos, code, done := parseAskArgs(fs, merged)
	nf.brief, nf.verify, nf.contract, nf.cli = p.f.brief, p.f.verify, p.f.contract, p.f.cli
	nf.action, nf.actionOwn = p.f.action, p.f.actionOwn
	p.fs, p.f, p.args, p.pos = fs, nf, merged, pos
	return code, done
}

// runWaves runs --waves with DryRun as --dry-run argv; refuses typed Brief, Prompt, Workdir, Format or Overlay.
func (p *reqParser) runWaves() int {
	switch {
	case p.req.Brief != nil:
		return p.fail(errors.New("--waves cannot take a brief file: the plan names each leaf's task"), 2)
	case p.req.Prompt != "":
		return p.fail(errors.New("--waves cannot take a typed prompt: the plan names each leaf's task"), 2)
	case p.req.Workdir != "":
		return p.fail(errors.New("--waves cannot take a typed workdir: each leaf runs in its own lane"), 2)
	case p.req.Format != "":
		return p.fail(errors.New("--waves cannot take a typed format: pass --format in the argv"), 2)
	case p.req.hasOverlay():
		return p.fail(errors.New("--waves cannot take a typed overlay: pass --overlay in the argv"), 2)
	}
	p.applyOverrides()
	raw := p.req.Args
	if p.req.DryRun {
		raw = withDryRunArg(p.req.Args)
	}
	return runWaves(p.verb, p.out, p.f, raw)
}

// withDryRunArg returns args with any prior dry-run flag removed and --dry-run prepended before "--".
func withDryRunArg(args []string) []string {
	fs, _ := askFlagSet()
	out := make([]string, 0, len(args)+1)
	out = append(out, "--dry-run")
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...)
		}
		if len(a) < 2 || a[0] != '-' {
			out = append(out, a)
			continue
		}
		name, _, hasVal := splitFlagToken(a)
		if name == "dry-run" {
			continue
		}
		out = append(out, a)
		if takesValue(fs.Lookup(name)) && !hasVal && i+1 < len(args) {
			i++
			out = append(out, args[i])
		}
	}
	return out
}

// applyOverrides layers typed Request flags over parsed flags and records them as typed in f.cli.
func (p *reqParser) applyOverrides() {
	if p.req.DryRun {
		p.f.dryRun = true
		p.f.cli = appendTyped(p.f.cli, "dry-run")
	}
	if p.req.Workdir != "" && p.f.workdir == "" {
		p.f.workdir = p.req.Workdir
		p.f.cli = appendTyped(p.f.cli, "workdir")
	}
	if p.req.Format != "" {
		p.f.format = p.req.Format
		p.f.cli = appendTyped(p.f.cli, "format")
	}
}

// appendTyped adds name to typed flag names once.
func appendTyped(cli []string, name string) []string {
	if slices.Contains(cli, name) {
		return cli
	}
	return append(cli, name)
}

// applyPrompt installs a typed Prompt (bypassing bare-agent-word refusal) or checks bare positional words.
func (p *reqParser) applyPrompt() (int, bool) {
	if p.req.Prompt != "" {
		if len(p.pos) > 0 {
			p.pos = nil
			return p.fail(errors.New("prompt cannot be combined with positional task words"), 2), true
		}
		p.pos = []string{p.req.Prompt}
		return 0, false
	}
	if err := refuseAgentWord(p.fs, p.args, p.pos); err != nil {
		p.pos = nil
		return p.fail(err, 2), true
	}
	return 0, false
}

// loadRequestOverlays loads stored/--overlay layers and derives any typed Request.Overlay into the merged document.
func (r *askRun) loadRequestOverlays(busy string) (merged, typed, inherited agentconfig.Overlay, err error) {
	if !r.hasReqOv {
		return LoadOverlays(r.ctx, r.f.overlay, busy)
	}
	base, flagTyped, inherited, err := LoadOverlays(r.ctx, r.f.overlay, busy)
	if err != nil {
		return merged, typed, inherited, err
	}
	reqOv := localHost(r.reqOv)
	if r.f.overlay == "" {
		merged, err = base.Derive(settleTools(reqOv), agentconfig.HopAppend)
		if err != nil {
			return merged, reqOv, inherited, fmt.Errorf("overlay: %w", err)
		}
		merged.Schema = cmp.Or(merged.Schema, reqOv.Schema)
		return localHost(merged), reqOv, inherited, nil
	}
	// Request overlay sits under CLI --overlay so explicit CLI flags/overlays win.
	mid, err := inherited.Derive(settleTools(reqOv), agentconfig.HopAppend)
	if err != nil {
		return merged, typed, inherited, fmt.Errorf("overlay: %w", err)
	}
	merged, err = mid.Derive(settleTools(flagTyped), agentconfig.HopAppend)
	if err != nil {
		return merged, typed, inherited, fmt.Errorf("overlay: %w", err)
	}
	typed, err = reqOv.Derive(settleTools(flagTyped), agentconfig.HopAppend)
	if err != nil {
		return merged, typed, inherited, fmt.Errorf("overlay: %w", err)
	}
	typed.Schema = cmp.Or(typed.Schema, reqOv.Schema, flagTyped.Schema)
	merged.Schema = cmp.Or(merged.Schema, reqOv.Schema, flagTyped.Schema)
	return localHost(merged), localHost(typed), inherited, nil
}
