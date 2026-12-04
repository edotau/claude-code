package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/edotau/claude-code/internal/ops/remote"
	"github.com/edotau/claude-code/internal/platform/shell"
)

// NewTailscaleVerb returns the top-level "tailscale" verb: this box's tailnet status and routing switches.
func NewTailscaleVerb() Verb {
	return Verb{
		Name:    "tailscale",
		Summary: "this box's tailnet status; list machines; exit node, route and subnet switches",
		Run:     runTailscale,
	}
}

func printTailscaleUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code tailscale [<mode flag>] [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Bare prints this box's tailnet status; at most one mode flag picks another action.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  --machines              list tailnet machines")
	fmt.Fprintln(w, "  --connect               join the tailnet (tailscale up); --advertise-exit also offers an exit node")
	fmt.Fprintln(w, "  --exit-node on|off      advertise or stop advertising this box as an exit node")
	fmt.Fprintln(w, "  --route <peer>|off      send this box's traffic through a peer, or back to direct")
	fmt.Fprintln(w, "  --subnet <cidr>[,...]|off  advertise exactly these LAN routes, or withdraw them")
	fmt.Fprintln(w, "  --dry-run               print the tailscale command and run nothing")
	fmt.Fprintln(w, "  --format text|json      on status and --machines")
}

type tailscaleArgs struct {
	machines, connect, advertiseExit, dryRun bool
	exitNode, route, subnet, format          string
}

func runTailscale(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("tailscale", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a tailscaleArgs
	fs.BoolVar(&a.machines, "machines", false, "")
	fs.BoolVar(&a.connect, "connect", false, "")
	fs.BoolVar(&a.advertiseExit, "advertise-exit", false, "")
	fs.BoolVar(&a.dryRun, "dry-run", false, "")
	fs.StringVar(&a.exitNode, "exit-node", "", "")
	fs.StringVar(&a.route, "route", "", "")
	fs.StringVar(&a.subnet, "subnet", "", "")
	fs.StringVar(&a.format, "format", "text", "")
	pos, code := parseFlags(fs, args, streams, printTailscaleUsage)
	if code != -1 {
		return code
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if msg := tailscaleConflict(set, len(pos)); msg != "" {
		return tailscaleUsageErr(streams, msg)
	}
	if a.format != "text" && a.format != "json" {
		return tailscaleUsageErr(streams, fmt.Sprintf("invalid --format %q (want text|json)", a.format))
	}
	c := remote.New(remote.Options{})
	switch {
	case set["machines"]:
		return tailscaleMachines(ctx, c, a, streams)
	case len(modeFlags(set)) == 0:
		return tailscaleStatus(ctx, c, a, streams)
	}
	return tailscaleAction(ctx, c, a, set, streams)
}

// modeFlags lists the mode flags given, in a stable order.
func modeFlags(set map[string]bool) []string {
	var out []string
	for _, n := range []string{"machines", "connect", "exit-node", "route", "subnet"} {
		if set[n] {
			out = append(out, "--"+n)
		}
	}
	return out
}

func tailscaleConflict(set map[string]bool, positional int) string {
	modes := modeFlags(set)
	readOnly := len(modes) == 0 || set["machines"]
	switch {
	case positional > 0:
		return "unexpected argument"
	case len(modes) > 1:
		return "choose one mode flag, got " + strings.Join(modes, " and ")
	case set["format"] && !readOnly:
		return "--format applies only to status and --machines"
	case set["dry-run"] && readOnly:
		return "--dry-run applies only to --connect, --exit-node, --route and --subnet"
	case set["advertise-exit"] && !set["connect"]:
		return "--advertise-exit needs --connect"
	}
	return ""
}

func tailscaleUsageErr(streams IO, msg string) int {
	fmt.Fprintf(streams.Err, "claude-code tailscale: %s\n\n", msg)
	printTailscaleUsage(streams.Err)
	return ExitUsage
}

func tailscaleStatus(ctx context.Context, c *remote.Client, a tailscaleArgs, streams IO) int {
	st, err := c.Status(ctx)
	if err != nil {
		return failRuntime(streams, "tailscale", err)
	}
	if a.format == "json" {
		return writeJSONExit(streams, st)
	}
	w := streams.Out
	fmt.Fprintf(w, "name:     %s\n", st.Name)
	fmt.Fprintf(w, "address:  %s\n", strings.Join(st.Addresses, ", "))
	fmt.Fprintf(w, "online:   %t (%s)\n", st.Online, st.Backend)
	fmt.Fprintf(w, "exit via: %s\n", orNone(st.ExitNode))
	fmt.Fprintf(w, "routes:   %s\n", orNone(strings.Join(st.AdvertisedRoutes, ", ")))
	if st.Warning != "" {
		fmt.Fprintf(streams.Err, "claude-code tailscale: %s\n", st.Warning)
	}
	return ExitOK
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func tailscaleMachines(ctx context.Context, c *remote.Client, a tailscaleArgs, streams IO) int {
	machines, err := c.Machines(ctx)
	if err != nil {
		return failRuntime(streams, "tailscale", err)
	}
	if a.format == "json" {
		return writeJSONExit(streams, nonNilSlice(machines))
	}
	fmt.Fprintf(streams.Out, "%-20s %-8s %-7s %-5s %s\n", "NAME", "OS", "ONLINE", "SSH", "NOTES")
	for _, m := range machines {
		line := fmt.Sprintf("%-20s %-8s %-7t %-5t %s", m.Name, m.OS, m.Online, m.TailscaleSSH, machineNotes(m))
		fmt.Fprintln(streams.Out, truncate80(strings.TrimRight(line, " "), 80))
	}
	return ExitOK
}

// tailscaleArgv builds the tailscale arguments for the one action flag given, validating its value.
func tailscaleArgv(ctx context.Context, c *remote.Client, a tailscaleArgs, set map[string]bool) ([]string, error) {
	switch {
	case set["connect"]:
		return remote.ConnectArgs(a.advertiseExit), nil
	case set["exit-node"]:
		switch a.exitNode {
		case "on", "off":
			return remote.ExitNodeArgs(a.exitNode == "on"), nil
		case "approve":
			return nil, fmt.Errorf("--exit-node approve needs the admin API and is not supported")
		}
		return nil, fmt.Errorf("invalid --exit-node %q (want on|off)", a.exitNode)
	case set["route"]:
		return tailscaleRouteArgv(ctx, c, a.route)
	}
	switch a.subnet {
	case "off":
		return remote.SubnetArgs(nil), nil
	case "approve":
		return nil, fmt.Errorf("--subnet approve needs the admin API and is not supported")
	}
	cidrs, err := remote.ParseCIDRs(a.subnet)
	if err != nil {
		return nil, err
	}
	return remote.SubnetArgs(cidrs), nil
}

func tailscaleRouteArgv(ctx context.Context, c *remote.Client, peer string) ([]string, error) {
	if peer == "off" {
		return remote.RouteArgs(""), nil
	}
	m, err := lookupMachine(ctx, c, peer)
	if err != nil {
		return nil, err
	}
	if m.Self {
		return nil, fmt.Errorf("%q is this machine; pick a peer", peer)
	}
	return remote.RouteArgs(m.DNSName), nil
}

func tailscaleAction(ctx context.Context, c *remote.Client, a tailscaleArgs, set map[string]bool, streams IO) int {
	args, err := tailscaleArgv(ctx, c, a, set)
	if err != nil {
		return tailscaleUsageErr(streams, err.Error())
	}
	argv, err := c.Command(args)
	if err != nil {
		return failRuntime(streams, "tailscale", err)
	}
	fmt.Fprintln(streams.Out, shell.Join(argv))
	if a.dryRun {
		return ExitOK
	}
	res, err := c.Tailscale(ctx, args...)
	_, _ = streams.Out.Write(res.Stdout)
	_, _ = streams.Err.Write(res.Stderr)
	if err != nil {
		return failRuntime(streams, "tailscale", err)
	}
	return ExitOK
}
