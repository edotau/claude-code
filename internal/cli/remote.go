package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

// NewRemoteVerb returns the top-level "remote" verb for tailnet machines reached over ssh.
func NewRemoteVerb() verb.Verb {
	return verb.Verb{
		Name:    "remote",
		Summary: "list, probe and run commands on tailnet machines over ssh",
		Run:     runRemote,
	}
}

var remoteValueFlags = []string{"format", "timeout"}

func runRemote(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, remoteSpec())
}

func remoteSpec() verb.Spec {
	return verb.Spec{
		Name:       "remote",
		ValueFlags: remoteValueFlags,
		Commands: []verb.Command{
			{Name: "devices", Group: "DEVICES", Summary: "serve status to paired devices; pair, approve and list them", Run: agents.RunRemoteDevices},
			{Name: "attach", Group: "RUN", Args: "<host> <session>", Summary: "attach this terminal to a remote tmux session", Run: runRemoteAttach},
			{Name: "desktop", Group: "RUN", Args: "[-- <cmd...>]", Summary: "over ssh on macOS: a shell or command with the desktop's unlocked keychain", Run: runRemoteDesktop},
			{Name: "harness", Group: "RUN", Args: "<host> -- <args>", Summary: "run the far side's claude-code with args", Run: runRemoteHarness},
			{Name: "run", Group: "RUN", Args: "<host> -- <cmd...>", Summary: "run a command on a machine", Run: runRemoteRun},
			{Name: "sync", Group: "RUN", Args: "[<host>...]", Summary: "inspect or fast-forward, install and check harness hosts across the tailnet", Run: runRemoteSync},
			{Name: "egress", Group: "TAILNET", Args: "<host>", Summary: "open a SOCKS5 tunnel out through a machine", Run: runRemoteEgress},
			{Name: "machines", Group: "TAILNET", Summary: "list this node and its tailnet peers", Run: runRemoteMachines},
			{Name: "probe", Group: "TAILNET", Args: "[<host>...]", Summary: "check ssh on the named or all online peers", Run: runRemoteProbe},
		},
	}
}

// remoteArgs holds the flags every remote subcommand shares.
type remoteArgs struct {
	format  string
	timeout time.Duration
}

func (a remoteArgs) client() *remote.Client {
	return remote.New(remote.Options{ConnectTimeout: a.timeout})
}

// parseRemote parses the shared flags; code is -1 when the caller should continue.
func parseRemote(name string, args []string, streams verb.IO) (remoteArgs, []string, int) {
	fs := flag.NewFlagSet("remote "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a remoteArgs
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.DurationVar(&a.timeout, "timeout", 0, "ssh connect timeout (default 5s)")
	pos, code := verb.ParseFlags(fs, args, streams, remoteSpec().Usage(name))
	if code != -1 {
		return a, nil, code
	}
	if a.format != "text" && a.format != "json" {
		fmt.Fprintf(streams.Err, "claude-code remote %s: invalid --format %q (want text|json)\n", name, a.format)
		return a, nil, verb.ExitUsage
	}
	return a, pos, -1
}

func runRemoteMachines(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseRemote("machines", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		verb.PaintUsage(streams.Err, remoteSpec().Usage("machines"))
		return verb.ExitUsage
	}
	return writeMachines(ctx, a.client(), "remote machines", a.format, streams)
}

// writeMachines renders the machine list of `remote machines`.
func writeMachines(ctx context.Context, c *remote.Client, cmd, format string, streams verb.IO) int {
	machines, err := c.Machines(ctx)
	if err != nil {
		return verb.FailRuntime(streams, cmd, err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, verb.NonNilSlice(machines))
	}
	fmt.Fprintf(streams.Out, "%-20s %-8s %-7s %-5s %s\n", "NAME", "OS", "ONLINE", "SSH", "NOTES")
	for _, m := range machines {
		line := fmt.Sprintf("%-20s %-8s %-7t %-5t %s", m.Name, m.OS, m.Online, m.TailscaleSSH, remote.MachineNotes(m))
		fmt.Fprintln(streams.Out, textx.Truncate(strings.TrimRight(line, " "), 80))
	}
	return verb.ExitOK
}

func runRemoteProbe(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseRemote("probe", args, streams)
	if code != -1 {
		return code
	}
	c := a.client()
	machines, err := c.Machines(ctx)
	if err != nil {
		return verb.FailRuntime(streams, "remote probe", err)
	}
	targets, err := remote.ProbeTargets(machines, pos)
	if err != nil {
		return verb.FailRuntime(streams, "remote probe", err)
	}
	results := remote.ProbeMachines(ctx, c, targets)
	exit := verb.ExitOK
	for _, r := range results {
		if !r.OK {
			exit = verb.ExitRuntime
		}
	}
	if a.format == "json" {
		if jsonCode := verb.WriteJSONExit(streams, results); jsonCode != verb.ExitOK {
			return jsonCode
		}
		return exit
	}
	if len(results) == 0 {
		fmt.Fprintln(streams.Out, "no online peers to probe")
	}
	for _, r := range results {
		line := fmt.Sprintf("%-28s ok=%-5t %6dms  %s", r.Machine, r.OK, r.Elapsed.Milliseconds(), r.Reason)
		fmt.Fprintln(streams.Out, textx.Truncate(strings.TrimRight(line, " "), 80))
	}
	return exit
}

// remoteExit maps a remote result to this process's exit code: the remote status, or runtime on ssh failure.
func remoteExit(streams verb.IO, cmd string, res remote.Result, err error) int {
	if err != nil {
		return verb.FailRuntime(streams, cmd, err)
	}
	if res.SSHFailed || res.ExitCode < 0 {
		return verb.FailRuntime(streams, cmd, fmt.Errorf("ssh to %s failed (exit %d)", res.Machine, res.ExitCode))
	}
	return res.ExitCode
}

func runRemoteRun(ctx context.Context, args []string, streams verb.IO) int {
	return runRemoteCommand(ctx, "run", args, streams,
		func(c *remote.Client, m remote.Machine, argv []string, s remote.Streams) (remote.Result, error) {
			return c.Run(ctx, m, argv, s)
		})
}

func runRemoteHarness(ctx context.Context, args []string, streams verb.IO) int {
	return runRemoteCommand(ctx, "harness", args, streams,
		func(c *remote.Client, m remote.Machine, argv []string, s remote.Streams) (remote.Result, error) {
			return c.Harness(ctx, m, s, argv...)
		})
}

// runRemoteCommand handles `<host> -- <argv...>`; the remote command's stdio is this process's.
func runRemoteCommand(ctx context.Context, name string, args []string, streams verb.IO, run remote.Command) int {
	a, pos, code := parseRemote(name, args, streams)
	if code != -1 {
		return code
	}
	if len(pos) < 2 {
		fmt.Fprintf(streams.Err, "usage: claude-code remote %s <host> -- <args...>\n", name)
		return verb.ExitUsage
	}
	c := a.client()
	m, err := remote.LookupMachine(ctx, c, pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "remote "+name, err)
	}
	res, err := run(c, m, pos[1:], remote.Streams{Stdin: streams.In, Stdout: streams.Out, Stderr: streams.Err})
	return remoteExit(streams, "remote "+name, res, err)
}

func runRemoteAttach(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseRemote("attach", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) != 2 {
		fmt.Fprintln(streams.Err, "usage: claude-code remote attach <host> <session>")
		return verb.ExitUsage
	}
	c := a.client()
	m, err := remote.LookupMachine(ctx, c, pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "remote attach", err)
	}
	argv := c.Attach(m, pos[1])
	if a.format == "json" {
		return verb.WriteJSONExit(streams, argv)
	}
	return verb.FailRuntime(streams, "remote attach", syscall.Exec(gateway.VendorBin(argv[0]), argv, os.Environ()))
}

// runRemoteDesktop runs a command, or a login shell, in this Mac's desktop session.
func runRemoteDesktop(ctx context.Context, args []string, streams verb.IO) int {
	const name = "remote desktop"
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	attach := fs.String("attach", "", "reattach to a session a dropped connection left running")
	relay := fs.String("relay", "", "internal: serve one command from this socket")
	relayTTY := fs.Bool("tty", false, "internal: with --relay, the command uses this terminal")
	pos, code := verb.ParseFlags(fs, args, streams, remoteSpec().Usage("desktop"))
	if code != -1 {
		return code
	}
	if *relay != "" {
		if err := remote.ServeDesktopRelay(ctx, *relay, *relayTTY); err != nil {
			return verb.FailRuntime(streams, name, err)
		}
		return verb.ExitOK
	}
	if *attach != "" {
		argv, err := remote.AttachDesktop(*attach)
		if err != nil {
			return verb.FailRuntime(streams, name, err)
		}
		return verb.FailRuntime(streams, name, syscall.Exec(argv[0], argv, os.Environ()))
	}
	tty := textx.IsTerminal(os.Stdin.Fd()) && textx.IsTerminal(os.Stdout.Fd())
	if len(pos) == 0 {
		if !tty {
			fmt.Fprintln(streams.Err, "claude-code remote desktop: a shell needs a terminal (ssh -t); or pass -- <cmd...>")
			return verb.ExitUsage
		}
		pos = []string{cmp.Or(os.Getenv("SHELL"), "/bin/sh"), "-l"}
	}
	code, err := gateway.RunDesktopCommand(ctx, pos, tty, streams)
	if err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	return code
}

func runRemoteEgress(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseRemote("egress", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "usage: claude-code remote egress <host> [--format text|json]")
		return verb.ExitUsage
	}
	c := a.client()
	m, err := remote.LookupMachine(ctx, c, pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "remote egress", err)
	}
	tunnel, err := c.Egress(ctx, m)
	if err != nil {
		return verb.FailRuntime(streams, "remote egress", err)
	}
	defer func() { _ = tunnel.Close() }()
	if a.format == "json" {
		if jsonCode := verb.WriteJSONExit(streams, tunnel); jsonCode != verb.ExitOK {
			return jsonCode
		}
	} else {
		fmt.Fprintf(streams.Out, "egress via %s: %s\n", m.Name, tunnel.Path)
	}
	if len(tunnel.Runtime.Endpoints) == 0 {
		return verb.ExitOK
	}
	if a.format != "json" {
		fmt.Fprintf(streams.Out, "socks5://%s (pid %d); Ctrl-C closes it\n",
			tunnel.Runtime.Endpoints[0].Addr, tunnel.Runtime.PID)
	}
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-sigCtx.Done()
	return verb.ExitOK
}

// runRouted runs rest on host (--host) or locally behind an egress tunnel that lasts only for this run (--remote).
func (a *App) runRouted(ctx context.Context, route, host string, rest []string, streams verb.IO) int {
	cmd := "--" + route
	if host == "" || len(rest) == 0 {
		fmt.Fprintf(streams.Err, "usage: claude-code %s <host> <command> [args...]\n", cmd)
		return verb.ExitUsage
	}
	c := remote.New(remote.Options{})
	m, err := remote.LookupMachine(ctx, c, host)
	if err != nil {
		return verb.FailRuntime(streams, cmd, err)
	}
	if route == remote.RouteHost {
		res, err := c.Harness(ctx, m, remote.Streams{Stdin: streams.In, Stdout: streams.Out, Stderr: streams.Err}, rest...)
		return remoteExit(streams, cmd, res, err)
	}
	tunnel, err := c.Egress(ctx, m)
	if err != nil {
		return verb.FailRuntime(streams, cmd, err)
	}
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer func() { stop(); _ = tunnel.Close() }()
	go func() { <-sigCtx.Done(); _ = tunnel.Close(); stop() }()
	if err := remote.ProxyThroughMachine(m, tunnel); err != nil {
		return verb.FailRuntime(streams, cmd, err)
	}
	return a.Run(sigCtx, rest, streams)
}
