package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/ops/remote/devices"
	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
	"github.com/edotau/claude-code/internal/ops/remote/devices/server"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/provider/auth"
)

var devicesValueFlags = []string{"port", "format", "auth", "grant", "url", "code", "name"}

// devicesAuthEnv is the vault env holding the standing admission level (D3); --auth overrides one run.
const devicesAuthEnv = "DEVICES_AUTH"

// runRemoteDevices serves status to paired tailnet devices, manages their registry, and connects to other hosts.
func runRemoteDevices(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "remote devices",
		valueFlags: devicesValueFlags,
		subs: map[string]subVerbHandler{
			"serve":   runDevicesServe,
			"list":    runDevicesList,
			"revoke":  runDevicesRevoke,
			"approve": runDevicesApprove,
			"connect": runDevicesConnect,
			"peers":   runDevicesPeers,
		},
		usage: printDevicesUsage,
	})
}

func printDevicesUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code remote devices <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Host:")
	fmt.Fprintln(w, "  serve [--port N] [--auth tailnet|cached|always] [--grant view|drive]")
	fmt.Fprintln(w, "                              serve on this node's Tailscale address (and loopback);")
	fmt.Fprintln(w, "                              level from --auth, else vault env DEVICES_AUTH, else tailnet")
	fmt.Fprintln(w, "  list [--format text|json]   list paired devices")
	fmt.Fprintln(w, "  revoke <id>                 revoke a paired device")
	fmt.Fprintln(w, "  approve [<id>]              approve a pending always-level connection; no id lists them")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Client:")
	fmt.Fprintln(w, "  connect <name> <host|pairing-link> [--port N] [--approve]")
	fmt.Fprintln(w, "                              record a host; a link redeems its code into the vault")
	fmt.Fprintln(w, "  peers [--format text|json]  list recorded hosts")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Then: claude-code agents tree|status|wait|msg|dispatch --peer <name> ...")
}

func runDevicesServe(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("remote devices serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	port := fs.Int("port", server.DefaultPort, "listen port on the Tailscale address (0 picks a free one)")
	auth := fs.String("auth", "", "admission level (tailnet|cached|always); default: vault env DEVICES_AUTH")
	grant := fs.String("grant", "view", "scope a redeemed pairing code receives (view|drive)")
	pos, code := parseFlags(fs, args, streams, printDevicesUsage)
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		paintUsage(streams.Err, printDevicesUsage)
		return ExitUsage
	}
	config, err := devicesServeConfig(ctx, *port, *auth, *grant, streams)
	if err != nil {
		return failRuntime(streams, "remote devices serve", err)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv, err := server.New(ctx, config)
	if err != nil {
		return failRuntime(streams, "remote devices serve", err)
	}
	defer func() { _ = srv.Close() }()
	fmt.Fprintf(streams.Out, "serving on %s (level %s)\n", srv.Address(), srv.Level())
	if srv.Level() != proto.Always {
		challenge, err := srv.MintPairing()
		if err != nil {
			return failRuntime(streams, "remote devices serve", err)
		}
		// The link is a credential: it goes to this terminal only, never to a log or a file.
		fmt.Fprintf(streams.Out, "pair within %s: %s\n", server.PairingTTL, challenge.PairURI)
	}
	if err := srv.Serve(ctx); err != nil && ctx.Err() == nil {
		return failRuntime(streams, "remote devices serve", err)
	}
	return ExitOK
}

// devicesServeConfig resolves the level (flag, then vault env) and wires the loopback verifier to the router secret.
func devicesServeConfig(ctx context.Context, port int, level, grant string, streams IO) (server.Config, error) {
	scope, err := proto.ParseScope(grant)
	if err != nil {
		return server.Config{}, err
	}
	config := server.Config{
		StateDir: paths.StateDir(), Port: port, Grant: scope, Sessions: deviceSessions, Methods: devicesMethods(),
		Scrubber: vaultScrubber(ctx), Notify: func(m string) { fmt.Fprintln(streams.Err, m) },
	}
	store, err := openVaultStore(ctx, "")
	if err != nil {
		config.Level, err = proto.ParseLevel(level) // no vault: tailnet only, no loopback listener
		return config, err
	}
	defer func() { _ = store.Close() }()
	if level == "" {
		level, _, _ = store.GetEnv(devicesAuthEnv)
	}
	if config.Level, err = proto.ParseLevel(level); err != nil {
		return config, err
	}
	secret, err := auth.LoadRouterSecret(ctx, store)
	if err != nil {
		return config, err
	}
	signer, err := auth.NewSessionSigner(secret)
	if err != nil {
		return config, err
	}
	config.Loopback = func(token string) bool { _, err := signer.Verify(token); return err == nil }
	return config, nil
}

// deviceSessions projects the dispatch records to display metadata: no prompt, environment or output.
func deviceSessions(context.Context) ([]proto.SessionStatus, error) {
	read := tree.NewReader(dispatchDir()).Read()
	out := make([]proto.SessionStatus, 0, len(read.Records))
	for _, rec := range read.Records {
		if rec.Dispatch == nil {
			continue
		}
		out = append(out, proto.SessionStatus{
			ID: string(rec.Dispatch.ID), Name: string(rec.Dispatch.Route.Agent),
			Status: rec.Dispatch.Status, UpdatedAt: rec.Modified,
		})
	}
	return out, nil
}

// vaultScrubber masks every registered vault secret; with no vault only the built-in patterns apply.
func vaultScrubber(ctx context.Context) *redact.Scrubber {
	store, err := openVaultStore(ctx, "")
	if err != nil {
		return redact.NewScrubber()
	}
	defer func() { _ = store.Close() }()
	names, _ := store.ListSecrets()
	values := make([]string, 0, len(names))
	for _, name := range names {
		if v, err := store.GetSecret(ctx, name); err == nil {
			values = append(values, v)
		}
	}
	return redact.NewScrubber(values...)
}

// deviceRow is the listing of one device; the token verifier stays in the registry.
type deviceRow struct {
	ID       proto.DeviceID `json:"device_id"`
	Name     string         `json:"name"`
	Scope    proto.Scope    `json:"scope"`
	Node     string         `json:"tailscale_node"`
	User     string         `json:"tailscale_user"`
	PairedAt time.Time      `json:"paired_at"`
	LastSeen time.Time      `json:"last_seen"`
	Revoked  bool           `json:"revoked"`
}

func runDevicesApprove(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("remote devices approve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, code := parseFlags(fs, args, streams, printDevicesUsage)
	if code != -1 {
		return code
	}
	store, err := devices.Open(paths.StateDir())
	if err != nil {
		return failRuntime(streams, "remote devices approve", err)
	}
	if len(pos) == 1 {
		a, err := store.Approve(pos[0])
		if err != nil {
			return failRuntime(streams, "remote devices approve", err)
		}
		fmt.Fprintf(streams.Out, "approved %s (%s, %s scope) until %s\n", a.ID, a.Name, a.Scope,
			a.Expires.Local().Format("15:04"))
		return ExitOK
	}
	list, err := store.Approvals()
	if err != nil {
		return failRuntime(streams, "remote devices approve", err)
	}
	if len(list) == 0 {
		fmt.Fprintln(streams.Out, "no pending approvals")
	}
	for _, a := range list {
		state := "pending"
		if a.Approved {
			state = "approved"
		}
		fmt.Fprintln(streams.Out, truncate80(fmt.Sprintf("%s %-8s %-6s %s", a.ID, state, a.Scope, a.Name), 80))
	}
	return ExitOK
}

func runDevicesList(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("remote devices list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printDevicesUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "remote devices list", pos, *format); code != -1 {
		return code
	}
	store, err := devices.Open(paths.StateDir())
	if err != nil {
		return failRuntime(streams, "remote devices list", err)
	}
	list, err := store.List()
	if err != nil {
		return failRuntime(streams, "remote devices list", err)
	}
	rows := make([]deviceRow, 0, len(list))
	for _, d := range list {
		rows = append(rows, deviceRow{
			ID: d.DeviceID, Name: d.Name, Scope: firstScope(d.Scope), Node: d.TailscaleNode, User: d.TailscaleUser,
			PairedAt: d.PairedAt, LastSeen: d.LastSeen, Revoked: d.Revoked,
		})
	}
	if *format == "json" {
		return writeJSONExit(streams, rows)
	}
	if len(rows) == 0 {
		fmt.Fprintln(streams.Out, "no paired devices (run 'claude-code remote devices serve')")
	}
	for _, r := range rows {
		state := "active"
		if r.Revoked {
			state = "revoked"
		}
		line := fmt.Sprintf("%-14s %-18s %-8s %-6s seen %s", r.ID, r.Name, state, r.Scope,
			r.LastSeen.Local().Format("2006-01-02 15:04"))
		fmt.Fprintln(streams.Out, truncate80(line, 80))
	}
	return ExitOK
}

func runDevicesRevoke(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("remote devices revoke", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, code := parseFlags(fs, args, streams, printDevicesUsage)
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		paintUsage(streams.Err, printDevicesUsage)
		return ExitUsage
	}
	id, err := proto.ParseDeviceID(pos[0])
	if err != nil {
		return failRuntime(streams, "remote devices revoke", err)
	}
	store, err := devices.Open(paths.StateDir())
	if err != nil {
		return failRuntime(streams, "remote devices revoke", err)
	}
	if err := store.Revoke(id); err != nil {
		return failRuntime(streams, "remote devices revoke", err)
	}
	fmt.Fprintf(streams.Out, "revoked %s\n", id)
	return ExitOK
}

// firstScope reads a registry row written before scopes existed as view.
func firstScope(s proto.Scope) proto.Scope {
	if s == "" {
		return proto.View
	}
	return s
}
