// Package remote reaches other tailnet machines over ssh; Tailscale names them and carries the traffic.
package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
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
	BackendState string `json:"BackendState"`
	Self *statusNode           `json:"Self"`
	Peer map[string]statusNode `json:"Peer"`
}

// Machines lists this node first, then peers by name.
func (c *Client) Machines(ctx context.Context) ([]Machine, error) {
	bin, err := c.tailscaleBinary()
	if err != nil {
		return nil, err
	}
	res, err := proc.Run(ctx, proc.Spec{Name: bin, Args: []string{"status", "--json"}, Grace: c.opts.Grace})
	if err != nil {
		return nil, fmt.Errorf("tailscale status: %w: %s", err, strings.TrimSpace(string(res.Stderr)))
	}
	var st status
	if err := json.Unmarshal(res.Stdout, &st); err != nil {
		return nil, fmt.Errorf("parse tailscale status: %w", err)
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
