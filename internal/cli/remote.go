package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/ops/remote"
)

// NewRemoteVerb returns the top-level "remote" verb for tailnet machines reached over ssh.
func NewRemoteVerb() Verb {
	return Verb{
		Name:    "remote",
		Summary: "list, probe and run commands on tailnet machines over ssh",
		Run:     runRemote,
	}
}

var remoteValueFlags = []string{"format", "timeout"}

func runRemote(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "remote",
		valueFlags: remoteValueFlags,
		subs: map[string]subVerbHandler{
			"machines": runRemoteMachines,
			"probe":    runRemoteProbe,
			"run":      runRemoteRun,
			"harness":  runRemoteHarness,
			"attach":   runRemoteAttach,
			"egress":   runRemoteEgress,
			"devices":  runRemoteDevices,
		},
		usage: printRemoteUsage,
	})
}

func printRemoteUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code remote <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  machines                 list this node and its tailnet peers")
	fmt.Fprintln(w, "  probe [<host>...]        check ssh on the named or all online peers")
	fmt.Fprintln(w, "  run <host> -- <cmd...>   run a command on a machine")
	fmt.Fprintln(w, "  harness <host> -- <args> run the far side's claude-code with args")
	fmt.Fprintln(w, "  attach <host> <session>  attach this terminal to a remote tmux session")
	fmt.Fprintln(w, "  egress <host>            open a SOCKS5 tunnel out through a machine")
	fmt.Fprintln(w, "  devices serve|list|revoke  serve status to paired devices; manage them")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Flags: [--timeout 5s] [--format text|json]")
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
func parseRemote(name string, args []string, streams IO) (remoteArgs, []string, int) {
	fs := flag.NewFlagSet("remote "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a remoteArgs
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.DurationVar(&a.timeout, "timeout", 0, "ssh connect timeout (default 5s)")
	pos, code := parseFlags(fs, args, streams, printRemoteUsage)
	if code != -1 {
		return a, nil, code
	}
	if a.format != "text" && a.format != "json" {
		fmt.Fprintf(streams.Err, "claude-code remote %s: invalid --format %q (want text|json)\n", name, a.format)
		return a, nil, ExitUsage
	}
	return a, pos, -1
}

func runRemoteMachines(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseRemote("machines", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		paintUsage(streams.Err, printRemoteUsage)
		return ExitUsage
	}
	return writeMachines(ctx, a.client(), "remote machines", a.format, streams)
}

// writeMachines renders the machine list for both `remote machines` and `tailscale --machines`.
func writeMachines(ctx context.Context, c *remote.Client, cmd, format string, streams IO) int {
	machines, err := c.Machines(ctx)
	if err != nil {
		return failRuntime(streams, cmd, err)
	}
	if format == "json" {
		return writeJSONExit(streams, nonNilSlice(machines))
	}
	fmt.Fprintf(streams.Out, "%-20s %-8s %-7s %-5s %s\n", "NAME", "OS", "ONLINE", "SSH", "NOTES")
	for _, m := range machines {
		line := fmt.Sprintf("%-20s %-8s %-7t %-5t %s", m.Name, m.OS, m.Online, m.TailscaleSSH, machineNotes(m))
		fmt.Fprintln(streams.Out, truncate80(strings.TrimRight(line, " "), 80))
	}
	return ExitOK
}

func machineNotes(m remote.Machine) string {
	var notes []string
	if m.Self {
		notes = append(notes, "self")
	}
	if m.ExitNode {
		notes = append(notes, "exit-node")
	}
	return strings.Join(notes, ",")
}

// findMachine matches host against a machine's short or MagicDNS name.
func findMachine(machines []remote.Machine, host string) (remote.Machine, error) {
	for _, m := range machines {
		if strings.EqualFold(m.Name, host) || strings.EqualFold(m.DNSName, host) {
			return m, nil
		}
	}
	return remote.Machine{}, fmt.Errorf("no tailnet machine named %q (see 'claude-code remote machines')", host)
}

func lookupMachine(ctx context.Context, c *remote.Client, host string) (remote.Machine, error) {
	machines, err := c.Machines(ctx)
	if err != nil {
		return remote.Machine{}, err
	}
	return findMachine(machines, host)
}

// probeTargets returns the named machines, or every online peer when none is named.
func probeTargets(machines []remote.Machine, hosts []string) ([]remote.Machine, error) {
	if len(hosts) == 0 {
		var out []remote.Machine
		for _, m := range machines {
			if m.Online && !m.Self {
				out = append(out, m)
			}
		}
		return out, nil
	}
	out := make([]remote.Machine, 0, len(hosts))
	for _, host := range hosts {
		m, err := findMachine(machines, host)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// probeMachines probes all targets at once; each probe is bounded by the client's connect timeout.
func probeMachines(ctx context.Context, c *remote.Client, targets []remote.Machine) []remote.ProbeResult {
	results := make([]remote.ProbeResult, len(targets))
	var wg sync.WaitGroup
	for i, m := range targets {
		wg.Go(func() { results[i] = c.Probe(ctx, m) })
	}
	wg.Wait()
	return results
}

func runRemoteProbe(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseRemote("probe", args, streams)
	if code != -1 {
		return code
	}
	c := a.client()
	machines, err := c.Machines(ctx)
	if err != nil {
		return failRuntime(streams, "remote probe", err)
	}
	targets, err := probeTargets(machines, pos)
	if err != nil {
		return failRuntime(streams, "remote probe", err)
	}
	results := probeMachines(ctx, c, targets)
	exit := ExitOK
	for _, r := range results {
		if !r.OK {
			exit = ExitRuntime
		}
	}
	if a.format == "json" {
		if jsonCode := writeJSONExit(streams, results); jsonCode != ExitOK {
			return jsonCode
		}
		return exit
	}
	if len(results) == 0 {
		fmt.Fprintln(streams.Out, "no online peers to probe")
	}
	for _, r := range results {
		line := fmt.Sprintf("%-28s ok=%-5t %6dms  %s", r.Machine, r.OK, r.Elapsed.Milliseconds(), r.Reason)
		fmt.Fprintln(streams.Out, truncate80(strings.TrimRight(line, " "), 80))
	}
	return exit
}

// remoteExit maps a remote result to this process's exit code: the remote status, or runtime on ssh failure.
func remoteExit(streams IO, cmd string, res remote.Result, err error) int {
	if err != nil {
		return failRuntime(streams, cmd, err)
	}
	if res.SSHFailed || res.ExitCode < 0 {
		return failRuntime(streams, cmd, fmt.Errorf("ssh to %s failed (exit %d)", res.Machine, res.ExitCode))
	}
	return res.ExitCode
}

func runRemoteRun(ctx context.Context, args []string, streams IO) int {
	return runRemoteCommand(ctx, "run", args, streams,
		func(c *remote.Client, m remote.Machine, argv []string, s remote.Streams) (remote.Result, error) {
			return c.Run(ctx, m, argv, s)
		})
}

func runRemoteHarness(ctx context.Context, args []string, streams IO) int {
	return runRemoteCommand(ctx, "harness", args, streams,
		func(c *remote.Client, m remote.Machine, argv []string, s remote.Streams) (remote.Result, error) {
			return c.Harness(ctx, m, s, argv...)
		})
}

type remoteCommand func(c *remote.Client, m remote.Machine, argv []string, s remote.Streams) (remote.Result, error)

// runRemoteCommand handles `<host> -- <argv...>`; the remote command's stdio is this process's.
func runRemoteCommand(ctx context.Context, name string, args []string, streams IO, run remoteCommand) int {
	a, pos, code := parseRemote(name, args, streams)
	if code != -1 {
		return code
	}
	if len(pos) < 2 {
		fmt.Fprintf(streams.Err, "Usage: claude-code remote %s <host> -- <args...>\n", name)
		return ExitUsage
	}
	c := a.client()
	m, err := lookupMachine(ctx, c, pos[0])
	if err != nil {
		return failRuntime(streams, "remote "+name, err)
	}
	res, err := run(c, m, pos[1:], remote.Streams{Stdin: streams.In, Stdout: streams.Out, Stderr: streams.Err})
	return remoteExit(streams, "remote "+name, res, err)
}

func runRemoteAttach(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseRemote("attach", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) != 2 {
		fmt.Fprintln(streams.Err, "Usage: claude-code remote attach <host> <session>")
		return ExitUsage
	}
	c := a.client()
	m, err := lookupMachine(ctx, c, pos[0])
	if err != nil {
		return failRuntime(streams, "remote attach", err)
	}
	argv := c.Attach(m, pos[1])
	if a.format == "json" {
		return writeJSONExit(streams, argv)
	}
	// Exec replaces this process so the terminal belongs to ssh; it returns only on failure.
	return failRuntime(streams, "remote attach", syscall.Exec(vendorBin(argv[0]), argv, os.Environ()))
}

func runRemoteEgress(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseRemote("egress", args, streams)
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintln(streams.Err, "Usage: claude-code remote egress <host> [--format text|json]")
		return ExitUsage
	}
	c := a.client()
	m, err := lookupMachine(ctx, c, pos[0])
	if err != nil {
		return failRuntime(streams, "remote egress", err)
	}
	tunnel, err := c.Egress(ctx, m)
	if err != nil {
		return failRuntime(streams, "remote egress", err)
	}
	defer func() { _ = tunnel.Close() }()
	if a.format == "json" {
		if jsonCode := writeJSONExit(streams, tunnel); jsonCode != ExitOK {
			return jsonCode
		}
	} else {
		fmt.Fprintf(streams.Out, "egress via %s: %s\n", m.Name, tunnel.Path)
	}
	if len(tunnel.Runtime.Endpoints) == 0 {
		return ExitOK // tailnet_exit: nothing was opened, direct traffic already leaves through m
	}
	if a.format != "json" {
		fmt.Fprintf(streams.Out, "socks5://%s (pid %d); Ctrl-C closes it\n",
			tunnel.Runtime.Endpoints[0].Addr, tunnel.Runtime.PID)
	}
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-sigCtx.Done()
	return ExitOK
}

// Leading global flags that route a whole invocation through a tailnet machine.
const (
	routeHost   = "host"   // run the far side's claude-code with the remaining args
	routeRemote = "remote" // run here with outbound traffic leaving through the machine
)

// peelRoute splits a leading `--host <h>` / `--remote <h>` (or `=<h>`) off args; host is "" when the value is absent.
func peelRoute(args []string) (route, host string, rest []string, ok bool) {
	for _, name := range []string{routeHost, routeRemote} {
		flagName := "--" + name
		if value, found := strings.CutPrefix(args[0], flagName+"="); found {
			return name, value, args[1:], true
		}
		if args[0] != flagName {
			continue
		}
		if len(args) < 2 {
			return name, "", nil, true
		}
		return name, args[1], args[2:], true
	}
	return "", "", nil, false
}

// runRouted runs rest on host (--host) or locally behind an egress tunnel that lasts only for this run (--remote).
func (a *App) runRouted(ctx context.Context, route, host string, rest []string, streams IO) int {
	cmd := "--" + route
	if host == "" || len(rest) == 0 {
		fmt.Fprintf(streams.Err, "Usage: claude-code %s <host> <command> [args...]\n", cmd)
		return ExitUsage
	}
	c := remote.New(remote.Options{})
	m, err := lookupMachine(ctx, c, host)
	if err != nil {
		return failRuntime(streams, cmd, err)
	}
	if route == routeHost {
		res, err := c.Harness(ctx, m, remote.Streams{Stdin: streams.In, Stdout: streams.Out, Stderr: streams.Err}, rest...)
		return remoteExit(streams, cmd, res, err)
	}
	tunnel, err := c.Egress(ctx, m)
	if err != nil {
		return failRuntime(streams, cmd, err)
	}
	// ssh leads its own process group, so an interrupt must close the tunnel or it outlives this run.
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer func() { stop(); _ = tunnel.Close() }()
	go func() { <-sigCtx.Done(); _ = tunnel.Close(); stop() }()
	if err := proxyThrough(tunnel); err != nil {
		return failRuntime(streams, cmd, err)
	}
	return a.Run(sigCtx, rest, streams)
}

// proxyThrough points this process and its children at the tunnel; a tailnet exit node opened no endpoint.
func proxyThrough(tunnel *remote.Tunnel) error {
	if len(tunnel.Runtime.Endpoints) == 0 {
		return nil
	}
	// socks5h resolves names on the far side, so lookups leave through the machine too.
	proxy := "socks5h://" + tunnel.Runtime.Endpoints[0].Addr
	for _, name := range []string{"ALL_PROXY", "HTTPS_PROXY", "HTTP_PROXY"} {
		if err := os.Setenv(name, proxy); err != nil {
			return fmt.Errorf("set %s: %w", name, err)
		}
	}
	return nil
}
