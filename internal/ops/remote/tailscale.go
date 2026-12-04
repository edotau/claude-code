package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// NodeStatus is this node's own tailnet state.
type NodeStatus struct {
	Name             string   `json:"name"`
	DNSName          string   `json:"dns_name"`
	Backend          string   `json:"backend"` // Running, Stopped, NeedsLogin, ...
	Addresses        []string `json:"addresses"`
	Online           bool     `json:"online"`
	ExitNode         string   `json:"exit_node"` // the peer carrying this node's traffic; "" = none
	AdvertisedRoutes []string `json:"advertised_routes"`
	Warning          string   `json:"warning,omitempty"` // set when the routes could not be read
}

// Status reads this node's state; routes come from the local prefs, which may need operator rights.
func (c *Client) Status(ctx context.Context) (NodeStatus, error) {
	res, err := c.Tailscale(ctx, "status", "--json")
	if err != nil {
		return NodeStatus{}, err
	}
	var st status
	if err := json.Unmarshal(res.Stdout, &st); err != nil {
		return NodeStatus{}, fmt.Errorf("parse tailscale status: %w", err)
	}
	if st.Self == nil {
		return NodeStatus{}, errors.New("tailscale status has no Self node")
	}
	self := toMachine(*st.Self, true)
	out := NodeStatus{
		Name: self.Name, DNSName: self.DNSName, Backend: st.BackendState,
		Addresses: st.Self.TailscaleIP, Online: self.Online, AdvertisedRoutes: []string{},
	}
	for _, n := range st.Peer {
		if n.ExitNode {
			out.ExitNode = toMachine(n, false).Name
		}
	}
	routes, err := c.advertisedRoutes(ctx)
	if err != nil {
		out.Warning = "advertised routes unavailable: " + err.Error()
	}
	out.AdvertisedRoutes = routes
	return out, nil
}

func (c *Client) advertisedRoutes(ctx context.Context) ([]string, error) {
	res, err := c.Tailscale(ctx, "debug", "prefs")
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

// Tailscale runs the tailscale binary with args and captures its output.
func (c *Client) Tailscale(ctx context.Context, args ...string) (proc.Result, error) {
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

// Command returns the full argv, binary first, that Tailscale would run for args.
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

// ParseCIDRs splits a comma list and returns each prefix in canonical form.
func ParseCIDRs(list string) ([]string, error) {
	var out []string
	for _, raw := range strings.Split(list, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q (want e.g. 192.168.1.0/24)", raw)
		}
		out = append(out, p.String())
	}
	return out, nil
}
