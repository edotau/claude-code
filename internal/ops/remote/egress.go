package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// runtimeSchema is the ServerRuntime schema version this package writes.
const runtimeSchema = 1

// Loopback dials answer in microseconds, so short polls bound setup latency without a busy loop.
const (
	pollEvery   = 50 * time.Millisecond
	dialTimeout = 200 * time.Millisecond
)

// Tunnel is one way out through a machine; Runtime is zero when Path is tailnet_exit, since nothing was opened.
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
		return &Tunnel{Path: servers.EgressTailnetExit}, nil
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
