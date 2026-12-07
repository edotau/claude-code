// Package remote reaches other tailnet machines over ssh; Tailscale names them and carries the traffic.
package remote

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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

// Client runs every operation with one set of options.
type Client struct{ opts Options }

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
}

type statusNode struct {
	DNSName     string   `json:"DNSName"`
	TailscaleIP []string `json:"TailscaleIPs"`
	OS          string   `json:"OS"`
	Online      bool     `json:"Online"`
	ExitNode    bool     `json:"ExitNode"`
	SSHHostKeys []string `json:"sshHostKeys"`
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
	}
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

// findMachine matches host against a machine's short or MagicDNS name.
func findMachine(machines []Machine, host string) (Machine, error) {
	for _, m := range machines {
		if strings.EqualFold(m.Name, host) || strings.EqualFold(m.DNSName, host) {
			return m, nil
		}
	}
	return Machine{}, fmt.Errorf("no tailnet machine named %q (see 'claude-code remote machines')", host)
}

func LookupMachine(ctx context.Context, c *Client, host string) (Machine, error) {
	machines, err := c.Machines(ctx)
	if err != nil {
		return Machine{}, err
	}
	return findMachine(machines, host)
}

// ProbeTargets returns the named machines, or every online peer when none is named.
func ProbeTargets(machines []Machine, hosts []string) ([]Machine, error) {
	if len(hosts) == 0 {
		var out []Machine
		for _, m := range machines {
			if m.Online && !m.Self {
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

// ProxyThrough points this process and its children at the tunnel; a tailnet exit node opened no endpoint.
func ProxyThrough(tunnel *Tunnel) error {
	if len(tunnel.Runtime.Endpoints) == 0 {
		return nil
	}
	// socks5h resolves names on the far side, so lookups leave through the machine too.
	proxy := "socks5h://" + tunnel.Runtime.Endpoints[0].Addr
	for _, name := range []string{"ALL_PROXY", "HTTPS_PROXY", "HTTP_PROXY"} {
		if err := os.Setenv(name, proxy); err != nil {
			return fmt.Errorf("set %s: %w", name, err)
		}
	}
	return nil
}
