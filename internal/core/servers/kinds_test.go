package servers_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
)

func TestServerIDParsingAndValidation(t *testing.T) {
	singleton := servers.ProcProxy.ID()
	if !singleton.IsValid() || singleton.Kind() != servers.ProcProxy || singleton.Instance() != "" {
		t.Fatalf("singleton ServerID = %q (kind=%q inst=%q valid=%v)",
			singleton, singleton.Kind(), singleton.Instance(), singleton.IsValid())
	}

	inst := servers.ProcCoworker.Instance("slot:1")
	if !inst.IsValid() || inst.Kind() != servers.ProcCoworker || inst.Instance() != "slot:1" {
		t.Fatalf("instance ServerID = %q (kind=%q inst=%q valid=%v)",
			inst, inst.Kind(), inst.Instance(), inst.IsValid())
	}

	for _, bad := range []servers.ServerID{"", "proxy:", "unknown", "unknown:1"} {
		if bad.IsValid() {
			t.Errorf("ServerID(%q) should be invalid", bad)
		}
	}
}

func TestServerEnumsAndRuntimeJSON(t *testing.T) {
	if !servers.LinkLoopback.IsValid() || servers.LinkKind("tcp").IsValid() {
		t.Fatal("LinkKind.IsValid mismatch")
	}
	if !servers.ServerUp.IsValid() || !servers.LeaseLeased.IsValid() || !servers.EgressSSHSocks.IsValid() {
		t.Fatal("valid server/lease/egress enum rejected")
	}
	if servers.ServerStatus("ready").IsValid() || servers.LeaseStatus("active").IsValid() ||
		servers.EgressPath("vpn").IsValid() {
		t.Fatal("unknown server/lease/egress enum accepted")
	}

	rt := servers.ServerRuntime{
		Schema:    1,
		ID:        servers.ProcProxy.ID(),
		Kind:      servers.ProcProxy,
		PID:       42,
		Start:     "tok-1",
		Endpoints: []servers.Endpoint{{Link: servers.LinkLoopback, Addr: "127.0.0.1:8787"}},
		Started:   time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC),
		Status:    servers.ServerUp,
	}
	raw, err := json.Marshal(rt)
	if err != nil {
		t.Fatalf("Marshal ServerRuntime failed: %v", err)
	}
	var back servers.ServerRuntime
	if err := json.Unmarshal(raw, &back); err != nil || back.ID != rt.ID || len(back.Endpoints) != 1 {
		t.Fatalf("ServerRuntime JSON round-trip = (%+v, %v)", back, err)
	}
}
