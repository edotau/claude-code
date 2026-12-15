package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Environment variables propagating an active `--remote` Tailscale peer and egress proxy to subcommands.
const (
	EnvRemoteHost  = "CLAUDE_CODE_REMOTE_HOST"
	EnvRemoteProxy = "CLAUDE_CODE_REMOTE_PROXY"
)

// runtimeSchema is the ServerRuntime schema version this package writes.
const runtimeSchema = 1

// Loopback dials answer in microseconds, so short polls bound setup latency without a busy loop.
const (
	pollEvery   = 50 * time.Millisecond
	dialTimeout = 200 * time.Millisecond
)

// Tunnel is one way out through a machine; Endpoints is empty when Path is tailnet_exit.
type Tunnel struct {
	Path    servers.EgressPath    `json:"path"`
	Runtime servers.ServerRuntime `json:"runtime"`
	close   func() error
}

// Close ends the ssh process group behind the tunnel; it is safe to call more than once.
func (t *Tunnel) Close() error {
	if t.close == nil {
		return nil
	}
	return t.close()
}

// Egress opens a SOCKS5 tunnel through m (ctx bounds only setup); an active exit node is reported, never set.
func (c *Client) Egress(ctx context.Context, m Machine) (*Tunnel, error) {
	if m.ExitNode {
		return &Tunnel{
			Path:    servers.EgressTailnetExit,
			Runtime: servers.ServerRuntime{EgressHost: firstNonEmpty(m.DNSName, m.Name)},
		}, nil
	}
	addr, port, err := freeLoopbackAddr(ctx)
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	args := append(c.batchArgs(), "-N", "-D", addr, "-o", "ExitOnForwardFailure=yes", "--", m.DNSName)
	ch, err := c.spawn(ctx, args, Streams{Stderr: &stderr})
	if err != nil {
		return nil, err
	}
	started := time.Now()
	if err := c.waitListening(ctx, addr, ch, &stderr); err != nil {
		return nil, errors.Join(err, ch.end(c.opts.Grace))
	}
	token, err := proc.StartTime(ch.cmd.Process.Pid)
	if err != nil {
		return nil, errors.Join(err, ch.end(c.opts.Grace))
	}
	var once sync.Once
	var closeErr error
	return &Tunnel{
		Path: servers.EgressSSHSocks,
		Runtime: servers.ServerRuntime{
			Schema: runtimeSchema, ID: servers.KindEgress.Instance(m.Name + "-" + port), Kind: servers.KindEgress,
			PID: ch.cmd.Process.Pid, Start: token, Started: started, Status: servers.ServerUp, EgressHost: m.DNSName,
			Endpoints: []servers.Endpoint{
				{Link: servers.LinkLoopback, Addr: addr},
				{Link: servers.LinkSSH, Addr: m.DNSName},
			},
		},
		close: func() error {
			once.Do(func() { closeErr = ch.end(c.opts.Grace) })
			return closeErr
		},
	}, nil
}

// waitListening returns once addr accepts, or with ssh's reason when it exits first.
func (c *Client) waitListening(ctx context.Context, addr string, ch *child, stderr *bytes.Buffer) error {
	limit := 2 * c.opts.ConnectTimeout
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	dialer := net.Dialer{Timeout: dialTimeout}
	for {
		select {
		case err := <-ch.done:
			// Requeued so end() still sees the exit; stderr is complete because Wait has returned.
			ch.done <- err
			return fmt.Errorf("egress ssh exited: %s", lastLine(stderr.String(), fmt.Sprint(err)))
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("egress: %s did not accept within %s", addr, limit)
		case <-tick.C:
			conn, err := dialer.DialContext(ctx, "tcp", addr)
			if err == nil {
				return conn.Close()
			}
		}
	}
}

// freeLoopbackAddr picks a port the kernel reports free; ssh binds it a moment later.
func freeLoopbackAddr(ctx context.Context) (addr, port string, err error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", fmt.Errorf("pick a free port: %w", err)
	}
	port = strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	if err := l.Close(); err != nil {
		return "", "", fmt.Errorf("release port %s: %w", port, err)
	}
	return net.JoinHostPort("127.0.0.1", port), port, nil
}

// ProxyThrough points this process and its children at tunnel and records active remote env vars.
func ProxyThrough(tunnel *Tunnel) error {
	if tunnel == nil {
		return nil
	}
	return ProxyThroughMachine(Machine{DNSName: tunnel.Runtime.EgressHost}, tunnel)
}

// ProxyThroughMachine exports HTTP(S)/ALL_PROXY for SOCKS5h tunnels and CLAUDE_CODE_REMOTE_* for child subcommands.
func ProxyThroughMachine(m Machine, tunnel *Tunnel) error {
	if tunnel == nil {
		return nil
	}
	host := firstNonEmpty(m.DNSName, tunnel.Runtime.EgressHost, m.Name)
	if len(tunnel.Runtime.Endpoints) > 0 {
		// socks5h resolves names on the far side, so lookups leave through the machine too.
		proxy := "socks5h://" + tunnel.Runtime.Endpoints[0].Addr
		for _, name := range []string{"ALL_PROXY", "HTTPS_PROXY", "HTTP_PROXY", EnvRemoteProxy} {
			if err := os.Setenv(name, proxy); err != nil {
				return fmt.Errorf("set %s: %w", name, err)
			}
		}
	} else if tunnel.Path == servers.EgressTailnetExit {
		if err := os.Setenv(EnvRemoteProxy, string(servers.EgressTailnetExit)); err != nil {
			return fmt.Errorf("set %s: %w", EnvRemoteProxy, err)
		}
	}
	if host != "" {
		if err := os.Setenv(EnvRemoteHost, host); err != nil {
			return fmt.Errorf("set %s: %w", EnvRemoteHost, err)
		}
	}
	return nil
}

// ActiveRemoteEnv reports the outer --remote peer and SOCKS5h URL ("" when the peer is the exit node).
func ActiveRemoteEnv() (host, proxyURL string, ok bool) {
	host = strings.TrimSpace(os.Getenv(EnvRemoteHost))
	raw := strings.TrimSpace(os.Getenv(EnvRemoteProxy))
	if host == "" || raw == "" {
		return "", "", false
	}
	if raw == string(servers.EgressTailnetExit) {
		return host, "", true
	}
	return host, raw, true
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
