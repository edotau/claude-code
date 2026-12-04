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
	"github.com/edotau/claude-code/internal/pair/devices"
	"github.com/edotau/claude-code/internal/pair/proto"
	"github.com/edotau/claude-code/internal/pair/server"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
)

// NewPairVerb returns the top-level "pair" verb: the tailnet-only status server and its device registry.
func NewPairVerb() Verb {
	return Verb{
		Name:    "pair",
		Summary: "serve status to paired tailnet devices; list or revoke them",
		Run:     runPair,
	}
}

var pairValueFlags = []string{"port", "format"}

func runPair(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "pair",
		valueFlags: pairValueFlags,
		subs: map[string]subVerbHandler{
			"serve":   runPairServe,
			"devices": runPairDevices,
			"revoke":  runPairRevoke,
		},
		usage: printPairUsage,
	})
}

func printPairUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code pair <subcommand> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  serve [--port N]              serve on this node's Tailscale address and")
	fmt.Fprintln(w, "                                print a one-time pairing link")
	fmt.Fprintln(w, "  devices [--format text|json]  list paired devices")
	fmt.Fprintln(w, "  revoke <id>                   revoke a paired device")
}

func runPairServe(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("pair serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	port := fs.Int("port", 0, "listen port on the Tailscale address (0 picks a free one)")
	pos, code := parseFlags(fs, args, streams, printPairUsage)
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		paintUsage(streams.Err, printPairUsage)
		return ExitUsage
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv, err := server.New(ctx, server.Config{
		StateDir: paths.StateDir(), Port: *port, Sessions: pairSessions, Scrubber: vaultScrubber(ctx),
	})
	if err != nil {
		return failRuntime(streams, "pair serve", err)
	}
	defer func() { _ = srv.Close() }()
	challenge, err := srv.MintPairing()
	if err != nil {
		return failRuntime(streams, "pair serve", err)
	}
	// The link is a credential: it goes to this terminal only, never to a log or a file.
	fmt.Fprintf(streams.Out, "serving on %s\n", srv.Address())
	fmt.Fprintf(streams.Out, "pair within %s: %s\n", server.PairingTTL, challenge.PairURI)
	if err := srv.Serve(ctx); err != nil && ctx.Err() == nil {
		return failRuntime(streams, "pair serve", err)
	}
	return ExitOK
}

// pairSessions projects the dispatch records to display metadata: no prompt, environment or output.
func pairSessions(context.Context) ([]proto.SessionStatus, error) {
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

// pairDeviceRow is the listing of one device; the token verifier stays in the registry.
type pairDeviceRow struct {
	ID       proto.DeviceID `json:"device_id"`
	Name     string         `json:"name"`
	Node     string         `json:"tailscale_node"`
	User     string         `json:"tailscale_user"`
	PairedAt time.Time      `json:"paired_at"`
	LastSeen time.Time      `json:"last_seen"`
	Revoked  bool           `json:"revoked"`
}

func runPairDevices(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("pair devices", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printPairUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "pair devices", pos, *format); code != -1 {
		return code
	}
	store, err := devices.Open(paths.StateDir())
	if err != nil {
		return failRuntime(streams, "pair devices", err)
	}
	list, err := store.List()
	if err != nil {
		return failRuntime(streams, "pair devices", err)
	}
	rows := make([]pairDeviceRow, 0, len(list))
	for _, d := range list {
		rows = append(rows, pairDeviceRow{
			ID: d.DeviceID, Name: d.Name, Node: d.TailscaleNode, User: d.TailscaleUser,
			PairedAt: d.PairedAt, LastSeen: d.LastSeen, Revoked: d.Revoked,
		})
	}
	if *format == "json" {
		return writeJSONExit(streams, rows)
	}
	if len(rows) == 0 {
		fmt.Fprintln(streams.Out, "no paired devices (run 'claude-code pair serve')")
	}
	for _, r := range rows {
		state := "active"
		if r.Revoked {
			state = "revoked"
		}
		line := fmt.Sprintf("%-28s %-18s %-8s seen %s", r.ID, r.Name, state, r.LastSeen.Local().Format("2006-01-02 15:04"))
		fmt.Fprintln(streams.Out, truncate80(line, 80))
	}
	return ExitOK
}

func runPairRevoke(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("pair revoke", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, code := parseFlags(fs, args, streams, printPairUsage)
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		paintUsage(streams.Err, printPairUsage)
		return ExitUsage
	}
	id, err := proto.ParseDeviceID(pos[0])
	if err != nil {
		return failRuntime(streams, "pair revoke", err)
	}
	store, err := devices.Open(paths.StateDir())
	if err != nil {
		return failRuntime(streams, "pair revoke", err)
	}
	if err := store.Revoke(id); err != nil {
		return failRuntime(streams, "pair revoke", err)
	}
	fmt.Fprintf(streams.Out, "revoked %s\n", id)
	return ExitOK
}
