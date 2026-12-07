package proc_test

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/edotau/claude-code/internal/platform/proc"
)

func TestPeerUID(t *testing.T) {
	if uid, err := proc.PeerUID(nil); err == nil || uid != -1 {
		t.Fatalf("PeerUID(nil) = (%d, %v), want (-1, error)", uid, err)
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	sockPath := filepath.Join(t.TempDir(), "s")
	if len(sockPath) > 95 {
		t.Skipf("temp socket path too long for sun_path: %d bytes", len(sockPath))
	}
	addr := &net.UnixAddr{Name: sockPath, Net: "unix"}
	ln, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer func() { _ = ln.Close() }()
	client, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer func() { _ = client.Close() }()
	server, err := ln.AcceptUnix()
	if err != nil {
		t.Fatalf("AcceptUnix: %v", err)
	}
	defer func() { _ = server.Close() }()
	uid, err := proc.PeerUID(server)
	if err != nil || uid != os.Getuid() {
		t.Fatalf("PeerUID = (%d, %v), want (%d, nil)", uid, err, os.Getuid())
	}
}
