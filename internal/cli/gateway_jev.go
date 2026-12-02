package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/routing/jev"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// jevOpts are `gateway jev`'s flag values.
type jevOpts struct {
	status, train, attach, stop, options, worker bool // worker: hidden re-exec of --train --bg
	iterate                                      bool
	rounds                                       int
	bg, fg, fresh                                bool
	labels, tasks, trainer, out, serve, service  string
	labelsSet, tasksSet, roundsSet               bool
	format                                       *string
	posArgs                                      []string // --iterate MODEL TEACHERS
	extra                                        []string
}

func jevFlags() (*flag.FlagSet, *jevOpts) {
	fs := helptext.NewFlagSet("gateway jev", helptext.Page{
		Usage: "claude-code gateway jev [flags] [-- trainer options]\n" +
			"claude-code gateway jev --iterate [--rounds N] [MODEL [TEACHERS]] [--...]",
		About: "Operate the Open-Jev classifier: its training job and the server's state. No flag = --status.\n" +
			"The job's files live in <out>/job; --trainer and --out are remembered after first use.\n" +
			"Options after -- go to the trainer and are kept across restarts of that job; with --iterate, to iterate.sh once.",
	})
	o := &jevOpts{}
	fs.BoolVar(&o.status, "status", false, "Jev server up/down, the job's state, passes, labels, options, latest log lines")
	fs.BoolVar(&o.train, "train", false, "start or continue a job detached, then watch it; Ctrl-C only detaches")
	fs.BoolVar(&o.bg, "bg", false, "with --train: detached without watching")
	fs.BoolVar(&o.fg, "fg", false, "with --train: run inside this terminal; Ctrl-C stops the job")
	fs.BoolVar(&o.fresh, "fresh", false, "with --train: forget the previous job and start over")
	fs.StringVar(&o.labels, "labels", "", "with --train on a new job: the jury label directory")
	fs.StringVar(&o.tasks, "tasks", "", "with --train on a new job: run this one pass instead of tier,agent then tier")
	fs.BoolVar(&o.iterate, "iterate", false, "loop harvest, gold, judge, train; MODEL (default jev) TEACHERS (argon,astra)")
	fs.IntVar(&o.rounds, "rounds", 3, "with --iterate: rounds to run")
	fs.BoolVar(&o.attach, "attach", false, "follow the running job's output until it ends; Ctrl-C detaches")
	fs.BoolVar(&o.stop, "stop", false, "stop the job's worker and trainer processes; --train continues it")
	fs.BoolVar(&o.options, "options", false, "print the trainer's own option list")
	fs.StringVar(&o.trainer, "trainer", "", "directory holding run-finetune-jev.sh (remembered after first use)")
	fs.Var((*jevServeFlag)(&o.serve), "serve", "serve this checkpoint (path, kept pass name or \"latest\"); bare: the JEV_SERVE setting")
	fs.StringVar(&o.service, "service", "", "the server's login item file (remembered after first use)")
	fs.StringVar(&o.out, "out", "", "output directory for checkpoints and reports (remembered after first use)")
	o.format = helptext.FormatFlagWithUsage(fs, "output: text|json (json: --status only)")
	return fs, o
}

// jevSplitArgs separates the flags from the trainer options after the first "--".
func jevSplitArgs(args []string) (flags, extra []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

// check rejects stray args and flag combinations; ok is false when code is the exit status.
func (o *jevOpts) check() (code int, ok bool) {
	actions := 0
	for _, b := range []bool{o.status, o.train, o.iterate, o.attach, o.stop, o.options, o.serve != ""} {
		if b {
			actions++
		}
	}
	if msg := o.iterateCombo(len(o.posArgs)); msg != "" {
		return helptext.FailUsage("gateway jev: %s", msg), false
	}
	if len(o.posArgs) > 0 && !o.iterate {
		return helptext.FailUsage("gateway jev: unexpected argument %q (trainer options go after --)", o.posArgs[0]), false
	}
	if msg := o.combo(actions); msg != "" {
		return helptext.FailUsage("gateway jev: %s", msg), false
	}
	return 0, true
}

// trainFlags reports any flag that only --train takes.
func (o *jevOpts) trainFlags() bool {
	return o.bg || o.fg || o.fresh || o.labelsSet || o.tasksSet || (len(o.extra) > 0 && !o.iterate)
}

// iterateCombo names a bad use of --iterate's arguments or --rounds, else "".
func (o *jevOpts) iterateCombo(narg int) string {
	switch {
	case o.iterate && narg > 2:
		return "--iterate takes at most MODEL and TEACHERS"
	case o.roundsSet && !o.iterate:
		return "--rounds needs --iterate"
	case o.rounds < 1:
		return "--rounds must be at least 1"
	}
	return ""
}

// combo names the first bad flag combination, else "".
func (o *jevOpts) combo(actions int) string {
	only := o.trainFlags()
	switch {
	case o.worker && (actions > 0 || only):
		return "--worker is reserved for detached launches"
	case actions > 1:
		return "at most one of --status, --train, --iterate, --attach, --stop, --options, --serve"
	case !o.train && only:
		return "--bg, --fg, --fresh, --labels, --tasks and -- options need --train"
	case o.bg && o.fg:
		return "--bg and --fg are two ways to start; pick one"
	case *o.format == helptext.JSON && actions > 0 && !o.status:
		return "--format json applies to --status only"
	}
	return ""
}

// jevPositionals collects the non-flag args, parsing the flags between them, so MODEL TEACHERS --rounds 5 works.
func jevPositionals(fs *flag.FlagSet) ([]string, error) {
	var pos []string
	for fs.NArg() > 0 {
		pos = append(pos, fs.Arg(0))
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return nil, err
		}
	}
	return pos, nil
}

// cmdGatewayJev is `gateway jev`: at most one action flag, no flag = --status; stray args are errors.
func cmdGatewayJev(args []string) int {
	flags, extra := jevSplitArgs(args)
	fs, o := jevFlags()
	if len(flags) > 0 && flags[0] == "--worker" { // the detached re-exec of --train --bg, not in --help
		flags, o.worker = flags[1:], true
	}
	if code, done := helptext.Parse(fs, flags); done {
		return code
	}
	o.extra = extra
	if err := o.readPositionals(fs); err != nil {
		return helptext.FailUsage("gateway jev: %v", err)
	}
	fs.Visit(func(f *flag.Flag) {
		o.labelsSet = o.labelsSet || f.Name == "labels"
		o.tasksSet = o.tasksSet || f.Name == "tasks"
		o.roundsSet = o.roundsSet || f.Name == "rounds"
	})
	if code, ok := o.check(); !ok {
		return code
	}
	j, err := jev.Resolve(o.trainer, o.out, o.service)
	if err != nil {
		return jevFail(err)
	}
	j.AutoServe = jevServeSetting()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return jevRun(ctx, j, o)
}

// jevServeEnv names the setting that makes a finished training job serve its checkpoint; process env beats vault env.
const jevServeEnv = "JEV_SERVE"

func jevServeSetting() string { return strings.ToLower(jevServeValue()) }

// jevServeValue is JEV_SERVE as written (paths keep their case): process env, then vault env.
func jevServeValue() string {
	return strings.TrimSpace(cmp.Or(os.Getenv(jevServeEnv), providers.CustomEnv()[jevServeEnv]))
}

// readPositionals collects the words between flags, then fills a bare --serve from them or the setting.
func (o *jevOpts) readPositionals(fs *flag.FlagSet) error {
	pos, err := jevPositionals(fs)
	if err == nil {
		o.posArgs, err = o.serveValue(pos)
	}
	return err
}

// serveValue fills a bare --serve from the next word, else the JEV_SERVE setting; it returns the words left.
func (o *jevOpts) serveValue(pos []string) ([]string, error) {
	if o.serve != jevServeBare {
		return pos, nil
	}
	if len(pos) > 0 {
		o.serve = pos[0]
		return pos[1:], nil
	}
	if o.serve = jevServeValue(); o.serve == "" {
		return nil, fmt.Errorf("--serve has no value and %s is unset (vault set env %s <name|path|latest>)", jevServeEnv, jevServeEnv)
	}
	return nil, nil
}

// jevServeBare is what a bare --serve sets; cmdGatewayJev replaces it with the next word or the JEV_SERVE setting.
const jevServeBare = "\x00bare"

// jevServeFlag lets --serve stand alone (a bool-style flag) while --serve=X and --serve X still name a checkpoint.
type jevServeFlag string

func (f *jevServeFlag) String() string { return string(*f) }

func (f *jevServeFlag) Set(v string) error {
	if v == "true" { // the flag package's value for a bare bool-style flag
		v = jevServeBare
	}
	*f = jevServeFlag(v)
	return nil
}

func (f *jevServeFlag) IsBoolFlag() bool { return true }

// jevRun runs the one action the flags name; none is --status.
func jevRun(ctx context.Context, j jev.Job, o *jevOpts) int {
	switch {
	case o.worker:
		return jevFail(j.Worker(ctx, os.Stdout))
	case o.train:
		return jevTrain(ctx, j, o)
	case o.iterate:
		pos := append(slices.Clip(o.posArgs), "", "") // check allows at most two
		return jevFail(j.Iterate(ctx, jev.IterateOpts{Model: pos[0], Teachers: pos[1], Rounds: o.rounds,
			Extra: o.extra}, os.Stdout))
	case o.attach:
		return jevFail(j.Attach(ctx, os.Stdout))
	case o.stop:
		return jevFail(j.Stop(os.Stdout))
	case o.options:
		return jevFail(j.Options(ctx, os.Stdout))
	case o.serve != "":
		return jevFail(j.Serve(ctx, o.serve, os.Stdout))
	}
	st := j.Status(ctx)
	if *o.format == helptext.JSON {
		return helptext.WriteJSONOrFail("gateway jev", st)
	}
	st.Text(os.Stdout)
	return 0
}

// jevTrain starts or continues the job detached and then watches it; --bg skips the watch, --fg runs it here.
func jevTrain(ctx context.Context, j jev.Job, o *jevOpts) int {
	err := j.Start(ctx, jev.StartOpts{Fresh: o.fresh, Background: !o.fg, Labels: o.labels,
		Tasks: o.tasks, Extra: o.extra, LabelsSet: o.labelsSet, TasksSet: o.tasksSet}, os.Stdout)
	if err != nil || o.fg || o.bg || j.PID() == 0 { // PID 0: the job already ended, nothing to watch
		return jevFail(err)
	}
	return jevFail(j.Attach(ctx, os.Stdout))
}

// jevFail maps err to an exit status (0 for nil): usage 2, a failed trainer its own code, else 1.
func jevFail(err error) int {
	if err == nil {
		return 0
	}
	if _, ok := errors.AsType[*jev.UsageError](err); ok {
		return helptext.FailUsage("gateway jev: %v", err)
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode()
	}
	return helptext.Fail("gateway jev: %v", err)
}
