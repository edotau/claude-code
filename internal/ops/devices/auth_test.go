package devices

import (
	"context"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
)

func TestTailnetAddressBoundaries(t *testing.T) {
	for _, tc := range []struct {
		address string
		want    bool
	}{
		{"192.0.2.1", false},
		{"198.51.100.1", false},
		{"2001:db8::1", false},
		{"fd7a:115c:a1e0::1%fixture", false},
		{"not-an-address", false},
		{"100.64.0.0", true},
		{"100.64.0.1", true},
		{"100.127.255.255", true},
		{"::ffff:100.64.0.1", true},
		{"fd7a:115c:a1e0::", true},
		{"fd7a:115c:a1e0::1", true},
		{"fd7a:115c:a1e0:ffff:ffff:ffff:ffff:ffff", true},
	} {
		t.Run(tc.address, func(t *testing.T) {
			ip, _ := netip.ParseAddr(tc.address)
			if got := tailnetAddress(ip); got != tc.want {
				t.Fatalf("tailnetAddress(%q) = %v; want %v", tc.address, got, tc.want)
			}
		})
	}
}

const whoisFixture = `{
  "Node": {"StableID":"stable-fixture-node", "ID":99, "Name":"devhost", "User":42,
    "Addresses":["100.64.0.7/32", "fd7a:115c:a1e0::7/128"]},
  "UserProfile":{"ID":42, "LoginName":"mutable-display-name"}
}`

func TestWhoIsIdentityRequiresStableNodeAndExactPeer(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		peer string
		want Identity
	}{
		{"missing node", `{}`, "100.64.0.7", Identity{}},
		{"missing stable id", strings.Replace(whoisFixture, `"StableID":"stable-fixture-node",`, "", 1), "100.64.0.7", Identity{}},
		{"different peer", whoisFixture, "100.64.0.8", Identity{}},
		{"routed subnet is not ownership", strings.Replace(whoisFixture, "100.64.0.7/32", "100.64.0.0/10", 1), "100.64.0.7", Identity{}},
		{"allowed IPs are not ownership", strings.Replace(whoisFixture, `"Addresses"`, `"AllowedIPs"`, 1), "100.64.0.7", Identity{}},
		{"mismatched user", strings.Replace(whoisFixture, `"User":42`, `"User":43`, 1), "100.64.0.7", Identity{}},
		{"missing user", strings.Replace(whoisFixture, `"ID":42`, `"OtherID":42`, 1), "100.64.0.7", Identity{}},
		{"zero user", strings.ReplaceAll(whoisFixture, "42", "0"), "100.64.0.7", Identity{}},
		{"IPv4 node", whoisFixture, "100.64.0.7", Identity{Node: "stable-fixture-node", User: "42"}},
		{"IPv6 node", whoisFixture, "fd7a:115c:a1e0::7", Identity{Node: "stable-fixture-node", User: "42"}},
		{"tagged node", strings.Replace(whoisFixture, `"User":42`, `"Tags":["tag:fixture"]`, 1), "100.64.0.7", Identity{Node: "stable-fixture-node"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reply whoisReply
			if err := json.Unmarshal([]byte(tc.raw), &reply); err != nil {
				t.Fatal(err)
			}
			got, err := reply.identity(netip.MustParseAddr(tc.peer))
			if tc.want == (Identity{}) {
				if err == nil || got != (Identity{}) {
					t.Fatalf("unauthenticated identity escaped: %+v, %v", got, err)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("identity = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestWhoIsRejectsNonTailnetBeforeLookup(t *testing.T) {
	// A future regression must not launch an installed Tailscale CLI even on a developer machine.
	t.Setenv("PATH", t.TempDir())
	for _, peer := range []string{"192.0.2.1", "2001:db8::1", "devhost", "100.64.0.7:1234"} {
		got, err := WhoIs(context.Background(), peer)
		if err == nil || err.Error() != "peer is not a Tailscale address" || got != (Identity{}) {
			t.Errorf("WhoIs(%q) = %+v, %v; want rejection before external lookup", peer, got, err)
		}
	}
}
