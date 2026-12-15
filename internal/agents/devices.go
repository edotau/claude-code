package agents

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/ops/devices"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/verb"
)

var devicesValueFlags = []string{"port", "format", "auth", "grant", "url", "code", "name"}

// devicesAuthEnv is the vault env holding the standing admission level (D3); --auth overrides one run.
const devicesAuthEnv = "DEVICES_AUTH"

// RunRemoteDevices serves status to paired tailnet devices, manages their registry, and connects to other hosts.
func RunRemoteDevices(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, devicesSpec())
}

func devicesSpec() verb.Spec {
	return verb.Spec{
		Name:       "remote devices",
		Modes:      true,
		ValueFlags: devicesValueFlags,
		Commands: []verb.Command{
			{Name: "connect", Group: "CLIENT", Args: "<name> <host|pairing-link>", Summary: "record a host; a link redeems its code into the vault", Run: runDevicesConnect},
			{Name: "peers", Group: "CLIENT", Summary: "list recorded hosts", Run: runDevicesPeers},
			{Name: "approve", Group: "HOST", Args: "[<id>]", Summary: "approve a pending always-level connection; no id lists them", Run: runDevicesApprove},
			{Name: "list", Group: "HOST", Summary: "list paired devices", Run: runDevicesList},
			{Name: "revoke", Group: "HOST", Args: "<id>", Summary: "revoke a paired device", Run: runDevicesRevoke},
			{Name: "serve", Group: "HOST", Summary: "serve on this node's Tailscale address and loopback", Run: runDevicesServe},
		},
		Notes: []string{"Then: claude-code agents dashboard --tree --peer <name> (also status|wait|chatroom|dispatch)"},
	}
}

func runDevicesServe(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("remote devices --serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	port := fs.Int("port", devices.DefaultPort, "listen port on the Tailscale address (0 picks a free one)")
	auth := fs.String("auth", "", "admission level (tailnet|cached|always); default: vault env DEVICES_AUTH")
	grant := fs.String("grant", "view", "scope a redeemed pairing code receives (view|drive)")
	pos, code := verb.ParseFlags(fs, args, streams, devicesSpec().Usage("serve"))
	if code != -1 {
		return code
	}
	if len(pos) > 0 {
		verb.PaintUsage(streams.Err, devicesSpec().Usage("serve"))
		return verb.ExitUsage
	}
	config, err := devicesServeConfig(ctx, *port, *auth, *grant, streams)
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --serve", err)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv, err := devices.NewServer(ctx, config)
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --serve", err)
	}
	defer func() { _ = srv.Close() }()
	fmt.Fprintf(streams.Out, "serving on %s (level %s)\n", srv.Address(), srv.Level())
	if srv.Level() != devices.Always {
		challenge, err := srv.MintPairing()
		if err != nil {
			return verb.FailRuntime(streams, "remote devices --serve", err)
		}
		// The link is a credential: it goes to this terminal only, never to a log or a file.
		fmt.Fprintf(streams.Out, "pair within %s: %s\n", devices.PairingTTL, challenge.PairURI)
	}
	if err := srv.Serve(ctx); err != nil && ctx.Err() == nil {
		return verb.FailRuntime(streams, "remote devices --serve", err)
	}
	return verb.ExitOK
}

// devicesServeConfig resolves the level (flag, then vault env) and wires the loopback verifier to the router secret.
func devicesServeConfig(ctx context.Context, port int, level, grant string, streams verb.IO) (devices.Config, error) {
	scope, err := devices.ParseScope(grant)
	if err != nil {
		return devices.Config{}, err
	}
	config := devices.Config{
		StateDir: paths.StateDir(), Port: port, Grant: scope, Sessions: deviceSessions, Methods: devicesMethods(),
		Scrubber: vaultScrubber(ctx), Notify: func(m string) { fmt.Fprintln(streams.Err, m) },
	}
	store, err := gateway.OpenVaultStore(ctx, "")
	if err != nil {
		config.Level, err = devices.ParseLevel(level) // no vault: tailnet only, no loopback listener
		return config, err
	}
	defer func() { _ = store.Close() }()
	if level == "" {
		level, _, _ = store.GetEnv(devicesAuthEnv)
	}
	if config.Level, err = devices.ParseLevel(level); err != nil {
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
func deviceSessions(context.Context) ([]devices.SessionStatus, error) {
	read := tree.NewReader(DispatchDir()).Read()
	out := make([]devices.SessionStatus, 0, len(read.Records))
	for _, rec := range read.Records {
		if rec.Dispatch == nil {
			continue
		}
		out = append(out, devices.SessionStatus{
			ID: string(rec.Dispatch.ID), Name: string(rec.Dispatch.Route.Agent),
			Status: rec.Dispatch.Status, UpdatedAt: rec.Modified,
		})
	}
	return out, nil
}

// vaultScrubber masks every registered vault secret; with no vault only the built-in patterns apply.
func vaultScrubber(ctx context.Context) *redact.Scrubber {
	store, err := gateway.OpenVaultStore(ctx, "")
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
	ID       devices.DeviceID `json:"device_id"`
	Name     string           `json:"name"`
	Scope    devices.Scope    `json:"scope"`
	Node     string           `json:"tailscale_node"`
	User     string           `json:"tailscale_user"`
	PairedAt time.Time        `json:"paired_at"`
	LastSeen time.Time        `json:"last_seen"`
	Revoked  bool             `json:"revoked"`
}

func runDevicesRevoke(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("remote devices --revoke", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, code := verb.ParseFlags(fs, args, streams, devicesSpec().Usage("revoke"))
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		verb.PaintUsage(streams.Err, devicesSpec().Usage("revoke"))
		return verb.ExitUsage
	}
	id, err := devices.ParseDeviceID(pos[0])
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --revoke", err)
	}
	store, err := devices.Open(paths.StateDir())
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --revoke", err)
	}
	if err := store.Revoke(id); err != nil {
		return verb.FailRuntime(streams, "remote devices --revoke", err)
	}
	fmt.Fprintf(streams.Out, "revoked %s\n", id)
	return verb.ExitOK
}

// firstScope reads a registry row written before scopes existed as view.
func firstScope(s devices.Scope) devices.Scope {
	if s == "" {
		return devices.View
	}
	return s
}

// devicesMethods is the RPC surface a host serves; drive methods need the drive scope and a request id.
func devicesMethods() map[string]devices.Method {
	return map[string]devices.Method{
		"agents.tree":      {Call: rpcAgentsTree},
		"agents.status":    {Call: rpcAgentsStatus},
		"dispatches.get":   {Call: rpcDispatchesGet},
		"messages.read":    {Call: rpcMessagesRead},
		"messages.send":    {Drive: true, Call: rpcMessagesSend},
		"dispatches.start": {Drive: true, Call: rpcDispatchesStart},
	}
}

// peerRecord drops streamed output from a record copy: peers see status and route, not what the agent wrote.
func peerRecord(d *subagents.Dispatch) *subagents.Dispatch {
	if d == nil {
		return nil
	}
	c := *d
	c.PartialOutput = ""
	return &c
}

func peerRecords(read tree.ReadResult) tree.ReadResult {
	for i := range read.Records {
		read.Records[i].Dispatch = peerRecord(read.Records[i].Dispatch)
		read.Records[i].File = filepath.Base(read.Records[i].File)
	}
	return read
}

func rpcAgentsTree(context.Context, []byte) (any, error) {
	return tree.Build(peerRecords(tree.NewReader(DispatchDir()).Read())), nil
}

func rpcAgentsStatus(context.Context, []byte) (any, error) {
	read := peerRecords(tree.NewReader(DispatchDir()).Read())
	return agentsStatusReport{Records: verb.NonNilSlice(read.Records), Issues: read.Issues}, nil
}

type dispatchesGetParams struct {
	IDs []string `json:"ids"`
}

func rpcDispatchesGet(_ context.Context, raw []byte) (any, error) {
	var p dispatchesGetParams
	if err := json.Unmarshal(raw, &p); err != nil || len(p.IDs) == 0 || len(p.IDs) > 64 {
		return nil, errors.New("params: ids must hold 1 to 64 dispatch ids")
	}
	rows := lookupDispatches(tree.NewReader(DispatchDir()).Read(), p.IDs)
	for i := range rows {
		rows[i].Dispatch = peerRecord(rows[i].Dispatch)
	}
	return rows, nil
}

type messagesReadParams struct {
	Target string `json:"target,omitempty"` // @agent or #room history
	Reader string `json:"reader,omitempty"` // unread for this agent handle
	Limit  int    `json:"limit,omitempty"`
}

func rpcMessagesRead(_ context.Context, raw []byte) (any, error) {
	var p messagesReadParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, errors.New("params: invalid messages.read params")
	}
	store := openCoordStore()
	var msgs []subagents.Message
	var err error
	switch {
	case p.Target != "":
		msgs, err = store.History(p.Target, min(max(p.Limit, 1), 200))
	case p.Reader != "":
		msgs, err = store.Unread(p.Reader)
	default:
		return nil, errors.New("params: need target or reader")
	}
	return map[string]any{"schema": coordMsgSchema, "messages": verb.NonNilSlice(msgs)}, err
}

type messagesSendParams struct {
	From string `json:"from"`
	To   string `json:"to"`
	Type string `json:"type,omitempty"`
	Text string `json:"text"`
}

// rpcMessagesSend stores the message; a live session reads it at its next prompt, so the result says stored.
func rpcMessagesSend(_ context.Context, raw []byte) (any, error) {
	var p messagesSendParams
	if err := json.Unmarshal(raw, &p); err != nil || strings.TrimSpace(p.From) == "" || strings.TrimSpace(p.Text) == "" {
		return nil, errors.New("params: from and text are required")
	}
	kind := subagents.MessageType(cmp.Or(p.Type, "note"))
	if !kind.IsValid() {
		return nil, fmt.Errorf("params: invalid type %q", p.Type)
	}
	sent, err := openCoordStore().SendMessage(subagents.Message{From: p.From, To: p.To, Type: kind, Text: p.Text})
	return map[string]any{"delivery": "stored", "message": sent}, err
}

type dispatchesStartParams struct {
	Task      string   `json:"task"`
	Agent     string   `json:"agent,omitempty"`
	Provider  string   `json:"provider,omitempty"`
	Profile   string   `json:"profile,omitempty"`
	Model     string   `json:"model,omitempty"`
	Runner    string   `json:"runner,omitempty"`
	Tier      string   `json:"tier,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Pool      string   `json:"pool,omitempty"`
	Fallback  string   `json:"fallback,omitempty"`
	Surface   string   `json:"surface,omitempty"`
	Role      string   `json:"role,omitempty"`
	Timeout   string   `json:"timeout,omitempty"`
	Direct    bool     `json:"direct,omitempty"`
	Tools     *bool    `json:"tools,omitempty"`
	ReadOnly  bool     `json:"read_only,omitempty"`
	DryRun    bool     `json:"dry_run,omitempty"`
	Abilities []string `json:"abilities,omitempty"`
	Workdir   string   `json:"workdir,omitempty"` // absolute host directory; default is the serve process's directory
}

type dispatchCmdRunner func(ctx context.Context, args []string, stdin string) (stdout, stderr []byte, err error)

func runSelfDispatch(ctx context.Context, args []string, stdin string) ([]byte, []byte, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	var out, errOut bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), &out, &errOut
	err = cmd.Run()
	return out.Bytes(), errOut.Bytes(), err
}

func buildRPCDispatchArgs(p dispatchesStartParams) []string {
	mode := "--background"
	if p.DryRun {
		mode = "--dry-run"
	}
	args := []string{"agents", "dispatch", mode, "--format", "json"}
	pairs := [][2]string{
		{"--agent", p.Agent}, {"--provider", p.Provider}, {"--profile", p.Profile},
		{"--model", p.Model}, {"--runner", p.Runner}, {"--tier", p.Tier},
		{"--effort", p.Effort}, {"--pool", p.Pool}, {"--fallback", p.Fallback},
		{"--surface", p.Surface},
		{"--role", p.Role}, {"--timeout", p.Timeout}, {"--workdir", p.Workdir},
	}
	for _, f := range pairs {
		if f[1] != "" {
			args = append(args, f[0], f[1])
		}
	}
	if p.Direct {
		args = append(args, "--direct")
	}
	if p.ReadOnly {
		args = append(args, "--read-only")
	}
	if p.Tools != nil {
		args = append(args, fmt.Sprintf("--tools=%t", *p.Tools))
	}
	for _, a := range p.Abilities {
		if a != "" {
			args = append(args, "--ability", a)
		}
	}
	return append(args, "--", "-")
}

// rpcDispatchesStart runs this binary's own dispatch, so a peer start is a local start in every respect.
func rpcDispatchesStart(ctx context.Context, raw []byte) (any, error) {
	return rpcDispatchesStartWith(ctx, raw, runSelfDispatch)
}

func rpcDispatchesStartWith(ctx context.Context, raw []byte, run dispatchCmdRunner) (any, error) {
	var p dispatchesStartParams
	if err := json.Unmarshal(raw, &p); err != nil || strings.TrimSpace(p.Task) == "" {
		return nil, errors.New("params: task is required")
	}
	if p.Workdir != "" {
		if info, err := os.Stat(p.Workdir); err != nil || !info.IsDir() || !filepath.IsAbs(p.Workdir) {
			return nil, errors.New("params: workdir must be an existing absolute directory on the host")
		}
	}
	out, errOut, err := run(ctx, buildRPCDispatchArgs(p), p.Task)
	if p.DryRun {
		return decodeDryRunPreview(out, errOut, err)
	}
	if err != nil {
		return nil, fmt.Errorf("dispatch: %s", cmp.Or(strings.TrimSpace(string(errOut)), err.Error()))
	}
	var report bgDispatchReport
	if err := json.Unmarshal(out, &report); err != nil {
		return nil, fmt.Errorf("dispatch: unreadable report: %w", err)
	}
	return report, nil
}

// decodeDryRunPreview keeps a valid preview even when dry-run exits non-zero because no route matched.
func decodeDryRunPreview(out, errOut []byte, runErr error) (dispatchPreview, error) {
	var preview dispatchPreview
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &preview); err == nil {
			return preview, nil
		} else if runErr == nil {
			return dispatchPreview{}, fmt.Errorf("dispatch: unreadable preview: %w", err)
		}
	}
	if runErr != nil {
		return dispatchPreview{}, fmt.Errorf("dispatch: %s", cmp.Or(strings.TrimSpace(string(errOut)), runErr.Error()))
	}
	return dispatchPreview{}, errors.New("dispatch: empty dry-run preview")
}
