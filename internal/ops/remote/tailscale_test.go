package remote

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseCIDRsValidation(t *testing.T) {
	got, err := ParseCIDRs("10.0.0.0/8, 192.168.1.0/24 , fd00::/64")
	if err != nil {
		t.Fatalf("ParseCIDRs valid list: %v", err)
	}
	want := []string{"10.0.0.0/8", "192.168.1.0/24", "fd00::/64"}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseCIDRs = %v, want %v", got, want)
	}
	for _, bad := range []string{"", "not-a-cidr", "192.168.1.5/24"} {
		if _, err := ParseCIDRs(bad); err == nil {
			t.Errorf("ParseCIDRs(%q) succeeded, want error", bad)
		}
	}
}

func TestTailscaleAndAttachCommandBuilders(t *testing.T) {
	if got := ExitNodeArgs(true); !slices.Equal(got, []string{"set", "--advertise-exit-node=true"}) {
		t.Fatalf("ExitNodeArgs(true) = %v", got)
	}
	if got := RouteArgs("peer-a"); !slices.Equal(got, []string{"set", "--exit-node=peer-a"}) {
		t.Fatalf("RouteArgs = %v", got)
	}
	if got := SubnetArgs([]string{"10.0.0.0/24"}); !slices.Equal(got, []string{"set", "--advertise-routes=10.0.0.0/24"}) {
		t.Fatalf("SubnetArgs = %v", got)
	}
	if got := ConnectArgs(true); !slices.Equal(got, []string{"up", "--advertise-exit-node"}) {
		t.Fatalf("ConnectArgs(true) = %v", got)
	}

	c := New(Options{Tailscale: "/custom/ts", SSH: "/custom/ssh", ConnectTimeout: 1500 * time.Millisecond})
	cmd, err := c.Command([]string{"status", "--json"})
	if err != nil || !slices.Equal(cmd, []string{"/custom/ts", "status", "--json"}) {
		t.Fatalf("Command = %v, err = %v", cmd, err)
	}
	attach := c.Attach(Machine{DNSName: "box.tail.ts.net"}, "work session")
	if len(attach) < 7 || attach[0] != "/custom/ssh" || attach[3] != "ConnectTimeout=2" || attach[5] != "box.tail.ts.net" {
		t.Fatalf("unexpected Attach argv: %v", attach)
	}
	if !strings.Contains(attach[len(attach)-1], "tmux attach-session -t") {
		t.Fatalf("Attach remote command missing tmux attach: %q", attach[len(attach)-1])
	}
}
