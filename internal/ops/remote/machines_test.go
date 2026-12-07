package remote

import (
	"context"
	"errors"
	"testing"

	"github.com/edotau/claude-code/internal/core/servers"
)

func TestClientValidationAndExitNodeEgress(t *testing.T) {
	c := New(Options{Tailscale: "/custom/ts", SSH: "/custom/ssh"})
	m := Machine{DNSName: "node.tail.ts.net", Name: "node"}

	if res, err := c.Run(context.Background(), m, nil, Streams{}); err == nil || res.ExitCode != -1 {
		t.Fatalf("Run empty argv = (%+v, %v), want error and ExitCode -1", res, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Run(ctx, m, []string{"true"}, Streams{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run canceled ctx err = %v, want context.Canceled", err)
	}
	if err := c.Apply(context.Background(), nil, Streams{}); err == nil {
		t.Fatal("Apply empty args succeeded, want error")
	}

	m.ExitNode = true
	tun, err := c.Egress(context.Background(), m)
	if err != nil {
		t.Fatalf("Egress active exit node: %v", err)
	}
	if tun.Path != servers.EgressTailnetExit {
		t.Fatalf("Egress path = %q, want %q", tun.Path, servers.EgressTailnetExit)
	}
	if err := tun.Close(); err != nil {
		t.Fatalf("Tunnel.Close: %v", err)
	}
}
