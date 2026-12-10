package agents

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/ops/remote"
	"github.com/edotau/claude-code/internal/ops/remote/devices"
	"github.com/edotau/claude-code/internal/ops/remote/devices/client"
	"github.com/edotau/claude-code/internal/ops/remote/devices/server"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb"
)

const devicesConnectLine = "claude-code remote devices --connect <name> <host|pairing-link> [--port N] [--approve] [--name D]"

func runDevicesConnect(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("remote devices --connect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	port := fs.Int("port", server.DefaultPort, "the host's devices port")
	approve := fs.Bool("approve", false, "ask the host for an always-level approval")
	device := fs.String("name", defaultDeviceName(), "this machine's name as the host lists it")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(devicesConnectLine))
	if code != -1 {
		return code
	}
	if len(pos) != 2 || !devices.ValidPeerName(pos[0]) {
		verb.UsageLine(devicesConnectLine)(streams.Err)
		return verb.ExitUsage
	}
	base, pairCode, err := peerTarget(ctx, pos[1], *port)
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --connect", err)
	}
	peer := devices.Peer{Name: pos[0], URL: base}
	token, note, err := peerCredential(ctx, client.New(base, ""), pairCode, *approve, *device)
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --connect", err)
	}
	if token != "" {
		if err := storePeerToken(ctx, peer.Name, token); err != nil {
			return verb.FailRuntime(streams, "remote devices --connect", err)
		}
		peer.HasToken = true
	}
	if err := devices.SavePeer(paths.StateDir(), peer); err != nil {
		return verb.FailRuntime(streams, "remote devices --connect", err)
	}
	fmt.Fprintf(streams.Out, "peer %s -> %s: %s\n", peer.Name, peer.URL, note)
	return verb.ExitOK
}

// peerCredential redeems a code, asks for approval, or checks the tailnet level, in that order of precedence.
func peerCredential(ctx context.Context, c *client.Client, pairCode string, approve bool, name string) (string, string, error) {
	switch {
	case pairCode != "":
		result, err := c.Redeem(ctx, pairCode, name)
		if err != nil {
			return "", "", err
		}
		return result.Token, fmt.Sprintf("paired as %s (%s scope)", result.Device.DeviceID, firstScope(result.Device.Scope)), nil
	case approve:
		ticket, err := c.RequestApproval(ctx, name)
		if err != nil {
			return "", "", err
		}
		return ticket.Token, "on the host run: claude-code remote devices --approve " + ticket.ID, nil
	}
	st, err := c.Status(ctx)
	if err != nil {
		return "", "", fmt.Errorf("%w (pass the host's pairing link, or --approve)", err)
	}
	return "", fmt.Sprintf("admitted at level %s (%s scope)", st.Level, st.Scope), nil
}

// peerTarget accepts a pairing link (its fragment carries the code) or a tailnet machine name.
func peerTarget(ctx context.Context, target string, port int) (string, string, error) {
	if strings.HasPrefix(target, "http://") {
		u, err := url.Parse(target)
		if err != nil || u.Host == "" {
			return "", "", errors.New("pairing link is not a URL")
		}
		frag, _ := url.ParseQuery(u.Fragment)
		return "http://" + u.Host, frag.Get("c"), nil
	}
	out, err := remote.New(remote.Options{}).Read(ctx, "ip", "-4", target)
	if err != nil {
		return "", "", err
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 || net.ParseIP(fields[0]) == nil {
		return "", "", fmt.Errorf("tailscale has no IPv4 address for %q", target)
	}
	return "http://" + net.JoinHostPort(fields[0], strconv.Itoa(port)), "", nil
}

func storePeerToken(ctx context.Context, name, token string) error {
	store, err := gateway.OpenVaultStore(ctx, "")
	if err != nil {
		return fmt.Errorf("the peer token needs the vault: %w", err)
	}
	defer func() { _ = store.Close() }()
	return store.SetSecret(ctx, devices.TokenName(name), token)
}

func defaultDeviceName() string {
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	return cmp.Or(host, "device")
}

func runDevicesPeers(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("remote devices --peers", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, devicesSpec().Usage("peers"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "remote devices --peers", pos, *format); code != -1 {
		return code
	}
	peers, err := devices.LoadPeers(paths.StateDir())
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --peers", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, peers)
	}
	if len(peers) == 0 {
		fmt.Fprintln(streams.Out, "no peers (run 'claude-code remote devices --connect <name> <host>')")
	}
	for _, p := range peers {
		fmt.Fprintf(streams.Out, "%-20s %-28s token=%t\n", p.Name, p.URL, p.HasToken)
	}
	return verb.ExitOK
}

// splitPeerFlag pulls --peer N (or --peer=N) out of an agents subcommand's args.
func splitPeerFlag(args []string) (string, []string) {
	for i, a := range args {
		if a == "--" {
			break
		}
		if v, ok := strings.CutPrefix(a, "--peer="); ok {
			return v, append(append([]string{}, args[:i]...), args[i+1:]...)
		}
		if a == "--peer" && i+1 < len(args) {
			return args[i+1], append(append([]string{}, args[:i]...), args[i+2:]...)
		}
	}
	return "", args
}

func openPeer(ctx context.Context, name string) (*client.Client, error) {
	peer, err := devices.FindPeer(paths.StateDir(), name)
	if err != nil {
		return nil, err
	}
	c := client.New(peer.URL, "")
	if !peer.HasToken {
		return c, nil
	}
	store, err := gateway.OpenVaultStore(ctx, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	if c.Token, err = store.GetSecret(ctx, devices.TokenName(name)); err != nil {
		return nil, fmt.Errorf("peer %s token: %w", name, err)
	}
	return c, nil
}

// runAgentsPeer runs one agents subcommand against a recorded host instead of the local stores.
func runAgentsPeer(ctx context.Context, sub, peer string, args []string, streams verb.IO) int {
	c, err := openPeer(ctx, peer)
	if err != nil {
		return verb.FailRuntime(streams, "agents "+sub, err)
	}
	switch sub {
	case "dashboard":
		return peerTree(ctx, c, args, streams)
	case "tree": // the spelling a session started before the fold still sends: the same call with --tree
		return peerTree(ctx, c, append([]string{"--tree"}, args...), streams)
	case "status":
		return peerStatus(ctx, c, args, streams)
	case "wait":
		return peerWait(ctx, c, args, streams)
	case "chatroom", "msg":
		return peerMsg(ctx, c, args, streams)
	case "dispatch", "ask":
		return peerDispatch(ctx, c, args, streams)
	}
	fmt.Fprintf(streams.Err, "claude-code agents %s: --peer works with dashboard --tree, status, wait, msg and dispatch\n", sub)
	return verb.ExitUsage
}

func peerFormat(name string, args []string, streams verb.IO) (string, int) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code "+name+" --peer <name> [--format text|json]"))
	if code != -1 {
		return "", code
	}
	return *format, verb.CheckTextJSON(streams, name, pos, *format)
}

func peerTree(ctx context.Context, c *client.Client, args []string, streams verb.IO) int {
	f, code := parseDashboardFlags(args, streams)
	if code != -1 {
		return code
	}
	if !f.tree {
		fmt.Fprintln(streams.Err, "claude-code agents dashboard: --peer requires --tree")
		return verb.ExitUsage
	}
	var built tree.Tree
	if err := c.Call(ctx, "agents.tree", "", struct{}{}, &built); err != nil {
		return verb.FailRuntime(streams, "agents dashboard", err)
	}
	return renderDashboardTree(streams, built, f)
}

func peerStatus(ctx context.Context, c *client.Client, args []string, streams verb.IO) int {
	format, code := peerFormat("agents status", args, streams)
	if code != -1 {
		return code
	}
	var report agentsStatusReport
	if err := c.Call(ctx, "agents.status", "", struct{}{}, &report); err != nil {
		return verb.FailRuntime(streams, "agents status", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	formatAgentsStatusText(streams.Out, report)
	return verb.ExitOK
}

// peerWait polls the host's records; the host owns liveness, so a lost contact is reported, never read as exited.
func peerWait(ctx context.Context, c *client.Client, args []string, streams verb.IO) int {
	a, code := parseDispatchIDs("agents wait", agentsWaitLine, args, streams, 30*time.Minute)
	if code != -1 {
		return code
	}
	if a.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.timeout)
		defer cancel()
	}
	var rows []dispatchRow
	for {
		err := c.Call(ctx, "dispatches.get", "", dispatchesGetParams{IDs: a.ids}, &rows)
		if err != nil && ctx.Err() == nil {
			return verb.FailRuntime(streams, "agents wait", fmt.Errorf("host unverifiable: %w", err))
		}
		if !anyRunning(rows) || ctx.Err() != nil {
			return renderDispatchRows(streams, rows, a.format, dispatchEndedOK)
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

func anyRunning(rows []dispatchRow) bool {
	for _, r := range rows {
		if r.Status == string(status.DispatchRunning) {
			return true
		}
	}
	return false
}

func peerMsg(ctx context.Context, c *client.Client, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents msg", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a coordMsgArgs
	fs.StringVar(&a.from, "from", "", "sender (send) or reader (unread) agent handle")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.StringVar(&a.kind, "type", "note", "message type")
	fs.IntVar(&a.limit, "limit", 20, "history size")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code agents msg --peer <name> [@to|#room] [text...] --from <agent> [--type T] [--format text|json]"))
	if code != -1 {
		return code
	}
	target, text := splitCoordTarget(pos)
	if text != "" {
		var sent map[string]any
		params := messagesSendParams{From: a.from, To: target, Type: a.kind, Text: text}
		if err := c.Call(ctx, "messages.send", newRequestID(), params, &sent); err != nil {
			return verb.FailRuntime(streams, "agents msg", err)
		}
		return verb.WriteJSONExit(streams, sent)
	}
	var read struct {
		Messages []subagents.Message `json:"messages"`
	}
	params := messagesReadParams{Target: target, Reader: a.from, Limit: a.limit}
	err := c.Call(ctx, "messages.read", "", params, &read)
	return renderCoordMsgs(streams, "agents msg", read.Messages, err, a.format)
}

func peerDispatch(ctx context.Context, c *client.Client, args []string, streams verb.IO) int {
	var df dispatchFlags
	fs := newDispatchFlagSet(&df)
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsDispatchLine))
	if code != -1 {
		return code
	}
	if code := resolveDispatchTask(&df, pos, streams); code != -1 {
		return code
	}
	if df.rf.Format == dispatchStream { // a peer returns one reply, not an event stream
		verb.UsageLine(agentsDispatchLine)(streams.Err)
		return verb.ExitUsage
	}
	params := buildPeerDispatchParams(fs, df, df.rf.Task)
	if df.dryRun {
		var preview dispatchPreview
		if err := c.Call(ctx, "dispatches.start", newRequestID(), params, &preview); err != nil {
			return verb.FailRuntime(streams, "agents dispatch", err)
		}
		return renderDispatchPreview(streams, preview, nil, df.rf.Format)
	}
	var rep bgDispatchReport
	if err := c.Call(ctx, "dispatches.start", newRequestID(), params, &rep); err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	if df.rf.Format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "dispatch: %s  status: %s  agent: %s  model: %s (on peer)\n", rep.ID, rep.Status, rep.Agent, rep.Model)
	return verb.ExitOK
}

func buildPeerDispatchParams(fs *flag.FlagSet, df dispatchFlags, task string) dispatchesStartParams {
	params := dispatchesStartParams{
		Task:      task,
		Agent:     df.agent,
		Provider:  df.rf.Provider,
		Profile:   df.rf.Profile,
		Model:     df.rf.Model,
		Runner:    df.rf.Runner,
		Tier:      df.rf.Tier,
		Effort:    df.rf.Effort,
		Pool:      df.rf.Pool,
		Fallback:  df.rf.Fallback,
		Role:      df.role,
		Direct:    df.rf.Direct,
		DryRun:    df.dryRun,
		Abilities: formatDispatchAbilities(df.abilities),
		Workdir:   df.workdir,
	}
	if df.timeout > 0 {
		params.Timeout = df.timeout.String()
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "tools" {
			v := df.tools
			params.Tools = &v
		}
	})
	return params
}

func formatDispatchAbilities(list abilityFlag) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, a := range list {
		v := string(a.Ability)
		if a.Via != "" {
			v += "=" + string(a.Via)
		}
		out = append(out, v)
	}
	return out
}

func newRequestID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func runDevicesApprove(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("remote devices --approve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pos, code := verb.ParseFlags(fs, args, streams, devicesSpec().Usage("approve"))
	if code != -1 {
		return code
	}
	store, err := devices.Open(paths.StateDir())
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --approve", err)
	}
	if len(pos) == 1 {
		a, err := store.Approve(pos[0])
		if err != nil {
			return verb.FailRuntime(streams, "remote devices --approve", err)
		}
		fmt.Fprintf(streams.Out, "approved %s (%s, %s scope) until %s\n", a.ID, a.Name, a.Scope,
			a.Expires.Local().Format("15:04"))
		return verb.ExitOK
	}
	list, err := store.Approvals()
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --approve", err)
	}
	if len(list) == 0 {
		fmt.Fprintln(streams.Out, "no pending approvals")
	}
	for _, a := range list {
		state := "pending"
		if a.Approved {
			state = "approved"
		}
		fmt.Fprintln(streams.Out, textx.Truncate(fmt.Sprintf("%s %-8s %-6s %s", a.ID, state, a.Scope, a.Name), 80))
	}
	return verb.ExitOK
}

func runDevicesList(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("remote devices --list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, devicesSpec().Usage("list"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "remote devices --list", pos, *format); code != -1 {
		return code
	}
	store, err := devices.Open(paths.StateDir())
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --list", err)
	}
	list, err := store.List()
	if err != nil {
		return verb.FailRuntime(streams, "remote devices --list", err)
	}
	rows := make([]deviceRow, 0, len(list))
	for _, d := range list {
		rows = append(rows, deviceRow{
			ID: d.DeviceID, Name: d.Name, Scope: firstScope(d.Scope), Node: d.TailscaleNode, User: d.TailscaleUser,
			PairedAt: d.PairedAt, LastSeen: d.LastSeen, Revoked: d.Revoked,
		})
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, rows)
	}
	if len(rows) == 0 {
		fmt.Fprintln(streams.Out, "no paired devices (run 'claude-code remote devices --serve')")
	}
	for _, r := range rows {
		state := "active"
		if r.Revoked {
			state = "revoked"
		}
		line := fmt.Sprintf("%-14s %-18s %-8s %-6s seen %s", r.ID, r.Name, state, r.Scope,
			r.LastSeen.Local().Format("2006-01-02 15:04"))
		fmt.Fprintln(streams.Out, textx.Truncate(line, 80))
	}
	return verb.ExitOK
}
