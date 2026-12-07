package devices_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/ops/remote/devices"
	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
)

func TestStoreLifecycleAndAuthentication(t *testing.T) {
	store, err := devices.Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if list, err := store.List(); err != nil || len(list) != 0 {
		t.Fatalf("initial List = (%v, %v), want empty nil", list, err)
	}

	token := "ccd_" + strings.Repeat("a", 64)
	pairedAt := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	dev := devices.Device{
		DeviceID:      proto.DeviceID("dev-0123abcd"),
		TailscaleNode: "node-1",
		TailscaleUser: "user@example.com",
		Name:          "Phone",
		TokenHash:     devices.HashToken(token),
		PairedAt:      pairedAt,
		LastSeen:      pairedAt.Add(time.Minute),
	}
	if err := store.Add(dev); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if reg := dev.Registration(); reg.Schema != proto.Schema || reg.DeviceID != dev.DeviceID {
		t.Fatalf("Registration = %+v", reg)
	}

	authed, err := store.Authenticate(token, dev.TailscaleNode, dev.TailscaleUser)
	if err != nil || authed.DeviceID != dev.DeviceID || !authed.LastSeen.After(dev.LastSeen) {
		t.Fatalf("Authenticate = (%+v, %v), want updated LastSeen", authed, err)
	}
	if _, err := store.Authenticate(token, "other-node", dev.TailscaleUser); !errors.Is(err, devices.ErrUnauthorized) {
		t.Fatalf("wrong node err = %v, want ErrUnauthorized", err)
	}
	if _, err := store.Authenticate("ccd_"+strings.Repeat("b", 64), dev.TailscaleNode, dev.TailscaleUser); !errors.Is(err, devices.ErrUnauthorized) {
		t.Fatalf("wrong token err = %v, want ErrUnauthorized", err)
	}

	if err := store.Revoke(dev.DeviceID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, err := store.Authenticate(token, dev.TailscaleNode, dev.TailscaleUser); !errors.Is(err, devices.ErrUnauthorized) {
		t.Fatalf("revoked Authenticate err = %v, want ErrUnauthorized", err)
	}
	if err := store.Add(dev); !errors.Is(err, devices.ErrExists) {
		t.Fatalf("duplicate Add err = %v, want ErrExists", err)
	}
}

func TestStoreValidationErrors(t *testing.T) {
	dir := t.TempDir()
	store, err := devices.Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	now := time.Now().UTC()
	valid := devices.Device{
		DeviceID:      proto.DeviceID("dev-89abcdef"),
		TailscaleNode: "node-2",
		TailscaleUser: "user@example.com",
		Name:          "Tablet",
		TokenHash:     devices.HashToken("ccd_" + strings.Repeat("1", 64)),
		PairedAt:      now,
		LastSeen:      now,
	}
	bad := []devices.Device{
		func() devices.Device { d := valid; d.Revoked = true; return d }(),
		func() devices.Device { d := valid; d.DeviceID = "bad"; return d }(),
		func() devices.Device { d := valid; d.TokenHash = "not-sha256"; return d }(),
		func() devices.Device { d := valid; d.TailscaleNode = ""; return d }(),
		func() devices.Device { d := valid; d.LastSeen = now.Add(-time.Second); return d }(),
	}
	for i, d := range bad {
		if err := store.Add(d); err == nil {
			t.Fatalf("bad device %d unexpectedly added", i)
		}
	}
	if err := store.Revoke(proto.DeviceID("dev-00000000")); !errors.Is(err, devices.ErrNotFound) {
		t.Fatalf("Revoke unknown err = %v, want ErrNotFound", err)
	}

	regPath := filepath.Join(dir, "devices", "devices.json")
	if err := os.WriteFile(regPath, []byte(`{"schema":99,"devices":[]}`), 0o600); err != nil {
		t.Fatalf("write corrupt registry: %v", err)
	}
	if _, err := devices.Open(dir); err == nil {
		t.Fatal("expected error opening registry with unsupported schema")
	}
}
