package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/ops/remote"
)

// Identity uses stable node and numeric user ids; mutable names never decide admission.
// A tagged node has an empty User and is admitted only after redeeming a pairing challenge.
type Identity struct {
	Node string
	User string
}

// TailscaleAddress is the only bind-address source. No wildcard, loopback or LAN address is accepted.
func TailscaleAddress(ctx context.Context) (netip.Addr, error) {
	data, err := tailscale(ctx, "ip", "-4")
	if err != nil {
		return netip.Addr{}, err
	}
	fields := strings.Fields(string(data))
	if len(fields) != 1 {
		return netip.Addr{}, errors.New("tailscale ip -4 must return exactly one address")
	}
	ip, err := netip.ParseAddr(fields[0])
	if err != nil || !ip.Is4() || !tailnetAddress(ip) {
		return netip.Addr{}, errors.New("tailscale ip -4 returned a non-tailnet IPv4 address")
	}
	return ip, nil
}

// WhoIs is the sole identity lookup. Callers must pass the socket peer, never a forwarding header.
func WhoIs(ctx context.Context, remoteIP string) (Identity, error) {
	ip, err := netip.ParseAddr(remoteIP)
	if err != nil || !tailnetAddress(ip) {
		return Identity{}, errors.New("peer is not a Tailscale address")
	}
	data, err := tailscale(ctx, "whois", "--json", ip.String())
	if err != nil {
		return Identity{}, err
	}
	var response whoisReply
	if err := json.Unmarshal(data, &response); err != nil {
		return Identity{}, fmt.Errorf("decode Tailscale identity: %w", err)
	}
	return response.identity(ip)
}

type whoisReply struct {
	Node *struct {
		StableID  string
		User      json.Number
		Tags      []string
		Addresses []netip.Prefix
	}
	UserProfile *struct {
		ID json.Number
	}
}

func (reply whoisReply) identity(ip netip.Addr) (Identity, error) {
	if reply.Node == nil || reply.Node.StableID == "" {
		return Identity{}, errors.New("Tailscale did not identify a node")
	}
	// Use node addresses, not AllowedIPs: a routed subnet must not impersonate its router.
	if !hasAddress(reply.Node.Addresses, ip) {
		return Identity{}, errors.New("Tailscale identity does not own the socket peer address")
	}
	identity := Identity{Node: reply.Node.StableID}
	if len(reply.Node.Tags) != 0 {
		return identity, nil
	}
	if reply.UserProfile == nil || reply.UserProfile.ID != reply.Node.User {
		return Identity{}, errors.New("Tailscale did not identify the node's user")
	}
	user, err := strconv.ParseUint(string(reply.UserProfile.ID), 10, 64)
	if err != nil || user == 0 {
		return Identity{}, errors.New("Tailscale returned an invalid user id")
	}
	identity.User = strconv.FormatUint(user, 10)
	return identity, nil
}

func hasAddress(prefixes []netip.Prefix, ip netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Bits() == prefix.Addr().BitLen() && prefix.Addr().Unmap() == ip.Unmap() {
			return true
		}
	}
	return false
}

func tailnetAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.Zone() == "" && (netip.MustParsePrefix("100.64.0.0/10").Contains(ip) ||
		netip.MustParsePrefix("fd7a:115c:a1e0::/48").Contains(ip))
}

// tailnet shares remote's binary lookup (PATH, then the macOS app's CLI) so both packages find the same tailscale.
var tailnet = remote.New(remote.Options{Grace: time.Second})

func tailscale(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := tailnet.Read(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("Tailscale CLI unavailable: %w", err)
	}
	return out, nil
}
