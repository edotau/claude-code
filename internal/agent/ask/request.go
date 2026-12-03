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

// DispatchCmd is `agents dispatch [flags] <file.json | ->`.
func DispatchCmd(args []string) int {
	fs, f := verbFlagSet("dispatch")
	pos, code, done := parseAskArgs(fs, args)
	if done {
		return code
	}
	if len(pos) > 1 {
		return helptext.FailUsage("agents dispatch: takes one typed JSON file or \"-\" for stdin, got %d arguments", len(pos))
	}
	if len(pos) == 0 || pos[0] == "-" {
		return Dispatch(context.Background(), Request{Verb: "dispatch", Args: args}, os.Stdout)
	}
	req, err := DecodeFile(pos[0])
	if err != nil {
		if _, ok := errors.AsType[*agent.UsageError](err); ok || errors.Is(err, os.ErrNotExist) {
			return helptext.FailUsage("agents dispatch: %v", err)
		}
		return helptext.Fail("agents dispatch: %v", err)
	}
	req.Verb = "dispatch"
	if req.Pipeline != nil {
		if bad := nonPipelineFlag(fs); bad != "" {
			return helptext.FailUsage("agents dispatch: pipeline files only accept --dry-run, not --%s", bad)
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
		return helptext.FailUsage("agents dispatch: %v", err)
	}
	in, err := pipelineScope(ctx, p)
	if err != nil { // a pipeline naming a lane or base must never run in another checkout or on a floating range
		return helptext.FailUsage("agents dispatch: %v", err)
	}
	if dry {
		return pipelinePlan(p, out)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, runErr := pipeline.Runner{Skill: in.skillAsk}.Run(ctx, p)
	if err := helptext.WriteJSON(out, res); err != nil {
		return helptext.Fail("agents dispatch: %v", err)
	}
	if runErr != nil {
		return helptext.Fail("agents dispatch: %v", runErr)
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

// parseRequest resolves req into parsed flags, argv and positional prompt words; raw argv takes the same path.
func parseRequest(req Request, out io.Writer) (*flag.FlagSet, *askFlags, []string, []string, int, bool) {
	verb := cmp.Or(req.Verb, "ask")
	fs, f := verbFlagSet(verb)
	pos, code, done := parseAskArgs(fs, req.Args)
	f.cli = typedFlags(fs)
	if !done && req.Format != "" {
		f.format = req.Format
		f.cli = appendTyped(f.cli, "format")
	}
	args := req.Args
	if !done {
		fs, f, args, pos, code, done = applyRequestBrief(verb, fs, f, args, pos, req.Brief, out)
	}
	if !done && f.waves != "" && f.action == "" { // an action's own refusal names --waves
		return fs, f, req.Args, pos, runRequestWaves(f, req, out), true
	}
	if done {
		return fs, f, args, pos, code, true
	}
	pos, code, done = applyRequestPrompt(fs, f, args, pos, req.Prompt, out)
	if done {
		return fs, f, args, pos, code, true
	}
	applyRequestOverrides(f, req)
	return fs, f, args, pos, 0, false
}

// runRequestWaves runs --waves with DryRun as --dry-run argv; refuses typed Brief, Prompt, Workdir, Format or Overlay.
func runRequestWaves(f *askFlags, req Request, out io.Writer) int {
	switch {
	case req.Brief != nil:
		return failAskTo(out, f.format, f.conf.name, errors.New("--waves cannot take a brief file: the plan names each leaf's task"), 2)
	case req.Prompt != "":
		return failAskTo(out, f.format, f.conf.name, errors.New("--waves cannot take a typed prompt: the plan names each leaf's task"), 2)
	case req.Workdir != "":
		return failAskTo(out, f.format, f.conf.name, errors.New("--waves cannot take a typed workdir: each leaf runs in its own lane"), 2)
	case req.Format != "":
		return failAskTo(out, f.format, f.conf.name, errors.New("--waves cannot take a typed format: pass --format in the argv"), 2)
	case req.hasOverlay():
		return failAskTo(out, f.format, f.conf.name, errors.New("--waves cannot take a typed overlay: pass --overlay in the argv"), 2)
	}
	applyRequestOverrides(f, req)
	raw := req.Args
	if req.DryRun {
		raw = withDryRunArg(req.Args)
	}
	return runWaves(f, raw)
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

// applyRequestOverrides layers typed Request flags over parsed flags and records them as typed in f.cli.
func applyRequestOverrides(f *askFlags, req Request) {
	if req.DryRun {
		f.dryRun = true
		f.cli = appendTyped(f.cli, "dry-run")
	}
	if req.Workdir != "" && f.workdir == "" {
		f.workdir = req.Workdir
		f.cli = appendTyped(f.cli, "workdir")
	}
	if req.Format != "" {
		f.format = req.Format
		f.cli = appendTyped(f.cli, "format")
	}
}

// appendTyped adds name to typed flag names once.
func appendTyped(cli []string, name string) []string {
	if slices.Contains(cli, name) {
		return cli
	}
	return append(cli, name)
}

// applyRequestBrief expands either a typed Brief or --brief onto the parsed flags.
func applyRequestBrief(verb string, fs *flag.FlagSet, f *askFlags, args, pos []string, brief *Brief, out io.Writer) (*flag.FlagSet, *askFlags, []string, []string, int, bool) {
	if brief == nil {
		if f.brief != "" {
			return reparseBrief(f, args, pos)
		}
		return fs, f, args, pos, 0, false
	}
	if f.brief != "" {
		return fs, f, args, nil, failAskTo(out, f.format, f.conf.name, errors.New("--brief cannot be combined with a brief file"), 2), true
	}
	return reparseTypedBrief(verb, f, args, pos, *brief, out)
}

// reparseTypedBrief expands an already decoded Brief onto a fresh FlagSet without re-reading disk or stdin.
func reparseTypedBrief(verb string, f *askFlags, args, pos []string, b Brief, out io.Writer) (*flag.FlagSet, *askFlags, []string, []string, int, bool) {
	var merged []string
	var err error
	if b.Task.Action != "" {
		merged, err = args, takeAction(f, b.Task, b.Prompt, pos)
	} else {
		merged, err = withPrompt(f, args, args, pos, b.Prompt, b.Task)
	}
	if err != nil {
		return nil, f, args, nil, failAskTo(out, f.format, f.conf.name, err, 2), true
	}
	fs, nf := verbFlagSet(verb)
	pos, code, done := parseAskArgs(fs, merged)
	nf.verify, nf.contract, nf.cli = f.verify, f.contract, f.cli
	nf.action, nf.actionOwn = f.action, f.actionOwn
	return fs, nf, merged, pos, code, done
}

// applyRequestPrompt installs a typed Prompt (bypassing bare-agent-word refusal) or checks bare positional words.
func applyRequestPrompt(fs *flag.FlagSet, f *askFlags, args, pos []string, prompt string, out io.Writer) ([]string, int, bool) {
	if prompt != "" {
		if len(pos) > 0 {
			return nil, failAskTo(out, f.format, f.conf.name, errors.New("prompt cannot be combined with positional task words"), 2), true
		}
		return []string{prompt}, 0, false
	}
	if err := refuseAgentWord(fs, args, pos); err != nil {
		return nil, failAskTo(out, f.format, f.conf.name, err, 2), true
	}
	return pos, 0, false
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
