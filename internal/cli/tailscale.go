package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

// NewTailscaleVerb returns the top-level "tailscale" verb: this box's tailnet status and routing switches.
func NewTailscaleVerb() verb.Verb {
	return verb.Verb{
		Name:    "tailscale",
		Summary: "this box's tailnet status; list machines; exit node, route and subnet switches",
		Run:     runTailscale,
	}
}

func tailscaleUsage(fs *flag.FlagSet) func(io.Writer) {
	return func(w io.Writer) {
		verb.WriteHelpPage(w, "tailscale", []string{"[<mode flag>] [flags]"}, verb.FlagItems(verb.FlagRows(fs)), []string{
			"Bare prints this box's tailnet status; one mode flag picks another action.",
		})
	}
}

type tailscaleArgs struct {
	connect, advertiseExit, dryRun  bool
	exitNode, route, subnet, format string
}

func runTailscale(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("tailscale", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a tailscaleArgs
	fs.BoolVar(&a.connect, "connect", false, "join the tailnet (tailscale up); signed out, a one-time key from the vault's TAILSCALE_API_KEY replaces the browser")
	fs.BoolVar(&a.advertiseExit, "advertise-exit", false, "with --connect, also offer this box as an exit node")
	fs.BoolVar(&a.dryRun, "dry-run", false, "print the tailscale command and run nothing")
	fs.StringVar(&a.exitNode, "exit-node", "", "on|off: advertise this box as an exit node, or stop")
	fs.StringVar(&a.route, "route", "", "<peer>|off: route this box's traffic through a peer")
	fs.StringVar(&a.subnet, "subnet", "", "<cidr>[,...]|off: advertise these LAN routes, or none")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, tailscaleUsage(fs))
	if code != -1 {
		return code
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = !verb.IsBoolFlag(f) || f.Value.String() == "true" })
	if msg := remote.TailscaleConflict(set, len(pos)); msg != "" {
		return tailscaleUsageErr(streams, msg)
	}
	if a.format != "text" && a.format != "json" {
		return tailscaleUsageErr(streams, fmt.Sprintf("invalid --format %q (want text|json)", a.format))
	}
	c := remote.New(remote.Options{})
	switch {
	case len(remote.ModeFlags(set)) == 0:
		return tailscaleStatus(ctx, c, a, streams)
	}
	return tailscaleAction(ctx, c, a, set, streams)
}

func tailscaleUsageErr(streams verb.IO, msg string) int {
	fmt.Fprintf(streams.Err, "claude-code tailscale: %s\n\n", msg)
	verb.PaintUsage(streams.Err, verb.UsageLine("claude-code tailscale [<mode flag>] [flags]"))
	return verb.ExitUsage
}

func tailscaleStatus(ctx context.Context, c *remote.Client, a tailscaleArgs, streams verb.IO) int {
	st, err := c.Status(ctx)
	if err != nil {
		return verb.FailRuntime(streams, "tailscale", err)
	}
	if a.format == "json" {
		return verb.WriteJSONExit(streams, st)
	}
	w := streams.Out
	fmt.Fprintf(w, "name:     %s\n", st.Name)
	fmt.Fprintf(w, "address:  %s\n", strings.Join(st.Addresses, ", "))
	fmt.Fprintf(w, "online:   %t (%s)\n", st.Online, st.Backend)
	fmt.Fprintf(w, "exit via: %s\n", remote.OrNone(st.ExitNode))
	fmt.Fprintf(w, "routes:   %s\n", remote.OrNone(strings.Join(st.AdvertisedRoutes, ", ")))
	if st.Warning != "" {
		fmt.Fprintf(streams.Err, "claude-code tailscale: %s\n", st.Warning)
	}
	return verb.ExitOK
}

// tailscaleArgv builds the tailscale arguments for the one action flag given; every error is a bad flag value.
func tailscaleArgv(a tailscaleArgs, set map[string]bool, machines []remote.Machine) ([]string, error) {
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
		return remote.TailscaleRouteArgv(a.route, machines)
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

func tailscaleAction(ctx context.Context, c *remote.Client, a tailscaleArgs, set map[string]bool, streams verb.IO) int {
	var machines []remote.Machine
	if set["route"] && a.route != "off" && a.route != "" {
		var err error
		if machines, err = c.Machines(ctx); err != nil {
			return verb.FailRuntime(streams, "tailscale", err)
		}
	}
	args, err := tailscaleArgv(a, set, machines)
	if err != nil {
		return tailscaleUsageErr(streams, err.Error())
	}
	token := ""
	if set["connect"] {
		token = connectToken(ctx, c)
	}
	shown := args
	if token != "" {
		shown = append(slices.Clone(args), remote.AuthKeyStdin)
	}
	argv, err := c.Command(shown)
	if err != nil {
		return verb.FailRuntime(streams, "tailscale", err)
	}
	fmt.Fprintln(streams.Out, shell.Join(argv))
	if a.dryRun {
		return verb.ExitOK
	}
	out := remote.Streams{Stdout: streams.Out, Stderr: streams.Err}
	if token != "" {
		err := c.ConnectWithToken(ctx, httpx.NewClient(httpx.Options{}), token, args, out)
		if err == nil {
			return verb.ExitOK
		}
		fmt.Fprintf(streams.Err, "claude-code tailscale: %v; signing in with the browser instead\n", err)
	}
	if err := c.Apply(ctx, args, out); err != nil {
		return verb.FailRuntime(streams, "tailscale", err)
	}
	return verb.ExitOK
}

// tailscaleTokenName is the vault entry (or environment variable) that may create auth keys.
const tailscaleTokenName = "TAILSCALE_API_KEY"

// connectToken returns the API token when this node is signed out; "" keeps the browser sign-in.
func connectToken(ctx context.Context, c *remote.Client) string {
	if out, err := c.NeedsSignIn(ctx); err != nil || !out {
		return ""
	}
	if token := strings.TrimSpace(os.Getenv(tailscaleTokenName)); token != "" {
		return token
	}
	store, err := gateway.OpenVaultReadOnly(ctx, "")
	if err != nil {
		return ""
	}
	defer func() { _ = store.Close() }()
	token, err := store.GetSecret(ctx, tailscaleTokenName)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(token)
}
