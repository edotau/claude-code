package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os/exec"
	"regexp"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// NodeStatus is this node's tailnet state; ExitNode is the carrying peer, Warning is set when routes were unreadable.
type NodeStatus struct {
	Name             string   `json:"name"`
	DNSName          string   `json:"dns_name"`
	Backend          string   `json:"backend"`
	Addresses        []string `json:"addresses"`
	Online           bool     `json:"online"`
	ExitNode         string   `json:"exit_node"`
	AdvertisedRoutes []string `json:"advertised_routes"`
	Warning          string   `json:"warning,omitempty"`
}

// Status reads this node's state; routes come from the local prefs, which may need operator rights.
func (c *Client) Status(ctx context.Context) (NodeStatus, error) {
	st, err := c.readStatus(ctx)
	if err != nil {
		return NodeStatus{}, err
	}
	if st.Self == nil {
		return NodeStatus{}, errors.New("tailscale status has no Self node")
	}
	self := toMachine(*st.Self, true)
	out := NodeStatus{
		Name: self.Name, DNSName: self.DNSName, Backend: st.BackendState,
		Addresses: st.Self.TailscaleIP, Online: self.Online,
	}
	if out.Addresses == nil {
		out.Addresses = []string{}
	}
	for _, n := range st.Peer {
		if n.ExitNode {
			out.ExitNode = toMachine(n, false).Name
		}
	}
	if out.AdvertisedRoutes, err = c.advertisedRoutes(ctx); err != nil {
		out.Warning = "advertised routes unavailable: " + err.Error()
	}
	return out, nil
}

// readStatus is the one `tailscale status --json` read behind both the machine list and this node's state.
func (c *Client) readStatus(ctx context.Context) (status, error) {
	res, err := c.tailscale(ctx, "status", "--json")
	if err != nil {
		return status{}, err
	}
	var st status
	if err := json.Unmarshal(res.Stdout, &st); err != nil {
		return status{}, fmt.Errorf("parse tailscale status: %w", err)
	}
	return st, nil
}

func (c *Client) advertisedRoutes(ctx context.Context) ([]string, error) {
	res, err := c.tailscale(ctx, "debug", "prefs")
	if err != nil {
		return []string{}, err
	}
	var prefs struct {
		AdvertiseRoutes []string `json:"AdvertiseRoutes"`
	}
	if err := json.Unmarshal(res.Stdout, &prefs); err != nil {
		return []string{}, fmt.Errorf("parse tailscale prefs: %w", err)
	}
	if prefs.AdvertiseRoutes == nil {
		return []string{}, nil
	}
	return prefs.AdvertiseRoutes, nil
}

// tailscale runs a read-only tailscale command and captures its output.
func (c *Client) tailscale(ctx context.Context, args ...string) (proc.Result, error) {
	bin, err := c.tailscaleBinary()
	if err != nil {
		return proc.Result{}, err
	}
	res, err := proc.Run(ctx, proc.Spec{Name: bin, Args: args, Grace: c.opts.Grace})
	if err != nil {
		return res, fmt.Errorf("tailscale %s: %w: %s", args[0], err, strings.TrimSpace(string(res.Stderr)))
	}
	return res, nil
}

// Read runs a read-only tailscale command (ip, whois) and returns its stdout.
func (c *Client) Read(ctx context.Context, args ...string) ([]byte, error) {
	res, err := c.tailscale(ctx, args...)
	return res.Stdout, err
}

// Apply runs a state-changing tailscale command on the caller's stdio: `up` prints a login URL, then waits.
func (c *Client) Apply(ctx context.Context, args []string, s Streams) error {
	if len(args) == 0 {
		return errors.New("tailscale: no subcommand to run")
	}
	bin, err := c.tailscaleBinary()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s.Stdin, s.Stdout, s.Stderr
	cmd.WaitDelay = c.opts.Grace
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("tailscale %s: %w", args[0], err)
	}
	return nil
}

// Command returns the full argv, binary first, that Apply would run for args.
func (c *Client) Command(args []string) ([]string, error) {
	bin, err := c.tailscaleBinary()
	if err != nil {
		return nil, err
	}
	return append([]string{bin}, args...), nil
}

// ExitNodeArgs advertises this node as an exit node, or stops advertising.
func ExitNodeArgs(on bool) []string {
	return []string{"set", fmt.Sprintf("--advertise-exit-node=%t", on)}
}

// RouteArgs sends this node's traffic through peer, or back to direct when peer is "".
func RouteArgs(peer string) []string { return []string{"set", "--exit-node=" + peer} }

// SubnetArgs advertises exactly the given CIDRs; none withdraws them all.
func SubnetArgs(cidrs []string) []string {
	return []string{"set", "--advertise-routes=" + strings.Join(cidrs, ",")}
}

// ConnectArgs joins the tailnet, optionally advertising this node as an exit node.
func ConnectArgs(advertiseExit bool) []string {
	args := []string{"up"}
	if advertiseExit {
		args = append(args, "--advertise-exit-node")
	}
	return args
}

// ParseCIDRs splits a comma list; like tailscale it refuses host bits, so a mistyped mask is not advertised.
func ParseCIDRs(list string) ([]string, error) {
	var out []string
	for raw := range strings.SplitSeq(list, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q (want e.g. 192.168.1.0/24)", raw)
		}
		if p != p.Masked() {
			return nil, fmt.Errorf("invalid CIDR %q: host bits set (its network is %s)", raw, p.Masked())
		}
		out = append(out, p.String())
	}
	return out, nil
}

// ModeFlags lists the mode flags given, in a stable order.
func ModeFlags(set map[string]bool) []string {
	var out []string
	for _, n := range []string{"connect", "exit-node", "route", "subnet"} {
		if set[n] {
			out = append(out, "--"+n)
		}
	}
	return out
}

func TailscaleConflict(set map[string]bool, positional int) string {
	modes := ModeFlags(set)
	readOnly := len(modes) == 0
	switch {
	case positional > 0:
		return "unexpected argument"
	case len(modes) > 1:
		return "choose one mode flag, got " + strings.Join(modes, " and ")
	case set["format"] && !readOnly:
		return "--format applies only to status"
	case set["dry-run"] && readOnly:
		return "--dry-run applies only to --connect, --exit-node, --route and --subnet"
	case set["advertise-exit"] && !set["connect"]:
		return "--advertise-exit needs --connect"
	}
	return ""
}

func OrNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func TailscaleRouteArgv(peer string, machines []Machine) ([]string, error) {
	switch peer {
	case "off":
		return RouteArgs(""), nil
	case "":
		return nil, fmt.Errorf("--route needs a peer name or off")
	}
	m, err := findMachine(machines, peer)
	if err != nil {
		return nil, err
	}
	if m.Self {
		return nil, fmt.Errorf("%q is this machine; pick a peer", peer)
	}
	return RouteArgs(m.DNSName), nil
}

// checkMarker is the line Tailscale SSH prints when its policy wants the person to approve the session first.
const checkMarker = "Tailscale SSH requires an additional check"

var checkLink = regexp.MustCompile(`(?m)^#? ?To authenticate, visit: (https?://\S+)`)

// CheckError says Tailscale SSH on a machine waits for the person's approval at URL before it lets a session in.
type CheckError struct {
	Machine string
	URL     string
}

func (e *CheckError) Error() string {
	return fmt.Sprintf("Tailscale SSH to %s needs your approval first: open %s, then run this again", e.Machine, e.URL)
}

// checkWatch passes ssh's stderr through and hands over Tailscale SSH's approval link the first time it appears.
type checkWatch struct {
	out   io.Writer
	found chan string
	mu    sync.Mutex
	tail  string
	sent  bool
}

func (w *checkWatch) Write(p []byte) (int, error) {
	w.mu.Lock()
	if !w.sent {
		w.tail += string(p)
		if len(w.tail) > 2048 {
			w.tail = w.tail[len(w.tail)-2048:]
		}
		if m := checkLink.FindStringSubmatch(w.tail); m != nil && strings.Contains(w.tail, checkMarker) {
			w.sent = true
			w.found <- m[1]
		}
	}
	w.mu.Unlock()
	if w.out == nil {
		return len(p), nil
	}
	return w.out.Write(p)
}
