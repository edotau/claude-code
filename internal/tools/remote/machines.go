// Package remote reaches other tailnet machines over ssh; Tailscale names them and carries the traffic.
package remote

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

// macAppCLI is the CLI bundled inside the macOS app, used when no tailscale is on PATH.
const macAppCLI = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// Options points the package at binaries and sets its timeouts; zero values take the defaults below.
type Options struct {
	Tailscale      string        // tailscale binary; "" = PATH, then the macOS app's CLI
	SSH            string        // ssh binary; "" = "ssh" on PATH
	Harness        string        // the far side's harness binary; "" = "claude-code"
	ConnectTimeout time.Duration // ssh ConnectTimeout; 0 = 5s
	Grace          time.Duration // SIGTERM to SIGKILL wait on cancel; 0 = 2s
}

// Client runs every operation with one set of options; resolved caches whether each MagicDNS name resolves here.
type Client struct {
	opts     Options
	resolved sync.Map
}

// New fills the defaults once so every call sees the same values.
func New(opts Options) *Client {
	if opts.SSH == "" {
		opts.SSH = "ssh"
	}
	if opts.Harness == "" {
		opts.Harness = "claude-code"
	}
	if opts.ConnectTimeout <= 0 {
		opts.ConnectTimeout = 5 * time.Second
	}
	if opts.Grace <= 0 {
		opts.Grace = 2 * time.Second
	}
	return &Client{opts: opts}
}

// Machine is one tailnet node as `tailscale status --json` reports it.
type Machine struct {
	DNSName      string `json:"dns_name"` // MagicDNS name without the trailing dot; the ssh destination
	Name         string `json:"name"`     // first label of DNSName
	OS           string `json:"os"`
	Online       bool   `json:"online"`
	Self         bool   `json:"self"`          // this node
	ExitNode     bool   `json:"exit_node"`     // this node's active exit node
	TailscaleSSH bool   `json:"tailscale_ssh"` // the node advertises Tailscale SSH host keys
	Gateway      bool   `json:"gateway"`       // serves subnet routes or offers an exit node: network gear, not a harness host
	Addr         string `json:"addr,omitempty"`
}

// IsWindows reports whether Tailscale tagged this node's OS as Windows.
func (m Machine) IsWindows() bool {
	return strings.EqualFold(strings.TrimSpace(m.OS), "windows")
}

// IsDarwin reports whether Tailscale tagged this node's OS as macOS/Darwin.
func (m Machine) IsDarwin() bool {
	osName := strings.TrimSpace(m.OS)
	return strings.EqualFold(osName, "macos") || strings.EqualFold(osName, "darwin")
}

func (m Machine) isDesktopOS() bool {
	return m.IsWindows() || m.IsDarwin()
}

// isMobileOS names the Tailscale OS tags of phones, tablets and TVs, which run no ssh server.
func (m Machine) isMobileOS() bool {
	osName := strings.TrimSpace(m.OS)
	return strings.EqualFold(osName, "ios") || strings.EqualFold(osName, "android") || strings.EqualFold(osName, "tvos")
}

// IsLocalHost reports whether host targets loopback/local directly rather than a tailnet peer.
func IsLocalHost(host string) bool {
	switch strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), ".")) {
	case "local", "localhost", "127.0.0.1", "::1", "[::1]":
		return true
	default:
		return false
	}
}

type statusNode struct {
	DNSName     string   `json:"DNSName"`
	TailscaleIP []string `json:"TailscaleIPs"`
	OS          string   `json:"OS"`
	Online      bool     `json:"Online"`
	ExitNode    bool     `json:"ExitNode"`
	SSHHostKeys []string `json:"sshHostKeys"`
	// PrimaryRoutes lists the subnet routes this node currently serves; ExitNodeOption means it offers an exit node.
	PrimaryRoutes  []string `json:"PrimaryRoutes"`
	ExitNodeOption bool     `json:"ExitNodeOption"`
}

type status struct {
	BackendState string                `json:"BackendState"`
	Self         *statusNode           `json:"Self"`
	Peer         map[string]statusNode `json:"Peer"`
}

// Machines lists this node first, then peers by name.
func (c *Client) Machines(ctx context.Context) ([]Machine, error) {
	st, err := c.readStatus(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Machine, 0, len(st.Peer)+1)
	if st.Self != nil {
		out = append(out, toMachine(*st.Self, true))
	}
	peers := make([]Machine, 0, len(st.Peer))
	for _, n := range st.Peer {
		peers = append(peers, toMachine(n, false))
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].DNSName < peers[j].DNSName })
	return append(out, peers...), nil
}

func toMachine(n statusNode, self bool) Machine {
	dns := strings.TrimSuffix(n.DNSName, ".")
	name, _, _ := strings.Cut(dns, ".")
	return Machine{
		DNSName: dns, Name: name, OS: n.OS, Online: n.Online, Self: self,
		ExitNode: n.ExitNode && !self, TailscaleSSH: len(n.SSHHostKeys) > 0,
		Gateway: len(n.PrimaryRoutes) > 0 || n.ExitNodeOption, Addr: tailnetAddr(n.TailscaleIP),
	}
}

// tailnetAddr picks the node's IPv4 tailnet address, else its first one.
func tailnetAddr(ips []string) string {
	for _, ip := range ips {
		if a, err := netip.ParseAddr(ip); err == nil && a.Is4() {
			return ip
		}
	}
	if len(ips) > 0 {
		return ips[0]
	}
	return ""
}

// destination ends ssh's argv; a MagicDNS name this host cannot resolve is reached by its tailnet IP instead.
func (c *Client) destination(ctx context.Context, m Machine) []string {
	if m.Addr == "" || c.resolves(ctx, m.DNSName) {
		return []string{"--", m.DNSName}
	}
	return []string{"-o", "HostKeyAlias=" + m.DNSName, "--", m.Addr}
}

// resolves reports false only for a definite not-found answer, so a slow resolver keeps the MagicDNS name.
func (c *Client) resolves(ctx context.Context, name string) bool {
	if v, ok := c.resolved.Load(name); ok {
		return v.(bool)
	}
	ctx, cancel := context.WithTimeout(ctx, c.opts.ConnectTimeout)
	defer cancel()
	_, err := net.DefaultResolver.LookupHost(ctx, name)
	dnsErr, isDNS := errors.AsType[*net.DNSError](err)
	ok := err == nil || !isDNS || !dnsErr.IsNotFound
	c.resolved.Store(name, ok)
	return ok
}

func (c *Client) tailscaleBinary() (string, error) {
	if c.opts.Tailscale != "" {
		return c.opts.Tailscale, nil
	}
	if p, err := exec.LookPath("tailscale"); err == nil {
		return p, nil
	}
	_, err := os.Stat(macAppCLI)
	if err == nil {
		return macAppCLI, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("look for %s: %w", macAppCLI, err)
	}
	return "", errors.New("tailscale binary not found on PATH or at " + macAppCLI)
}

func MachineNotes(m Machine) string {
	var notes []string
	if m.Self {
		notes = append(notes, "self")
	}
	if m.ExitNode {
		notes = append(notes, "exit-node")
	}
	return strings.Join(notes, ",")
}

// findMachine matches host against a machine's exact short or MagicDNS name.
func findMachine(machines []Machine, host string) (Machine, error) {
	target := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if target != "" {
		for _, m := range machines {
			if strings.EqualFold(m.Name, target) || strings.EqualFold(m.DNSName, target) {
				return m, nil
			}
		}
	}
	return Machine{}, fmt.Errorf("no tailnet machine named %q (see 'claude-code remote machines')", host)
}

// LookupMachine prefers an exact short/MagicDNS match, then tries >=3-char prefix nicknames.
func LookupMachine(ctx context.Context, c *Client, host string) (Machine, error) {
	machines, err := c.Machines(ctx)
	if err != nil {
		return Machine{}, err
	}
	m, exactErr := findMachine(machines, host)
	if exactErr == nil {
		return m, nil
	}
	matches := prefixMachines(machines, host)
	if len(matches) == 0 {
		return Machine{}, exactErr
	}
	return pickPrefixMachine(ctx, c, matches)
}

func prefixMachines(machines []Machine, host string) []Machine {
	prefix := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if len(prefix) < 3 {
		return nil
	}
	var out []Machine
	for _, m := range machines {
		if strings.HasPrefix(strings.ToLower(m.Name), prefix) {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return rankPrefixMatch(out[i], out[j]) })
	return out
}

func rankPrefixMatch(a, b Machine) bool {
	if a.Online != b.Online {
		return a.Online
	}
	if a.isDesktopOS() != b.isDesktopOS() {
		return a.isDesktopOS()
	}
	if a.Self != b.Self {
		return !a.Self
	}
	if len(a.Name) != len(b.Name) {
		return len(a.Name) < len(b.Name)
	}
	return a.DNSName < b.DNSName
}

// pickPrefixMachine probes competing online candidates so an unready Windows sshd falls back cleanly.
func pickPrefixMachine(ctx context.Context, c *Client, matches []Machine) (Machine, error) {
	online := 0
	for online < len(matches) && matches[online].Online {
		online++
	}
	if online <= 1 {
		return matches[0], nil
	}
	for i := 0; i < online-1; i++ {
		if matches[i].Self || c.Probe(ctx, matches[i]).OK {
			return matches[i], nil
		}
		if err := ctx.Err(); err != nil {
			return Machine{}, err
		}
	}
	return matches[online-1], nil
}

// ProbeTargets returns the named machines, or every online peer that can run ssh when none is named.
func ProbeTargets(machines []Machine, hosts []string) ([]Machine, error) {
	if len(hosts) == 0 {
		var out []Machine
		for _, m := range machines {
			if m.Online && !m.Self && !m.isMobileOS() {
				out = append(out, m)
			}
		}
		return out, nil
	}
	out := make([]Machine, 0, len(hosts))
	for _, host := range hosts {
		m, err := findMachine(machines, host)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// ProbeMachines probes all targets at once; each probe is bounded by the client's connect timeout.
func ProbeMachines(ctx context.Context, c *Client, targets []Machine) []ProbeResult {
	results := make([]ProbeResult, len(targets))
	var wg sync.WaitGroup
	for i, m := range targets {
		wg.Go(func() { results[i] = c.Probe(ctx, m) })
	}
	wg.Wait()
	return results
}

type Command func(c *Client, m Machine, argv []string, s Streams) (Result, error)

// Leading global flags that route a whole invocation through a tailnet machine.
const (
	RouteHost   = "host"   // run the far side's claude-code with the remaining args
	routeRemote = "remote" // run here with outbound traffic leaving through the machine
)

// PeelRoute splits a leading `--host <h>` / `--remote <h>` (or `=<h>`) off args; host is "" when the value is absent.
func PeelRoute(args []string) (route, host string, rest []string, ok bool) {
	for _, name := range []string{RouteHost, routeRemote} {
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
